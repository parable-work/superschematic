package gosdkgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/mod/modfile"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/loader"
)

const fixturesDir = "../../loader/tsreader/testdata/services"

func loadFixtureAPI(t *testing.T) *apigen.APIOutput {
	t.Helper()

	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-api"))
	if err != nil {
		t.Fatalf("load fixture-api: %v", err)
	}
	upstream, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-db"))
	if err != nil {
		t.Fatalf("load fixture-db: %v", err)
	}

	output, err := apigen.Generate(schema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     "fixture-api",
		ModulePath:     "example.com/schemas/api/fixture-api",
		TypesModule:    "example.com/schemas/types/go/fixture-api",
		IsPublic:       true,
		UpstreamSchema: "fixture-db",
		UpstreamIR:     upstream,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return output
}

func TestWriteSDKGolden(t *testing.T) {
	apiOutput := loadFixtureAPI(t)
	clock := codegen.DefaultClock()

	sdkOutput, err := Generate(apiOutput, "example.com/schemas/sdk/go/fixture-api", "sdk", clock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	outDir := t.TempDir()
	typesDir := t.TempDir()
	if err := WriteSDKWithTools(sdkOutput, apiOutput, outDir, typesDir, clock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(outDir, "sdk.go"))
	if err != nil {
		t.Fatalf("read sdk.go: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("expected non-empty sdk.go")
	}
}

// TestSDKTokenMethodsFollowOperationsNotPublic pins when the SDK gets
// SetToken and ClearToken: when any operation needs a caller, whether or
// not the API is public, as in the TypeScript SDK. fixture-api declares
// such operations; fixture-nested-arrays-api declares none.
func TestSDKTokenMethodsFollowOperationsNotPublic(t *testing.T) {
	fixtureAPI := func(t *testing.T) (*apigen.APIOutput, string) {
		return loadFixtureAPI(t), "example.com/schemas/sdk/go/fixture-api"
	}
	nestedArraysAPI := func(t *testing.T) (*apigen.APIOutput, string) {
		_, apiOutput := loadNestedArraysAPI(t)
		return apiOutput, nestedArraysSDKModule
	}
	for _, test := range []struct {
		name   string
		load   func(t *testing.T) (*apigen.APIOutput, string)
		public bool
		want   bool
	}{
		{"public with protected operations", fixtureAPI, true, true},
		{"not public with protected operations", fixtureAPI, false, true},
		{"public without protected operations", nestedArraysAPI, true, false},
		{"not public without protected operations", nestedArraysAPI, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			apiOutput, modulePath := test.load(t)
			apiOutput.IsPublic = test.public
			clock := codegen.DefaultClock()
			sdkOutput, err := Generate(apiOutput, modulePath, "sdk", clock)
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			if sdkOutput.HasAuth != test.want || sdkOutput.Runtime.HasAuth != test.want {
				t.Errorf("HasAuth = %v, Runtime.HasAuth = %v, want %v", sdkOutput.HasAuth, sdkOutput.Runtime.HasAuth, test.want)
			}
			outDir := t.TempDir()
			if err := WriteSDKWithTools(sdkOutput, apiOutput, outDir, t.TempDir(), clock); err != nil {
				t.Fatalf("WriteSDKWithTools: %v", err)
			}
			got, err := os.ReadFile(filepath.Join(outDir, "sdk.go"))
			if err != nil {
				t.Fatalf("read sdk.go: %v", err)
			}
			if marker := ") SetToken(token string) {"; strings.Contains(string(got), marker) != test.want {
				t.Errorf("sdk.go contains %q: %v, want %v", marker, !test.want, test.want)
			}
		})
	}
}

// TestEndpointParametersPreserveScalarWireTypes pins the Go SDK types of
// path and query parameters: an integer, float or boolean scalar keeps its
// JSON shape, so a tool call's numeric or boolean argument decodes into
// the query struct, and every other scalar travels as a string.
func TestEndpointParametersPreserveScalarWireTypes(t *testing.T) {
	for _, test := range []struct {
		param apigen.Param
		want  string
	}{
		{apigen.Param{Type: "Generic.Int64", IsInt: true}, "int64"},
		{apigen.Param{Type: "Generic.Probability", IsFloat: true}, "float64"},
		{apigen.Param{Type: "Acme.Flag", IsBool: true}, "bool"},
		{apigen.Param{Type: "Identity.UUID", IsUUID: true}, "string"},
		{apigen.Param{Type: "Temporal.DateTime", IsDateTime: true}, "string"},
		{apigen.Param{Type: "number"}, "float64"},
		{apigen.Param{Type: "boolean"}, "bool"},
		{apigen.Param{Type: "string"}, "string"},
	} {
		t.Run(test.param.Type, func(t *testing.T) {
			test.param.Name = "value"
			endpoint := convertEndpoint(apigen.EndpointInfo{
				Path: "/items/{value}", Method: "GET",
				PathParams: []apigen.Param{test.param}, QueryParams: []apigen.Param{test.param},
			}, false, "", "Items", nil)
			if got := endpoint.PathParams[0].GoType; got != test.want {
				t.Errorf("path parameter type = %s, want %s", got, test.want)
			}
			if got := endpoint.QueryParams[0]; got.GoType != test.want || !got.Pointer {
				t.Errorf("optional query parameter = %+v, want *%s", got, test.want)
			}
		})
	}
}

func TestSDKCopiesOnlyLocalReplacesAcrossModules(t *testing.T) {
	root := t.TempDir()
	out := filepath.Join(root, "sdk")
	types := filepath.Join(root, "types")
	clock := codegen.DefaultClock()
	sdk, err := Generate(loadFixtureAPI(t), "example.com/sdk", "sdk", clock)
	if err != nil {
		t.Fatal(err)
	}
	// Local paths are relative to whichever go.mod declared them. Follow
	// the transitive graph once, favoring the root over duplicate targets.
	for dir, content := range map[string]string{
		types: `module ` + sdk.TypesModule + `
replace (
	// example.com/comment => ../missing
	"example.com/local" v1.0.0 => "../local path" // local
	example.com/fork => example.com/remote v1.0.0
)
replace example.com/first => ../first
`,
		filepath.Join(root, "local path"): `module example.com/local
replace (
	example.com/leaf => ../sdk/sub
	example.com/first => ./ignored
	` + sdk.TypesModule + ` => ../types
)
`,
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := WriteSDK(sdk, out, types, clock); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	mod, err := modfile.Parse("go.mod", data, nil)
	if err != nil {
		t.Fatalf("parse generated go.mod: %v\n%s", err, data)
	}
	want := []ModuleReplace{
		{sdk.TypesModule, "../types"},
		{"example.com/first", "../first"},
		{"example.com/leaf", "./sub"},
		{"example.com/local", "../local path"},
	}
	if len(mod.Replace) != len(want) {
		t.Fatalf("expected %d replacements, got:\n%s", len(want), data)
	}
	for i, expected := range want {
		rep := mod.Replace[i]
		if rep.Old.Path != expected.Module || rep.New.Path != expected.RelPath {
			t.Errorf("replacement %d: got %s => %s, want %v", i, rep.Old.Path, rep.New.Path, expected)
		}
	}
}
