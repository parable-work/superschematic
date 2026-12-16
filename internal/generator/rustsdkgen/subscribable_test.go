package rustsdkgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

func subscribableOrderSchema() *ir.Schema {
	schema := ir.NewSchema("shop-api", ir.SchemaKindAPI)
	schema.Types["OrderView"] = &ir.TypeDef{
		Name: "OrderView",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "status", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.OperationSets = []*ir.OperationSet{
		{
			Name: "Orders",
			Operations: []*ir.FieldDef{
				{
					Name:       "getOrder",
					HTTPMethod: "GET",
					RestPath:   "orders/{id}",
					Required:   true,
					TypeRef:    ir.TypeRef{Name: "OrderView"},
					Arguments: []*ir.ArgumentDef{
						{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					},
					Subscribable: &ir.SubscribableConfig{
						Watches: []string{"Order"},
						ResolvedWatches: []ir.SubscriptionWatch{
							{Table: "Order", SQLTable: "order", Key: "id"},
						},
					},
				},
				{
					// A delta subscription of a list: each item frame carries
					// one row (#927).
					Name:       "listOrders",
					HTTPMethod: "GET",
					RestPath:   "orders",
					Required:   true,
					TypeRef:    ir.TypeRef{Name: "OrderView", IsArray: true},
					Subscribable: &ir.SubscribableConfig{
						Watches:     []string{"Order"},
						Mode:        ir.SubscribableModeDelta,
						CursorField: "updatedAt",
						ResolvedWatches: []ir.SubscriptionWatch{
							{Table: "Order", SQLTable: "order"},
						},
					},
				},
				{
					Name:       "pingOrder",
					HTTPMethod: "GET",
					RestPath:   "orders/{id}/ping",
					Required:   true,
					TypeRef:    ir.TypeRef{Name: "OrderView"},
					Arguments: []*ir.ArgumentDef{
						{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					},
				},
			},
		},
	}
	return schema
}

func TestRustSDKSubscribableGeneration(t *testing.T) {
	schema := subscribableOrderSchema()
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:   sessionauth.Provider{},
		SchemaName: "shop-api",
		Clock:      nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}

	root := t.TempDir()
	typesDir := filepath.Join(root, "types", "rust", "shop-api")
	sdkDir := filepath.Join(root, "sdk", "rust", "shop-api")

	typesOutput, err := rustgen.Generate(schema, rustgen.Options{SchemaName: "shop-api", Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("rustgen.Generate: %v", err)
	}
	if err := rustgen.WriteTypes(typesOutput, typesDir); err != nil {
		t.Fatalf("rustgen.WriteTypes: %v", err)
	}

	sdkOutput, err := Generate(apiOutput, naming.Default().RustSDKCrate("shop-api"), naming.Default().RustTypesCrate("shop-api"), nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !sdkOutput.HasSubscribableEndpoints {
		t.Fatal("expected HasSubscribableEndpoints == true")
	}
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, typesDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}

	subBytes, err := os.ReadFile(filepath.Join(sdkDir, "src", "subscribe.rs"))
	if err != nil {
		t.Fatalf("read src/subscribe.rs: %v", err)
	}
	if !strings.Contains(string(subBytes), "pub struct SubscriptionStream<T>") {
		t.Fatalf("src/subscribe.rs missing SubscriptionStream:\n%s", string(subBytes))
	}

	libBytes, err := os.ReadFile(filepath.Join(sdkDir, "src", "lib.rs"))
	if err != nil {
		t.Fatalf("read src/lib.rs: %v", err)
	}
	libSrc := string(libBytes)
	for _, want := range []string{
		"pub use subscribe::{",
		"SubscribeOptions",
		"SubscriptionStream",
		"SubscriptionGoneEvent",
		"SubscriptionEoseEvent",
		"SubscriptionResetEvent",
		"SubscriptionClosedEvent",
	} {
		if !strings.Contains(libSrc, want) {
			t.Fatalf("src/lib.rs missing %q:\n%s", want, libSrc)
		}
	}

	nsBytes, err := os.ReadFile(filepath.Join(sdkDir, "src", "namespaces", "orders.rs"))
	if err != nil {
		t.Fatalf("read src/namespaces/orders.rs: %v", err)
	}
	nsSrc := string(nsBytes)
	if !strings.Contains(nsSrc, "pub fn subscribe_get_order(") {
		t.Fatalf("orders.rs missing subscribe_get_order:\n%s", nsSrc)
	}
	if strings.Contains(nsSrc, "subscribe_ping_order") {
		t.Fatalf("orders.rs unexpectedly generated subscribe_ping_order for non-subscribable op:\n%s", nsSrc)
	}
}

func TestRustSDKSubscribableLiveSSE(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargoPath, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping Rust SDK live SSE test")
	}
	paths := testpaths.Local(t)
	schema := subscribableOrderSchema()
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:   sessionauth.Provider{},
		SchemaName: "shop-api",
		Clock:      nestedArraysClock,
		// The crate builds and runs with the multiplexed client too (#927).
		Subscriptions: &apigen.SubscriptionsConfig{SSE: true, MultiplexWebSocket: "/api/subscriptions"},
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}

	root := t.TempDir()
	typesDir := filepath.Join(root, "types", "rust", "shop-api")
	sdkDir := filepath.Join(root, "sdk", "rust", "shop-api")

	typesOutput, err := rustgen.Generate(schema, rustgen.Options{SchemaName: "shop-api", Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("rustgen.Generate: %v", err)
	}
	if err := rustgen.WriteTypes(typesOutput, typesDir); err != nil {
		t.Fatalf("rustgen.WriteTypes: %v", err)
	}

	sdkOutput, err := Generate(apiOutput, naming.Default().RustSDKCrate("shop-api"), naming.Default().RustTypesCrate("shop-api"), nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, typesDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}

	appendToFile(t, filepath.Join(sdkDir, "Cargo.toml"), `
[dev-dependencies]
tokio = { version = "1", features = ["macros", "rt", "time"] }

`+testpaths.RustPatch(paths, naming.Default()))
	crate := strings.ReplaceAll(sdkOutput.CrateName, "-", "_")
	writeFile(t, filepath.Join(sdkDir, "tests", "subscribable.rs"), strings.ReplaceAll(subscribableRustSDKTest, "SDK_CRATE", crate))
	// A delta list's stream yields its rows (#927).
	nsBytes, err := os.ReadFile(filepath.Join(sdkDir, "src", "namespaces", "orders.rs"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(nsBytes), "pub fn subscribe_list_orders(\n        &self,\n        options: Option<crate::subscribe::SubscribeOptions>,\n    ) -> Result<crate::subscribe::SubscriptionStream<types::OrderView>, SDKError> {") {
		t.Errorf("subscribe_list_orders does not yield OrderView rows:\n%s", nsBytes)
	}
	writeFile(t, filepath.Join(sdkDir, "tests", "subscribable_delta.rs"), strings.ReplaceAll(subscribableRustSDKDeltaTest, "SDK_CRATE", crate))
	writeFile(t, filepath.Join(sdkDir, "tests", "subscribable_multiplex.rs"), strings.ReplaceAll(subscribableRustSDKMultiplexTest, "SDK_CRATE", crate))

	cargoClippyAndTest(t, cargoPath, sdkDir)
}

const subscribableRustSDKTest = `use std::collections::HashMap;
use std::io::{BufRead, BufReader, Write};
use std::net::{TcpListener, TcpStream};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::Duration;

use SDK_CRATE::{ClientConfig, SDKError, ShopApiSdk, SubscribeOptions};

struct RecordedRequest {
    line: String,
    headers: HashMap<String, String>,
}

fn read_http_request(stream: &TcpStream) -> RecordedRequest {
    let mut reader = BufReader::new(stream.try_clone().unwrap());
    let mut line = String::new();
    reader.read_line(&mut line).unwrap();
    let mut headers = HashMap::new();
    loop {
        let mut h = String::new();
        reader.read_line(&mut h).unwrap();
        let trimmed = h.trim_end();
        if trimmed.is_empty() {
            break;
        }
        if let Some((name, val)) = trimmed.split_once(':') {
            headers.insert(name.trim().to_ascii_lowercase(), val.trim().to_string());
        }
    }
    RecordedRequest {
        line: line.trim_end().to_string(),
        headers,
    }
}

fn write_chunk(stream: &mut TcpStream, data: &[u8]) {
    write!(stream, "{:x}\r\n", data.len()).unwrap();
    stream.write_all(data).unwrap();
    stream.write_all(b"\r\n").unwrap();
    stream.flush().unwrap();
}

#[tokio::test]
async fn subscribable_stream_refreshes_resumes_and_terminates_on_error() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let base_url = format!("http://{}", listener.local_addr().unwrap());
    let recorded: Arc<Mutex<Vec<RecordedRequest>>> = Arc::new(Mutex::new(Vec::new()));
    let recorded_server = Arc::clone(&recorded);

    let handle = thread::spawn(move || {
        // Request 1: 401 unauthorized (expired token)
        {
            let (mut stream, _) = listener.accept().unwrap();
            let req = read_http_request(&stream);
            recorded_server.lock().unwrap().push(req);
            let body = r#"{"status":401,"code":"unauthorized","detail":"token expired"}"#;
            write!(
                stream,
                "HTTP/1.1 401 Unauthorized\r\nContent-Type: application/problem+json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            )
            .unwrap();
        }
        // Request 2: initial SSE frame + reconnect directive
        {
            let (mut stream, _) = listener.accept().unwrap();
            let req = read_http_request(&stream);
            recorded_server.lock().unwrap().push(req);
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nCache-Control: no-cache\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n"
            )
            .unwrap();
            write_chunk(
                &mut stream,
                b"id: 1-h1\nevent: data\ndata: {\"id\":\"ord_1\",\"status\":\"pending\"}\n\n",
            );
            write_chunk(
                &mut stream,
                b"event: reconnect\ndata: {\"reason\":\"max_life\"}\n\n",
            );
            stream.write_all(b"0\r\n\r\n").unwrap();
        }
        // Request 3: resumed with Last-Event-ID -> second frame + terminal 403 error frame
        {
            let (mut stream, _) = listener.accept().unwrap();
            let req = read_http_request(&stream);
            recorded_server.lock().unwrap().push(req);
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nCache-Control: no-cache\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n"
            )
            .unwrap();
            // Split across chunks to exercise incremental chunk framing.
            write_chunk(&mut stream, b"id: 2-h2\nevent: data\ndata: {\"id\":\"ord_1\",");
            write_chunk(&mut stream, b"\"status\":\"paid\"}\n\n");
            write_chunk(
                &mut stream,
                b"event: error\ndata: {\"status\":403,\"code\":\"forbidden\",\"detail\":\"revoked\"}\n\n",
            );
            stream.write_all(b"0\r\n\r\n").unwrap();
        }
    });

    let mut cfg = ClientConfig::with_base_url(base_url, Some("expired-token".to_string()), None);
    cfg.refresh_auth_token = Some(Arc::new(|| {
        Box::pin(async { Ok("fresh-token".to_string()) })
    }));
    let sdk = ShopApiSdk::new(cfg).unwrap();

    let opts = SubscribeOptions {
        retry_delay: Some(Duration::from_millis(10)),
        max_retry_delay: Some(Duration::from_millis(50)),
        ..Default::default()
    };
    let mut stream = sdk
        .orders
        .subscribe_get_order("ord_1".to_string(), Some(opts))
        .unwrap();

    let first = stream.next().await.expect("first item").expect("first ok");
    assert_eq!(first.id, "ord_1");
    assert_eq!(first.status, "pending");
    assert_eq!(stream.last_event_id(), Some("1-h1"));

    let second = stream.next().await.expect("second item").expect("second ok");
    assert_eq!(second.id, "ord_1");
    assert_eq!(second.status, "paid");
    assert_eq!(stream.last_event_id(), Some("2-h2"));

    let err = stream
        .next()
        .await
        .expect("terminal error item")
        .expect_err("expected terminal error");
    assert_eq!(err.status_code(), Some(403));
    assert_eq!(err.error_code(), Some("forbidden"));

    // Subsequent calls return None after terminal error.
    assert!(stream.next().await.is_none());

    handle.join().unwrap();

    let reqs = recorded.lock().unwrap();
    assert_eq!(reqs.len(), 3);
    assert_eq!(reqs[0].line, "GET /api/orders/ord_1 HTTP/1.1");
    assert_eq!(
        reqs[0].headers.get("accept").map(String::as_str),
        Some("text/event-stream, application/problem+json")
    );
    assert_eq!(
        reqs[0].headers.get("authorization").map(String::as_str),
        Some("Bearer expired-token")
    );
    assert_eq!(
        reqs[1].headers.get("authorization").map(String::as_str),
        Some("Bearer fresh-token")
    );
    assert_eq!(
        reqs[2].headers.get("authorization").map(String::as_str),
        Some("Bearer fresh-token")
    );
    assert_eq!(
        reqs[2].headers.get("last-event-id").map(String::as_str),
        Some("1-h1")
    );
}

#[tokio::test]
async fn subscribable_stream_returns_429_without_retrying() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let base_url = format!("http://{}", listener.local_addr().unwrap());

    let handle = thread::spawn(move || {
        let (mut stream, _) = listener.accept().unwrap();
        let _ = read_http_request(&stream);
        let body = r#"{"status":429,"code":"too_many_subscriptions","detail":"stream cap reached"}"#;
        write!(
            stream,
            "HTTP/1.1 429 Too Many Requests\r\nContent-Type: application/problem+json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
            body.len()
        )
        .unwrap();
    });

    let sdk = ShopApiSdk::new(ClientConfig::with_base_url(base_url, None, None)).unwrap();
    let mut stream = sdk
        .orders
        .subscribe_get_order("ord_1".to_string(), None)
        .unwrap();
    let err = stream
        .next()
        .await
        .expect("429 item")
        .expect_err("expected 429 error");
    assert!(matches!(err, SDKError::Api { status_code: 429, .. }), "{err:?}");
    assert_eq!(err.error_code(), Some("too_many_subscriptions"));
    assert!(stream.next().await.is_none());

    handle.join().unwrap();
}
`

// writeMultiplexSDK writes the Rust types and SDK crates of
// subscribableOrderSchema with SSE and the multiplexed socket at
// /api/subscriptions into a temp directory, and returns the SDK crate's
// directory.
func writeMultiplexSDK(t *testing.T) string {
	t.Helper()
	schema := subscribableOrderSchema()
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:   sessionauth.Provider{},
		SchemaName: "shop-api",
		Clock:      nestedArraysClock,
		Subscriptions: &apigen.SubscriptionsConfig{
			SSE:                  true,
			MultiplexWebSocket:   "/api/subscriptions",
			MaxSubsPerConnection: 20,
		},
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}

	root := t.TempDir()
	typesDir := filepath.Join(root, "types", "rust", "shop-api")
	sdkDir := filepath.Join(root, "sdk", "rust", "shop-api")
	typesOutput, err := rustgen.Generate(schema, rustgen.Options{SchemaName: "shop-api", Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("rustgen.Generate: %v", err)
	}
	if err := rustgen.WriteTypes(typesOutput, typesDir); err != nil {
		t.Fatalf("rustgen.WriteTypes: %v", err)
	}
	sdkOutput, err := Generate(apiOutput, naming.Default().RustSDKCrate("shop-api"), naming.Default().RustTypesCrate("shop-api"), nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, typesDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	return sdkDir
}

func TestRustSDKMultiplexGeneration(t *testing.T) {
	sdkDir := writeMultiplexSDK(t)
	subBytes, err := os.ReadFile(filepath.Join(sdkDir, "src", "subscribe.rs"))
	if err != nil {
		t.Fatal(err)
	}
	subSrc := string(subBytes)
	for _, want := range []string{
		"pub struct SubscriptionClient",
		"pub struct MultiplexSubscription",
		"max_consecutive_failures",
		"/api/subscriptions",
		// TLS, the accept key, pongs, close and a bounded buffer (#927).
		"tokio_native_tls::TlsConnector::from(connector)",
		"accept != websocket_accept(&ws_key)",
		"WsOut::Pong(payload)",
		"let _ = out_tx.send(WsOut::Close);",
		"pub buffer: Option<usize>,",
	} {
		if !strings.Contains(subSrc, want) {
			t.Errorf("src/subscribe.rs missing %q", want)
		}
	}
}

// TestMultiplexSDKCrateBuildsAlone checks the library of an SDK with the
// multiplexed socket with cargo clippy and no dev-dependencies, as a
// project that depends on it builds it: its own manifest must turn on
// every tokio feature its connection task uses (select! is a macro), since
// no other crate may turn them on.
func TestMultiplexSDKCrateBuildsAlone(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargoPath, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust SDK build")
	}
	paths := testpaths.Local(t)
	sdkDir := writeMultiplexSDK(t)
	appendToFile(t, filepath.Join(sdkDir, "Cargo.toml"), "\n"+testpaths.RustPatch(paths, naming.Default()))
	cmd := exec.Command(cargoPath, "clippy", "--quiet", "--lib", "--", "-D", "warnings")
	cmd.Dir = sdkDir
	cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+cargoTargetDir(t))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cargo clippy on the SDK crate alone: %v\n%s", err, out)
	}
}
