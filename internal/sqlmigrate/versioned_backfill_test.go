package sqlmigrate

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// A table with rows that becomes @versioned and gains a trigger with a
// backfill in one plan.

// sourceVersioned makes every table of sourceSchema @versioned.
func sourceVersioned(s *ir.Schema) {
	for _, table := range sourceTables {
		versioned(s, strings.ToUpper(table[:1])+table[1:], nil)
	}
}

// sourceHistories counts, for each table, its rows, its history's images and
// those that are the INSERT, at version 1, of a row at version 1 that holds
// what the image does.
func sourceHistories(dialect Dialect, audiences sourceAudiences, levels bool) string {
	var selects []string
	for i, table := range sourceTables {
		same := []string{"h.operation = 'INSERT'", "h._version = 1", "p._version = 1"}
		if audiences[strings.ToUpper(table[:1])+table[1:]] != "-" {
			columns := []string{"audience", "effective_audience", "effective_agents"}
			if levels {
				columns = append(columns, "effective_edit")
			}
			for _, column := range columns {
				if dialect == SQLite {
					same = append(same, fmt.Sprintf("json_extract(h.data, '$.%s') IS p.%s", column, column))
				} else {
					same = append(same, fmt.Sprintf("h.data->'%s' = to_jsonb(p)->'%s'", column, column))
				}
			}
		}
		selects = append(selects, fmt.Sprintf("SELECT %d, '%s', (SELECT count(*) FROM %s), (SELECT count(*) FROM %s_history), (SELECT count(*) FROM %s p JOIN %s_history h ON h.id = p.id WHERE %s)",
			i, table, table, table, table, table, strings.Join(same, " AND ")))
	}
	return strings.Join(selects, " UNION ALL ") + " ORDER BY 1;"
}

// sourceSeeded is what sourceHistories answers of the rows of sourceSeed.
const sourceSeeded = "0|space|1|1|1\n1|folder|1|1|1\n2|page|1|1|1\n3|note|1|1|1\n4|other|1|1|1"

// TestVersionedWithAudience: a plan that makes tables that hold rows
// @versioned and gives them their @audience resolves every row, as one that
// does the second alone does: a null list is everyone. Each row's history
// starts with one image, which holds the resolved lists, and resolving the
// rows moves no version.
func TestVersionedWithAudience(t *testing.T) {
	none := sourceAudiences{"Space": "-", "Folder": "-", "Page": "-", "Note": "-", "Other": "-"}
	cases := []sourceCase{
		{name: "one table",
			before: none,
			after:  sourceAudiences{"Space": "-", "Folder": "-", "Page": "owner", "Note": "-", "Other": "-"}},
		// The plan takes the tables by name: the note and the page before
		// their parents, the other after its own.
		{name: "a chain",
			before:    none,
			after:     sourceAudiences{"Space": "editor", "Folder": "owner", "Page": "owner < space", "Note": "owner < page", "Other": "owner < space"},
			want:      map[string]string{"space": "space.editor", "page": "space.editor", "note": "space.editor", "other": "space.editor"},
			audiences: map[string]string{"page": "inherit", "note": "inherit", "other": "inherit"}},
		{name: "the parent of tables that have theirs",
			before:    sourceAudiences{"Space": "-", "Folder": "owner", "Page": "owner < folder", "Note": "owner < page", "Other": "-"},
			after:     sourceAudiences{"Space": "owner", "Folder": "owner", "Page": "owner < space", "Note": "owner < page", "Other": "owner < space"},
			want:      map[string]string{"page": "space.owner", "note": "space.owner", "other": "space.owner"},
			audiences: map[string]string{"other": "inherit"}},
		{name: "a child of one that has its own",
			before:    sourceAudiences{"Space": "-", "Folder": "owner", "Page": "-", "Note": "-", "Other": "-"},
			after:     sourceAudiences{"Space": "-", "Folder": "owner", "Page": "owner < folder", "Note": "-", "Other": "-"},
			want:      map[string]string{"page": "folder.owner"},
			audiences: map[string]string{"page": "inherit"}},
	}
	for _, run := range []sourceRun{
		{name: "postgres", dialect: Postgres},
		{name: "sqlite", dialect: SQLite},
		{name: "sqlite, the pages rebuilt", dialect: SQLite, changes: []func(*ir.Schema){sourceRebuilt("Page")}},
	} {
		for _, levels := range [][]string{nil, {ir.LevelRead, ir.LevelEdit}} {
			for _, tc := range cases {
				t.Run(fmt.Sprintf("%s/levels=%v/%s", run.name, len(levels) > 0, tc.name), func(t *testing.T) {
					t.Parallel()
					from := sourceModel(t, run.dialect, sourceSchema(tc.before, levels))
					create, err := CreateSQL(from)
					if err != nil {
						t.Fatal(err)
					}
					plan, err := Diff(from, sourceModel(t, run.dialect, sourceSchema(tc.after, levels, append(slices.Clone(run.changes), sourceVersioned)...)), Options{})
					if err != nil {
						t.Fatal(err)
					}
					scripts := []string{sourceSeed(run.dialect, tc.before, nil, len(levels) > 0, 0) + "SELECT 1;"}
					for _, step := range plan.Steps {
						scripts = append(scripts, sourceStep(step, "SELECT 1;"))
					}
					answers := plBuildScripts(t, run.dialect, create, append(scripts,
						sourceResolved(run.dialect, tc.after, len(levels) > 0), sourceHistories(run.dialect, tc.after, len(levels) > 0)))
					last := len(answers) - 2
					for i, answer := range answers[:last] {
						if answer != "1" {
							t.Fatalf("script %d: %s\n%s", i, answer, sourceSteps(plan))
						}
					}
					if got, want := answers[last], tc.wanted(len(levels) > 0); got != want {
						t.Errorf("after the plan the rows are\n%s\nwant\n%s", got, want)
					}
					if got := answers[last+1]; got != sourceSeeded {
						t.Errorf("after the plan the histories are\n%s\nwant\n%s", got, sourceSeeded)
					}
					if t.Failed() {
						t.Logf("the steps are\n%s", sourceSteps(plan))
					}
				})
			}
		}
	}
}

// TestVersionedBackfillHazards: on Postgres, the step that resolves the rows
// of a table that becomes @versioned says that it blocks, as the seed of the
// history does, which comes after it.
func TestVersionedBackfillHazards(t *testing.T) {
	none := sourceAudiences{"Space": "-", "Folder": "-", "Page": "-", "Note": "-", "Other": "-"}
	after := sourceAudiences{"Space": "owner", "Folder": "-", "Page": "owner < space", "Note": "-", "Other": "-"}
	plan, err := Diff(sourceModel(t, Postgres, sourceSchema(none, nil)), sourceModel(t, Postgres, sourceSchema(after, nil, sourceVersioned)), Options{})
	if err != nil {
		t.Fatal(err)
	}
	var blocked []string
	for _, step := range plan.Steps {
		for _, hazard := range step.Hazards {
			if hazard.Class == HazardBlocking {
				blocked = append(blocked, step.Op+" "+step.Subject)
			}
		}
	}
	want := []string{
		"createTrigger trigger/page/trg_page_audience",
		"createTrigger trigger/space/trg_space_audience",
		"createTrigger trigger/space/trg_space_audience_cascade",
		"seedHistory table/folder_history",
		"seedHistory table/note_history",
		"seedHistory table/other_history",
		"seedHistory table/page_history",
		"seedHistory table/space_history",
	}
	if !slices.Equal(blocked, want) {
		t.Errorf("the steps that block are\n%s\nwant\n%s", strings.Join(blocked, "\n"), strings.Join(want, "\n"))
	}
}

// TestVersionedWithDocuments: a plan that makes a table with documents
// @versioned and has it keep their references and whom they mention reads
// the documents there are, writes no page and tells nobody.
func TestVersionedWithDocuments(t *testing.T) {
	for _, dialect := range []Dialect{SQLite, Postgres} {
		t.Run(string(dialect), func(t *testing.T) {
			from := plBuildShareModel(t, "fixture-share-db", dialect, func(schema *ir.Schema) {
				page := schema.Types["Page"]
				page.Mentions, page.RowReferences = nil, nil
				delete(schema.Types, ir.MentionsTypeName("Page"))
				delete(schema.Types, ir.RowReferencesTypeName("Page"))
			})
			create, err := CreateSQL(from)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := Diff(from, plBuildShareModel(t, "fixture-share-db", dialect, func(schema *ir.Schema) { versioned(schema, "Page", nil) }), Options{})
			if err != nil {
				t.Fatal(err)
			}
			link := `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"itself","marks":[{"type":"rowLink","attrs":{"table":"Page","key":"` + plBuildPage + `"}}]}]}]}`
			scripts := []string{plBuildPeople() + plBuildPageInsert(plBuildDoc(plBuildBob), link) + "SELECT 1;"}
			for _, step := range plan.Steps {
				scripts = append(scripts, sourceStep(step, "SELECT 1;"))
			}
			answers := plBuildScripts(t, dialect, create, append(scripts,
				"SELECT (SELECT count(*) FROM page_mentioned_people), (SELECT count(*) FROM page_references), (SELECT count(*) FROM page_mentions_queue);",
				"SELECT count(*), min(operation), min(_version) - (SELECT _version FROM page) FROM page_history;"))
			for i, answer := range answers[:len(answers)-2] {
				if answer != "1" {
					t.Fatalf("script %d: %s\n%s", i, answer, sourceSteps(plan))
				}
			}
			if got := answers[len(answers)-2:]; !slices.Equal(got, []string{"1|1|0", "1|INSERT|0"}) {
				t.Errorf("the people mentioned, the references and the messages, then the history: %q\n%s", got, sourceSteps(plan))
			}
		})
	}
}
