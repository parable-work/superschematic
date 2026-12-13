package sdkgen

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"text/template"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	"github.com/parable-work/superschematic/internal/goldentest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

const fixturesDir = "../../loader/tsreader/testdata/services"

func loadFixtureAPI(t *testing.T) (*ir.Schema, *apigen.APIOutput, map[string]bool) {
	t.Helper()

	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-api"))
	if err != nil {
		t.Fatalf("load fixture-api: %v", err)
	}

	upstream, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-db"))
	if err != nil {
		t.Fatalf("load fixture-db: %v", err)
	}

	apiOutput, err := apigen.Generate(schema, apigen.Options{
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
	if apiOutput == nil {
		t.Fatal("expected API output for fixture-api")
	}

	tsOutput, err := tsgen.Generate(schema, tsgen.Options{
		SchemaName:   "fixture-api",
		Dependencies: map[string]*ir.Schema{"fixture-db": upstream},
		DependencyPackages: map[string]string{
			"fixture-db": naming.Default().NpmTypesPackage("fixture-db"),
		},
	})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}

	return schema, apiOutput, tsgen.ParseableTypeNames(tsOutput)
}

func TestGenerateFixtureAPI(t *testing.T) {
	_, apiOutput, parseable := loadFixtureAPI(t)

	clock := codegen.DefaultClock()

	output, err := Generate(apiOutput, parseable, clock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if output == nil {
		t.Fatal("expected SDK output")
	}
	if len(output.Namespaces) == 0 {
		t.Fatal("expected at least one namespace")
	}
}

func TestToolsNamespaceUsesSDKPropertyIdentifier(t *testing.T) {
	_, apiOutput, parseable := loadFixtureAPI(t)
	clock := codegen.DefaultClock()
	sdkOutput, err := Generate(apiOutput, parseable, clock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	toolsOutput, err := GenerateTools(sdkOutput, apiOutput, clock)
	if err != nil {
		t.Fatalf("GenerateTools: %v", err)
	}
	for index := range toolsOutput.Namespaces {
		if !toolsOutput.Namespaces[index].IsScopedNS {
			toolsOutput.Namespaces[index].Name = "acme-authoring"
			break
		}
	}

	tmpl, err := template.New("tools-index.tmpl").Funcs(
		codegen.MergeTemplateFuncs(tsutil.BaseTemplateFuncs(), toolsTemplateFuncs()),
	).ParseFS(templatesFS, "templates/tools-index.tmpl")
	if err != nil {
		t.Fatalf("parse tools template: %v", err)
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "tools-index.tmpl", toolsOutput); err != nil {
		t.Fatalf("execute tools template: %v", err)
	}
	generated := buf.String()
	if !strings.Contains(generated, "sdk.acmeAuthoring.") {
		t.Fatalf("hyphenated namespace did not use its SDK property identifier")
	}
	if strings.Contains(generated, "sdk.acme-authoring.") {
		t.Fatalf("hyphenated namespace produced invalid TypeScript property access")
	}
}

func TestSDKConfigExposesOptionalFetch(t *testing.T) {
	_, apiOutput, parseable := loadFixtureAPI(t)
	clock := codegen.DefaultClock()
	sdkOutput, err := Generate(apiOutput, parseable, clock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	outDir := t.TempDir()
	if err := WriteSDKWithTools(sdkOutput, apiOutput, outDir, clock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	typesBytes, err := os.ReadFile(filepath.Join(outDir, "types.ts"))
	if err != nil {
		t.Fatalf("read types.ts: %v", err)
	}
	types := string(typesBytes)
	for _, want := range []string{
		"export type FetchLike",
		"fetch?: FetchLike",
		"export interface HttpRequestOptions",
	} {
		if !strings.Contains(types, want) {
			t.Fatalf("types.ts missing %q", want)
		}
	}
}

func TestGeneratedPackageJSONHasNoAxios(t *testing.T) {
	_, apiOutput, parseable := loadFixtureAPI(t)
	clock := codegen.DefaultClock()
	sdkOutput, err := Generate(apiOutput, parseable, clock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	outDir := t.TempDir()
	if err := WriteSDKWithTools(sdkOutput, apiOutput, outDir, clock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	pkg, err := os.ReadFile(filepath.Join(outDir, "package.json"))
	if err != nil {
		t.Fatalf("read package.json: %v", err)
	}
	if strings.Contains(string(pkg), "axios") {
		t.Fatalf("generated package.json still depends on axios:\n%s", pkg)
	}
}

// TestSDKAuthFollowsOperationsNotPublic pins when the SDK sends
// credentials: when any operation needs a caller, whether or not the API is
// public. The TypeScript router enforces @auth and @requirePermission on
// every API, so an SDK that ignored auth.token for a non-public API could
// not call its protected routes. fixture-api declares such operations;
// fixture-nested-arrays-api declares none.
func TestSDKAuthFollowsOperationsNotPublic(t *testing.T) {
	fixtureAPI := func(t *testing.T) (*apigen.APIOutput, map[string]bool) {
		_, apiOutput, parseable := loadFixtureAPI(t)
		return apiOutput, parseable
	}
	nestedArraysAPI := func(t *testing.T) (*apigen.APIOutput, map[string]bool) {
		_, apiOutput, parseable := loadNestedArraysAPI(t)
		return apiOutput, parseable
	}
	for _, test := range []struct {
		name   string
		load   func(t *testing.T) (*apigen.APIOutput, map[string]bool)
		public bool
		want   bool
	}{
		{"public with protected operations", fixtureAPI, true, true},
		{"not public with protected operations", fixtureAPI, false, true},
		{"public without protected operations", nestedArraysAPI, true, false},
		{"not public without protected operations", nestedArraysAPI, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			apiOutput, parseable := test.load(t)
			apiOutput.IsPublic = test.public
			clock := codegen.DefaultClock()
			sdkOutput, err := Generate(apiOutput, parseable, clock)
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			if sdkOutput.HasAuth != test.want {
				t.Errorf("HasAuth = %v, want %v", sdkOutput.HasAuth, test.want)
			}
			outDir := t.TempDir()
			if err := WriteSDKWithTools(sdkOutput, apiOutput, outDir, clock); err != nil {
				t.Fatalf("WriteSDKWithTools: %v", err)
			}
			for file, marker := range map[string]string{
				"client.ts": "requestConfig.headers['Authorization'] = `Bearer ${token}`;",
				"index.ts":  "public setToken(token: string): void {",
			} {
				got, err := os.ReadFile(filepath.Join(outDir, file))
				if err != nil {
					t.Fatalf("read %s: %v", file, err)
				}
				if strings.Contains(string(got), marker) != test.want {
					t.Errorf("%s contains %q: %v, want %v", file, marker, !test.want, test.want)
				}
			}
		})
	}
}

func TestWriteSDKGolden(t *testing.T) {
	_, apiOutput, parseable := loadFixtureAPI(t)
	clock := codegen.DefaultClock()

	sdkOutput, err := Generate(apiOutput, parseable, clock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	outDir := t.TempDir()
	if err := WriteSDKWithTools(sdkOutput, apiOutput, outDir, clock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}

	goldenFiles := []string{
		"package.json",
		"tsconfig.json",
		"types.ts",
		"client.ts",
		"index.ts",
		"README.md",
		"namespaces/session.ts",
		"namespaces/tenant.ts",
		"tools/index.ts",
		"tools/schema.json",
		"tools/openai.json",
		"tools/anthropic.json",
	}

	for _, name := range goldenFiles {
		got, err := os.ReadFile(filepath.Join(outDir, name))
		if err != nil {
			t.Fatalf("read generated %s: %v", name, err)
		}

		goldenPath := filepath.Join("testdata", "golden", "fixture-api", name)
		if goldentest.Updating() {
			if err := os.MkdirAll(filepath.Dir(goldenPath), 0o755); err != nil {
				t.Fatalf("mkdir golden: %v", err)
			}
			if err := os.WriteFile(goldenPath, got, 0o644); err != nil {
				t.Fatalf("write golden %s: %v", name, err)
			}
			continue
		}

		want, err := os.ReadFile(goldenPath)
		if err != nil {
			t.Fatalf("read golden %s: %v (run with -update)", name, err)
		}
		if string(got) != string(want) {
			t.Errorf("%s differs from golden (run with -update to accept)", name)
		}
	}
}

// TestWriteLazySDKGolden: with lazyValidation (D82) a namespace imports the
// types package's types alone, and loads its validators and parsers, and
// superscalar with them, with a dynamic import that each method awaits
// first; the rest of the SDK is as without it.
func TestWriteLazySDKGolden(t *testing.T) {
	_, apiOutput, parseable := loadFixtureAPI(t)
	clock := codegen.DefaultClock()
	sdkOutput, err := Generate(apiOutput, parseable, clock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	sdkOutput.LazyValidation = true
	outDir := t.TempDir()
	if err := WriteSDKWithTools(sdkOutput, apiOutput, outDir, clock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	for _, name := range []string{"namespaces/session.ts", "namespaces/tenant.ts"} {
		got, err := os.ReadFile(filepath.Join(outDir, name))
		if err != nil {
			t.Fatalf("read generated %s: %v", name, err)
		}
		goldenPath := filepath.Join("testdata", "golden", "fixture-api-lazy", name)
		if goldentest.Updating() {
			if err := os.MkdirAll(filepath.Dir(goldenPath), 0o755); err != nil {
				t.Fatalf("mkdir golden: %v", err)
			}
			if err := os.WriteFile(goldenPath, got, 0o644); err != nil {
				t.Fatalf("write golden %s: %v", name, err)
			}
			continue
		}
		want, err := os.ReadFile(goldenPath)
		if err != nil {
			t.Fatalf("read golden %s: %v (run with -update)", name, err)
		}
		if string(got) != string(want) {
			t.Errorf("%s differs from golden (run with -update to accept)", name)
		}
		if strings.Contains(string(got), "} from '@schemas/fixture-api-types';") && !strings.Contains(string(got), "import type {") {
			t.Errorf("%s imports a value from the types package statically", name)
		}
	}
	for _, name := range []string{"client.ts", "index.ts", "types.ts"} {
		got, err := os.ReadFile(filepath.Join(outDir, name))
		if err != nil {
			t.Fatal(err)
		}
		want, err := os.ReadFile(filepath.Join("testdata", "golden", "fixture-api", name))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Errorf("%s differs from the SDK's without lazyValidation", name)
		}
	}
}

func TestNamespaceScalarGetArgsStayPositional(t *testing.T) {
	tmpl, err := template.New("namespace.tmpl").Funcs(
		codegen.MergeTemplateFuncs(tsutil.BaseTemplateFuncs(), customTemplateFuncs()),
	).ParseFS(templatesFS, "templates/namespace.tmpl")
	if err != nil {
		t.Fatalf("parse namespace template: %v", err)
	}

	data := struct {
		SDK       *SDKOutput
		Namespace NamespaceInfo
	}{
		SDK: &SDKOutput{TypesPackage: "@schemas/web-api-types"},
		Namespace: NamespaceInfo{
			Name:      "vendors",
			ClassName: "VendorsNamespace",
			Imports: []string{
				"AcmeSlug",
				"newValidationErrors",
				"setFieldErrors",
				"validateAcmeSlugRequired",
			},
			Endpoints: []EndpointInfo{{
				Name:       "acmeVendorGrouping",
				Path:       "/api/vendors/acme-vendor-grouping",
				TSPath:     "/api/vendors/acme-vendor-grouping",
				Method:     "GET",
				OutputType: "AcmeVendorGrouping",
				ScalarArgs: []ScalarArg{
					{ScalarArg: apigen.ScalarArg{Name: "vendorSlug", Type: "Acme.Slug", Required: true}},
					{ScalarArg: apigen.ScalarArg{Name: "groupingPath", Type: "string", Required: true}},
				},
			}},
		},
	}

	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "namespace.tmpl", data); err != nil {
		t.Fatalf("execute namespace template: %v", err)
	}
	got := buf.String()

	requiredSnippets := []string{
		"public async acmeVendorGrouping(\n    vendorSlug: any,\n    groupingPath: any,\n    signal?: any,",
		"let scalarInput = {\n      vendorSlug,\n      groupingPath,\n    };",
		"if (typeof vendorSlug === 'object' && vendorSlug !== null && !Array.isArray(vendorSlug))",
		"requestSignal = groupingPath;",
		"validateAcmeSlugRequired(scalarInput.vendorSlug)",
		"if (scalarInput.groupingPath === undefined || scalarInput.groupingPath === null)",
		"const scalarParams = { ...scalarInput };",
	}
	for _, snippet := range requiredSnippets {
		if !strings.Contains(got, snippet) {
			t.Fatalf("expected namespace output to contain snippet:\n%s", snippet)
		}
	}
	if strings.Contains(got, "input: any") {
		t.Fatal("scalar GET endpoint rendered object-shaped input")
	}
}

func TestNamespaceBodyInputUsesGeneratedType(t *testing.T) {
	tmpl, err := template.New("namespace.tmpl").Funcs(
		codegen.MergeTemplateFuncs(tsutil.BaseTemplateFuncs(), customTemplateFuncs()),
	).ParseFS(templatesFS, "templates/namespace.tmpl")
	if err != nil {
		t.Fatalf("parse namespace template: %v", err)
	}

	data := struct {
		SDK       *SDKOutput
		Namespace NamespaceInfo
	}{
		SDK: &SDKOutput{TypesPackage: "@schemas/web-api-types"},
		Namespace: NamespaceInfo{
			Name:      "acme-authoring",
			ClassName: "AcmeAuthoringNamespace",
			Imports: []string{
				"PrepareAcmeProposalInput",
				"PrepareAcmeProposalResult",
				"validatePrepareAcmeProposalInput",
			},
			Endpoints: []EndpointInfo{{
				Name:          "prepareAdminAcmeProposal",
				Path:          "/api/acme/proposals/{proposalId}/actions/prepare",
				TSPath:        "/api/acme/proposals/${proposalId}/actions/prepare",
				Method:        "POST",
				InputType:     "PrepareAcmeProposalInput",
				OutputType:    "PrepareAcmeProposalResult",
				HasInput:      true,
				InputRequired: true,
				PathParams: []PathParam{{
					Name:   "proposalId",
					TSName: "proposalId",
					TSType: "string",
				}},
			}},
		},
	}

	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "namespace.tmpl", data); err != nil {
		t.Fatalf("execute namespace template: %v", err)
	}
	got := buf.String()
	if !strings.Contains(got, "input: PrepareAcmeProposalInput,") {
		t.Fatalf("generated SDK mutation input is not typed:\n%s", got)
	}
	if strings.Contains(got, "input: any,") {
		t.Fatal("generated SDK mutation input fell back to any")
	}
}

func TestConvertEndpointUsesPathAndMethod(t *testing.T) {
	got := convertEndpoint(apigen.EndpointInfo{
		Name:   "getShelfItem",
		Path:   "/api/shelves/{shelf_id}/items/{itemId}",
		Method: "GET",
		PathParams: []apigen.Param{
			{Name: "shelf_id", Type: "Identity.UUID"},
			{Name: "itemId", Type: "string"},
		},
	}, nil, nil)

	if got.Path != "/api/shelves/{shelf_id}/items/{itemId}" {
		t.Errorf("Path = %q", got.Path)
	}
	if got.Method != "GET" {
		t.Errorf("Method = %q", got.Method)
	}
	// Each value is one path segment, percent-encoded once.
	if got.TSPath != "/api/shelves/${encodeURIComponent(shelfId)}/items/${encodeURIComponent(itemId)}" {
		t.Errorf("TSPath = %q", got.TSPath)
	}
}

// TestScopedNamespaceEncodesTheScopeSegment pins that a scoped namespace
// reads its scope from the instance and encodes it as it encodes every
// other path parameter.
func TestScopedNamespaceEncodesTheScopeSegment(t *testing.T) {
	endpoint := convertEndpoint(apigen.EndpointInfo{
		Name:   "getItem",
		Path:   "/api/shelves/{shelfId}/items/{itemId}",
		Method: "GET",
		PathParams: []apigen.Param{
			{Name: "shelfId", Type: "string"},
			{Name: "itemId", Type: "string"},
		},
	}, nil, nil)
	tmpl, err := template.New("namespace.tmpl").Funcs(
		codegen.MergeTemplateFuncs(tsutil.BaseTemplateFuncs(), customTemplateFuncs()),
	).ParseFS(templatesFS, "templates/namespace.tmpl")
	if err != nil {
		t.Fatalf("parse namespace template: %v", err)
	}
	data := struct {
		SDK       *SDKOutput
		Namespace NamespaceInfo
	}{
		SDK: &SDKOutput{TypesPackage: "@schemas/shop-api-types"},
		Namespace: NamespaceInfo{
			Name:           "items",
			ClassName:      "ItemsNamespace",
			IsScopedNS:     true,
			ScopeParamName: "shelfId",
			Endpoints:      []EndpointInfo{endpoint},
		},
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "namespace.tmpl", data); err != nil {
		t.Fatalf("execute namespace template: %v", err)
	}
	want := "`/api/shelves/${encodeURIComponent(this.shelfId)}/items/${encodeURIComponent(itemId)}`"
	if got := buf.String(); !strings.Contains(got, want) {
		t.Fatalf("scoped namespace does not build %s:\n%s", want, got)
	}
}

// renderNamespace executes namespace.tmpl for one endpoint.
func renderNamespace(t *testing.T, endpoint EndpointInfo) string {
	t.Helper()
	tmpl, err := template.New("namespace.tmpl").Funcs(
		codegen.MergeTemplateFuncs(tsutil.BaseTemplateFuncs(), customTemplateFuncs()),
	).ParseFS(templatesFS, "templates/namespace.tmpl")
	if err != nil {
		t.Fatalf("parse namespace template: %v", err)
	}
	data := struct {
		SDK       *SDKOutput
		Namespace NamespaceInfo
	}{
		SDK:       &SDKOutput{TypesPackage: "@schemas/shop-api-types"},
		Namespace: NamespaceInfo{Name: "archives", ClassName: "ArchivesNamespace", Endpoints: []EndpointInfo{endpoint}, HasFileUpload: endpoint.HasFileUpload},
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "namespace.tmpl", data); err != nil {
		t.Fatalf("execute namespace template: %v", err)
	}
	return buf.String()
}

// TestNamespaceMultipartPreservesQueryParams pins that a file-upload
// endpoint with query parameters takes them in both the convenience and the
// raw method and sends them with the request.
func TestNamespaceMultipartPreservesQueryParams(t *testing.T) {
	got := renderNamespace(t, EndpointInfo{
		Name:          "importArchive",
		Path:          "/api/stores/{storeId}/import",
		TSPath:        "/api/stores/${storeId}/import",
		Method:        "POST",
		InputType:     "ImportArchiveInput",
		OutputType:    "ImportArchiveResult",
		HasInput:      true,
		HasFileUpload: true,
		PathParams:    []PathParam{{Name: "storeId", TSName: "storeId", TSType: "string"}},
		QueryParams:   []QueryParam{{Name: "dryRun", TSName: "dryRun", TSType: "boolean"}},
		FileUploadFields: []FileUploadField{{
			Name: "file", TSName: "file", ScalarType: "File.Archive", Required: true,
		}},
	})
	for _, snippet := range []string{
		"files: {file: File; },\n    params?: { dryRun?: boolean },\n    signal?: AbortSignal | RequestOptions",
		"formData: FormData,\n    params?: { dryRun?: boolean },\n    signal?: AbortSignal | RequestOptions",
		"import type { RequestOptions } from '../types';",
		"* @param params - Optional query parameters",
	} {
		if !strings.Contains(got, snippet) {
			t.Fatalf("multipart namespace output is missing:\n%s\n\ngenerated:\n%s", snippet, got)
		}
	}
	if count := strings.Count(got, "{ ...toRequestOptions(signal), params }"); count != 2 {
		t.Fatalf("the convenience and raw multipart methods must both send the query parameters; found %d calls\n%s", count, got)
	}
}

// TestNamespaceDeleteSendsDeclaredInput pins that a DELETE endpoint with an
// input sends it as the request body; the Go API handler decodes the body
// for every method that declares an input.
func TestNamespaceDeleteSendsDeclaredInput(t *testing.T) {
	got := renderNamespace(t, EndpointInfo{
		Name:          "archiveStore",
		Path:          "/api/stores/{storeId}",
		TSPath:        "/api/stores/${storeId}",
		Method:        "DELETE",
		InputType:     "ArchiveStoreInput",
		OutputType:    "ArchiveStoreResult",
		HasInput:      true,
		InputRequired: true,
		PathParams:    []PathParam{{Name: "storeId", TSName: "storeId", TSType: "string"}},
	})
	if !strings.Contains(got, "this.client.delete<ArchiveStoreResult>(\n      `/api/stores/${storeId}`,\n      { ...toRequestOptions(signal), data: input }") {
		t.Fatalf("DELETE does not send its input as the body:\n%s", got)
	}
}

// TestNamespaceDeleteSendsScalarArgumentsInTheBody pins that a DELETE
// endpoint without an input sends its other arguments as the request body;
// the Go API handler reads them from the body for every method but GET.
func TestNamespaceDeleteSendsScalarArgumentsInTheBody(t *testing.T) {
	got := renderNamespace(t, EndpointInfo{
		Name:          "removeTags",
		Path:          "/api/posts/{id}/tags",
		TSPath:        "/api/posts/${id}/tags",
		Method:        "DELETE",
		OutputType:    "string",
		OutputIsArray: true,
		PathParams:    []PathParam{{Name: "id", TSName: "id", TSType: "string"}},
		ScalarArgs: []ScalarArg{
			{ScalarArg: apigen.ScalarArg{Name: "labels", Type: "string", Required: true, IsArray: true}},
			{ScalarArg: apigen.ScalarArg{Name: "reason", Type: "string"}},
		},
	})
	if !strings.Contains(got, "this.client.delete<string[]>(\n      `/api/posts/${id}/tags`,\n      { ...toRequestOptions(requestSignal), data: scalarInput }") {
		t.Fatalf("DELETE does not send its arguments as the body:\n%s", got)
	}
}
