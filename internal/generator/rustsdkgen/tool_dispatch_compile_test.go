package rustsdkgen

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// TestToolDispatchSDKCrateBuildsAndRuns generates the Rust types crate and
// the Rust SDK crate of fixture-mcp with the tool dispatch
// (outputs.sdk.rust.mcpDispatch), OrderUpdate's revision given a default,
// checks the SDK crate with cargo clippy, warnings denied, and runs
// toolDispatchSDKTest on it against a local server.
func TestToolDispatchSDKCrateBuildsAndRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargoPath, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust SDK build")
	}
	paths := testpaths.Local(t)
	schema, apiOutput := loadDispatchAPI(t, mcpFixture, func(schema *ir.Schema) {
		for _, field := range schema.Types["OrderUpdate"].Fields {
			if field.Name == "revision" {
				one := "1"
				field.Default = &one
			}
		}
	})
	root := t.TempDir()
	typesDir := filepath.Join(root, "types", "rust", mcpFixture)
	sdkDir := filepath.Join(root, "sdk", "rust", mcpFixture)
	typesOutput, err := rustgen.Generate(schema, rustgen.Options{SchemaName: mcpFixture, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("rustgen.Generate: %v", err)
	}
	if err := rustgen.WriteTypes(typesOutput, typesDir); err != nil {
		t.Fatalf("rustgen.WriteTypes: %v", err)
	}
	sdkOutput := writeDispatchSDK(t, mcpFixture, apiOutput, sdkDir, typesDir, true)
	appendToFile(t, filepath.Join(sdkDir, "Cargo.toml"), `
[dev-dependencies]
tokio = { version = "1", features = ["macros", "rt"] }

`+testpaths.RustPatch(paths, naming.Default()))
	crate := strings.ReplaceAll(sdkOutput.CrateName, "-", "_")
	writeFile(t, filepath.Join(sdkDir, "tests", "tool_dispatch.rs"), strings.ReplaceAll(toolDispatchSDKTest, "SDK_CRATE", crate))
	cargoClippyAndTest(t, cargoPath, sdkDir)
}

// toolDispatchSDKTest is tests/tool_dispatch.rs of the fixture-mcp SDK
// crate TestToolDispatchSDKCrateBuildsAndRuns builds, with SDK_CRATE
// replaced by the crate's module name. dispatch_tool calls a tool by its
// name in tools/schema.json: a read sends its path value and its query
// parameters; a write sends the JSON body its caller sent, without a
// field the Rust type gave its default; a name no tool has, an argument
// the tool does not take and one that does not decode are refused before
// any request; an error response is the SDK's error; and a response
// observer sees each response's status and headers.
const toolDispatchSDKTest = `use std::sync::{mpsc, Arc, Mutex};

use serde_json::{json, Map, Value};
use server::{serve, Reply, Sent};
use SDK_CRATE::client::ResponseObserver;
use SDK_CRATE::tool_dispatch::{
    dispatch_tool, keep_sent_fields, ToolAnswer, ToolDispatchError, DISPATCHED_TOOLS,
};
use SDK_CRATE::{ClientConfig, FixtureMcpSdk};

const ORDER_ID: &str = "0b9a4e1c-6f2d-4c1a-9b7e-2d5f8a3c1e40";
const ORDER: Reply = (
    200,
    "",
    r#"{"data":{"id":"0b9a4e1c-6f2d-4c1a-9b7e-2d5f8a3c1e40","status":"open","revision":3,"totalCents":1200},"meta":{"requestId":"req-1"}}"#,
);
const ORDERS: Reply = (
    200,
    "",
    r#"{"data":[{"id":"0b9a4e1c-6f2d-4c1a-9b7e-2d5f8a3c1e40","status":"shipped","revision":3,"totalCents":1200}],"meta":{"requestId":"req-1"}}"#,
);
const MISSING: Reply = (404, "", r#"{"title":"Not Found","detail":"no such order","code":"order_not_found"}"#);

fn sdk(base_url: String) -> FixtureMcpSdk {
    FixtureMcpSdk::new(ClientConfig::with_base_url(base_url, None, None)).unwrap()
}

fn args(value: Value) -> Map<String, Value> {
    match value {
        Value::Object(args) => args,
        other => panic!("{other} is no object of arguments"),
    }
}

async fn call(sdk: &FixtureMcpSdk, tool: &str, arguments: Value) -> Result<Value, ToolDispatchError> {
    match dispatch_tool(sdk, tool, &args(arguments), None).await? {
        ToolAnswer::Json(answer) => Ok(answer),
        ToolAnswer::Binary(_) => panic!("{tool} answered a stream"),
    }
}

fn sent(requests: &mpsc::Receiver<Sent>) -> Sent {
    requests.try_recv().expect("a request")
}

#[test]
fn every_tool_of_the_documents_is_dispatched() {
    assert_eq!(
        DISPATCHED_TOOLS,
        [
            "order.deleteOrder",
            "order.exportOrders",
            "order.getOrder",
            "order.listOrders",
            "order.openReturn",
            "order.updateOrder"
        ]
    );
}

#[tokio::test]
async fn a_read_sends_its_path_value_and_its_query_parameters() {
    let (base_url, requests) = serve(vec![ORDER, ORDERS]);
    let sdk = sdk(base_url);

    let order = call(&sdk, "order.getOrder", json!({"id": ORDER_ID})).await.unwrap();
    assert_eq!(order["status"], "open");
    assert_eq!(order["totalCents"].as_f64(), Some(1200.0));
    let request = sent(&requests);
    assert_eq!(request.method, "GET");
    assert!(request.path.starts_with("/api/orders/") && !request.path.contains('?'), "{}", request.path);

    let orders = call(&sdk, "order.listOrders", json!({"statuses": ["open", "shipped"], "limit": 5})).await.unwrap();
    assert_eq!(orders.as_array().map(Vec::len), Some(1));
    assert_eq!(orders[0]["status"], "shipped");
    let request = sent(&requests);
    assert_eq!(request.method, "GET");
    let (path, query) = request.path.split_once('?').expect("a query string");
    assert_eq!(path, "/api/orders");
    let mut parameters: Vec<&str> = query.split('&').collect();
    parameters.sort_unstable();
    assert_eq!(parameters, ["limit=5", "statuses=open%2Cshipped"]);
    assert_eq!(request.body, "");
}

#[tokio::test]
async fn a_write_sends_the_body_its_caller_sent() {
    let (base_url, requests) = serve(vec![ORDER, ORDER, ORDER]);
    let sdk = sdk(base_url);

    // The Rust type gives revision its default, 1, which the caller did
    // not send, so the request leaves it to the server.
    call(&sdk, "order.updateOrder", json!({"id": ORDER_ID, "note": "gift"})).await.unwrap();
    let request = sent(&requests);
    assert_eq!(request.method, "PATCH");
    assert_eq!(request.header("content-type"), Some("application/json"));
    assert!(request.path.starts_with("/api/orders/"), "{}", request.path);
    assert_eq!(serde_json::from_str::<Value>(&request.body).unwrap(), json!({"note": "gift"}));

    call(&sdk, "order.updateOrder", json!({"id": ORDER_ID, "note": "gift", "revision": 4})).await.unwrap();
    let body: Value = serde_json::from_str(&sent(&requests).body).unwrap();
    assert_eq!(body.as_object().map(Map::len), Some(2));
    assert_eq!(body["revision"].as_f64(), Some(4.0));
    assert_eq!(body["note"], "gift");

    let opened = json!({
        "requestId": ORDER_ID,
        "orderId": ORDER_ID,
        "reason": "damaged",
        "pickup": {"line1": "1 Main Street", "city": "Springfield"},
        "labels": {"carrier": "post"}
    });
    call(&sdk, "order.openReturn", opened.clone()).await.unwrap();
    let request = sent(&requests);
    assert_eq!((request.method.as_str(), request.path.as_str()), ("POST", "/api/returns"));
    let body: Value = serde_json::from_str(&request.body).unwrap();
    assert_eq!(body.as_object().map(Map::len), Some(5));
    for member in ["reason", "pickup", "labels"] {
        assert_eq!(body[member], opened[member], "{member}");
    }
}

#[tokio::test]
async fn a_name_no_tool_has_is_refused() {
    let (base_url, requests) = serve(vec![]);
    let err = call(&sdk(base_url), "order.archiveOrder", json!({})).await.unwrap_err();
    assert!(matches!(&err, ToolDispatchError::UnknownTool(tool) if tool == "order.archiveOrder"), "{err:?}");
    assert_eq!(err.to_string(), "unknown tool order.archiveOrder");
    // A tool is called by its name, not by its MCP handle.
    let err = call(&sdk(String::from("http://127.0.0.1:9")), "get_order", json!({"id": ORDER_ID})).await.unwrap_err();
    assert!(matches!(err, ToolDispatchError::UnknownTool(_)), "{err:?}");
    assert!(requests.try_recv().is_err());
}

#[tokio::test]
async fn arguments_a_tool_does_not_take_or_cannot_read_are_refused() {
    let (base_url, requests) = serve(vec![]);
    let sdk = sdk(base_url);
    for (tool, arguments, parameter) in [
        ("order.getOrder", json!({"id": 7}), "id"),
        ("order.getOrder", json!({}), "id"),
        ("order.getOrder", json!({"id": ORDER_ID, "verbose": true}), "verbose"),
        ("order.listOrders", json!({"statuses": "open"}), "statuses"),
        ("order.listOrders", json!({"statuses": ["lost"]}), "statuses"),
        ("order.updateOrder", json!({"id": ORDER_ID, "note": 5}), "input"),
        ("order.openReturn", json!({"reason": "damaged"}), "input"),
    ] {
        let err = call(&sdk, tool, arguments.clone()).await.unwrap_err();
        assert!(
            matches!(&err, ToolDispatchError::Argument { parameter: named, .. } if named == parameter),
            "{tool} {arguments}: {err:?}"
        );
    }
    assert!(requests.try_recv().is_err());
}

#[tokio::test]
async fn an_error_response_is_the_sdks_error_and_the_observer_sees_every_response() {
    let (base_url, requests) = serve(vec![MISSING, (429, "Retry-After: 1\r\nX-Replayed: yes\r\n", "{}"), ORDER]);
    let seen = Arc::new(Mutex::new(Vec::new()));
    let observer: ResponseObserver = {
        let seen = seen.clone();
        Arc::new(move |status, headers| {
            let header = |name: &str| headers.get(name).and_then(|value| value.to_str().ok()).map(str::to_string);
            seen.lock().unwrap().push((status, header("retry-after"), header("x-replayed")));
        })
    };
    let sdk = sdk(base_url).with_response_observer(observer);

    let err = call(&sdk, "order.getOrder", json!({"id": ORDER_ID})).await.unwrap_err();
    let ToolDispatchError::Sdk(refusal) = &err else {
        panic!("{err:?}");
    };
    assert_eq!(refusal.status_code(), Some(404));
    assert_eq!(refusal.error_code(), Some("order_not_found"));

    // The 429 is sent again, and the observer sees it and the answer.
    call(&sdk, "order.getOrder", json!({"id": ORDER_ID})).await.unwrap();
    assert_eq!(
        *seen.lock().unwrap(),
        [
            (404, None, None),
            (429, Some("1".to_string()), Some("yes".to_string())),
            (200, None, None)
        ]
    );
    assert_eq!(requests.try_iter().count(), 3);
}

#[test]
fn keep_sent_fields_goes_field_by_field_and_item_by_item() {
    let mut body = json!({"a": 1, "b": {"c": 2, "d": 3}, "e": [{"f": 4, "g": 5}, {"f": 6}], "h": [7]});
    let sent = json!({"a": 0, "b": {"c": 0}, "e": [{"g": 0}], "h": "seven"});
    keep_sent_fields(&mut body, &sent);
    assert_eq!(body, json!({"a": 1, "b": {"c": 2}, "e": [{"g": 5}, {"f": 6}], "h": [7]}));
}
` + sdkTestServer
