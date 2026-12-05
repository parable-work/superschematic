package ir

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestTenancyConfigFailsClosedOnUnknownHost(t *testing.T) {
	var nilCfg *TenancyConfig
	if !nilCfg.FailsClosedOnUnknownHost() {
		t.Error("nil TenancyConfig should fail closed by default")
	}
	if !(&TenancyConfig{}).FailsClosedOnUnknownHost() {
		t.Error("unset FailClosedOnUnknownHost should default to true")
	}
	yes := true
	if !(&TenancyConfig{FailClosedOnUnknownHost: &yes}).FailsClosedOnUnknownHost() {
		t.Error("explicit true should return true")
	}
	no := false
	if (&TenancyConfig{FailClosedOnUnknownHost: &no}).FailsClosedOnUnknownHost() {
		t.Error("explicit false should return false")
	}
}

func TestSchemaTenancyHelpers(t *testing.T) {
	empty := NewSchema("app-db", SchemaKindDB)
	if empty.HasTenancy() {
		t.Error("empty schema should not have tenancy")
	}
	if empty.TenantTable() != nil || empty.TenantMembersTable() != nil {
		t.Error("empty schema should have nil tenant tables")
	}
	if empty.IsTenantScoped(nil) {
		t.Error("IsTenantScoped(nil) should be false")
	}

	s := NewSchema("app-db", SchemaKindDB)
	tenantTD := &TypeDef{Name: "Workspace", Role: RoleDBTable, Tenant: &TenantDef{HostField: "host"}}
	membersTD := &TypeDef{Name: "WorkspaceMember", Role: RoleDBTable, TenantMembers: &TenantMembersDef{}}
	scopedTD := &TypeDef{Name: "Project", Role: RoleDBTable, TenantScoped: true}
	globalTD := &TypeDef{Name: "Country", Role: RoleDBTable, TenantGlobal: true}
	s.Types[tenantTD.Name] = tenantTD
	s.Types[membersTD.Name] = membersTD
	s.Types[scopedTD.Name] = scopedTD
	s.Types[globalTD.Name] = globalTD

	if !s.HasTenancy() {
		t.Error("schema with @tenant table should report HasTenancy() == true")
	}
	if got := s.TenantTable(); got != tenantTD {
		t.Errorf("TenantTable() = %v, want %v", got, tenantTD)
	}
	if got := s.TenantMembersTable(); got != membersTD {
		t.Errorf("TenantMembersTable() = %v, want %v", got, membersTD)
	}
	if !s.IsTenantScoped(scopedTD) {
		t.Error("IsTenantScoped(scopedTD) = false, want true")
	}
	if s.IsTenantScoped(globalTD) {
		t.Error("IsTenantScoped(globalTD) = true, want false")
	}

	apiOnly := NewSchema("app-api", SchemaKindAPI)
	apiOnly.Tenancy = &TenancyConfig{Resolve: TenancyResolveHost}
	if !apiOnly.HasTenancy() {
		t.Error("schema with Tenancy config should report HasTenancy() == true")
	}

	wantMemberFields := []string{"tenant", "user", "createdAt", "revokedAt"}
	if !slices.Equal(TenantMemberFields, wantMemberFields) {
		t.Errorf("TenantMemberFields = %v, want %v", TenantMemberFields, wantMemberFields)
	}
	if OriginTenancy != "tenancy" || TenantIDColumn != "tenant_id" {
		t.Errorf("unexpected constants: OriginTenancy=%q TenantIDColumn=%q", OriginTenancy, TenantIDColumn)
	}
}

func TestValidateTenancy(t *testing.T) {
	newDB := func(td *TypeDef) *Schema {
		s := NewSchema("app-db", SchemaKindDB)
		s.Scalars["string"] = &ScalarDef{Name: "string", LanguagePrimitive: LanguageString}
		s.Types[td.Name] = td
		return s
	}

	t.Run("valid tenant with existing hostField", func(t *testing.T) {
		s := newDB(&TypeDef{
			Name:   "Workspace",
			Role:   RoleDBTable,
			Tenant: &TenantDef{HostField: "host"},
			Fields: []*FieldDef{{Name: "host", TypeRef: TypeRef{Name: "string"}, Required: true}},
		})
		if errs := s.Validate(); len(errs) != 0 {
			t.Fatalf("unexpected validation errors: %v", errs)
		}
	})

	t.Run("valid tenant without hostField", func(t *testing.T) {
		s := newDB(&TypeDef{
			Name:   "Workspace",
			Role:   RoleDBTable,
			Tenant: &TenantDef{},
		})
		if errs := s.Validate(); len(errs) != 0 {
			t.Fatalf("unexpected validation errors: %v", errs)
		}
	})

	invalidCases := []struct {
		name    string
		td      *TypeDef
		wantSub string
	}{
		{
			name:    "tenant with missing hostField",
			td:      &TypeDef{Name: "Workspace", Role: RoleDBTable, Tenant: &TenantDef{HostField: "domain"}},
			wantSub: `hostField "domain" does not name a field`,
		},
		{
			name:    "tenant and tenantMembers",
			td:      &TypeDef{Name: "Workspace", Role: RoleDBTable, Tenant: &TenantDef{}, TenantMembers: &TenantMembersDef{}},
			wantSub: "@tenantMembers",
		},
		{
			name:    "tenant and tenantScoped",
			td:      &TypeDef{Name: "Workspace", Role: RoleDBTable, Tenant: &TenantDef{}, TenantScoped: true},
			wantSub: "@tenantScoped",
		},
		{
			name:    "tenant and tenantGlobal",
			td:      &TypeDef{Name: "Workspace", Role: RoleDBTable, Tenant: &TenantDef{}, TenantGlobal: true},
			wantSub: "@tenantGlobal",
		},
		{
			name:    "tenantScoped and tenantGlobal",
			td:      &TypeDef{Name: "Project", Role: RoleDBTable, TenantScoped: true, TenantGlobal: true},
			wantSub: "@tenantScoped and @tenantGlobal contradict",
		},
		{
			name:    "tenantMembers and tenantScoped",
			td:      &TypeDef{Name: "Membership", Role: RoleDBTable, TenantMembers: &TenantMembersDef{}, TenantScoped: true},
			wantSub: "@tenantMembers cannot be combined with @tenantScoped",
		},
		{
			name:    "tenantMembers and tenantGlobal",
			td:      &TypeDef{Name: "Membership", Role: RoleDBTable, TenantMembers: &TenantMembersDef{}, TenantGlobal: true},
			wantSub: "@tenantMembers cannot be combined with @tenantGlobal",
		},
		{
			name:    "tenantMembers and audience",
			td:      &TypeDef{Name: "Membership", Role: RoleDBTable, TenantMembers: &TenantMembersDef{}, Audience: &AudienceDef{}},
			wantSub: "takes no @audience",
		},
		{
			name:    "tenant and accessGrants",
			td:      &TypeDef{Name: "Workspace", Role: RoleDBTable, Tenant: &TenantDef{}, AccessGrants: &AccessGrantsDef{}},
			wantSub: "@accessGrants",
		},
		{
			name:    "tenant and accessLog",
			td:      &TypeDef{Name: "Workspace", Role: RoleDBTable, Tenant: &TenantDef{}, AccessLog: &AccessLogDef{}},
			wantSub: "@accessLog",
		},
		{
			name:    "tenant and team",
			td:      &TypeDef{Name: "Workspace", Role: RoleDBTable, Tenant: &TenantDef{}, Team: &TeamDef{}},
			wantSub: "@team",
		},
		{
			name:    "tenant and teamMembers",
			td:      &TypeDef{Name: "Workspace", Role: RoleDBTable, Tenant: &TenantDef{}, TeamMembers: &TeamMembersDef{}},
			wantSub: "@teamMembers",
		},
		{
			name:    "tenantMembers and accessGrants",
			td:      &TypeDef{Name: "Membership", Role: RoleDBTable, TenantMembers: &TenantMembersDef{}, AccessGrants: &AccessGrantsDef{}},
			wantSub: "@accessGrants",
		},
		{
			name:    "tenantMembers and accessLog",
			td:      &TypeDef{Name: "Membership", Role: RoleDBTable, TenantMembers: &TenantMembersDef{}, AccessLog: &AccessLogDef{}},
			wantSub: "@accessLog",
		},
		{
			name:    "tenantMembers and team",
			td:      &TypeDef{Name: "Membership", Role: RoleDBTable, TenantMembers: &TenantMembersDef{}, Team: &TeamDef{}},
			wantSub: "@team",
		},
		{
			name:    "tenantMembers and teamMembers",
			td:      &TypeDef{Name: "Membership", Role: RoleDBTable, TenantMembers: &TenantMembersDef{}, TeamMembers: &TeamMembersDef{}},
			wantSub: "@teamMembers",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			errs := newDB(tc.td).Validate()
			if len(errs) == 0 {
				t.Fatalf("expected validation error containing %q, got none", tc.wantSub)
			}
			matched := false
			for _, err := range errs {
				if strings.Contains(err.Error(), tc.wantSub) {
					matched = true
					break
				}
			}
			if !matched {
				t.Errorf("errors %v do not contain %q", errs, tc.wantSub)
			}
		})
	}
}

func TestValidateSchemaTenancyResolve(t *testing.T) {
	for _, mode := range []string{"", TenancyResolveHost, TenancyResolvePathPrefix, TenancyResolveIssuerClaim} {
		s := NewSchema("app-api", SchemaKindAPI)
		s.Tenancy = &TenancyConfig{Resolve: mode}
		if errs := s.Validate(); len(errs) != 0 {
			t.Errorf("resolve=%q returned unexpected errors: %v", mode, errs)
		}
	}

	s := NewSchema("app-api", SchemaKindAPI)
	s.Tenancy = &TenancyConfig{Resolve: "subdomain"}
	errs := s.Validate()
	if len(errs) == 0 || !strings.Contains(errs[0].Error(), `tenancy.resolve "subdomain"`) {
		t.Fatalf("expected invalid resolve error, got: %v", errs)
	}
}

func TestTenancyJSONRoundTrip(t *testing.T) {
	failClosed := false
	s := NewSchema("app-api", SchemaKindAPI)
	s.Tenancy = &TenancyConfig{
		Resolve:                 TenancyResolveIssuerClaim,
		FailClosedOnUnknownHost: &failClosed,
		IssuerClaim:             "tid",
	}
	s.Types["Workspace"] = &TypeDef{
		Name:   "Workspace",
		Role:   RoleDBTable,
		Tenant: &TenantDef{HostField: "host"},
	}
	s.Types["Project"] = &TypeDef{
		Name:         "Project",
		Role:         RoleDBTable,
		TenantScoped: true,
	}
	s.OperationSets = []*OperationSet{
		{
			Name:                      "PublicOps",
			Public:                    true,
			PublicAllowTenantGlobalDB: true,
			Operations: []*FieldDef{
				{
					Name:                      "signup",
					TypeRef:                   TypeRef{Name: "string"},
					Public:                    true,
					PublicAllowTenantGlobalDB: true,
				},
			},
		},
	}

	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"publicAllowTenantGlobalDb":true`) {
		t.Errorf("expected publicAllowTenantGlobalDb JSON key in %s", raw)
	}
	var decoded Schema
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if decoded.Tenancy == nil || decoded.Tenancy.Resolve != TenancyResolveIssuerClaim || decoded.Tenancy.FailsClosedOnUnknownHost() || decoded.Tenancy.IssuerClaim != "tid" {
		t.Errorf("decoded Tenancy = %+v", decoded.Tenancy)
	}
	if decoded.Types["Workspace"].Tenant == nil || decoded.Types["Workspace"].Tenant.HostField != "host" {
		t.Errorf("decoded Workspace.Tenant = %+v", decoded.Types["Workspace"].Tenant)
	}
	if !decoded.Types["Project"].TenantScoped {
		t.Error("decoded Project.TenantScoped = false")
	}
	if !decoded.OperationSets[0].PublicAllowTenantGlobalDB || !decoded.OperationSets[0].Operations[0].PublicAllowTenantGlobalDB {
		t.Error("decoded PublicAllowTenantGlobalDB lost")
	}
}
