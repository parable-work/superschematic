package sqlmigrate

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/erasure"
	ir "github.com/parable-work/superschematic/ir"
)

// TestALinkOverRowsThatAreThere: a link that a row of the previous version may
// have is added in contract and validated there, with a hazard. One whose own
// column is new, and empty in those rows, goes in expand. On SQLite the trigger
// that empties a link comes in the phase of its foreign key.
func TestALinkOverRowsThatAreThere(t *testing.T) {
	const link = "table/order_line/constraint/fk_order_line_moved_from"
	held := &ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion}
	north, first := "north", "b0000000-0000-4000-8000-000000000001"
	regionOf := func(s *ir.Schema, typeName string, def *string) {
		addField(s, typeName, &ir.FieldDef{Name: "region", TypeRef: stringRef, Required: true, Default: def})
	}
	moved := func(s *ir.Schema, link *ir.RelationDef) {
		addField(s, "OrderLine", &ir.FieldDef{Name: "movedFrom", TypeRef: uuidRef, Relation: link})
	}
	for _, tc := range []struct {
		say           string
		before, after func(*ir.Schema)
		phase         string
		warns         bool
	}{
		{"the link's column is new", linkRegions, linkLine(held), "expand", false},
		{"its pair alone is new, and has a default",
			func(s *ir.Schema) { regionOf(s, "Order", nil); moved(s, nil) },
			func(s *ir.Schema) { regionOf(s, "Order", nil); regionOf(s, "OrderLine", &north); moved(s, held) }, "contract", true},
		{"the link's column is new, and has a default", linkRegions, func(s *ir.Schema) {
			linkLine(&ir.RelationDef{Type: "Order", OnDelete: "RESTRICT"})(s)
			from := fieldNamed(s, "OrderLine", "movedFrom")
			from.Required, from.Default = true, &first
		}, "contract", true},
	} {
		pc := planCase{before: tc.before, after: tc.after}
		for _, step := range forSQLite(pc).plan(t).Steps {
			if step.Op == string(opCreateTrigger) && string(step.Phase) != tc.phase {
				t.Errorf("%s: on SQLite the trigger that empties the link comes in %s, want %s", tc.say, step.Phase, tc.phase)
			}
		}
		plan := pc.plan(t)
		for _, op := range []string{"addForeignKey", "validateForeignKey"} {
			if want := tc.phase + " " + op + " " + link; !slices.Contains(stepLines(plan), want) {
				t.Errorf("%s: the plan lacks %q:\n%s", tc.say, want, strings.Join(stepLines(plan), "\n"))
			}
		}
		warned := slices.ContainsFunc(plan.Steps, func(step *Step) bool { return step.Subject == link && len(step.Hazards) > 0 })
		if warned != tc.warns {
			t.Errorf("%s: a hazard is %v, want %v", tc.say, warned, tc.warns)
		}
	}
}

// TestTheKeyOfAPairRefusesNoRow: the unique constraint that the build adds for
// the pairs of a link holds a column that is unique by itself, the key, a
// @unique field or a unique index's, so nothing can break it. A column that
// becomes unique in the same plan is not so in the rows that are there.
func TestTheKeyOfAPairRefusesNoRow(t *testing.T) {
	field := func(s *ir.Schema) { fieldNamed(s, "Order", "code").Unique = true }
	index := func(s *ir.Schema) { addOrderIndex(s, ir.IndexDef{Keys: ir.IndexKeys("code"), Unique: true}) }
	for say, tc := range map[string]struct {
		before, after func(s *ir.Schema)
		warns         bool
	}{
		"a @unique field":                  {field, field, false},
		"a unique index":                   {index, index, false},
		"a field that becomes @unique":     {func(*ir.Schema) {}, field, true},
		"a field that gets a unique index": {func(*ir.Schema) {}, index, true},
	} {
		with := func(unique func(*ir.Schema), link *ir.RelationDef) func(*ir.Schema) {
			return func(s *ir.Schema) {
				linkRegions(s)
				unique(s)
				addField(s, "OrderLine", &ir.FieldDef{Name: "orderCode", TypeRef: fieldNamed(s, "Order", "code").TypeRef, Relation: link})
			}
		}
		plan := planCase{before: with(tc.before, nil), after: with(tc.after, &ir.RelationDef{Type: "Order", OnDelete: "RESTRICT", Value: "code", Within: inRegion})}.plan(t)
		added, hazards := false, 0
		for _, step := range plan.Steps {
			if strings.HasPrefix(step.Subject, "table/order/constraint/order_region_code") {
				added, hazards = true, hazards+len(step.Hazards)
				if step.Phase != Expand {
					t.Errorf("%s: %s comes in %s", say, step.Subject, step.Phase)
				}
			}
		}
		if hazards > 0 != tc.warns {
			t.Errorf("%s: the key of the pair has %d hazards, want one: %v", say, hazards, tc.warns)
		}
		if !added {
			t.Errorf("%s: the plan adds no key for the pair:\n%s", say, strings.Join(stepLines(plan), "\n"))
		}
	}
}

// TestAnIndexThatALinkNeedsStays: Postgres ties a foreign key to one unique
// index, and drops none that a key is tied to. So a plan that would change it,
// or put another in its place, is refused before anything runs, whichever of
// the two versions has the link, and by whatever name. drop-the-table-of-a-link
// runs the plans that take the link out first.
func TestAnIndexThatALinkNeedsStays(t *testing.T) {
	link := &ir.RelationDef{Type: "Order", OnDelete: "RESTRICT", Value: "code"}
	field := func(s *ir.Schema) { linkLineToCode(s, link) }
	const refused = "Postgres drops no index that a foreign key refers to: take the link out in one deploy, change the index in the next, and put the link back in a third"
	for _, tc := range []struct {
		say           string
		before, after func(*ir.Schema)
		renames       []Rename
		want          string
	}{
		{"the index changes", linkLineToIndex(link), linkLineToIndex(link, "total"), nil, refused},
		{"the index changes, and the link goes", linkLineToIndex(link), linkLineToIndex(nil, "total"), nil, refused},
		{"the index changes, and the link comes", linkLineToIndex(nil), linkLineToIndex(link, "total"), nil, ""},
		{"the index changes, and the link has another name", linkLineToIndex(link), func(s *ir.Schema) {
			linkLineToIndex(link, "total")(s)
			fieldNamed(s, "OrderLine", "orderCode").Name = "madeFor"
		}, []Rename{{From: "order_line.order_code", To: "order_line.made_for"}}, refused},
		{"an index takes the place of a unique field", field, linkLineToIndex(link), nil, refused},
		{"a unique field takes the place of an index", linkLineToIndex(link), field, nil, refused},
		{"an index takes the place of a unique field, and the link comes", func(s *ir.Schema) { linkLineToCode(s, nil) }, linkLineToIndex(link), nil, refused},
		{"the unique field goes with the link", field, linkLineToIndex(nil), nil, ""},
	} {
		from, to := planCase{before: tc.before, after: tc.after}.models(t)
		_, err := Diff(from, to, Options{Renames: tc.renames})
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: got %v, want %q", tc.say, err, tc.want)
		}
	}
}

// TestALinkByAValueStaysInItsTenant: a value that each tenant may have once
// names the row of the link's own tenant alone, and a delete of that row
// empties the links of this tenant and no other.
func TestALinkByAValueStaysInItsTenant(t *testing.T) {
	schema := func() *ir.Schema {
		s := multiTenantMigrateSchema(true)
		addField(s, "Issue", &ir.FieldDef{Name: "tag", TypeRef: stringRef, Relation: &ir.RelationDef{Type: "Tag", OnDelete: "SET NULL", Value: "label"}})
		return s
	}
	id := func(kind string, n int) string { return fmt.Sprintf("%s0000000-0000-4000-8000-%012d", kind, n) }
	issue := func(n, tenant int, tag string) string {
		return fmt.Sprintf("INSERT INTO issue (tenant_id, id, project_id, reporter_id, title, tag) VALUES ('%s', '%s', '%s', '%s', 't', '%s');", id("a", tenant), id("e", n), id("c", tenant), id("b", 1), tag)
	}
	var seed strings.Builder
	fmt.Fprintf(&seed, "INSERT INTO \"user\" (id, email) VALUES ('%s', 'ada@example.com');\n", id("b", 1))
	for n := 1; n <= 2; n++ {
		fmt.Fprintf(&seed, "INSERT INTO workspace (id, domain) VALUES ('%s', 'w%d.example');\n", id("a", n), n)
		fmt.Fprintf(&seed, "INSERT INTO project (tenant_id, id, slug, code, owner_id) VALUES ('%s', '%s', 'core', 'CORE', '%s');\n", id("a", n), id("c", n), id("b", 1))
		fmt.Fprintf(&seed, "INSERT INTO tag (tenant_id, id, label) VALUES ('%s', '%s', 'red');\n%s\n", id("a", n), id("d", n), issue(n, n, "red"))
	}
	fmt.Fprintf(&seed, "INSERT INTO tag (tenant_id, id, label) VALUES ('%s', '%s', 'blue');\nSELECT count(*) FROM issue;", id("a", 1), id("d", 3))
	const refused = "refused"
	cases := []struct{ sql, want string }{
		{seed.String(), "2"},
		{issue(3, 2, "blue"), refused},
		{fmt.Sprintf("UPDATE issue SET tag = 'blue' WHERE id = '%s';", id("e", 2)), refused},
		{fmt.Sprintf("DELETE FROM tag WHERE id = '%s';\nSELECT COALESCE(tag, 'none') FROM issue ORDER BY id;", id("d", 1)), "none\nred"},
		{fmt.Sprintf("SELECT count(*) FROM issue WHERE tenant_id = '%s';", id("a", 1)), "1"},
	}
	scripts := make([]string, len(cases))
	for i, c := range cases {
		scripts[i] = c.sql
	}
	for _, dialect := range []Dialect{Postgres, SQLite} {
		t.Run(string(dialect), func(t *testing.T) {
			model, err := BuildModel(schema(), sqlgen.Options{SchemaName: "saas-db"}, dialect)
			if err != nil {
				t.Fatal(err)
			}
			create, err := CreateSQL(model)
			if err != nil {
				t.Fatal(err)
			}
			for i, answer := range plBuildScripts(t, dialect, create, scripts) {
				if cases[i].want == refused && strings.Contains(strings.ToLower(answer), "foreign key") {
					continue
				}
				if answer != cases[i].want {
					t.Errorf("%s\nanswered %s\nwant %s", cases[i].sql, answer, cases[i].want)
				}
			}
		})
	}
}

// TestErasureFenceFollowsAValue: a task that names its project by a value of the
// project is fenced with the project's workspace, as one that names it by its
// key is, and so is a step of the task, which the fence reaches through it.
func TestErasureFenceFollowsAValue(t *testing.T) {
	create, err := CreateSQL(plBuildShareModel(t, "fixture-erasure-db", Postgres, func(s *ir.Schema) {
		sqlutil.FieldNamed(s.Types["Project"], "name").Unique = true
		project := sqlutil.FieldNamed(s.Types["Task"], "project")
		project.TypeRef.Name = "string"
		project.Relation.Value, project.Relation.OnDelete = "name", "CASCADE"
		s.Types["Step"] = &ir.TypeDef{Name: "Step", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true, AutoGenerated: true},
			{Name: "task", TypeRef: ir.TypeRef{Name: "Task"}, Required: true, Relation: &ir.RelationDef{Type: "Task"}},
		}}
		if err := erasure.BuildGraphs(s); err != nil {
			t.Fatal(err)
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	id := func(kind string, n int) string { return fmt.Sprintf("%s0000000-0000-4000-8000-%012d", kind, n) }
	task := func(n int, project string) string {
		return fmt.Sprintf("INSERT INTO task (task_id, project, title) VALUES ('%s', '%s', 't');", id("c", n), project)
	}
	step := func(n, of int) string {
		return fmt.Sprintf("INSERT INTO step (id, task_id) VALUES ('%s', '%s');", id("e", n), id("c", of))
	}
	var seed strings.Builder
	for n, name := range []string{"one", "two"} {
		fmt.Fprintf(&seed, "INSERT INTO workspace (id, name) VALUES ('%s', 'w');\n", id("a", n+1))
		fmt.Fprintf(&seed, "INSERT INTO project (id, workspace_id, name) VALUES ('%s', '%s', '%s');\n%s\n", id("b", n+1), id("a", n+1), name, task(n+1, name))
	}
	fmt.Fprintf(&seed, "INSERT INTO erasure_request (id, root_type, root_id, stage) VALUES ('%s', 'Workspace', '%s', 'fenced');\nSELECT 1;", id("d", 1), id("a", 1))
	const refused = "root_fenced"
	cases := []struct{ sql, want string }{
		{seed.String(), "1"},
		{task(3, "one"), refused},
		{fmt.Sprintf("UPDATE task SET title = 'x' WHERE task_id = '%s';", id("c", 1)), refused},
		{step(1, 1), refused},
		{task(4, "two") + "\n" + step(2, 2) + "\nSELECT count(*) FROM task, step;", "3"},
	}
	scripts := make([]string, len(cases))
	for i, c := range cases {
		scripts[i] = c.sql
	}
	for i, answer := range plBuildScripts(t, Postgres, create, scripts) {
		if want := cases[i].want; answer != want && (want != refused || !strings.Contains(answer, refused)) {
			t.Errorf("%s\nanswered %s\nwant %s", cases[i].sql, answer, want)
		}
	}
}
