package rustrestgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sdkgen/sdktest"
	ir "github.com/parable-work/superschematic/ir"
)

// rustAPITableSchema is fixture-nested-arrays-api with an input of each
// kind the [rust_api] table of the naming file tells apart: grid.placeOrder
// takes PlaceOrderInput, an open type, and grid.saveGrid takes
// SaveGridInput, here a closed one, @denyUnknownFields.
func rustAPITableSchema(t *testing.T) *ir.Schema {
	t.Helper()
	schema := loadNestedArraysSchema(t, false)
	if err := sdktest.AddPlaceOrderOperation(schema); err != nil {
		t.Fatal(err)
	}
	closed, ok := schema.Types["SaveGridInput"]
	if !ok {
		t.Fatalf("schema %s has no SaveGridInput", schema.Name)
	}
	closed.DenyUnknownFields = true
	return schema
}

// rustAPITableNaming is the core's naming with the [rust_api] table table.
func rustAPITableNaming(table naming.RustAPIConfig) naming.Naming {
	names := naming.Default()
	names.RustAPI = table
	return names
}

// rustAPITableRouter is src/router.rs of schema's API crate, generated
// with the [rust_api] table table.
func rustAPITableRouter(t *testing.T, schema *ir.Schema, table naming.RustAPIConfig) string {
	t.Helper()
	root := t.TempDir()
	names := rustAPITableNaming(table)
	output, err := generateFrom(schema, apiSource{}, Options{
		SchemaName: nestedArraysService,
		TypesCrate: names.RustTypesCrate(nestedArraysService),
		TypesDir:   filepath.Join(root, "types", "rust", nestedArraysService),
		OutputDir:  filepath.Join(root, "api", nestedArraysService),
		Naming:     names,
		Clock:      nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	outDir := filepath.Join(root, "out")
	if err := WriteAPI(output, outDir); err != nil {
		t.Fatalf("write api: %v", err)
	}
	router, err := os.ReadFile(filepath.Join(outDir, "src", "router.rs"))
	if err != nil {
		t.Fatal(err)
	}
	return string(router)
}

// The lines of the router that read the inputs of rustAPITableSchema, and
// the comment a route whose input keeps its undeclared keys carries.
const (
	openInputRefused = "input: required_input_bytes(body, types::validators::parse_place_order_input_bytes)?,"
	openInputKept    = "input: required_input_bytes(body, |bytes, _| types::validators::parse_place_order_input_bytes(bytes, schema::UnknownFields::Allow))?,"
	closedInput      = "input: required_input_bytes(body, types::validators::parse_save_grid_input_bytes)?,"
	keptInputNote    = "/// As the naming file's `[rust_api]` table says, a key the input's type\n/// does not declare goes on to its decoder, which ignores it.\n"
)

// TestUndeclaredInputKeysOfTheRustRouter: rust_api.undeclared_input_keys
// = "keep" parses an open input with its undeclared keys allowed and says
// so above the route's decode function. "refuse" and a table without the
// key write the router of the core, byte for byte. A closed input is
// parsed with them refused under every value.
func TestUndeclaredInputKeysOfTheRustRouter(t *testing.T) {
	core := rustAPITableRouter(t, rustAPITableSchema(t), naming.RustAPIConfig{})
	for _, want := range []string{openInputRefused, closedInput} {
		if !strings.Contains(core, want) {
			t.Errorf("the core's router lacks %q", want)
		}
	}
	for _, not := range []string{openInputKept, "[rust_api]"} {
		if strings.Contains(core, not) {
			t.Errorf("the core's router holds %q", not)
		}
	}

	refuse := rustAPITableRouter(t, rustAPITableSchema(t), naming.RustAPIConfig{UndeclaredInputKeys: naming.RustAPIRefuse})
	if refuse != core {
		t.Error(`undeclared_input_keys = "refuse" changes the router`)
	}

	keep := rustAPITableRouter(t, rustAPITableSchema(t), naming.RustAPIConfig{UndeclaredInputKeys: naming.RustAPIKeep})
	for _, want := range []string{openInputKept, closedInput} {
		if !strings.Contains(keep, want) {
			t.Errorf(`the router of "keep" lacks %q`, want)
		}
	}
	if strings.Contains(keep, openInputRefused) {
		t.Errorf(`the router of "keep" still holds %q`, openInputRefused)
	}
	if got := strings.Count(keep, keptInputNote); got != 1 {
		t.Errorf(`the router of "keep" holds the note %d times, want once, above grid.placeOrder's decode function`, got)
	}
	if !strings.Contains(keep, keptInputNote+"fn decode_grid_place_order(") {
		t.Error(`the router of "keep" does not hold the note above decode_grid_place_order`)
	}
}

// TestUndeclaredInputKeysLeaveAnAllowUnknownFieldsInputAlone: the keys of
// an @allowUnknownFields input are dropped by its type under either value,
// so "keep" changes nothing of its route.
func TestUndeclaredInputKeysLeaveAnAllowUnknownFieldsInputAlone(t *testing.T) {
	schema := func() *ir.Schema {
		schema := rustAPITableSchema(t)
		schema.Types["PlaceOrderInput"].AllowUnknownFields = true
		return schema
	}
	core := rustAPITableRouter(t, schema(), naming.RustAPIConfig{})
	if !strings.Contains(core, openInputKept) {
		t.Fatalf("the core's router lacks %q", openInputKept)
	}
	keep := rustAPITableRouter(t, schema(), naming.RustAPIConfig{UndeclaredInputKeys: naming.RustAPIKeep})
	if keep != core {
		t.Error(`undeclared_input_keys = "keep" changes the router of an API whose open input is @allowUnknownFields`)
	}
}

// TestRustAPITableAnswersItsRequests generates the API crate of
// rustAPITableSchema twice, with the [rust_api] table at its defaults and
// with every key set, and runs rustAPITableRouterTest in each crate. The
// file sends the same requests to both and checks each answer against the
// one its table gives.
func TestRustAPITableAnswersItsRequests(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	// The two crates share their dependencies' build.
	targetDir := filepath.Join(t.TempDir(), "target")
	for _, tc := range []struct {
		name  string
		table naming.RustAPIConfig
	}{
		{"defaults", naming.RustAPIConfig{}},
		{"options", naming.RustAPIConfig{UndeclaredInputKeys: naming.RustAPIKeep}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keeps := "false"
			if tc.table.KeepsUndeclaredInputKeys() {
				keeps = "true"
			}
			test := strings.ReplaceAll(rustAPITableRouterTest, "KEEPS_UNDECLARED_KEYS", keeps)
			cargoTestAPICrateWith(t, nestedArraysService, rustAPITableSchema(t), "rust_api_table", test,
				cargoOptions{naming: rustAPITableNaming(tc.table), targetDir: targetDir})
		})
	}
}

// rustAPITableRouterTest is tests/rust_api_table.rs of the API crate of
// rustAPITableSchema, with API_CRATE and RUNTIME_CRATE replaced by the
// crates' module names and KEEPS_UNDECLARED_KEYS by whether the crate was
// generated with rust_api.undeclared_input_keys = "keep".
const rustAPITableRouterTest = `use std::sync::Arc;

use API_CRATE::{
    build_router, types, GridGetGridArgs, GridGridLabelsArgs, GridImplementation, GridPlaceOrderArgs,
    GridReplaceLabelsArgs, GridSaveGridArgs, Implementations,
};
use RUNTIME_CRATE::{ApiError, RequestContext};
use async_trait::async_trait;
use axum::body::{to_bytes, Body};
use axum::http::{Request, StatusCode};
use serde_json::{json, Value};
use tower::ServiceExt;

/// Whether the crate was generated with undeclared_input_keys = "keep".
const KEEPS: bool = KEEPS_UNDECLARED_KEYS;

const GRID_ID: &str = "0b9a4e1c-6f2d-4c1a-9b7e-2d5f8a3c1e40";

fn grid(labels: Vec<Vec<String>>) -> types::GridView {
    let id = serde_json::from_value(json!(GRID_ID)).unwrap();
    types::GridView { id, labels, shades: vec![], polygons: vec![], weights: None }
}

struct Echo;

#[async_trait]
impl GridImplementation for Echo {
    async fn save_grid(&self, _ctx: RequestContext, args: GridSaveGridArgs) -> Result<types::GridView, ApiError> {
        Ok(grid(args.input.labels))
    }
    async fn get_grid(&self, _ctx: RequestContext, _args: GridGetGridArgs) -> Result<types::GridView, ApiError> {
        Err(ApiError::not_implemented("get_grid is not implemented"))
    }
    async fn grid_labels(&self, _ctx: RequestContext, _args: GridGridLabelsArgs) -> Result<Vec<Vec<String>>, ApiError> {
        Ok(vec![])
    }
    async fn replace_labels(&self, _ctx: RequestContext, _args: GridReplaceLabelsArgs) -> Result<types::GridView, ApiError> {
        Err(ApiError::not_implemented("replace_labels is not implemented"))
    }
    async fn place_order(&self, _ctx: RequestContext, args: GridPlaceOrderArgs) -> Result<types::GridView, ApiError> {
        let products = args.input.lines.into_iter().map(|line| line.product_id).collect();
        Ok(grid(vec![products, args.input.gift_codes.unwrap_or_default()]))
    }
}

/// Posts body to uri, and answers the status and the JSON body.
async fn post(uri: &str, body: Value) -> (StatusCode, Value) {
    let request = Request::builder()
        .method("POST")
        .uri(uri)
        .header("content-type", "application/json")
        .body(Body::from(body.to_string()))
        .unwrap();
    let router = build_router(Implementations { grid: Arc::new(Echo) });
    let response = router.oneshot(request).await.unwrap();
    let status = response.status();
    let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    (status, serde_json::from_slice(&bytes).unwrap())
}

// PlaceOrderInput is an open type. The core refuses a key it does not
// declare; "keep" passes it on to the type's decoder, which ignores it, so
// the implementation runs on the declared fields.
#[tokio::test]
async fn an_open_input_with_an_undeclared_key() {
    let order = json!({"lines": [{"productId": "abc", "quantity": 1}], "shipTo": {"postalCode": "12345"}, "coupon": "x"});
    let (status, body) = post("/api/orders", order).await;
    if KEEPS {
        assert_eq!(status, StatusCode::OK, "{body}");
        assert_eq!(body["data"]["labels"], json!([["abc"], []]));
    } else {
        assert_eq!(status, StatusCode::BAD_REQUEST, "{body}");
        assert_eq!(body["details"], json!({"location": "body", "reason": "unknown fields: coupon"}));
        assert_eq!(body["errors"], json!({"coupon": [{"validator": "unknown", "message": "unknown field"}]}));
    }
}

// A kept key does not hide a field that breaks a rule: the input is
// validated under either value, and "keep" names the field alone.
#[tokio::test]
async fn an_open_input_with_an_undeclared_key_and_a_broken_rule() {
    let order = json!({"lines": [{"productId": "a", "quantity": 1}], "shipTo": {"postalCode": "12345"}, "coupon": "x"});
    let (status, body) = post("/api/orders", order).await;
    assert_eq!(status, StatusCode::BAD_REQUEST, "{body}");
    if KEEPS {
        assert_eq!(body["details"], json!({"location": "body", "reason": "validation failed"}));
        assert_eq!(body["errors"]["lines[0]"]["productId"][0]["validator"], "minLength", "{body}");
        assert_eq!(body["errors"].get("coupon"), None, "{body}");
    } else {
        assert_eq!(body["details"], json!({"location": "body", "reason": "unknown fields: coupon"}));
    }
}

// SaveGridInput is closed, @denyUnknownFields: its undeclared key is
// refused under either value.
#[tokio::test]
async fn a_closed_input_with_an_undeclared_key() {
    let saved = json!({"labels": [["a"]], "shades": [], "polygons": [], "coupon": "x"});
    let (status, body) = post("/api/grids", saved).await;
    assert_eq!(status, StatusCode::BAD_REQUEST, "{body}");
    assert_eq!(body["details"], json!({"location": "body", "reason": "unknown fields: coupon"}));

    let saved = json!({"labels": [["a"]], "shades": [], "polygons": []});
    let (status, body) = post("/api/grids", saved).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["data"]["labels"], json!([["a"]]));
}
`
