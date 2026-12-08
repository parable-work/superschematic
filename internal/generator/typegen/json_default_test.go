package typegen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

// TestAJSONDefaultIsTheScalarsValue: a Generic.JSON field's Default<T, V>
// is the value V's text parses to (#1055). The scalar's Go value is that
// value's JSON, a byte slice: the quoted text assigned to it, and the ==
// that told an unset field, did not compile. The constructor and
// applyDefaults write the typed JSON, an unset field is an empty one, and
// a decoded null takes the default as an absent key does.
// TestJSONDefaultParity compiles and runs the types.
func TestAJSONDefaultIsTheScalarsValue(t *testing.T) {
	schema := loadJSONService(t, "json-default", map[string]any{
		"scalars": map[string]any{
			"Generic.JSON": map[string]any{"name": "Generic.JSON", "languagePrimitive": "string"},
		},
		"types": map[string]any{
			"Draft": map[string]any{"name": "Draft", "role": "EmbeddedStruct", "fields": []any{
				map[string]any{"name": "tags", "typeRef": map[string]any{"name": "Generic.JSON"}, "required": true, "default": "[]"},
				map[string]any{"name": "layout", "typeRef": map[string]any{"name": "Generic.JSON"}, "required": true, "default": `{ "cols": [1, "x"] }`},
				map[string]any{"name": "plain", "typeRef": map[string]any{"name": "Generic.JSON"}, "required": true},
			}},
		},
	})
	output, err := Generate(schema, Options{
		SchemaName: "json-default",
		ModulePath: "example.com/schemas/types/go/json-default",
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, typeInfo := range output.Types {
		if typeInfo.Name != "Draft" {
			continue
		}
		for _, field := range typeInfo.Fields {
			want := map[string]string{"tags": `GenericJSON("[]")`, "layout": `GenericJSON("{\"cols\":[1,\"x\"]}")`}[field.Name]
			if field.DefaultLiteral != want {
				t.Errorf("%s default literal = %q, want %q", field.Name, field.DefaultLiteral, want)
			}
		}
	}
	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(filepath.Join(dir, "types.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"\t\tTags:   GenericJSON(\"[]\"),\n",
		"\tif len(t.Tags) == 0 {\n\t\tt.Tags = GenericJSON(\"[]\")\n\t}\n",
		"\tif string(t.Layout) == \"null\" {\n\t\tt.Layout = GenericJSON(\"{\\\"cols\\\":[1,\\\"x\\\"]}\")\n\t}\n",
	} {
		if !strings.Contains(string(source), want) {
			t.Errorf("types.go lacks %q", want)
		}
	}
	for _, unwanted := range []string{"zeroTags", "zeroLayout", "len(t.Plain) == 0 {\n\t\tt.Plain ="} {
		if strings.Contains(string(source), unwanted) {
			t.Errorf("types.go holds %q", unwanted)
		}
	}
}
