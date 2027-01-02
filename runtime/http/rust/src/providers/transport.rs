//! HTTP for runtime providers. The provider owns the endpoint, payload and
//! credentials. The transport owns the connection, deadline and body limit.

use super::ChannelHealth;
use crate::BoxError;
use async_trait::async_trait;
use aws_lc_rs::hmac;
use serde_json::Value;
use std::collections::BTreeMap;
use std::fmt;
use std::sync::Mutex;
use std::time::Duration;

/// Total deadline for one request, including its response body.
pub const PROVIDER_HTTP_TIMEOUT: Duration = Duration::from_secs(30);

/// A request to a provider's service. Debug output omits secrets, including
/// headers, the URL (which can hold credentials) and the body.
#[derive(Clone, PartialEq, Eq)]
pub struct HttpRequest<B = String> {
    pub method: String,
    pub url: String,
    pub headers: BTreeMap<String, String>,
    pub body: B,
}

impl<B> fmt::Debug for HttpRequest<B> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("HttpRequest")
            .field("method", &self.method)
            .finish_non_exhaustive()
    }
}

/// A non-2xx response. `service` is a description for the caller, never
/// the request URL or a response body.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct HttpStatusError {
    pub service: &'static str,
    pub status: u16,
}

impl HttpStatusError {
    pub fn check(service: &'static str, status: u16) -> Result<(), Self> {
        if (200..300).contains(&status) {
            Ok(())
        } else {
            Err(Self { service, status })
        }
    }
}

impl fmt::Display for HttpStatusError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{} answered {}", self.service, self.status)
    }
}

impl std::error::Error for HttpStatusError {}

/// The service a provider talks to. Use [`Self::send`] for a JSON reply
/// and [`Self::call`] when a particular status has protocol meaning.
#[async_trait]
pub trait HttpTransport: Send + Sync {
    /// Return the status and JSON payload. An empty or unsuccessful response
    /// from the real client carries `Value::Null`.
    async fn call(&self, request: HttpRequest) -> Result<(u16, Value), BoxError>;

    /// Ask for the status alone. A health endpoint need not return JSON.
    async fn status(&self, request: HttpRequest) -> Result<u16, BoxError> {
        Ok(self.call(request).await?.0)
    }

    /// Require a 2xx response or return a [`HttpStatusError`].
    async fn send(&self, request: HttpRequest, service: &'static str) -> Result<Value, BoxError> {
        let (status, body) = self.call(request).await?;
        HttpStatusError::check(service, status)?;
        Ok(body)
    }

    /// A non-2xx health response means the channel is down.
    async fn health(
        &self,
        request: HttpRequest,
        service: &'static str,
    ) -> Result<ChannelHealth, BoxError> {
        let detail = HttpStatusError::check(service, self.status(request).await?)
            .err()
            .map(|err| err.to_string());
        Ok(ChannelHealth {
            ok: detail.is_none(),
            detail,
        })
    }
}

/// A reusable client, with no redirects, a [`PROVIDER_HTTP_TIMEOUT`] total
/// deadline and a 1 MiB JSON limit. Enable the `http-client` runtime feature
/// to use it. Without that feature an attempted request returns an error,
/// while injected transports remain available.
#[cfg_attr(not(feature = "http-client"), derive(Default))]
pub struct ProviderHttpClient {
    #[cfg(feature = "http-client")]
    client: Result<reqwest::Client, String>,
}

#[cfg(feature = "http-client")]
impl Default for ProviderHttpClient {
    fn default() -> Self {
        Self {
            client: crate::http_client::builder(crate::http_client::DEFAULT)
                .timeout(PROVIDER_HTTP_TIMEOUT)
                .build()
                .map_err(|err| format!("building the provider HTTP client: {err}")),
        }
    }
}

#[cfg(feature = "http-client")]
impl ProviderHttpClient {
    async fn execute(&self, request: HttpRequest) -> Result<reqwest::Response, BoxError> {
        let client = self.client.as_ref().map_err(Clone::clone)?;
        let mut req = client.request(
            http::Method::from_bytes(request.method.as_bytes())?,
            request.url,
        );
        for (name, value) in request.headers {
            req = req.header(name, value);
        }
        if !request.body.is_empty() {
            req = req.body(request.body);
        }
        Ok(req.send().await.map_err(reqwest::Error::without_url)?)
    }
}

#[cfg(feature = "http-client")]
#[async_trait]
impl HttpTransport for ProviderHttpClient {
    async fn call(&self, request: HttpRequest) -> Result<(u16, Value), BoxError> {
        let response = self.execute(request).await?;
        let status = response.status();
        if !status.is_success() {
            return Ok((status.as_u16(), Value::Null));
        }
        let bytes = crate::http_client::DEFAULT
            .read(response)
            .await
            .map_err(|err| match err {
                crate::http_client::ReadError::Read(err) => {
                    crate::http_client::ReadError::Read(err.without_url())
                }
                other => other,
            })?;
        let body = if bytes.is_empty() {
            Value::Null
        } else {
            serde_json::from_slice(&bytes)?
        };
        Ok((status.as_u16(), body))
    }

    async fn status(&self, request: HttpRequest) -> Result<u16, BoxError> {
        Ok(self.execute(request).await?.status().as_u16())
    }
}

#[cfg(not(feature = "http-client"))]
#[async_trait]
impl HttpTransport for ProviderHttpClient {
    async fn call(&self, _request: HttpRequest) -> Result<(u16, Value), BoxError> {
        Err("provider HTTP requires the http-client feature or an injected transport".into())
    }
}

/// A recording stub's reply to request number `sequence`, starting at 1.
pub trait HttpResponder: Send + Sync {
    fn reply(&self, request: &HttpRequest, sequence: usize) -> (u16, Value);
}

impl<F: Fn(&HttpRequest, usize) -> (u16, Value) + Send + Sync> HttpResponder for F {
    fn reply(&self, request: &HttpRequest, sequence: usize) -> (u16, Value) {
        self(request, sequence)
    }
}

/// A local transport that records requests and answers them without I/O.
/// Use only with test credentials. [`Self::sent`] includes the actual headers.
#[derive(Default)]
pub struct RecordingHttp<R> {
    requests: Mutex<Vec<HttpRequest>>,
    pub responder: R,
}

impl<R: Fn(&HttpRequest, usize) -> (u16, Value) + Send + Sync> RecordingHttp<R> {
    pub fn new(responder: R) -> Self {
        Self {
            requests: Mutex::default(),
            responder,
        }
    }
}

impl<R> RecordingHttp<R> {
    /// A snapshot of the requests, oldest first.
    pub fn sent(&self) -> Vec<HttpRequest> {
        self.requests
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .clone()
    }
}

#[async_trait]
impl<R: HttpResponder> HttpTransport for RecordingHttp<R> {
    async fn call(&self, request: HttpRequest) -> Result<(u16, Value), BoxError> {
        let sequence = {
            let mut sent = self
                .requests
                .lock()
                .unwrap_or_else(std::sync::PoisonError::into_inner);
            sent.push(request.clone());
            sent.len()
        };
        Ok(self.responder.reply(&request, sequence))
    }
}

/// Verify exactly 64 lowercase hexadecimal digits over the original
/// callback body with a nonempty secret. AWS-LC verifies the decoded tag in constant time.
pub fn verify_hmac_sha256_hex(secret: &str, body: &str, signature: &str) -> bool {
    if secret.is_empty()
        || signature.len() != 64
        || !signature
            .bytes()
            .all(|c| c.is_ascii_digit() || (b'a'..=b'f').contains(&c))
    {
        return false;
    }
    let mut tag = [0; 32];
    for (i, byte) in tag.iter_mut().enumerate() {
        // All boundaries are ASCII after the check above.
        let Ok(value) = u8::from_str_radix(&signature[2 * i..2 * i + 2], 16) else {
            return false;
        };
        *byte = value;
    }
    let key = hmac::Key::new(hmac::HMAC_SHA256, secret.as_bytes());
    hmac::verify(&key, body.as_bytes(), &tag).is_ok()
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn callbacks_require_lowercase_hex_over_the_exact_body() {
        // RFC 4231 test case 2.
        let signature = "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843";
        let body = "what do ya want for nothing?";
        assert!(verify_hmac_sha256_hex("Jefe", body, signature));
        for invalid in [
            "",
            &signature[1..],
            &signature.to_uppercase(),
            &format!("+f{}", &signature[2..]),
            &format!("0{}", &signature[1..]),
        ] {
            assert!(!verify_hmac_sha256_hex("Jefe", body, invalid));
        }
        // Valid tag under the empty key, which is not a configured secret.
        assert!(!verify_hmac_sha256_hex(
            "",
            "",
            "b613679a0814d9ec772f95d778c35fc5ff1697c493715653c6c712144292c5ad",
        ));
        assert!(!verify_hmac_sha256_hex(
            "Jefe",
            &format!("{body}\n"),
            signature
        ));
    }

    #[test]
    fn callback_times_reject_invalid_dates_and_keep_legacy_epoch_seconds() {
        use crate::providers::callback_time;
        use std::time::UNIX_EPOCH;
        assert_eq!(
            callback_time(&json!(42)).unwrap(),
            UNIX_EPOCH + Duration::from_secs(42)
        );
        assert_eq!(
            callback_time(&json!("1970-01-01T01:00:00+01:00")).unwrap(),
            UNIX_EPOCH
        );
        for malformed in [Value::Null, json!("2026-02-30T12:00:00Z"), json!(u64::MAX)] {
            assert!(callback_time(&malformed).is_err());
        }
    }

    fn request() -> HttpRequest {
        HttpRequest {
            method: "GET".into(),
            url: "https://provider.invalid/?token=secret".into(),
            headers: BTreeMap::from([("authorization".into(), "Bearer secret".into())]),
            body: String::new(),
        }
    }

    #[tokio::test]
    async fn recorder_orders_calls_and_preserves_status_errors_without_secrets() {
        let transport = RecordingHttp::new(|_, n| match n {
            1 => (201, json!({"id": "one"})),
            2 => (204, Value::Null),
            _ => (503, json!({"message": "secret"})),
        });
        assert_eq!(
            transport.send(request(), "test").await.unwrap()["id"],
            "one"
        );
        assert!(transport.health(request(), "test").await.unwrap().ok);
        let error = transport.send(request(), "test").await.unwrap_err();
        assert_eq!(error.downcast_ref::<HttpStatusError>().unwrap().status, 503);
        assert_eq!(error.to_string(), "test answered 503");
        assert_eq!(
            transport
                .health(request(), "test")
                .await
                .unwrap()
                .detail
                .as_deref(),
            Some("test answered 503")
        );
        assert_eq!(transport.sent(), vec![request(); 4]);
        assert!(!format!("{:?}", transport.sent()).contains("secret"));
    }

    #[cfg(not(feature = "http-client"))]
    #[tokio::test]
    async fn no_network_feature_requires_an_override() {
        let error = ProviderHttpClient::default()
            .call(request())
            .await
            .unwrap_err();
        assert!(error.to_string().contains("http-client"));
    }

    #[cfg(feature = "http-client")]
    mod client {
        use super::*;
        use tokio::io::{AsyncReadExt, AsyncWriteExt};
        use tokio::net::TcpListener;

        async fn local() -> (TcpListener, HttpRequest) {
            let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
            let url = format!("http://{}/?token=secret", listener.local_addr().unwrap());
            (listener, HttpRequest { url, ..request() })
        }

        async fn response(reply: &'static str) -> HttpRequest {
            let (listener, request) = local().await;
            tokio::spawn(async move {
                let (mut socket, _) = listener.accept().await.unwrap();
                let mut headers = Vec::new();
                while !headers.ends_with(b"\r\n\r\n") {
                    assert!(headers.len() < 1024);
                    headers.push(socket.read_u8().await.unwrap());
                }
                socket.write_all(reply.as_bytes()).await.unwrap();
            });
            request
        }

        #[tokio::test]
        async fn status_body_limits_and_redirects_are_enforced() {
            let client = ProviderHttpClient::default();
            let accepted = response("HTTP/1.1 202 Accepted\r\nContent-Length: 4\r\n\r\ntrue").await;
            assert_eq!(client.send(accepted, "service").await.unwrap(), json!(true));
            let health = response("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok").await;
            assert!(client.health(health, "relay").await.unwrap().ok);
            let redirect = response(
                "HTTP/1.1 302 Found\r\nLocation: /forbidden\r\nContent-Length: 2\r\n\r\nno",
            )
            .await;
            let err = client.send(redirect, "relay").await.unwrap_err();
            assert_eq!(err.downcast_ref::<HttpStatusError>().unwrap().status, 302);
            let large = response("HTTP/1.1 200 OK\r\nContent-Length: 1048577\r\n\r\n").await;
            let err = client.send(large, "relay").await.unwrap_err();
            assert_eq!(err.to_string(), "the answer is too large");
        }

        #[tokio::test]
        async fn client_times_out_without_exposing_url() {
            let (listener, request) = local().await;
            let client = ProviderHttpClient::default();
            let pending = tokio::spawn(async move { client.call(request).await });
            let (mut socket, _) = tokio::time::timeout(Duration::from_secs(5), listener.accept())
                .await
                .unwrap()
                .unwrap();
            let mut header = [0; 3];
            socket.read_exact(&mut header).await.unwrap();
            tokio::time::pause();
            tokio::time::advance(Duration::from_secs(15)).await;
            tokio::task::yield_now().await;
            assert!(
                !pending.is_finished(),
                "provider timeouts exceed the standard HTTP client's 10 seconds"
            );
            tokio::time::advance(Duration::from_secs(16)).await;
            let err = tokio::time::timeout(Duration::from_secs(1), pending)
                .await
                .unwrap()
                .unwrap()
                .unwrap_err();
            assert!(err.downcast_ref::<reqwest::Error>().unwrap().is_timeout());
            assert!(!err.to_string().contains("secret"));
        }
    }
}
