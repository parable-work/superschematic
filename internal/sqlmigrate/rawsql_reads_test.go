package sqlmigrate

import (
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestScanRawSQLReads(t *testing.T) {
	tables := []*Table{
		{Name: "line_item", Columns: []*Column{{Name: "id"}, {Name: "category_id"}, {Name: "amount_cents"}, {Name: "note"}}},
		{Name: "category", Columns: []*Column{{Name: "id"}, {Name: "name"}}},
		{Name: "order", Columns: []*Column{{Name: "id"}, {Name: "code"}, {Name: "total"}}},
	}

	refs := func(stmts ...string) []string {
		var out []string
		for _, r := range scanRawSQLReads(stmts, tables) {
			out = append(out, r.Table+"."+r.Column)
		}
		return out
	}

	for _, tc := range []struct {
		name  string
		stmts []string
		want  []string
	}{
		{
			name: "materialized view skips DROP and AS output alias",
			stmts: []string{
				"DROP MATERIALIZED VIEW IF EXISTS category_totals",
				"CREATE MATERIALIZED VIEW IF NOT EXISTS category_totals AS SELECT category_id, SUM(amount_cents) AS total FROM line_item GROUP BY category_id",
			},
			want: []string{"line_item.amount_cents", "line_item.category_id"},
		},
		{
			name: "join with aliases qualifies columns accurately",
			stmts: []string{
				"CREATE OR REPLACE VIEW v AS SELECT li.amount_cents, c.name FROM line_item AS li JOIN category c ON c.id = li.category_id WHERE li.note <> 'id'",
			},
			want: []string{"category.id", "category.name", "line_item.amount_cents", "line_item.category_id", "line_item.note"},
		},
		{
			name: "quoted table name and expression index",
			stmts: []string{
				`CREATE INDEX IF NOT EXISTS order_code_lower ON "order" (lower(code))`,
			},
			want: []string{"order.code"},
		},
		{
			name: "select star expands all columns of referenced table",
			stmts: []string{
				`CREATE OR REPLACE VIEW all_cats AS SELECT * FROM category`,
			},
			want: []string{"category.id", "category.name"},
		},
		{
			name: "count(*) does not expand all columns",
			stmts: []string{
				`CREATE OR REPLACE VIEW cat_count AS SELECT count(*) AS n FROM category`,
			},
			want: nil,
		},
		{
			name: "sqlite trigger NEW and OLD references",
			stmts: []string{
				`CREATE TRIGGER IF NOT EXISTS trg_li AFTER UPDATE OF amount_cents ON line_item BEGIN SELECT NEW.category_id, OLD.note; END`,
			},
			want: []string{"line_item.amount_cents", "line_item.category_id", "line_item.note"},
		},
		{
			name: "index on matview not in model tables has no reads",
			stmts: []string{
				`CREATE UNIQUE INDEX IF NOT EXISTS uq_category_totals ON category_totals (category_id)`,
			},
			want: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := refs(tc.stmts...)
			if !slices.Equal(got, tc.want) {
				t.Errorf("scanRawSQLReads = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRetypeWithRawSQLMissingDownFails(t *testing.T) {
	// Postgres: retype column read by raw SQL without down fails planning.
	pc := planCase{
		before: func(s *ir.Schema) {
			addOrderRawSQLChained(s)
			typeNamed(s, "Order").RawSQL[0].Down = ""
		},
		after: func(s *ir.Schema) {
			addOrderRawSQLChained(s)
			typeNamed(s, "Order").RawSQL[0].Down = ""
			retypeOrderTotalToNumber(s)
		},
	}
	from, to := pc.models(t)
	_, err := Diff(from, to, Options{})
	if err == nil || !strings.Contains(err.Error(), `raw SQL customer_totals (Order) depends on it and has no down`) {
		t.Fatalf("Postgres Diff without down = %v, want missing-down error", err)
	}

	// SQLite: non-retype rebuild of a table referenced by a SQLite VIEW
	// without down fails planning.
	sqlitePC := planCase{
		dialect: SQLite,
		before: func(s *ir.Schema) {
			delete(s.Types, "OrderSummary")
			typeNamed(s, "Order").RawSQL = []ir.RawSQLDef{{
				ID:       "order_view",
				Dialects: []string{"sqlite"},
				Up:       `CREATE VIEW IF NOT EXISTS order_view AS SELECT count(*) AS n FROM "order"`,
			}}
		},
		after: func(s *ir.Schema) {
			delete(s.Types, "OrderSummary")
			typeNamed(s, "Order").RawSQL = []ir.RawSQLDef{{
				ID:       "order_view",
				Dialects: []string{"sqlite"},
				Up:       `CREATE VIEW IF NOT EXISTS order_view AS SELECT count(*) AS n FROM "order"`,
			}}
			zero := "0"
			fieldNamed(s, "Order", "total").Default = &zero
		},
	}
	sFrom, sTo := sqlitePC.models(t)
	_, err = Diff(sFrom, sTo, Options{})
	if err == nil || !strings.Contains(err.Error(), `raw SQL order_view (Order) references it in a SQLite view or external trigger and has no down`) {
		t.Fatalf("SQLite Diff without down = %v, want missing-down error", err)
	}
}

func TestRetypeWithExplicitRawSQLReads(t *testing.T) {
	// A DO block whose SQL is opaque still gets taken down around a retype
	// when @rawSql declares explicit reads.
	pc := planCase{
		before: func(s *ir.Schema) {
			typeNamed(s, "Order").RawSQL = []ir.RawSQLDef{{
				ID:       "opaque_dep",
				Dialects: []string{"postgres"},
				Up:       `DO $$ BEGIN PERFORM 1; END $$`,
				Down:     `DO $$ BEGIN PERFORM 0; END $$`,
				Reads:    []string{"order.total"},
			}}
		},
		after: func(s *ir.Schema) {
			typeNamed(s, "Order").RawSQL = []ir.RawSQLDef{{
				ID:       "opaque_dep",
				Dialects: []string{"postgres"},
				Up:       `DO $$ BEGIN PERFORM 1; END $$`,
				Down:     `DO $$ BEGIN PERFORM 0; END $$`,
				Reads:    []string{"order.total"},
			}}
			retypeOrderTotalToNumber(s)
		},
	}
	from, to := pc.models(t)
	plan, err := Diff(from, to, Options{})
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	var alterStep *Step
	for _, step := range plan.Steps {
		if step.Op == "alterColumnType" {
			alterStep = step
		}
		if step.Op == "runRawSQL" {
			t.Errorf("unexpected duplicate runRawSQL step: %+v", step)
		}
	}
	if alterStep == nil {
		t.Fatal("expected an alterColumnType step")
	}
	if len(alterStep.Statements) < 3 ||
		alterStep.Statements[0] != `DO $$ BEGIN PERFORM 0; END $$` ||
		alterStep.Statements[len(alterStep.Statements)-1] != `DO $$ BEGIN PERFORM 1; END $$` {
		t.Errorf("alterColumnType statements = %q, want down first and up last", alterStep.Statements)
	}
	hasRawHazard := false
	for _, h := range alterStep.Hazards {
		if h.Class == HazardRawSQL {
			hasRawHazard = true
		}
	}
	if !hasRawHazard {
		t.Errorf("alterColumnType step missing HazardRawSQL: %+v", alterStep.Hazards)
	}
}
