// Package tenancy expands a DB schema's row-level multi-tenancy declarations
// (#923) before verification: applying tenancy.defaultScoped to eligible DB
// tables, filling the @tenantMembers membership table's fields and indexes,
// and propagating TenantScoped to companion and feature tables (references,
// attachments, behavior sub-tables, search indexes, access/team tables, and
// queues).
//
// It runs in the loader after search.Expand and before verify.Run so
// verification checks the expanded schema uniformly. Every field and index
// added to @tenantMembers carries ir.OriginTenancy, so the schema writer can
// skip them and write the @tenantMembers declaration instead.
package tenancy

import (
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/loader/fielddef"
	ir "github.com/parable-work/superschematic/ir"
)

// Scalars the added @tenantMembers fields use.
const (
	uuidScalar     = "Identity.UUID"
	dateTimeScalar = "Temporal.DateTime"
)

// Expand applies row-level multi-tenancy expansion to schema when schema is a
// DB schema that uses tenancy. It returns the scalar names any added fields
// reference so the loader can hydrate them from the registry.
func Expand(schema *ir.Schema) []string {
	if schema == nil || schema.Kind != ir.SchemaKindDB || !hasTenancy(schema) {
		return nil
	}
	names := slices.Sorted(maps.Keys(schema.Types))

	// Step A: apply tenancy.defaultScoped to user-authored DB tables unless
	// excluded or governed by companion-table propagation in Step C.
	if schema.Tenancy != nil && schema.Tenancy.DefaultScoped {
		bases := codegen.BaseTypeNames(schema)
		for _, name := range names {
			td := schema.Types[name]
			if !eligibleForDefaultScoped(td, bases) {
				continue
			}
			td.TenantScoped = true
		}
	}

	// Step B: fill @tenantMembers when present alongside a @tenant table.
	usedScalars := false
	tenant := schema.TenantTable()
	if members := schema.TenantMembersTable(); members != nil && tenant != nil && len(members.Fields) == 0 {
		fillTenantMembers(members, tenant, schema.UserTable())
		usedScalars = true
	}

	// Step C: propagate TenantScoped to loader-expanded companion and feature
	// tables.
	anySearchableScoped := false
	for _, std := range schema.SearchableTables() {
		if std != nil && std.TenantScoped {
			anySearchableScoped = true
			break
		}
	}
	for _, name := range names {
		td := schema.Types[name]
		if td == nil || td.TenantGlobal || td.Erasure != nil {
			continue
		}
		switch {
		case td.RowTable != nil:
			// <Parent>Attachments, <Parent>References and
			// <Parent>MentionedPeople from rowrefs.Expand.
			if parent := schema.Types[td.RowTable.Row]; parent != nil && parent.TenantScoped {
				td.TenantScoped = true
			}
		case td.BehaviorTable != nil:
			// Behavior sub-tables and shared behavior tables (e.g. Numbering).
			if parent := schema.Types[td.BehaviorTable.Row]; parent != nil && parent.TenantScoped {
				td.TenantScoped = true
			}
		case td.Origin == ir.OriginSearch && td.SearchIndex:
			// SearchIndex and EnvironmentSearchIndex from search.Expand.
			if anySearchableScoped {
				td.TenantScoped = true
			}
		case td.AccessGrants != nil || td.AccessLog != nil || td.Team != nil || td.TeamMembers != nil || td.ShareLinks != nil || td.Invitations != nil:
			if tenant != nil {
				td.TenantScoped = true
			}
		case td.Queue != nil:
			if td.BehaviorQueue != nil {
				if owner := schema.Types[td.BehaviorQueue.Row]; owner != nil && owner.TenantScoped {
					td.TenantScoped = true
				}
			} else if schema.Tenancy != nil && schema.Tenancy.DefaultScoped {
				td.TenantScoped = true
			} else if slices.ContainsFunc(schema.MentionsTables(), func(owner *ir.TypeDef) bool {
				return owner.TenantScoped && owner.Mentions.Queue == td.Name
			}) {
				// A mention's message is read back into its row's tenant
				// (#1348).
				td.TenantScoped = true
			}
		}
	}

	if !usedScalars {
		return nil
	}
	scalars := []string{uuidScalar, dateTimeScalar}
	if schema.Scalars == nil {
		schema.Scalars = map[string]*ir.ScalarDef{}
	}
	for _, name := range scalars {
		if schema.Scalars[name] == nil {
			schema.Scalars[name] = &ir.ScalarDef{Name: name}
		}
	}
	return scalars
}

// ExpandPostVerify propagates tenancy flags onto tables added after
// verification (versiongraph.Expand and identity.Expand). Both expanders
// also set these flags directly; ExpandPostVerify ensures consistency when
// invoked from the loader pipeline.
func ExpandPostVerify(schema *ir.Schema) {
	if schema == nil || schema.Kind != ir.SchemaKindDB || !hasTenancy(schema) {
		return
	}
	// Version graph tables: if a graph's root or any member is TenantScoped,
	// its generated ref/commit/patch/release/snapshot/released tables are
	// TenantScoped too.
	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		root := schema.Types[name]
		if root == nil || root.VersionGraph == nil {
			continue
		}
		scoped := root.TenantScoped
		var members []*ir.TypeDef
		for _, mname := range slices.Sorted(maps.Keys(schema.Types)) {
			m := schema.Types[mname]
			if m != nil && m.GraphMember != nil && m.GraphMember.Graph == root.Name {
				members = append(members, m)
				if m.TenantScoped {
					scoped = true
				}
			}
		}
		if !scoped {
			continue
		}
		prefix := root.VersionGraphName()
		for _, suffix := range []string{"Ref", "Commit", "Patch", "Release", "SnapshotEntry"} {
			if td := schema.Types[prefix+suffix]; td != nil && td.Origin == ir.OriginVersionGraph && !td.TenantGlobal {
				td.TenantScoped = true
			}
		}
		for _, m := range members {
			if td := schema.Types[m.Name+"Released"]; td != nil && td.Origin == ir.OriginVersionGraph && !td.TenantGlobal {
				td.TenantScoped = true
			}
		}
	}

	// Identity tables: UserRoleGrant and UserRoleProposal are tenant-scoped
	// when the schema declares @tenant or @tenantMembers, while User,
	// UserRole, Session, UserCredential, UserApiKey, and OAuth* stay global.
	if user := schema.UserTable(); user != nil && schema.HasTenancy() {
		if !user.TenantScoped {
			user.TenantGlobal = true
		}
		if role := schema.UserRoleTable(); role != nil && !role.TenantScoped {
			role.TenantGlobal = true
		}
		scopeGrants := schema.TenantMembersTable() != nil || schema.TenantTable() != nil
		for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
			td := schema.Types[name]
			if td == nil || td.Origin != ir.OriginIdentity {
				continue
			}
			if scopeGrants && (td.Name == ir.IdentityRoleGrantTable || td.Name == ir.IdentityRoleProposalTable) {
				td.TenantScoped = true
				td.TenantGlobal = false
			} else if !td.TenantScoped {
				td.TenantGlobal = true
			}
		}
	}
}

// ExpandExternal fills @tenantMembers classes of external DB dependencies
// flattened into types for cross-service @source views, mirroring
// access.ExpandExternal.
func ExpandExternal(types map[string]*ir.TypeDef, databases ...*ir.Schema) {
	keys := slices.Sorted(maps.Keys(types))
	for _, key := range keys {
		td := types[key]
		if td == nil || td.TenantMembers == nil || len(td.Fields) > 0 {
			continue
		}
		tenant, user := externalTenantAndUserTables(key, types, databases)
		if tenant != nil {
			fillTenantMembers(td, tenant, user)
		}
	}
}

func externalTenantAndUserTables(key string, types map[string]*ir.TypeDef, databases []*ir.Schema) (tenant, user *ir.TypeDef) {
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
		if t := db.TenantTable(); t != nil {
			targetKey := t.Name
			if service != "" {
				targetKey = service + "." + t.Name
			}
			if types[targetKey] == nil {
				types[targetKey] = t
			}
			u := db.UserTable()
			if u != nil {
				uKey := u.Name
				if service != "" {
					uKey = service + "." + u.Name
				}
				if types[uKey] == nil {
					types[uKey] = u
				}
			}
			return t, u
		}
	}
	prefix := ""
	if service != "" {
		prefix = service + "."
	}
	for otherKey, other := range types {
		if other == nil {
			continue
		}
		matches := (prefix == "" && !strings.Contains(otherKey, ".")) || (prefix != "" && strings.HasPrefix(otherKey, prefix))
		if !matches {
			continue
		}
		if other.Tenant != nil && tenant == nil {
			tenant = other
		}
		if other.User != nil && user == nil {
			user = other
		}
	}
	return tenant, user
}

func hasTenancy(schema *ir.Schema) bool {
	if schema.HasTenancy() {
		return true
	}
	for _, td := range schema.Types {
		if td != nil && (td.Tenant != nil || td.TenantMembers != nil || td.TenantScoped) {
			return true
		}
	}
	return false
}

func eligibleForDefaultScoped(td *ir.TypeDef, bases map[string]bool) bool {
	if td == nil || td.Role != ir.RoleDBTable {
		return false
	}
	if td.JsonField || td.IsTrait || bases[td.Name] || td.Projection != nil || td.Queue != nil {
		return false
	}
	if td.Tenant != nil || td.TenantMembers != nil || td.TenantGlobal || td.Erasure != nil {
		return false
	}
	if td.User != nil || td.UserRole != nil || td.Origin == ir.OriginIdentity {
		return false
	}
	// Companion tables created by prior expanders are scoped from their
	// parent/source tables in Step C rather than unconditionally here.
	if td.RowTable != nil || td.BehaviorTable != nil || td.SearchIndex {
		return false
	}
	switch td.Origin {
	case ir.OriginReferences, ir.OriginAttachments, ir.OriginMentions, ir.OriginBehavior, ir.OriginSearch, ir.OriginVersionGraph:
		return false
	}
	return true
}

// fillTenantMembers populates a @tenantMembers class with its key, tenant
// relation, user relation (or Identity.UUID when no User table exists),
// timestamps, and membership indexes, all tagged with ir.OriginTenancy.
func fillTenantMembers(td, tenant, user *ir.TypeDef) {
	tenantField := &ir.FieldDef{
		Name:     ir.TenantMemberTenantField,
		SQLName:  ir.TenantIDColumn,
		Comment:  "The tenant, a row of the @tenant table.",
		TypeRef:  ir.TypeRef{Name: tenant.Name},
		Required: true,
		Relation: &ir.RelationDef{Type: tenant.Name, OnDelete: "CASCADE"},
	}
	userField := &ir.FieldDef{
		Name:     ir.TenantMemberUserField,
		SQLName:  "user_id",
		Comment:  "The user's id belonging to the tenant.",
		TypeRef:  ir.TypeRef{Name: uuidScalar},
		Required: true,
	}
	if user != nil {
		userField = &ir.FieldDef{
			Name:     ir.TenantMemberUserField,
			SQLName:  "user_id",
			Comment:  "The user belonging to the tenant.",
			TypeRef:  ir.TypeRef{Name: user.Name},
			Required: true,
			Relation: &ir.RelationDef{Type: user.Name, OnDelete: "CASCADE"},
		}
	}
	td.Fields = []*ir.FieldDef{
		fielddef.Key(),
		tenantField,
		userField,
		fielddef.Required(ir.TenantMemberCreatedAtField, dateTimeScalar, "When the membership was created."),
		fielddef.Optional(ir.TenantMemberRevokedAtField, dateTimeScalar, "When the membership was revoked."),
	}
	if td.TenantMembers.Guests {
		no := "false"
		td.Fields = append(td.Fields, fielddef.WithDefault(fielddef.Required(ir.TenantMemberGuestField, "boolean",
			"Whether the member is a guest, who sees what names them and what is public, and nothing shared with everyone (#1360)."), &no))
	}
	for _, fd := range td.Fields {
		fd.Origin = ir.OriginTenancy
	}
	hasIndex := func(name string) bool {
		return slices.ContainsFunc(td.Indexes, func(idx ir.IndexDef) bool { return idx.Name == name })
	}
	if !hasIndex("membership") {
		td.Indexes = append(td.Indexes, ir.IndexDef{
			Keys:   ir.IndexKeys(ir.TenantMemberTenantField, ir.TenantMemberUserField),
			Name:   "membership",
			Unique: true,
			Origin: ir.OriginTenancy,
		})
	}
	if !hasIndex("user") {
		td.Indexes = append(td.Indexes, ir.IndexDef{
			Keys:   ir.IndexKeys(ir.TenantMemberUserField),
			Name:   "user",
			Origin: ir.OriginTenancy,
		})
	}
}
