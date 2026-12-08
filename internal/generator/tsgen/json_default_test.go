package tsgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/loader"
)

// TestJSONDefaultIsTheValueItsTextParsesTo pins what the types package of
// fixture-list-defaults-db writes for its Generic.JSON fields declared
// Default<T, V> (#1055): the value V's text parses to, in the type's
// defaults, in the parser that fills them and in the table's definition,
// which a create that leaves the field unset writes. The text itself, a
// string, is what the column would then hold. A default that holds " as "
// keeps it: the cast follows the value.
func TestJSONDefaultIsTheValueItsTextParsesTo(t *testing.T) {
	const fixture = "fixture-list-defaults-db"
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture))
	if err != nil {
		t.Fatalf("load %s: %v", fixture, err)
	}
	output, err := Generate(schema, Options{SchemaName: fixture})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	const scoring = `{"scale":[1,2.5],"blind":true,"by":null,"rule":"one as two"}`
	for file, wants := range map[string][]string{
		"types/types.ts": {
			"  notes: [] as GenericJSON,\n",
			"  scoring: " + scoring + " as GenericJSON,\n",
		},
		"validators/types/tasting.ts": {
			`candidate["notes"] = [] as GenericJSON;`,
			`candidate["scoring"] = ` + scoring + ` as GenericJSON;`,
		},
		"orm.ts": {
			`{ name: "notes", column: "notes", field: "notes", qualified: "tasting.notes", json: true, required: true, default: [], `,
			`{ name: "scoring", column: "scoring", field: "scoring", qualified: "tasting.scoring", json: true, required: true, default: ` + scoring + `, `,
		},
	} {
		source, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range wants {
			if !strings.Contains(string(source), want) {
				t.Errorf("%s lacks %q", file, want)
			}
		}
		if strings.Contains(string(source), `"[]"`) {
			t.Errorf("%s holds the default's text, \"[]\", where its value belongs", file)
		}
	}
}
