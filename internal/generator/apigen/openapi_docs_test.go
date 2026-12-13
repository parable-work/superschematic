package apigen_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/goldentest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

func generateDocsFixtureAPI(t *testing.T, hooks ...apigen.OpenAPIHook) *apigen.APIOutput {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-docs"))
	if err != nil {
		t.Fatalf("load fixture-docs: %v", err)
	}
	output, err := apigen.Generate(schema, apigen.Options{
		Provider:     sessionauth.Provider{},
		SchemaName:   "fixture-docs",
		ModulePath:   "example.com/schemas/api/fixture-docs",
		TypesModule:  "example.com/schemas/types/go/fixture-docs",
		Clock:        codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		OpenAPIHooks: hooks,
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	return output
}

func openAPIOperation(t *testing.T, spec map[string]any, path, method string) map[string]any {
	t.Helper()
	item, ok := spec["paths"].(map[string]any)[path].(map[string]any)
	if !ok {
		t.Fatalf("no path %s", path)
	}
	op, ok := item[method].(map[string]any)
	if !ok {
		t.Fatalf("no %s %s", method, path)
	}
	return op
}

// TestOpenAPIUsesOperationDocs: an operation's @docs gives the summary and
// the description (over its comment), marks a deprecated or retired
// operation deprecated, and appears whole under the vendor key. An
// operation without @docs keeps its name and comment.
func TestOpenAPIUsesOperationDocs(t *testing.T) {
	output := generateDocsFixtureAPI(t)
	var spec map[string]any
	if err := json.Unmarshal([]byte(output.OpenAPISpecRaw), &spec); err != nil {
		t.Fatal(err)
	}

	get := openAPIOperation(t, spec, "/api/orders/{id}", "get")
	if get["summary"] != "Get an order" || get["description"] != "Returns one order by its identifier." {
		t.Errorf("getOrder summary/description = %q / %q", get["summary"], get["description"])
	}
	if _, ok := get["deprecated"]; ok {
		t.Error("an active operation is marked deprecated")
	}
	docs, ok := get[apigen.OpenAPIDocsKey].(map[string]any)
	if !ok {
		t.Fatalf("getOrder has no %s", apigen.OpenAPIDocsKey)
	}
	want := map[string]any{
		"title": "Get an order", "description": "Returns one order by its identifier.",
		"capability": "orders.get", "lifecycle": "active", "visibility": "public",
		"audience": "shoppers", "mappingStatus": "mapped",
		"useWhen":      "Use when you have an order identifier.",
		"doNotUseWhen": "Do not use to list orders; call listOrders.",
		"success":      "Returns the order with its total.",
		"errors": []any{map[string]any{
			"code":             "order_not_found",
			"description":      "No order has that identifier.",
			"commonCorrection": "Take the identifier from a listOrders result.",
		}},
	}
	if !reflect.DeepEqual(docs, want) {
		t.Errorf("getOrder docs = %#v\nwant %#v", docs, want)
	}

	list := openAPIOperation(t, spec, "/api/orders", "get")
	if list["summary"] != "listOrders" || list["description"] != "Lists every order. Without @docs the summary is the operation name." {
		t.Errorf("listOrders summary/description = %q / %q", list["summary"], list["description"])
	}
	if _, ok := list[apigen.OpenAPIDocsKey]; ok {
		t.Error("an operation without @docs carries the docs key")
	}

	open := openAPIOperation(t, spec, "/api/returns", "post")
	if open["deprecated"] != true {
		t.Error("a deprecated operation is not marked deprecated")
	}
	openDocs := open[apigen.OpenAPIDocsKey].(map[string]any)
	if openDocs["replacement"] != "orders.returns.create" || openDocs["sunset"] != "2027-01-31" || openDocs["mappingStatus"] != "uncertain" {
		t.Errorf("openReturn docs = %v", openDocs)
	}
	if _, ok := openDocs["audience"]; ok {
		t.Error("an undeclared audience is written")
	}
}

// TestOpenAPIDocsGolden pins the whole document for the docs fixture.
// Regenerate with: go test ./internal/generator/apigen -run TestOpenAPIDocsGolden -update
func TestOpenAPIDocsGolden(t *testing.T) {
	output := generateDocsFixtureAPI(t)
	golden := filepath.Join("testdata", "golden", "fixture-docs", "openapi.json")
	if goldentest.Updating() {
		if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, []byte(output.OpenAPISpecRaw), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("missing golden (run with -update): %v", err)
	}
	if string(want) != output.OpenAPISpecRaw {
		t.Fatalf("OpenAPI document changed; run with -update and review the diff\ngot:\n%s", output.OpenAPISpecRaw)
	}
}

// TestOpenAPIDocsSurviveAHookByteForByte: the docs record, errors list
// included, is built from maps, so a hook that edits nothing gives the same
// document a run without hooks does.
func TestOpenAPIDocsSurviveAHookByteForByte(t *testing.T) {
	plain := generateDocsFixtureAPI(t)
	hooked := generateDocsFixtureAPI(t, apigen.OpenAPIHook{
		Name: "noop",
		Edit: func(*ir.Schema, map[string]any) error { return nil },
	})
	if hooked.OpenAPISpecRaw != plain.OpenAPISpecRaw {
		t.Fatalf("a hook that edits nothing changed the document:\n%s", hooked.OpenAPISpecRaw)
	}
}

func TestOpenAPIDocsVendorExtensionPrefixAndHookPrecedence(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-docs"))
	if err != nil {
		t.Fatalf("load fixture-docs: %v", err)
	}
	names := naming.Naming{VendorExtensionPrefix: "x-acme"}

	renamed, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  "fixture-docs",
		ModulePath:  "example.com/schemas/api/fixture-docs",
		TypesModule: "example.com/schemas/types/go/fixture-docs",
		Naming:      names,
		Clock:       codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("generate with prefix: %v", err)
	}
	if strings.Contains(renamed.OpenAPISpecRaw, "x-superschematic") {
		t.Errorf("OpenAPI spec leaked default prefix:\n%s", renamed.OpenAPISpecRaw)
	}
	var spec map[string]any
	if err := json.Unmarshal([]byte(renamed.OpenAPISpecRaw), &spec); err != nil {
		t.Fatal(err)
	}
	get := openAPIOperation(t, spec, "/api/orders/{id}", "get")
	if _, ok := get[apigen.OpenAPIDocsKey]; ok {
		t.Errorf("default key %s still present", apigen.OpenAPIDocsKey)
	}
	docs, ok := get["x-acme-docs"].(map[string]any)
	if !ok || docs["capability"] != "orders.get" {
		t.Fatalf("x-acme-docs = %#v, want capability orders.get", get["x-acme-docs"])
	}

	hooked, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  "fixture-docs",
		ModulePath:  "example.com/schemas/api/fixture-docs",
		TypesModule: "example.com/schemas/types/go/fixture-docs",
		Naming:      names,
		Clock:       codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		OpenAPIHooks: []apigen.OpenAPIHook{{
			Name: "override-docs-key",
			Edit: func(_ *ir.Schema, doc map[string]any) error {
				op := doc["paths"].(map[string]any)["/api/orders/{id}"].(map[string]any)["get"].(map[string]any)
				record, ok := op["x-acme-docs"]
				if !ok {
					t.Errorf("OpenAPIHook did not see naming-seeded x-acme-docs key")
					return nil
				}
				delete(op, "x-acme-docs")
				op["x-custom-docs"] = record
				return nil
			},
		}},
	})
	if err != nil {
		t.Fatalf("generate with hook: %v", err)
	}
	var hookedSpec map[string]any
	if err := json.Unmarshal([]byte(hooked.OpenAPISpecRaw), &hookedSpec); err != nil {
		t.Fatal(err)
	}
	hookedGet := openAPIOperation(t, hookedSpec, "/api/orders/{id}", "get")
	if _, ok := hookedGet["x-acme-docs"]; ok {
		t.Error("x-acme-docs survived hook override")
	}
	if _, ok := hookedGet[apigen.OpenAPIDocsKey]; ok {
		t.Errorf("%s survived hook override", apigen.OpenAPIDocsKey)
	}
	if custom, ok := hookedGet["x-custom-docs"].(map[string]any); !ok || custom["capability"] != "orders.get" {
		t.Fatalf("x-custom-docs = %#v, want capability orders.get", hookedGet["x-custom-docs"])
	}
}
