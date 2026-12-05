package tswriter

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/schemafile"
	ir "github.com/parable-work/superschematic/ir"
)

func TestWritesTenancyDecorators(t *testing.T) {
	doc := &schemafile.Document{
		Name: "app-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"Workspace": {
				Name:   "Workspace",
				Role:   ir.RoleDBTable,
				Tenant: &ir.TenantDef{HostField: "host"},
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Key: true, Required: true},
					{Name: "host", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				},
			},
			"PlainTenant": {
				Name:   "PlainTenant",
				Role:   ir.RoleDBTable,
				Tenant: &ir.TenantDef{},
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Key: true, Required: true},
				},
			},
			"WorkspaceMember": {
				Name:          "WorkspaceMember",
				Role:          ir.RoleDBTable,
				TenantMembers: &ir.TenantMembersDef{},
			},
			"Project": {
				Name:         "Project",
				Role:         ir.RoleDBTable,
				TenantScoped: true,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Key: true, Required: true},
				},
			},
			"Country": {
				Name:         "Country",
				Role:         ir.RoleDBTable,
				TenantGlobal: true,
				Fields: []*ir.FieldDef{
					{Name: "code", TypeRef: ir.TypeRef{Name: "string"}, Key: true, Required: true},
				},
			},
		},
	}

	out, err := Write(doc)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	got := string(out)
	for _, want := range []string{
		`import { key, tenant, tenantGlobal, tenantMembers, tenantScoped } from "@superschematic/db";`,
		`@tenant({ hostField: "host" })`,
		`@tenant()`,
		`@tenantMembers()`,
		`@tenantScoped()`,
		`@tenantGlobal()`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in output:\n%s", want, got)
		}
	}
}
