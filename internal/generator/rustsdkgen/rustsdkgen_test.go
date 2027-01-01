package rustsdkgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

const fixturesDir = "../../loader/tsreader/testdata/services"

func loadFixtureAPI(t *testing.T) *apigen.APIOutput {
	t.Helper()

	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-api"))
	if err != nil {
		t.Fatalf("load fixture-api: %v", err)
	}

	output, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  "fixture-api",
		ModulePath:  "example.com/schemas/api/fixture-api",
		TypesModule: "example.com/schemas/types/go/fixture-api",
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return output
}

func TestConvertEndpointBindsQueryEmbeddedPathParams(t *testing.T) {
	ep := apigen.EndpointInfo{
		Name:   "completeConnectorResearch",
		Path:   "/api/connector-requests/{requestId}/research/{researchId}/actions/complete",
		Method: "POST",
		QueryParams: []apigen.Param{
			{Name: "requestId", Type: "Identity.UUID", Required: true},
			{Name: "researchId", Type: "Identity.UUID", Required: false},
		},
	}

	converted := convertEndpoint(ep, false, "", nil)

	if converted.PathFormat != "/api/connector-requests/{}/research/{}/actions/complete" {
		t.Fatalf("unexpected path format: %s", converted.PathFormat)
	}
	if len(converted.PathArgs) != 2 || converted.PathArgs[0] != "request_id" || converted.PathArgs[1] != "research_id" {
		t.Fatalf("unexpected path args: %v", converted.PathArgs)
	}
	if len(converted.PathQueryBindings) != 2 {
		t.Fatalf("expected 2 query bindings, got %v", converted.PathQueryBindings)
	}
	if converted.PathQueryBindings[0].RustName != "request_id" || !converted.PathQueryBindings[0].Required {
		t.Fatalf("unexpected first binding: %+v", converted.PathQueryBindings[0])
	}
	if converted.PathQueryBindings[1].RustName != "research_id" || converted.PathQueryBindings[1].Required {
		t.Fatalf("unexpected second binding: %+v", converted.PathQueryBindings[1])
	}
}

func TestConvertEndpointPreservesArrayQueryType(t *testing.T) {
	ep := apigen.EndpointInfo{
		Name: "listItems", Path: "/api/items", Method: "GET",
		QueryParams: []apigen.Param{{Name: "stage", Type: "string", IsArray: true}},
	}
	converted := convertEndpoint(ep, false, "", nil)
	if len(converted.QueryParams) != 1 || converted.QueryParams[0].RustType != "Vec<String>" ||
		!converted.QueryParams[0].IsArray {
		t.Fatalf("array query type = %#v", converted.QueryParams)
	}
}

func TestRuntimeRulesDropAZeroListMinimum(t *testing.T) {
	zero, one := 0, 1
	if runtimeRules(ir.ValueRules{ValidateListMin: &zero}).ValidateListMin != nil {
		t.Fatal("a zero list minimum must not generate an unsigned comparison")
	}
	if got := runtimeRules(ir.ValueRules{ValidateListMin: &one}).ValidateListMin; got == nil || *got != 1 {
		t.Fatal("a positive list minimum was lost")
	}
	if runtimeRules(ir.ValueRules{}).ValidateListMin != nil {
		t.Fatal("an absent list minimum must stay absent")
	}
}

func TestConvertEndpointPathParamsTakePrecedenceOverQuery(t *testing.T) {
	ep := apigen.EndpointInfo{
		Name:   "tenantConnections",
		Path:   "/api/tenants/{tenantId}/connections",
		Method: "GET",
		PathParams: []apigen.Param{
			{Name: "tenantId", Type: "Identity.UUID", Required: true},
		},
	}

	converted := convertEndpoint(ep, false, "", nil)

	if len(converted.PathArgs) != 1 || converted.PathArgs[0] != "tenant_id" {
		t.Fatalf("unexpected path args: %v", converted.PathArgs)
	}
	if len(converted.PathQueryBindings) != 0 {
		t.Fatalf("expected no query bindings, got %v", converted.PathQueryBindings)
	}
}

func float64Ptr(value float64) *float64 {
	return &value
}

func paginatedListEndpoint() apigen.EndpointInfo {
	return apigen.EndpointInfo{
		Name:          "tenantConnectorTaps",
		Namespace:     "tenant-connector-taps",
		Path:          "/api/tenant-connector-taps/tenant-connector-taps",
		Method:        "GET",
		OutputType:    "TenantConnectorTapInfo",
		OutputIsArray: true,
		QueryParams: []apigen.Param{
			{Name: "tenantConnectorId", Type: "Identity.UUID", Required: false},
			{Name: "limit", Type: "number", Required: false, ValidateMax: float64Ptr(250)},
			{Name: "offset", Type: "number", Required: false},
		},
	}
}

func TestConvertEndpointComputesListAllPagination(t *testing.T) {
	converted := convertEndpoint(paginatedListEndpoint(), false, "", nil)

	if !converted.SupportsListAll {
		t.Fatal("expected paginated list endpoint to support a _all variant")
	}
	if converted.ListAllPageSize != 250 {
		t.Fatalf("expected page size 250 from the limit validate max, got %d", converted.ListAllPageSize)
	}
}

func TestConvertEndpointListAllRequiresDeclaredLimitMax(t *testing.T) {
	ep := paginatedListEndpoint()
	ep.QueryParams[1].ValidateMax = nil

	converted := convertEndpoint(ep, false, "", nil)

	if converted.SupportsListAll {
		t.Fatal("a list endpoint without a schema-declared limit max must not emit a _all variant")
	}
}

func TestConvertEndpointListAllSkipsRequiredQueryParams(t *testing.T) {
	ep := paginatedListEndpoint()
	ep.QueryParams[0].Required = true

	converted := convertEndpoint(ep, false, "", nil)

	if converted.SupportsListAll {
		t.Fatal("a list endpoint with required query params must not emit a _all variant")
	}
}

func TestConvertEndpointListAllSkipsNonArrayOutput(t *testing.T) {
	ep := paginatedListEndpoint()
	ep.OutputIsArray = false

	converted := convertEndpoint(ep, false, "", nil)

	if converted.SupportsListAll {
		t.Fatal("a non-list endpoint must not emit a _all variant")
	}
}

func TestWriteSDKEmitsControlPlaneHelpers(t *testing.T) {
	apiOutput := &apigen.APIOutput{
		SchemaName: "helper-api",
		Endpoints:  []apigen.EndpointInfo{paginatedListEndpoint()},
	}
	clock := codegen.DefaultClock()

	sdkOutput, err := Generate(apiOutput, "", "", clock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	outDir := t.TempDir()
	if err := WriteSDKWithTools(sdkOutput, nil, outDir, t.TempDir(), clock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}

	runtimeSrc, err := os.ReadFile(filepath.Join(outDir, "src", "runtime.rs"))
	if err != nil {
		t.Fatalf("read runtime.rs: %v", err)
	}
	if !strings.Contains(string(runtimeSrc), "pub fn with_header(") {
		t.Error("runtime.rs must expose RequestOptions::with_header")
	}
	if !strings.Contains(string(runtimeSrc), "request.header(header_name, header_value.clone())") {
		t.Error("with_header must set the named header")
	}

	clientSrc, err := os.ReadFile(filepath.Join(outDir, "src", "client.rs"))
	if err != nil {
		t.Fatalf("read client.rs: %v", err)
	}
	if !strings.Contains(string(clientSrc), "pub fn with_base_url(") {
		t.Error("client.rs must expose ClientConfig::with_base_url")
	}

	errorsSrc, err := os.ReadFile(filepath.Join(outDir, "src", "errors.rs"))
	if err != nil {
		t.Fatalf("read errors.rs: %v", err)
	}
	for _, helper := range []string{
		"pub fn status_code(",
		"pub fn error_code(",
		"pub fn is_auth_denied(",
		"pub fn is_transient(",
	} {
		if !strings.Contains(string(errorsSrc), helper) {
			t.Errorf("errors.rs must expose SDKError helper %s", helper)
		}
	}
	if !strings.Contains(string(errorsSrc), "code: Option<String>") {
		t.Error("SDKError::Api must preserve the RFC 7807 code")
	}

	namespaceSrc, err := os.ReadFile(filepath.Join(outDir, "src", "namespaces", "tenant_connector_taps.rs"))
	if err != nil {
		t.Fatalf("read namespace: %v", err)
	}
	if !strings.Contains(string(namespaceSrc), "pub async fn tenant_connector_taps_all(") {
		t.Error("paginated list endpoint must emit an auto-paginating _all variant")
	}
	if !strings.Contains(string(namespaceSrc), "const PAGE_SIZE: usize = 250;") {
		t.Error("_all variant must page with the schema-declared limit max")
	}
}

func intPtr(value int) *int {
	return &value
}

// TestArrayQueryParamsValidateEachItem: the server splits an array query
// parameter into items and checks each one (routes.tmpl), so the SDK checks
// each typed item and counts the typed list. It must not check the joined
// "a,b" text: the comma fails a pattern and a length limit, a list of
// numbers does not parse as one number, and an item with a comma in it
// counts twice. A text item is first checked to be one the comma-separated
// value carries, and a required list must have an item, which leaves a
// listMin of 1 nothing to check.
func TestArrayQueryParamsValidateEachItem(t *testing.T) {
	endpoint := apigen.EndpointInfo{
		Name:          "listItems",
		Namespace:     "items",
		Path:          "/api/items",
		Method:        "GET",
		OutputType:    "string",
		OutputIsArray: true,
		QueryParams: []apigen.Param{
			{Name: "tags", Type: "string", IsArray: true, Required: true, ValidatePattern: "^[a-z]+$", ValidateMinLength: intPtr(2), ValidateMaxLength: intPtr(3), ValidateListMin: intPtr(1), ValidateListMax: intPtr(2)},
			{Name: "scores", Type: "number", IsArray: true, ValidateMin: float64Ptr(1), ValidateMax: float64Ptr(5)},
		},
	}
	upload := endpoint
	upload.Name, upload.Method, upload.HasFileUpload = "uploadItems", "POST", true
	upload.FileUploadFields = []apigen.FileUploadField{{Name: "file", GoName: "File", Required: true}}
	apiOutput := &apigen.APIOutput{SchemaName: "items-api", Endpoints: []apigen.EndpointInfo{endpoint, upload}}
	clock := codegen.DefaultClock()
	sdkOutput, err := Generate(apiOutput, "", "", clock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	outDir := t.TempDir()
	if err := WriteSDKWithTools(sdkOutput, nil, outDir, t.TempDir(), clock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	source, err := os.ReadFile(filepath.Join(outDir, "src", "namespaces", "items.rs"))
	if err != nil {
		t.Fatalf("read namespace: %v", err)
	}
	generated := string(source)
	// Both the JSON and the multipart method validate the same way.
	for want, count := range map[string]int{
		"for query_param_item in query_param_value.iter() {":                                       2,
		"for (query_param_index, query_param_item) in query_param_value.iter().enumerate() {":      2,
		`runtime::check_query_list_item("tags", query_param_index, &query_param_item_text)?;`:      2,
		`return Err(SDKError::config("tags is required"));`:                                        2,
		"let query_param_item_text = query_param_item.to_string();":                                4,
		"if !query_param_pattern.is_match(&query_param_item_text) {":                               2,
		"if query_param_item_text.chars().count() < 2 {":                                           2,
		"if query_param_item_text.chars().count() > 3 {":                                           2,
		"if query_param_value.len() < 1 {":                                                         0,
		"if query_param_value.len() > 2 {":                                                         2,
		"let query_param_item_number = query_param_item_text":                                      2,
		"if query_param_item_number < 1.0 {":                                                       2,
		"if query_param_item_number > 5.0 {":                                                       2,
		"if let Some(query_param_value) = query.scores.as_ref().filter(|list| !list.is_empty()) {": 2,
		`query_params.push(("tags".to_string(), query_param_text));`:                               2,
		`query_params.push(("scores".to_string(), query_param_text));`:                             2,
	} {
		if got := strings.Count(generated, want); got != count {
			t.Errorf("namespace has %d of %q, want %d", got, want, count)
		}
	}
	for _, unwanted := range []string{
		"query_param_pattern.is_match(&query_param_text)",
		"query_param_text.chars().count()",
		"query_param_text.split(',')",
		"let query_param_number = query_param_text",
	} {
		if strings.Contains(generated, unwanted) {
			t.Errorf("namespace validates the joined array text: found %q", unwanted)
		}
	}
}

// TestBodyListMinOfOneChecksIsEmpty: a listMin of 1 on a body list
// argument refuses an empty list with is_empty(), as clippy::len_zero asks,
// and a larger listMin compares the length.
func TestBodyListMinOfOneChecksIsEmpty(t *testing.T) {
	endpoint := apigen.EndpointInfo{
		Name:       "saveItems",
		Namespace:  "items",
		Path:       "/api/items",
		Method:     "PUT",
		OutputType: "string",
		ScalarArgs: []apigen.Param{
			{Name: "tags", Type: "string", IsArray: true, Required: true, ValidateListMin: intPtr(1)},
			{Name: "links", Type: "string", IsArray: true, ValidateListMin: intPtr(1)},
			{Name: "scores", Type: "number", IsArray: true, ValidateListMin: intPtr(2)},
		},
	}
	apiOutput := &apigen.APIOutput{SchemaName: "items-api", Endpoints: []apigen.EndpointInfo{endpoint}}
	clock := codegen.DefaultClock()
	sdkOutput, err := Generate(apiOutput, "", "", clock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	outDir := t.TempDir()
	if err := WriteSDKWithTools(sdkOutput, nil, outDir, t.TempDir(), clock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	source, err := os.ReadFile(filepath.Join(outDir, "src", "namespaces", "items.rs"))
	if err != nil {
		t.Fatalf("read namespace: %v", err)
	}
	generated := string(source)
	for want, count := range map[string]int{
		"if input.tags.is_empty() {":                                            1,
		`return Err(SDKError::config("tags must contain at least 1 items"));`:   1,
		"if values.is_empty() {":                                                1,
		`return Err(SDKError::config("links must contain at least 1 items"));`:  1,
		"if values.len() < 2 {":                                                 1,
		`return Err(SDKError::config("scores must contain at least 2 items"));`: 1,
		"len() < 1": 0,
	} {
		if got := strings.Count(generated, want); got != count {
			t.Errorf("namespace has %d of %q, want %d", got, want, count)
		}
	}
}

func TestWriteSDKGolden(t *testing.T) {
	apiOutput := loadFixtureAPI(t)
	clock := codegen.DefaultClock()

	sdkOutput, err := Generate(apiOutput, "schemas-fixture-api-sdk", naming.Default().RustTypesCrate("fixture-api"), clock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	outDir := t.TempDir()
	if err := WriteSDKWithTools(sdkOutput, apiOutput, outDir, t.TempDir(), clock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(outDir, "Cargo.toml"))
	if err != nil {
		t.Fatalf("read Cargo.toml: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("expected non-empty Cargo.toml")
	}
	// Each execution of the shared namespace template uses its own data.
	if len(sdkOutput.Namespaces) < 2 {
		t.Fatal("expected multiple namespaces in fixture-api")
	}
	for _, ns := range sdkOutput.Namespaces {
		path := filepath.Join(outDir, "src", "namespaces", ns.ModuleName+".rs")
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if want := "pub struct " + ns.StructName + " {"; !strings.Contains(string(content), want) {
			t.Errorf("%s does not contain %q", path, want)
		}
	}
}

// TestSDKTokenMethodsFollowOperationsNotPublic pins when the SDK gets
// set_token and clear_token: when any operation needs a caller, whether or
// not the API is public, as in the TypeScript SDK. fixture-api declares
// such operations; fixture-nested-arrays-api declares none.
func TestSDKTokenMethodsFollowOperationsNotPublic(t *testing.T) {
	nestedArraysAPI := func(t *testing.T) *apigen.APIOutput {
		_, apiOutput := loadNestedArraysAPI(t)
		return apiOutput
	}
	for _, test := range []struct {
		name   string
		load   func(t *testing.T) *apigen.APIOutput
		public bool
		want   bool
	}{
		{"public with protected operations", loadFixtureAPI, true, true},
		{"not public with protected operations", loadFixtureAPI, false, true},
		{"public without protected operations", nestedArraysAPI, true, false},
		{"not public without protected operations", nestedArraysAPI, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			apiOutput := test.load(t)
			apiOutput.IsPublic = test.public
			clock := codegen.DefaultClock()
			sdkOutput, err := Generate(apiOutput, naming.Default().RustSDKCrate(apiOutput.SchemaName), naming.Default().RustTypesCrate(apiOutput.SchemaName), clock)
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			if sdkOutput.HasAuth != test.want {
				t.Errorf("HasAuth = %v, want %v", sdkOutput.HasAuth, test.want)
			}
			outDir := t.TempDir()
			if err := WriteSDKWithTools(sdkOutput, apiOutput, outDir, t.TempDir(), clock); err != nil {
				t.Fatalf("WriteSDKWithTools: %v", err)
			}
			got, err := os.ReadFile(filepath.Join(outDir, "src", "sdk.rs"))
			if err != nil {
				t.Fatalf("read src/sdk.rs: %v", err)
			}
			if marker := "pub fn set_token(&self, token: impl Into<String>) {"; strings.Contains(string(got), marker) != test.want {
				t.Errorf("src/sdk.rs contains %q: %v, want %v", marker, !test.want, test.want)
			}
		})
	}
}

// TestRustIdentifiersEscapeKeywords: an operation, argument or namespace
// named like a Rust keyword gets an identifier Rust accepts. crate, self,
// Self and super cannot be raw identifiers, so they take a trailing
// underscore, as the types' field names do.
func TestRustIdentifiersEscapeKeywords(t *testing.T) {
	for in, want := range map[string]string{"getTenant": "GetTenant", "api_2fa": "ApiN2fa", "!!!": "Value"} {
		if got := toRustTypeName(in); got != want {
			t.Errorf("toRustTypeName(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"getTenant": "get_tenant",
		"type":      "r#type",
		"match":     "r#match",
		"self":      "self_",
		"super":     "super_",
		"crate":     "crate_",
		"9lives":    "_9lives",
	} {
		if got := toRustMethodName(in); got != want {
			t.Errorf("toRustMethodName(%q) = %q, want %q", in, got, want)
		}
	}
	if got := toRustFieldName("self"); got != "self_" {
		t.Errorf("toRustFieldName(self) = %q", got)
	}
	if got := toRustModuleName("super"); got != "super_" {
		t.Errorf("toRustModuleName(super) = %q", got)
	}
}

func TestCryptoDependenciesAreGatedOnSchemaFeatures(t *testing.T) {
	clock := codegen.DefaultClock()

	cases := []struct {
		name           string
		endpoint       apigen.EndpointInfo
		wantEncrypted  bool
		wantIdempotent bool
		wantDeps       []string
		forbidDeps     []string
	}{
		{
			name:           "plain endpoint drops crypto and rand",
			endpoint:       apigen.EndpointInfo{Name: "getItem", Namespace: "items", Path: "/api/items", Method: "GET", OutputType: "string"},
			wantEncrypted:  false,
			wantIdempotent: false,
			forbidDeps:     []string{"aes-gcm", "base64", "rand", "rsa", "sha2"},
		},
		{
			name:           "idempotent endpoint pulls only rand",
			endpoint:       apigen.EndpointInfo{Name: "createItem", Namespace: "items", Path: "/api/items", Method: "POST", OutputType: "string", Idempotent: &ir.IdempotentConfig{}},
			wantEncrypted:  false,
			wantIdempotent: true,
			wantDeps:       []string{`rand = "0.8"`},
			forbidDeps:     []string{"aes-gcm", "base64", "rsa", "sha2"},
		},
		{
			name:           "encrypted POST endpoint pulls crypto suite",
			endpoint:       apigen.EndpointInfo{Name: "storeSecret", Namespace: "secrets", Path: "/api/secrets", Method: "POST", OutputType: "string", Encrypted: true},
			wantEncrypted:  true,
			wantIdempotent: false,
			wantDeps:       []string{`base64 = "0.22.1"`, `aes-gcm = "0.10"`, `rsa = { version = "0.9"`, `sha2 = "0.10.9"`, `rand = "0.8"`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			apiOutput := &apigen.APIOutput{
				SchemaName: "gated-api",
				Endpoints:  []apigen.EndpointInfo{tc.endpoint},
			}
			sdkOutput, err := Generate(apiOutput, "gated-api-sdk", "gated-api-types", clock)
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			if sdkOutput.HasEncryptedEndpoints != tc.wantEncrypted {
				t.Fatalf("HasEncryptedEndpoints = %t, want %t", sdkOutput.HasEncryptedEndpoints, tc.wantEncrypted)
			}
			if sdkOutput.HasIdempotentEndpoints != tc.wantIdempotent {
				t.Fatalf("HasIdempotentEndpoints = %t, want %t", sdkOutput.HasIdempotentEndpoints, tc.wantIdempotent)
			}
			outDir := t.TempDir()
			if err := WriteSDKWithTools(sdkOutput, nil, outDir, t.TempDir(), clock); err != nil {
				t.Fatalf("WriteSDKWithTools: %v", err)
			}
			cargoBytes, err := os.ReadFile(filepath.Join(outDir, "Cargo.toml"))
			if err != nil {
				t.Fatalf("read Cargo.toml: %v", err)
			}
			cargo := string(cargoBytes)
			for _, dep := range tc.wantDeps {
				if !strings.Contains(cargo, dep) {
					t.Errorf("Cargo.toml missing expected dependency %q:\n%s", dep, cargo)
				}
			}
			for _, dep := range tc.forbidDeps {
				if strings.Contains(cargo, dep) {
					t.Errorf("Cargo.toml unexpectedly contains %q:\n%s", dep, cargo)
				}
			}
			runtimeBytes, err := os.ReadFile(filepath.Join(outDir, "src", "runtime.rs"))
			if err != nil {
				t.Fatalf("read src/runtime.rs: %v", err)
			}
			runtimeSrc := string(runtimeBytes)
			if strings.Contains(runtimeSrc, "pub fn encrypt_request_payload(") != tc.wantEncrypted {
				t.Errorf("runtime.rs encrypt_request_payload presence mismatch (want %t)", tc.wantEncrypted)
			}
			if strings.Contains(runtimeSrc, "pub fn idempotency_key(") != tc.wantIdempotent {
				t.Errorf("runtime.rs idempotency_key presence mismatch (want %t)", tc.wantIdempotent)
			}
		})
	}
}
