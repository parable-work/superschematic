package pygen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/checktest"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// runChecksPackage writes the package of schema and runs script with it,
// its module's name the one argument.
func runChecksPackage(t *testing.T, name string, schema *ir.Schema, script string, env ...string) []byte {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping generated-package run in -short mode")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	if err := exec.Command(python, "-c", "import pydantic").Run(); err != nil {
		t.Skip("pydantic not available")
	}
	output, err := Generate(schema, Options{SchemaName: name, Clock: codegen.FixedClock(time.Unix(0, 0).UTC())})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	run := exec.Command(python, "-B", "-c", script, output.PythonModuleName)
	run.Env = append(append(os.Environ(), "PYTHONPATH="+dir), env...)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("the %s package failed: %v\n%s", name, err, out)
	}
	return out
}

// TestGeneratedChecksAnswerAsTheVectors runs validate_all on each value of
// testdata/check_vectors.json with every check of it.
func TestGeneratedChecksAnswerAsTheVectors(t *testing.T) {
	report := filepath.Join(t.TempDir(), "report.json")
	runChecksPackage(t, checktest.Service, checktest.Schema(t), `
import importlib, json, os, sys

mod = importlib.import_module(sys.argv[1])


def reported(model):
    out = []
    for value in json.loads(os.environ["CHECK_VALUES"]):
        errors = model.model_validate(value).validate_all(by_alias=True).errors
        out.append(sorted(f"{key}: {error['validator']}" for key, entries in errors.items() for error in entries))
    return out


with open(os.environ["CHECK_REPORT"], "w") as file:
    json.dump({"Row": reported(mod.Row), "Part": reported(mod.Part)}, file)
`, "CHECK_VALUES="+checktest.Values(t), "CHECK_REPORT="+report)
	got, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	checktest.Compare(t, got)
}

// TestGeneratedChecksOfATable: a relation compares by the id of the model it
// holds, the errors stand under the field's name in either spelling, and
// the checks of a nested model stand under its field.
func TestGeneratedChecksOfATable(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-checks-db"))
	if err != nil {
		t.Fatal(err)
	}
	runChecksPackage(t, "fixture-checks-db", schema, `
import importlib, sys

Grant = importlib.import_module(sys.argv[1]).Grant
ada = {"id": "7d9f2c1a-0b3e-4f55-8c1d-2e3f4a5b6c7d", "email": "ada@example.com"}
ben = {"id": "7d9f2c1a-0b3e-4f55-8c1d-2e3f4a5b6c7e", "email": "ben@example.com"}


def verdicts(by_alias=False, **change):
    grant = {"scope": "personal", "requester": ada, "approver": ben, "member": ada, "createdFor": "2025-06-01T00:00:00Z", **change}
    errors = Grant.model_validate(grant).validate_all(by_alias=by_alias).errors
    return {key: [error["message"] for error in entries] for key, entries in errors.items()}


def same(got, want):
    assert got == want, got


same(verdicts(), {})
same(verdicts(approver=ada), {"approver": ["Nobody approves their own access."]})
same(verdicts(approver=None), {})
same(verdicts(startsAt="2026-01-02T00:00:00Z", endsAt="2026-01-01T00:00:00Z"), {"ends_at": ["It has to end after it starts."]})
same(verdicts(True, startsAt="2026-01-02T00:00:00Z", endsAt="2026-01-01T00:00:00Z"), {"endsAt": ["It has to end after it starts."]})
same(verdicts(note={}), {"note.link": ["Write a note or link one."], "note.text": ["Write a note or link one."]})
# The column of extra stores a null as no value.
same(verdicts(createdFor="2026-02-01T00:00:00Z", tags=[], extra=None), {})
proof = ["Choose one: a token, more to say, or tags."]
same(verdicts(createdFor="2026-02-01T00:00:00Z", tags=[], extra=0), {"extra": proof, "tags": proof, "token": proof})
`)
}
