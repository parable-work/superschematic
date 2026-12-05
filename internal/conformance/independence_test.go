package conformance_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/conformance"
	"github.com/parable-work/superschematic/internal/jsonschemas"
)

// TestCheckerIndependence verifies by AST inspection that every non-test Go
// file in internal/conformance imports only the Go standard library and
// github.com/parable-work/superschematic/ir. Zero runtime or generator helper
// packages may be imported (#928).
func TestCheckerIndependence(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("reading internal/conformance: %v", err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		checked++
		file, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parsing %s: %v", name, err)
		}
		for _, imp := range file.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if !strings.Contains(path, ".") {
				// Standard library package.
				continue
			}
			if path == "github.com/parable-work/superschematic/ir" {
				continue
			}
			t.Errorf("%s imports disallowed dependency %q; internal/conformance must import only stdlib and ir", name, path)
		}
	}
	if checked == 0 {
		t.Fatal("expected at least one non-test .go file in internal/conformance")
	}
}

// TestTraceJSONSchemaCompiles ensures the committed trace.schema.json is a
// valid JSON Schema draft 2020-12 document and validates serialized steps.
func TestTraceJSONSchemaCompiles(t *testing.T) {
	compiled, err := jsonschemas.Compile("superschematic://conformance-trace.schema.json", conformance.TraceSchemaJSON)
	if err != nil {
		t.Fatalf("compiling trace.schema.json: %v", err)
	}
	// Verify every action variant in a full positive trace passes the JSON Schema.
	steps := buildFullPositiveTrace()
	for i, step := range steps {
		raw := mustMarshalJSON(t, step)
		if err := jsonschemas.Validate(compiled, raw); err != nil {
			t.Errorf("step %d (%s) failed trace.schema.json validation: %v\njson: %s", i+1, step.Action.Type, err, string(raw))
		}
	}
	// Verify relative file exists on disk as well.
	if _, err := os.Stat(filepath.Join(".", "trace.schema.json")); err != nil {
		t.Errorf("trace.schema.json missing on disk: %v", err)
	}
}
