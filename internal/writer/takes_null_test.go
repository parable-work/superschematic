package writer

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestNoFormatWritesWhichMembersTakeNull: the loader works out which members
// of a body null is a value of (#1260), so no written schema states it, and
// the schema read back has the same ones.
func TestNoFormatWritesWhichMembersTakeNull(t *testing.T) {
	dependencies := loader.WithDependencyLoader(func(name string) (*ir.Schema, error) {
		return loader.LoadService(filepath.Join(tsFixtures, name))
	})
	marked := func(schema *ir.Schema) string {
		var names []string
		for _, typeDef := range schema.Types {
			for _, field := range typeDef.Fields {
				if field.TakesNull {
					names = append(names, typeDef.Name+"."+field.Name)
				}
			}
		}
		slices.Sort(names)
		return strings.Join(names, " ")
	}
	schema, err := loader.LoadService(filepath.Join(tsFixtures, "fixture-nulls-api"))
	if err != nil {
		t.Fatal(err)
	}
	want := marked(schema)
	if want == "" {
		t.Fatal("no member of the fixture takes null")
	}
	for _, format := range []Format{FormatTS, FormatJSON, FormatYAML} {
		t.Run(string(format), func(t *testing.T) {
			if source := writtenSource(t, schema, format); strings.Contains(source, "akesNull") {
				t.Errorf("the written schema says which members take null:\n%s", source)
			}
			if got := marked(writeAndReloadWith(t, schema, format, dependencies)); got != want {
				t.Errorf("read back, %q take null, want %q", got, want)
			}
		})
	}
}
