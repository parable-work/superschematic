// Package access expands a DB schema's per-record access declarations
// (D156) into ordinary fields, as the identity expansion does for the user
// model: an @audience table's audience columns, and the fields of the
// classes marked @accessGrants and @accessLog. The sql, orm and types
// generators emit the result as any table's, and sqlgen adds the trigger
// that keeps an @audience table's effective audience.
//
// It runs before the verification pass, so the pass reads the added fields
// as the table's own: an index, a view or a row rule may name them. Every
// field it adds carries ir.OriginAccess, so the schema writer can skip it
// and write the declaration instead.
package access

import (
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/loader/fielddef"
	ir "github.com/parable-work/superschematic/ir"
)

// Scalars the added fields use.
const (
	uuidScalar     = "Identity.UUID"
	dateTimeScalar = "Temporal.DateTime"
	sha256Scalar   = "Crypto.SHA256"
)

// Expand adds the fields of schema's access declarations: the audience
// columns of each @audience table that does not hold them yet, and the
// fields of an @accessGrants, @accessLog, @shareLinks or @invitations class
// that declares none. A
// field the author declared under a name the expansion would add is left
// for the verification pass to refuse. It returns the scalar names the
// added fields use, so the caller can hydrate any the schema did not
// already reference.
func Expand(schema *ir.Schema) []string {
	var used bool
	for _, td := range schema.AudienceTables() {
		if addAudience(td) {
			used = true
		}
		addAudienceIndex(td)
		fillAudienceQueue(schema, td.Audience.Queue)
	}
	if td := schema.AccessGrantsTable(); td != nil && len(td.Fields) == 0 {
		fillGrants(td)
		used = true
	}
	if td := schema.AccessLogTable(); td != nil && len(td.Fields) == 0 {
		fillLog(td)
		used = true
	}
	if td := schema.TeamMembersTable(); td != nil && len(td.Fields) == 0 {
		fillTeamMembers(td, schema.TeamTable())
		used = true
	}
	if td := schema.ShareLinksTable(); td != nil && len(td.Fields) == 0 {
		fillShareLinks(td)
		used = true
	}
	var emails bool
	if td := schema.InvitationsTable(); td != nil && len(td.Fields) == 0 {
		fillInvitations(td)
		used, emails = true, true
	}
	if !used {
		return nil
	}
	scalars := []string{uuidScalar, dateTimeScalar, sha256Scalar}
	if emails {
		scalars = append(scalars, ir.EmailScalar)
	}
	for _, name := range scalars {
		if schema.Scalars[name] == nil {
			schema.Scalars[name] = &ir.ScalarDef{Name: name}
		}
	}
	return scalars
}

// addAudience adds an @audience table's columns, each one it lacks, and
// reports whether it added one. A table that names one of them already
// keeps its own, which the verification pass refuses.
func addAudience(td *ir.TypeDef) bool {
	a := td.Audience
	defaultAudience := a.DefaultAudience()
	defaultAgents := a.DefaultAgents()
	followRole := ir.AgentsFollowRole
	fields := []*ir.FieldDef{
		{
			Name:     ir.AudienceField,
			Comment:  "Who may see the row: everyone, private (its owner alone), named (its owner and audienceNamed) or inherit (what its parent sees) (D156).",
			TypeRef:  ir.TypeRef{Name: "string"},
			Required: true,
			Default:  &defaultAudience,
		},
		{
			Name:    ir.AudienceNamedField,
			Comment: "The principals a named row is visible to beside its owner, by their ids.",
			TypeRef: ir.TypeRef{Name: uuidScalar, IsArray: true},
		},
		{
			Name:     ir.AgentAccessField,
			Comment:  "What an agent run may do with the row: followRole, readOnly or none.",
			TypeRef:  ir.TypeRef{Name: "string"},
			Required: true,
			Default:  &defaultAgents,
		},
		{
			Name:    ir.EffectiveAudienceField,
			Comment: "The principals the row is visible to, by their ids, or null for everyone: the audience resolved, which a trigger keeps.",
			TypeRef: ir.TypeRef{Name: uuidScalar, IsArray: true},
		},
		{
			Name:     ir.EffectiveAgentsField,
			Comment:  "What an agent run may do with the row, resolved through its parent, which a trigger keeps.",
			TypeRef:  ir.TypeRef{Name: "string"},
			Required: true,
			Default:  &followRole,
		},
	}
	switch {
	case a.Public:
		// NULL is the public here, and everyone is the reserved id of the
		// members (#1360).
		fields[0].Comment = "Who may see the row: public (anyone, signed in or not), everyone (every signed-in caller who is no guest), private (its owner alone), named (its owner and those its lists name) or inherit (what its parent sees) (#1360)."
		fields[3].Comment = "The principals the row is visible to, by their ids, or null for the public: the audience resolved, which a trigger keeps. " + ir.MembersPrincipal + " is every signed-in caller who is no guest (#1360)."
	case a.Members():
		// Here a trigger writes no null, and everyone is the reserved id.
		fields[0].Comment = "Who may see the row: everyone (every signed-in caller who is no guest), private (its owner alone), named (its owner and those its lists name) or inherit (what its parent sees, and those its lists name) (#1360)."
		fields[3].Comment = "The principals the row is visible to, by their ids: the audience resolved, which a trigger keeps. " + ir.MembersPrincipal + " is every signed-in caller who is no guest (#1360)."
	}
	fields = append(fields, levelFields(a)...)
	added := false
	for _, fd := range fields {
		if hasField(td, fd.Name) {
			continue
		}
		fd.Origin = ir.OriginAccess
		td.Fields = append(td.Fields, fd)
		added = true
	}
	return added
}

// levelFields are the columns of an @audience with levels (#1324): the
// level everyone holds, and for each level after the first the principals a
// row names at it and the resolved ones who hold it.
func levelFields(a *ir.AudienceDef) []*ir.FieldDef {
	if len(a.Levels) == 0 {
		return nil
	}
	read := ir.LevelRead
	fields := []*ir.FieldDef{{
		Name:     ir.AudienceEveryoneField,
		Comment:  "What every principal may do with a row whose audience is everyone: " + strings.Join(a.Levels, ", ") + " (#1324).",
		TypeRef:  ir.TypeRef{Name: "string"},
		Required: true,
		Default:  &read,
	}}
	for _, level := range a.Levels[1:] {
		fields = append(fields,
			&ir.FieldDef{
				Name:    ir.NamedField(level),
				Comment: "The principals a row that is named, or everyone, lets " + level + " it beside its owner, by their ids (#1324).",
				TypeRef: ir.TypeRef{Name: uuidScalar, IsArray: true},
			},
			&ir.FieldDef{
				Name:    ir.EffectiveField(level),
				Comment: resolvedComment(a, level),
				TypeRef: ir.TypeRef{Name: uuidScalar, IsArray: true},
			})
	}
	return fields
}

// resolvedComment says what the resolved list of level holds. No row of a
// table with Public or Links lets everyone, the signed-out among them, past
// read.
func resolvedComment(a *ir.AudienceDef, level string) string {
	if a.Members() {
		return "The principals who may " + level + " the row, by their ids: the level resolved, which a trigger keeps. " + ir.MembersPrincipal + " is every signed-in caller who is no guest (#1360)."
	}
	return "The principals who may " + level + " the row, by their ids, or null for everyone: the level resolved, which a trigger keeps."
}

// AudienceIndexName is the purpose of the index over an @audience table's
// effective audience: idx_<table>_effective_audience.
const AudienceIndexName = "effective_audience"

// addAudienceIndex gives an @audience table a GIN index over its
// effective audience, which serves a read's overlap of the column with
// the caller's ids (D156), unless the table has one of that name. SQLite,
// whose audience is a JSON array, builds none (sqlmigrate's model drops
// it).
//
// A table whose @audience names a queue gets a second, over its
// inheritFrom and its key, idx_<table>_audience_parent, which serves the
// queue's worker's batches of one parent's rows in key order (#734).
func addAudienceIndex(td *ir.TypeDef) {
	has := func(name string) bool {
		return slices.ContainsFunc(td.Indexes, func(idx ir.IndexDef) bool { return idx.Name == name })
	}
	if !has(AudienceIndexName) {
		td.Indexes = append(td.Indexes, ir.IndexDef{Keys: ir.IndexKeys(ir.EffectiveAudienceField), Name: AudienceIndexName, Method: ir.IndexMethodGIN, Origin: ir.OriginAccess})
	}
	// Each later level's resolved list is compared as the first is (#1324).
	a := td.Audience
	for i, level := range a.Levels {
		if name := codegen.ToSnakeCase(ir.EffectiveField(level)); i > 0 && !has(name) {
			td.Indexes = append(td.Indexes, ir.IndexDef{Keys: ir.IndexKeys(ir.EffectiveField(level)), Name: name, Method: ir.IndexMethodGIN, Origin: ir.OriginAccess})
		}
	}
	if a.Queue == "" || a.InheritFrom == "" || has(AudienceParentIndexName) {
		return
	}
	for _, fd := range td.Fields {
		if fd != nil && fd.Key {
			td.Indexes = append(td.Indexes, ir.IndexDef{Keys: ir.IndexKeys(a.InheritFrom, fd.Name), Name: AudienceParentIndexName, Origin: ir.OriginAccess})
			return
		}
	}
}

// AudienceParentIndexName is the purpose of the index over the
// inheritFrom and the key of an @audience table that names a queue.
const AudienceParentIndexName = "audience_parent"

// fillAudienceQueue gives the queue class an @audience declaration names
// the fields of its message, when it is a @queue class of the schema that
// declares none (#734). A parent keeps one ready message per table that
// inherits from it, however many changes it takes before a worker claims
// it, and one claim at a time, so two workers never resolve one parent's
// rows at once (D80's key).
func fillAudienceQueue(schema *ir.Schema, queue string) {
	td := schema.Types[queue]
	if queue == "" || td == nil || td.Queue == nil || len(td.Fields) > 0 {
		return
	}
	td.Fields = []*ir.FieldDef{
		{Name: ir.AudienceResolveTableField, Description: "The table whose rows inherit their audience from the parent, by its type's name.", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Origin: ir.OriginAccess},
		{Name: ir.AudienceResolveParentField, Description: "The parent row's key as the database writes it as text.", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Origin: ir.OriginAccess},
	}
	q := td.Queue
	if q.Key == "" && len(q.Keys) == 0 {
		q.Keys = slices.Clone(ir.AudienceResolveFields)
		if q.OnDuplicate == "" {
			q.OnDuplicate = ir.QueueOnDuplicateSkip
		}
		q.Serialize = true
	}
}

// fillGrants fills an @accessGrants class's fields: one row per grant.
func fillGrants(td *ir.TypeDef) {
	td.Fields = []*ir.FieldDef{
		fielddef.Key(),
		fielddef.Required(ir.AccessGrantHolderField, uuidScalar, "The principal the grant lets reach rows: a party's or an agent run's id."),
		fielddef.Required(ir.AccessGrantHolderKindField, "string", "The kind of that principal: party or agent."),
		fielddef.Required(ir.AccessGrantRoleField, "string", "The name of the role, a row of the UserRole table, whose permissions the holder acts with and whose reaches say which rows beside the target it reaches."),
		fielddef.Required(ir.AccessGrantTargetTypeField, "string", "The table of the target row, by its type's name."),
		fielddef.Required(ir.AccessGrantTargetIDField, uuidScalar, "The target row's key."),
		fielddef.Required(ir.AccessGrantStartsAtField, dateTimeScalar, "When the grant starts."),
		fielddef.Optional(ir.AccessGrantEndsAtField, dateTimeScalar, "When the grant ends; null for no date."),
		fielddef.Optional(ir.AccessGrantEndsWhenFieldField, "string", "The target's field whose state ends the grant; null for no such end."),
		fielddef.Optional(ir.AccessGrantEndsWhenStateField, "string", "The state of that field that ends the grant."),
		fielddef.Optional(ir.AccessGrantRevokedAtField, dateTimeScalar, "When the grant was revoked."),
		{
			Name:    ir.AccessGrantTokenHashField,
			Comment: "The SHA-256 of the token the holder presents, which only the holder has; null for a grant resolved another way.",
			TypeRef: ir.TypeRef{Name: sha256Scalar},
			Unique:  true,
		},
		fielddef.Required(ir.AccessGrantCreatedAtField, dateTimeScalar, ""),
		fielddef.Optional(ir.AccessGrantCreatedByField, uuidScalar, "Who made the grant."),
	}
	for _, fd := range td.Fields {
		fd.Origin = ir.OriginAccess
	}
	td.Indexes = append(td.Indexes,
		ir.IndexDef{Keys: ir.IndexKeys(ir.AccessGrantHolderField), Name: "holder", Origin: ir.OriginAccess},
		ir.IndexDef{Keys: ir.IndexKeys(ir.AccessGrantTargetTypeField, ir.AccessGrantTargetIDField), Name: "target", Origin: ir.OriginAccess},
	)
}

// fillLog fills an @accessLog class's fields: one row per access it
// records.
func fillLog(td *ir.TypeDef) {
	td.Fields = []*ir.FieldDef{
		fielddef.Key(),
		fielddef.Required(ir.AccessLogAtField, dateTimeScalar, "When the access happened."),
		fielddef.Required(ir.AccessLogKindField, "string", "What happened: reveal, agentRead, keyCall or grantCall."),
		fielddef.Optional(ir.AccessLogPrincipalField, "string", "The subject of the principal that acted."),
		fielddef.Optional(ir.AccessLogPrincipalKindField, "string", "Its kind: user, party or agent."),
		fielddef.Optional(ir.AccessLogActingForField, "string", "The subject the principal acted for; null when it acted for itself."),
		fielddef.Optional(ir.AccessLogCredentialField, "string", "The API key's or the grant's id the call came with; null for a session."),
		fielddef.Optional(ir.AccessLogOperationField, "string", "The operation the call ran."),
		fielddef.Optional(ir.AccessLogTargetTypeField, "string", "The table of the row read."),
		fielddef.Optional(ir.AccessLogTargetIDField, "string", "The key of the row read."),
		fielddef.Optional(ir.AccessLogFieldField, "string", "The field revealed."),
	}
	for _, fd := range td.Fields {
		fd.Origin = ir.OriginAccess
	}
	td.Indexes = append(td.Indexes,
		ir.IndexDef{Keys: ir.IndexKeys(ir.AccessLogAtField), Name: "at", Origin: ir.OriginAccess},
		ir.IndexDef{Keys: ir.IndexKeys(ir.AccessLogPrincipalField, ir.AccessLogAtField), Name: "principal", Origin: ir.OriginAccess},
	)
}

// fillShareLinks fills a @shareLinks class's fields (#1360): one row per
// link to a row, which a request finds by its token's hash and a row's
// owner by its target.
func fillShareLinks(td *ir.TypeDef) {
	td.Fields = []*ir.FieldDef{
		fielddef.Key(),
		fielddef.Required(ir.ShareLinkTargetTypeField, "string", "The table of the row the link opens, by its type's name."),
		fielddef.Required(ir.ShareLinkTargetIDField, uuidScalar, "The row's key."),
		fielddef.Required(ir.ShareLinkLevelField, "string", "What the link lets its bearer do with the row: one of its table's levels."),
		fielddef.Optional(ir.ShareLinkEndsAtField, dateTimeScalar, "When the link ends; null for no date."),
		fielddef.Optional(ir.ShareLinkRevokedAtField, dateTimeScalar, "When the link was revoked."),
		{
			Name:     ir.ShareLinkTokenHashField,
			Comment:  "The SHA-256 of the link's token, which only its bearers have.",
			TypeRef:  ir.TypeRef{Name: sha256Scalar},
			Required: true,
			Unique:   true,
		},
		fielddef.Required(ir.ShareLinkCreatedByField, uuidScalar, "Who made the link."),
		fielddef.Required(ir.ShareLinkCreatedAtField, dateTimeScalar, "When it was made."),
	}
	for _, fd := range td.Fields {
		fd.Origin = ir.OriginAccess
	}
	td.Indexes = append(td.Indexes,
		ir.IndexDef{Keys: ir.IndexKeys(ir.ShareLinkTargetTypeField, ir.ShareLinkTargetIDField), Name: "target", Origin: ir.OriginAccess},
	)
}

// fillInvitations fills an @invitations class's fields (#1360): one row per
// address invited to a row. A row and an address have one invitation open
// at a time, so two people who invite one address at once make one.
func fillInvitations(td *ir.TypeDef) {
	td.Fields = []*ir.FieldDef{
		fielddef.Key(),
		fielddef.Required(ir.InvitationEmailField, ir.EmailScalar, "The invited address, normalized as a login is."),
		fielddef.Required(ir.InvitationTargetTypeField, "string", "The table of the row shared, by its type's name."),
		fielddef.Required(ir.InvitationTargetIDField, uuidScalar, "The row's key."),
		fielddef.Required(ir.InvitationLevelField, "string", "What the person may do with the row: one of its table's levels."),
		fielddef.Required(ir.InvitationInvitedByField, uuidScalar, "Who invited them."),
		fielddef.Required(ir.InvitationCreatedAtField, dateTimeScalar, "When they were invited."),
		fielddef.Optional(ir.InvitationEndsAtField, dateTimeScalar, "When the invitation can no longer be claimed; null for no date."),
		fielddef.Optional(ir.InvitationAcceptedAtField, dateTimeScalar, "When the person claimed it."),
		fielddef.Optional(ir.InvitationAcceptedByField, uuidScalar, "The user who claimed it."),
		fielddef.Optional(ir.InvitationRevokedAtField, dateTimeScalar, "When the invitation was revoked."),
	}
	for _, fd := range td.Fields {
		fd.Origin = ir.OriginAccess
	}
	column := codegen.ToSnakeCase
	td.Indexes = append(td.Indexes,
		ir.IndexDef{
			Keys: ir.IndexKeys(ir.InvitationTargetTypeField, ir.InvitationTargetIDField, ir.InvitationEmailField), Name: "open", Unique: true,
			Where: column(ir.InvitationAcceptedAtField) + " IS NULL AND " + column(ir.InvitationRevokedAtField) + " IS NULL", Origin: ir.OriginAccess,
		},
		ir.IndexDef{Keys: ir.IndexKeys(ir.InvitationTargetTypeField, ir.InvitationTargetIDField), Name: "target", Origin: ir.OriginAccess},
		ir.IndexDef{Keys: ir.IndexKeys(ir.InvitationEmailField), Name: "email", Origin: ir.OriginAccess},
	)
}

// fillTeamMembers fills a @teamMembers class's fields (#735, #809): one row
// per member of a team, a user or another team. team is a required to-one
// relation to the @team table with ON DELETE CASCADE whose SQL column stays
// "team", so views name it teamId, nested routes sit under teams/{teamId}/members,
// and deleting a team cascades its memberships. A team holds a member once,
// and the authenticator's read of a caller's teams, which starts from the
// caller's own id and steps from each team to the teams it is a member
// of, reads the member index.
func fillTeamMembers(td, team *ir.TypeDef) {
	teamField := fielddef.Required(ir.TeamMemberTeamField, uuidScalar, "The team, a row of the @team table, by its key.")
	if team != nil {
		teamField = &ir.FieldDef{
			Name:     ir.TeamMemberTeamField,
			SQLName:  ir.TeamMemberTeamField,
			Comment:  "The team, a row of the @team table.",
			TypeRef:  ir.TypeRef{Name: team.Name},
			Required: true,
			Relation: &ir.RelationDef{Type: team.Name, OnDelete: "CASCADE"},
		}
	}
	td.Fields = []*ir.FieldDef{
		fielddef.Key(),
		teamField,
		fielddef.Required(ir.TeamMemberMemberField, uuidScalar, "The member: a user's id, or another team's, which nests that team in this one."),
		fielddef.Required(ir.TeamMemberCreatedAtField, dateTimeScalar, "When the member joined."),
	}
	for _, fd := range td.Fields {
		fd.Origin = ir.OriginAccess
	}
	td.Indexes = append(td.Indexes,
		ir.IndexDef{Keys: ir.IndexKeys(ir.TeamMemberTeamField, ir.TeamMemberMemberField), Name: "membership", Unique: true, Origin: ir.OriginAccess},
		ir.IndexDef{Keys: ir.IndexKeys(ir.TeamMemberMemberField), Name: "member", Origin: ir.OriginAccess},
	)
}

func hasField(td *ir.TypeDef, name string) bool {
	for _, fd := range td.Fields {
		if fd != nil && fd.Name == name {
			return true
		}
	}
	return false
}

// ExpandExternal adds the audience columns to each @audience table of
// another service the schema reads (a DB dependency's, which a @source
// view names), and the fields of its @accessGrants, @accessLog and
// @teamMembers classes, as the dependency's own load adds them, so a view
// may hold them: an API's list of the grants or of the access log is a
// @tableOperation over such a view. databases, when supplied, are the
// loaded dependency DB schemas used to resolve a @teamMembers class's
// @team relation target when the @team class itself was not flattened into
// types.
func ExpandExternal(types map[string]*ir.TypeDef, databases ...*ir.Schema) {
	// Collect keys first so adding a missing @team entry to types never
	// mutates the map during iteration.
	keys := slices.Sorted(maps.Keys(types))
	for _, key := range keys {
		td := types[key]
		if td == nil {
			continue
		}
		if td.Audience != nil {
			addAudience(td)
		}
		if td.AccessGrants != nil && len(td.Fields) == 0 {
			fillGrants(td)
		}
		if td.AccessLog != nil && len(td.Fields) == 0 {
			fillLog(td)
		}
		if td.ShareLinks != nil && len(td.Fields) == 0 {
			fillShareLinks(td)
		}
		if td.Invitations != nil && len(td.Fields) == 0 {
			fillInvitations(td)
		}
		if td.TeamMembers != nil && len(td.Fields) == 0 {
			team := externalTeamTable(key, types, databases)
			fillTeamMembers(td, team)
		}
	}
}

// externalTeamTable finds the @team table of the service that owns the
// external @teamMembers entry at key ("service.Type"), checking loaded
// dependency databases first (and recording the @team type in types so
// @source relation-key checks can read its key type), then types itself.
func externalTeamTable(key string, types map[string]*ir.TypeDef, databases []*ir.Schema) *ir.TypeDef {
	service := ""
	if dot := strings.LastIndex(key, "."); dot >= 0 {
		service = key[:dot]
	}
	for _, db := range databases {
		if db == nil {
			continue
		}
		if service != "" && db.Name != service {
			continue
		}
		if team := db.TeamTable(); team != nil {
			targetKey := team.Name
			if service != "" {
				targetKey = service + "." + team.Name
			}
			if types[targetKey] == nil {
				types[targetKey] = team
			}
			return team
		}
	}
	prefix := ""
	if service != "" {
		prefix = service + "."
	}
	for _, otherKey := range slices.Sorted(maps.Keys(types)) {
		other := types[otherKey]
		if other == nil || other.Team == nil {
			continue
		}
		if prefix == "" && !strings.Contains(otherKey, ".") {
			return other
		}
		if prefix != "" && strings.HasPrefix(otherKey, prefix) {
			return other
		}
	}
	return nil
}
