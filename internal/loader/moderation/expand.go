// Package moderation expands a DB schema's @moderation declarations (#931) into
// ordinary fields and indexes, mirroring internal/loader/notifications:
//   - @moderation("reports"): private abuse-report queue with a unique partial
//     index on (scope_id, target_type, target_id, reporter_id) WHERE status = 'open'.
//   - @moderation("restrictions"): active principal timeouts and bans indexed by
//     (scope_id, principal_id, revoked_at, expires_at).
//   - @moderation("audit"): immutable moderation decision and enforcement log.
//   - @queue() @moderation("escalations"): durable platform-safety escalation
//     queue holding frozen target snapshots.
//
// Every field and index it adds carries ir.OriginModeration, so the schema
// writer skips them and writes the @moderation decorator instead.
package moderation

import (
	"sort"

	"github.com/parable-work/superschematic/internal/loader/fielddef"
	ir "github.com/parable-work/superschematic/ir"
)

const (
	uuidScalar     = "Identity.UUID"
	dateTimeScalar = "Temporal.DateTime"
	jsonScalar     = "Generic.JSON"
)

// Expand fills the fields and indexes of every empty @moderation class in
// schema and returns the scalar names used so the loader can hydrate them.
func Expand(schema *ir.Schema) []string {
	used := false
	for _, name := range sortedTypes(schema) {
		td := schema.Types[name]
		if td == nil || td.Moderation == nil || len(td.Fields) > 0 {
			continue
		}
		fields, indexes := partFields(td.Moderation.Part, td.Queue != nil)
		if fields == nil {
			continue
		}
		fill(td, fields, indexes)
		used = true
	}
	if !used {
		return nil
	}
	scalars := []string{uuidScalar, dateTimeScalar, jsonScalar}
	for _, name := range scalars {
		if schema.Scalars[name] == nil {
			schema.Scalars[name] = &ir.ScalarDef{Name: name}
		}
	}
	return scalars
}

// ExpandExternal fills @moderation classes of a dependency DB schema so
// cross-service views or operations can inspect their fields.
func ExpandExternal(types map[string]*ir.TypeDef) {
	for _, td := range types {
		if td == nil || td.Moderation == nil || len(td.Fields) > 0 {
			continue
		}
		if fields, indexes := partFields(td.Moderation.Part, td.Queue != nil); fields != nil {
			fill(td, fields, indexes)
		}
	}
}

func fill(td *ir.TypeDef, fields []*ir.FieldDef, indexes []ir.IndexDef) {
	for _, fd := range fields {
		fd.Origin = ir.OriginModeration
	}
	for i := range indexes {
		indexes[i].Origin = ir.OriginModeration
	}
	td.Fields = fields
	td.Indexes = append(td.Indexes, indexes...)
}

func sortedTypes(schema *ir.Schema) []string {
	names := make([]string, 0, len(schema.Types))
	for name := range schema.Types {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func partFields(part string, queue bool) ([]*ir.FieldDef, []ir.IndexDef) {
	if (part == ir.ModerationEscalations) != queue {
		return nil, nil
	}
	switch part {
	case ir.ModerationReports:
		return reportFields()
	case ir.ModerationRestrictions:
		return restrictionFields()
	case ir.ModerationAudit:
		return auditFields()
	case ir.ModerationEscalations:
		return escalationFields(), nil
	}
	return nil, nil
}

// reportFields are the columns and indexes of @moderation("reports"):
// private abuse reports with a unique partial index preventing duplicate open
// reports by the same reporter on the same target (within scope scope).
// scopeId defaults to "" (empty string for single-scope) so the partial
// unique index works identically on both Postgres and SQLite without requiring
// NULLS NOT DISTINCT.
func reportFields() ([]*ir.FieldDef, []ir.IndexDef) {
	empty := ""
	open := "open"
	return []*ir.FieldDef{
		fielddef.Key(),
		fielddef.WithDefault(fielddef.Required("scopeId", "string", "Scope scope identifier; empty string for single-scope deployments."), &empty),
		fielddef.Required("targetType", "string", "Type name of the reported table (for example Post)."),
		fielddef.Required("targetId", "string", "Key of the reported row, in wire form."),
		fielddef.Optional("targetAuthorId", "string", "Author principal subject of the reported row, when present."),
		fielddef.Required("reporterId", "string", "Principal subject of the caller who filed the report; strictly private."),
		fielddef.Required("reason", "string", "Abuse reason from the target table's Moderation reasons list."),
		fielddef.Optional("note", "string", "Optional private context supplied by the reporter."),
		fielddef.WithDefault(fielddef.Required("status", "string", "open, resolved, dismissed, or escalated."), &open),
		fielddef.WithDefault(fielddef.Required("createdAt", dateTimeScalar, "When the report was created."), fielddef.Now()),
		fielddef.Optional("resolvedAt", dateTimeScalar, "When the report was resolved, dismissed, or escalated."),
		fielddef.Optional("resolvedBy", "string", "Moderator subject who resolved, dismissed, or escalated the report."),
	}, []ir.IndexDef{
		{
			Keys:   ir.IndexKeys("scopeId", "targetType", "targetId", "reporterId"),
			Unique: true,
			Name:   "open_report",
			Where:  "status = 'open'",
		},
		{
			Keys: ir.IndexKeys("scopeId", "status", "createdAt"),
			Name: "queue",
		},
		{
			Keys: ir.IndexKeys("targetType", "targetId", "status"),
			Name: "target",
		},
	}
}

// restrictionFields are the columns and indexes of @moderation("restrictions"):
// active timeouts and bans checked at the identity seam on every request.
func restrictionFields() ([]*ir.FieldDef, []ir.IndexDef) {
	empty := ""
	return []*ir.FieldDef{
		fielddef.Key(),
		fielddef.WithDefault(fielddef.Required("scopeId", "string", "Scope scope identifier; empty string applies globally across scopes."), &empty),
		fielddef.Required("principalId", "string", "Restricted principal subject."),
		fielddef.Required("kind", "string", "timeout or ban."),
		fielddef.Required("sanitizedReason", "string", "User-safe reason shown to the restricted principal."),
		fielddef.Optional("internalNote", "string", "Private moderator note; never exposed to the restricted principal."),
		fielddef.Required("issuedBy", "string", "Moderator subject who issued the restriction."),
		fielddef.WithDefault(fielddef.Required("startsAt", dateTimeScalar, "When the restriction takes effect."), fielddef.Now()),
		fielddef.Optional("expiresAt", dateTimeScalar, "When a timeout expires; null for a ban."),
		fielddef.Optional("revokedAt", dateTimeScalar, "When the restriction was revoked early; null while active."),
	}, []ir.IndexDef{
		{
			Keys: ir.IndexKeys("scopeId", "principalId", "revokedAt", "expiresAt"),
			Name: "active_principal",
		},
	}
}

// auditFields are the columns and indexes of @moderation("audit"):
// immutable decision and enforcement log.
func auditFields() ([]*ir.FieldDef, []ir.IndexDef) {
	empty := ""
	return []*ir.FieldDef{
		fielddef.Key(),
		fielddef.WithDefault(fielddef.Required("scopeId", "string", "Scope scope identifier; empty string for single-scope or platform-level actions."), &empty),
		fielddef.Required("decisionKind", "string", "dismiss, remove, restore, timeout, ban, escalate, or revoke_restriction."),
		fielddef.Required("actorId", "string", "Moderator subject who performed the action."),
		fielddef.Required("targetType", "string", "Type name of the moderated target table."),
		fielddef.Required("targetId", "string", "Key of the moderated target row, in wire form."),
		fielddef.Optional("restrictedPrincipalId", "string", "Principal subject restricted by timeout or ban, when applicable."),
		fielddef.Required("sanitizedReason", "string", "User-safe public or author-facing reason."),
		fielddef.Optional("internalReason", "string", "Private internal moderator note."),
		fielddef.Required("reportIds", jsonScalar, "JSON array of report IDs resolved by this decision."),
		fielddef.WithDefault(fielddef.Required("enforcedAt", dateTimeScalar, "When the decision was committed and enforced."), fielddef.Now()),
	}, []ir.IndexDef{
		{
			Keys: ir.IndexKeys("scopeId", "targetType", "targetId", "enforcedAt"),
			Name: "target",
		},
		{
			Keys: ir.IndexKeys("restrictedPrincipalId", "enforcedAt"),
			Name: "principal",
		},
	}
}

// escalationFields are the message fields of @queue() @moderation("escalations"):
// durable platform-safety escalation records with a frozen target snapshot.
func escalationFields() []*ir.FieldDef {
	empty := ""
	return []*ir.FieldDef{
		fielddef.Required("reportIds", jsonScalar, "JSON array of report IDs escalated to platform safety."),
		fielddef.WithDefault(fielddef.Required("scopeId", "string", "Originating scope scope identifier; empty string for single-scope."), &empty),
		fielddef.Required("targetType", "string", "Type name of the escalated target table."),
		fielddef.Required("targetId", "string", "Key of the escalated target row, in wire form."),
		fielddef.Required("targetSnapshot", jsonScalar, "Frozen JSON snapshot of the target row captured at escalation time."),
		fielddef.Required("escalatedBy", "string", "Moderator subject who escalated the item."),
		fielddef.Required("reason", "string", "Sanitized escalation reason."),
		fielddef.Optional("internalNote", "string", "Private internal escalation context."),
	}
}
