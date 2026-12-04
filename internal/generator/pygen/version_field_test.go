package pygen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// versionFieldSchema is recipesSchema with Ledger, an @optimistic
// @strictJSON table.
func versionFieldSchema() *ir.Schema {
	schema := recipesSchema()
	schema.Types["Ledger"] = &ir.TypeDef{Name: "Ledger", Role: ir.RoleDBTable, Optimistic: true, StrictJSON: true, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "balance", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
	}}
	return schema
}

func versionFieldNaming(value string) naming.Naming {
	names := naming.Default()
	names.Python.VersionField = value
	return names
}

// writeVersionFieldPackage generates versionFieldSchema under value and
// returns the directory and the module.
func writeVersionFieldPackage(t *testing.T, value string) (string, *ModuleOutput) {
	t.Helper()
	output, err := Generate(versionFieldSchema(), Options{SchemaName: "recipes", Naming: versionFieldNaming(value)})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "recipes")
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	return dir, output
}

// TestVersionFieldText: under the default a @versioned and an @optimistic
// table's model holds version_ by the wire name _version, and a version
// graph's facade maps the version column to it; under python.version_field
// = "off" neither model holds it, the @strictJSON one drops the key before
// it validates, and the facade maps no field to the version column.
func TestVersionFieldText(t *testing.T) {
	const field = `version_: int = Field(default=0, alias="_version", serialization_alias="_version")`
	dir, output := writeVersionFieldPackage(t, naming.PythonOn)
	types, err := os.ReadFile(filepath.Join(dir, output.PythonModuleName, "types.py"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(types), field); got != 2 {
		t.Errorf("on: types.py holds the version field %d times, want 2 (Recipe, Ledger)", got)
	}
	if strings.Contains(string(types), "_drop_version_key") || strings.Contains(string(types), "model_validator") {
		t.Errorf("on: types.py drops _version")
	}

	dir, output = writeVersionFieldPackage(t, naming.PythonOff)
	types, err = os.ReadFile(filepath.Join(dir, output.PythonModuleName, "types.py"))
	if err != nil {
		t.Fatal(err)
	}
	for _, not := range []string{"version_:", "self.version_", `alias="_version"`} {
		if strings.Contains(string(types), not) {
			t.Errorf("off: types.py holds %s", not)
		}
	}
	if got := strings.Count(string(types), "def _drop_version_key("); got != 1 {
		t.Errorf("off: types.py drops _version in %d models, want 1 (Ledger)", got)
	}
	if !strings.Contains(string(types), ", model_validator") || !strings.Contains(string(types), "class HistoryRecord(") {
		t.Errorf("off: types.py lacks the model_validator import or HistoryRecord")
	}

	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-version-graph-db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		value  string
		column bool
	}{{naming.PythonOn, true}, {naming.PythonOff, false}} {
		output, err := Generate(schema, Options{SchemaName: "fixture-version-graph-db", Naming: versionFieldNaming(tc.value)})
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := WriteTypes(output, dir); err != nil {
			t.Fatal(err)
		}
		facade, err := os.ReadFile(filepath.Join(dir, output.PythonModuleName, "versiongraph_recipe.py"))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(facade), `_facade.Column("_version", "_version")`); got != tc.column {
			t.Errorf("%s: the facade maps the version column: %t, want %t", tc.value, got, tc.column)
		}
		types, err := os.ReadFile(filepath.Join(dir, output.PythonModuleName, "types.py"))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(types), "version_:"); got != tc.column {
			t.Errorf("%s: the graph's models hold version_: %t, want %t", tc.value, got, tc.column)
		}
	}
}

// versionFieldOffScript runs against the package under "off": the models
// declare no _version; a payload's _version is dropped, by extra='ignore'
// on Recipe and before validation on the @strictJSON Ledger, whose
// extra='forbid' still refuses any other unknown key; the models round-trip
// without it; and HistoryRecord[Recipe] reads the record Go writes.
const versionFieldOffScript = `
import importlib
import sys

from pydantic import ValidationError

module = importlib.import_module(sys.argv[1])
Recipe, Step, Ledger = module.Recipe, module.Step, module.Ledger
for model in (Recipe, Step, Ledger):
    names = {name for name in model.model_fields} | {f.alias for f in model.model_fields.values()}
    assert "version_" not in names and "_version" not in names, (model, names)

recipe = Recipe.from_dict({"id": "r1", "name": "Soup", "vegetarian": True, "_version": 3})
assert recipe.to_json_dict() == {"id": "r1", "name": "Soup", "notes": None, "vegetarian": True}, recipe.to_json_dict()
assert not hasattr(recipe, "version_") and recipe.model_extra is None, recipe
assert Recipe.from_json(recipe.to_json()) == recipe
assert not recipe.validate_all().errors, recipe.validate_all().errors

ledger = Ledger.from_dict({"id": "l1", "balance": 2.5, "_version": 7})
assert ledger.to_json_dict() == {"id": "l1", "balance": 2.5}, ledger.to_json_dict()
assert Ledger.from_json(ledger.to_json()) == ledger
try:
    Ledger.from_dict({"id": "l1", "balance": 2.5, "owner": "x"})
    raise AssertionError("Ledger read an unknown key")
except ValidationError as err:
    assert [(e["type"], e["loc"]) for e in err.errors()] == [("extra_forbidden", ("owner",))], err.errors()

record = module.HistoryRecord[Recipe].from_json(sys.argv[2])
assert record.version == 3 and record.value == Recipe(id="r1", name="Soup", vegetarian=True), record
assert "_version" not in record.to_json_dict()["value"], record.to_json_dict()
`

// TestVersionFieldOffRuns runs the generated package under
// python.version_field = "off".
func TestVersionFieldOffRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-package run in -short mode")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	if err := exec.Command(python, "-c", "import pydantic").Run(); err != nil {
		t.Skip("pydantic unavailable")
	}
	dir, output := writeVersionFieldPackage(t, naming.PythonOff)
	command := exec.Command(python, "-B", "-c", versionFieldOffScript, output.PythonModuleName, goHistoryRecord)
	command.Env = append(os.Environ(), "PYTHONPATH="+dir)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("generated package under version_field = off: %v\n%s", err, out)
	}
}
