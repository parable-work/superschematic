package rustsdkgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
)

const timeoutsService = "fixture-timeouts-api"

// writeServiceSDK writes the Rust types crate and SDK crate of a service of
// fixturesDir, its API as edit leaves it, and returns the SDK with its
// directory.
func writeServiceSDK(t *testing.T, service string, edit func(*apigen.APIOutput)) (*SDKOutput, string) {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
	if err != nil {
		t.Fatalf("load %s: %v", service, err)
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: service, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	if edit != nil {
		edit(apiOutput)
	}
	root := t.TempDir()
	typesDir := filepath.Join(root, "types", "rust", service)
	sdkDir := filepath.Join(root, "sdk", "rust", service)
	typesOutput, err := rustgen.Generate(schema, rustgen.Options{SchemaName: service, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("rustgen.Generate: %v", err)
	}
	if err := rustgen.WriteTypes(typesOutput, typesDir); err != nil {
		t.Fatalf("rustgen.WriteTypes: %v", err)
	}
	sdkOutput, err := Generate(apiOutput, naming.Default().RustSDKCrate(service), naming.Default().RustTypesCrate(service), nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, typesDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	return sdkOutput, sdkDir
}

// TestTheSDKWaitsAsLongAsTheOperationWorks runs operationTimeoutsSDKTest with
// cargo in the Rust SDK of fixture-timeouts-api, whose operations have a
// @timeout of 10 seconds to ten minutes. An attempt of a call takes at most
// the timeout_ms of its options, else that of ClientConfig, else five seconds
// more than the @timeout when that is more than 30, else 30 seconds. It holds
// until the last byte of the answer, and for a stream until its headers.
func TestTheSDKWaitsAsLongAsTheOperationWorks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargoPath, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust SDK build")
	}
	sdkOutput, sdkDir := writeServiceSDK(t, timeoutsService, nil)
	appendToFile(t, filepath.Join(sdkDir, "Cargo.toml"), `
[dev-dependencies]
tokio = { version = "1", features = ["io-util", "macros", "net", "rt", "test-util", "time"] }

`+testpaths.RustPatch(testpaths.Local(t), naming.Default()))
	crate := strings.ReplaceAll(sdkOutput.CrateName, "-", "_")
	writeFile(t, filepath.Join(sdkDir, "tests", "operation_timeouts.rs"), strings.ReplaceAll(operationTimeoutsSDKTest, "SDK_CRATE", crate))
	cargoClippyAndTest(t, cargoPath, sdkDir)
}

// TestEveryRequestCarriesTheTimeoutOfItsOperation gives each operation of
// APIs with uploads, downloads, streams, pages and argument bodies a @timeout
// of two minutes, and holds each request their methods send to carry it.
func TestEveryRequestCarriesTheTimeoutOfItsOperation(t *testing.T) {
	seconds := 120
	request := regexp.MustCompile(`\n            \.request_\w+\(`)
	timeout := regexp.MustCompile(`self\.client\n            \.with_operation_timeout\(std::time::Duration::from_secs\(125\)\)\n            \.request_\w+\(`)
	for _, service := range []string{"fixture-files-api", streamService, "fixture-paged-api", "fixture-nested-arrays-api"} {
		t.Run(service, func(t *testing.T) {
			operations := 0
			_, dir := writeServiceSDK(t, service, func(apiOutput *apigen.APIOutput) {
				operations = len(apiOutput.Endpoints)
				for i := range apiOutput.Endpoints {
					apiOutput.Endpoints[i].Timeout = &seconds
				}
			})
			files, err := filepath.Glob(filepath.Join(dir, "src", "namespaces", "*.rs"))
			if err != nil {
				t.Fatal(err)
			}
			requests, timeouts := 0, 0
			for _, file := range files {
				source, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				requests += len(request.FindAll(source, -1))
				timeouts += len(timeout.FindAll(source, -1))
			}
			if requests < operations || timeouts != requests {
				t.Errorf("%d of %d requests of %d operations carry their timeout", timeouts, requests, operations)
			}
		})
	}
}

// operationTimeoutsSDKTest is tests/operation_timeouts.rs of the generated
// SDK crate of fixture-timeouts-api, with SDK_CRATE replaced by the crate's
// module name. The time of a paused runtime passes at once while every task
// waits, so a test measures a stream's timeout to the second.
const operationTimeoutsSDKTest = `use std::sync::{Arc, Mutex};
use std::time::Duration;

use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream};
use tokio::time::Instant;
use SDK_CRATE::client::Transport;
use SDK_CRATE::{types, ClientConfig, FixtureTimeoutsApiSdk, RequestOptions, SDKError, UploadFile};
use SDK_CRATE::namespaces::scenes::UploadTexturesFiles;

const SCENE: &str = r#"{"data":{"id":"s-1","name":"harbour","frames":3},"meta":{"requestId":"req-1"}}"#;

fn sdk(base_url: &str, timeout_ms: Option<u64>, transport: Option<Transport>) -> FixtureTimeoutsApiSdk {
    FixtureTimeoutsApiSdk::new(ClientConfig {
        base_url: base_url.to_string(),
        timeout_ms,
        transport,
        ..ClientConfig::default()
    })
    .unwrap()
}

fn input() -> types::SceneInput {
    types::SceneInput { name: "harbour".to_string(), frames: 3.0 }
}

fn options(timeout_ms: Option<u64>) -> Option<RequestOptions> {
    timeout_ms.map(|timeout_ms| RequestOptions { timeout_ms: Some(timeout_ms), ..RequestOptions::default() })
}

/// Each call that is no stream, by name, and how long the client gave its one
/// attempt.
async fn timeouts(config_ms: Option<u64>, call_ms: Option<u64>) -> Vec<(&'static str, Duration)> {
    let asked = Arc::new(Mutex::new(Vec::new()));
    let seen = asked.clone();
    let transport: Transport = Arc::new(move |client, request| {
        seen.lock().unwrap().push(*request.timeout().expect("a call has a timeout"));
        // Refused without a connection: port 0 has none.
        Box::pin(async move { client.execute(client.get("http://127.0.0.1:0/").build()?).await })
    });
    let sdk = sdk("http://api.invalid", config_ms, Some(transport));
    let options = options(call_ms);
    let options = options.as_ref();
    let id = || "s-1".to_string();
    let files = UploadTexturesFiles {
        textures: UploadFile {
            filename: "textures.zip".to_string(),
            bytes: b"PK".to_vec(),
            content_type: Some("application/zip".to_string()),
        },
    };
    let mut names = Vec::new();
    let mut failed = |name, err: SDKError| {
        assert!(matches!(err, SDKError::Network(_)), "{name}: {err:?}");
        names.push(name);
    };
    failed("get_scene", sdk.scenes.get_scene(id(), options).await.unwrap_err());
    failed("estimate_scene", sdk.scenes.estimate_scene(id(), options).await.unwrap_err());
    failed("preview_scene", sdk.scenes.preview_scene(id(), options).await.unwrap_err());
    failed("render_scene", sdk.scenes.render_scene(input(), options).await.unwrap_err());
    let textures = types::TexturesInput { textures: String::new() };
    failed("upload_textures", sdk.scenes.upload_textures(id(), textures, files, options).await.unwrap_err());
    failed("download_film", sdk.scenes.download_film(id(), options).await.unwrap_err());
    failed("list_machines", sdk.farm.list_machines(None, options).await.unwrap_err());
    failed("restart_machine", sdk.farm.restart_machine(id(), options).await.unwrap_err());
    let asked = asked.lock().unwrap().clone();
    assert_eq!(names.len(), asked.len());
    names.into_iter().zip(asked).collect()
}

#[tokio::test]
async fn an_attempt_takes_the_time_of_its_operation() {
    let seconds: Vec<_> = timeouts(None, None).await.into_iter().map(|(name, timeout)| (name, timeout.as_secs())).collect();
    assert_eq!(
        seconds,
        [
            ("get_scene", 30),
            ("estimate_scene", 30),
            ("preview_scene", 33),
            ("render_scene", 125),
            ("upload_textures", 605),
            ("download_film", 125),
            ("list_machines", 65),
            ("restart_machine", 30),
        ]
    );
}

#[tokio::test]
async fn the_call_comes_first_and_the_config_next() {
    for (config_ms, call_ms, want) in [(Some(2_000), None, 2), (Some(900_000), None, 900), (None, Some(3_000), 3), (Some(2_000), Some(3_000), 3)] {
        for (name, timeout) in timeouts(config_ms, call_ms).await {
            assert_eq!(timeout.as_secs(), want, "{name} with {config_ms:?} and {call_ms:?}");
        }
    }
}

/// How long the client waits for the headers of a stream.
#[tokio::test(start_paused = true)]
async fn the_headers_of_a_stream_have_the_timeout() {
    for (config_ms, call_ms, want) in [(None, None, 125), (Some(2_000), None, 2), (Some(900_000), None, 900), (Some(2_000), Some(3_000), 3)] {
        let silent: Transport = Arc::new(|_, request| {
            assert_eq!(request.timeout(), None, "the timeout would hold for the frames too");
            Box::pin(std::future::pending())
        });
        let sdk = sdk("http://api.invalid", config_ms, Some(silent));
        let start = Instant::now();
        let err = sdk.scenes.stream_frames("s-1".to_string(), options(call_ms).as_ref()).await.unwrap_err();
        let want = Duration::from_secs(want);
        assert!(matches!(err, SDKError::Timeout(timeout) if timeout == want), "{err:?}, want {want:?}");
        assert!(err.is_timeout() && err.is_transient());
        assert!(start.elapsed() >= want && start.elapsed() < want + Duration::from_millis(10), "{:?}", start.elapsed());
    }
}

/// A transport that never answers holds no call longer than its timeout.
#[tokio::test(start_paused = true)]
async fn a_silent_transport_has_the_timeout_too() {
    let silent: Transport = Arc::new(|_, _| Box::pin(std::future::pending()));
    let sdk = sdk("http://api.invalid", Some(2_000), Some(silent));
    let start = Instant::now();
    let err = sdk.scenes.get_scene("s-1".to_string(), None).await.unwrap_err();
    assert!(matches!(err, SDKError::Timeout(timeout) if timeout == Duration::from_secs(2)), "{err:?}");
    assert!(start.elapsed() < Duration::from_millis(2_100), "{:?}", start.elapsed());
}

/// The error of a transport that hands the request on is reqwest's own.
#[tokio::test]
async fn a_transport_over_reqwest_keeps_its_error() {
    let base_url = serve(|connection| async move {
        tokio::time::sleep(Duration::from_secs(2)).await;
        drop(connection);
        Ok(())
    })
    .await;
    let through: Transport = Arc::new(|client, request| Box::pin(async move { client.execute(request).await }));
    let err = sdk(&base_url, Some(300), Some(through)).scenes.get_scene("s-1".to_string(), None).await.unwrap_err();
    assert!(matches!(&err, SDKError::Network(err) if err.is_timeout()), "{err:?}");
}

/// A server whose connections answer handles, each on a task.
async fn serve<F>(answer: impl Fn(TcpStream) -> F + Send + 'static) -> String
where
    F: std::future::Future<Output = std::io::Result<()>> + Send + 'static,
{
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let base_url = format!("http://{}", listener.local_addr().unwrap());
    tokio::spawn(async move {
        loop {
            let (mut connection, _) = listener.accept().await.unwrap();
            let mut request = [0; 4096];
            let _ = connection.read(&mut request).await;
            tokio::spawn(answer(connection));
        }
    });
    base_url
}

/// Answers with a body that comes a byte at a time, for a second.
async fn slowly(mut connection: TcpStream, status: &str, content_type: &str) -> std::io::Result<()> {
    let head = format!("HTTP/1.1 {status}\r\nContent-Type: {content_type}\r\nContent-Length: 50\r\nConnection: close\r\n\r\n");
    connection.write_all(head.as_bytes()).await?;
    for _ in 0..50 {
        tokio::time::sleep(Duration::from_millis(20)).await;
        connection.write_all(b"f").await?;
    }
    Ok(())
}

#[tokio::test]
async fn the_timeout_holds_until_the_last_byte() {
    let base_url = serve(|connection| slowly(connection, "200 OK", "application/json")).await;
    let sdk = sdk(&base_url, Some(300), None);
    let start = Instant::now();
    let err = sdk.scenes.render_scene(input(), None).await.unwrap_err();
    assert!(err.is_timeout(), "{err:?}");
    let err = sdk.scenes.download_film("s-1".to_string(), None).await.unwrap_err();
    assert!(err.is_timeout(), "{err:?}");
    assert!(start.elapsed() < Duration::from_millis(1_500), "{:?}", start.elapsed());
}

/// A transport that hands over a body without an end holds no call longer than
/// its timeout.
#[tokio::test]
async fn the_timeout_holds_for_the_body_of_a_transport() {
    let base_url = serve(|connection| slowly(connection, "200 OK", "application/json")).await;
    let endless: Transport = Arc::new(|client, mut request| {
        *request.timeout_mut() = None;
        Box::pin(async move { client.execute(request).await })
    });
    let sdk = sdk(&base_url, Some(300), Some(endless));
    let start = Instant::now();
    let refusals = [
        sdk.scenes.render_scene(input(), None).await.unwrap_err(),
        sdk.scenes.download_film("s-1".to_string(), None).await.unwrap_err(),
    ];
    for err in refusals {
        assert!(matches!(err, SDKError::Timeout(timeout) if timeout == Duration::from_millis(300)), "{err:?}");
    }
    assert!(start.elapsed() < Duration::from_millis(1_500), "{:?}", start.elapsed());
}

#[tokio::test]
async fn the_timeout_of_a_stream_ends_with_its_headers() {
    let base_url = serve(|connection| slowly(connection, "200 OK", "application/octet-stream")).await;
    let stream = sdk(&base_url, Some(300), None).scenes.stream_frames("s-1".to_string(), None).await.unwrap();
    assert_eq!(stream.response.bytes().await.unwrap().len(), 50);
}

#[tokio::test]
async fn a_refused_stream_is_read_within_the_timeout() {
    let base_url = serve(|connection| slowly(connection, "422 Refused", "application/problem+json")).await;
    let start = Instant::now();
    let err = sdk(&base_url, Some(300), None).scenes.stream_frames("s-1".to_string(), None).await.unwrap_err();
    assert!(err.is_timeout(), "{err:?}");
    assert!(start.elapsed() < Duration::from_millis(900), "{:?}", start.elapsed());
}

/// The first answer is a 429 after 200 of the 300 milliseconds, and asks for
/// a second.
#[tokio::test]
async fn each_attempt_has_the_whole_timeout() {
    let served = Arc::new(Mutex::new(0));
    let count = served.clone();
    let base_url = serve(move |mut connection| {
        let mut served = count.lock().unwrap();
        *served += 1;
        let (status, more, body) = match *served % 2 {
            1 => ("429 Slow down", "Retry-After: 1\r\n", "{}"),
            _ => ("200 OK", "", SCENE),
        };
        async move {
            tokio::time::sleep(Duration::from_millis(200)).await;
            let answer = format!("HTTP/1.1 {status}\r\nContent-Type: application/octet-stream\r\n{more}Content-Length: {}\r\nConnection: close\r\n\r\n{body}", body.len());
            connection.write_all(answer.as_bytes()).await
        }
    })
    .await;
    let sdk = sdk(&base_url, Some(300), None);
    assert_eq!(sdk.scenes.get_scene("s-1".to_string(), None).await.unwrap().id, "s-1");
    let stream = sdk.scenes.stream_frames("s-1".to_string(), None).await.unwrap();
    assert_eq!(stream.response.bytes().await.unwrap(), SCENE);
    assert_eq!(*served.lock().unwrap(), 4);
}
`
