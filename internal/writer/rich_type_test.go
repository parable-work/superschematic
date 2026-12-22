package writer

import (
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestRichTypeTSRoundTrip: a loaded schema's RichText fields and @block
// classes (#1348), and an API's views of them, are written in TypeScript as
// they were declared, without what the loader found for them, and read back
// as the same IR.
func TestRichTypeTSRoundTrip(t *testing.T) {
	deps := loader.WithDependencyLoader(func(name string) (*ir.Schema, error) {
		return loader.LoadService(filepath.Join(tsFixtures, name))
	})
	for service, wants := range map[string][]string{
		"fixture-rich-type-db": {
			"@block({ content: \"none\" })\n",
			"  invoice: Relation<Invoice>;\n",
			"  body: RichText<{ blocks: [InvoiceCard, Panel] }>;\n",
			"  summary: Nullable<RichText>;\n",
		},
		"fixture-rich-type-api": {"  body: RichText;\n", "RichText, source } from \"@superschematic/schema\";"},
	} {
		schema, err := loader.LoadService(filepath.Join(tsFixtures, service))
		if err != nil {
			t.Fatal(err)
		}
		source := writtenSource(t, schema, FormatTS)
		for _, want := range wants {
			if !strings.Contains(source, want) {
				t.Errorf("%s: the TypeScript misses %q:\n%s", service, want, source)
			}
		}
		// The view that named its column's blocks no longer does, so the
		// blocks' import goes with them.
		reloaded := writeAndReloadWith(t, schema, FormatTS, deps)
		reloaded.Imports = schema.Imports
		if got, want := normalizeIR(t, reloaded), normalizeIR(t, schema); got != want {
			t.Errorf("%s changed\nwant:\n%s\ngot:\n%s", service, want, got)
		}
	}
}
