package rustsdkgen

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestSDKFollowsTheIdleTimeoutTheServerStates: the Rust client keeps an idle
// connection for as long as the Go client does until a server states less,
// a number read from the Go SDK's client template. The crate's client module
// holds it as POOL_IDLE_TIMEOUT, builds reqwest with it, and builds reqwest
// again, with the client's timeout and redirect rule, when a response's
// Keep-Alive states less than twice the pool's idle time.
func TestSDKFollowsTheIdleTimeoutTheServerStates(t *testing.T) {
	goClient, err := os.ReadFile(filepath.Join("..", "gosdkgen", "templates", "client.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`const DefaultIdleConnTimeout = (\d+) \* time\.Second\n`).FindSubmatch(goClient)
	if match == nil {
		t.Fatal("the Go SDK's client template has no DefaultIdleConnTimeout in seconds")
	}
	seconds := string(match[1])

	_, apiOutput := loadNestedArraysAPI(t)
	root := t.TempDir()
	sdkDir := filepath.Join(root, "sdk", "rust", nestedArraysService)
	writeNestedArraysSDK(t, apiOutput, sdkDir, filepath.Join(root, "types", "rust", nestedArraysService))
	for file, wants := range map[string][]string{
		filepath.Join("src", "client.rs"): {
			"pub const POOL_IDLE_TIMEOUT: Duration = Duration::from_secs(" + seconds + ");",
			"pool: Arc<RwLock<ConnectionPool>>,",
			"let client = build_client(timeout, POOL_IDLE_TIMEOUT, follow_redirects)",
			".pool_idle_timeout(pool_idle_timeout)",
			"pub fn pool_idle_timeout(&self) -> Duration {",
			"self.follow_keep_alive(response.version(), response.headers());",
			"if !matches!(version, reqwest::Version::HTTP_10 | reqwest::Version::HTTP_11) {",
			"let idle_timeout = stated / 2;",
			"let Ok(client) = build_client(self.timeout, idle_timeout, self.follow_redirects) else {",
			"if idle_timeout < pool.idle_timeout {",
			"let (client, request) = request.build_split();",
		},
		filepath.Join("src", "lib.rs"): {"pub mod client;"},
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

// keepAliveSDKTest is tests/keep_alive.rs of the fixture-nested-arrays-api
// SDK crate, which TestNestedArraysSDKCrateBuildsAndRuns builds, with
// SDK_CRATE replaced by the crate's module name. Local servers keep their
// connections open and state an idle timeout in Keep-Alive: the client keeps
// an idle connection for POOL_IDLE_TIMEOUT, read at SDK_CRATE::client, until
// a server states less than twice that; then for half of the stated time;
// the time only goes down; every SDK made from one with a with_ method
// shares it; the client opens a new connection where the server would close
// the old one under its request, the failure a server that states nothing
// leaves it with; the pool built for a new idle time keeps the client's
// timeout and its redirect rule; and a Transport is handed that pool's
// reqwest client.
const keepAliveSDKTest = `use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

use serde_json::json;
use server::{serve, Idle, Reply};
use SDK_CRATE::client::{Transport, POOL_IDLE_TIMEOUT};
use SDK_CRATE::{ClientConfig, FixtureNestedArraysApiSdk, SDKError};

const HALF_A_SECOND: Duration = Duration::from_millis(500);

fn sdk(base_url: &str, configure: impl FnOnce(&mut ClientConfig)) -> FixtureNestedArraysApiSdk {
    let mut config = ClientConfig::with_base_url(base_url, None, None);
    configure(&mut config);
    FixtureNestedArraysApiSdk::new(config).unwrap()
}

/// A POST with a body, which the client does not send again by itself when
/// its connection fails.
async fn order(sdk: &FixtureNestedArraysApiSdk) -> Result<String, SDKError> {
    let body = json!({"cells": [[1, 2], [3]]});
    sdk.client().request_json("POST", "/api/orders", &[], Some(body), None).await
}

fn idle_timeout(sdk: &FixtureNestedArraysApiSdk) -> Duration {
    sdk.client().pool_idle_timeout()
}

#[tokio::test]
async fn a_client_keeps_an_idle_connection_for_thirty_seconds_until_a_server_states_less() {
    assert_eq!(POOL_IDLE_TIMEOUT, Duration::from_secs(30));
    // The constant by its path, as a caller's test reads it.
    let longer: Duration = SDK_CRATE::client::POOL_IDLE_TIMEOUT + Duration::from_secs(1);
    assert_eq!(longer, Duration::from_secs(31));

    let api = serve(Idle::Never, |_| Reply::ok(""));
    let sdk = sdk(&api.base_url, |_| {});
    assert_eq!(idle_timeout(&sdk), POOL_IDLE_TIMEOUT);
    assert_eq!(order(&sdk).await.unwrap(), "a");
    assert_eq!(order(&sdk).await.unwrap(), "a");
    assert_eq!(idle_timeout(&sdk), POOL_IDLE_TIMEOUT);
    assert_eq!(api.connections(), 1);
}

#[tokio::test]
async fn a_client_keeps_half_of_the_stated_time_and_thirty_seconds_at_most() {
    for (stated, want) in [
        ("Keep-Alive: timeout=1\r\n", HALF_A_SECOND),
        ("Keep-Alive: timeout=5\r\n", Duration::from_millis(2500)),
        ("Keep-Alive: timeout=20, max=100\r\n", Duration::from_secs(10)),
        ("keep-alive: max=100, timeout=\"20\"\r\n", Duration::from_secs(10)),
        ("Keep-Alive: timeout=59\r\n", Duration::from_millis(29_500)),
        ("Keep-Alive: timeout=60\r\n", POOL_IDLE_TIMEOUT),
        ("Keep-Alive: timeout=61\r\n", POOL_IDLE_TIMEOUT),
        ("Keep-Alive: timeout=620\r\n", POOL_IDLE_TIMEOUT),
        ("Keep-Alive: timeout=0\r\n", POOL_IDLE_TIMEOUT),
        ("Keep-Alive: timeout=soon\r\n", POOL_IDLE_TIMEOUT),
        ("Keep-Alive: max=100\r\n", POOL_IDLE_TIMEOUT),
    ] {
        let api = serve(Idle::Never, move |_| Reply::ok(stated));
        let sdk = sdk(&api.base_url, |_| {});
        assert_eq!(order(&sdk).await.unwrap(), "a");
        assert_eq!(idle_timeout(&sdk), want, "{stated:?}");
    }
}

#[tokio::test]
async fn the_idle_time_only_goes_down() {
    let steps = [
        ("Keep-Alive: timeout=20\r\n", Duration::from_secs(10)),
        ("Keep-Alive: timeout=40\r\n", Duration::from_secs(10)),
        ("Keep-Alive: timeout=620\r\n", Duration::from_secs(10)),
        ("", Duration::from_secs(10)),
        ("Keep-Alive: timeout=soon\r\n", Duration::from_secs(10)),
        ("Keep-Alive: timeout=4\r\n", Duration::from_secs(2)),
        ("Keep-Alive: timeout=20\r\n", Duration::from_secs(2)),
    ];
    let api = serve(Idle::Never, move |request| Reply::ok(steps[request].0));
    let sdk = sdk(&api.base_url, |_| {});
    for (stated, want) in steps {
        assert_eq!(order(&sdk).await.unwrap(), "a");
        assert_eq!(idle_timeout(&sdk), want, "after {stated:?}");
    }
}

#[tokio::test]
async fn sdks_made_with_a_with_method_share_the_idle_time() {
    let api = serve(Idle::Never, |_| Reply::ok("Keep-Alive: timeout=20\r\n"));
    let first = sdk(&api.base_url, |_| {});
    let no_retries = first.with_max_rate_limit_retries(0);
    let seen = Arc::new(AtomicUsize::new(0));
    let observed = first.with_response_observer({
        let seen = seen.clone();
        Arc::new(move |_, _| {
            seen.fetch_add(1, Ordering::SeqCst);
        })
    });
    let decoded = first.with_json_response_observer(Arc::new(|_| {}));
    let clone = first.clone();
    let apart = sdk(&api.base_url, |_| {});

    assert_eq!(order(&observed).await.unwrap(), "a");
    assert_eq!(seen.load(Ordering::SeqCst), 1);
    for (name, sdk) in [
        ("the first SDK", &first),
        ("with_max_rate_limit_retries", &no_retries),
        ("with_response_observer", &observed),
        ("with_json_response_observer", &decoded),
        ("a clone", &clone),
    ] {
        assert_eq!(idle_timeout(sdk), Duration::from_secs(10), "{name}");
    }
    // An SDK built apart has a pool of its own.
    assert_eq!(idle_timeout(&apart), POOL_IDLE_TIMEOUT);

    // They share the pool's connections too: the first answer moved them to
    // a new pool, and each call since goes on its one connection.
    assert_eq!(order(&no_retries).await.unwrap(), "a");
    assert_eq!(order(&first).await.unwrap(), "a");
    assert_eq!(order(&clone).await.unwrap(), "a");
    assert_eq!(api.connections(), 2);
}

#[tokio::test]
async fn the_client_drops_an_idle_connection_before_the_server_closes_it() {
    let wait = Duration::from_millis(700);

    // A server that states nothing and closes nothing: the connection is
    // used again.
    let silent = serve(Idle::Never, |_| Reply::ok(""));
    let quiet = sdk(&silent.base_url, |_| {});
    assert_eq!(order(&quiet).await.unwrap(), "a");
    tokio::time::sleep(wait).await;
    assert_eq!(order(&quiet).await.unwrap(), "a");
    assert_eq!(silent.connections(), 1);

    // A server that closes an idle connection after the 1 second it states.
    // Its first answer moves the client to a pool that keeps an idle
    // connection for 500 ms, on which the next call opens connection 2.
    let api = serve(Idle::Closes(Duration::from_secs(1)), |_| Reply::ok("Keep-Alive: timeout=1\r\n"));
    let sdk = sdk(&api.base_url, |_| {});
    assert_eq!(order(&sdk).await.unwrap(), "a");
    assert_eq!(idle_timeout(&sdk), HALF_A_SECOND);
    assert_eq!(order(&sdk).await.unwrap(), "a");
    assert_eq!(order(&sdk).await.unwrap(), "a");
    assert_eq!(api.connections(), 2);
    // The pool drops connection 2 after 500 ms, before the server's second.
    tokio::time::sleep(wait).await;
    assert_eq!(order(&sdk).await.unwrap(), "a");
    assert_eq!(api.connections(), 3);
}

/// The failure, with the race decided: these servers close a connection
/// under a request that arrives after it was idle for 1 second, as a server
/// does that reaches its idle timeout while the request is on its way.
#[tokio::test]
async fn no_request_is_written_to_a_connection_the_server_is_closing() {
    let late = Duration::from_millis(1200);
    let closing = Idle::ClosesUnderALateRequest(Duration::from_secs(1));

    // The server states its second: every call opens a connection of its
    // own, and none fails.
    let api = serve(closing, |_| Reply::ok("Keep-Alive: timeout=1\r\n"));
    let sdk = sdk(&api.base_url, |_| {});
    for call in 1..=4 {
        if call > 1 {
            tokio::time::sleep(late).await;
        }
        assert_eq!(order(&sdk).await.unwrap(), "a", "call {call}");
        assert_eq!(api.connections(), call);
    }

    // The same server stating nothing: the client keeps its connection for
    // POOL_IDLE_TIMEOUT, writes the second call to it and fails, as a
    // client did that followed nothing.
    let api = serve(closing, |_| Reply::ok(""));
    let exposed = self::sdk(&api.base_url, |_| {});
    assert_eq!(order(&exposed).await.unwrap(), "a");
    tokio::time::sleep(late).await;
    let err = order(&exposed).await.unwrap_err();
    assert!(matches!(err, SDKError::Network(_)), "{err:?}");
    assert_eq!(err.status_code(), None);
    assert_eq!(api.connections(), 1);
}

#[tokio::test]
async fn the_pool_built_for_a_new_idle_time_keeps_the_redirect_rule() {
    let replies = |request: usize| match request {
        0 => Reply::ok("Keep-Alive: timeout=2\r\n"),
        1 => Reply::status(302, "Location: /api/elsewhere\r\n"),
        _ => Reply::ok(""),
    };

    // An SDK that follows no redirect answers the 302 after the new pool.
    let api = serve(Idle::Never, replies);
    let config = ClientConfig::with_base_url(api.base_url.as_str(), None, None);
    let strict = FixtureNestedArraysApiSdk::new_without_redirects(config).unwrap();
    assert_eq!(order(&strict).await.unwrap(), "a");
    assert_eq!(idle_timeout(&strict), Duration::from_secs(1));
    assert_eq!(order(&strict).await.unwrap_err().status_code(), Some(302));
    assert_eq!(api.requests(), 2);

    // An SDK that follows redirects still follows one.
    let api = serve(Idle::Never, replies);
    let following = sdk(&api.base_url, |_| {});
    assert_eq!(order(&following).await.unwrap(), "a");
    assert_eq!(idle_timeout(&following), Duration::from_secs(1));
    assert_eq!(order(&following).await.unwrap(), "a");
    assert_eq!(api.requests(), 3);
}

#[tokio::test]
async fn the_pool_built_for_a_new_idle_time_keeps_the_timeout() {
    let api = serve(Idle::Never, |request| match request {
        0 => Reply::ok("Keep-Alive: timeout=2\r\n"),
        _ => Reply::ok("").after(Duration::from_secs(3)),
    });
    let sdk = sdk(&api.base_url, |config| config.timeout_ms = Some(300));
    assert_eq!(order(&sdk).await.unwrap(), "a");
    assert_eq!(idle_timeout(&sdk), Duration::from_secs(1));
    let started = Instant::now();
    let err = order(&sdk).await.unwrap_err();
    assert!(matches!(err, SDKError::Network(_)), "{err:?}");
    assert!(started.elapsed() < Duration::from_secs(2), "waited {:?}", started.elapsed());
}

#[tokio::test]
async fn a_transport_is_handed_the_pool_of_its_request() {
    let api = serve(Idle::Closes(Duration::from_secs(1)), |_| Reply::ok("Keep-Alive: timeout=1\r\n"));
    let sends = Arc::new(AtomicUsize::new(0));
    let transport: Transport = {
        let sends = sends.clone();
        Arc::new(move |client: reqwest::Client, request: reqwest::Request| {
            sends.fetch_add(1, Ordering::SeqCst);
            Box::pin(async move { client.execute(request).await })
        })
    };
    let sdk = sdk(&api.base_url, |config| config.transport = Some(transport));
    // A response the transport returns is followed as any other.
    assert_eq!(order(&sdk).await.unwrap(), "a");
    assert_eq!(idle_timeout(&sdk), HALF_A_SECOND);
    // The transport sends with the new pool's client: connection 2, which
    // that pool drops within the 700 ms.
    assert_eq!(order(&sdk).await.unwrap(), "a");
    assert_eq!(api.connections(), 2);
    tokio::time::sleep(Duration::from_millis(700)).await;
    assert_eq!(order(&sdk).await.unwrap(), "a");
    assert_eq!(api.connections(), 3);
    assert_eq!(sends.load(Ordering::SeqCst), 3);
}

/// A local HTTP/1.1 server that keeps its connections open.
mod server {
    use std::io::{BufRead, BufReader, Read, Write};
    use std::net::{TcpListener, TcpStream};
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::sync::Arc;
    use std::thread;
    use std::time::{Duration, Instant};

    /// What a server does with a connection that was idle for its idle
    /// timeout.
    #[derive(Clone, Copy)]
    pub enum Idle {
        /// It keeps every connection open.
        Never,
        /// It closes the connection once the time has passed.
        Closes(Duration),
        /// It closes the connection, with no answer, under a request that
        /// arrives after the time has passed: what a client meets that
        /// writes a request while the server closes the connection.
        ClosesUnderALateRequest(Duration),
    }

    /// A reply: its status, its extra header lines, and how long the
    /// server waits before it sends it. Its body is the string "a" in the
    /// success envelope.
    pub struct Reply {
        status: u16,
        headers: &'static str,
        delay: Duration,
    }

    impl Reply {
        pub fn ok(headers: &'static str) -> Self {
            Self::status(200, headers)
        }

        pub fn status(status: u16, headers: &'static str) -> Self {
            Self {
                status,
                headers,
                delay: Duration::ZERO,
            }
        }

        pub fn after(self, delay: Duration) -> Self {
            Self { delay, ..self }
        }
    }

    pub struct Api {
        pub base_url: String,
        connections: Arc<AtomicUsize>,
        requests: Arc<AtomicUsize>,
    }

    impl Api {
        /// The connections clients have opened.
        pub fn connections(&self) -> usize {
            self.connections.load(Ordering::SeqCst)
        }

        /// The requests the server has read.
        pub fn requests(&self) -> usize {
            self.requests.load(Ordering::SeqCst)
        }
    }

    /// Serves every connection on a thread of its own. reply gets the
    /// number of requests the server read before this one.
    pub fn serve(idle: Idle, reply: impl Fn(usize) -> Reply + Send + Sync + 'static) -> Api {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let base_url = format!("http://{}", listener.local_addr().unwrap());
        let connections = Arc::new(AtomicUsize::new(0));
        let requests = Arc::new(AtomicUsize::new(0));
        let reply = Arc::new(reply);
        {
            let (connections, requests) = (connections.clone(), requests.clone());
            thread::spawn(move || {
                for stream in listener.incoming() {
                    let Ok(stream) = stream else { return };
                    connections.fetch_add(1, Ordering::SeqCst);
                    let (requests, reply) = (requests.clone(), reply.clone());
                    thread::spawn(move || connection(stream, idle, &requests, reply.as_ref()));
                }
            });
        }
        Api {
            base_url,
            connections,
            requests,
        }
    }

    /// Answers the requests of one connection until the client or the idle
    /// rule ends it. Returning closes the connection.
    fn connection(mut stream: TcpStream, idle: Idle, requests: &AtomicUsize, reply: &dyn Fn(usize) -> Reply) {
        let mut reader = BufReader::new(stream.try_clone().unwrap());
        let mut answered = false;
        loop {
            // Wait for the next request's first byte.
            let waiting = Instant::now();
            let limit = match idle {
                Idle::Closes(limit) => Some(limit),
                _ => None,
            };
            stream.set_read_timeout(limit).unwrap();
            match reader.fill_buf() {
                Ok(bytes) if !bytes.is_empty() => {}
                _ => return,
            }
            if let Idle::ClosesUnderALateRequest(limit) = idle {
                if answered && waiting.elapsed() >= limit {
                    return;
                }
            }
            stream.set_read_timeout(None).unwrap();

            let mut length = 0;
            let mut line = String::new();
            reader.read_line(&mut line).unwrap();
            loop {
                line.clear();
                reader.read_line(&mut line).unwrap();
                let Some((name, value)) = line.trim_end().split_once(':') else {
                    break;
                };
                if name.eq_ignore_ascii_case("content-length") {
                    length = value.trim().parse().unwrap();
                }
            }
            let mut body = vec![0u8; length];
            reader.read_exact(&mut body).unwrap();

            let Reply { status, headers, delay } = reply(requests.fetch_add(1, Ordering::SeqCst));
            thread::sleep(delay);
            let body = r#"{"data":"a","meta":{"requestId":"req-1"}}"#;
            let sent = write!(
                stream,
                "HTTP/1.1 {status} Status\r\n{headers}Content-Type: application/json\r\nContent-Length: {}\r\n\r\n{body}",
                body.len()
            );
            if sent.is_err() {
                return;
            }
            answered = true;
        }
    }
}
`

// keepAliveUnitTest is a test module appended to src/client.rs of the SDK
// crate TestNestedArraysSDKCrateBuildsAndRuns builds, where it reaches the
// private keep_alive_timeout and follow_keep_alive: the timeout parameter is
// read from a Keep-Alive header with other parameters, in quotes and in any
// case, and a header without one, with zero or with no number states
// nothing; and a client follows the header of an HTTP/1 response alone.
const keepAliveUnitTest = `
#[cfg(test)]
mod keep_alive_tests {
    use super::*;

    fn headers(lines: &[&str]) -> HeaderMap {
        let mut headers = HeaderMap::new();
        for line in lines {
            headers.append("keep-alive", HeaderValue::from_str(line).unwrap());
        }
        headers
    }

    fn stated(lines: &[&str]) -> Option<u64> {
        keep_alive_timeout(&headers(lines)).map(|timeout| timeout.as_secs())
    }

    #[test]
    fn the_timeout_parameter_is_the_stated_time() {
        assert_eq!(stated(&["timeout=60"]), Some(60));
        assert_eq!(stated(&["timeout=60, max=100"]), Some(60));
        assert_eq!(stated(&["max=100, timeout=5"]), Some(5));
        assert_eq!(stated(&["timeout=\"60\""]), Some(60));
        assert_eq!(stated(&[" Timeout = 60 "]), Some(60));
        assert_eq!(stated(&["max=100", "timeout=7"]), Some(7));
        assert_eq!(stated(&["timeout=1"]), Some(1));
    }

    #[test]
    fn a_header_without_a_time_states_nothing() {
        assert_eq!(stated(&[]), None);
        assert_eq!(stated(&[""]), None);
        assert_eq!(stated(&["max=100"]), None);
        assert_eq!(stated(&["timeout=0"]), None);
        assert_eq!(stated(&["timeout=-5"]), None);
        assert_eq!(stated(&["timeout=soon"]), None);
        assert_eq!(stated(&["timeout=1.5"]), None);
        assert_eq!(stated(&["timeout"]), None);
        assert_eq!(stated(&["timeout="]), None);
        assert_eq!(stated(&["timeout=99999999999999999999999"]), None);
        // A header value that is no text states nothing.
        let mut bytes = HeaderMap::new();
        bytes.insert("keep-alive", HeaderValue::from_bytes(b"timeout=\xff").unwrap());
        assert_eq!(keep_alive_timeout(&bytes), None);
    }

    fn client() -> HttpClient {
        HttpClient::new(ClientConfig::with_base_url("http://127.0.0.1:9", None, None)).unwrap()
    }

    #[test]
    fn a_client_follows_half_of_the_stated_time_and_only_down() {
        let client = client();
        assert_eq!(client.pool_idle_timeout(), POOL_IDLE_TIMEOUT);
        for (line, want) in [
            ("timeout=600", POOL_IDLE_TIMEOUT),
            ("timeout=60", POOL_IDLE_TIMEOUT),
            ("timeout=59", Duration::from_millis(29_500)),
            ("timeout=20", Duration::from_secs(10)),
            ("timeout=40", Duration::from_secs(10)),
            ("timeout=1", Duration::from_millis(500)),
            ("timeout=600", Duration::from_millis(500)),
        ] {
            client.follow_keep_alive(reqwest::Version::HTTP_11, &headers(&[line]));
            assert_eq!(client.pool_idle_timeout(), want, "after {line}");
        }
    }

    #[test]
    fn a_client_follows_no_http2_response() {
        let stated = headers(&["timeout=4"]);
        for version in [reqwest::Version::HTTP_2, reqwest::Version::HTTP_3, reqwest::Version::HTTP_09] {
            let client = client();
            client.follow_keep_alive(version, &stated);
            assert_eq!(client.pool_idle_timeout(), POOL_IDLE_TIMEOUT, "{version:?}");
        }
        for version in [reqwest::Version::HTTP_10, reqwest::Version::HTTP_11] {
            let client = client();
            client.follow_keep_alive(version, &stated);
            assert_eq!(client.pool_idle_timeout(), Duration::from_secs(2), "{version:?}");
        }
    }
}
`
