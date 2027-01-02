package sqlmigrate

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader/access"
	ir "github.com/parable-work/superschematic/ir"
)

// sourceAudiences are the @audience of each type of the cases below: "-"
// for none, else its owner and, after an arrow, its inheritFrom.
type sourceAudiences map[string]string

// sourceSchema has a Space, a Folder and a Page that may inherit from either,
// a Note that inherits from its page, and an Other that may inherit from its
// space, so the space may pass its audience on before the page takes it. Each
// has an owner and an editor, either of which its @audience may name.
func sourceSchema(audiences sourceAudiences, levels []string, changes ...func(*ir.Schema)) *ir.Schema {
	s := ir.NewSchema("pages", ir.SchemaKindDB)
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	s.Scalars[uuid.Name] = &ir.ScalarDef{Name: uuid.Name, LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}}
	for name, parents := range map[string][]string{"Space": nil, "Folder": nil, "Page": {"Folder", "Space"}, "Note": {"Page"}, "Other": {"Space"}} {
		td := &ir.TypeDef{Name: name, Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuid, Required: true, Key: true},
			{Name: "owner", TypeRef: uuid},
			{Name: "editor", TypeRef: uuid},
			{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		}}
		for _, parent := range parents {
			td.Fields = append(td.Fields, &ir.FieldDef{Name: strings.ToLower(parent), TypeRef: ir.TypeRef{Name: parent}, Relation: &ir.RelationDef{Type: parent, OnDelete: "SET NULL"}})
		}
		s.Types[name] = td
	}
	for name, audience := range audiences {
		if audience == "-" {
			continue
		}
		owner, parent, _ := strings.Cut(audience, " < ")
		s.Types[name].Audience = &ir.AudienceDef{Owner: owner, InheritFrom: parent, Levels: levels}
		if parent == "" {
			s.Types[name].Audience.Default = ir.AudiencePrivate
		}
	}
	for _, change := range changes {
		change(s)
	}
	access.Expand(s)
	return s
}

func sourceModel(t *testing.T, dialect Dialect, schema *ir.Schema) *Model {
	t.Helper()
	model, err := BuildModel(schema, sqlgen.Options{SchemaName: schema.Name}, dialect)
	if err != nil {
		t.Fatal(err)
	}
	return model
}

// sourceID is an id of the nth row of table: the row's own, and those whom it
// is for, its owner, its editor and the one its audience_edit names.
func sourceID(table, what string, n int) string {
	return plBuildID(fmt.Sprint(1+slices.Index(sourceTables, table)), 10*n+1+slices.Index([]string{"row", "owner", "editor", "named"}, what))
}

var sourceTables = []string{"space", "folder", "page", "note", "other"}

// sourceSeed is the nth row of each table, under one another, whose audience
// is what audiences says, inherit when it says nothing of a table that
// inherits and private when it does not. The folder and the space differ in
// their agent access too.
func sourceSeed(dialect Dialect, from sourceAudiences, audiences map[string]string, levels bool, n int) string {
	var b strings.Builder
	parents := map[string][]string{"page": {"folder", "space"}, "note": {"page"}, "other": {"space"}}
	for _, table := range sourceTables {
		names, values := []string{"id", "owner", "editor", "title"}, []string{sourceID(table, "row", n), sourceID(table, "owner", n), sourceID(table, "editor", n), table}
		for _, parent := range parents[table] {
			names, values = append(names, parent+"_id"), append(values, sourceID(parent, "row", n))
		}
		if audience := from[strings.ToUpper(table[:1])+table[1:]]; audience != "-" {
			value := audiences[table]
			if value == "" {
				value = "private"
				if strings.Contains(audience, "<") {
					value = "inherit"
				}
			}
			names, values = append(names, "audience"), append(values, value)
			if table == "space" {
				names, values = append(names, "agent_access"), append(values, "readOnly")
			}
			if levels {
				names, values = append(names, "audience_edit"), append(values, strings.Trim(plBuildList(dialect, []string{sourceID(table, "named", n)}), "'"))
			}
		}
		fmt.Fprintf(&b, "INSERT INTO %s (%s) VALUES ('%s');\n", table, strings.Join(names, ", "), strings.Join(values, "', '"))
	}
	return b.String()
}

// sourceResolved reads the rows of each @audience table: the audience, the
// resolved lists and the resolved agent access of each.
func sourceResolved(dialect Dialect, audiences sourceAudiences, levels bool) string {
	list := func(column string) string {
		if dialect == SQLite {
			return fmt.Sprintf("CASE WHEN %s IS NULL THEN 'NULL' ELSE COALESCE((SELECT group_concat(value, ',') FROM json_each(%s)), '') END", column, column)
		}
		return fmt.Sprintf("CASE WHEN %s IS NULL THEN 'NULL' ELSE array_to_string(%s, ',') END", column, column)
	}
	var selects []string
	for i, table := range sourceTables {
		if audiences[strings.ToUpper(table[:1])+table[1:]] == "-" {
			continue
		}
		edit := "'-'"
		if levels {
			edit = list("effective_edit")
		}
		selects = append(selects, fmt.Sprintf("SELECT %d, '%s', audience, %s, %s, effective_agents FROM %s", i, table, list("effective_audience"), edit, table))
	}
	return strings.Join(selects, " UNION ALL ") + " ORDER BY 1, 3, 4, 5, 6;"
}

// sourceCase is a change of what the rows of a table with an @audience are
// resolved from, over rows the table holds.
type sourceCase struct {
	name          string
	before, after sourceAudiences
	// seeded are the audiences of the rows that are not their table's.
	seeded map[string]string
	// want is whose list each row holds after the plan: the owner's or the
	// editor's of a table. A table it leaves out keeps its own owner's.
	want map[string]string
	// audiences are the rows' audiences after the plan, where they change.
	audiences map[string]string
	// agents are the rows' resolved agent access, followRole when left out.
	agents map[string]string
}

var sourceCases = []sourceCase{
	{name: "the owner changes",
		before: sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "owner < folder", "Note": "owner < page", "Other": "owner < space"},
		after:  sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "editor < folder", "Note": "owner < page", "Other": "owner < space"},
		seeded: map[string]string{"page": "private"},
		want:   map[string]string{"page": "page.editor", "note": "page.editor", "other": "space.owner"},
		agents: map[string]string{"space": "readOnly", "other": "readOnly"}},
	{name: "the owner of the top of a chain changes",
		before: sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "owner < folder", "Note": "owner < page", "Other": "owner < space"},
		after:  sourceAudiences{"Space": "owner", "Folder": "editor", "Page": "owner < folder", "Note": "owner < page", "Other": "owner < space"},
		want:   map[string]string{"folder": "folder.editor", "page": "folder.editor", "note": "folder.editor", "other": "space.owner"},
		agents: map[string]string{"space": "readOnly", "other": "readOnly"}},
	{name: "the parent changes to one that passes its audience on",
		before: sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "owner < folder", "Note": "owner < page", "Other": "owner < space"},
		after:  sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "owner < space", "Note": "owner < page", "Other": "owner < space"},
		want:   map[string]string{"page": "space.owner", "note": "space.owner", "other": "space.owner"},
		agents: map[string]string{"space": "readOnly", "page": "readOnly", "note": "readOnly", "other": "readOnly"}},
	{name: "the parent changes to one that passed its audience to nobody",
		before: sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "owner < folder", "Note": "owner < page", "Other": "owner"},
		after:  sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "owner < space", "Note": "owner < page", "Other": "owner"},
		want:   map[string]string{"page": "space.owner", "note": "space.owner"},
		agents: map[string]string{"space": "readOnly", "page": "readOnly", "note": "readOnly"}},
	{name: "the parent changes to one that gains an audience",
		before: sourceAudiences{"Space": "-", "Folder": "owner", "Page": "owner < folder", "Note": "owner < page", "Other": "owner"},
		after:  sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "owner < space", "Note": "owner < page", "Other": "owner"},
		want:   map[string]string{"page": "space.owner", "note": "space.owner"}},
	{name: "the parent and the parent's owner change",
		before: sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "owner < folder", "Note": "owner < page", "Other": "owner < space"},
		after:  sourceAudiences{"Space": "editor", "Folder": "owner", "Page": "owner < space", "Note": "owner < page", "Other": "owner < space"},
		want:   map[string]string{"space": "space.editor", "page": "space.editor", "note": "space.editor", "other": "space.editor"},
		agents: map[string]string{"space": "readOnly", "page": "readOnly", "note": "readOnly", "other": "readOnly"}},
	{name: "the parent and the owner change",
		before: sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "owner < folder", "Note": "owner < page", "Other": "owner"},
		after:  sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "editor < space", "Note": "owner < page", "Other": "owner"},
		seeded: map[string]string{"page": "private"},
		want:   map[string]string{"page": "page.editor", "note": "page.editor"},
		agents: map[string]string{"space": "readOnly"}},
	{name: "the parent goes",
		before:    sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "owner < space", "Note": "owner < page", "Other": "owner < space"},
		after:     sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "owner", "Note": "owner < page", "Other": "owner < space"},
		want:      map[string]string{"page": "page.owner", "note": "page.owner", "other": "space.owner"},
		audiences: map[string]string{"page": "private"},
		agents:    map[string]string{"space": "readOnly", "other": "readOnly"}},
	{name: "a parent comes",
		before: sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "owner", "Note": "owner < page", "Other": "owner < space"},
		after:  sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "owner < space", "Note": "owner < page", "Other": "owner < space"},
		want:   map[string]string{"page": "page.owner", "note": "page.owner", "other": "space.owner"},
		agents: map[string]string{"space": "readOnly", "other": "readOnly"}},
	{name: "a parent that gains an audience comes",
		before: sourceAudiences{"Space": "-", "Folder": "owner", "Page": "owner", "Note": "owner < page", "Other": "owner"},
		after:  sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "owner < space", "Note": "owner < page", "Other": "owner"},
		want:   map[string]string{"page": "page.owner", "note": "page.owner"}},
}

// wanted is what sourceResolved answers after the case's plan.
func (tc sourceCase) wanted(levels bool) string {
	var lines []string
	for i, table := range sourceTables {
		typeName := strings.ToUpper(table[:1]) + table[1:]
		if tc.after[typeName] == "-" {
			continue
		}
		audience := tc.audiences[table]
		if audience == "" {
			audience = tc.seeded[table]
		}
		if audience == "" {
			audience = "private"
			if strings.Contains(tc.before[typeName], "<") {
				audience = "inherit"
			}
		}
		of, column, ok := strings.Cut(tc.want[table], ".")
		if !ok {
			of, column = table, "owner"
		}
		list := sourceID(of, column, 0)
		edit := "-"
		if levels {
			edit = list
		}
		agents := tc.agents[table]
		if agents == "" {
			agents = ir.AgentsFollowRole
		}
		lines = append(lines, strings.Join([]string{fmt.Sprint(i), table, audience, list, edit, agents}, "|"))
	}
	return strings.Join(lines, "\n")
}

// sourceRebuilt has SQLite rebuild each of tables, which it does to a table
// whose column takes no value any more, and Postgres alter it.
func sourceRebuilt(tables ...string) func(*ir.Schema) {
	return func(s *ir.Schema) {
		for _, name := range tables {
			fieldNamed(s, name, "title").Required = false
		}
	}
}

// sourceRun is a dialect the cases run on, and what else their plans change.
type sourceRun struct {
	name    string
	dialect Dialect
	changes []func(*ir.Schema)
	levels  []string
	// versioned has the plan make every table @versioned too.
	versioned bool
}

// eachSourceCase runs test for each case on each dialect, with levels and
// without, on SQLite also with the pages or their parents rebuilt, and on
// both with every table made @versioned by the same plan.
func eachSourceCase(t *testing.T, test func(t *testing.T, run sourceRun, tc sourceCase, create string, plan *Plan)) {
	for _, run := range []sourceRun{
		{name: "postgres", dialect: Postgres},
		{name: "sqlite", dialect: SQLite},
		{name: "sqlite, the pages rebuilt", dialect: SQLite, changes: []func(*ir.Schema){sourceRebuilt("Page")}},
		{name: "sqlite, the spaces rebuilt", dialect: SQLite, changes: []func(*ir.Schema){sourceRebuilt("Space")}},
		{name: "postgres, versioned", dialect: Postgres, changes: []func(*ir.Schema){sourceVersioned}, versioned: true},
		{name: "sqlite, versioned", dialect: SQLite, changes: []func(*ir.Schema){sourceVersioned}, versioned: true},
	} {
		for _, levels := range [][]string{nil, {ir.LevelRead, ir.LevelEdit}} {
			run := run
			run.levels = levels
			for _, tc := range sourceCases {
				t.Run(fmt.Sprintf("%s/levels=%v/%s", run.name, len(levels) > 0, tc.name), func(t *testing.T) {
					t.Parallel()
					from := sourceModel(t, run.dialect, sourceSchema(tc.before, levels))
					create, err := CreateSQL(from)
					if err != nil {
						t.Fatal(err)
					}
					plan, err := Diff(from, sourceModel(t, run.dialect, sourceSchema(tc.after, levels, run.changes...)), Options{})
					if err != nil {
						t.Fatal(err)
					}
					test(t, run, tc, create, plan)
				})
			}
		}
	}
}

// sourceStep is step as one script, a transaction, before then. A
// transaction builds no index concurrently.
func sourceStep(step *Step, then string) string {
	statements := strings.ReplaceAll(strings.Join(step.Statements, ";\n"), "CREATE INDEX CONCURRENTLY", "CREATE INDEX")
	return "BEGIN;\n" + statements + ";\nCOMMIT;\n" + then
}

// sourceSteps names the steps of a plan, one a line.
func sourceSteps(plan *Plan) string {
	var b strings.Builder
	for _, step := range plan.Steps {
		fmt.Fprintf(&b, "%d %s %s\n", step.Index, step.Op, step.Subject)
	}
	return b.String()
}

const sourceNulls = "SELECT count(*) FROM page WHERE effective_audience IS NULL;"

// TestAudienceSourceChanges: a plan that changes the owner or the
// inheritFrom of an @audience, or takes the inheritFrom off, leaves every
// row of the table, and every row that inherits from one, resolved as the
// new @audience says, with no write of the row (D156). After no step is a
// row's list null, which is everyone. The same holds of a plan that has
// SQLite rebuild the table, as one does that puts an inheritFrom on or takes
// it off, which changes the default of its audience, or its parents.
func TestAudienceSourceChanges(t *testing.T) {
	eachSourceCase(t, func(t *testing.T, run sourceRun, tc sourceCase, create string, plan *Plan) {
		levels := len(run.levels) > 0
		scripts := []string{sourceSeed(run.dialect, tc.before, tc.seeded, levels, 0) + "SELECT 1;"}
		for _, step := range plan.Steps {
			scripts = append(scripts, sourceStep(step, sourceNulls))
		}
		scripts = append(scripts, sourceResolved(run.dialect, tc.after, levels))
		if run.versioned {
			scripts = append(scripts, sourceHistories(run.dialect, tc.after, levels))
		}
		answers := plBuildScripts(t, run.dialect, create, scripts)
		if run.versioned {
			if got := answers[len(answers)-1]; got != sourceSeeded {
				t.Errorf("after the plan the histories are\n%s\nwant\n%s", got, sourceSeeded)
			}
			answers = answers[:len(answers)-1]
		}
		if answers[0] != "1" {
			t.Fatalf("the rows: %s", answers[0])
		}
		for i, answer := range answers[1 : len(answers)-1] {
			if answer != "0" {
				t.Errorf("after step %d, pages whose list is null: %s", i+1, answer)
			}
		}
		if got, want := answers[len(answers)-1], tc.wanted(levels); got != want {
			t.Errorf("after the plan the rows are\n%s\nwant\n%s", got, want)
		}
		if t.Failed() {
			t.Logf("the steps are\n%s", sourceSteps(plan))
		}
	})
}

// TestAudienceSourceWritesBetweenSteps: the servers write while a plan runs.
// Between any two steps of the plans of TestAudienceSourceChanges a parent
// may go to another owner, and a server of the previous version may insert a
// page and say nothing of its audience. No write is refused, no page's list
// is null, and after the plan each row holds what resolving it again gives.
// Each step has rows of its own, which nothing writes after it.
func TestAudienceSourceWritesBetweenSteps(t *testing.T) {
	eachSourceCase(t, func(t *testing.T, run sourceRun, tc sourceCase, create string, plan *Plan) {
		levels := len(run.levels) > 0
		writes := func(n int) string {
			var b strings.Builder
			fmt.Fprintf(&b, "INSERT INTO page (id, owner, editor, title, folder_id, space_id) VALUES ('%s');\n", strings.Join([]string{
				sourceID("page", "row", 200+n), sourceID("page", "owner", 200+n), sourceID("page", "editor", 200+n), "page",
				sourceID("folder", "row", n), sourceID("space", "row", n)}, "', '"))
			// The parents last: nothing but the plan has the pages follow.
			for _, table := range []string{"page", "folder", "space"} {
				fmt.Fprintf(&b, "UPDATE %s SET owner = '%s', editor = '%s' WHERE id = '%s';\n", table,
					sourceID(table, "owner", 100+n), sourceID(table, "editor", 100+n), sourceID(table, "row", n))
			}
			return b.String()
		}
		seed := ""
		for n := range len(plan.Steps) + 1 {
			seed += sourceSeed(run.dialect, tc.before, tc.seeded, levels, n)
		}
		scripts := []string{seed + writes(0) + sourceNulls}
		for i, step := range plan.Steps {
			scripts = append(scripts, sourceStep(step, writes(i+1)+sourceNulls))
		}
		// Parents first, so one pass resolves every chain.
		again := ""
		for _, table := range sourceTables {
			if tc.after[strings.ToUpper(table[:1])+table[1:]] != "-" {
				again += fmt.Sprintf("UPDATE %s SET audience = audience;\n", table)
			}
		}
		resolved := sourceResolved(run.dialect, tc.after, levels)
		answers := plBuildScripts(t, run.dialect, create, append(scripts, resolved, again+resolved))
		for i, answer := range answers[:len(answers)-2] {
			if answer != "0" {
				t.Errorf("after step %d and the writes, pages whose list is null: %s", i, answer)
			}
		}
		if got, want := answers[len(answers)-2], answers[len(answers)-1]; got != want {
			t.Errorf("after the plan the rows are\n%s\nand resolved again\n%s", got, want)
		}
		if t.Failed() {
			t.Logf("the steps are\n%s", sourceSteps(plan))
		}
	})
}

// resolving are the subjects of the steps of plan that resolve the rows of
// an @audience table.
func resolving(plan *Plan) []string {
	var subjects []string
	for _, step := range plan.Steps {
		if slices.ContainsFunc(step.Statements, func(statement string) bool {
			return strings.HasPrefix(strings.ReplaceAll(statement, `"`, ""), "UPDATE ") && strings.Contains(strings.ReplaceAll(statement, `"`, ""), " SET audience = ")
		}) {
			subjects = append(subjects, step.Subject)
		}
	}
	return subjects
}

// olderFunctions has the audience functions of m as another compiler might
// have written them: the same sources, in another text.
func olderFunctions(m *Model) *Model {
	for _, f := range m.Functions {
		if strings.HasSuffix(f.Name, "_audience") || strings.HasSuffix(f.Name, "_audience_cascade") {
			f.Definition = strings.Replace(f.Definition, "(D156)", "(an older compiler)", 1)
		}
	}
	return m
}

// TestAudienceSourceThatStays: on Postgres, a plan that renames the tables
// and columns an @audience reads, or that a newer compiler makes of a schema
// that did not change, writes the functions again and resolves no row. One
// of the same two models with another owner or parent does, so a model
// recorded before a compiler could tell is enough.
func TestAudienceSourceThatStays(t *testing.T) {
	audiences := sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "owner < folder", "Note": "owner < page", "Other": "owner < space"}
	renameField := func(typeName, from, to string) func(*ir.Schema) {
		return func(s *ir.Schema) {
			fieldNamed(s, typeName, from).Name = to
			switch audience := typeNamed(s, typeName).Audience; from {
			case audience.Owner:
				audience.Owner = to
			case audience.InheritFrom:
				audience.InheritFrom = to
			}
		}
	}
	renameType := func(from, to string) func(*ir.Schema) {
		return func(s *ir.Schema) {
			s.Types[to] = s.Types[from]
			delete(s.Types, from)
			s.Types[to].Name = to
			for _, td := range s.Types {
				for _, fd := range td.Fields {
					if fd.Relation != nil && fd.Relation.Type == from {
						fd.TypeRef.Name, fd.Relation.Type = to, to
					}
				}
			}
		}
	}
	for _, tc := range []struct {
		name    string
		after   sourceAudiences
		change  func(*ir.Schema)
		renames []Rename
		want    []string
	}{
		{name: "the compiler alone"},
		{name: "the owner's column", change: renameField("Page", "owner", "author"), renames: []Rename{{From: "page.owner", To: "page.author"}}},
		{name: "the parent's column", change: renameField("Page", "folder", "binder"), renames: []Rename{{From: "page.folder_id", To: "page.binder_id"}}},
		{name: "the parent's table", change: renameType("Folder", "Binder"), renames: []Rename{{From: "folder", To: "binder"}}},
		{name: "the table", change: renameType("Page", "Leaf"), renames: []Rename{{From: "page", To: "leaf"}}},
		{name: "the owner", after: sourceAudiences{"Page": "editor < folder"}, want: []string{"function/page_audience"}},
		{name: "the parent", after: sourceAudiences{"Page": "owner < space"}, want: []string{"function/page_audience"}},
		{name: "the owner, and the parent's table is renamed", after: sourceAudiences{"Page": "editor < folder"}, change: renameType("Folder", "Binder"),
			renames: []Rename{{From: "folder", To: "binder"}}, want: []string{"function/page_audience"}},
	} {
		for _, levels := range [][]string{nil, {ir.LevelRead, ir.LevelEdit}} {
			t.Run(fmt.Sprintf("levels=%v/%s", len(levels) > 0, tc.name), func(t *testing.T) {
				after := maps.Clone(audiences)
				maps.Copy(after, tc.after)
				var changes []func(*ir.Schema)
				if tc.change != nil {
					changes = append(changes, tc.change)
				}
				from := olderFunctions(sourceModel(t, Postgres, sourceSchema(audiences, levels)))
				plan, err := Diff(from, sourceModel(t, Postgres, sourceSchema(after, levels, changes...)), Options{Renames: tc.renames})
				if err != nil {
					t.Fatal(err)
				}
				want := tc.want
				if len(want) > 0 && len(levels) > 0 {
					want = append(slices.Clone(want), "function/page_audience_cascade") // the notes, by their levels' key
				}
				if got := resolving(plan); !slices.Equal(got, want) {
					t.Errorf("the steps that resolve rows are %v, want %v, of\n%s", got, want, sourceSteps(plan))
				}
				if !strings.Contains(sourceSteps(plan), "replaceFunction function/space_audience\n") {
					t.Errorf("the older functions stay:\n%s", sourceSteps(plan))
				}
			})
		}
	}
}

// TestAudienceParentGoesWithLinks: a row that inherits, of a table with
// links, is also for whom its own lists name (#1360). With its inheritFrom
// taken off it is named, not private, and theirs still.
func TestAudienceParentGoesWithLinks(t *testing.T) {
	links := func(s *ir.Schema) {
		for _, td := range s.Types {
			if td.Audience != nil {
				td.Audience.Links = "ShareLink"
			}
		}
	}
	levels := []string{ir.LevelRead, ir.LevelEdit}
	before := sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "owner < space", "Note": "owner < page", "Other": "owner < space"}
	after := maps.Clone(before)
	after["Page"] = "owner"
	for _, dialect := range []Dialect{SQLite, Postgres} {
		t.Run(string(dialect), func(t *testing.T) {
			t.Parallel()
			from := sourceModel(t, dialect, sourceSchema(before, levels, links))
			create, err := CreateSQL(from)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := Diff(from, sourceModel(t, dialect, sourceSchema(after, levels, links)), Options{})
			if err != nil {
				t.Fatal(err)
			}
			scripts := []string{sourceSeed(dialect, before, nil, true, 0)}
			for _, step := range plan.Steps {
				scripts = append(scripts, sourceStep(step, sourceNulls))
			}
			answers := plBuildScripts(t, dialect, create, append(scripts, sourceResolved(dialect, after, true)))
			page := sourceID("page", "owner", 0) + "," + sourceID("page", "named", 0)
			if want := "2|page|named|" + page + "|" + page + "|followRole"; !strings.Contains(answers[len(answers)-1], want) {
				t.Errorf("the rows are\n%s\nwant\n%s", answers[len(answers)-1], want)
			}
			if note := "3|note|inherit|" + page + "," + sourceID("note", "named", 0); !strings.Contains(answers[len(answers)-1], note) {
				t.Errorf("the rows are\n%s\nwant\n%s", answers[len(answers)-1], note)
			}
			hazards := ""
			for _, step := range plan.Steps {
				for _, h := range step.Hazards {
					hazards += h.Reason + "\n"
				}
			}
			if want := "the step sets the audience of each to named, so it is its owner's and theirs whom its own lists name"; !strings.Contains(hazards, want) {
				t.Errorf("no hazard says %q:\n%s", want, hazards)
			}
		})
	}
}

// TestAudienceSourceOfATree: a table that inherits from itself. Each row
// below the top follows it, whichever of them the step comes to first, when
// the owner changes, and when the table comes to inherit from itself.
func TestAudienceSourceOfATree(t *testing.T) {
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	schema := func(owner, parent string) *ir.Schema {
		return sourceSchema(sourceAudiences{"Space": "owner", "Folder": "-", "Page": "-", "Note": "-", "Other": "-"}, nil, func(s *ir.Schema) {
			s.Types["Topic"] = &ir.TypeDef{Name: "Topic", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: uuid, Required: true, Key: true},
				{Name: "owner", TypeRef: uuid},
				{Name: "editor", TypeRef: uuid},
				{Name: "above", TypeRef: ir.TypeRef{Name: "Topic"}, Relation: &ir.RelationDef{Type: "Topic", OnDelete: "SET NULL"}},
				{Name: "space", TypeRef: ir.TypeRef{Name: "Space"}, Relation: &ir.RelationDef{Type: "Space", OnDelete: "SET NULL"}},
			}, Audience: &ir.AudienceDef{Owner: owner, InheritFrom: parent}}
		})
	}
	id := func(row, what int) string { return plBuildID("8", 10*row+what) }
	// The rows 1 to 6, each above the next, then turned round, so three of
	// them come before the one above them and three after it.
	seed := fmt.Sprintf("INSERT INTO space (id, owner, editor, title, audience) VALUES ('%s', '%s', '%s', 'space', 'private');\n",
		sourceID("space", "row", 0), sourceID("space", "owner", 0), sourceID("space", "editor", 0))
	for row := 1; row <= 6; row++ {
		seed += fmt.Sprintf("INSERT INTO topic (id, owner, editor, space_id, audience) VALUES ('%s', '%s', '%s', '%s', 'inherit');\n",
			id(row, 1), id(row, 2), id(row, 3), sourceID("space", "row", 0))
	}
	order := []int{4, 6, 2, 5, 1, 3}
	for i, row := range order[1:] {
		seed += fmt.Sprintf("UPDATE topic SET above_id = '%s' WHERE id = '%s';\n", id(order[i], 1), id(row, 1))
	}
	for _, tc := range []struct {
		name                  string
		owner, parent         string
		afterOwner, afterFrom string
	}{
		{"the owner changes", "owner", "above", "editor", "above"},
		{"it comes to inherit from itself", "editor", "space", "editor", "above"},
	} {
		for _, dialect := range []Dialect{SQLite, Postgres} {
			t.Run(string(dialect)+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				from := sourceModel(t, dialect, schema(tc.owner, tc.parent))
				create, err := CreateSQL(from)
				if err != nil {
					t.Fatal(err)
				}
				plan, err := Diff(from, sourceModel(t, dialect, schema(tc.afterOwner, tc.afterFrom)), Options{})
				if err != nil {
					t.Fatal(err)
				}
				scripts := []string{seed}
				for _, step := range plan.Steps {
					scripts = append(scripts, sourceStep(step, "SELECT 1;"))
				}
				list := fmt.Sprintf("ARRAY['%s']::UUID[]", id(order[0], 3))
				if dialect == SQLite {
					list = fmt.Sprintf("json_array('%s')", id(order[0], 3))
				}
				answers := plBuildScripts(t, dialect, create, append(scripts, "SELECT count(*) FROM topic WHERE effective_audience = "+list+";"))
				if got := answers[len(answers)-1]; got != "6" {
					t.Errorf("%s of the 6 rows are for the top one's editor; the steps are\n%s%s", got, sourceSteps(plan), strings.Join(answers, "\n"))
				}
			})
		}
	}
}
