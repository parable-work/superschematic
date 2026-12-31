package tsreader

import (
	"reflect"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

const indexedNote = `import { Identity, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { AutoGenerate, index, key } from "@superschematic/db";

`

const indexedNoteClass = `export abstract class Note {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  author: string;
  editedAt: Nullable<Temporal.DateTime>;
  deletedAt: Nullable<Temporal.DateTime>;
}
`

// TestIndexKeyForms: a key is a field, a field after "-", or an expression's
// object, and include and includeDeleted read as they are written.
func TestIndexKeyForms(t *testing.T) {
	dir := decoratorTestService(t, "DB", map[string]string{"src/note.schema.ts": indexedNote + `
@index<Note>(["author", "-editedAt", { fields: ["title"], expression: "lower(title)", ops: "text_pattern_ops", desc: true }], { name: "list", include: ["title"] })
@index<Note>(["author", { fields: [], expression: " TRUE " }], { unique: true, name: "one" })
@index<Note>(["title"], { unique: true, includeDeleted: true })
` + indexedNoteClass})
	schema, _, err := LoadService(dir)
	if err != nil {
		t.Fatalf("LoadService: %v", err)
	}
	want := []ir.IndexDef{
		{Keys: []ir.IndexKey{{Field: "author"}, {Field: "editedAt", Desc: true}, {Fields: []string{"title"}, Expression: "lower(title)", Ops: "text_pattern_ops", Desc: true}}, Name: "list", Include: []string{"title"}},
		{Keys: []ir.IndexKey{{Field: "author"}, {Fields: []string{}, Expression: "TRUE"}}, Unique: true, Name: "one"},
		{Keys: ir.IndexKeys("title"), Unique: true, IncludeDeleted: true},
	}
	if got := schema.Types["Note"].Indexes; !reflect.DeepEqual(got, want) {
		t.Errorf("indexes = %+v\nwant %+v", got, want)
	}
}

// TestIndexKeyFormsRefused: TypeScript refuses a key or an included value that
// is no field of the class, and the reader what no type can say. The option
// expression, which an index had, is answered with the key that replaces it.
func TestIndexKeyFormsRefused(t *testing.T) {
	for name, tc := range map[string]struct{ index, want string }{
		"a name of no field":            {`["-edited"]`, `Type '"-edited"' is not assignable`},
		"an expression over no field":   {`[{ fields: ["body"], expression: "lower(body)" }]`, `Type '"body"' is not assignable`},
		"an expression without fields":  {`[{ expression: "lower(title)" }]`, "is not assignable to type 'IndexKey<Note>'"},
		"an empty expression":           {`[{ fields: [], expression: " " }]`, "@index key 1 expression is one SQL expression"},
		"an included value of no field": {`["author"], { include: ["body"] }`, `Type '"body"' is not assignable`},
		"no included value":             {`["author"], { include: [] }`, "@index include must be a non-empty list of field names"},
		"the option expression":         {`["title"], { expression: "lower(title)" }`, `@index has no option expression: an expression is one of the index's keys, so write its keys as [{ fields: ["title"], expression: "lower(title)" }], which makes the same index`},
		"another member":                {`[{ fields: ["title"], expression: "lower(title)", nulls: "first" }]`, "'nulls' does not exist"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := decoratorTestService(t, "DB", map[string]string{"src/note.schema.ts": indexedNote + "@index<Note>(" + tc.index + ")\n" + indexedNoteClass})
			if _, _, err := LoadService(dir); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want it to say %q", err, tc.want)
			}
		})
	}
}
