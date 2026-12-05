package sqlmigrate

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

func addOrderSummaryID(s *ir.Schema) {
	td := s.Types["OrderSummary"]
	if td == nil {
		return
	}
	for _, f := range td.Fields {
		if f.Name == "id" {
			return
		}
	}
	td.Fields = append([]*ir.FieldDef{{
		Name: "id", TypeRef: uuidRef, Required: true,
	}}, td.Fields...)
}

// TestMaterializedViewPlans verifies planning and Postgres convergence for
// creating, modifying, toggling (plain <-> materialized), retyping a column
// read by, and dropping a materialized projection view (#664).
func TestMaterializedViewPlans(t *testing.T) {
	cases := []struct {
		name      string
		pc        planCase
		wantOps   []string
		wantSQL   []string
		unwantSQL []string
	}{
		{
			name: "create-materialized-view",
			pc: planCase{
				name: "create-materialized-view",
				before: func(s *ir.Schema) {
					delete(s.Types, "OrderSummary")
				},
				after: func(s *ir.Schema) {
					addOrderSummaryID(s)
					s.Types["OrderSummary"].Projection.Materialized = true
				},
			},
			wantOps:   []string{"createMaterializedView"},
			wantSQL:   []string{"CREATE MATERIALIZED VIEW report.order_summary AS", "CREATE UNIQUE INDEX uq_order_summary_id ON report.order_summary (id)"},
			unwantSQL: []string{"security_barrier"},
		},
		{
			name: "toggle-plain-to-materialized",
			pc: planCase{
				name: "toggle-plain-to-materialized",
				before: func(s *ir.Schema) {
					addOrderSummaryID(s)
				},
				after: func(s *ir.Schema) {
					addOrderSummaryID(s)
					s.Types["OrderSummary"].Projection.Materialized = true
				},
			},
			wantOps: []string{"replaceMaterializedView"},
			wantSQL: []string{"DROP VIEW report.order_summary", "CREATE MATERIALIZED VIEW report.order_summary AS"},
		},
		{
			name: "toggle-materialized-to-plain",
			pc: planCase{
				name: "toggle-materialized-to-plain",
				before: func(s *ir.Schema) {
					addOrderSummaryID(s)
					s.Types["OrderSummary"].Projection.Materialized = true
				},
				after: func(s *ir.Schema) {
					addOrderSummaryID(s)
					s.Types["OrderSummary"].Projection.Materialized = false
				},
			},
			wantOps: []string{"replaceView"},
			wantSQL: []string{"DROP MATERIALIZED VIEW report.order_summary", "CREATE VIEW report.order_summary WITH (security_barrier = true) AS"},
		},
		{
			name: "drop-materialized-view",
			pc: planCase{
				name: "drop-materialized-view",
				before: func(s *ir.Schema) {
					addOrderSummaryID(s)
					s.Types["OrderSummary"].Projection.Materialized = true
				},
				after: func(s *ir.Schema) {
					delete(s.Types, "OrderSummary")
				},
			},
			wantOps: []string{"dropMaterializedView"},
			wantSQL: []string{"DROP MATERIALIZED VIEW report.order_summary"},
		},
		{
			name: "retype-column-under-materialized-view",
			pc: planCase{
				name: "retype-column-under-materialized-view",
				before: func(s *ir.Schema) {
					addOrderSummaryID(s)
					s.Types["OrderSummary"].Projection.Materialized = true
				},
				after: func(s *ir.Schema) {
					addOrderSummaryID(s)
					s.Types["OrderSummary"].Projection.Materialized = true
					fieldNamed(s, "Order", "total").TypeRef = ir.TypeRef{Name: "number"}
					fieldNamed(s, "OrderSummary", "total").TypeRef = ir.TypeRef{Name: "number"}
				},
			},
			wantOps: []string{"alterColumnType"},
			wantSQL: []string{"DROP MATERIALIZED VIEW report.order_summary", "CREATE MATERIALIZED VIEW report.order_summary AS"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := tc.pc.plan(t)
			var allSQL strings.Builder
			var ops []string
			for _, step := range plan.Steps {
				ops = append(ops, step.Op)
				for _, stmt := range step.Statements {
					allSQL.WriteString(stmt)
					allSQL.WriteByte('\n')
				}
			}
			joinedOps := strings.Join(ops, ",")
			for _, want := range tc.wantOps {
				if !strings.Contains(joinedOps, want) {
					t.Errorf("ops %v missing %q", ops, want)
				}
			}
			sqlText := allSQL.String()
			for _, want := range tc.wantSQL {
				if !strings.Contains(sqlText, want) {
					t.Errorf("plan SQL missing %q:\n%s", want, sqlText)
				}
			}
			for _, unwant := range tc.unwantSQL {
				if strings.Contains(sqlText, unwant) {
					t.Errorf("plan SQL should not contain %q:\n%s", unwant, sqlText)
				}
			}
		})
	}

	dsn := os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	if dsn == "" {
		return
	}
	dir := t.TempDir()
	for _, tc := range cases {
		if plan := writePlanCase(t, filepath.Join(dir, tc.name), tc.pc); plan.Expanded != "" {
			fromSchema, _, fromOpts, _ := tc.pc.versions(t)
			writeExpandedCase(t, filepath.Join(dir, "expanded-"+tc.name), tc.pc, plan, createSQL(t, fromSchema, fromOpts), postgresSeeds)
		}
	}
	// Also test from-empty with a materialized projection.
	emptySchema, err := loader.LoadService(shopDir)
	if err != nil {
		t.Fatal(err)
	}
	addOrderSummaryID(emptySchema)
	emptySchema.Types["OrderSummary"].Projection.Materialized = true
	writeEmptyCase(t, filepath.Join(dir, "empty-matview"), emptySchema, sqlgen.Options{SchemaName: "shop-matview"})

	module := t.TempDir()
	if err := os.CopyFS(module, os.DirFS(filepath.Join("testdata", "pgconverge"))); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "test", "-count=1", "-v", "-run", "^TestConvergence$", "./...")
	cmd.Dir = module
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=readonly", "PGCONVERGE_DATABASE_URL="+dsn, "PGCONVERGE_CASES="+dir)
	out, err := cmd.CombinedOutput()
	t.Logf("pgconverge:\n%s", out)
	if err != nil {
		t.Fatalf("pgconverge failed: %v", err)
	}
}
