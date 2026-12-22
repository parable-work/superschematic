package tsgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// TestRichTypeModuleIsTheRuntimes keeps the module a package carries the
// schema runtime's (#1348). Copy the runtime's over it when this fails:
//
//	cp runtime/schema/typescript/src/runtime/richtext/richtext.ts internal/generator/tsgen/runtime/
func TestRichTypeModuleIsTheRuntimes(t *testing.T) {
	runtime, err := os.ReadFile("../../../runtime/schema/typescript/src/runtime/richtext/richtext.ts")
	if err != nil {
		t.Fatal(err)
	}
	if string(runtime) != richTextModule {
		t.Error("internal/generator/tsgen/runtime/richtext.ts is not runtime/schema/typescript/src/runtime/richtext/richtext.ts")
	}
}

// TestRichTypePackage: a RichText field's type names its own blocks'
// attributes, its validator reports each problem of a document, and its
// column refuses a write of one. A package with no such field has none of
// it.
func TestRichTypePackage(t *testing.T) {
	read := func(service string) func(string) string {
		schema, err := loader.LoadService(filepath.Join("..", "..", "loader", "tsreader", "testdata", "services", service))
		if err != nil {
			t.Fatal(err)
		}
		output, err := Generate(schema, Options{SchemaName: service, Registry: registry.New(naming.Default())})
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := WriteTypes(output, dir); err != nil {
			t.Fatal(err)
		}
		return func(name string) string {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			return string(data)
		}
	}
	file := read("fixture-rich-type-db")
	for name, wants := range map[string][]string{
		"types/types.ts": {
			"body: RichTextDocument<{ InvoiceCard: { attrs: { invoice: string; note?: string | null }; content: 'none' }; Panel: { attrs: { backup?: string | null; columns?: number | null; labels?: string[] | null; pinned?: boolean | null; ratio?: number | null; tone: 'info' | 'warning' }; content: 'blocks' } }>;",
			"summary?: RichTextDocument | null;",
		},
		"types/richtext.ts":        {"export function checkRichText("},
		"validators/richtext.ts":   {"export const MemoBodyRichText: RichTextSpec = {"},
		"validators/types/memo.ts": {"richTextProblems(value.body, MemoBodyRichText)", `addFieldError(errors, "body", "richText", message)`},
		"orm.ts":                   {"refuse: value => richTextProblems(value, MemoBodyRichText)", `summary?: NonNullable<T.Memo["summary"]> | null;`},
	} {
		for _, want := range wants {
			if !strings.Contains(file(name), want) {
				t.Errorf("%s has no %q:\n%s", name, want, file(name))
			}
		}
	}
	plain := read("fixture-tracker-db")
	for _, name := range []string{"types/richtext.ts", "validators/richtext.ts"} {
		if plain(name) != "" {
			t.Errorf("fixture-tracker-db, which has no RichText field, has %s", name)
		}
	}
}
