package verify

import (
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// validIssuerClaim accepts standard and namespaced JWT/OIDC claim names
// without whitespace or delimiter characters.
var validIssuerClaim = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.:/-]*$`)

// checkTenancy verifies row-level multi-tenancy declarations (#923) across
// DB and API schemas after tenancy.Expand has run.
func checkTenancy(schema *ir.Schema, in Input, r *Result) {
	if schema == nil {
		return
	}
	switch schema.Kind {
	case ir.SchemaKindDB:
		checkDBTenancy(schema, r)
	case ir.SchemaKindAPI:
		checkNonDBTenancyMarkers(schema, r)
		checkAPITenancy(schema, in, r)
	default:
		checkNonDBTenancyMarkers(schema, r)
	}
}

func checkNonDBTenancyMarkers(schema *ir.Schema, r *Result) {
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td == nil {
			continue
		}
		if td.Tenant != nil || td.TenantMembers != nil || td.TenantScoped || td.TenantGlobal {
			r.errorf(td.Owner, "%s: @tenant, @tenantMembers, @tenantScoped and @tenantGlobal are only allowed in DB schemas (this schema has kind %s)", td.Name, schema.Kind)
		}
	}
}

func checkDBTenancy(schema *ir.Schema, r *Result) {
	bases := codegen.BaseTypeNames(schema)
	var tenants, members, scoped []*ir.TypeDef
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td == nil {
			continue
		}
		if td.Tenant != nil {
			tenants = append(tenants, td)
		}
		if td.TenantMembers != nil {
			members = append(members, td)
		}
		if td.TenantScoped {
			scoped = append(scoped, td)
		}
	}

	if len(tenants) > 1 {
		names := make([]string, len(tenants))
		for i, td := range tenants {
			names[i] = td.Name
		}
		r.errorf(tenants[1].Owner, "@tenant marks %s; at most one @tenant table per DB schema", strings.Join(names, " and "))
	}
	if len(members) > 1 {
		names := make([]string, len(members))
		for i, td := range members {
			names[i] = td.Name
		}
		r.errorf(members[1].Owner, "@tenantMembers marks %s; at most one @tenantMembers table per DB schema", strings.Join(names, " and "))
	}

	if len(tenants) == 0 && (len(scoped) > 0 || len(members) > 0 || schema.Tenancy != nil) {
		owner := ""
		switch {
		case len(members) > 0:
			owner = members[0].Owner
		case len(scoped) > 0:
			owner = scoped[0].Owner
		}
		r.errorf(owner, "%s: multi-tenancy requires exactly one @tenant table in the DB schema", schema.Name)
	}

	if schema.Tenancy != nil && schema.Tenancy.Table != "" && len(tenants) == 1 && tenants[0].Name != schema.Tenancy.Table {
		r.errorf(tenants[0].Owner, "tenancy.table is %q, which does not match the @tenant table %s", schema.Tenancy.Table, tenants[0].Name)
	}

	for _, td := range tenants {
		checkTenantTable(schema, td, bases, r)
	}
	for _, td := range members {
		checkTenantMembersTable(td, bases, r)
	}

	// Cross-tenant relation check: a non-tenant-scoped (global) DB table may
	// not hold a to-one foreign key into a @tenantScoped table. Relations
	// between two @tenantScoped tables are allowed (compiled to composite
	// same-tenant foreign keys in sqlgen).
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td == nil || td.Role != ir.RoleDBTable || td.JsonField || td.Projection != nil || bases[td.Name] {
			continue
		}
		if td.TenantScoped || td.Tenant != nil || td.TenantMembers != nil {
			continue
		}
		for _, fd := range td.Fields {
			if fd == nil || fd.TypeRef.IsArray || fd.TypeRef.IsMap || fd.JsonField {
				continue
			}
			targetName := ""
			if fd.Relation != nil {
				targetName = fd.Relation.Type
				if targetName == "" {
					targetName = fd.TypeRef.Name
				}
			} else if sqlutil.IsTableRelation(schema, fd) {
				targetName = fd.TypeRef.Name
			}
			if targetName == "" {
				continue
			}
			target := schema.Types[targetName]
			if target != nil && target.Role == ir.RoleDBTable && !target.JsonField && target.TenantScoped {
				r.errorf(td.Owner, "%s.%s: non-tenant-scoped table %s may not reference @tenantScoped table %s; mark %s @tenantScoped or remove the cross-tenant relation", td.Name, fd.Name, td.Name, target.Name, td.Name)
			}
		}
	}

	// Global User identity check: when @tenantMembers or UserRole is used with
	// tenancy, User must stay global so one user can belong to multiple
	// tenants and hold per-tenant role grants.
	if user := schema.UserTable(); user != nil && user.TenantScoped {
		if len(members) > 0 || (len(tenants) > 0 && schema.UserRoleTable() != nil) {
			r.errorf(user.Owner, "%s: User table must not be @tenantScoped when @tenantMembers or UserRole is declared; global user identity is required for multi-tenant membership", user.Name)
		}
	}
}

func checkTenantTable(schema *ir.Schema, td *ir.TypeDef, bases map[string]bool, r *Result) {
	if td.Role != ir.RoleDBTable || td.JsonField || td.Projection != nil || bases[td.Name] {
		r.errorf(td.Owner, "@tenant on %s: @tenant must mark a concrete DB table class", td.Name)
		return
	}
	var keys []*ir.FieldDef
	for _, fd := range td.Fields {
		if fd != nil && fd.Key {
			keys = append(keys, fd)
		}
	}
	switch len(keys) {
	case 0:
		if idField := fieldNamed(td, "id"); idField != nil && !isUUIDKeyField(schema, idField) {
			r.errorf(td.Owner, "@tenant on %s: key field %s has type %s; a @tenant table's key must be UUID or Identity.UUID for Postgres RLS", td.Name, idField.Name, typeRefString(idField.TypeRef))
		}
	case 1:
		if !isUUIDKeyField(schema, keys[0]) {
			r.errorf(td.Owner, "@tenant on %s: key field %s has type %s; a @tenant table's key must be UUID or Identity.UUID for Postgres RLS", td.Name, keys[0].Name, typeRefString(keys[0].TypeRef))
		}
	default:
		r.errorf(td.Owner, "@tenant on %s: a @tenant table requires a single UUID key, found %d @key fields", td.Name, len(keys))
	}

	if td.Tenant.HostField != "" {
		hf := fieldNamed(td, td.Tenant.HostField)
		if hf == nil {
			r.errorf(td.Owner, "@tenant on %s: hostField %q is not a field of %s", td.Name, td.Tenant.HostField, td.Name)
			return
		}
		if !isHostTextField(schema, hf) {
			r.errorf(td.Owner, "@tenant on %s: hostField %s has type %s; hostField must be string or a string-backed scalar", td.Name, hf.Name, typeRefString(hf.TypeRef))
		}
		if !hf.Unique && !hasSingleColumnUniqueIndex(td, hf.Name) {
			r.errorf(td.Owner, "@tenant on %s: hostField %s must be @unique or covered by a single-column unique @index", td.Name, hf.Name)
		}
	}
}

func checkTenantMembersTable(td *ir.TypeDef, bases map[string]bool, r *Result) {
	if td.Role != ir.RoleDBTable || td.JsonField || td.Projection != nil || bases[td.Name] {
		r.errorf(td.Owner, "@tenantMembers on %s: @tenantMembers must mark a concrete DB table class", td.Name)
		return
	}
	for _, fd := range td.Fields {
		if fd != nil && fd.Origin != ir.OriginTenancy {
			r.errorf(td.Owner, "@tenantMembers on %s: the class declares %s, and the build fills its fields; leave the class empty", td.Name, fd.Name)
			break
		}
	}
}

func isUUIDKeyField(schema *ir.Schema, fd *ir.FieldDef) bool {
	if fd == nil || fd.TypeRef.IsArray || fd.TypeRef.IsMap || fd.JsonField {
		return false
	}
	if fd.TypeRef.Name == "Identity.UUID" || fd.TypeRef.Name == "UUID" {
		return true
	}
	if scalar := schema.Scalars[fd.TypeRef.Name]; scalar != nil {
		if strings.EqualFold(scalar.TypeMappings["sql"], "UUID") {
			return true
		}
	}
	return false
}

func isHostTextField(schema *ir.Schema, fd *ir.FieldDef) bool {
	if fd == nil || fd.TypeRef.IsArray || fd.TypeRef.IsMap || fd.JsonField {
		return false
	}
	if isTextField(schema, fd) {
		return true
	}
	scalar := schema.Scalars[fd.TypeRef.Name]
	if scalar == nil || scalar.Primitive != "string" {
		return false
	}
	switch scalar.TypeMappings["json_schema"] {
	case ir.JSONSchemaAnyType, ir.JSONSchemaObjectType, ir.JSONSchemaArrayType:
		return false
	}
	return true
}

func hasSingleColumnUniqueIndex(td *ir.TypeDef, field string) bool {
	for _, idx := range td.Indexes {
		if idx.Unique && len(idx.Keys) == 1 && idx.Keys[0] == field && idx.Expression == "" && idx.Where == "" {
			return true
		}
	}
	return false
}

func checkAPITenancy(schema *ir.Schema, in Input, r *Result) {
	tc := schema.Tenancy
	if tc == nil {
		return
	}
	tenantDB, tenantTable := dependentTenantTable(in)
	if tenantTable == nil {
		r.errorf("", "%s: tenancy requires at least one dependent DB service (or authDb) declaring a @tenant table", schema.Name)
	}
	switch tc.Resolve {
	case "":
		r.errorf("", "%s: tenancy.resolve is required on an API service (want %q, %q, or %q)",
			schema.Name, ir.TenancyResolveHost, ir.TenancyResolvePathPrefix, ir.TenancyResolveIssuerClaim)
	case ir.TenancyResolveHost:
		if tenantTable != nil && tenantTable.Tenant.HostField == "" {
			r.errorf("", "%s: tenancy.resolve is %q, which requires @tenant({ hostField: \"...\" }) on %s.%s",
				schema.Name, ir.TenancyResolveHost, tenantDB.Name, tenantTable.Name)
		}
		if tc.IssuerClaim != "" {
			r.errorf("", "%s: tenancy.issuerClaim is only valid when tenancy.resolve is %q",
				schema.Name, ir.TenancyResolveIssuerClaim)
		}
	case ir.TenancyResolvePathPrefix:
		if tc.IssuerClaim != "" {
			r.errorf("", "%s: tenancy.issuerClaim is only valid when tenancy.resolve is %q",
				schema.Name, ir.TenancyResolveIssuerClaim)
		}
	case ir.TenancyResolveIssuerClaim:
		if tc.IssuerClaim != "" && !validIssuerClaim.MatchString(tc.IssuerClaim) {
			r.errorf("", "%s: tenancy.issuerClaim %q contains invalid characters; use a non-whitespace claim name",
				schema.Name, tc.IssuerClaim)
		}
	default:
		r.errorf("", "%s: tenancy.resolve %q is invalid (want %q, %q, or %q)",
			schema.Name, tc.Resolve, ir.TenancyResolveHost, ir.TenancyResolvePathPrefix, ir.TenancyResolveIssuerClaim)
	}
}

func dependentTenantTable(in Input) (*ir.Schema, *ir.TypeDef) {
	seen := map[string]bool{}
	check := func(db *ir.Schema) (*ir.Schema, *ir.TypeDef) {
		if db == nil || db.Kind != ir.SchemaKindDB || seen[db.Name] {
			return nil, nil
		}
		seen[db.Name] = true
		if t := db.TenantTable(); t != nil {
			return db, t
		}
		return nil, nil
	}
	if db, t := check(in.AuthDB); t != nil {
		return db, t
	}
	if db, t := check(in.Database); t != nil {
		return db, t
	}
	for _, name := range slices.Sorted(maps.Keys(in.DependencySchemas)) {
		if db, t := check(in.DependencySchemas[name]); t != nil {
			return db, t
		}
	}
	return nil, nil
}
