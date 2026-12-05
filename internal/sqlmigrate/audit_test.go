package sqlmigrate

import (
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader/audit"
	ir "github.com/parable-work/superschematic/ir"
)

func TestAuditChainMigrationModelingAndDiff(t *testing.T) {
	schema := &ir.Schema{
		Name: "audit-migrate-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"GovernanceAudit": {
				Name:       "GovernanceAudit",
				Role:       ir.RoleDBTable,
				AuditChain: &ir.AuditChainDef{ScopeField: "workspaceId", RetentionDays: 365},
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true, Required: true},
					{Name: "workspaceId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
					{Name: "action", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				},
			},
		},
		Scalars: map[string]*ir.ScalarDef{
			"Identity.UUID":     {Name: "Identity.UUID"},
			"Temporal.DateTime": {Name: "Temporal.DateTime"},
			"Generic.Int64":     {Name: "Generic.Int64"},
		},
	}
	audit.Expand(schema)
	opts := sqlgen.Options{SchemaName: "audit-migrate-db"}

	for _, dialect := range []Dialect{Postgres, SQLite} {
		t.Run(string(dialect), func(t *testing.T) {
			after, err := BuildModel(schema, opts, dialect)
			if err != nil {
				t.Fatalf("BuildModel(%s): %v", dialect, err)
			}
			// Diff against identical model must be empty.
			noop, err := Diff(after, after, Options{})
			if err != nil {
				t.Fatalf("noop Diff(%s): %v", dialect, err)
			}
			if len(noop.Steps) != 0 {
				t.Fatalf("expected empty noop plan on %s, got %d steps", dialect, len(noop.Steps))
			}
			// Stripping the immutability trigger from before must produce a migration adding it back.
			before, err := BuildModel(schema, opts, dialect)
			if err != nil {
				t.Fatal(err)
			}
			before.Functions = slices.DeleteFunc(before.Functions, func(fn *Function) bool {
				return strings.Contains(fn.Name, "audit_chain_immutable")
			})
			before.Triggers = slices.DeleteFunc(before.Triggers, func(tr *Trigger) bool {
				return strings.Contains(tr.Name, "audit_chain_immutable")
			})
			plan, err := Diff(before, after, Options{})
			if err != nil {
				t.Fatalf("upgrade Diff(%s): %v", dialect, err)
			}
			var sawTrigger bool
			for _, step := range plan.Steps {
				for _, stmt := range step.Statements {
					if strings.Contains(stmt, "audit_chain_immutable") {
						sawTrigger = true
					}
				}
			}
			if !sawTrigger {
				t.Fatalf("expected %s migration plan to restore audit_chain_immutable trigger", dialect)
			}
		})
	}
}
