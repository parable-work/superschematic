package sqlmigrate

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader/access"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// plBuildRow is one row of the truth table: a folder, or a document in one.
type plBuildRow struct {
	table, id, parent, audience, everyone, owner string
	// lists are the principals the row names at read, comment and edit.
	lists [3][]string
}

var plBuildLevels = []string{"read", "comment", "edit"}

// plBuildCaller is a kind of caller: the ids of its audience, and whether a
// null of a table with neither public rows nor links is for it.
type plBuildCaller struct {
	kind string
	ids  []string
	// signedIn is a caller who is no guest, no link alone and not nobody;
	// nobody is a request with no caller.
	signedIn, nobody bool
}

// plBuildWorld is the reference: what the rows' audiences say in the words
// of the contract (#1360), worked out with no resolved column.
type plBuildWorld struct {
	public, links bool
	rows          map[string]*plBuildRow
	order         []string
}

// members is whether everyone, on the world's tables, is the principal of
// the members, which is what ir.AudienceDef.Members says of them.
func (w *plBuildWorld) members() bool { return w.public || w.links }

// may is whether caller holds the level-th level of the row id.
func (w *plBuildWorld) may(caller plBuildCaller, id string, level int) bool {
	r := w.rows[id]
	if !w.members() && w.everyones(id, level) {
		return caller.signedIn || caller.nobody
	}
	owns := slices.Contains(caller.ids, r.owner)
	listed := false
	for _, list := range r.lists[level:] {
		for _, principal := range list {
			listed = listed || slices.Contains(caller.ids, principal)
		}
	}
	open := level <= slices.Index(plBuildLevels, r.everyone)
	switch r.audience {
	case "public":
		return level == 0 || open && caller.signedIn || owns || listed
	case "everyone":
		return open && caller.signedIn || owns || listed
	case "private":
		return owns
	case "named":
		return owns || listed
	}
	if w.rows[r.parent] == nil {
		return owns || w.links && listed
	}
	return w.may(caller, r.parent, level) || w.links && listed
}

// everyones is whether a row of a table with neither public rows nor links
// is everyone's at a level. Such a row keeps no list, so a guest or a link it names is
// not told from any other, and reads it no more than they do; whoever
// signs in, or asks with no caller, does.
func (w *plBuildWorld) everyones(id string, level int) bool {
	r := w.rows[id]
	if r == nil {
		return false
	}
	return r.audience == "everyone" && level <= slices.Index(plBuildLevels, r.everyone) ||
		r.audience == "inherit" && w.everyones(r.parent, level)
}

// reads is what a read's one condition makes of a resolved column:
// the caller is in the list, or the column is null and stands for them.
func (w *plBuildWorld) reads(caller plBuildCaller, resolved string) bool {
	if resolved == "NULL" {
		return w.public || caller.signedIn || caller.nobody
	}
	ids := caller.ids
	if caller.signedIn && w.members() {
		ids = append(slices.Clone(ids), ir.MembersPrincipal)
	}
	return slices.ContainsFunc(strings.Split(resolved, ","), func(id string) bool { return slices.Contains(ids, id) })
}

func (w *plBuildWorld) add(r *plBuildRow) {
	w.rows[r.id] = r
	w.order = append(w.order, r.id)
}

// callers are every kind of caller of the row id: its owner, each principal
// it and those it inherits from name at each level, a signed-in stranger, a
// guest and a link alone that nothing names, a guest and a link alone each
// list names, and nobody.
func (w *plBuildWorld) callers(id string) []plBuildCaller {
	callers := []plBuildCaller{
		{kind: "a signed-in stranger", ids: []string{plBuildID("a", 1)}, signedIn: true},
		{kind: "a guest", ids: []string{plBuildID("a", 2)}},
		{kind: "a link alone", ids: []string{plBuildID("a", 3)}},
		{kind: "nobody", nobody: true},
	}
	for at := w.rows[id]; at != nil; at = w.rows[at.parent] {
		callers = append(callers, plBuildCaller{kind: "the owner of " + at.id, ids: []string{at.owner}, signedIn: true})
		for i, list := range at.lists {
			for _, principal := range list {
				callers = append(callers,
					plBuildCaller{kind: "whom " + at.id + " names at " + plBuildLevels[i], ids: []string{principal}, signedIn: true},
					plBuildCaller{kind: "a guest " + at.id + " names at " + plBuildLevels[i], ids: []string{plBuildID("a", 2), principal}},
					plBuildCaller{kind: "a link alone to " + at.id + " at " + plBuildLevels[i], ids: []string{principal}})
			}
		}
	}
	return callers
}

func plBuildID(kind string, n int) string {
	return fmt.Sprintf("%s0000000-0000-4000-8000-%012d", kind, n)
}

// plBuildTable is every audience a row can have: each value, at each level
// everyone may hold, at the top and below each of the others, in a folder
// and in a document, and two levels further down.
func plBuildTable(public, links bool) *plBuildWorld {
	w := &plBuildWorld{public: public, links: links, rows: map[string]*plBuildRow{}}
	values := []string{"everyone", "private", "named", "inherit"}
	if public {
		values = append(values, "public")
	}
	n := 0
	row := func(table, parent, audience, everyone string) string {
		n++
		r := &plBuildRow{table: table, id: plBuildID("1", n), parent: parent, audience: audience, everyone: everyone, owner: plBuildID("2", n)}
		for i := range r.lists {
			r.lists[i] = []string{plBuildID(fmt.Sprint(3+i), n)}
		}
		w.add(r)
		return r.id
	}
	var tops []string
	for _, audience := range values {
		for _, everyone := range plBuildLevels {
			tops = append(tops, row("folder", "", audience, everyone))
		}
	}
	for _, top := range tops {
		for _, audience := range values {
			row("document", top, audience, "comment")
			below := row("folder", top, audience, "edit")
			if audience == "inherit" {
				row("document", row("folder", below, "inherit", "read"), "inherit", "read")
			}
		}
	}
	return w
}

func plBuildList(dialect Dialect, ids []string) string {
	if dialect == SQLite {
		if len(ids) == 0 {
			return "'[]'"
		}
		return `'["` + strings.Join(ids, `","`) + `"]'`
	}
	return "'{" + strings.Join(ids, ",") + "}'"
}

func plBuildText(value string) string {
	if value == "" {
		return "NULL"
	}
	return "'" + value + "'"
}

func (r *plBuildRow) columns(dialect Dialect) map[string]string {
	parent := map[string]string{"folder": "parent_id", "document": "folder_id"}[r.table]
	return map[string]string{
		parent: plBuildText(r.parent), "audience": plBuildText(r.audience), "audience_everyone": plBuildText(r.everyone), "created_by": plBuildText(r.owner),
		"audience_named": plBuildList(dialect, r.lists[0]), "audience_comment": plBuildList(dialect, r.lists[1]), "audience_edit": plBuildList(dialect, r.lists[2]),
	}
}

func (r *plBuildRow) insert(dialect Dialect) string {
	names, values := []string{"id"}, []string{plBuildText(r.id)}
	if r.table == "folder" {
		names, values = append(names, "name"), append(values, "'f'")
	} else {
		names, values = append(names, "title"), append(values, "'d'")
	}
	columns := r.columns(dialect)
	for _, name := range plBuildSorted(columns) {
		names, values = append(names, name), append(values, columns[name])
	}
	return fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s);\n", r.table, strings.Join(names, ", "), strings.Join(values, ", "))
}

func (r *plBuildRow) update(dialect Dialect) string {
	columns := r.columns(dialect)
	var set []string
	for _, name := range plBuildSorted(columns) {
		set = append(set, name+" = "+columns[name])
	}
	return fmt.Sprintf("UPDATE %s SET %s WHERE id = %s;\n", r.table, strings.Join(set, ", "), plBuildText(r.id))
}

func plBuildSorted(columns map[string]string) []string {
	names := make([]string, 0, len(columns))
	for name := range columns {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// plBuildResolved reads every row's resolved columns: its id, and for each
// level the ids that hold it, or NULL.
func plBuildResolved(dialect Dialect) string {
	list := func(column string) string {
		if dialect == SQLite {
			return fmt.Sprintf("CASE WHEN %s IS NULL THEN 'NULL' ELSE COALESCE((SELECT group_concat(value, ',') FROM json_each(%s)), '') END", column, column)
		}
		return fmt.Sprintf("CASE WHEN %s IS NULL THEN 'NULL' ELSE array_to_string(%s, ',') END", column, column)
	}
	var selects []string
	for _, table := range []string{"folder", "document"} {
		selects = append(selects, fmt.Sprintf("SELECT id, %s, %s, %s FROM %s", list("effective_audience"), list("effective_comment"), list("effective_edit"), table))
	}
	return strings.Join(selects, " UNION ALL ") + ";"
}

// check holds the resolved columns answer to the reference, for every row,
// level and kind of caller.
func (w *plBuildWorld) check(t *testing.T, when, answer string) {
	t.Helper()
	resolved := map[string][]string{}
	for _, line := range strings.Split(answer, "\n") {
		if parts := strings.Split(line, "|"); len(parts) == 4 {
			resolved[parts[0]] = parts[1:]
		} else {
			t.Fatalf("%s: %s", when, line)
		}
	}
	checked, wrong := 0, 0
	for _, id := range w.order {
		row := resolved[id]
		if row == nil {
			t.Fatalf("%s: no row %s", when, id)
		}
		for level, name := range plBuildLevels {
			if row[level] == "NULL" && w.members() && (level > 0 || !w.public) {
				t.Errorf("%s: %s of %s is null, which only read of a public row is", when, name, id)
			}
			for _, caller := range w.callers(id) {
				checked++
				if got, want := w.reads(caller, row[level]), w.may(caller, id, level); got != want {
					if wrong++; wrong <= 10 {
						r := w.rows[id]
						t.Errorf("%s: %s may %s the %s %s (%s, everyone %s, in %s): %v, want %v; resolved %s", when, caller.kind, name, r.table, id, r.audience, r.everyone, r.parent, got, want, row[level])
					}
				}
			}
		}
	}
	if wrong > 10 {
		t.Errorf("%s: %d more", when, wrong-10)
	}
	if checked < 1000 {
		t.Errorf("%s: %d cases checked", when, checked)
	}
}

// plBuildLevelsModel is fixture-audience-levels-db with public and links on
// or off for its folders and documents, and with changes made to it.
func plBuildLevelsModel(t *testing.T, dialect Dialect, public, links bool, changes ...func(schema *ir.Schema)) *Model {
	t.Helper()
	schema, err := loader.LoadService("../loader/tsreader/testdata/services/fixture-audience-levels-db")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Folder", "Document"} {
		audience := *schema.Types[name].Audience
		audience.Public = public
		if links {
			audience.Links = "ShareLink"
		}
		schema.Types[name].Audience = &audience
	}
	for _, change := range changes {
		change(schema)
	}
	model, err := BuildModel(schema, sqlgen.Options{SchemaName: schema.Name}, dialect)
	if err != nil {
		t.Fatal(err)
	}
	return model
}

// TestPlBuildAudienceTruthTable holds the resolved audience of every value,
// level and parent, with public rows and links on and off, to what the
// contract says each kind of caller may do (#1360), on both dialects: as
// the rows are inserted, after the ones at the top change under those that
// inherit from them, and after rows move, lose a parent and lose their
// lists.
func TestPlBuildAudienceTruthTable(t *testing.T) {
	for _, dialect := range []Dialect{SQLite, Postgres} {
		for _, public := range []bool{false, true} {
			for _, links := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/public=%v/links=%v", dialect, public, links), func(t *testing.T) {
					create, err := CreateSQL(plBuildLevelsModel(t, dialect, public, links))
					if err != nil {
						t.Fatal(err)
					}
					w := plBuildTable(public, links)
					resolved := plBuildResolved(dialect)
					var seed strings.Builder
					for _, id := range w.order {
						seed.WriteString(w.rows[id].insert(dialect))
					}
					scripts := []string{seed.String() + resolved}

					// Each change is made in the reference and in the script,
					// and the whole table judged after it.
					var worlds []*plBuildWorld
					var whens []string
					change := func(when string, edit func(next *plBuildWorld) (sql string)) {
						last := w
						if len(worlds) > 0 {
							last = worlds[len(worlds)-1]
						}
						next := last.clone()
						scripts = append(scripts, edit(next)+resolved)
						worlds, whens = append(worlds, next), append(whens, when)
					}
					var tops []string
					for _, id := range w.order {
						if w.rows[id].parent == "" {
							tops = append(tops, id)
						}
					}
					// Every top row takes the audience of the next one.
					for turn := range 3 {
						change(fmt.Sprintf("the tops change, %d", turn+1), func(next *plBuildWorld) string {
							var sql strings.Builder
							was := next.clone()
							for i, id := range tops {
								from := was.rows[tops[(i+4*turn+5)%len(tops)]]
								r := next.rows[id]
								r.audience, r.everyone = from.audience, from.everyone
								r.lists[1] = append(slices.Clone(r.lists[1]), plBuildID("6", turn*100+i+1))
								sql.WriteString(r.update(dialect))
							}
							return sql.String()
						})
					}
					change("rows move under another top", func(next *plBuildWorld) string {
						var sql strings.Builder
						for i, id := range next.order {
							if r := next.rows[id]; slices.Contains(tops, r.parent) {
								r.parent = tops[(slices.Index(tops, r.parent)+1+i%3)%len(tops)]
								sql.WriteString(r.update(dialect))
							}
						}
						return sql.String()
					})
					change("lists are emptied", func(next *plBuildWorld) string {
						var sql strings.Builder
						for i, id := range next.order {
							if r := next.rows[id]; i%2 == 0 {
								r.lists = [3][]string{}
								sql.WriteString(r.update(dialect))
							}
						}
						return sql.String()
					})
					change("parents are deleted", func(next *plBuildWorld) string {
						var sql strings.Builder
						for i, id := range tops {
							if i%2 == 0 {
								continue
							}
							fmt.Fprintf(&sql, "DELETE FROM folder WHERE id = '%s';\n", id)
							delete(next.rows, id)
							next.order = slices.DeleteFunc(next.order, func(other string) bool { return other == id })
							for _, r := range next.rows {
								if r.parent == id {
									r.parent = ""
								}
							}
						}
						return sql.String()
					})
					answers := plBuildScripts(t, dialect, create, scripts)
					w.check(t, "inserted", answers[0])
					for i, world := range worlds {
						world.check(t, whens[i], answers[i+1])
					}
				})
			}
		}
	}
}

func (w *plBuildWorld) clone() *plBuildWorld {
	next := &plBuildWorld{public: w.public, links: w.links, rows: map[string]*plBuildRow{}, order: slices.Clone(w.order)}
	for id, r := range w.rows {
		copied := *r
		next.rows[id] = &copied
	}
	return next
}

// TestPlBuildAudienceRefusals: a table with public rows or links takes the
// reserved principal in no list and as no owner, in an insert or an update,
// and one without public rows takes no row that says it is public.
func TestPlBuildAudienceRefusals(t *testing.T) {
	for _, dialect := range []Dialect{SQLite, Postgres} {
		for _, public := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/public=%v", dialect, public), func(t *testing.T) {
				create, err := CreateSQL(plBuildLevelsModel(t, dialect, public, true))
				if err != nil {
					t.Fatal(err)
				}
				row := func(n int) *plBuildRow {
					return &plBuildRow{table: "folder", id: plBuildID("1", n), audience: "private", everyone: "read", owner: plBuildID("2", n)}
				}
				good := row(1)
				scripts := []string{good.insert(dialect) + "SELECT count(*) FROM folder;"}
				wants := []string{"1"}
				refused := func(sql, want string) { scripts, wants = append(scripts, sql), append(wants, want) }
				members := "names " + ir.MembersPrincipal + " in a list or as its owner"
				for level := range plBuildLevels {
					bad := row(10 + level)
					bad.lists[level] = []string{plBuildID("3", 1), ir.MembersPrincipal}
					refused(bad.insert(dialect), members)
					bad.id = good.id
					refused(bad.update(dialect), members)
				}
				owned := row(20)
				owned.owner = ir.MembersPrincipal
				refused(owned.insert(dialect), members)
				upper := row(21)
				upper.lists[0] = []string{strings.ToUpper(ir.MembersPrincipal)}
				refused(upper.insert(dialect), members)
				if !public {
					open := row(22)
					open.audience = "public"
					refused(open.insert(dialect), "folder.audience is none of everyone, private, named, inherit")
				}
				refused("SELECT count(*) FROM folder;", "1")
				for i, answer := range plBuildScripts(t, dialect, create, scripts) {
					if ok := strings.Contains(answer, wants[i]) && strings.HasPrefix(answer, "ERROR") == (len(wants[i]) > 1); !ok {
						t.Errorf("script %d answered %q, want %q\n%s", i+1, answer, wants[i], scripts[i])
					}
				}
			})
		}
	}
}

// plBuildHazards are the audience hazards of a plan, by class, with the
// queries they give.
func plBuildHazards(plan *Plan) (reasons map[HazardClass]string, queries []string) {
	reasons = map[HazardClass]string{}
	for _, step := range plan.Steps {
		for _, h := range step.Hazards {
			if h.Class != HazardDataDependent && h.Class != HazardCompat {
				continue
			}
			reasons[h.Class] += h.Reason + "\n"
			for _, part := range strings.Split(h.Reason, "SELECT ")[1:] {
				query, _, _ := strings.Cut(part, ". ")
				query, _, _ = strings.Cut(query, "; ")
				queries = append(queries, "SELECT "+strings.TrimSuffix(query, ".")+";")
			}
		}
	}
	return reasons, queries
}

// TestPlBuildAudienceAdoption: a plan that turns on public, links or both
// of tables that hold rows leaves each row resolved as an insert into the
// new tables would, says whose access changes, and gives a query that finds
// exactly those rows; and no step leaves a table without its trigger
// (#1360).
func TestPlBuildAudienceAdoption(t *testing.T) {
	for _, dialect := range []Dialect{SQLite, Postgres} {
		for _, tc := range []struct{ public, links bool }{{true, false}, {false, true}, {true, true}} {
			t.Run(fmt.Sprintf("%s/public=%v/links=%v", dialect, tc.public, tc.links), func(t *testing.T) {
				from := plBuildLevelsModel(t, dialect, false, false)
				create, err := CreateSQL(from)
				if err != nil {
					t.Fatal(err)
				}
				plan, err := Diff(from, plBuildLevelsModel(t, dialect, tc.public, tc.links), Options{})
				if err != nil {
					t.Fatal(err)
				}
				reasons, queries := plBuildHazards(plan)
				option := "public"
				if !tc.public {
					option = "links"
				}
				for want, on := range map[string]bool{
					"Turning on " + option + " hides the rows of Folder that are for everyone from requests with no caller": true,
					"Turning on " + option + " hides the rows of Document that are for everyone":                            true,
					"until it is made public": tc.public,
					"Turning on links opens the rows of Folder that inherit their audience to the principals their own lists already name": tc.links,
					"Turning on links opens the rows of Document that inherit":                                                             tc.links,
				} {
					if strings.Contains(reasons[HazardDataDependent], want) != on {
						t.Errorf("the plan says %q: %v, want %v", want, !on, on)
					}
				}
				if !strings.Contains(reasons[HazardCompat], "Servers built from the previous version show the rows of Folder") {
					t.Errorf("the plan has no compat hazard: %q", reasons[HazardCompat])
				}
				var statements []string
				for _, step := range plan.Steps {
					if step.Phase != Expand {
						t.Errorf("step %s runs in %s", step.Subject, step.Phase)
					}
					statements = append(statements, step.Statements...)
				}

				// The rows are those of the old tables, which have no public
				// one, judged by the new words after the plan.
				old, next := plBuildTable(false, false), plBuildTable(false, false)
				next.public, next.links = tc.public, tc.links
				var seed strings.Builder
				for _, id := range old.order {
					seed.WriteString(old.rows[id].insert(dialect))
				}
				resolved := plBuildResolved(dialect)
				scripts := append([]string{seed.String() + resolved}, queries...)
				scripts = append(scripts, strings.Join(statements, ";\n")+";\n"+resolved)
				answers := plBuildScripts(t, dialect, create, scripts)
				old.check(t, "before the plan", answers[0])
				next.check(t, "after the plan", answers[len(answers)-1])

				found := map[string]bool{}
				for i, answer := range answers[1 : len(answers)-1] {
					if strings.HasPrefix(answer, "ERROR") {
						t.Fatalf("%s: %s", queries[i], answer)
					}
					for _, id := range strings.Split(answer, "\n") {
						found[id] = true
					}
				}
				for _, id := range old.order {
					changes := tc.links && old.rows[id].audience == "inherit"
					for _, caller := range old.callers(id) {
						for level := range plBuildLevels {
							before, after := old.may(caller, id, level), next.may(caller, id, level)
							if level == 0 && before && !after && !found[id] {
								t.Errorf("%s loses %s of %s, which no query of the plan finds", caller.kind, plBuildLevels[level], id)
							}
							changes = changes || before != after
						}
					}
					if found[id] && !changes {
						t.Errorf("a query of the plan finds %s, whose access is as it was", id)
					}
				}
			})
		}
	}
}

// The insert's or the update's trigger of an audience, dropped and created.
var (
	plBuildAudienceDropped = regexp.MustCompile(`DROP TRIGGER [^;]*_audience_(insert|update)"`)
	plBuildAudienceCreated = regexp.MustCompile(`CREATE TRIGGER "\w+_audience_(insert|update)"`)
)

// plBuildWithout is schema with what @audience added to its tables taken
// back, for change to declare another, whose columns are then added.
func plBuildWithout(change func(schema *ir.Schema)) func(schema *ir.Schema) {
	return func(schema *ir.Schema) {
		for _, name := range []string{"Folder", "Document", "Sheet"} {
			td := schema.Types[name]
			td.Fields = slices.DeleteFunc(td.Fields, func(fd *ir.FieldDef) bool { return fd.Origin == ir.OriginAccess })
			td.Indexes = slices.DeleteFunc(td.Indexes, func(index ir.IndexDef) bool { return strings.HasPrefix(index.Keys[0].Field, "effective") })
		}
		change(schema)
		access.Expand(schema)
	}
}

// plBuildSwaps holds a plan of SQLite's to one step for each trigger of an
// audience: none is dropped, or left to contract, by a step that does not
// create the one that takes its place (#1360). It returns how many steps
// make one.
func plBuildSwaps(t *testing.T, plan *Plan) int {
	t.Helper()
	made := 0
	for _, step := range plan.Steps {
		script := strings.Join(step.Statements, ";\n")
		drops, creates := plBuildAudienceDropped.MatchString(script), plBuildAudienceCreated.MatchString(script)
		if !drops && !creates {
			continue
		}
		if drops && !creates {
			t.Errorf("step %s drops an audience's trigger and makes none:\n%s", step.Subject, script)
		}
		if step.Phase != Expand {
			t.Errorf("step %s makes an audience's trigger in %s", step.Subject, step.Phase)
		}
		if creates {
			made++
		}
	}
	return made
}

// TestPlBuildAudienceTriggersBetweenPhases: every @audience table of
// SQLite's, whatever options it has, keeps its triggers from the first step
// of a plan that changes them to the last (#1360). A row written between
// expand and contract is resolved as it says. Left with no trigger it would
// keep a null resolved audience, and a private row would be everyone's.
func TestPlBuildAudienceTriggersBetweenPhases(t *testing.T) {
	for _, tc := range []struct {
		name string
		// before is what the previous version's schema has another way.
		before func(schema *ir.Schema)
		// steps are how many steps make the triggers of the audiences.
		steps int
	}{
		{"the levels change", plBuildWithout(func(schema *ir.Schema) {
			for _, name := range []string{"Folder", "Document"} {
				schema.Types[name].Audience.Levels = []string{ir.LevelRead, ir.LevelEdit}
			}
			schema.Types["Sheet"].Audience.Levels = []string{ir.LevelRead}
		}), 6},
		{"a table inherits from none", func(schema *ir.Schema) { schema.Types["Document"].Audience.InheritFrom = "" }, 2},
		{"no table had an audience", plBuildWithout(func(schema *ir.Schema) {
			for _, name := range []string{"Folder", "Document", "Sheet"} {
				schema.Types[name].Audience = nil
			}
		}), 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			to := plBuildLevelsModel(t, SQLite, false, false)
			from := plBuildLevelsModel(t, SQLite, false, false, tc.before)
			create, err := CreateSQL(from)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := Diff(from, to, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if made := plBuildSwaps(t, plan); made != tc.steps {
				t.Errorf("%d steps make audiences' triggers, want %d", made, tc.steps)
			}
			phases := map[Phase]string{}
			for _, step := range plan.Steps {
				phases[step.Phase] += strings.Join(step.Statements, ";\n") + ";\n"
			}
			owner, other := plBuildID("2", 1), plBuildID("2", 2)
			row := func(table string, n int, parent, audience string) *plBuildRow {
				return &plBuildRow{table: table, id: plBuildID("1", n), parent: parent, audience: audience, everyone: "read", owner: owner}
			}
			const read = "SELECT id, COALESCE(effective_audience, 'NULL') FROM folder UNION ALL SELECT id, COALESCE(effective_audience, 'NULL') FROM document ORDER BY id;"
			// A server of the previous version names no audience, so a row
			// takes the default, which is private here.
			previous := func(n int) string {
				return fmt.Sprintf("INSERT INTO folder (id, name, created_by) VALUES ('%s', 'f', '%s');\n", plBuildID("1", n), owner)
			}
			sheet := func(n int) string {
				return fmt.Sprintf("INSERT INTO sheet (id, title, owner) VALUES ('%s', 's', '%s');\n", plBuildID("5", n), other)
			}
			const sheets = "SELECT id, COALESCE(effective_audience, 'NULL') FROM sheet ORDER BY id;"
			between := row("folder", 3, "", "private")
			below := row("document", 4, between.id, "inherit")
			closed := row("folder", 5, "", "everyone")
			opened := closed.insert(SQLite)
			closed.audience = "private"
			answers := plBuildScripts(t, SQLite, create, []string{
				previous(1) + sheet(1) + "SELECT 1;",
				phases[Expand] + read,
				previous(2) + between.insert(SQLite) + below.insert(SQLite) + opened + read,
				closed.update(SQLite) + read,
				sheet(2) + sheets,
				phases[Contract] + read,
			})
			mine, theirs := `["`+owner+`"]`, `["`+other+`"]`
			line := func(n int, resolved string) string { return plBuildID("1", n) + "|" + resolved + "\n" }
			four := line(1, mine) + line(2, mine) + line(3, mine) + line(4, mine)
			for i, want := range []string{
				"1",
				line(1, mine),
				four + line(5, "NULL"),
				four + line(5, mine),
				plBuildID("5", 1) + "|" + theirs + "\n" + plBuildID("5", 2) + "|" + theirs,
				four + line(5, mine),
			} {
				if want = strings.TrimSpace(want); answers[i] != want {
					t.Errorf("script %d answered\n%s\nwant\n%s", i+1, answers[i], want)
				}
			}
		})
	}
}

// TestPlBuildAudienceTriggersOfARenamedTable: a plan that renames an
// @audience table swaps its triggers in one step each too, though SQLite
// renames none and their names hold the table's.
func TestPlBuildAudienceTriggersOfARenamedTable(t *testing.T) {
	model := func(product string) *Model {
		schema := planCase{}.load(t, andThen(audienceLines(ir.AudienceLevels), sqliteShop))
		if product != "Product" {
			renameType(schema, "Product", product)
		}
		model, err := BuildModel(schema, sqlgen.Options{SchemaName: schema.Name}, SQLite)
		if err != nil {
			t.Fatal(err)
		}
		return model
	}
	plan, err := Diff(model("Product"), model("Ware"), Options{Renames: []Rename{{From: "product", To: "ware"}}})
	if err != nil {
		t.Fatal(err)
	}
	plBuildSwaps(t, plan)
	for _, step := range plan.Steps {
		if step.Subject == triggerSubject("ware", "trg_ware_audience_insert") {
			script := strings.Join(step.Statements, "\n")
			if !strings.Contains(script, `DROP TRIGGER IF EXISTS "trg_product_audience_insert"`) || !strings.Contains(script, `CREATE TRIGGER "trg_ware_audience_insert"`) {
				t.Errorf("the step is\n%s", script)
			}
			return
		}
	}
	t.Error("no step makes trg_ware_audience_insert")
}

// TestPlBuildAudienceOff: a plan that takes public or links off says what it
// opens and what it closes, and one that takes public off fails while a row
// is public.
func TestPlBuildAudienceOff(t *testing.T) {
	const (
		public  = "Taking public off Folder fails while a row is public"
		opensP  = "Taking public off Folder opens its rows that are for everyone to requests with no caller"
		opensL  = "Taking links off Folder opens its rows that are for everyone to requests with no caller"
		closesL = "Taking links off Folder closes its rows that inherit their audience to the principals their own lists name"
	)
	type opening struct{ public, links bool }
	for _, dialect := range []Dialect{SQLite, Postgres} {
		for _, tc := range []struct {
			name     string
			from, to opening
			says     []string
		}{
			{"public, with links kept", opening{true, true}, opening{false, true}, []string{public}},
			{"public", opening{true, false}, opening{}, []string{public, opensP}},
			{"links, with public kept", opening{true, true}, opening{true, false}, []string{closesL}},
			{"links", opening{false, true}, opening{}, []string{opensL, closesL}},
			{"both", opening{true, true}, opening{}, []string{public, opensP, closesL}},
		} {
			t.Run(string(dialect)+"/"+tc.name, func(t *testing.T) {
				from := plBuildLevelsModel(t, dialect, tc.from.public, tc.from.links)
				create, err := CreateSQL(from)
				if err != nil {
					t.Fatal(err)
				}
				plan, err := Diff(from, plBuildLevelsModel(t, dialect, tc.to.public, tc.to.links), Options{})
				if err != nil {
					t.Fatal(err)
				}
				reasons, _ := plBuildHazards(plan)
				for _, text := range []string{public, opensP, opensL, closesL, "Turning on"} {
					if want := slices.Contains(tc.says, text); strings.Contains(reasons[HazardDataDependent], text) != want {
						t.Errorf("the plan says %q: %v, want %v; it says %q", text, !want, want, reasons[HazardDataDependent])
					}
				}
				for _, h := range plan.Hazards() {
					if fails := strings.Contains(h.Reason, "fails while a row is public"); fails != (h.Rows != "") {
						t.Errorf("%s names the rows of %q: %s", h.ID, h.Rows, h.Reason)
					}
				}
				var statements []string
				for _, step := range plan.Steps {
					statements = append(statements, step.Statements...)
				}
				resolved := plBuildResolved(dialect)
				before, after := plBuildTable(false, tc.from.links), plBuildTable(false, tc.from.links)
				before.public, after.public, after.links = tc.from.public, tc.to.public, tc.to.links
				var seed strings.Builder
				for _, id := range before.order {
					seed.WriteString(before.rows[id].insert(dialect))
				}
				open := &plBuildRow{table: "folder", id: plBuildID("9", 1), audience: "public", everyone: "read", owner: plBuildID("2", 1)}
				apply := "BEGIN;\n" + strings.Join(statements, ";\n") + ";\nCOMMIT;\n"
				scripts := []string{seed.String() + resolved, apply + resolved}
				if tc.from.public && !tc.to.public {
					scripts = append(scripts, open.insert(dialect), apply)
					// The plan over the public row first, then without it.
					again := "DELETE FROM folder;\n"
					if dialect == Postgres {
						again = "ROLLBACK;\n" + again
					}
					scripts = []string{scripts[2], scripts[3], again + scripts[0], scripts[1]}
				}
				answers := plBuildScripts(t, dialect, create, scripts)
				if len(answers) == 4 {
					if !strings.Contains(answers[1], "folder.audience is none of everyone, private, named, inherit") {
						t.Errorf("the plan over a public row answered %q", answers[1])
					}
					answers = answers[2:]
				}
				before.check(t, "before the plan", answers[0])
				after.check(t, "after the plan", answers[1])
			})
		}
	}
}
