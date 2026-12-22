package sqlmigrate

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

const richDeriveDir = sqlgenFixtures + "/" + richDeriveFixture

// The fixture before a page kept references, before they might be to a
// topic, and once a page holds no document.

func withoutPageReferences(s *ir.Schema) {
	s.Types["Page"].RowReferences = nil
	delete(s.Types, ir.RowReferencesTypeName("Page"))
}

func withoutTopicReferences(s *ir.Schema) {
	refs := s.Types["Page"].RowReferences
	refs.Tables = slices.DeleteFunc(slices.Clone(refs.Tables), func(name string) bool { return name == "Topic" })
}

func withoutPageAside(s *ir.Schema) {
	page := s.Types["Page"]
	page.Fields = slices.DeleteFunc(slices.Clone(page.Fields), func(f *ir.FieldDef) bool { return f.Name == "aside" })
	page.Searchable.Body = slices.DeleteFunc(slices.Clone(page.Searchable.Body), func(name string) bool { return name == "aside" })
}

func withoutPageDocuments(s *ir.Schema) {
	page := s.Types["Page"]
	page.Fields = slices.DeleteFunc(slices.Clone(page.Fields), func(f *ir.FieldDef) bool { return f.IsRichText() })
	page.Searchable.Body = []string{"summary"}
}

// TestRichDeriveMigrations plans a database with documents from a schema
// whose pages keep no references to one that does and back, on both
// databases: the plan reads the documents there are, once and without
// writing a page, reads them again when a reference may point at one more
// table, and deletes what the trigger kept when it goes and the table of
// references stays, leaving an app's own.
func TestRichDeriveMigrations(t *testing.T) {
	seed := append(richDeriveSeed(), richDeriveStep{Name: "a page with documents", SQL: fmt.Sprintf(
		`INSERT INTO page (id, title, owner, body, aside) VALUES ('%s', 'p', '%s', %s, %s)`, richDeriveID(3), richDeriveID(99),
		richDeriveDoc(richDeriveLink("Page", richDeriveWire(1)), richDeriveLink("Page", richDeriveWire(404)), richDeriveMention("Invoice", richDeriveID(11))),
		richDeriveDoc(richDeriveLink("Topic", "intro"), richDeriveLink("Page", richDeriveID(1))))},
		richDeriveStep{Name: "the messages of the seed", SQL: "DELETE FROM search_indexing_queue"})
	all := richDeriveRows("Invoice "+richDeriveID(11), "Page "+richDeriveID(1), "Topic intro")
	appAdds := richDeriveStep{Name: "an app adds one", SQL: fmt.Sprintf(`INSERT INTO page_references (page_id, target_table, target_key) VALUES ('%s', 'Page', '%s')`, richDeriveID(3), richDeriveID(1))}
	type version = func(*ir.Schema)
	cases := map[string]struct {
		from version
		// plans are the versions the database goes through, each with the
		// steps that follow it.
		plans []struct {
			to    version
			steps []richDeriveStep
		}
	}{
		"references added and dropped": {from: withoutPageReferences, plans: []struct {
			to    version
			steps []richDeriveStep
		}{
			{nil, []richDeriveStep{
				{Name: "the documents' references", SQL: heldBy(3, false), Want: all},
				{Name: "no page written", SQL: "SELECT count(*) FROM search_indexing_queue", Want: []string{"0"}},
				{Name: "a page written", SQL: fmt.Sprintf("UPDATE page SET aside = NULL WHERE id = '%s'", richDeriveID(3))},
				{Name: "the trigger keeps them", SQL: heldBy(3, false), Want: all[:2]},
			}},
			{withoutPageReferences, []richDeriveStep{
				{Name: "a page written without them", SQL: "UPDATE page SET body = NULL"},
			}},
		}},
		"one more table and one less": {from: withoutTopicReferences, plans: []struct {
			to    version
			steps []richDeriveStep
		}{
			{nil, []richDeriveStep{{Name: "the topic's too", SQL: heldBy(3, false), Want: all}}},
			{withoutTopicReferences, []richDeriveStep{
				{Name: "the topic's gone, with no page written", SQL: heldBy(3, false), Want: all[:2]},
			}},
		}},
		"one document less": {from: nil, plans: []struct {
			to    version
			steps []richDeriveStep
		}{
			{withoutPageAside, []richDeriveStep{
				{Name: "what aside alone held is gone, with no page written", SQL: heldBy(3, false), Want: all[:2]},
				{Name: "the app's", SQL: heldBy(3, true), Want: all[1:2]},
			}},
		}},
		"documents dropped and added": {from: nil, plans: []struct {
			to    version
			steps []richDeriveStep
		}{
			{withoutPageDocuments, []richDeriveStep{
				{Name: "none of the documents'", SQL: heldBy(3, false), Want: []string{}},
				{Name: "the app's", SQL: heldBy(3, true), Want: all[1:2]},
			}},
			{nil, []richDeriveStep{
				{Name: "a document written", SQL: "UPDATE page SET body = " + richDeriveDoc(richDeriveLink("Topic", "intro")) + " WHERE title = 'p'"},
				{Name: "its reference", SQL: heldBy(3, false), Want: all[2:]},
				{Name: "the app's still", SQL: heldBy(3, true), Want: all[1:2]},
			}},
		}},
	}
	for _, dialect := range []Dialect{Postgres, SQLite} {
		t.Run(string(dialect), func(t *testing.T) {
			dir := t.TempDir()
			for name, c := range cases {
				from := richDeriveModel(t, dialect, c.from)
				create, err := CreateSQL(from)
				if err != nil {
					t.Fatal(err)
				}
				script := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
				writeFile(t, filepath.Join(script, "create.sql"), []byte(create))
				steps := append([]richDeriveStep{{Name: "create", File: "create.sql"}}, seed...)
				if c.from == nil {
					steps = append(steps, appAdds)
				}
				for i, plan := range c.plans {
					to := richDeriveModel(t, dialect, plan.to)
					diff, err := Diff(from, to, Options{})
					if err != nil {
						t.Fatal(err)
					}
					file := fmt.Sprintf("plan-%d.json", i+1)
					writeJSON(t, filepath.Join(script, file), diff)
					steps = append(append(steps, richDeriveStep{Name: "the plan", Plan: file}), plan.steps...)
					from = to
				}
				writeJSON(t, filepath.Join(script, "script.json"), steps)
			}
			runRichDeriveScripts(t, dialect, dir)
		})
	}
}
