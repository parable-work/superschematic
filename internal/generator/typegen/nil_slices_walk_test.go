package typegen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
)

// nilSlicesSchemaJSON is an order with the shapes normalizeNilSlices walks:
// required and optional lists, a list of lists, lists of objects that hold
// lists, an optional object, maps, an object with no list at all (Money),
// and an API input, whose fields are InputField wrappers.
const nilSlicesSchemaJSON = `{
  "types": {
    "Money": {
      "name": "Money",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "currency", "typeRef": { "name": "string" }, "required": true },
        { "name": "units", "typeRef": { "name": "number" }, "required": true },
        { "name": "note", "typeRef": { "name": "string" } }
      ]
    },
    "Tag": {
      "name": "Tag",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "name", "typeRef": { "name": "string" }, "required": true },
        { "name": "values", "typeRef": { "name": "string", "isArray": true }, "required": true },
        { "name": "aliases", "typeRef": { "name": "string", "isArray": true } }
      ]
    },
    "Line": {
      "name": "Line",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "sku", "typeRef": { "name": "string" }, "required": true },
        { "name": "title", "typeRef": { "name": "string" }, "required": true },
        { "name": "quantity", "typeRef": { "name": "number" }, "required": true },
        { "name": "gift", "typeRef": { "name": "boolean" } },
        { "name": "note", "typeRef": { "name": "string" } },
        { "name": "price", "typeRef": { "name": "Money" }, "required": true },
        { "name": "discount", "typeRef": { "name": "Money" } },
        { "name": "tags", "typeRef": { "name": "Tag", "isArray": true }, "required": true },
        { "name": "codes", "typeRef": { "name": "string", "isArray": true } },
        { "name": "options", "typeRef": { "name": "string", "isMap": true } }
      ]
    },
    "Order": {
      "name": "Order",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "id", "typeRef": { "name": "string" }, "required": true },
        { "name": "customer", "typeRef": { "name": "string" }, "required": true },
        { "name": "total", "typeRef": { "name": "Money" }, "required": true },
        { "name": "lines", "typeRef": { "name": "Line", "isArray": true }, "required": true },
        { "name": "notes", "typeRef": { "name": "string", "isArray": true } },
        { "name": "grid", "typeRef": { "name": "string", "isArray": true, "isArrayOfArrays": true }, "required": true },
        { "name": "tagsByKey", "typeRef": { "name": "Tag", "isMap": true } }
      ]
    },
    "OrderInput": {
      "name": "OrderInput",
      "role": "APIInput",
      "fields": [
        { "name": "customer", "typeRef": { "name": "string" }, "required": true },
        { "name": "lines", "typeRef": { "name": "Line", "isArray": true }, "required": true },
        { "name": "notes", "typeRef": { "name": "string", "isArray": true } }
      ]
    }
  }
}`

// TestGeneratedNilSliceWalk generates a module from nilSlicesSchemaJSON,
// drops testdata/nil_slices/walk_test.go into it and runs it under the race
// detector: normalizeNilSlices leaves hand-written values of every kind it
// walks, and random values of them and of the generated types, as a walk
// that remembers nothing about a type leaves them; types that hold
// themselves are walked; first walks that start together agree; and a later
// walk allocates nothing. The benchmarks run once. Set
// SUPERSCHEMATIC_BENCHTIME (for example 1s) to run them for that long,
// without the race detector, and print the numbers.
func TestGeneratedNilSliceWalk(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-module test run in -short mode")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "schema.config.json"), []byte(`{"name": "orders", "kind": "General", "outputs": {"types": {"go": {"enabled": true}}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "order.schema.json"), []byte(nilSlicesSchemaJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	schema, err := loader.LoadService(dir)
	if err != nil {
		t.Fatal(err)
	}
	output, err := Generate(schema, Options{
		SchemaName: "orders",
		ModulePath: "example.com/schemas/types/go/orders",
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatal(err)
	}
	code, err := os.ReadFile(filepath.Join("testdata", "nil_slices", "walk_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "orders")
	if err := SetReplacePaths(output, testpaths.Local(t), out); err != nil {
		t.Fatal(err)
	}
	if err := WriteTypes(output, out); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "walk_test.go"), code, 0o644); err != nil {
		t.Fatal(err)
	}
	tidy := exec.Command("go", "mod", "tidy")
	tidy.Dir = out
	if out, err := tidy.CombinedOutput(); err != nil {
		t.Skipf("go mod tidy failed (likely offline): %v\n%s", err, out)
	}
	vet := exec.Command("go", "vet", ".")
	vet.Dir = out
	if out, err := vet.CombinedOutput(); err != nil {
		t.Fatalf("generated module does not vet: %v\n%s", err, out)
	}
	run := exec.Command("go", "test", "-count=1", "-race", "-bench=.", "-benchtime=1x", ".")
	run.Dir = out
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("generated module test failed: %v\n%s", err, out)
	}
	if benchtime := os.Getenv("SUPERSCHEMATIC_BENCHTIME"); benchtime != "" {
		bench := exec.Command("go", "test", "-count=1", "-run=^$", "-bench=.", "-benchmem", "-benchtime="+benchtime, ".")
		bench.Dir = out
		out, err := bench.CombinedOutput()
		if err != nil {
			t.Fatalf("generated module benchmarks failed: %v\n%s", err, out)
		}
		t.Logf("%s", out)
	}
}
