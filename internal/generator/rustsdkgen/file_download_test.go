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
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/testpaths"
)

const filesService = "fixture-files-api"

// TestFileDownloadSDKGeneration verifies that rustsdkgen generates
// FileDownload types, request_file client support, and binary download methods
// for fixture-files-api without refusing FileDownload operations.
func TestFileDownloadSDKGeneration(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, filesService))
	if err != nil {
		t.Fatalf("load %s: %v", filesService, err)
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:   sessionauth.Provider{},
		SchemaName: filesService,
		Clock:      nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	sdkOutput, err := Generate(apiOutput, naming.Default().RustSDKCrate(filesService), naming.Default().RustTypesCrate(filesService), nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !sdkOutput.HasFileDownloads {
		t.Fatal("HasFileDownloads = false, want true")
	}
	root := t.TempDir()
	typesDir := filepath.Join(root, "types", "rust", filesService)
	sdkDir := filepath.Join(root, "sdk", "rust", filesService)
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, typesDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	for file, wants := range map[string][]string{
		"src/lib.rs":                   {"pub use runtime::FileDownload;"},
		"src/runtime.rs":               {"pub struct FileDownload", "pub fn filename_from_content_disposition"},
		"src/client.rs":                {"pub async fn request_file(", "decode_file_response"},
		"src/namespaces/statements.rs": {"Result<runtime::FileDownload, SDKError>", ".request_file("},
	} {
		data, err := os.ReadFile(filepath.Join(sdkDir, file))
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		for _, want := range wants {
			if !strings.Contains(string(data), want) {
				t.Errorf("%s missing %q", file, want)
			}
		}
	}
}

// TestFileDownloadSDKCrateBuildsAndRuns builds and runs the generated Rust SDK
// for fixture-files-api against a local TCP server serving FileDownload
// responses (ASCII and UTF-8 filename*, inline HTML, 401 refresh, and 404).
func TestFileDownloadSDKCrateBuildsAndRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargoPath, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust SDK build")
	}
	paths := testpaths.Local(t)
	schema, err := loader.LoadService(filepath.Join(fixturesDir, filesService))
	if err != nil {
		t.Fatalf("load %s: %v", filesService, err)
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:   sessionauth.Provider{},
		SchemaName: filesService,
		Clock:      nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}

	root := t.TempDir()
	typesDir := filepath.Join(root, "types", "rust", filesService)
	sdkDir := filepath.Join(root, "sdk", "rust", filesService)
	typesOutput, err := rustgen.Generate(schema, rustgen.Options{SchemaName: filesService, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("rustgen.Generate: %v", err)
	}
	if err := rustgen.WriteTypes(typesOutput, typesDir); err != nil {
		t.Fatalf("rustgen.WriteTypes: %v", err)
	}
	sdkOutput, err := Generate(apiOutput, naming.Default().RustSDKCrate(filesService), naming.Default().RustTypesCrate(filesService), nestedArraysClock)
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
	writeFile(t, filepath.Join(sdkDir, "tests", "file_download.rs"), strings.ReplaceAll(fileDownloadSDKTest, "SDK_CRATE", crate))
	cargoClippyAndTest(t, cargoPath, sdkDir)
}

const fileDownloadSDKTest = `use std::io::{BufRead, BufReader, Write};
use std::net::{TcpListener, TcpStream};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::thread;

use SDK_CRATE::runtime::filename_from_content_disposition;
use SDK_CRATE::{ClientConfig, FileDownload, FixtureFilesApiSdk, SDKError};

fn serve_many(responses: Vec<Vec<u8>>) -> String {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let base_url = format!("http://{}", listener.local_addr().unwrap());
    thread::spawn(move || {
        for reply in responses {
            let (mut stream, _) = listener.accept().unwrap();
            drain_headers(&stream);
            stream.write_all(&reply).unwrap();
            stream.flush().unwrap();
        }
    });
    base_url
}

fn drain_headers(stream: &TcpStream) {
    let mut reader = BufReader::new(stream.try_clone().unwrap());
    loop {
        let mut line = String::new();
        reader.read_line(&mut line).unwrap();
        if line.trim().is_empty() {
            break;
        }
    }
}

fn http_reply(status: &str, headers: &[(&str, &str)], body: &[u8]) -> Vec<u8> {
    let mut out = format!("HTTP/1.1 {status}\r\nContent-Length: {}\r\nConnection: close\r\n", body.len()).into_bytes();
    for (k, v) in headers {
        out.extend_from_slice(format!("{k}: {v}\r\n").as_bytes());
    }
    out.extend_from_slice(b"\r\n");
    out.extend_from_slice(body);
    out
}

#[test]
fn content_disposition_parses_filename_star_and_fallback() {
    assert_eq!(
        filename_from_content_disposition(r#"attachment; filename="M_rz.csv"; filename*=UTF-8''M%C3%A4rz.csv"#).as_deref(),
        Some("M\u{00e4}rz.csv")
    );
    assert_eq!(
        filename_from_content_disposition(r#"attachment; filename="statement.csv""#).as_deref(),
        Some("statement.csv")
    );
    assert_eq!(filename_from_content_disposition("attachment"), None);
}

#[tokio::test]
async fn downloads_binary_files_with_utf8_filename_and_headers() {
    let base_url = serve_many(vec![
        http_reply(
            "200 OK",
            &[
                ("Content-Type", "text/csv; charset=utf-8"),
                ("Content-Disposition", r#"attachment; filename="statement.csv"; filename*=UTF-8''statement.csv"#),
            ],
            b"date,amount\n2026-03-01,-12.50\n",
        ),
        http_reply(
            "200 OK",
            &[
                ("Content-Type", "application/octet-stream"),
                ("Content-Disposition", r#"attachment; filename="M_rz.csv"; filename*=UTF-8''M%C3%A4rz.csv"#),
                ("ETag", r#""v1""#),
            ],
            &[0x00, 0x01, 0xff, 0xfe],
        ),
    ]);
    let sdk = FixtureFilesApiSdk::new(ClientConfig::with_base_url(base_url, None, None)).unwrap();

    let id: SDK_CRATE::types::IdentityUUID = "00000000-0000-4000-8000-000000000001".parse().unwrap();
    let csv: FileDownload = sdk
        .statements
        .export_statement(id, None)
        .await
        .unwrap();
    assert_eq!(csv.filename.as_deref(), Some("statement.csv"));
    assert_eq!(csv.content_type, "text/csv; charset=utf-8");
    assert_eq!(csv.bytes, b"date,amount\n2026-03-01,-12.50\n");

    let bin: FileDownload = sdk
        .statements
        .original_statement(id, None)
        .await
        .unwrap();
    assert_eq!(bin.filename.as_deref(), Some("M\u{00e4}rz.csv"));
    assert_eq!(bin.content_type, "application/octet-stream");
    assert_eq!(bin.bytes, vec![0x00, 0x01, 0xff, 0xfe]);
    assert_eq!(bin.headers.get("etag").and_then(|v| v.to_str().ok()), Some(r#""v1""#));
}

#[tokio::test]
async fn download_refusal_is_api_error_and_survives_token_refresh() {
    let base_url = serve_many(vec![
        http_reply(
            "401 Unauthorized",
            &[("Content-Type", "application/problem+json")],
            br#"{"type":"about:blank","title":"Unauthorized","status":401,"detail":"expired","code":"unauthorized"}"#,
        ),
        http_reply(
            "200 OK",
            &[
                ("Content-Type", "text/html; charset=utf-8"),
                ("Content-Disposition", r#"inline; filename="statement.html""#),
            ],
            b"<pre>ok</pre>",
        ),
        http_reply(
            "404 Not Found",
            &[("Content-Type", "application/problem+json")],
            br#"{"type":"about:blank","title":"Not Found","status":404,"detail":"missing","code":"not_found"}"#,
        ),
    ]);
    let refreshes = Arc::new(AtomicUsize::new(0));
    let counter = Arc::clone(&refreshes);
    let mut cfg = ClientConfig::with_base_url(base_url, Some("stale".to_string()), None);
    cfg.refresh_auth_token = Some(Arc::new(move || {
        counter.fetch_add(1, Ordering::SeqCst);
        Box::pin(async { Ok("fresh".to_string()) })
    }));
    let sdk = FixtureFilesApiSdk::new(cfg).unwrap();

    let id: SDK_CRATE::types::IdentityUUID = "00000000-0000-4000-8000-000000000001".parse().unwrap();
    let preview = sdk
        .statements
        .preview_statement(id, None)
        .await
        .unwrap();
    assert_eq!(refreshes.load(Ordering::SeqCst), 1);
    assert_eq!(preview.filename.as_deref(), Some("statement.html"));
    assert_eq!(preview.bytes, b"<pre>ok</pre>");

    let err = sdk
        .statements
        .preview_statement(id, None)
        .await
        .unwrap_err();
    match err {
        SDKError::Api { status_code, .. } => assert_eq!(status_code, 404),
        other => panic!("expected SDKError::Api, got {other:?}"),
    }
}
`
