// Package sharedesc builds the share descriptor of a schema (#1360, #1348):
// the JSON that tells each server runtime which tables hold the share links,
// the invitations and the people documents mention, which column of each
// plays which part, and which tables' rows a link or an invitation opens, by
// which columns.
//
// The three ORMs carry it whole, for the authenticator that resolves a link,
// the operations that share a row, and the queue's worker that tells the
// people mentioned. The identity descriptor (identitydesc) carries its
// invitations and their targets, for the store that claims them. Every name
// is the column's or the table's, not quoted.
package sharedesc

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/graphdesc"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/ir/descriptor/share"
)

// Version is the descriptor format this package writes.
const Version = share.Version

// Keep the generator's type names for the shared wire format.
type (
	Descriptor         = share.Descriptor
	Links              = share.Links
	LinksColumns       = share.LinksColumns
	Invitations        = share.Invitations
	InvitationsColumns = share.InvitationsColumns
	Target             = share.Target
	Level              = share.Level
	Mentions           = share.Mentions
	MentionsColumns    = share.MentionsColumns
)

// Of is the share descriptor of schema, nil for one with no share links, no
// invitations and no @mentions table.
func Of(schema *ir.Schema) (*Descriptor, error) {
	links, invitations, mentions := schema.ShareLinksTable(), schema.InvitationsTable(), schema.MentionsTables()
	if links == nil && invitations == nil && len(mentions) == 0 {
		return nil, nil
	}
	d := &Descriptor{Version: Version, Targets: map[string]Target{}, Mentions: map[string]Mentions{}}
	c := &columns{schema: schema}
	target := func(td *ir.TypeDef) string {
		if _, ok := d.Targets[td.Name]; !ok {
			d.Targets[td.Name] = c.target(td)
		}
		return td.Name
	}
	if links != nil {
		column := c.of(links)
		d.Links = &Links{
			Type: links.Name, Table: sqlutil.TableName(links), Targets: []string{},
			Columns: LinksColumns{
				ID: column("id"), TargetType: column("targetType"), TargetID: column("targetId"), Level: column("level"), EndsAt: column("endsAt"),
				RevokedAt: column("revokedAt"), TokenHash: column("tokenHash"), CreatedBy: column("createdBy"), CreatedAt: column("createdAt"), Tenant: c.tenant(links),
			},
		}
		for _, td := range schema.AudienceTables() {
			if td.Audience.Links == links.Name {
				d.Links.Targets = append(d.Links.Targets, target(td))
			}
		}
	}
	if invitations != nil {
		column := c.of(invitations)
		d.Invitations = &Invitations{
			Type: invitations.Name, Table: sqlutil.TableName(invitations), Targets: []string{},
			Columns: InvitationsColumns{
				ID: column("id"), Email: column("email"), TargetType: column("targetType"), TargetID: column("targetId"), Level: column("level"),
				InvitedBy: column("invitedBy"), CreatedAt: column("createdAt"), EndsAt: column("endsAt"), AcceptedAt: column("acceptedAt"),
				AcceptedBy: column("acceptedBy"), RevokedAt: column("revokedAt"), Tenant: c.tenant(invitations),
			},
		}
		for _, td := range schema.AudienceTables() {
			if td.Audience.Invites() {
				d.Invitations.Targets = append(d.Invitations.Targets, target(td))
			}
		}
	}
	for _, td := range mentions {
		sub := schema.Types[ir.MentionsTypeName(td.Name)]
		if sub == nil || sub.RowTable == nil {
			return nil, fmt.Errorf("sharedesc: @mentions on %s has no sub-table, which the loader adds", td.Name)
		}
		column := c.of(sub)
		d.Mentions[td.Name] = Mentions{
			Table: sqlutil.TableName(sub), People: td.Mentions.People, Queue: td.Mentions.Queue,
			Columns: MentionsColumns{Row: column(sub.RowTable.RowField), Person: column(ir.MentionPersonField), MentionedAt: column(ir.MentionAtField), RemovedAt: column(ir.MentionRemovedAtField), Tenant: c.tenant(sub)},
		}
	}
	if c.err != nil {
		return nil, c.err
	}
	return d, nil
}

// JSON is Of as compact JSON, "" for none.
func JSON(schema *ir.Schema) (string, error) {
	d, err := Of(schema)
	if d == nil || err != nil {
		return "", err
	}
	data, err := json.Marshal(d)
	return string(data), err
}

// columns names the columns of a schema's tables, and keeps the first it
// does not find.
type columns struct {
	schema *ir.Schema
	err    error
}

func (c *columns) of(td *ir.TypeDef) func(field string) string {
	return func(field string) string {
		name := c.optional(td, field)
		if name == "" && c.err == nil {
			c.err = fmt.Errorf("sharedesc: %s has no field %s", td.Name, field)
		}
		return name
	}
}

func (c *columns) optional(td *ir.TypeDef, field string) string {
	i := slices.IndexFunc(td.Fields, func(fd *ir.FieldDef) bool { return fd != nil && fd.Name == field })
	if i < 0 {
		return ""
	}
	return graphdesc.Column(c.schema, td.Fields[i])
}

func (c *columns) tenant(td *ir.TypeDef) string {
	if td.TenantScoped && c.schema.HasTenancy() {
		return ir.TenantIDColumn
	}
	return ""
}

func (c *columns) target(td *ir.TypeDef) Target {
	a, column := td.Audience, c.of(td)
	owner := a.Owner
	if owner == "" {
		owner = sqlutil.AuditCreatedBy
	}
	t := Target{
		Table: sqlutil.TableName(td), Key: sqlutil.KeyColumnOf(td), Tenant: c.tenant(td),
		DeletedAt: c.optional(td, sqlutil.AuditDeletedAt), UpdatedAt: c.optional(td, sqlutil.AuditUpdatedAt),
		Audience: column(ir.AudienceField), Everyone: column(ir.AudienceEveryoneField), Owner: c.optional(td, owner),
		Members: a.Members(), Public: a.Public, Links: a.Links != "", Inherits: a.InheritFrom != "", Permission: a.SharePermission,
	}
	if t.Owner == "" && len(owner) > 2 && owner[len(owner)-2:] == "Id" {
		// A relation, named as its key is written.
		t.Owner = c.optional(td, owner[:len(owner)-2])
	}
	if t.Owner == "" && c.err == nil {
		c.err = fmt.Errorf("sharedesc: %s has no field %s, its rows' owner", td.Name, owner)
	}
	for _, fd := range td.Fields {
		if fd != nil && fd.Key {
			t.UUID = fd.TypeRef.Name == "Identity.UUID" || fd.TypeRef.Name == "Identity.UserID"
		}
	}
	if td.Versioned || td.Optimistic {
		t.Version = sqlutil.VersionColumn
	}
	for _, level := range a.Levels {
		t.Levels = append(t.Levels, Level{Level: level, Field: ir.NamedField(level), Column: column(ir.NamedField(level)), Resolved: column(ir.EffectiveField(level))})
	}
	return t
}
