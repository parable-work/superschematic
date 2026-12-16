package rustsdkgen

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestSDKRetriesA429AsTheGoSDKDoes: the Rust client sends a call again after
// a 429 the number of times the Go client does by default, and waits no
// longer than the Go client's longest wait; both numbers are read from the
// Go SDK's client template. ClientConfig carries the count, the SDK struct
// changes it with with_max_rate_limit_retries, and the wait is a tokio
// sleep the crate depends on tokio's timer for, with httpdate for a
// Retry-After that holds a date.
func TestSDKRetriesA429AsTheGoSDKDoes(t *testing.T) {
	goClient, err := os.ReadFile(filepath.Join("..", "gosdkgen", "templates", "client.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	goNumber := func(pattern string) string {
		t.Helper()
		match := regexp.MustCompile(pattern).FindSubmatch(goClient)
		if match == nil {
			t.Fatalf("the Go SDK's client template has no %s", pattern)
		}
		return string(match[1])
	}
	retries := goNumber(`func \(c \*HTTPClient\) maxRateLimitRetries\(\) int \{\n(?:.*\n){3}\treturn (\d+)\n`)
	longestWait := goNumber(`const maxRateLimitSleepSeconds = (\d+)\n`)

	_, apiOutput := loadNestedArraysAPI(t)
	root := t.TempDir()
	sdkDir := filepath.Join(root, "sdk", "rust", nestedArraysService)
	writeNestedArraysSDK(t, apiOutput, sdkDir, filepath.Join(root, "types", "rust", nestedArraysService))
	for file, wants := range map[string][]string{
		filepath.Join("src", "client.rs"): {
			"pub const DEFAULT_RATE_LIMIT_RETRIES: u32 = " + retries + ";",
			"pub const MAX_RATE_LIMIT_WAIT: Duration = Duration::from_secs(" + longestWait + ");",
			"pub max_rate_limit_retries: Option<u32>,",
			".unwrap_or(DEFAULT_RATE_LIMIT_RETRIES)",
			"pub(crate) fn with_max_rate_limit_retries(&self, retries: u32) -> Self {",
			"if response.status == reqwest::StatusCode::TOO_MANY_REQUESTS {",
			"if retries.rate_limited >= self.max_rate_limit_retries {",
			"tokio::time::sleep(rate_limit_wait(&response.headers, retries.rate_limited)).await;",
			".unwrap_or_else(|| Duration::from_secs(1 << attempt.min(16)))",
			".min(MAX_RATE_LIMIT_WAIT)",
			"httpdate::parse_http_date(value)",
		},
		filepath.Join("src", "sdk.rs"): {
			"pub fn with_max_rate_limit_retries(&self, retries: u32) -> Self {",
			"Self::from_client(self.client.with_max_rate_limit_retries(retries))",
		},
		"Cargo.toml": {
			`tokio = { version = "1.52.2", default-features = false, features = ["time"] }`,
			`httpdate = "1.0"`,
		},
	} {
		source, err := os.ReadFile(filepath.Join(sdkDir, file))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range wants {
			if !strings.Contains(string(source), want) {
				t.Errorf("%s lacks %q", file, want)
			}
		}
	}
}

// sdkTestServer is the module `server` of a tests/*.rs file of the
// generated SDK crate: a local HTTP server that answers one request per
// canned reply and hands each request back as it read it.
const sdkTestServer = `
mod server {
    use std::io::{BufRead, BufReader, Read, Write};
    use std::net::TcpListener;
    use std::sync::mpsc;
    use std::thread;

    /// A reply: its status, its extra header lines and its body.
    pub type Reply = (u16, &'static str, &'static str);

    /// A request as the server read it, header names lowercased.
    pub struct Sent {
        pub method: String,
        pub path: String,
        pub headers: Vec<(String, String)>,
        pub body: String,
    }

    impl Sent {
        pub fn header(&self, name: &str) -> Option<&str> {
            self.headers
                .iter()
                .find(|(key, _)| key == name)
                .map(|(_, value)| value.as_str())
        }
    }

    /// Answers one request per reply and sends each request back before it
    /// answers. A reply's body is JSON unless its headers name a
    /// Content-Type.
    pub fn serve(replies: Vec<Reply>) -> (String, mpsc::Receiver<Sent>) {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let base_url = format!("http://{}", listener.local_addr().unwrap());
        let (sender, receiver) = mpsc::channel();
        thread::spawn(move || {
            for (status, headers, body) in replies {
                let (mut stream, _) = listener.accept().unwrap();
                let mut reader = BufReader::new(stream.try_clone().unwrap());
                let mut request_line = String::new();
                reader.read_line(&mut request_line).unwrap();
                let mut words = request_line.split_whitespace();
                let method = words.next().unwrap_or_default().to_string();
                let path = words.next().unwrap_or_default().to_string();
                let mut sent_headers = Vec::new();
                loop {
                    let mut line = String::new();
                    reader.read_line(&mut line).unwrap();
                    let line = line.trim_end();
                    if line.is_empty() {
                        break;
                    }
                    if let Some((name, value)) = line.split_once(':') {
                        sent_headers.push((name.to_ascii_lowercase(), value.trim().to_string()));
                    }
                }
                let length = sent_headers
                    .iter()
                    .find(|(name, _)| name == "content-length")
                    .map_or(0, |(_, value)| value.parse().unwrap());
                let mut sent_body = vec![0u8; length];
                reader.read_exact(&mut sent_body).unwrap();
                let sent = Sent {
                    method,
                    path,
                    headers: sent_headers,
                    body: String::from_utf8(sent_body).unwrap(),
                };
                if sender.send(sent).is_err() {
                    return;
                }
                let content_type = if headers.to_ascii_lowercase().contains("content-type:") {
                    ""
                } else {
                    "Content-Type: application/json\r\n"
                };
                write!(
                    stream,
                    "HTTP/1.1 {status} Status\r\n{headers}{content_type}Content-Length: {}\r\nConnection: close\r\n\r\n{body}",
                    body.len()
                )
                .unwrap();
            }
        });
        (base_url, receiver)
    }
}
`

// rateLimitSDKTest is tests/rate_limit.rs of the fixture-nested-arrays-api
// SDK crate, which TestNestedArraysSDKCrateBuildsAndRuns builds, with
// SDK_CRATE replaced by the crate's module name. A local server answers
// 429: the client waits for the response's Retry-After and sends the call
// again, three times by default and then the 429 is the call's error; the
// count is ClientConfig::max_rate_limit_retries or the SDK's
// with_max_rate_limit_retries, and 0 returns the first 429 at once; no
// other status is sent again; the sends after a 429 count apart from the
// one end-user refresh and the one fresh service credential of a call;
// each send goes through the Transport and carries the call's body and its
// Idempotency-Key again; and a stream's request is sent again before its
// body is handed over.
const rateLimitSDKTest = `use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{mpsc, Arc, Mutex};
use std::time::{Duration, Instant};

use serde_json::{json, Value};
use server::{serve, Reply, Sent};
use SDK_CRATE::client::{Transport, DEFAULT_RATE_LIMIT_RETRIES, MAX_RATE_LIMIT_WAIT};
use SDK_CRATE::types;
use SDK_CRATE::{
    ClientConfig, FixtureNestedArraysApiSdk, RefreshTokenCallback, SDKError, ServiceCredential,
    ServiceTokenSource,
};

const GRID_ID: &str = "0b9a4e1c-6f2d-4c1a-9b7e-2d5f8a3c1e40";
const PROBLEM: &str = r#"{"title":"Refused","detail":"refused","code":"refused"}"#;
const OK: Reply = (200, "", r#"{"data":"a","meta":{"requestId":"req-1"}}"#);
const LIMITED: Reply = (429, "Retry-After: 1\r\n", PROBLEM);
const USER_REFUSAL: Reply = (401, "", r#"{"title":"Unauthorized","code":"unauthorized"}"#);
const SERVICE_REFUSAL: Reply = (401, "", r#"{"title":"Unauthorized","code":"service_unauthorized"}"#);

fn sdk(base_url: String, configure: impl FnOnce(&mut ClientConfig)) -> FixtureNestedArraysApiSdk {
    let mut config = ClientConfig::with_base_url(base_url, None, None);
    configure(&mut config);
    FixtureNestedArraysApiSdk::new(config).unwrap()
}

async fn cell(sdk: &FixtureNestedArraysApiSdk) -> Result<String, SDKError> {
    let id: types::IdentityUUID = GRID_ID.parse().unwrap();
    sdk.grid.cell(id, "a".to_string(), None).await
}

/// The requests the server has read. It reads a request before it answers
/// it, so after a call returns these are all of the call's sends.
fn sent(requests: &mpsc::Receiver<Sent>) -> Vec<Sent> {
    requests.try_iter().collect()
}

#[tokio::test]
async fn a_429_is_sent_again_after_its_retry_after() {
    // Two seconds, where the wait without a Retry-After would be one.
    let (base_url, requests) = serve(vec![(429, "Retry-After: 2\r\n", PROBLEM), OK]);
    let started = Instant::now();
    assert_eq!(cell(&sdk(base_url, |_| {})).await.unwrap(), "a");
    assert!(started.elapsed() >= Duration::from_secs(2), "waited {:?}", started.elapsed());
    assert_eq!(sent(&requests).len(), 2);
}

#[tokio::test]
async fn a_call_is_sent_again_three_times_and_then_the_429_is_its_error() {
    assert_eq!(DEFAULT_RATE_LIMIT_RETRIES, 3);
    assert_eq!(MAX_RATE_LIMIT_WAIT, Duration::from_secs(300));
    let (base_url, requests) = serve(vec![LIMITED, LIMITED, LIMITED, LIMITED, OK]);
    let err = cell(&sdk(base_url, |_| {})).await.unwrap_err();
    assert_eq!(err.status_code(), Some(429));
    assert_eq!(err.retry_after(), Some(1));
    assert_eq!(sent(&requests).len(), 4);
}

#[tokio::test]
async fn the_configured_count_is_honored() {
    let (base_url, requests) = serve(vec![LIMITED, LIMITED, OK]);
    let once = sdk(base_url, |config| config.max_rate_limit_retries = Some(1));
    assert_eq!(cell(&once).await.unwrap_err().status_code(), Some(429));
    assert_eq!(sent(&requests).len(), 2);

    // with_max_rate_limit_retries replaces the config's count.
    let (base_url, requests) = serve(vec![LIMITED, LIMITED, OK]);
    let twice = sdk(base_url, |config| config.max_rate_limit_retries = Some(0)).with_max_rate_limit_retries(2);
    assert_eq!(cell(&twice).await.unwrap(), "a");
    assert_eq!(sent(&requests).len(), 3);
}

#[tokio::test]
async fn zero_retries_returns_the_429_at_once() {
    for by_config in [true, false] {
        let (base_url, requests) = serve(vec![(429, "Retry-After: 30\r\n", PROBLEM), OK]);
        let sdk = if by_config {
            sdk(base_url, |config| config.max_rate_limit_retries = Some(0))
        } else {
            sdk(base_url, |_| {}).with_max_rate_limit_retries(0)
        };
        let started = Instant::now();
        let err = cell(&sdk).await.unwrap_err();
        assert_eq!(err.status_code(), Some(429), "by config {by_config}");
        assert_eq!(err.retry_after(), Some(30));
        assert!(started.elapsed() < Duration::from_secs(10), "waited {:?}", started.elapsed());
        assert_eq!(sent(&requests).len(), 1, "by config {by_config}");
    }
}

#[tokio::test]
async fn no_other_status_is_sent_again() {
    for status in [400, 408, 500, 503] {
        let (base_url, requests) = serve(vec![(status, "Retry-After: 1\r\n", PROBLEM), OK]);
        let err = cell(&sdk(base_url, |_| {})).await.unwrap_err();
        assert_eq!(err.status_code(), Some(status));
        assert_eq!(sent(&requests).len(), 1, "{status}");
    }
}

#[tokio::test]
async fn the_sends_after_a_429_count_apart_from_a_calls_401_retries() {
    let (base_url, requests) = serve(vec![USER_REFUSAL, LIMITED, SERVICE_REFUSAL, LIMITED, OK]);
    let refreshes = Arc::new(AtomicUsize::new(0));
    let fresh = Arc::new(Mutex::new(Vec::new()));
    let refresh: RefreshTokenCallback = {
        let refreshes = refreshes.clone();
        Arc::new(move || {
            refreshes.fetch_add(1, Ordering::SeqCst);
            Box::pin(async { Ok("user-refreshed".to_string()) })
        })
    };
    let source: ServiceTokenSource = {
        let fresh = fresh.clone();
        Arc::new(move |is_fresh| {
            fresh.lock().unwrap().push(is_fresh);
            Box::pin(async { Ok("service".to_string()) })
        })
    };
    let sdk = sdk(base_url, |config| {
        config.auth_token = Some("alice".to_string());
        config.refresh_auth_token = Some(refresh);
        config.service_credential = Some(ServiceCredential::new(source));
    });
    assert_eq!(cell(&sdk).await.unwrap(), "a");
    assert_eq!(refreshes.load(Ordering::SeqCst), 1);
    assert_eq!(*fresh.lock().unwrap(), vec![false, false, false, true, false]);
    let users: Vec<String> = sent(&requests)
        .iter()
        .map(|request| request.header("authorization").unwrap_or_default().to_string())
        .collect();
    assert_eq!(
        users,
        ["Bearer alice", "Bearer user-refreshed", "Bearer user-refreshed", "Bearer user-refreshed", "Bearer user-refreshed"]
    );
}

#[tokio::test]
async fn each_send_goes_through_the_transport() {
    let (base_url, requests) = serve(vec![LIMITED, OK]);
    let sends = Arc::new(AtomicUsize::new(0));
    let transport: Transport = {
        let sends = sends.clone();
        Arc::new(move |client: reqwest::Client, request: reqwest::Request| {
            sends.fetch_add(1, Ordering::SeqCst);
            Box::pin(async move { client.execute(request).await })
        })
    };
    let sdk = sdk(base_url, |config| config.transport = Some(transport));
    assert_eq!(cell(&sdk).await.unwrap(), "a");
    assert_eq!(sends.load(Ordering::SeqCst), 2);
    assert_eq!(sent(&requests).len(), 2);
}

#[tokio::test]
async fn a_send_after_a_429_carries_the_body_and_the_idempotency_key_again() {
    let (base_url, requests) = serve(vec![LIMITED, OK]);
    let sdk = sdk(base_url, |_| {});
    let body = json!({"cells": [[1, 2], [3]]});
    let answer: String = sdk
        .client()
        .request_json_idempotent("POST", "/api/orders", &[], Some(body.clone()), None, "key-1")
        .await
        .unwrap();
    assert_eq!(answer, "a");
    let sends = sent(&requests);
    assert_eq!(sends.len(), 2);
    for request in &sends {
        assert_eq!((request.method.as_str(), request.path.as_str()), ("POST", "/api/orders"));
        assert_eq!(serde_json::from_str::<Value>(&request.body).unwrap(), body);
        assert_eq!(request.header("idempotency-key"), Some("key-1"));
    }
}

#[tokio::test]
async fn a_streams_request_is_sent_again_before_its_body_is_handed_over() {
    let stream_type = "application/octet-stream";
    let (base_url, requests) = serve(vec![LIMITED, (200, "Content-Type: application/octet-stream\r\n", "bytes")]);
    let stream = sdk(base_url, |_| {})
        .client()
        .request_stream("GET", "/api/file", &[], None, stream_type, None)
        .await
        .unwrap();
    assert_eq!(stream.content_type, stream_type);
    assert_eq!(stream.response.bytes().await.unwrap().as_ref(), b"bytes");
    assert_eq!(sent(&requests).len(), 2);
}
` + sdkTestServer

// rateLimitWaitUnitTest is a test module appended to src/client.rs of the
// SDK crate TestNestedArraysSDKCrateBuildsAndRuns builds, where it reaches
// the private rate_limit_wait: the wait is the Go SDK's, 1 second doubling
// with each send unless Retry-After names more than zero seconds, as a
// number or as an HTTP date, and never more than MAX_RATE_LIMIT_WAIT.
const rateLimitWaitUnitTest = `
#[cfg(test)]
mod rate_limit_wait_tests {
    use super::*;

    fn wait(retry_after: Option<&str>, attempt: u32) -> u64 {
        let mut headers = HeaderMap::new();
        if let Some(value) = retry_after {
            headers.insert(RETRY_AFTER, HeaderValue::from_str(value).unwrap());
        }
        rate_limit_wait(&headers, attempt).as_secs()
    }

    fn date(from_now: i64) -> String {
        let now = SystemTime::now();
        let seconds = Duration::from_secs(from_now.unsigned_abs());
        httpdate::fmt_http_date(if from_now < 0 { now - seconds } else { now + seconds })
    }

    #[test]
    fn without_a_retry_after_the_wait_doubles_from_one_second() {
        assert_eq!([0, 1, 2, 3].map(|attempt| wait(None, attempt)), [1, 2, 4, 8]);
        for value in ["0", "soon", "-5", "1.5"] {
            assert_eq!(wait(Some(value), 1), 2, "{value}");
        }
    }

    #[test]
    fn retry_after_seconds_are_the_wait() {
        assert_eq!(wait(Some("7"), 0), 7);
        assert_eq!(wait(Some("7"), 3), 7);
        assert_eq!(wait(Some("300"), 0), 300);
    }

    #[test]
    fn retry_after_a_date_is_the_time_until_it() {
        let soon = wait(Some(&date(90)), 0);
        assert!((88..=90).contains(&soon), "{soon}");
        // A date already past is no wait of its own.
        assert_eq!(wait(Some(&date(-60)), 2), 4);
    }

    #[test]
    fn no_wait_is_longer_than_the_cap() {
        assert_eq!(MAX_RATE_LIMIT_WAIT, Duration::from_secs(300));
        assert_eq!(wait(Some("301"), 0), 300);
        assert_eq!(wait(Some("86400"), 0), 300);
        assert_eq!(wait(Some(&date(3600)), 0), 300);
        assert_eq!(wait(None, 9), 300);
        assert_eq!(wait(None, u32::MAX), 300);
    }
}
`
