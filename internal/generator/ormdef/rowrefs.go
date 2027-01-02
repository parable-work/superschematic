package ormdef

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// RowRepository looks up the repository for a holder or a possible target.
// Only TypeScript addresses one by member name. Go and Rust use the type.
type RowRepository func(typeName string) (member string, available bool)

// RowTable describes a references, attachments or Comments sub-table and
// the column holding its parent's key (D154).
type RowTable struct {
	Member *string `json:"member,omitempty"`
	Table  string  `json:"table"`
	Row    string  `json:"row"`
	UUID   bool    `json:"uuid,omitempty"`
}

// RowScope is separate so Rust can place the scope after the holder's
// bounds, preserving field order in the generated definitions.
type RowScope struct {
	TenantScoped bool   `json:"tenantScoped,omitempty"`
	TenantColumn string `json:"tenantColumn,omitempty"`
}

type ReferenceLimits struct {
	Tables    []string `json:"tables,omitempty"`
	MaxPerRow int      `json:"maxPerRow"`
}

type ReferencesHolder struct {
	RowTable
	RowScope
	ReferenceLimits
}

// RowTarget names the table and key a reference may point at. Restricted
// is the resolved audience. Members includes the members principal and
// Public makes a null resolved audience public (#1360).
type RowTarget struct {
	Member     string `json:"member,omitempty"`
	Table      string `json:"table"`
	Key        string `json:"key"`
	UUID       bool   `json:"uuid,omitempty"`
	Owner      string `json:"owner,omitempty"`
	Restricted string `json:"restricted,omitempty"`
	Members    bool   `json:"members,omitempty"`
	Public     bool   `json:"public,omitempty"`
	RowScope
}

// CommentsSource is a messages sub-table whose ref blocks count as
// references of the parent row.
type CommentsSource struct {
	RowTable
	RowScope
	Blocks string `json:"blocks"`
	State  string `json:"state"`
	ID     string `json:"id"`
}

type RowReferences[H any] struct {
	Holders  map[string]H              `json:"holders"`
	Targets  map[string]RowTarget      `json:"targets"`
	Comments map[string]CommentsSource `json:"comments,omitempty"`
}

type AttachmentsSanitize struct {
	StripExif        bool  `json:"stripExif,omitempty"`
	CanonicalizeMp4  bool  `json:"canonicalizeMp4,omitempty"`
	RejectSvgScripts bool  `json:"rejectSvgScripts,omitempty"`
	MaxImagePixels   int64 `json:"maxImagePixels,omitempty"`
}

type AttachmentsDerivatives struct {
	Queue      string                      `json:"queue,omitempty"`
	QueueName  string                      `json:"queueName,omitempty"`
	Blurhash   bool                        `json:"blurhash,omitempty"`
	Thumbnails []ir.AttachmentThumbnailDef `json:"thumbnails,omitempty"`
}

type AttachmentLimits struct {
	MaxFileBytes         int64    `json:"maxFileBytes"`
	MaxRowBytes          int64    `json:"maxRowBytes"`
	MaxFiles             int      `json:"maxFiles"`
	MediaTypes           []string `json:"mediaTypes,omitempty"`
	Released             string   `json:"released"`
	ReleasedTenantScoped bool     `json:"releasedTenantScoped,omitempty"`
	SearchQueue          string   `json:"searchQueue,omitempty"`
}

type AttachmentMedia struct {
	MediaColumns     bool                    `json:"mediaColumns,omitempty"`
	VerifyMagicBytes bool                    `json:"verifyMagicBytes,omitempty"`
	Sanitize         *AttachmentsSanitize    `json:"sanitize,omitempty"`
	Derivatives      *AttachmentsDerivatives `json:"derivatives,omitempty"`
}

type AttachmentsHolder struct {
	RowTable
	RowScope
	AttachmentLimits
	AttachmentMedia
}

type Attachments[H any] struct {
	Holders map[string]H `json:"holders"`
}

// RowFeaturesJSON returns each document as embedded by Go and TypeScript,
// or an empty string for an absent document.
func (m *Model) RowFeaturesJSON(repository RowRepository) (string, string, error) {
	refs, atts, err := m.RowFeatures(repository)
	if err != nil {
		return "", "", err
	}
	references, err := JSON(refs, nil)
	if err != nil {
		return "", "", err
	}
	attachments, err := JSON(atts, nil)
	if err != nil {
		return "", "", err
	}
	return references, attachments, nil
}

// RowFeatures collects the database's row references and attachments.
// A conversation can supply references even without a @references holder.
// Each document is nil if the database has no corresponding feature.
func (m *Model) RowFeatures(repository RowRepository) (*RowReferences[ReferencesHolder], *Attachments[AttachmentsHolder], error) {
	var holders, files []*ir.TypeDef
	comments := map[string]CommentsSource{}
	for _, name := range m.Names {
		td := m.Schema.Types[name]
		if td == nil {
			continue
		}
		if td.RowReferences != nil {
			holders = append(holders, td)
		}
		if td.Attachments != nil {
			files = append(files, td)
		}
		bt := td.BehaviorTable
		if bt == nil || bt.Behavior != "Comments" || bt.Table != "messages" {
			continue
		}
		table, scope, err := m.rowTable(bt.Row, name, bt.RowField, repository)
		if err != nil {
			return nil, nil, err
		}
		source := CommentsSource{RowTable: table, RowScope: scope}
		if source.Blocks, err = m.Quoted(name, "blocks"); err != nil {
			return nil, nil, err
		}
		if source.State, err = m.Quoted(name, "state"); err != nil {
			return nil, nil, err
		}
		if source.ID, err = m.Quoted(name, "message"); err != nil {
			return nil, nil, err
		}
		comments[bt.Row] = source
	}

	var refs *RowReferences[ReferencesHolder]
	if len(holders) > 0 || len(comments) > 0 {
		refs = &RowReferences[ReferencesHolder]{Holders: map[string]ReferencesHolder{}, Comments: comments}
		for _, td := range holders {
			sub := ir.RowReferencesTypeName(td.Name)
			table, scope, err := m.holderTable(td.Name, sub, repository)
			if err != nil {
				return nil, nil, err
			}
			refs.Holders[td.Name] = ReferencesHolder{
				RowTable: table, RowScope: scope,
				ReferenceLimits: ReferenceLimits{Tables: slices.Clone(td.RowReferences.Tables), MaxPerRow: td.RowReferences.PerRow()},
			}
		}
		targets, err := m.referenceTargets(repository)
		if err != nil {
			return nil, nil, err
		}
		refs.Targets = targets
	}

	var atts *Attachments[AttachmentsHolder]
	if len(files) > 0 {
		atts = &Attachments[AttachmentsHolder]{Holders: map[string]AttachmentsHolder{}}
		for _, td := range files {
			holder, err := m.attachmentsHolder(td, repository)
			if err != nil {
				return nil, nil, err
			}
			atts.Holders[td.Name] = holder
		}
	}
	return refs, atts, nil
}

func (m *Model) holderTable(row, sub string, repository RowRepository) (RowTable, RowScope, error) {
	td := m.Schema.Types[sub]
	if td == nil || td.RowTable == nil {
		return RowTable{}, RowScope{}, fmt.Errorf("%s: the sub-table %s of %s has no row definition", m.Generator, sub, row)
	}
	return m.rowTable(row, sub, td.RowTable.RowField, repository)
}

func (m *Model) rowTable(row, sub, rowField string, repository RowRepository) (RowTable, RowScope, error) {
	t := m.Tables[sub]
	if t == nil {
		return RowTable{}, RowScope{}, fmt.Errorf("%s: the sub-table %s of %s has no table", m.Generator, sub, row)
	}
	column, err := m.Quoted(sub, rowField)
	if err != nil {
		return RowTable{}, RowScope{}, err
	}
	member, ok := repository(row)
	if !ok && m.Generator == Go {
		return RowTable{}, RowScope{}, fmt.Errorf("%s: %s, whose rows hold %s, has no repository", m.Generator, row, sub)
	}
	rt := RowTable{Table: t.Quoted, Row: column, UUID: m.UUIDKey(row)}
	if m.Generator == TypeScript {
		// TypeScript emits member even for a holder without a repository.
		rt.Member = &member
	}
	scope := m.rowScope(t)
	if m.Generator == Rust && m.Schema.Types[sub].RowTable != nil {
		// Rust checks scope on both the parent and the generated holder.
		// Its Comments and reference targets have no tenant fields.
		scope.TenantScoped = t.TenantScoped || m.Schema.Types[row].TenantScoped
	}
	return rt, scope, nil
}

func (m *Model) rowScope(t *sqlutil.TableModel) RowScope {
	if !t.TenantScoped || m.Generator == Rust {
		return RowScope{}
	}
	scope := RowScope{TenantScoped: true}
	if m.Generator == TypeScript {
		scope.TenantColumn = t.TenantColumn
	}
	return scope
}

func (m *Model) referenceTargets(repository RowRepository) (map[string]RowTarget, error) {
	targets := map[string]RowTarget{}
	for _, name := range m.Names {
		td := m.Schema.Types[name]
		t := m.Tables[name]
		if t == nil || !ReferenceTarget(td) {
			continue
		}
		member, ok := repository(name)
		if !ok {
			continue
		}
		key, _, uuid := Key(t)
		target := RowTarget{Member: member, Table: t.Quoted, Key: key, UUID: uuid, RowScope: m.rowScope(t)}
		if a := td.Audience; a != nil {
			owner := a.Owner
			if owner == "" {
				owner = sqlutil.AuditCreatedBy
			}
			var err error
			if target.Owner, err = m.Quoted(name, owner); err != nil {
				if target.Owner, err = m.Quoted(name, strings.TrimSuffix(owner, "Id")); err != nil {
					return nil, err
				}
			}
			target.Members, target.Public = a.Members(), a.Public
			if target.Restricted, err = m.Quoted(name, ir.EffectiveAudienceField); err != nil {
				return nil, err
			}
		}
		targets[name] = target
	}
	return targets, nil
}

// ReferenceTarget reports whether a reference may point at td's rows.
// The ORM definitions and SQL clear triggers both require a plain table
// with a single key. Repository availability and borrowing are separate.
func ReferenceTarget(td *ir.TypeDef) bool {
	if td == nil || td.Role != ir.RoleDBTable || td.Queue != nil || td.Projection != nil || td.JsonField || td.GraphMember != nil ||
		td.BehaviorTable != nil || td.BehaviorQueue != nil || td.RowTable != nil || td.SearchIndex {
		return false
	}
	keys := 0
	for _, fd := range td.Fields {
		if fd != nil && fd.Key {
			keys++
		}
	}
	return keys == 1
}

func (m *Model) attachmentsHolder(td *ir.TypeDef, repository RowRepository) (AttachmentsHolder, error) {
	sub := ir.AttachmentsTypeName(td.Name)
	table, scope, err := m.holderTable(td.Name, sub, repository)
	if err != nil {
		return AttachmentsHolder{}, err
	}
	a := td.Attachments
	queue := m.Schema.Types[a.Released]
	if queue == nil || queue.Queue == nil {
		return AttachmentsHolder{}, fmt.Errorf("%s: @attachments on %s: %s is no queue", m.Generator, td.Name, a.Released)
	}
	holder := AttachmentsHolder{
		RowTable: table, RowScope: scope,
		AttachmentLimits: AttachmentLimits{
			MaxFileBytes:         a.FileBytes(),
			MaxRowBytes:          a.RowBytes(),
			MaxFiles:             a.Files(),
			MediaTypes:           slices.Clone(a.MediaTypes),
			Released:             sqlutil.QuoteIdentifier(sqlutil.QueueTableName(queue)),
			ReleasedTenantScoped: m.Generator != TypeScript && queue.TenantScoped && m.Schema.HasTenancy(),
		},
		AttachmentMedia: AttachmentMedia{
			MediaColumns:     a.HasMediaFeatures(),
			VerifyMagicBytes: a.VerifiesMagicBytes(),
		},
	}
	if m.Generator != Rust && td.Searchable.IndexesAttachments() {
		holder.SearchQueue = td.Searchable.Queue
	}
	if s := a.Sanitize; s != nil {
		holder.Sanitize = &AttachmentsSanitize{
			StripExif:        s.StripExif,
			CanonicalizeMp4:  s.CanonicalizeMp4,
			RejectSvgScripts: s.RejectsSvgScripts(),
			MaxImagePixels:   s.ImagePixels(),
		}
	}
	if d := a.Derivatives; d != nil {
		deriv := &AttachmentsDerivatives{Blurhash: d.Blurhash, Thumbnails: slices.Clone(d.Thumbnails)}
		if d.Queue != "" {
			pq := m.Schema.Types[d.Queue]
			if pq == nil || pq.Queue == nil {
				return AttachmentsHolder{}, fmt.Errorf("%s: @attachments on %s: derivatives.queue %s is no queue", m.Generator, td.Name, d.Queue)
			}
			deriv.Queue = sqlutil.QuoteIdentifier(sqlutil.QueueTableName(pq))
			deriv.QueueName = d.Queue
		}
		holder.Derivatives = deriv
	}
	return holder, nil
}
