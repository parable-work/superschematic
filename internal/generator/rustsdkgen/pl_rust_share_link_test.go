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
)

// TestPlRustShareLinkOption writes the Rust SDK of an API whose operations a
// share link alone reaches (#1360), lints it and runs plRustShareLinkSDKTest
// on it: share_link is sent on a call, a stream and the socket's upgrade,
// with a credential and in place of one, and a token no header can carry is
// refused without naming it. The SDK of an API with none has no option.
func TestPlRustShareLinkOption(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargoPath, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust SDK build")
	}
	paths := testpaths.Local(t)
	schema := subscribableOrderSchema()
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:      sessionauth.Provider{},
		SchemaName:    "shop-api",
		Clock:         nestedArraysClock,
		Subscriptions: &apigen.SubscriptionsConfig{SSE: true, MultiplexWebSocket: "/api/subscriptions"},
	})
	if err != nil {
		t.Fatal(err)
	}
	crateName, typesCrate := naming.Default().RustSDKCrate("shop-api"), naming.Default().RustTypesCrate("shop-api")
	for _, open := range []bool{false, true} {
		for i := range apiOutput.Endpoints {
			if operation := apiOutput.Endpoints[i].Operation; operation != nil {
				operation.OpenToLinks = open
			}
		}
		root := t.TempDir()
		typesDir := filepath.Join(root, "types", "rust", "shop-api")
		sdkDir := filepath.Join(root, "sdk", "rust", "shop-api")
		typesOutput, err := rustgen.Generate(schema, rustgen.Options{SchemaName: "shop-api", Clock: nestedArraysClock})
		if err != nil {
			t.Fatal(err)
		}
		if err := rustgen.WriteTypes(typesOutput, typesDir); err != nil {
			t.Fatal(err)
		}
		sdkOutput, err := Generate(apiOutput, crateName, typesCrate, nestedArraysClock)
		if err != nil {
			t.Fatal(err)
		}
		if sdkOutput.HasShareLinks != open {
			t.Fatalf("HasShareLinks = %t, want %t", sdkOutput.HasShareLinks, open)
		}
		if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, typesDir, nestedArraysClock); err != nil {
			t.Fatal(err)
		}
		if !open {
			for _, name := range []string{"README.md", filepath.Join("src", "client.rs")} {
				source, err := os.ReadFile(filepath.Join(sdkDir, name))
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(source), "share_link") {
					t.Errorf("%s names share_link for an API no link reaches", name)
				}
			}
			continue
		}
		appendToFile(t, filepath.Join(sdkDir, "Cargo.toml"), `
[dev-dependencies]
tokio = { version = "1", features = ["macros", "rt", "time"] }

`+testpaths.RustPatch(paths, naming.Default()))
		crate := strings.ReplaceAll(sdkOutput.CrateName, "-", "_")
		writeFile(t, filepath.Join(sdkDir, "tests", "share_link.rs"), strings.ReplaceAll(plRustShareLinkSDKTest, "SDK_CRATE", crate))
		cargoClippyAndTest(t, cargoPath, sdkDir)
	}
}

// plRustShareLinkSDKTest is tests/share_link.rs of the generated SDK crate.
const plRustShareLinkSDKTest = `use std::io::{BufRead, BufReader, Write};
use std::net::TcpListener;
use std::sync::mpsc;
use std::thread;
use std::time::Duration;

use SDK_CRATE::{ClientConfig, ShopApiSdk, SubscriptionClientOptions};

type Head = (String, Option<String>, Option<String>);

/// Refuses each request, and sends its request line, its Share-Link and its
/// Authorization.
fn serve() -> (String, mpsc::Receiver<Head>) {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let base_url = format!("http://{}", listener.local_addr().unwrap());
    let (sender, receiver) = mpsc::channel();
    thread::spawn(move || {
        for stream in listener.incoming() {
            let mut stream = stream.unwrap();
            let mut reader = BufReader::new(stream.try_clone().unwrap());
            let mut line = String::new();
            reader.read_line(&mut line).unwrap();
            let mut head: Head = (line.trim_end().to_string(), None, None);
            loop {
                let mut line = String::new();
                reader.read_line(&mut line).unwrap();
                let Some((name, value)) = line.trim_end().split_once(": ") else { break };
                match name.to_ascii_lowercase().as_str() {
                    "share-link" => head.1 = Some(value.to_string()),
                    "authorization" => head.2 = Some(value.to_string()),
                    _ => {}
                }
            }
            if sender.send(head).is_err() {
                return;
            }
            let body = r#"{"title":"Forbidden","status":403,"detail":"The link has ended","code":"link_ended"}"#;
            let _ = write!(
                stream,
                "HTTP/1.1 403 Forbidden\r\nContent-Type: application/problem+json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            );
        }
    });
    (base_url, receiver)
}

fn token() -> String {
    format!("link_{}", "a".repeat(43))
}

async fn next(heads: &mut mpsc::Receiver<Head>) -> Head {
    for _ in 0..500 {
        if let Ok(head) = heads.try_recv() {
            return head;
        }
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    panic!("no request in time");
}

#[tokio::test]
async fn a_link_is_sent_beside_a_credential_and_without_one() {
    for (link, credential) in [(true, true), (true, false), (false, true)] {
        let (base_url, mut heads) = serve();
        let sdk = ShopApiSdk::new(ClientConfig {
            share_link: link.then(token),
            ..ClientConfig::with_base_url(base_url, credential.then(|| "alice".to_string()), None)
        })
        .unwrap();
        let sent = (link.then(token), credential.then(|| "Bearer alice".to_string()));

        let refused = sdk.orders.ping_order("ord_1".to_string(), None).await.unwrap_err();
        assert_eq!(refused.status_code(), Some(403));
        assert!(!refused.to_string().contains(&token()));
        let call = next(&mut heads).await;

        let mut stream = sdk.orders.subscribe_get_order("ord_1".to_string(), None).unwrap();
        let _ = tokio::time::timeout(Duration::from_secs(5), stream.next()).await;
        let stream = next(&mut heads).await;

        let client = sdk.subscriptions(Some(SubscriptionClientOptions {
            max_consecutive_failures: Some(1),
            ..Default::default()
        }));
        let _subscription = client.subscribe("listOrders", serde_json::json!({}), None).await;
        let mut socket = next(&mut heads).await;
        while !socket.0.contains("/api/subscriptions") {
            socket = next(&mut heads).await;
        }

        for (head, path) in [(call, "/ping"), (stream, "/orders/ord_1"), (socket, "/api/subscriptions")] {
            assert!(head.0.contains(path) && !head.0.contains(&token()), "{}", head.0);
            assert_eq!((head.1, head.2), sent, "{}", head.0);
        }
    }
}

#[test]
fn a_token_no_header_carries_is_refused_unnamed() {
    let config = ClientConfig {
        share_link: Some("link_one\ntwo".to_string()),
        ..ClientConfig::with_base_url("http://localhost", None, None)
    };
    let Err(refused) = ShopApiSdk::new(config) else { panic!("the token was taken") };
    assert!(!refused.to_string().contains("one"), "{refused}");
}
`
