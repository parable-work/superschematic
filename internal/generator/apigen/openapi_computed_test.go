package apigen_test

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

// TestOpenAPIMarksComputedMembersReadOnly: fixture-steps-view-api's OpenAPI
// document marks each @computed member of a view readOnly (#812), a value
// a response holds and no request sets, and not a member a request sets.
func TestOpenAPIMarksComputedMembersReadOnly(t *testing.T) {
	load := func(name string) *ir.Schema {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, name), loader.WithWarnings(func(*verify.Diagnostic) {}))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		return schema
	}
	schema, db := load("fixture-steps-view-api"), load("fixture-steps-db")
	output, err := apigen.Generate(schema, apigen.Options{
		Provider:     sessionauth.Provider{},
		SchemaName:   "fixture-steps-view-api",
		ModulePath:   "example.com/schemas/api/fixture-steps-view-api",
		TypesModule:  "example.com/schemas/types/go/fixture-steps-view-api",
		Dependencies: map[string]*ir.Schema{"fixture-steps-db": db},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]map[string]any `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal([]byte(output.OpenAPISpecRaw), &doc); err != nil {
		t.Fatal(err)
	}
	for view, computed := range map[string]string{"BatchView": "progress", "StepView": "blocked"} {
		properties := doc.Components.Schemas[view].Properties
		if len(properties) == 0 {
			t.Fatalf("the document has no %s", view)
		}
		if properties[computed]["readOnly"] != true {
			t.Errorf("%s.%s = %v, want readOnly", view, computed, properties[computed])
		}
		// A column's member a request may set is not.
		if properties["title"]["readOnly"] != nil {
			t.Errorf("%s.title = %v, want no readOnly", view, properties["title"])
		}
	}
}
