package verify_test

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/tenancy"
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

func tenancyDBSchema() *ir.Schema {
	s := ir.NewSchema("app-db", ir.SchemaKindDB)
	s.Scalars["Identity.UUID"] = &ir.ScalarDef{
		Name:              "Identity.UUID",
		LanguagePrimitive: ir.LanguageString,
		Primitive:         "uuid",
		TypeMappings:      map[string]string{"sql": "UUID"},
	}
	s.Scalars["Temporal.DateTime"] = &ir.ScalarDef{
		Name:              "Temporal.DateTime",
		LanguagePrimitive: ir.LanguageString,
		Primitive:         "datetime",
		TypeMappings:      map[string]string{"sql": "TIMESTAMPTZ"},
	}
	s.Scalars["Contact.Email"] = &ir.ScalarDef{
		Name:              "Contact.Email",
		LanguagePrimitive: ir.LanguageString,
		Primitive:         "string",
		CaseInsensitive:   true,
		TypeMappings:      map[string]string{"sql": "CITEXT"},
	}
	s.Scalars["Generic.Int64"] = &ir.ScalarDef{
		Name:              "Generic.Int64",
		LanguagePrimitive: ir.LanguageNumber,
		Primitive:         "int64",
		TypeMappings:      map[string]string{"sql": "BIGINT"},
	}
	s.Types["Workspace"] = &ir.TypeDef{
		Name:   "Workspace",
		Role:   ir.RoleDBTable,
		Owner:  "src/workspace.schema.ts",
		Tenant: &ir.TenantDef{HostField: "domain"},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "domain", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Unique: true},
		},
	}
	return s
}

func runVerifyErr(schema *ir.Schema, in verify.Input) string {
	res := verify.Run(schema, in)
	if err := res.Err(); err != nil {
		return err.Error()
	}
	return ""
}

func TestVerifyTenancyDBCardinalityAndPresence(t *testing.T) {
	t.Run("rejects multiple @tenant tables", func(t *testing.T) {
		s := tenancyDBSchema()
		s.Types["Org"] = &ir.TypeDef{
			Name:   "Org",
			Role:   ir.RoleDBTable,
			Owner:  "src/org.schema.ts",
			Tenant: &ir.TenantDef{},
			Fields: []*ir.FieldDef{{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true}},
		}
		if err := runVerifyErr(s, verify.Input{}); !strings.Contains(err, "at most one @tenant table") {
			t.Fatalf("got %q, want at most one @tenant table error", err)
		}
	})

	t.Run("rejects multiple @tenantMembers tables", func(t *testing.T) {
		s := tenancyDBSchema()
		s.Types["MemberA"] = &ir.TypeDef{Name: "MemberA", Role: ir.RoleDBTable, TenantMembers: &ir.TenantMembersDef{}}
		s.Types["MemberB"] = &ir.TypeDef{Name: "MemberB", Role: ir.RoleDBTable, TenantMembers: &ir.TenantMembersDef{}}
		tenancy.Expand(s)
		if err := runVerifyErr(s, verify.Input{}); !strings.Contains(err, "at most one @tenantMembers table") {
			t.Fatalf("got %q, want at most one @tenantMembers table error", err)
		}
	})

	t.Run("requires @tenant table when @tenantScoped is used", func(t *testing.T) {
		s := tenancyDBSchema()
		delete(s.Types, "Workspace")
		s.Types["Project"] = &ir.TypeDef{
			Name:         "Project",
			Role:         ir.RoleDBTable,
			TenantScoped: true,
			Fields:       []*ir.FieldDef{{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true}},
		}
		if err := runVerifyErr(s, verify.Input{}); !strings.Contains(err, "requires exactly one @tenant table") {
			t.Fatalf("got %q, want missing @tenant table error", err)
		}
	})

	t.Run("requires @tenant table when schema.Tenancy is set", func(t *testing.T) {
		s := tenancyDBSchema()
		delete(s.Types, "Workspace")
		s.Tenancy = &ir.TenancyConfig{DefaultScoped: true}
		if err := runVerifyErr(s, verify.Input{}); !strings.Contains(err, "requires exactly one @tenant table") {
			t.Fatalf("got %q, want missing @tenant table error", err)
		}
	})

	t.Run("rejects tenancy.table mismatch", func(t *testing.T) {
		s := tenancyDBSchema()
		s.Tenancy = &ir.TenancyConfig{Table: "OtherTenant"}
		if err := runVerifyErr(s, verify.Input{}); !strings.Contains(err, `tenancy.table is "OtherTenant"`) {
			t.Fatalf("got %q, want tenancy.table mismatch error", err)
		}
	})
}

func TestVerifyTenancyTenantKeyAndHostField(t *testing.T) {
	t.Run("accepts Identity.UUID, UUID, and implicit UUID key", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			fields []*ir.FieldDef
		}{
			{
				name: "Identity.UUID",
				fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
					{Name: "domain", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Unique: true},
				},
			},
			{
				name: "UUID",
				fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "UUID"}, Required: true, Key: true},
					{Name: "domain", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Unique: true},
				},
			},
			{
				name: "implicit UUID",
				fields: []*ir.FieldDef{
					{Name: "domain", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Unique: true},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := tenancyDBSchema()
				s.Types["Workspace"].Fields = tc.fields
				if err := runVerifyErr(s, verify.Input{}); err != "" {
					t.Fatalf("unexpected error: %s", err)
				}
			})
		}
	})

	t.Run("rejects non-UUID key on @tenant table", func(t *testing.T) {
		s := tenancyDBSchema()
		s.Types["Workspace"].Fields = []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true, Key: true},
			{Name: "domain", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Unique: true},
		}
		if err := runVerifyErr(s, verify.Input{}); !strings.Contains(err, "must be UUID or Identity.UUID") {
			t.Fatalf("got %q, want UUID key error", err)
		}
	})

	t.Run("rejects non-string hostField", func(t *testing.T) {
		s := tenancyDBSchema()
		s.Types["Workspace"].Fields = []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "domain", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true, Unique: true},
		}
		if err := runVerifyErr(s, verify.Input{}); !strings.Contains(err, "hostField must be string") {
			t.Fatalf("got %q, want hostField type error", err)
		}
	})

	t.Run("rejects non-unique hostField", func(t *testing.T) {
		s := tenancyDBSchema()
		s.Types["Workspace"].Fields = []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "domain", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		}
		if err := runVerifyErr(s, verify.Input{}); !strings.Contains(err, "hostField domain must be @unique") {
			t.Fatalf("got %q, want hostField uniqueness error", err)
		}
	})

	t.Run("accepts hostField covered by single-column unique index", func(t *testing.T) {
		s := tenancyDBSchema()
		s.Types["Workspace"].Fields = []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "domain", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		}
		s.Types["Workspace"].Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("domain"), Unique: true}}
		if err := runVerifyErr(s, verify.Input{}); err != "" {
			t.Fatalf("unexpected error: %s", err)
		}
	})
}

func TestVerifyTenancyCrossTenantRelations(t *testing.T) {
	t.Run("refuses global table referencing @tenantScoped table", func(t *testing.T) {
		s := tenancyDBSchema()
		s.Types["Project"] = &ir.TypeDef{
			Name:         "Project",
			Role:         ir.RoleDBTable,
			TenantScoped: true,
			Fields:       []*ir.FieldDef{{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true}},
		}
		s.Types["GlobalAudit"] = &ir.TypeDef{
			Name:         "GlobalAudit",
			Role:         ir.RoleDBTable,
			TenantGlobal: true,
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "project", TypeRef: ir.TypeRef{Name: "Project"}, Required: true, Relation: &ir.RelationDef{Type: "Project"}},
			},
		}
		if err := runVerifyErr(s, verify.Input{}); !strings.Contains(err, "non-tenant-scoped table GlobalAudit may not reference @tenantScoped table Project") {
			t.Fatalf("got %q, want cross-tenant refusal", err)
		}
	})

	t.Run("allows @tenantScoped referencing @tenantScoped and global tables", func(t *testing.T) {
		s := tenancyDBSchema()
		s.Types["Plan"] = &ir.TypeDef{
			Name:         "Plan",
			Role:         ir.RoleDBTable,
			TenantGlobal: true,
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "projects", TypeRef: ir.TypeRef{Name: "Project", IsArray: true}, HasMany: true},
			},
		}
		s.Types["Project"] = &ir.TypeDef{
			Name:         "Project",
			Role:         ir.RoleDBTable,
			TenantScoped: true,
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "plan", TypeRef: ir.TypeRef{Name: "Plan"}, Required: true, Relation: &ir.RelationDef{Type: "Plan"}},
			},
		}
		s.Types["Task"] = &ir.TypeDef{
			Name:         "Task",
			Role:         ir.RoleDBTable,
			TenantScoped: true,
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "project", TypeRef: ir.TypeRef{Name: "Project"}, Required: true, Relation: &ir.RelationDef{Type: "Project"}},
			},
		}
		if err := runVerifyErr(s, verify.Input{}); err != "" {
			t.Fatalf("unexpected error: %s", err)
		}
	})
}

func TestVerifyTenancyMembersAndGlobalUser(t *testing.T) {
	t.Run("refuses user-defined field on @tenantMembers", func(t *testing.T) {
		s := tenancyDBSchema()
		s.Types["Membership"] = &ir.TypeDef{
			Name:          "Membership",
			Role:          ir.RoleDBTable,
			TenantMembers: &ir.TenantMembersDef{},
			Fields:        []*ir.FieldDef{{Name: "extra", TypeRef: ir.TypeRef{Name: "string"}}},
		}
		tenancy.Expand(s)
		if err := runVerifyErr(s, verify.Input{}); !strings.Contains(err, "@tenantMembers on Membership: the class declares extra") {
			t.Fatalf("got %q, want @tenantMembers user-field refusal", err)
		}
	})

	t.Run("refuses @tenantScoped User table with @tenantMembers and UserRole", func(t *testing.T) {
		s := tenancyDBSchema()
		s.Types["Account"] = &ir.TypeDef{
			Name:         "Account",
			Role:         ir.RoleDBTable,
			TenantScoped: true,
			User:         &ir.UserTrait{Login: "email"},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "email", TypeRef: ir.TypeRef{Name: "Contact.Email"}, Required: true, Unique: true},
			},
		}
		s.Types["Role"] = &ir.TypeDef{
			Name:     "Role",
			Role:     ir.RoleDBTable,
			UserRole: &ir.UserRoleTrait{},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Unique: true},
				{Name: "permissions", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true},
			},
		}
		s.Types["Membership"] = &ir.TypeDef{
			Name:          "Membership",
			Role:          ir.RoleDBTable,
			TenantMembers: &ir.TenantMembersDef{},
		}
		tenancy.Expand(s)
		if err := runVerifyErr(s, verify.Input{}); !strings.Contains(err, "User table must not be @tenantScoped") {
			t.Fatalf("got %q, want global User requirement error", err)
		}
	})

	t.Run("accepts global User with @tenantMembers and UserRole", func(t *testing.T) {
		s := tenancyDBSchema()
		s.Types["Account"] = &ir.TypeDef{
			Name: "Account",
			Role: ir.RoleDBTable,
			User: &ir.UserTrait{Login: "email"},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "email", TypeRef: ir.TypeRef{Name: "Contact.Email"}, Required: true, Unique: true},
			},
		}
		s.Types["Role"] = &ir.TypeDef{
			Name:     "Role",
			Role:     ir.RoleDBTable,
			UserRole: &ir.UserRoleTrait{},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Unique: true},
				{Name: "permissions", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true},
			},
		}
		s.Types["Membership"] = &ir.TypeDef{
			Name:          "Membership",
			Role:          ir.RoleDBTable,
			TenantMembers: &ir.TenantMembersDef{},
		}
		tenancy.Expand(s)
		if err := runVerifyErr(s, verify.Input{}); err != "" {
			t.Fatalf("unexpected error: %s", err)
		}
	})
}

func TestVerifyTenancyQueryMarksAtLoadTime(t *testing.T) {
	makeSchema := func(sql string) *ir.Schema {
		s := tenancyDBSchema()
		s.Types["Project"] = &ir.TypeDef{
			Name:         "Project",
			Role:         ir.RoleDBTable,
			TenantScoped: true,
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			},
		}
		s.Types["ListProjectsParams"] = &ir.TypeDef{
			Name: "ListProjectsParams",
			Role: ir.RoleEmbeddedStruct,
			Fields: []*ir.FieldDef{
				{Name: "prefix", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			},
		}
		s.Types["ListProjectsRow"] = &ir.TypeDef{
			Name: "ListProjectsRow",
			Role: ir.RoleEmbeddedStruct,
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
				{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			},
		}
		s.Types["ListProjects"] = &ir.TypeDef{
			Name: "ListProjects",
			Role: ir.RoleQuery,
			Query: &ir.QueryDef{
				Name:   "listProjects",
				Params: "ListProjectsParams",
				Row:    "ListProjectsRow",
				SQL:    sql,
			},
		}
		return s
	}

	t.Run("refuses unmarked @tenantScoped query at load time", func(t *testing.T) {
		s := makeSchema("SELECT p.id, p.name FROM project p WHERE p.name LIKE :prefix")
		if err := runVerifyErr(s, verify.Input{}); !strings.Contains(err, "reads the @tenantScoped rows of project (as p) with no :tenant mark") {
			t.Fatalf("got %q, want unmarked :tenant refusal", err)
		}
	})

	t.Run("refuses stray :tenant mark on non-scoped alias", func(t *testing.T) {
		s := makeSchema("SELECT p.id, p.name FROM project p WHERE :tenant(other) AND p.name LIKE :prefix")
		if err := runVerifyErr(s, verify.Input{}); !strings.Contains(err, ":tenant(other) names other, which is no alias of a @tenantScoped table") {
			t.Fatalf("got %q, want stray :tenant refusal", err)
		}
	})

	t.Run("accepts query with :tenant(p)", func(t *testing.T) {
		s := makeSchema("SELECT p.id, p.name FROM project p WHERE :tenant(p) AND p.name LIKE :prefix")
		if err := runVerifyErr(s, verify.Input{}); err != "" {
			t.Fatalf("unexpected error: %s", err)
		}
	})
}

func TestVerifyTenancyAPIConfigAndPublicRoute(t *testing.T) {
	dbWithHost := tenancyDBSchema()
	dbNoHost := tenancyDBSchema()
	dbNoHost.Types["Workspace"].Tenant = &ir.TenantDef{}
	dbNoTenant := ir.NewSchema("plain-db", ir.SchemaKindDB)

	makeAPI := func(tc *ir.TenancyConfig) *ir.Schema {
		api := ir.NewSchema("app-api", ir.SchemaKindAPI)
		api.Tenancy = tc
		return api
	}

	t.Run("refuses API tenancy without @tenant DB", func(t *testing.T) {
		api := makeAPI(&ir.TenancyConfig{Resolve: ir.TenancyResolvePathPrefix})
		if err := runVerifyErr(api, verify.Input{Database: dbNoTenant}); !strings.Contains(err, "declaring a @tenant table") {
			t.Fatalf("got %q, want missing @tenant DB error", err)
		}
	})

	t.Run("refuses empty resolve on API", func(t *testing.T) {
		api := makeAPI(&ir.TenancyConfig{})
		if err := runVerifyErr(api, verify.Input{Database: dbWithHost}); !strings.Contains(err, "tenancy.resolve is required") {
			t.Fatalf("got %q, want resolve required error", err)
		}
	})

	t.Run("refuses host resolve when @tenant lacks hostField", func(t *testing.T) {
		api := makeAPI(&ir.TenancyConfig{Resolve: ir.TenancyResolveHost})
		if err := runVerifyErr(api, verify.Input{Database: dbNoHost}); !strings.Contains(err, `requires @tenant({ hostField: "..." })`) {
			t.Fatalf("got %q, want hostField required error", err)
		}
	})

	t.Run("accepts host resolve when @tenant declares hostField", func(t *testing.T) {
		api := makeAPI(&ir.TenancyConfig{Resolve: ir.TenancyResolveHost})
		if err := runVerifyErr(api, verify.Input{AuthDB: dbWithHost}); err != "" {
			t.Fatalf("unexpected error: %s", err)
		}
	})

	t.Run("accepts path-prefix resolve", func(t *testing.T) {
		api := makeAPI(&ir.TenancyConfig{Resolve: ir.TenancyResolvePathPrefix})
		if err := runVerifyErr(api, verify.Input{Database: dbNoHost}); err != "" {
			t.Fatalf("unexpected error: %s", err)
		}
	})

	t.Run("validates issuer-claim resolve", func(t *testing.T) {
		for _, claim := range []string{"", "org_id", "https://example.com/tenant_id", "app:tenant.id"} {
			api := makeAPI(&ir.TenancyConfig{Resolve: ir.TenancyResolveIssuerClaim, IssuerClaim: claim})
			if err := runVerifyErr(api, verify.Input{Database: dbNoHost}); err != "" {
				t.Errorf("claim %q: unexpected error: %s", claim, err)
			}
		}
		for _, bad := range []string{"tenant id", " bad", "tenant;drop", "tenant\tid"} {
			api := makeAPI(&ir.TenancyConfig{Resolve: ir.TenancyResolveIssuerClaim, IssuerClaim: bad})
			if err := runVerifyErr(api, verify.Input{Database: dbNoHost}); !strings.Contains(err, "contains invalid characters") {
				t.Errorf("bad claim %q: got %q, want invalid characters error", bad, err)
			}
		}
	})

	t.Run("checks allowTenantGlobalDb on publicRoute", func(t *testing.T) {
		api := makeAPI(&ir.TenancyConfig{Resolve: ir.TenancyResolveHost})
		api.OperationSets = []*ir.OperationSet{{
			Name: "HealthOps",
			Operations: []*ir.FieldDef{
				{Name: "status", Public: true, PublicAllowTenantGlobalDB: true, TypeRef: ir.TypeRef{Name: "string"}},
			},
		}}
		if err := runVerifyErr(api, verify.Input{Database: dbWithHost}); err != "" {
			t.Fatalf("valid publicRoute allowTenantGlobalDb failed: %s", err)
		}

		apiBad := makeAPI(&ir.TenancyConfig{Resolve: ir.TenancyResolveHost})
		apiBad.OperationSets = []*ir.OperationSet{{
			Name: "PrivateOps",
			Operations: []*ir.FieldDef{
				{Name: "secret", Public: false, PublicAllowTenantGlobalDB: true, TypeRef: ir.TypeRef{Name: "string"}},
			},
		}}
		if err := runVerifyErr(apiBad, verify.Input{Database: dbWithHost}); !strings.Contains(err, "allowTenantGlobalDb is only valid on a @publicRoute") {
			t.Fatalf("got %q, want allowTenantGlobalDb error", err)
		}
	})
}
