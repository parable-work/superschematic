package typegen

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// scalarErrorsService is a type with an optional and a required field of
// a scalar with a pattern of its own, and a list of it.
const scalarErrorsService = "scalar-errors"

func scalarErrorsOutput(t *testing.T, n naming.Naming) *ModuleOutput {
	t.Helper()
	dir := filepath.Join(t.TempDir(), scalarErrorsService)
	field := func(name string, required, list bool) map[string]any {
		typeRef := map[string]any{"name": "Network.DomainName"}
		if list {
			typeRef["isArray"] = true
		}
		return map[string]any{"name": name, "typeRef": typeRef, "required": required}
	}
	files := map[string]any{
		"schema.config.json": map[string]any{
			"name":    scalarErrorsService,
			"kind":    "General",
			"outputs": map[string]any{"types": map[string]any{"go": map[string]any{"enabled": true}}},
		},
		filepath.Join("src", "sites.schema.json"): map[string]any{
			"scalars": map[string]any{
				"Network.DomainName": map[string]any{"name": "Network.DomainName", "languagePrimitive": "string"},
			},
			"types": map[string]any{
				"Site": map[string]any{"name": "Site", "role": "EmbeddedStruct", "jsonField": true, "fields": []any{
					field("domain", true, false),
					field("source", false, false),
					field("mirrors", false, true),
				}},
			},
		},
	}
	for rel, doc := range files {
		data, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, rel), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	schema, err := loader.LoadService(dir)
	if err != nil {
		t.Fatalf("load %s: %v", scalarErrorsService, err)
	}
	output, err := Generate(schema, Options{
		SchemaName: scalarErrorsService,
		ModulePath: "example.com/schemas/types/go/" + scalarErrorsService,
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
		Naming:     n,
	})
	if err != nil {
		t.Fatal(err)
	}
	return output
}

// TestScalarErrorsChangesOnlyTheScalarValueCheck: "rule" written out is the
// core's types.go; "core" and "both" change the scalar's
// validate<Symbol>Value alone.
func TestScalarErrorsChangesOnlyTheScalarValueCheck(t *testing.T) {
	core := goKeysFiles(t, scalarErrorsOutput(t, naming.Naming{}))
	if !strings.Contains(core["types.go"], "func validateNetworkDomainNameValue(") {
		t.Fatalf("Network.DomainName has no rules of its own:\n%s", core["types.go"])
	}
	rule := goKeysFiles(t, scalarErrorsOutput(t, goKeysNaming(t, "scalar_errors", "rule")))
	keyed := goKeysFiles(t, scalarErrorsOutput(t, goKeysNaming(t, "scalar_errors", "core")))
	both := goKeysFiles(t, scalarErrorsOutput(t, goKeysNaming(t, "scalar_errors", "both")))
	for name, text := range core {
		if rule[name] != text {
			t.Errorf(`scalar_errors = "rule" changes %s`, name)
		}
		if name != "types.go" && keyed[name] != text {
			t.Errorf(`scalar_errors = "core" changes %s`, name)
		}
		if name != "types.go" && both[name] != text {
			t.Errorf(`scalar_errors = "both" changes %s`, name)
		}
	}
	const coreReturn = "\tif !valid && len(coreErrs) > 0 {\n\t\treturn false, coreErrs\n\t}"
	if strings.Contains(core["types.go"], coreReturn) || !strings.Contains(keyed["types.go"], coreReturn) {
		t.Errorf(`scalar_errors = "core" does not return the core's errors first:%s`, keyed["types.go"])
	}
	const bothStart = "\tvar ruleErrs []ValidationError\n\tif !valid {\n\t\truleErrs = append(ruleErrs, coreErrs...)\n\t}"
	if strings.Contains(core["types.go"], bothStart) || !strings.Contains(both["types.go"], bothStart) || strings.Contains(both["types.go"], coreReturn) {
		t.Errorf(`scalar_errors = "both" does not start the rule errors with the core's:%s`, both["types.go"])
	}
}

// TestGeneratedScalarErrors builds the module under each value and checks,
// in it, the errors Validate reports for a domain that breaks the scalar's
// pattern: the rule's under "rule", the scalar library's under "core", and
// the library's followed by the rule's under "both".
func TestGeneratedScalarErrors(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-module builds in -short mode")
	}
	paths := testpaths.Local(t)
	for _, value := range []string{"rule", "core", "both"} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			output := scalarErrorsOutput(t, goKeysNaming(t, "scalar_errors", value))
			dir := filepath.Join(t.TempDir(), scalarErrorsService)
			if err := SetReplacePaths(output, paths, dir); err != nil {
				t.Fatal(err)
			}
			if err := WriteTypes(output, dir); err != nil {
				t.Fatal(err)
			}
			code := strings.Replace(strings.Replace(scalarErrorsModuleTest, "PACKAGE", output.PackageName, 1), "VALUE", value, 1)
			if err := os.WriteFile(filepath.Join(dir, "scalar_errors_test.go"), []byte(code), 0o644); err != nil {
				t.Fatal(err)
			}
			tidy := exec.Command("go", "mod", "tidy")
			tidy.Dir = dir
			if out, err := tidy.CombinedOutput(); err != nil {
				t.Skipf("go mod tidy failed (likely offline): %v\n%s", err, out)
			}
			run := exec.Command("go", "test", "-count=1", ".")
			run.Dir = dir
			if out, err := run.CombinedOutput(); err != nil {
				t.Errorf("generated module test failed: %v\n%s", err, out)
			}
		})
	}
}

// scalarErrorsModuleTest runs inside the generated module; PACKAGE is its
// package name and VALUE the go.scalar_errors value it was built under.
const scalarErrorsModuleTest = `package PACKAGE

import (
	"reflect"
	"testing"
)

const value = "VALUE"

func TestScalarErrors(t *testing.T) {
	good := NetworkDomainName("example.com")
	bad := NetworkDomainName("example.com/j/123")
	if _, errs := good.Validate(); len(errs) != 0 {
		t.Fatalf("example.com: %v", errs)
	}
	valid, library := bad.Validate()
	if valid || len(library) == 0 {
		t.Fatalf("the scalar library accepts %q", bad)
	}
	rule := []ValidationError{{Validator: "pattern", Message: "invalid format"}}
	if reflect.DeepEqual(library, rule) {
		t.Fatalf("the library's errors are the rule's: %+v", library)
	}
	want := rule
	switch value {
	case "core":
		want = library
	case "both":
		want = append(append([]ValidationError{}, library...), rule...)
	}

	site := Site{Domain: good, Source: &bad, Mirrors: []NetworkDomainName{good, bad}}
	errs := site.Validate()
	if got := errs["source"]; !reflect.DeepEqual(got, want) {
		t.Errorf("source = %+v, want %+v", got, want)
	}
	if got := errs["mirrors[1]"]; !reflect.DeepEqual(got, want) {
		t.Errorf("mirrors[1] = %+v, want %+v (all: %+v)", got, want, errs)
	}
	if _, ok := errs["domain"]; ok {
		t.Errorf("domain = %+v, want no error", errs["domain"])
	}

	// A missing required value is "required" under every value; "both"
	// adds the error of each rule the empty value breaks.
	empty := Site{}
	got, _ := empty.Validate()["domain"].([]ValidationError)
	if len(got) == 0 || got[0].Validator != "required" {
		t.Fatalf("an empty domain = %+v, want required first", got)
	}
	wantRest := []ValidationError(nil)
	if value == "both" {
		wantRest = rule
	}
	if rest := got[1:]; len(rest) != len(wantRest) || (len(rest) > 0 && !reflect.DeepEqual(rest, wantRest)) {
		t.Errorf("an empty domain = %+v, want required then %+v", got, wantRest)
	}
}
`
