package rustsdkgen

import (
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
	"github.com/parable-work/superschematic/registry"
)

// commentsService is the API that serves fixture-comments-db's tables'
// behavior operations, Comments' with its per-reader view among them
// (#713).
const commentsService = "fixture-comments-api"

// loadCommentsAPI loads fixture-comments-api and its database, and
// generates its API output.
func loadCommentsAPI(t *testing.T) (*ir.Schema, *ir.Schema, *apigen.APIOutput) {
	t.Helper()
	load := func(name string) *ir.Schema {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, name))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		return schema
	}
	schema, db := load(commentsService), load("fixture-comments-db")
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:     sessionauth.Provider{},
		SchemaName:   commentsService,
		ModulePath:   "example.com/schemas/api/" + commentsService,
		TypesModule:  "example.com/schemas/types/go/" + commentsService,
		Dependencies: map[string]*ir.Schema{"fixture-comments-db": db},
		Clock:        nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return schema, db, apiOutput
}

// writeCommentsSDK writes the Rust SDK crate of fixture-comments-api to
// sdkDir against the types crate in typesDir.
func writeCommentsSDK(t *testing.T, apiOutput *apigen.APIOutput, sdkDir, typesDir string) *SDKOutput {
	t.Helper()
	sdkOutput, err := Generate(apiOutput, naming.Default().RustSDKCrate(commentsService), naming.Default().RustTypesCrate(commentsService), nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, typesDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	return sdkOutput
}

// TestCommentsSDKGolden pins every file of the Rust SDK for
// fixture-comments-api, its tool documents included: Comments' view, the
// caller's per-reader fields of a row (#713), is a method of the use's
// struct beside its operations, ticket_comments.comments.view(id), and its
// tool's method is comments.view. Regenerate with:
// go test ./internal/generator/rustsdkgen -run TestCommentsSDKGolden -update
func TestCommentsSDKGolden(t *testing.T) {
	_, _, apiOutput := loadCommentsAPI(t)
	root := t.TempDir()
	sdkDir := filepath.Join(root, "sdk", "rust", commentsService)
	sdkOutput := writeCommentsSDK(t, apiOutput, sdkDir, filepath.Join(root, "types", "rust", commentsService))
	goldentest.Tree(t, sdkDir, filepath.Join("testdata", "golden", commentsService))

	tools, err := GenerateTools(sdkOutput, apiOutput, nestedArraysClock)
	if err != nil {
		t.Fatal(err)
	}
	views := 0
	for _, tool := range tools.Tools {
		if tool.MethodName == "comments.view" {
			views++
		}
	}
	if views == 0 {
		t.Error("no tool's method is comments.view")
	}
}

// TestCommentsSDKCrateBuildsAndViews builds the Rust SDK crate of
// fixture-comments-api over the types crates of the API and its database,
// with clippy's warnings denied, and runs a test in it against a local
// server: comments.view gets the route under the key, sends no body, and
// returns the caller's unread and the row's messages, typed.
func TestCommentsSDKCrateBuildsAndViews(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargoPath, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust SDK build")
	}
	paths := testpaths.Local(t)
	schema, db, apiOutput := loadCommentsAPI(t)
	root := testpaths.TempDir(t)
	reg := registry.New(naming.Default())
	for _, tc := range []struct {
		name   string
		schema *ir.Schema
		deps   map[string]*ir.Schema
	}{
		{"fixture-comments-db", db, nil},
		{commentsService, schema, map[string]*ir.Schema{"fixture-comments-db": db}},
	} {
		crates := map[string]string{}
		for dep := range tc.deps {
			crates[dep] = naming.Default().RustTypesCrate(dep)
		}
		output, err := rustgen.Generate(tc.schema, rustgen.Options{
			SchemaName: tc.name, Dependencies: tc.deps, DependencyCrates: crates, Registry: reg, Clock: nestedArraysClock,
		})
		if err != nil {
			t.Fatalf("rustgen.Generate %s: %v", tc.name, err)
		}
		if err := rustgen.WriteTypes(output, filepath.Join(root, "types", "rust", tc.name)); err != nil {
			t.Fatalf("rustgen.WriteTypes %s: %v", tc.name, err)
		}
	}
	sdkDir := filepath.Join(root, "sdk", "rust", commentsService)
	sdkOutput := writeCommentsSDK(t, apiOutput, sdkDir, filepath.Join(root, "types", "rust", commentsService))
	appendToFile(t, filepath.Join(sdkDir, "Cargo.toml"), `
[dev-dependencies]
tokio = { version = "1", features = ["macros", "rt"] }

`+testpaths.RustPatch(paths, naming.Default()))
	crate := strings.ReplaceAll(sdkOutput.CrateName, "-", "_")
	writeFile(t, filepath.Join(sdkDir, "tests", "comments_view.rs"), strings.ReplaceAll(commentsViewSDKTest, "SDK_CRATE", crate))
	cargoClippyAndTest(t, cargoPath, sdkDir)
}

// commentsViewSDKTest is tests/comments_view.rs of the generated SDK crate,
// with SDK_CRATE replaced by the crate's module name.
const commentsViewSDKTest = `use std::io::{BufRead, BufReader, Read, Write};
use std::net::TcpListener;
use std::sync::mpsc;
use std::thread;

use serde_json::json;
use SDK_CRATE::types;
use SDK_CRATE::{ClientConfig, FixtureCommentsApiSdk};

const TICKET_ID: &str = "0b9a4e1c-6f2d-4c1a-9b7e-2d5f8a3c1e40";

/// Answers one request with the success envelope around the view's
/// result, and sends its method, path and body length back.
fn serve() -> (String, mpsc::Receiver<(String, String, usize)>) {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let base_url = format!("http://{}", listener.local_addr().unwrap());
    let (sender, receiver) = mpsc::channel();
    thread::spawn(move || {
        let (mut stream, _) = listener.accept().unwrap();
        let mut reader = BufReader::new(stream.try_clone().unwrap());
        let mut request_line = String::new();
        reader.read_line(&mut request_line).unwrap();
        let mut parts = request_line.split_whitespace();
        let method = parts.next().unwrap_or_default().to_string();
        let path = parts.next().unwrap_or_default().to_string();
        let mut length = 0usize;
        loop {
            let mut header = String::new();
            reader.read_line(&mut header).unwrap();
            let header = header.trim_end();
            if header.is_empty() {
                break;
            }
            if let Some((name, value)) = header.split_once(':') {
                if name.eq_ignore_ascii_case("content-length") {
                    length = value.trim().parse().unwrap();
                }
            }
        }
        let mut body = vec![0u8; length];
        reader.read_exact(&mut body).unwrap();
        sender.send((method, path, body.len())).unwrap();
        let payload = json!({"data": {"unread": 3, "messages": 5}, "meta": {"requestId": "req-1"}}).to_string();
        write!(
            stream,
            "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
            payload.len(),
            payload
        )
        .unwrap();
    });
    (base_url, receiver)
}

#[tokio::test]
async fn the_view_gets_the_callers_fields_of_the_row() {
    let (base_url, requests) = serve();
    let sdk = FixtureCommentsApiSdk::new(ClientConfig::with_base_url(base_url, None, None)).unwrap();
    let id: types::IdentityUUID = TICKET_ID.parse().unwrap();
    let view = sdk.ticket_comments.comments.view(id, None).await.unwrap();
    let (method, path, length) = requests.recv().unwrap();
    assert_eq!(method, "GET");
    // The key's segment is its wire form, which its Display writes.
    assert_eq!(path, format!("/api/ticket/{}/comments/view", id));
    assert_eq!(length, 0);
    assert_eq!(view.unread, 3);
    assert_eq!(view.messages, 5);
}
`
