package sqlmigrate

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// adoptDocModels are Memo.summary as a text column and as the RichText field
// it becomes in place (#1348).
func adoptDocModels(t *testing.T, dialect Dialect) (text, document *Model) {
	t.Helper()
	build := func(edit func(*ir.FieldDef)) *Model {
		schema, err := loader.LoadService(filepath.Join(sqlgenFixtures, "fixture-rich-type-db"))
		if err != nil {
			t.Fatal(err)
		}
		edit(fieldNamed(schema, "Memo", "summary"))
		model, err := BuildModel(schema, sqlgen.Options{SchemaName: "fixture-rich-type-db"}, dialect)
		if err != nil {
			t.Fatal(err)
		}
		return model
	}
	return build(func(f *ir.FieldDef) { f.TypeRef, f.RichText = stringRef, nil }), build(func(*ir.FieldDef) {})
}

// TestAdoptDocTextColumnBecomesRichText plans a text column that becomes a
// RichText field in place (#1348). A cast makes no document of Markdown, so
// the plan says so, names the field and says where the way that does is. The
// model's JSON says nothing of it, so a plan from two recorded models has the
// cast's own hazard.
func TestAdoptDocTextColumnBecomesRichText(t *testing.T) {
	for dialect, change := range map[Dialect]string{
		Postgres: "Memo.summary changes from TEXT to JSONB",
		SQLite:   "Memo.summary changes from a scalar (TEXT) to a JSON value (TEXT)",
	} {
		t.Run(string(dialect), func(t *testing.T) {
			text, document := adoptDocModels(t, dialect)
			reason := func(from, to *Model) string {
				t.Helper()
				plan, err := Diff(from, to, Options{})
				if err != nil {
					t.Fatal(err)
				}
				var reasons []string
				for _, hazard := range plan.Hazards() {
					if hazard.Class == HazardDataDependent {
						reasons = append(reasons, hazard.ID+": "+hazard.Reason)
					}
				}
				return strings.Join(reasons, "\n")
			}
			const id = "data-dependent:table/memo/column/summary: "
			got := reason(text, document)
			if !strings.HasPrefix(got, id+change+", and Memo.summary becomes a RichText field") ||
				!strings.Contains(got, `"From a Markdown column" in the Rich text guide`) || strings.Contains(got, "\n") {
				t.Errorf("the plan says %q", got)
			}
			canonical, err := document.CanonicalJSON()
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(canonical), "document") {
				t.Errorf("the model's JSON says which column holds a document:\n%s", canonical)
			}
			recorded, err := DecodeModel(canonical)
			if err != nil {
				t.Fatal(err)
			}
			if got := reason(text, recorded); !strings.HasPrefix(got, id+change+": the cast fails on a value") {
				t.Errorf("a plan to a recorded model says %q", got)
			}
			// The other way each document stays as its JSON's text.
			if got := reason(document, text); got != "" {
				t.Errorf("a document that becomes text is %q", got)
			}
		})
	}
}

// TestAdoptDocCast is what the hazard says, run: the cast refuses a row that
// holds Markdown and leaves it as it was, and keeps a number that is no
// document.
func TestAdoptDocCast(t *testing.T) {
	for dialect, refusal := range map[Dialect]string{Postgres: "invalid input syntax for type json", SQLite: "malformed JSON"} {
		t.Run(string(dialect), func(t *testing.T) {
			text, document := adoptDocModels(t, dialect)
			create, err := CreateSQL(text)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := Diff(text, document, Options{})
			if err != nil {
				t.Fatal(err)
			}
			refused := richDeriveStep{Name: "the plan on Markdown", Plan: "plan.json", Fails: refusal}
			if dialect == Postgres {
				refused = richDeriveStep{Name: "the plan's cast of Markdown", SQL: plan.Steps[0].Statements[0], Fails: refusal}
			}
			memo := func(summary string) richDeriveStep {
				return richDeriveStep{Name: "a memo", SQL: `INSERT INTO memo (id, title, body, summary) VALUES ('` + richDeriveID(1) + `', 't', '{"type":"doc"}', '` + summary + `')`}
			}
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "cast", "create.sql"), []byte(create))
			writeJSON(t, filepath.Join(dir, "cast", "plan.json"), plan)
			writeJSON(t, filepath.Join(dir, "cast", "script.json"), []richDeriveStep{
				{Name: "create", File: "create.sql"},
				memo("# Plan"),
				refused,
				{Name: "the text is as it was", SQL: "SELECT summary FROM memo", Want: []string{"# Plan"}},
				{Name: "a number", SQL: "UPDATE memo SET summary = '12'"},
				{Name: "the plan on a number", Plan: "plan.json"},
				{Name: "a number is no document", SQL: "SELECT summary FROM memo", Want: []string{"12"}},
			})
			runRichDeriveScripts(t, dialect, dir)
		})
	}
}

// TestAdoptDocMarkIsNoPartOfTheModel holds the mark out of a plan's hash too:
// two models of one JSON are one version of a database.
func TestAdoptDocMarkIsNoPartOfTheModel(t *testing.T) {
	_, document := adoptDocModels(t, Postgres)
	marked := columnNamed(tablesByName(document)["memo"], "summary")
	if !marked.document || columnNamed(tablesByName(document)["memo"], "title").document {
		t.Fatal("the model marks the RichText field's column and no other")
	}
	with, err := json.Marshal(marked)
	if err != nil {
		t.Fatal(err)
	}
	marked.document = false
	without, err := json.Marshal(marked)
	if err != nil {
		t.Fatal(err)
	}
	if string(with) != string(without) {
		t.Errorf("a column that holds a document encodes as %s, and else as %s", with, without)
	}
}
