package verify

import (
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// checkModeration validates a DB schema's @moderation structural tables and
// Moderation behavior configurations (#931).
//
// Key structural invariants enforced here:
//   - Each @moderation("<part>") part appears at most once per DB schema.
//   - @moderation("escalations") must be a @queue() class; reports, restrictions,
//     and audit must be ordinary DB tables (not queues).
//   - Structural moderation tables must declare no user fields (the loader fills
//     them) and must NOT carry @searchable, @audience, @references, @attachments,
//     or behaviors, preventing private reporter identities or internal moderator
//     notes from ever leaking into user-readable projections or search indexes.
//   - Every table implementing Moderation must name valid tombstoneField and
//     authorField (own field, relation key, or audit createdBy).
func checkModeration(schema *ir.Schema, _ Input, r *Result) {
	if !schema.UsesModeration() {
		return
	}
	var first *ir.TypeDef
	parts := map[string]*ir.TypeDef{}
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td == nil {
			continue
		}
		if td.Moderation != nil {
			if first == nil {
				first = td
			}
		}
		if cfg, ok := td.ModerationConfig(); ok {
			if first == nil {
				first = td
			}
			checkModerationBehaviorFields(td, cfg, r)
		}
	}
	if schema.Kind != ir.SchemaKindDB {
		r.errorf(first.Owner, "%s: @moderation tables and the Moderation behavior are a DB service's, and %s is a %s service (#931)", first.Name, schema.Name, schema.Kind)
		return
	}
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td == nil || td.Moderation == nil {
			continue
		}
		decorator := `@moderation("` + td.Moderation.Part + `")`
		if other := parts[td.Moderation.Part]; other != nil {
			r.errorf(td.Owner, "%s marks %s and %s; a schema has at most one", decorator, other.Name, td.Name)
			continue
		}
		parts[td.Moderation.Part] = td

		isQueue := td.Moderation.Part == ir.ModerationEscalations
		switch {
		case isQueue && td.Queue == nil:
			r.errorf(td.Owner, "%s on %s: escalations is a durable queue; mark the class @queue() too (#931)", decorator, td.Name)
		case !isQueue && (td.Role != ir.RoleDBTable || td.Queue != nil):
			r.errorf(td.Owner, "%s on %s: the class is a table of the database, and no queue (#931)", decorator, td.Name)
		case td.Searchable != nil:
			r.errorf(td.Owner, "%s on %s: structural moderation tables must not be @searchable, so private reporter identities and internal notes never leak through search (#931)", decorator, td.Name)
		case td.Audience != nil || td.RowReferences != nil || td.Attachments != nil || len(td.TableBehaviors()) > 0:
			r.errorf(td.Owner, "%s on %s: structural moderation tables take no @audience, @references, @attachments or behavior (#931)", decorator, td.Name)
		}
		for _, fd := range td.Fields {
			if fd != nil && fd.Origin != ir.OriginModeration {
				r.errorf(td.Owner, "%s on %s: the class declares %s, and the build fills its fields; leave the class empty (#931)", decorator, td.Name, fd.Name)
				break
			}
		}
	}
}

func checkModerationBehaviorFields(td *ir.TypeDef, cfg *ir.ModerationBehaviorConfig, r *Result) {
	if strings.TrimSpace(cfg.ModeratorPermission) == "" {
		r.errorf(td.Owner, "%s: Moderation requires a non-empty moderatorPermission (#931)", td.Name)
	}
	if len(cfg.Reasons) == 0 {
		r.errorf(td.Owner, "%s: Moderation requires at least one entry in reasons (#931)", td.Name)
	}
	hasField := func(name string) bool {
		if name == "createdBy" {
			return true
		}
		for _, fd := range td.Fields {
			if fd == nil {
				continue
			}
			if fd.Name == name {
				return true
			}
			if fd.Relation != nil && fd.Name+"Id" == name {
				return true
			}
		}
		return false
	}
	if !hasField(cfg.TombstoneField) {
		r.errorf(td.Owner, "%s: Moderation tombstoneField %q is not a field of %s (#931)", td.Name, cfg.TombstoneField, td.Name)
	}
	if !hasField(cfg.AuthorField) {
		r.errorf(td.Owner, "%s: Moderation authorField %q is not a field of %s (#931)", td.Name, cfg.AuthorField, td.Name)
	}
}
