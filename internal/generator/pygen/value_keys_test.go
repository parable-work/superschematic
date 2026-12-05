package pygen

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// valueKeysOutput generates fixture-db with a type whose fields have a min
// or max rule (Admission) and one with a required Generic.JSON field
// (Condition), under python.finite_bounded_numbers = finite and
// python.required_json_null = jsonNull, and writes it.
func valueKeysOutput(t *testing.T, finite, jsonNull string) (string, *ModuleOutput) {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, encoded := range []string{
		`{"name":"Admission","role":"APIInput","fields":[
			{"name":"requestsPerSecond","typeRef":{"name":"number"},"required":true,"validateMin":0.001,"validateMax":1000},
			{"name":"burst","typeRef":{"name":"number"},"validateMin":1},
			{"name":"weights","typeRef":{"name":"number","isArray":true},"validateMax":1},
			{"name":"label","typeRef":{"name":"number"}}
		]}`,
		`{"name":"Condition","role":"APIInput","fields":[
			{"name":"value","typeRef":{"name":"Generic.JSON"},"required":true},
			{"name":"field","typeRef":{"name":"string"},"required":true}
		]}`,
	} {
		var model ir.TypeDef
		if err := json.Unmarshal([]byte(encoded), &model); err != nil {
			t.Fatal(err)
		}
		schema.Types[model.Name] = &model
	}
	names := naming.Default()
	names.Python.FiniteBoundedNumbers = finite
	names.Python.RequiredJSONNull = jsonNull
	output, err := Generate(schema, Options{SchemaName: "value-keys", Naming: names})
	if err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(t.TempDir(), "value-keys")
	if err := WriteTypes(output, outDir); err != nil {
		t.Fatal(err)
	}
	return outDir, output
}

// TestValueKeysChangeOnlyTheirChecks pins the default output: under the
// defaults validate_all has no finite check and reads None in a required
// Generic.JSON field as missing, and each key changes only the check it
// names.
func TestValueKeysChangeOnlyTheirChecks(t *testing.T) {
	read := func(finite, jsonNull string) string {
		dir, output := valueKeysOutput(t, finite, jsonNull)
		src, err := os.ReadFile(filepath.Join(dir, output.PythonModuleName, "types.py"))
		if err != nil {
			t.Fatal(err)
		}
		return string(src)
	}
	defaults := read(naming.PythonOff, naming.PythonJSONNullMissing)
	for _, absent := range []string{"import math", `"finite"`, "None is JSON null"} {
		if strings.Contains(defaults, absent) {
			t.Errorf("default types.py contains %q", absent)
		}
	}
	finite := read(naming.PythonOn, naming.PythonJSONNullMissing)
	for _, want := range []string{
		"import math",
		`            if not math.isfinite(float(self.requests_per_second)):
                errors.add_field_error("requests_per_second", "finite", "must be a finite number")`,
		`errors.add_field_error(f"weights[{index}]", "finite", "must be a finite number")`,
	} {
		if !strings.Contains(finite, want) {
			t.Errorf("finite_bounded_numbers = on: types.py lacks %q", want)
		}
	}
	if strings.Contains(finite, `"label", "finite"`) {
		t.Error("finite_bounded_numbers = on checks a field with no min or max rule")
	}
	if strings.Contains(finite, "None is JSON null") {
		t.Error("finite_bounded_numbers changed the Generic.JSON check")
	}
	jsonNull := read(naming.PythonOff, naming.PythonJSONNullValue)
	if !strings.Contains(jsonNull, "None is JSON null") || strings.Contains(jsonNull, "import math") {
		t.Error("required_json_null = value: types.py lacks the null check or gained the finite check")
	}
}

// TestValueKeysRun runs the models under both keys' values: NaN and
// infinity are refused with "finite" only when finite_bounded_numbers is
// "on", and a required Generic.JSON field given None is a missing value
// under "missing" and JSON null under "value".
func TestValueKeysRun(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Python probe in -short mode")
	}
	pythonPath, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	if err := exec.Command(pythonPath, "-c", "import pydantic").Run(); err != nil {
		t.Skip("pydantic not available")
	}
	for _, tc := range []struct{ finite, jsonNull string }{
		{naming.PythonOff, naming.PythonJSONNullMissing},
		{naming.PythonOn, naming.PythonJSONNullValue},
	} {
		t.Run(tc.finite+"_"+tc.jsonNull, func(t *testing.T) {
			dir, output := valueKeysOutput(t, tc.finite, tc.jsonNull)
			script := fmt.Sprintf(`import sys
sys.path.insert(0, %q)
from %s.types import Admission, Condition

finite = %q == "on"
null_is_value = %q == "value"

def verdicts(model):
    return {key: [e["validator"] for e in errors] for key, errors in model.validate_all().errors.items()}

ok = Admission.model_construct(requests_per_second=5.0, burst=2.0, weights=[0.5], label=float("nan"))
assert verdicts(ok) == {}, verdicts(ok)

nan = Admission.model_construct(requests_per_second=float("nan"))
want = {"requests_per_second": ["finite"]} if finite else {}
assert verdicts(nan) == want, verdicts(nan)

inf = Admission.model_construct(requests_per_second=float("inf"), burst=float("-inf"), weights=[0.5, float("nan"), None])
want = {"requests_per_second": ["finite", "max"], "burst": ["finite", "min"], "weights[1]": ["finite"], "weights[2]": ["required"]} if finite else {"requests_per_second": ["max"], "burst": ["min"], "weights[2]": ["required"]}
assert verdicts(inf) == want, verdicts(inf)

null = Condition.model_validate({"value": None, "field": "status"})
want = {} if null_is_value else {"value": ["required"]}
assert verdicts(null) == want, verdicts(null)
assert verdicts(Condition.model_validate({"value": {"a": [1, None]}, "field": "status"})) == {}
`, dir, output.PythonModuleName, tc.finite, tc.jsonNull)
			probe := exec.Command(pythonPath, "-B", "-c", script)
			if out, err := probe.CombinedOutput(); err != nil {
				t.Fatalf("value keys probe: %v\n%s", err, out)
			}
		})
	}
}
