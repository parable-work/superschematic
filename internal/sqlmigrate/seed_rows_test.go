package sqlmigrate

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// TestSeedRowsPlan plans fixture-seed-rows-db's seed rows (#625) in both
// dialects: the plan from an empty database seeds each row after its
// table; a plan from the model to itself has no step, so applying again
// changes nothing; a seed whose values change, its key kept, has no step,
// so it never overwrites an app's edit; and a new row is the plan's one
// step, in expand, with no hazard.
func TestSeedRowsPlan(t *testing.T) {
	dir := filepath.Join(sqlgenFixtures, "fixture-seed-rows-db")
	load := func(change func(*ir.Schema)) *ir.Schema {
		schema, err := loader.LoadService(dir)
		if err != nil {
			t.Fatal(err)
		}
		if change != nil {
			change(schema)
		}
		return schema
	}
	for _, dialect := range []Dialect{Postgres, SQLite} {
		t.Run(string(dialect), func(t *testing.T) {
			model := func(change func(*ir.Schema)) *Model {
				m, err := BuildModel(load(change), sqlgen.Options{SchemaName: "fixture-seed-rows-db"}, dialect)
				if err != nil {
					t.Fatal(err)
				}
				return m
			}
			base := model(nil)
			if len(base.Rows) != 7 {
				t.Fatalf("the model holds %d seed rows, want 7", len(base.Rows))
			}

			empty, err := Diff(nil, base, Options{})
			if err != nil {
				t.Fatal(err)
			}
			seeded, lastTable := 0, 0
			for i, step := range empty.Steps {
				switch step.Op {
				case string(opSeedRow):
					seeded++
					if i < lastTable {
						t.Errorf("step %d seeds %s before a table is created", step.Index, step.Subject)
					}
				case string(opCreateTable):
					lastTable = i
					if seeded > 0 {
						t.Errorf("step %d creates a table after a row is seeded", step.Index)
					}
				}
			}
			if seeded != 7 {
				t.Errorf("the plan from an empty database seeds %d rows, want 7", seeded)
			}

			same, err := Diff(base, model(nil), Options{})
			if err != nil {
				t.Fatal(err)
			}
			if len(same.Steps) != 0 {
				t.Errorf("the plan from the model to itself has %d steps", len(same.Steps))
			}

			changed, err := Diff(base, model(func(s *ir.Schema) {
				s.Types["Tier"].SeedRows.Rows[0]["title"] = "Free forever"
				s.Types["Reminder"].SeedRows.Rows[0]["leadMinutes"] = 45.0
			}), Options{})
			if err != nil {
				t.Fatal(err)
			}
			if len(changed.Steps) != 0 {
				t.Errorf("a seed whose values change has %d steps, want none: %s", len(changed.Steps), changed.Steps[0].Subject)
			}

			added, err := Diff(base, model(func(s *ir.Schema) {
				rows := &s.Types["Region"].SeedRows.Rows
				*rows = append(*rows, map[string]any{"code": "apac", "name": "Asia Pacific"})
			}), Options{})
			if err != nil {
				t.Fatal(err)
			}
			if len(added.Steps) != 1 {
				t.Fatalf("a new seed row plans %d steps, want 1", len(added.Steps))
			}
			step := added.Steps[0]
			if step.Op != string(opSeedRow) || step.Phase != Expand || step.Subject != `row/region/{"code":"apac"}` || len(step.Hazards) != 0 ||
				!strings.Contains(step.Statements[0], "WHERE NOT EXISTS") || !strings.Contains(step.Statements[0], "'apac'") {
				t.Errorf("the new row's step = %s %s %s %v:\n%s", step.Op, step.Phase, step.Subject, step.Hazards, strings.Join(step.Statements, "\n"))
			}
		})
	}
}

func TestSeedRowsFKOrderingAndCycleRefusal(t *testing.T) {
	schema := func() *ir.Schema {
		s := ir.NewSchema("geo-db", ir.SchemaKindDB)
		s.Scalars["Identity.Slug"] = &ir.ScalarDef{
			Name:              "Identity.Slug",
			LanguagePrimitive: ir.LanguageString,
			TypeMappings:      map[string]string{"sql": "TEXT"},
		}
		// Alphabetically: city < country < region, while FK order is region -> country -> city.
		s.Types["City"] = &ir.TypeDef{
			Name: "City",
			Role: ir.RoleDBTable,
			Fields: []*ir.FieldDef{
				{Name: "code", TypeRef: ir.TypeRef{Name: "Identity.Slug"}, Required: true, Key: true},
				{Name: "country", TypeRef: ir.TypeRef{Name: "Country"}, Required: true, Relation: &ir.RelationDef{Type: "Country"}},
				{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			},
			SeedRows: &ir.SeedRows{Rows: []map[string]any{
				{"code": "paris", "country": "fr", "name": "Paris"},
			}},
		}
		s.Types["Country"] = &ir.TypeDef{
			Name: "Country",
			Role: ir.RoleDBTable,
			Fields: []*ir.FieldDef{
				{Name: "code", TypeRef: ir.TypeRef{Name: "Identity.Slug"}, Required: true, Key: true},
				{Name: "region", TypeRef: ir.TypeRef{Name: "Region"}, Required: true, Relation: &ir.RelationDef{Type: "Region"}},
				{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			},
			SeedRows: &ir.SeedRows{Rows: []map[string]any{
				{"code": "fr", "region": "eu", "name": "France"},
			}},
		}
		s.Types["Region"] = &ir.TypeDef{
			Name: "Region",
			Role: ir.RoleDBTable,
			Fields: []*ir.FieldDef{
				{Name: "code", TypeRef: ir.TypeRef{Name: "Identity.Slug"}, Required: true, Key: true},
				{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			},
			SeedRows: &ir.SeedRows{Rows: []map[string]any{
				{"code": "eu", "name": "Europe"},
			}},
		}
		return s
	}

	for _, dialect := range []Dialect{Postgres, SQLite} {
		t.Run(string(dialect), func(t *testing.T) {
			m, err := BuildModel(schema(), sqlgen.Options{SchemaName: "geo-db"}, dialect)
			if err != nil {
				t.Fatalf("BuildModel: %v", err)
			}
			plan, err := Diff(nil, m, Options{})
			if err != nil {
				t.Fatalf("Diff: %v", err)
			}
			var seedOrder []string
			for _, step := range plan.Steps {
				if step.Op == string(opSeedRow) {
					seedOrder = append(seedOrder, step.Subject)
				}
			}
			want := []string{
				`row/region/{"code":"eu"}`,
				`row/country/{"code":"fr"}`,
				`row/city/{"code":"paris"}`,
			}
			if strings.Join(seedOrder, ",") != strings.Join(want, ",") {
				t.Errorf("seed step order = %v, want %v", seedOrder, want)
			}

			// Cyclic FK dependency in a Model directly passed to Diff is refused cleanly.
			cyclic := &Model{
				Version: ModelVersion,
				Dialect: dialect,
				Service: "cycle-db",
				Tables: []*Table{
					{
						Name:        "alpha",
						Kind:        TableEntity,
						Columns:     []*Column{{Name: "code", Type: "TEXT"}},
						ForeignKeys: []*ForeignKey{{Name: "fk_alpha_beta", Columns: []string{"beta_id"}, RefTable: "beta", RefColumns: []string{"code"}}},
					},
					{
						Name:        "beta",
						Kind:        TableEntity,
						Columns:     []*Column{{Name: "code", Type: "TEXT"}},
						ForeignKeys: []*ForeignKey{{Name: "fk_beta_alpha", Columns: []string{"alpha_id"}, RefTable: "alpha", RefColumns: []string{"code"}}},
					},
				},
				Rows: []*SeedRow{
					{Table: "alpha", Key: `{"code":"a1"}`, Insert: "INSERT INTO alpha VALUES ('a1')"},
					{Table: "beta", Key: `{"code":"b1"}`, Insert: "INSERT INTO beta VALUES ('b1')"},
				},
			}
			if _, err := Diff(nil, cyclic, Options{}); err == nil || !strings.Contains(err.Error(), "cyclic foreign key dependency") {
				t.Errorf("Diff(cyclic seeded tables) = %v, want cyclic foreign key dependency error", err)
			}
		})
	}
}
