package pygen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// TestRichTypeModuleIsTheRuntimes keeps the module a package carries the
// schema runtime's (#1348). Copy the runtime's over it when this fails:
//
//	cp runtime/schema/python/superschematic_schema_runtime/richtext.py internal/generator/pygen/runtime/
func TestRichTypeModuleIsTheRuntimes(t *testing.T) {
	runtime, err := os.ReadFile("../../../runtime/schema/python/superschematic_schema_runtime/richtext.py")
	if err != nil {
		t.Fatal(err)
	}
	if string(runtime) != richTextModule {
		t.Error("internal/generator/pygen/runtime/richtext.py is not runtime/schema/python/superschematic_schema_runtime/richtext.py")
	}
}

// TestRichTypeModel: a model reads a document as its dict and writes it
// back the same, and validate_all reports each problem of one its field may
// not hold.
func TestRichTypeModel(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-package run in -short mode")
	}
	uv, err := exec.LookPath("uv")
	if err != nil {
		t.Skip("uv unavailable, skipping the generated model's documents")
	}
	project := filepath.Join(testpaths.RepoRoot(t), "runtime", "schema", "python")
	if out, err := exec.Command(uv, "run", "--project", project, "python", "-c", "import pydantic, superscalar").CombinedOutput(); err != nil {
		t.Skipf("runtime/schema/python's environment lacks pydantic or superscalar: %v\n%s", err, out)
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-rich-type-db"))
	if err != nil {
		t.Fatal(err)
	}
	output, err := Generate(schema, Options{SchemaName: "fixture-rich-type-db", Registry: registry.New(naming.Default())})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(uv, "run", "--project", project, "python", "-B", "-c", richTypeScript, output.PythonModuleName)
	command.Env = append(os.Environ(), "PYTHONPATH="+dir+string(os.PathListSeparator)+os.Getenv("PYTHONPATH"))
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("the generated model: %v\n%s", err, out)
	}
}

const richTypeScript = `
import importlib, json, sys

module = importlib.import_module(sys.argv[1])
types = importlib.import_module(sys.argv[1] + ".types")

document = {"type": "doc", "content": [
    {"type": "InvoiceCard", "attrs": {"invoice": "i1", "note": None}},
    {"type": "Panel", "attrs": {"tone": "info", "ratio": 0.5}, "content": [{"type": "paragraph", "content": [{"type": "text", "text": "caf\u00e9"}]}]},
]}
memo = module.Memo.model_validate({"title": "Plan", "body": document})
assert isinstance(memo.body, module.RichText) and memo.body.plain_text() == "caf\u00e9"
assert memo.body.refs(types.MEMO_BODY_RICH_TEXT) == [("Invoice", "i1")]
assert json.loads(memo.model_dump_json(exclude_none=True)) == {"title": "Plan", "body": document}
assert not memo.validate_all().errors, memo.validate_all().errors

cleared = module.Memo.model_validate({"title": "Plan", "body": document, "summary": None})
assert "summary" not in cleared.model_dump(exclude_none=True), "no document is no value"

bad = module.Memo(title="Bad", body={"type": "doc", "content": [{"type": "heading", "attrs": {"level": 9}}, {"type": "nope"}]},
    summary={"type": "doc", "content": [{"type": "InvoiceCard", "attrs": {"invoice": "i1"}}]})
errors = {name: [e["message"] for e in found] for name, found in bad.validate_all().errors.items()}
assert errors == {
    "body": ["/content/0/attrs/level: bad_attr", "/content/1: unknown_type"],
    "summary": ["/content/0: unknown_type"],
}, errors

for wrong in ("text", [1], 3):
    try:
        module.Memo(title="Bad", body=wrong)
    except ValueError:
        continue
    raise AssertionError(f"a body of {wrong!r} was read")
`
