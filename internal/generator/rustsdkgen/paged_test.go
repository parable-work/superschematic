package rustsdkgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/goldentest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// pagedService is the core fixture whose lists page by a cursor (D60).
const pagedService = "fixture-paged-api"

// pageVectors is the page vectors the runtimes are held to, which the
// crate test's stub server pages by.
const pageVectors = "../../../runtime/http/testdata/page_parity.json"

// filterVectors is the filter vectors the runtimes are held to (D106),
// whose queries the crate test holds the SDK's writer to.
const filterVectors = "../../../runtime/http/testdata/filter_parity.json"

// loadPagedAPI loads fixture-paged-api: listItems pages ItemView two to a
// page, at most five, beside a list and a boolean query parameter;
// listTags pages strings with the default limits; listParts pages
// PartView by a sort and a filter on a field of every kind (D106); getItem
// and placeBasket do not page. Each edit changes the schema before the API
// is generated.
func loadPagedAPI(t *testing.T, edits ...func(*ir.Schema) error) (*ir.Schema, *apigen.APIOutput) {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, pagedService))
	if err != nil {
		t.Fatalf("load %s: %v", pagedService, err)
	}
	for _, edit := range edits {
		if err := edit(schema); err != nil {
			t.Fatal(err)
		}
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:   sessionauth.Provider{},
		SchemaName: pagedService,
		Clock:      nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return schema, apiOutput
}

// addShelfTagsOperation adds catalog.listShelfTags to fixture-paged-api: a
// page of strings at a path value that is a number, beside a required
// query parameter, so its <method>_all copies the path value for each page
// and its query struct has no default.
func addShelfTagsOperation(schema *ir.Schema) error {
	for _, set := range schema.OperationSets {
		if set.Name != "Catalog" {
			continue
		}
		set.Operations = append(set.Operations, &ir.FieldDef{
			Name:     "listShelfTags",
			Comment:  "The tags of a shelf that start with a prefix.",
			TypeRef:  ir.TypeRef{Name: "string", IsArray: true},
			Required: true,
			Arguments: []*ir.ArgumentDef{
				{Name: "shelf", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
				{Name: "prefix", TypeRef: ir.TypeRef{Name: "string"}, Required: true, IsQuery: true},
			},
			HTTPMethod: "GET",
			RestPath:   "shelves/{shelf}/tags",
			Page:       &ir.OperationPage{DefaultLimit: 2, MaxLimit: 5},
		})
		return nil
	}
	return fmt.Errorf("schema %s has no Catalog operation set", schema.Name)
}

// addBinsOperation adds catalog.listBins to fixture-paged-api: a list of
// strings by limit and offset, the limit at most two, with a filter on
// their text (D106), so its offset <method>_all sends the filter with
// every page.
func addBinsOperation(schema *ir.Schema) error {
	for _, set := range schema.OperationSets {
		if set.Name != "Catalog" {
			continue
		}
		maxLimit := 2.0
		set.Operations = append(set.Operations, &ir.FieldDef{
			Name:     "listBins",
			Comment:  "The bins, by limit and offset, kept to the ones a filter finds.",
			TypeRef:  ir.TypeRef{Name: "string", IsArray: true},
			Required: true,
			Arguments: []*ir.ArgumentDef{
				{Name: "limit", TypeRef: ir.TypeRef{Name: "number"}, IsQuery: true, ValidateMax: &maxLimit},
				{Name: "offset", TypeRef: ir.TypeRef{Name: "number"}, IsQuery: true},
			},
			HTTPMethod: "GET",
			RestPath:   "bins",
			Filter: &ir.OperationFilter{Argument: "filter", Fields: []*ir.FilterField{{
				Name:      "label",
				Kind:      ir.FilterKindString,
				Operators: ir.FilterOperators(ir.FilterKindString, false),
				TypeRef:   &ir.TypeRef{Name: "string"},
			}}},
		})
		return nil
	}
	return fmt.Errorf("schema %s has no Catalog operation set", schema.Name)
}

// addSortedItemsOperation adds catalog.listAllItems to fixture-paged-api:
// an unpaged list with a typed multi-field sort (D60, amended).
func addSortedItemsOperation(schema *ir.Schema) error {
	for _, set := range schema.OperationSets {
		if set.Name != "Catalog" {
			continue
		}
		set.Operations = append(set.Operations, &ir.FieldDef{
			Name:     "listAllItems",
			Comment:  "All items without pagination, optionally sorted by name or sku.",
			TypeRef:  ir.TypeRef{Name: "ItemView", IsArray: true},
			Required: true,
			Arguments: []*ir.ArgumentDef{
				{Name: "sort", TypeRef: ir.TypeRef{Name: "string"}, IsQuery: true, Sort: []string{"name", "sku"}},
			},
			HTTPMethod: "GET",
			RestPath:   "items/all",
		})
		return nil
	}
	return fmt.Errorf("schema %s has no Catalog operation set", schema.Name)
}

// writePagedSDK writes the Rust SDK crate of fixture-paged-api to sdkDir
// against the types crate in typesDir.
func writePagedSDK(t *testing.T, apiOutput *apigen.APIOutput, sdkDir, typesDir string) *SDKOutput {
	t.Helper()
	sdkOutput, err := Generate(apiOutput, naming.Default().RustSDKCrate(pagedService), naming.Default().RustTypesCrate(pagedService), nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, typesDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	return sdkOutput
}

// TestPagedMethodsReturnAPageAndAPager: a paged operation's query struct
// ends with cursor and limit, checked by the bounds the route reads them
// with, its method returns runtime::Page<T> and <method>_all returns a
// Pager of T; an operation that does not page is unchanged. A sorted
// page's sort (D60, amended) is one of its own query fields, an optional
// String, before cursor and limit.
func TestPagedMethodsReturnAPageAndAPager(t *testing.T) {
	_, apiOutput := loadPagedAPI(t)
	sdkOutput, err := Generate(apiOutput, "", "", nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !sdkOutput.HasPagedEndpoints {
		t.Error("HasPagedEndpoints = false, want true")
	}
	endpoints := map[string]EndpointInfo{}
	for _, endpoint := range sdkOutput.Namespaces[0].Endpoints {
		endpoints[endpoint.MethodName] = endpoint
	}
	for _, tc := range []struct {
		method, output, item string
		params               []string
		maxLimit             float64
	}{
		{"list_items", "runtime::Page<types::ItemView>", "types::ItemView", []string{"ids", "inStock", "sort", "cursor", "limit"}, 5},
		{"list_tags", "runtime::Page<String>", "String", []string{"cursor", "limit"}, 100},
		{"list_parts", "runtime::Page<types::PartView>", "types::PartView", []string{"sort", "filter", "cursor", "limit"}, 5},
	} {
		endpoint := endpoints[tc.method]
		if endpoint.Page == nil || endpoint.OutputRustType != tc.output || endpoint.PageItemRustType != tc.item ||
			endpoint.AllMethodName != tc.method+"_all" || !endpoint.QueryDerivesDefault || endpoint.SupportsListAll {
			t.Errorf("%s: page %v, output %q, item %q, all %q, default %t, offset _all %t", tc.method, endpoint.Page,
				endpoint.OutputRustType, endpoint.PageItemRustType, endpoint.AllMethodName, endpoint.QueryDerivesDefault, endpoint.SupportsListAll)
		}
		var names []string
		for _, param := range endpoint.QueryParams {
			names = append(names, param.Name)
		}
		if strings.Join(names, ",") != strings.Join(tc.params, ",") {
			t.Errorf("%s query = %v, want %v", tc.method, names, tc.params)
			continue
		}
		cursor, limit := endpoint.QueryParams[len(names)-2], endpoint.QueryParams[len(names)-1]
		if cursor.RustType != "String" || cursor.Required || cursor.ValidateMinLength != nil || !cursor.EmptyIsAbsent ||
			*cursor.ValidateMaxLength != ir.PageCursorMaxLength || cursor.ValidatePattern != ir.PageCursorPattern {
			t.Errorf("%s cursor = %+v", tc.method, cursor)
		}
		if limit.RustType != "i64" || limit.Required || *limit.ValidateMin != 1 || *limit.ValidateMax != tc.maxLimit {
			t.Errorf("%s limit = %+v", tc.method, limit)
		}
	}
	if sort := endpoints["list_items"].QueryParams[2]; sort.RustType != "ListItemsSort" || sort.Required || !sort.IsSort {
		t.Errorf("list_items sort = %+v", sort)
	}
	if sort := endpoints["list_parts"].QueryParams[0]; sort.RustType != "ListPartsSort" || sort.Required || !sort.IsSort {
		t.Errorf("list_parts sort = %+v", sort)
	}
	for _, method := range []string{"get_item", "place_basket"} {
		if endpoint := endpoints[method]; endpoint.Page != nil || endpoint.AllMethodName != "" || endpoint.HasQueryParams {
			t.Errorf("%s pages: %+v", method, endpoint)
		}
	}
}

// TestFilteredMethodTakesATypedFilter: an operation with a FilterBy (D106)
// takes its filter as the query struct's field named for the argument,
// after its sort and before cursor and limit, an Option of
// <Operation>Filter: a member per field, in FilterBy's order, of the shape
// its operators give around the type a query parameter of the field's type
// has, nullable when it takes isNull. src/runtime.rs carries the shapes,
// the tool takes the filter as an object, and an operation without a
// filter is unchanged.
func TestFilteredMethodTakesATypedFilter(t *testing.T) {
	_, apiOutput := loadPagedAPI(t)
	sdkOutput, err := Generate(apiOutput, "", "", nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !sdkOutput.HasFilteredEndpoints {
		t.Error("HasFilteredEndpoints = false, want true")
	}
	endpoints := map[string]EndpointInfo{}
	for _, endpoint := range sdkOutput.Namespaces[0].Endpoints {
		endpoints[endpoint.MethodName] = endpoint
	}
	parts := endpoints["list_parts"]
	if parts.Filter == nil || parts.FilterStructName != "ListPartsFilter" || parts.FilterFieldName != "filter" ||
		parts.AllMethodName != "list_parts_all" || !parts.QueryDerivesDefault {
		t.Fatalf("list_parts filter = %v, struct %q, field %q, all %q, default %t", parts.Filter, parts.FilterStructName,
			parts.FilterFieldName, parts.AllMethodName, parts.QueryDerivesDefault)
	}
	filter := parts.QueryParams[1]
	if filter.Name != "filter" || filter.RustName != "filter" || filter.RustType != "ListPartsFilter" || filter.Required ||
		len(filter.FilterFields) != len(parts.FilterFields) {
		t.Fatalf("list_parts filter field = %+v", filter)
	}
	want := []FilterField{
		{"id", "id", "runtime::Equals<types::IdentityUUID>", false},
		{"name", "name", "runtime::Text<String>", false},
		{"kind", "kind", "runtime::Equals<types::PartKind>", false},
		{"quantity", "quantity", "runtime::Ordered<types::GenericInt64>", false},
		{"weight", "weight", "runtime::Ordered<f64>", false},
		{"price", "price", "runtime::Ordered<types::GenericDecimal>", false},
		{"discontinued", "discontinued", "runtime::Equals<bool>", false},
		{"madeAt", "made_at", "runtime::Ordered<types::TemporalDateTime>", false},
		{"retiredOn", "retired_on", "runtime::Ordered<types::TemporalDate>", true},
		{"supplierId", "supplier_id", "runtime::Equals<types::IdentityUUID>", true},
	}
	if len(parts.FilterFields) != len(want) {
		t.Fatalf("list_parts filter fields = %+v", parts.FilterFields)
	}
	for i, field := range parts.FilterFields {
		if field != want[i] {
			t.Errorf("filter field %d = %+v, want %+v", i, field, want[i])
		}
	}

	for _, method := range []string{"list_items", "list_tags", "get_item", "place_basket"} {
		endpoint := endpoints[method]
		if endpoint.Filter != nil || endpoint.FilterStructName != "" || len(endpoint.FilterFields) != 0 {
			t.Errorf("%s takes a filter: %+v", method, endpoint)
		}
		for _, param := range endpoint.QueryParams {
			if len(param.FilterFields) != 0 {
				t.Errorf("%s has a filter field %s", method, param.Name)
			}
		}
	}

	tools, err := GenerateTools(sdkOutput, apiOutput, nestedArraysClock)
	if err != nil {
		t.Fatalf("GenerateTools: %v", err)
	}
	for _, tool := range tools.Tools {
		property, ok := tool.Parameters.Properties["filter"]
		if ok != (tool.Name == "catalog.listParts") {
			t.Errorf("tool %s takes a filter: %t", tool.Name, ok)
		}
		if !ok {
			continue
		}
		// A member per field, and or, its groups (#816).
		if property.Type != "object" || len(property.Properties) != len(want)+1 || property.Properties["or"].Type != "array" {
			t.Fatalf("the tool's filter = %+v", property)
		}
		quantity := property.Properties["quantity"]
		if len(quantity.OneOf) != 2 || quantity.OneOf[1].Properties["gte"].Type != "integer" ||
			quantity.OneOf[1].Properties["in"].Type != "array" {
			t.Errorf("the tool's filter of quantity = %+v", quantity)
		}
		// ne and notIn are eq's and in's (D112).
		if quantity.OneOf[1].Properties["ne"].Type != "integer" || quantity.OneOf[1].Properties["notIn"].Type != "array" {
			t.Errorf("the tool's filter of quantity has no ne and notIn: %+v", quantity)
		}
		if _, nullable := property.Properties["retiredOn"].OneOf[1].Properties["isNull"]; !nullable {
			t.Errorf("the tool's filter of retiredOn has no isNull: %+v", property.Properties["retiredOn"])
		}
	}
}

// TestListAllPaginationKeepsAFilteredList: a list by limit and offset that
// takes a filter (D106) keeps its offset _all: the filter is a field of
// the query struct the _all sends with every page, and the struct, with no
// required field, derives Default.
func TestListAllPaginationKeepsAFilteredList(t *testing.T) {
	endpoint := paginatedListEndpoint()
	endpoint.Filter = &apigen.FilterInfo{
		Argument: "filter",
		TypeName: "TenantConnectorTapsFilter",
		Fields: []apigen.FilterFieldInfo{{
			Name:      "state",
			Kind:      ir.FilterKindString,
			Operators: ir.FilterOperators(ir.FilterKindString, true),
			Value:     apigen.BodyArg{Param: apigen.Param{Name: "filter[state]", Type: "string"}},
		}},
	}
	converted := convertEndpoint(endpoint, false, "", nil)
	if !converted.SupportsListAll || converted.ListAllPageSize != 250 || !converted.QueryDerivesDefault {
		t.Fatalf("a filtered list lost its offset _all or its query's default: %+v", converted)
	}
	if plain := convertEndpoint(paginatedListEndpoint(), false, "", nil); plain.QueryDerivesDefault {
		t.Fatal("the query struct of a list without a filter or a page gained a default")
	}
	filter := converted.QueryParams[len(converted.QueryParams)-1]
	if filter.Name != "filter" || filter.RustType != "TenantConnectorTapsFilter" || len(filter.FilterFields) != 1 ||
		filter.FilterFields[0] != (FilterField{"state", "state", "runtime::Text<String>", true}) {
		t.Fatalf("the filter field = %+v", filter)
	}
}

// TestListAllPaginationSkipsPagedOperations: the offset _all, inferred from
// limit and offset arguments, never fires on a paged operation, which has
// its own _all following next, even beside arguments that would make it.
func TestListAllPaginationSkipsPagedOperations(t *testing.T) {
	endpoint := paginatedListEndpoint()
	endpoint.Page = &apigen.PageInfo{DefaultLimit: 20, MaxLimit: 100, Operation: "Taps.tenantConnectorTaps"}
	converted := convertEndpoint(endpoint, false, "", nil)
	if converted.SupportsListAll || converted.ListAllPageSize != 0 {
		t.Fatalf("a paged operation got the offset _all: %+v", converted)
	}
	if converted.AllMethodName != "tenant_connector_taps_all" {
		t.Fatalf("AllMethodName = %q", converted.AllMethodName)
	}
}

// TestWriteSDKGoldenPaged pins every file of the Rust SDK crate for
// fixture-paged-api: Page and Pager in src/runtime.rs and their export,
// the paged methods and their _all, and tool documents whose returns are
// the page. Regenerate with:
// go test ./internal/generator/rustsdkgen -run TestWriteSDKGoldenPaged -update
func TestWriteSDKGoldenPaged(t *testing.T) {
	_, apiOutput := loadPagedAPI(t)
	root := t.TempDir()
	sdkDir := filepath.Join(root, "sdk", "rust", pagedService)
	writePagedSDK(t, apiOutput, sdkDir, filepath.Join(root, "types", "rust", pagedService))
	goldentest.Tree(t, sdkDir, filepath.Join("testdata", "golden", pagedService))
}

// TestPagedToolDispatchReadsAFilter pins src/tool_dispatch.rs of
// fixture-paged-api (outputs.sdk.rust.mcpDispatch): a list's tool reads
// its filter argument into the method's typed filter (#1009), a member per
// field by the shape its operators give and the groups of a filter that
// takes them, and sends it in the query struct, where the dispatch once
// refused the call. Regenerate with:
// go test ./internal/generator/rustsdkgen -run TestPagedToolDispatchReadsAFilter -update
func TestPagedToolDispatchReadsAFilter(t *testing.T) {
	_, apiOutput := loadPagedAPI(t)
	root := t.TempDir()
	sdkDir := filepath.Join(root, "sdk", "rust", pagedService)
	writeDispatchSDK(t, pagedService, apiOutput, sdkDir, filepath.Join(root, "types", "rust", pagedService), true)
	compareToolsGolden(t, sdkDir, pagedService+"-dispatch", "src/tool_dispatch.rs")

	source, err := os.ReadFile(filepath.Join(sdkDir, "src", "tool_dispatch.rs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"impl ToolFilter for crate::namespaces::catalog::ListPartsFilter {",
		`"id" => filter.id = Some(filter_equals(member, &at)?),`,
		`"name" => filter.name = Some(filter_text(member, &at)?),`,
		`"quantity" => filter.quantity = Some(filter_ordered(member, &at)?),`,
		`"madeAt" => filter.made_at = Some(filter_ordered(member, &at)?),`,
		`"or" => filter.or = filter_groups(member, &at)?,`,
		`_ => return Err(filter_error(&at, "is not a field this operation filters by")),`,
		`filter: filter_argument(args, "filter")?,`,
	} {
		if !strings.Contains(string(source), want) {
			t.Errorf("src/tool_dispatch.rs lacks %q", want)
		}
	}
	for _, old := range []string{`reason: "a filter argument"`, "filter: None,"} {
		if strings.Contains(string(source), old) {
			t.Errorf("src/tool_dispatch.rs still holds %q", old)
		}
	}
	readme, err := os.ReadFile(filepath.Join(sdkDir, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "A list's filter argument is read into the method's typed filter, its groups\nincluded"; !strings.Contains(string(readme), want) {
		t.Errorf("README.md lacks %q", want)
	}
}

// TestPagedSDKCrateBuildsAndRuns generates the Rust types crate and the
// Rust SDK crate of fixture-paged-api, with listShelfTags
// (addShelfTagsOperation) and listBins (addBinsOperation), into a temp
// tree laid out as a build writes it, checks the SDK crate with cargo
// clippy and runs cargo test on it with pagedSDKTest, against a stub
// server that pages as the runtimes do (D60), its cursors and pages held
// to page_parity.json, and sorts listItems (D60, amended), so a pager is
// seen keeping its sort. A typed filter (D106) is seen written in the
// bracket form, each kind and operator, ne and notIn among them (D112),
// beside a sort and with every page
// either _all asks for, refused before the request for what the route
// would refuse, and its writer sending the pairs of filter_parity.json's
// queries. The crate is written with its tool dispatch
// (outputs.sdk.rust.mcpDispatch), whose call of a list's tool sends the
// tool's filter argument, groups included, as the typed method sends the
// same filter, and answers the method's own refusal of one the route would
// refuse (#1009). CARGO_TARGET_DIR is honored when set.
func TestPagedSDKCrateBuildsAndRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargoPath, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust SDK build")
	}
	paths := testpaths.Local(t)
	schema, apiOutput := loadPagedAPI(t, addShelfTagsOperation, addBinsOperation, addSortedItemsOperation)

	root := t.TempDir()
	typesDir := filepath.Join(root, "types", "rust", pagedService)
	sdkDir := filepath.Join(root, "sdk", "rust", pagedService)
	typesOutput, err := rustgen.Generate(schema, rustgen.Options{SchemaName: pagedService, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("rustgen.Generate: %v", err)
	}
	if err := rustgen.WriteTypes(typesOutput, typesDir); err != nil {
		t.Fatalf("rustgen.WriteTypes: %v", err)
	}
	sdkOutput := writeDispatchSDK(t, pagedService, apiOutput, sdkDir, typesDir, true)
	if sdkOutput.TypesCrate != typesOutput.CrateName {
		t.Fatalf("SDK types crate %q, types crate %q", sdkOutput.TypesCrate, typesOutput.CrateName)
	}
	vectors, err := filepath.Abs(pageVectors)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(vectors); err != nil {
		t.Fatal(err)
	}
	filters, err := filepath.Abs(filterVectors)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filters); err != nil {
		t.Fatal(err)
	}

	appendToFile(t, filepath.Join(sdkDir, "Cargo.toml"), `
[dev-dependencies]
base64 = "0.22"
tokio = { version = "1", features = ["macros", "rt"] }

`+testpaths.RustPatch(paths, naming.Default()))
	crate := strings.ReplaceAll(sdkOutput.CrateName, "-", "_")
	test := strings.NewReplacer(
		"SDK_CRATE", crate,
		"VECTORS_PATH", filepath.ToSlash(vectors),
		"FILTERS_PATH", filepath.ToSlash(filters),
	).Replace(pagedSDKTest)
	writeFile(t, filepath.Join(sdkDir, "tests", "paged.rs"), test)

	cargoClippyAndTest(t, cargoPath, sdkDir)
}

// pagedSDKTest is tests/paged.rs of the generated SDK crate, with SDK_CRATE
// replaced by the crate's module name, VECTORS_PATH by the path of
// page_parity.json and FILTERS_PATH by the path of filter_parity.json.
const pagedSDKTest = `use std::io::{BufRead, BufReader, Write};
use std::net::TcpListener;
use std::sync::{Arc, Mutex};
use std::thread;

use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use base64::Engine;
use serde_json::{json, Value};
use SDK_CRATE::errors::SDKError;
use SDK_CRATE::namespaces::catalog::{
    ListAllItemsQueryParams, ListAllItemsSort, ListAllItemsSortTerm, ListBinsFilter, ListBinsQueryParams,
    ListItemsQueryParams, ListItemsSort, ListItemsSortTerm, ListPartsFilter, ListPartsQueryParams,
    ListPartsSortTerm, ListShelfTagsQueryParams, ListTagsQueryParams,
};
use SDK_CRATE::tool_dispatch::{dispatch_tool, ToolAnswer, ToolDispatchError};
use SDK_CRATE::types;
use SDK_CRATE::{ClientConfig, Equals, FixturePagedApiSdk, Ordered, Page, Pager, Text};

const VECTORS: &str = "VECTORS_PATH";
const FILTER_VECTORS: &str = "FILTERS_PATH";
/// The base64url of text that is not JSON: a cursor the route reads and
/// the operation refuses.
const NOT_JSON: &str = "bm90IGpzb24";
const NAMES: [&str; 5] = ["Item 0", "Item 1", "Item 2", "Item 3", "Item 4"];
const TAGS: [&str; 3] = ["blue", "green", "red"];
const PART_NAMES: [&str; 3] = ["Part 0", "Part 1", "Part 2"];
const PART_KINDS: [&str; 3] = ["bolt", "nut", "washer"];
const BINS: [&str; 3] = ["bin-0", "bin-1", "bin-2"];

/// A cursor as the runtimes write one: the unpadded base64url of the key's
/// compact JSON.
fn encode_cursor(key: &Value) -> String {
    URL_SAFE_NO_PAD.encode(serde_json::to_string(key).unwrap())
}

fn decode_cursor(cursor: &str) -> Option<Value> {
    serde_json::from_slice(&URL_SAFE_NO_PAD.decode(cursor).ok()?).ok()
}

/// Page::from_rows: limit of up to limit + 1 rows, next the key of the
/// last one kept when there were more.
fn from_rows(rows: &[Value], limit: usize, key: impl Fn(&Value) -> Value) -> Value {
    let items = &rows[..rows.len().min(limit)];
    let next = match items.last() {
        Some(last) if rows.len() > limit => json!(encode_cursor(&key(last))),
        _ => Value::Null,
    };
    json!({"items": items, "next": next})
}

fn vectors() -> Value {
    serde_json::from_str(&std::fs::read_to_string(VECTORS).unwrap()).unwrap()
}

fn item(n: usize) -> Value {
    json!({
        "id": format!("0b9a4e1c-6f2d-4c1a-9b7e-2d5f8a3c1e4{n}"),
        "name": NAMES[n],
        "sku": format!("item-{n}"),
        "inStock": n.is_multiple_of(2),
    })
}

fn key_of(item: &Value) -> Value {
    json!({"id": item["id"]})
}

/// A part: a field of every kind a filter compares, the last two null on
/// some.
fn part(n: usize) -> Value {
    json!({
        "id": format!("1c2d3e4f-5a6b-4c7d-8e9f-0a1b2c3d4e5{n}"),
        "name": PART_NAMES[n],
        "kind": PART_KINDS[n],
        "quantity": n + 1,
        "weight": n as f64 + 0.5,
        "price": format!("{n}.25"),
        "discontinued": n == 2,
        "madeAt": format!("2026-01-0{}T00:00:00Z", n + 1),
        "retiredOn": if n == 2 { json!("2026-06-30") } else { Value::Null },
        "supplierId": if n == 0 { Value::Null } else { json!(supplier_id(n)) },
    })
}

fn supplier_id(n: usize) -> String {
    format!("9f8e7d6c-5b4a-4c3d-8e2f-1a0b9c8d7e6{n}")
}

/// A value of a schema type, read from its JSON as a response's is.
fn typed<T: serde::de::DeserializeOwned>(value: Value) -> T {
    serde_json::from_value(value).unwrap()
}

fn int(n: i64) -> types::GenericInt64 {
    typed(json!(n))
}

/// A UUID as the SDK sends one in a query: the text its type writes.
fn uuid_text(value: &Value) -> String {
    typed::<types::IdentityUUID>(value.clone()).to_string()
}

type Requests = Arc<Mutex<Vec<(String, Vec<(String, String)>)>>>;

/// The stub: what it was asked, and the next it answers instead of its
/// own when set.
struct Stub {
    requests: Requests,
    next_override: Arc<Mutex<Option<String>>>,
}

impl Stub {
    fn take(&self) -> Vec<(String, Vec<(String, String)>)> {
        std::mem::take(&mut *self.requests.lock().unwrap())
    }

    fn count(&self) -> usize {
        self.requests.lock().unwrap().len()
    }
}

/// Pages /api/items five items, by the cursor of the last item's id, in the
/// order its sort asks (ascending by name or sku, which agree, or
/// descending after a -), /api/shelves/{shelf}/tags two tags of the
/// prefix, by the cursor of the
/// last tag, and /api/tags three tags, answering the cursor it was sent
/// after the first page. A cursor it cannot read is the operation's 400.
/// /api/parts pages three parts as /api/items pages its items, and
/// /api/bins answers three bins by limit and offset; both keep every row,
/// whatever the filter: a test reads what the stub was asked.
fn serve() -> (String, Stub) {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let base_url = format!("http://{}", listener.local_addr().unwrap());
    let stub = Stub {
        requests: Arc::new(Mutex::new(Vec::new())),
        next_override: Arc::new(Mutex::new(None)),
    };
    let (requests, next_override) = (stub.requests.clone(), stub.next_override.clone());
    let refused = vectors()["refused"]
        .as_array()
        .unwrap()
        .iter()
        .find(|vector| vector["cursor"] == NOT_JSON)
        .unwrap()["problem"]
        .clone();
    thread::spawn(move || {
        let items: Vec<Value> = (0..NAMES.len()).map(item).collect();
        let parts: Vec<Value> = (0..PART_NAMES.len()).map(part).collect();
        for stream in listener.incoming() {
            let mut stream = stream.unwrap();
            let mut reader = BufReader::new(stream.try_clone().unwrap());
            let mut request_line = String::new();
            reader.read_line(&mut request_line).unwrap();
            loop {
                let mut header = String::new();
                reader.read_line(&mut header).unwrap();
                if header.trim_end().is_empty() {
                    break;
                }
            }
            let target = request_line.split_whitespace().nth(1).unwrap_or_default().to_string();
            let url = reqwest::Url::parse(&format!("http://sdk.test{}", target)).unwrap();
            let query: Vec<(String, String)> = url.query_pairs().into_owned().collect();
            requests.lock().unwrap().push((url.path().to_string(), query.clone()));
            let param = |name: &str| query.iter().find(|(key, _)| key == name).map(|(_, value)| value.clone());
            let cursor = param("cursor");
            let (status, payload) = if url.path() == "/api/items" {
                let mut items = items.clone();
                if param("sort").is_some_and(|sort| sort.starts_with('-')) {
                    items.reverse();
                }
                let limit: usize = param("limit").map_or(2, |limit| limit.parse().unwrap());
                let start = match &cursor {
                    None => Some(0),
                    Some(cursor) => decode_cursor(cursor)
                        .and_then(|key| items.iter().position(|item| key_of(item) == key))
                        .map(|index| index + 1),
                };
                match start {
                    None => {
                        let mut problem = refused.clone();
                        problem["type"] = json!("about:blank");
                        problem["title"] = json!("Bad Request");
                        ("400 Bad Request", problem)
                    }
                    Some(start) => {
                        let end = items.len().min(start + limit + 1);
                        let mut page = from_rows(&items[start..end], limit, key_of);
                        if let Some(next) = next_override.lock().unwrap().clone() {
                            page["next"] = json!(next);
                        }
                        ("200 OK", json!({"data": page, "meta": {"requestId": "req-1"}}))
                    }
                }
            } else if url.path() == "/api/items/all" {
                let mut items = items.clone();
                if param("sort").is_some_and(|sort| sort.starts_with('-')) {
                    items.reverse();
                }
                ("200 OK", json!({"data": items, "meta": {"requestId": "req-1"}}))
            } else if url.path() == "/api/parts" {
                let mut parts = parts.clone();
                if param("sort").is_some_and(|sort| sort.starts_with('-')) {
                    parts.reverse();
                }
                let limit: usize = param("limit").map_or(2, |limit| limit.parse().unwrap());
                let start = cursor
                    .and_then(|cursor| decode_cursor(&cursor))
                    .and_then(|key| parts.iter().position(|part| key_of(part) == key))
                    .map_or(0, |index| index + 1);
                let end = parts.len().min(start + limit + 1);
                let page = from_rows(&parts[start..end], limit, key_of);
                ("200 OK", json!({"data": page, "meta": {"requestId": "req-1"}}))
            } else if url.path() == "/api/bins" {
                let limit: usize = param("limit").unwrap().parse().unwrap();
                let offset: usize = param("offset").unwrap().parse().unwrap();
                let bins: Vec<&str> = BINS.iter().copied().skip(offset).take(limit).collect();
                ("200 OK", json!({"data": bins, "meta": {"requestId": "req-1"}}))
            } else if url.path().starts_with("/api/shelves/") {
                let prefix = param("prefix").unwrap();
                let tags: Vec<Value> = (1..=2).map(|n| json!(format!("{prefix}-{n}"))).collect();
                let limit: usize = param("limit").map_or(2, |limit| limit.parse().unwrap());
                let start = cursor
                    .and_then(|cursor| decode_cursor(&cursor))
                    .and_then(|key| tags.iter().position(|tag| *tag == key))
                    .map_or(0, |index| index + 1);
                let page = from_rows(&tags[start..], limit, |tag| tag.clone());
                ("200 OK", json!({"data": page, "meta": {"requestId": "req-1"}}))
            } else {
                assert_eq!(url.path(), "/api/tags");
                let page = match &cursor {
                    None => json!({"items": TAGS[..2], "next": "MQ"}),
                    Some(cursor) => json!({"items": TAGS[2..], "next": cursor}),
                };
                ("200 OK", json!({"data": page, "meta": {"requestId": "req-1"}}))
            };
            let body = payload.to_string();
            write!(
                stream,
                "HTTP/1.1 {}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                status,
                body.len(),
                body
            )
            .unwrap();
        }
    });
    (base_url, stub)
}

fn sdk(base_url: String) -> FixturePagedApiSdk {
    FixturePagedApiSdk::new(ClientConfig::with_base_url(base_url, None, None)).unwrap()
}

fn names(items: &[types::ItemView]) -> Vec<String> {
    items.iter().map(|item| item.name.clone()).collect()
}

fn part_names(parts: &[types::PartView]) -> Vec<String> {
    parts.iter().map(|part| part.name.clone()).collect()
}

fn pairs(items: &[(&str, &str)]) -> Vec<(String, String)> {
    items.iter().map(|(key, value)| (key.to_string(), value.to_string())).collect()
}

fn cursor_after(n: usize) -> String {
    encode_cursor(&key_of(&item(n)))
}

/// Collects what a pager yields: its items until an error or the end, and
/// the error.
async fn drain<T>(pager: &mut Pager<'_, T>) -> (Vec<T>, Option<SDKError>) {
    let mut items = Vec::new();
    while let Some(next) = pager.next().await {
        match next {
            Ok(item) => items.push(item),
            Err(err) => {
                assert!(pager.next().await.is_none(), "a pager yields nothing after an error");
                return (items, Some(err));
            }
        }
    }
    (items, None)
}

fn is_send<T: Send>(_: &T) {}

#[test]
fn the_stub_pages_as_the_runtimes_do() {
    let vectors = vectors();
    for vector in vectors["cursors"].as_array().unwrap() {
        let key: Value = serde_json::from_str(vector["keyJSON"].as_str().unwrap()).unwrap();
        assert_eq!(encode_cursor(&key), vector["cursor"].as_str().unwrap(), "{}", vector["name"]);
        assert_eq!(decode_cursor(vector["cursor"].as_str().unwrap()), Some(key), "{}", vector["name"]);
    }
    for vector in vectors["fromRows"].as_array().unwrap() {
        let rows = vector["rows"].as_array().unwrap();
        let limit = vector["limit"].as_u64().unwrap() as usize;
        assert_eq!(from_rows(rows, limit, |row| row.clone()), vector["page"], "{}", vector["name"]);
    }
}

#[tokio::test]
async fn a_page_its_next_and_the_last() {
    let (base_url, stub) = serve();
    let sdk = sdk(base_url);

    // The first page: no cursor or limit sent, the route's default of 2.
    let first: Page<types::ItemView> = sdk.catalog.list_items(None, None).await.unwrap();
    assert_eq!(stub.take(), vec![("/api/items".to_string(), vec![])]);
    assert_eq!(names(&first.items), NAMES[..2]);
    assert_eq!(first.next, Some(cursor_after(1)));

    // The next is asked with the last page's next, beside the same filters.
    let query = ListItemsQueryParams {
        in_stock: Some(true),
        cursor: first.next.clone(),
        limit: Some(2),
        ..Default::default()
    };
    let second = sdk.catalog.list_items(Some(&query), None).await.unwrap();
    assert_eq!(
        stub.take(),
        vec![(
            "/api/items".to_string(),
            pairs(&[("inStock", "true"), ("cursor", &cursor_after(1)), ("limit", "2")])
        )]
    );
    assert_eq!(names(&second.items), NAMES[2..4]);

    // The last page's next is null.
    let query = ListItemsQueryParams {
        cursor: second.next.clone(),
        limit: Some(5),
        ..Default::default()
    };
    let last = sdk.catalog.list_items(Some(&query), None).await.unwrap();
    assert_eq!(names(&last.items), NAMES[4..]);
    assert_eq!(last.next, None);

    let tags = sdk.catalog.list_tags(None, None).await.unwrap();
    assert_eq!(tags, Page { items: vec!["blue".to_string(), "green".to_string()], next: Some("MQ".to_string()) });
}

#[tokio::test]
async fn the_pager_asks_for_each_page_when_its_items_are_reached() {
    let (base_url, stub) = serve();
    let sdk = sdk(base_url);
    let query = ListItemsQueryParams {
        in_stock: Some(false),
        limit: Some(2),
        ..Default::default()
    };
    let mut pager = sdk.catalog.list_items_all(Some(&query), None);
    is_send(&pager);
    assert_eq!(stub.count(), 0, "a pager asks nothing until it is iterated");
    let mut taken = Vec::new();
    for asked in [1, 1, 2] {
        taken.push(pager.next().await.unwrap().unwrap());
        assert_eq!(stub.count(), asked);
    }
    let (rest, err) = drain(&mut pager).await;
    assert!(err.is_none(), "{:?}", err);
    taken.extend(rest);
    assert_eq!(names(&taken), NAMES);
    assert!(pager.next().await.is_none());
    let asked: Vec<_> = stub.take().into_iter().map(|(_, query)| query).collect();
    assert_eq!(
        asked,
        vec![
            pairs(&[("inStock", "false"), ("limit", "2")]),
            pairs(&[("inStock", "false"), ("cursor", &cursor_after(1)), ("limit", "2")]),
            pairs(&[("inStock", "false"), ("cursor", &cursor_after(3)), ("limit", "2")]),
        ]
    );

    // It starts from the cursor it is given, and needs no query.
    let query = ListItemsQueryParams {
        cursor: Some(cursor_after(3)),
        ..Default::default()
    };
    let (items, err) = drain(&mut sdk.catalog.list_items_all(Some(&query), None)).await;
    assert!(err.is_none(), "{:?}", err);
    assert_eq!(names(&items), NAMES[4..]);
    let (items, _) = drain(&mut sdk.catalog.list_items_all(None, None)).await;
    assert_eq!(names(&items), NAMES);
}

#[tokio::test]
async fn a_pager_keeps_its_sort() {
    let (base_url, stub) = serve();
    let sdk = sdk(base_url);
    let query = ListItemsQueryParams {
        sort: Some(ListItemsSortTerm::NameDesc.into()),
        limit: Some(2),
        ..Default::default()
    };
    let (items, err) = drain(&mut sdk.catalog.list_items_all(Some(&query), None)).await;
    assert!(err.is_none(), "{:?}", err);
    let mut reversed = NAMES.to_vec();
    reversed.reverse();
    assert_eq!(names(&items), reversed);
    let asked: Vec<_> = stub.take().into_iter().map(|(_, query)| query).collect();
    assert_eq!(
        asked,
        vec![
            pairs(&[("sort", "-name"), ("limit", "2")]),
            pairs(&[("sort", "-name"), ("cursor", &cursor_after(3)), ("limit", "2")]),
            pairs(&[("sort", "-name"), ("cursor", &cursor_after(1)), ("limit", "2")]),
        ]
    );

    // Multi-field sort serializes as comma-separated wire tokens and an empty
    // sort is omitted from the query string.
    let multi = ListItemsQueryParams {
        sort: Some(ListItemsSort::many([ListItemsSortTerm::NameDesc, ListItemsSortTerm::SkuAsc])),
        limit: Some(2),
        ..Default::default()
    };
    let page = sdk.catalog.list_items(Some(&multi), None).await.unwrap();
    assert_eq!(names(&page.items), reversed[..2]);
    assert_eq!(stub.take(), vec![("/api/items".to_string(), pairs(&[("sort", "-name,sku"), ("limit", "2")]))]);

    let empty_sort = ListItemsQueryParams {
        sort: Some(ListItemsSort::default()),
        ..Default::default()
    };
    sdk.catalog.list_items(Some(&empty_sort), None).await.unwrap();
    assert_eq!(stub.take(), vec![("/api/items".to_string(), vec![])]);

    // Parse and serde round-trip match wire format and reject unknown/duplicate fields.
    let parsed: ListItemsSort = "-name,sku".parse().unwrap();
    assert_eq!(parsed.terms(), &[ListItemsSortTerm::NameDesc, ListItemsSortTerm::SkuAsc]);
    assert_eq!(serde_json::to_string(&parsed).unwrap(), "\"-name,sku\"");
    assert_eq!(serde_json::from_str::<ListItemsSort>("\"-name,sku\"").unwrap(), parsed);
    assert!(ListItemsSort::parse("").is_err());
    assert!(ListItemsSort::parse("unknown").is_err());
    assert!(ListItemsSort::parse("name,-name").is_err());

    // Unpaged sorted list sends typed single and multi-field sorts without pagination.
    let unpaged_query = ListAllItemsQueryParams {
        sort: Some(ListAllItemsSort::from([ListAllItemsSortTerm::SkuDesc, ListAllItemsSortTerm::NameAsc])),
    };
    let unpaged = sdk.catalog.list_all_items(Some(&unpaged_query), None).await.unwrap();
    assert_eq!(names(&unpaged), reversed);
    assert_eq!(stub.take(), vec![("/api/items/all".to_string(), pairs(&[("sort", "-sku,name")]))]);
}

#[tokio::test]
async fn an_error_ends_the_pager_where_it_is_reached() {
    let (base_url, stub) = serve();
    let sdk = sdk(base_url);
    *stub.next_override.lock().unwrap() = Some(NOT_JSON.to_string());
    let (items, err) = drain(&mut sdk.catalog.list_items_all(None, None)).await;
    assert_eq!(names(&items), NAMES[..2]);
    match err {
        Some(SDKError::Api { status_code, message, code, .. }) => {
            assert_eq!(status_code, 400);
            assert_eq!(message, "cursor is not one this operation returned");
            assert_eq!(code.as_deref(), Some("bad_request"));
        }
        other => panic!("expected the refused cursor's 400, got {:?}", other),
    }
    assert_eq!(stub.count(), 2);
}

#[tokio::test]
async fn a_repeated_cursor_ends_the_pager_after_its_page() {
    let (base_url, _stub) = serve();
    let sdk = sdk(base_url);
    let (tags, err) = drain(&mut sdk.catalog.list_tags_all(Some(&ListTagsQueryParams::default()), None)).await;
    assert_eq!(tags, TAGS);
    match err {
        Some(SDKError::Contract(message)) => assert_eq!(message, "list_tags returned the cursor it was sent"),
        other => panic!("expected a contract error, got {:?}", other),
    }
}

#[tokio::test]
async fn a_pager_at_a_path_value_beside_a_required_query() {
    let (base_url, stub) = serve();
    let sdk = sdk(base_url);
    let query = ListShelfTagsQueryParams {
        prefix: "new".to_string(),
        cursor: None,
        limit: Some(1),
    };
    let (tags, err) = drain(&mut sdk.catalog.list_shelf_tags_all(3.0, Some(&query), None)).await;
    assert!(err.is_none(), "{:?}", err);
    assert_eq!(tags, ["new-1", "new-2"]);
    assert_eq!(
        stub.take(),
        vec![
            ("/api/shelves/3/tags".to_string(), pairs(&[("prefix", "new"), ("limit", "1")])),
            (
                "/api/shelves/3/tags".to_string(),
                pairs(&[("prefix", "new"), ("cursor", &encode_cursor(&json!("new-1"))), ("limit", "1")])
            ),
        ]
    );

    // Without its required query, the pager yields the method's refusal.
    let (tags, err) = drain(&mut sdk.catalog.list_shelf_tags_all(3.0, None, None)).await;
    assert!(tags.is_empty());
    assert!(matches!(err, Some(SDKError::Config(message)) if message == "query parameters are required"));
    assert_eq!(stub.count(), 0);
}

#[tokio::test]
async fn an_empty_cursor_is_the_first_page() {
    let (base_url, stub) = serve();
    let sdk = sdk(base_url);
    let query = ListItemsQueryParams {
        cursor: Some(String::new()),
        ..Default::default()
    };
    let first = sdk.catalog.list_items(Some(&query), None).await.unwrap();
    assert_eq!(names(&first.items), NAMES[..2]);
    assert_eq!(stub.take(), vec![("/api/items".to_string(), vec![])]);
    let (items, err) = drain(&mut sdk.catalog.list_items_all(Some(&query), None)).await;
    assert!(err.is_none(), "{:?}", err);
    assert_eq!(names(&items), NAMES);
}

#[tokio::test]
async fn a_cursor_or_limit_the_route_refuses_fails_before_the_request() {
    let (base_url, stub) = serve();
    let sdk = sdk(base_url);
    for (cursor, limit, message) in [
        (None, Some(0), "limit must be at least 1"),
        (None, Some(6), "limit must be at most 5"),
        (Some("e30="), None, "cursor has an invalid format"),
    ] {
        let query = ListItemsQueryParams {
            cursor: cursor.map(str::to_string),
            limit,
            ..Default::default()
        };
        match sdk.catalog.list_items(Some(&query), None).await {
            Err(SDKError::Config(got)) => assert_eq!(got, message),
            other => panic!("expected {:?}, got {:?}", message, other),
        }
        let (items, err) = drain(&mut sdk.catalog.list_items_all(Some(&query), None)).await;
        assert!(items.is_empty());
        assert!(matches!(err, Some(SDKError::Config(got)) if got == message));
    }
    let too_long = ListTagsQueryParams {
        cursor: Some("A".repeat(1025)),
        limit: None,
    };
    match sdk.catalog.list_tags(Some(&too_long), None).await {
        Err(SDKError::Config(got)) => assert_eq!(got, "cursor must be at most 1024 characters"),
        other => panic!("expected the cursor's length, got {:?}", other),
    }
    assert_eq!(stub.count(), 0, "a refused query must send no request");
}

/// A filter on a field of every kind, with every operator among them.
fn every_kind() -> ListPartsFilter {
    ListPartsFilter {
        id: Some(Equals {
            one_of: (0..2).map(|n| typed(part(n)["id"].clone())).collect(),
            ..Default::default()
        }),
        name: Some(Text {
            eq: Some("Part 1".to_string()),
            ne: Some("Part 3, spare".to_string()),
            one_of: vec!["Part 1".to_string(), "Part 2".to_string()],
            not_in: vec!["Part 4".to_string(), "Part 5".to_string()],
            contains: Some("art 1".to_string()),
            is_null: None,
        }),
        kind: Some(Equals {
            eq: Some(typed(json!("bolt"))),
            ne: Some(typed(json!("nut"))),
            not_in: vec![typed(json!("nut")), typed(json!("washer"))],
            ..Default::default()
        }),
        quantity: Some(Ordered {
            eq: Some(int(2)),
            ne: Some(int(7)),
            one_of: vec![int(1), int(2), int(3)],
            not_in: vec![int(5), int(6)],
            gt: Some(int(0)),
            gte: Some(int(1)),
            lt: Some(int(9)),
            lte: Some(int(8)),
            is_null: None,
        }),
        weight: Some(Ordered {
            gte: Some(0.5),
            lt: Some(2.5),
            ..Default::default()
        }),
        price: Some(Ordered {
            not_in: vec![typed(json!("1.25")), typed(json!("1.75"))],
            gt: Some(typed(json!("0.25"))),
            lte: Some(typed(json!("2.25"))),
            ..Default::default()
        }),
        discontinued: Some(Equals {
            eq: Some(false),
            ne: Some(true),
            one_of: vec![true, false],
            ..Default::default()
        }),
        made_at: Some(Ordered {
            gte: Some(typed(json!("2026-01-01T00:00:00Z"))),
            lt: Some(typed(json!("2026-02-01T00:00:00Z"))),
            ..Default::default()
        }),
        retired_on: Some(Ordered {
            eq: Some(typed(json!("2026-06-30"))),
            ne: Some(typed(json!("2026-09-30"))),
            is_null: Some(false),
            ..Default::default()
        }),
        supplier_id: Some(Equals {
            eq: Some(typed(json!(supplier_id(1)))),
            not_in: vec![typed(json!(supplier_id(2)))],
            is_null: Some(true),
            ..Default::default()
        }),
        or: Vec::new(),
    }
}

#[tokio::test]
async fn a_filter_is_written_in_the_bracket_form() {
    let (base_url, stub) = serve();
    let sdk = sdk(base_url);

    // Each operator set is a pair, in the fields' order and then the
    // operators', between the sort and the page: an equality is
    // filter[field]=value, one_of the wire's in and not_in its notIn,
    // their values joined by commas, and is_null the wire's isNull. A ne
    // is one value, its comma and all. A value is the text a query
    // parameter of its type is sent as.
    let query = ListPartsQueryParams {
        sort: Some(ListPartsSortTerm::QuantityAsc.into()),
        filter: Some(every_kind()),
        limit: Some(5),
        ..Default::default()
    };
    let page = sdk.catalog.list_parts(Some(&query), None).await.unwrap();
    assert_eq!(part_names(&page.items), PART_NAMES);
    assert_eq!(page.next, None);
    let ids = format!("{},{}", uuid_text(&part(0)["id"]), uuid_text(&part(1)["id"]));
    assert_eq!(
        stub.take(),
        vec![(
            "/api/parts".to_string(),
            pairs(&[
                ("sort", "quantity"),
                ("filter[id][in]", &ids),
                ("filter[name]", "Part 1"),
                ("filter[name][ne]", "Part 3, spare"),
                ("filter[name][in]", "Part 1,Part 2"),
                ("filter[name][notIn]", "Part 4,Part 5"),
                ("filter[name][contains]", "art 1"),
                ("filter[kind]", "bolt"),
                ("filter[kind][ne]", "nut"),
                ("filter[kind][notIn]", "nut,washer"),
                ("filter[quantity]", "2"),
                ("filter[quantity][ne]", "7"),
                ("filter[quantity][in]", "1,2,3"),
                ("filter[quantity][notIn]", "5,6"),
                ("filter[quantity][gt]", "0"),
                ("filter[quantity][gte]", "1"),
                ("filter[quantity][lt]", "9"),
                ("filter[quantity][lte]", "8"),
                ("filter[weight][gte]", "0.5"),
                ("filter[weight][lt]", "2.5"),
                ("filter[price][notIn]", "1.25,1.75"),
                ("filter[price][gt]", "0.25"),
                ("filter[price][lte]", "2.25"),
                ("filter[discontinued]", "false"),
                ("filter[discontinued][ne]", "true"),
                ("filter[discontinued][in]", "true,false"),
                ("filter[madeAt][gte]", "2026-01-01T00:00:00Z"),
                ("filter[madeAt][lt]", "2026-02-01T00:00:00Z"),
                ("filter[retiredOn]", "2026-06-30"),
                ("filter[retiredOn][ne]", "2026-09-30"),
                ("filter[retiredOn][isNull]", "false"),
                ("filter[supplierId]", &uuid_text(&json!(supplier_id(1)))),
                ("filter[supplierId][notIn]", &uuid_text(&json!(supplier_id(2)))),
                ("filter[supplierId][isNull]", "true"),
                ("limit", "5"),
            ])
        )]
    );

    // A filter of no member, and a member of no operator, send nothing.
    for filter in [
        ListPartsFilter::default(),
        ListPartsFilter {
            name: Some(Text::default()),
            quantity: Some(Ordered::default()),
            kind: Some(Equals::default()),
            ..Default::default()
        },
    ] {
        let query = ListPartsQueryParams {
            filter: Some(filter),
            ..Default::default()
        };
        sdk.catalog.list_parts(Some(&query), None).await.unwrap();
        assert_eq!(stub.take(), vec![("/api/parts".to_string(), vec![])]);
    }
}

#[tokio::test]
async fn a_pager_keeps_its_filter_beside_its_sort() {
    let (base_url, stub) = serve();
    let sdk = sdk(base_url);
    let query = ListPartsQueryParams {
        sort: Some(ListPartsSortTerm::QuantityDesc.into()),
        filter: Some(ListPartsFilter {
            kind: Some(Equals {
                one_of: PART_KINDS.into_iter().map(|kind| typed(json!(kind))).collect(),
                ..Default::default()
            }),
            quantity: Some(Ordered {
                gte: Some(int(1)),
                ..Default::default()
            }),
            retired_on: Some(Ordered {
                is_null: Some(true),
                ..Default::default()
            }),
            ..Default::default()
        }),
        limit: Some(2),
        ..Default::default()
    };
    let mut pager = sdk.catalog.list_parts_all(Some(&query), None);
    is_send(&pager);
    let (parts, err) = drain(&mut pager).await;
    assert!(err.is_none(), "{:?}", err);
    assert_eq!(part_names(&parts), ["Part 2", "Part 1", "Part 0"]);
    let filter = [
        ("sort", "-quantity"),
        ("filter[kind][in]", "bolt,nut,washer"),
        ("filter[quantity][gte]", "1"),
        ("filter[retiredOn][isNull]", "true"),
    ];
    let cursor = encode_cursor(&key_of(&part(1)));
    let asked: Vec<_> = stub.take().into_iter().map(|(_, query)| query).collect();
    assert_eq!(
        asked,
        vec![
            pairs(&[filter.as_slice(), &[("limit", "2")]].concat()),
            pairs(&[filter.as_slice(), &[("cursor", &cursor), ("limit", "2")]].concat()),
        ]
    );
}

#[tokio::test]
async fn an_offset_all_keeps_its_filter() {
    let (base_url, stub) = serve();
    let sdk = sdk(base_url);
    // The query struct of a filtered list has a default, so the filter is
    // set alone.
    let query = ListBinsQueryParams {
        filter: Some(ListBinsFilter {
            label: Some(Text {
                contains: Some("bin".to_string()),
                ..Default::default()
            }),
        }),
        ..Default::default()
    };
    let bins = sdk.catalog.list_bins_all(Some(&query), None).await.unwrap();
    assert_eq!(bins, BINS);
    let asked: Vec<_> = stub.take().into_iter().map(|(_, query)| query).collect();
    assert_eq!(
        asked,
        vec![
            pairs(&[("limit", "2"), ("offset", "0"), ("filter[label][contains]", "bin")]),
            pairs(&[("limit", "2"), ("offset", "2"), ("filter[label][contains]", "bin")]),
        ]
    );
    assert_eq!(sdk.catalog.list_bins_all(None, None).await.unwrap(), BINS);
}

#[tokio::test]
async fn a_filter_the_route_refuses_fails_before_the_request() {
    let (base_url, stub) = serve();
    let sdk = sdk(base_url);
    let text = |one_of: Vec<&str>, contains: Option<&str>| ListPartsFilter {
        name: Some(Text {
            one_of: one_of.into_iter().map(str::to_string).collect(),
            contains: contains.map(str::to_string),
            ..Default::default()
        }),
        ..Default::default()
    };
    let without = |not_in: Vec<&str>| ListPartsFilter {
        name: Some(Text {
            not_in: not_in.into_iter().map(str::to_string).collect(),
            ..Default::default()
        }),
        ..Default::default()
    };
    for (filter, message) in [
        (
            ListPartsFilter {
                id: Some(Equals {
                    is_null: Some(true),
                    ..Default::default()
                }),
                ..Default::default()
            },
            "filter[id] takes no operator isNull",
        ),
        (
            ListPartsFilter {
                quantity: Some(Ordered {
                    one_of: (0..101).map(int).collect(),
                    ..Default::default()
                }),
                ..Default::default()
            },
            "filter[quantity][in] must hold at most 100 values",
        ),
        (
            text(vec!["a", "b,c"], None),
            "filter[name][in][1] must not contain a comma or surrounding space",
        ),
        (
            text(vec![" a"], None),
            "filter[name][in][0] must not contain a comma or surrounding space",
        ),
        (text(vec![""], None), "filter[name][in][0] is required"),
        // A not_in is held as a one_of is (D112).
        (
            ListPartsFilter {
                quantity: Some(Ordered {
                    not_in: (0..101).map(int).collect(),
                    ..Default::default()
                }),
                ..Default::default()
            },
            "filter[quantity][notIn] must hold at most 100 values",
        ),
        (
            without(vec!["a", "b,c"]),
            "filter[name][notIn][1] must not contain a comma or surrounding space",
        ),
        (
            without(vec!["a", "b", "c "]),
            "filter[name][notIn][2] must not contain a comma or surrounding space",
        ),
        (without(vec!["  "]), "filter[name][notIn][0] is required"),
        (text(vec![], Some("")), "filter[name][contains] needs text"),
        // Groups (#816).
        (
            ListPartsFilter {
                or: vec![text(vec!["a"], None); 6],
                ..Default::default()
            },
            "filter[or] must hold at most 5 groups",
        ),
        (
            ListPartsFilter {
                or: vec![text(vec!["a"], None), ListPartsFilter::default()],
                ..Default::default()
            },
            "filter[or][1] must hold at least one filter",
        ),
        (
            ListPartsFilter {
                or: vec![ListPartsFilter {
                    or: vec![text(vec!["a"], None)],
                    ..text(vec!["b"], None)
                }],
                ..Default::default()
            },
            "filter[or][0] must hold no groups of its own",
        ),
        (
            ListPartsFilter {
                or: vec![without(vec!["a", "b,c"])],
                ..Default::default()
            },
            "filter[or][0][name][notIn][1] must not contain a comma or surrounding space",
        ),
    ] {
        let query = ListPartsQueryParams {
            filter: Some(filter),
            ..Default::default()
        };
        match sdk.catalog.list_parts(Some(&query), None).await {
            Err(SDKError::Config(got)) => assert_eq!(got, message),
            other => panic!("expected {:?}, got {:?}", message, other),
        }
        let (parts, err) = drain(&mut sdk.catalog.list_parts_all(Some(&query), None)).await;
        assert!(parts.is_empty());
        assert!(matches!(err, Some(SDKError::Config(got)) if got == message));
    }
    assert_eq!(stub.count(), 0, "a refused filter must send no request");

    // A not_in of 100 values is sent, and a ne has no such rule: it is one
    // value, whatever its text.
    let query = ListPartsQueryParams {
        filter: Some(ListPartsFilter {
            name: Some(Text {
                ne: Some(" a, b ".to_string()),
                ..Default::default()
            }),
            quantity: Some(Ordered {
                not_in: (0..100).map(int).collect(),
                ..Default::default()
            }),
            ..Default::default()
        }),
        ..Default::default()
    };
    sdk.catalog.list_parts(Some(&query), None).await.unwrap();
    let hundred = (0..100).map(|n| n.to_string()).collect::<Vec<_>>().join(",");
    assert_eq!(
        stub.take(),
        vec![(
            "/api/parts".to_string(),
            pairs(&[("filter[name][ne]", " a, b "), ("filter[quantity][notIn]", &hundred)])
        )]
    );

    // The groups (#816) are sent after the members outside them, each
    // under filter[or][n].
    let query = ListPartsQueryParams {
        filter: Some(ListPartsFilter {
            discontinued: Some(Equals {
                eq: Some(false),
                ..Default::default()
            }),
            or: vec![
                text(vec!["Part 0"], Some("art")),
                ListPartsFilter {
                    quantity: Some(Ordered {
                        gte: Some(int(2)),
                        ..Default::default()
                    }),
                    ..Default::default()
                },
            ],
            ..Default::default()
        }),
        ..Default::default()
    };
    sdk.catalog.list_parts(Some(&query), None).await.unwrap();
    assert_eq!(
        stub.take(),
        vec![(
            "/api/parts".to_string(),
            pairs(&[
                ("filter[discontinued]", "false"),
                ("filter[or][0][name][in]", "Part 0"),
                ("filter[or][0][name][contains]", "art"),
                ("filter[or][1][quantity][gte]", "2"),
            ])
        )]
    );

    // A request holds at most 50 filters, as the route's reader counts.
    assert!(SDK_CRATE::runtime::check_filter_count(50).is_ok());
    match SDK_CRATE::runtime::check_filter_count(51) {
        Err(SDKError::Config(got)) => assert_eq!(got, "filter must hold at most 50 filters"),
        other => panic!("expected 51 filters to be refused, got {:?}", other),
    }
}

/// Calls a tool by its name through the dispatch, with its arguments as
/// the tool's parameters describe them.
async fn call(sdk: &FixturePagedApiSdk, tool: &str, arguments: Value) -> Result<Value, ToolDispatchError> {
    let Value::Object(arguments) = arguments else {
        panic!("{arguments} is no object of arguments");
    };
    match dispatch_tool(sdk, tool, &arguments, None).await? {
        ToolAnswer::Json(answer) => Ok(answer),
        ToolAnswer::Binary(_) => panic!("{tool} answered a stream"),
    }
}

/// every_kind as a tool's filter argument holds it: a member per field,
/// an object of its operators, in and notIn each a list.
fn every_kind_argument() -> Value {
    json!({
        "id": {"in": [part(0)["id"], part(1)["id"]]},
        "name": {
            "eq": "Part 1",
            "ne": "Part 3, spare",
            "in": ["Part 1", "Part 2"],
            "notIn": ["Part 4", "Part 5"],
            "contains": "art 1"
        },
        "kind": {"eq": "bolt", "ne": "nut", "notIn": ["nut", "washer"]},
        "quantity": {"eq": 2, "ne": 7, "in": [1, 2, 3], "notIn": [5, 6], "gt": 0, "gte": 1, "lt": 9, "lte": 8},
        "weight": {"gte": 0.5, "lt": 2.5},
        "price": {"notIn": ["1.25", "1.75"], "gt": "0.25", "lte": "2.25"},
        "discontinued": {"eq": false, "ne": true, "in": [true, false]},
        "madeAt": {"gte": "2026-01-01T00:00:00Z", "lt": "2026-02-01T00:00:00Z"},
        "retiredOn": {"eq": "2026-06-30", "ne": "2026-09-30", "isNull": false},
        "supplierId": {"eq": supplier_id(1), "notIn": [supplier_id(2)], "isNull": true}
    })
}

#[tokio::test]
async fn a_tool_call_sends_its_filter_as_the_typed_method_does() {
    let (base_url, stub) = serve();
    let sdk = sdk(base_url);

    // A filter on a field of every kind, with every operator, is the
    // request the typed method sends for the same filter (#1009).
    let query = ListPartsQueryParams {
        sort: Some(ListPartsSortTerm::QuantityAsc.into()),
        filter: Some(every_kind()),
        limit: Some(5),
        ..Default::default()
    };
    sdk.catalog.list_parts(Some(&query), None).await.unwrap();
    let typed_request = stub.take();
    assert_eq!(typed_request[0].1.len(), 35, "{:?}", typed_request);
    let page = call(
        &sdk,
        "catalog.listParts",
        json!({"sort": "quantity", "filter": every_kind_argument(), "limit": 5}),
    )
    .await
    .unwrap();
    assert_eq!(stub.take(), typed_request);
    let named: Vec<&str> = page["items"].as_array().unwrap().iter().map(|part| part["name"].as_str().unwrap()).collect();
    assert_eq!(named, PART_NAMES);
    assert_eq!(page["next"], Value::Null);

    // A member that holds a value is equality, and an in of one value may
    // be the value alone, as the API's own MCP endpoint reads them.
    call(
        &sdk,
        "catalog.listParts",
        json!({"filter": {"kind": "bolt", "quantity": 2, "discontinued": false, "name": {"in": "Part 1"}}}),
    )
    .await
    .unwrap();
    assert_eq!(
        stub.take(),
        vec![(
            "/api/parts".to_string(),
            pairs(&[
                ("filter[name][in]", "Part 1"),
                ("filter[kind]", "bolt"),
                ("filter[quantity]", "2"),
                ("filter[discontinued]", "false"),
            ])
        )]
    );

    // No filter, a null one, one of no member and a member of no operator
    // send nothing, as the typed method's do.
    for arguments in [
        json!({}),
        json!({"filter": null}),
        json!({"filter": {}}),
        json!({"filter": {"name": {}, "or": []}}),
    ] {
        call(&sdk, "catalog.listParts", arguments).await.unwrap();
        assert_eq!(stub.take(), vec![("/api/parts".to_string(), vec![])]);
    }

    // A list by limit and offset sends its filter beside them.
    let bins = call(
        &sdk,
        "catalog.listBins",
        json!({"limit": 2, "offset": 1, "filter": {"label": {"contains": "bin"}}}),
    )
    .await
    .unwrap();
    assert_eq!(bins, json!(["bin-1", "bin-2"]));
    assert_eq!(
        stub.take(),
        vec![(
            "/api/bins".to_string(),
            pairs(&[("limit", "2"), ("offset", "1"), ("filter[label][contains]", "bin")])
        )]
    );
}

#[tokio::test]
async fn a_tool_call_sends_its_filters_groups() {
    let (base_url, stub) = serve();
    let sdk = sdk(base_url);

    // The groups (#816) are sent after the members outside them, each
    // under filter[or][n], as the typed method sends them.
    let filter = json!({
        "discontinued": false,
        "or": [
            {"name": {"in": ["Part 0"], "contains": "art"}},
            {"quantity": {"gte": 2}, "supplierId": {"isNull": true}}
        ]
    });
    call(&sdk, "catalog.listParts", json!({"filter": filter})).await.unwrap();
    assert_eq!(
        stub.take(),
        vec![(
            "/api/parts".to_string(),
            pairs(&[
                ("filter[discontinued]", "false"),
                ("filter[or][0][name][in]", "Part 0"),
                ("filter[or][0][name][contains]", "art"),
                ("filter[or][1][quantity][gte]", "2"),
                ("filter[or][1][supplierId][isNull]", "true"),
            ])
        )]
    );

    // Five groups are sent, each at its place.
    let five: Vec<Value> = (1..=5).map(|n| json!({"quantity": n})).collect();
    call(&sdk, "catalog.listParts", json!({"filter": {"or": five}})).await.unwrap();
    let asked = stub.take();
    let keys: Vec<&str> = asked[0].1.iter().map(|(key, _)| key.as_str()).collect();
    assert_eq!(
        keys,
        [
            "filter[or][0][quantity]",
            "filter[or][1][quantity]",
            "filter[or][2][quantity]",
            "filter[or][3][quantity]",
            "filter[or][4][quantity]"
        ]
    );
}

#[tokio::test]
async fn a_tool_call_with_a_filter_the_route_refuses_fails_as_the_typed_method_does() {
    let (base_url, stub) = serve();
    let sdk = sdk(base_url);
    let hundred_and_one: Vec<i64> = (0..101).collect();
    let group = json!({"name": {"in": ["a"]}});
    // Each is the typed method's own refusal, before the request: the
    // dispatch reads the argument into the typed filter and the method
    // checks it (#1009).
    for (filter, message) in [
        (json!({"id": {"isNull": true}}), "filter[id] takes no operator isNull"),
        (
            json!({"quantity": {"in": hundred_and_one}}),
            "filter[quantity][in] must hold at most 100 values",
        ),
        (
            json!({"name": {"in": ["a", "b,c"]}}),
            "filter[name][in][1] must not contain a comma or surrounding space",
        ),
        (
            json!({"name": {"in": " a"}}),
            "filter[name][in][0] must not contain a comma or surrounding space",
        ),
        (json!({"name": {"in": [""]}}), "filter[name][in][0] is required"),
        (
            json!({"quantity": {"notIn": hundred_and_one}}),
            "filter[quantity][notIn] must hold at most 100 values",
        ),
        (
            json!({"name": {"notIn": ["a", "b", "c "]}}),
            "filter[name][notIn][2] must not contain a comma or surrounding space",
        ),
        (json!({"name": {"notIn": ["  "]}}), "filter[name][notIn][0] is required"),
        (json!({"name": {"contains": ""}}), "filter[name][contains] needs text"),
        // Groups (#816).
        (
            json!({"or": [group, group, group, group, group, group]}),
            "filter[or] must hold at most 5 groups",
        ),
        (json!({"or": [group, {}]}), "filter[or][1] must hold at least one filter"),
        (
            json!({"or": [group, {"name": {}}]}),
            "filter[or][1] must hold at least one filter",
        ),
        (
            json!({"or": [{"name": {"in": ["b"]}, "or": [group]}]}),
            "filter[or][0] must hold no groups of its own",
        ),
        (
            json!({"or": [{"name": {"notIn": ["a", "b,c"]}}]}),
            "filter[or][0][name][notIn][1] must not contain a comma or surrounding space",
        ),
    ] {
        let err = call(&sdk, "catalog.listParts", json!({"filter": filter})).await.unwrap_err();
        match &err {
            ToolDispatchError::Sdk(SDKError::Config(got)) => assert_eq!(got, message, "{filter}"),
            other => panic!("{filter}: expected {message:?}, got {other:?}"),
        }
        assert_eq!(err.to_string(), SDKError::config(message).to_string());
    }
    assert_eq!(stub.count(), 0, "a refused filter must send no request");
}

#[tokio::test]
async fn a_tool_call_with_a_filter_no_typed_filter_holds_is_an_argument_error() {
    let (base_url, stub) = serve();
    let sdk = sdk(base_url);
    // What the argument holds that is no filter of the tool's parameters
    // is refused by its place in the argument, before any request. An
    // empty message stands for the one the value's type gives.
    for (filter, parameter, message) in [
        (json!("open"), "filter", "is an object with a member per field"),
        (json!(["open"]), "filter", "is an object with a member per field"),
        (json!({"color": "red"}), "filter.color", "is not a field this operation filters by"),
        (
            json!({"name": null}),
            "filter.name",
            "is a value, for equality, or an object of operators",
        ),
        (
            json!({"name": ["Part 0"]}),
            "filter.name",
            "is a value, for equality, or an object of operators",
        ),
        (json!({"name": {"gt": "Part 0"}}), "filter.name", "takes no operator gt"),
        (json!({"quantity": {"contains": "1"}}), "filter.quantity", "takes no operator contains"),
        (json!({"kind": {"lte": "nut"}}), "filter.kind", "takes no operator lte"),
        (json!({"kind": {"between": "nut"}}), "filter.kind", "takes no operator between"),
        (json!({"name": {"in": []}}), "filter.name.in", "names no value"),
        (json!({"name": {"notIn": {"a": 1}}}), "filter.name.notIn", "is a list of values"),
        (json!({"name": {"in": null}}), "filter.name.in", "is a list of values"),
        (json!({"quantity": "many"}), "filter.quantity", ""),
        (json!({"quantity": {"gt": {"than": 1}}}), "filter.quantity.gt", ""),
        (json!({"quantity": {"eq": null}}), "filter.quantity.eq", ""),
        (json!({"kind": "gear"}), "filter.kind", ""),
        (json!({"id": {"ne": "no uuid"}}), "filter.id.ne", ""),
        (json!({"name": {"in": ["Part 0", 5]}}), "filter.name.in[1]", ""),
        (json!({"name": {"contains": 5}}), "filter.name.contains", ""),
        (json!({"retiredOn": {"isNull": "yes"}}), "filter.retiredOn.isNull", ""),
        // Groups (#816).
        (json!({"or": {"name": "Part 0"}}), "filter.or", "is a list of groups"),
        (json!({"or": null}), "filter.or", "is a list of groups"),
        (json!({"or": ["Part 0"]}), "filter.or[0]", "is an object with a member per field"),
        (
            json!({"or": [{"name": "Part 0"}, {"color": "red"}]}),
            "filter.or[1].color",
            "is not a field this operation filters by",
        ),
        (
            json!({"or": [{"name": {"gt": "Part 0"}}]}),
            "filter.or[0].name",
            "takes no operator gt",
        ),
        (json!({"or": [{"quantity": {"in": [1, "two"]}}]}), "filter.or[0].quantity.in[1]", ""),
    ] {
        let err = call(&sdk, "catalog.listParts", json!({"filter": filter})).await.unwrap_err();
        let ToolDispatchError::Argument { parameter: named, message: got } = &err else {
            panic!("{filter}: expected an argument error at {parameter}, got {err:?}");
        };
        assert_eq!(named, parameter, "{filter}: {got}");
        if message.is_empty() {
            assert!(!got.is_empty(), "{filter}");
        } else {
            assert_eq!(got, message, "{filter}");
        }
    }
    // A filter that takes no groups has no member or.
    let err = call(&sdk, "catalog.listBins", json!({"filter": {"or": [{"label": "bin-0"}]}})).await.unwrap_err();
    assert!(
        matches!(&err, ToolDispatchError::Argument { parameter, .. } if parameter == "filter.or"),
        "{err:?}"
    );
    assert_eq!(err.to_string(), "filter.or: is not a field this operation filters by");
    assert_eq!(stub.count(), 0, "a refused argument must send no request");
}

/// The pairs the SDK's writer sends for a vector's filters: the ones
/// outside the groups, then each group's (#816) under filter[or][n], as
/// the method writes them.
fn written(filters: &[Value]) -> Vec<(String, String)> {
    let mut places: Vec<Option<u64>> = Vec::new();
    for filter in filters {
        let place = filter["group"].as_u64();
        if !places.contains(&place) {
            places.push(place);
        }
    }
    places.sort();
    let mut pairs = Vec::new();
    for place in places {
        let of: Vec<Value> = filters.iter().filter(|filter| filter["group"].as_u64() == place).cloned().collect();
        written_fields(&of, place.map(|place| place as usize), &mut pairs);
    }
    pairs
}

/// The pairs of one set of a vector's filters, of a group or of none:
/// each field's, in the order the vector first names it, as the shape its
/// operators give, isNull as is_null, in as one_of and notIn as not_in.
fn written_fields(filters: &[Value], place: Option<usize>, pairs: &mut Vec<(String, String)>) {
    let mut fields: Vec<&str> = Vec::new();
    for filter in filters {
        let field = filter["field"].as_str().unwrap();
        if !fields.contains(&field) {
            fields.push(field);
        }
    }
    for field in fields {
        let name = match place {
            Some(place) => SDK_CRATE::runtime::filter_group_field(place, field),
            None => field.to_string(),
        };
        let mut ordered = Ordered::<String>::default();
        let mut contains = None;
        let mut is_ordered = false;
        for filter in filters.iter().filter(|filter| filter["field"] == field) {
            let values: Vec<String> = filter["values"]
                .as_array()
                .unwrap()
                .iter()
                .map(|value| value.as_str().unwrap().to_string())
                .collect();
            let first = values[0].clone();
            let operator = filter["operator"].as_str().unwrap();
            is_ordered = is_ordered || ["gt", "gte", "lt", "lte"].contains(&operator);
            match operator {
                "eq" => ordered.eq = Some(first),
                "ne" => ordered.ne = Some(first),
                "in" => ordered.one_of = values,
                "notIn" => ordered.not_in = values,
                "gt" => ordered.gt = Some(first),
                "gte" => ordered.gte = Some(first),
                "lt" => ordered.lt = Some(first),
                "lte" => ordered.lte = Some(first),
                "contains" => contains = Some(first),
                "isNull" => ordered.is_null = Some(first == "true"),
                other => panic!("the vectors name an operator {other} the SDK does not write"),
            }
        }
        let Ordered { eq, ne, one_of, not_in, is_null, .. } = ordered.clone();
        if contains.is_some() {
            let text = Text { eq, ne, one_of, not_in, contains, is_null };
            text.append_query(&name, true, pairs).unwrap();
        } else if is_ordered {
            ordered.append_query(&name, true, pairs).unwrap();
        } else {
            let equals = Equals { eq, ne, one_of, not_in, is_null };
            equals.append_query(&name, true, pairs).unwrap();
        }
    }
}

#[test]
fn the_writer_sends_the_pairs_of_the_filter_vectors() {
    let vectors: Value = serde_json::from_str(&std::fs::read_to_string(FILTER_VECTORS).unwrap()).unwrap();
    let queries = vectors["queries"].as_array().unwrap();
    assert!(queries.len() >= 6, "{} query vectors", queries.len());
    let mut operators = std::collections::BTreeSet::new();
    for vector in queries {
        let filters = vector["filters"].as_array().unwrap();
        operators.extend(filters.iter().map(|filter| filter["operator"].as_str().unwrap().to_string()));
        let want: Vec<(String, String)> = vector["pairs"]
            .as_array()
            .unwrap()
            .iter()
            .map(|pair| (pair[0].as_str().unwrap().to_string(), pair[1].as_str().unwrap().to_string()))
            .collect();
        assert_eq!(written(filters), want, "{}", vector["name"]);
    }
    let every: Vec<&str> = operators.iter().map(String::as_str).collect();
    assert_eq!(every, ["contains", "eq", "gt", "gte", "in", "isNull", "lt", "lte", "ne", "notIn"]);
}
`
