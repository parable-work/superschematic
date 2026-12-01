package apigen_test

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/loader"
)

// wireRulesAPI is a schema local to apigen's testdata: a result and an
// input type with the wire rules, which the Go and the Rust SDK and router
// round trips load.
const wireRulesAPI = "wire-rules-api"

// TestOpenAPILeavesAnOmitEmptyFieldOutOfRequired: a writer leaves an
// @omitEmpty list or map out when it is empty, so a document without the
// key is valid, and openapi.json does not list the key as required. A
// client that checks what it sends against the schema, as the Rust SDK
// does, then sends the document its own types write. Every other required
// field is listed, a @writeNull field among none of them, since it is
// optional.
func TestOpenAPILeavesAnOmitEmptyFieldOutOfRequired(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join("testdata", "services", wireRulesAPI))
	if err != nil {
		t.Fatalf("load %s: %v", wireRulesAPI, err)
	}
	output, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  wireRulesAPI,
		ModulePath:  "example.com/schemas/api/" + wireRulesAPI,
		TypesModule: "example.com/schemas/types/go/" + wireRulesAPI,
		Clock:       goModuleClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string       `json:"required"`
				Properties map[string]any `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal([]byte(output.OpenAPISpecRaw), &spec); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][]string{
		"Manifest":      {"label", "digests"},
		"DispatchInput": {"dock"},
	} {
		got := spec.Components.Schemas[name]
		if !reflect.DeepEqual(got.Required, want) {
			t.Errorf("%s requires %v, want %v", name, got.Required, want)
		}
		for _, field := range []string{"names", "labels"} {
			if got.Properties[field] == nil {
				t.Errorf("%s does not describe %s", name, field)
			}
		}
	}
}
