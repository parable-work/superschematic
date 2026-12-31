use reqwest::header::{
    HeaderMap, HeaderName, HeaderValue, ACCEPT, AUTHORIZATION, CONTENT_LENGTH, CONTENT_TYPE, RETRY_AFTER,
};
use reqwest::{Method, Url};
use serde::de::DeserializeOwned;
use serde_json::Value;
use std::future::Future;
use std::pin::Pin;
use std::sync::{Arc, RwLock};
use std::time::{Duration, SystemTime};

use crate::errors::SDKError;
use crate::runtime::{BinaryStream, MultipartBody, RequestInterceptor, RequestOptions};

/// How long the client keeps an idle connection for reuse, until a server
/// states a shorter time. reqwest keeps one for 90 seconds by default,
/// longer than many servers do: a server closes a connection that was idle
/// for its own idle timeout, and a request the client writes to the
/// connection at that moment fails with "error sending request".
///
/// A server states its idle timeout in the `Keep-Alive: timeout=N` header
/// of an HTTP/1 response, as a generated TypeScript server does, and a Go
/// server whose `http.Server` has one. The client then keeps an idle
/// connection for half of N, and never longer than this value
/// ([`HttpClient::pool_idle_timeout`]).
pub const POOL_IDLE_TIMEOUT: Duration = Duration::from_secs(30);

/// How long an attempt of a call may take when neither
/// `RequestOptions::timeout_ms`, nor [`ClientConfig::timeout_ms`], nor the
/// operation says it.
pub const DEFAULT_TIMEOUT: Duration = Duration::from_secs(30);

/// How much longer than the timeout the client waits for a configured
/// [`Transport`] and its body. reqwest ends its own requests in time, so the
/// error of one that hands the request on to it comes first, and says more.
const TRANSPORT_GRACE: Duration = Duration::from_millis(50);

/// How many times a call is sent again after a 429 unless
/// [`ClientConfig::max_rate_limit_retries`] says otherwise, as in the Go and
/// Python SDKs.
pub const DEFAULT_RATE_LIMIT_RETRIES: u32 = 3;

/// The longest wait before a call is sent again after a 429, whatever its
/// `Retry-After` asks.
pub const MAX_RATE_LIMIT_WAIT: Duration = Duration::from_secs(300);

/// Sees the data of each successful JSON response, out of its envelope,
/// before it is decoded into the method's type.
pub type JsonResponseObserver = Arc<dyn Fn(&Value) + Send + Sync>;

/// Sees the status and the headers of every response, before its body is
/// read: an error's and each send's of a call that is sent again among
/// them. A caller reads from it what no method returns, a `Retry-After`
/// or a header of the server's own.
pub type ResponseObserver = Arc<dyn Fn(u16, &HeaderMap) + Send + Sync>;

pub type TokenProviderFuture = Pin<Box<dyn Future<Output = Result<Option<String>, SDKError>> + Send>>;
pub type TokenProvider = Arc<dyn Fn() -> TokenProviderFuture + Send + Sync>;

/// Outgoing request metadata passed to a [`RequestSigner`] callback (#929).
#[derive(Clone, Debug)]
pub struct SignRequestInput {
    pub method: String,
    pub url: String,
    pub host: String,
    pub path_and_query: String,
    pub body: Vec<u8>,
}

pub type RequestSignerFuture =
    Pin<Box<dyn Future<Output = Result<Vec<(String, String)>, SDKError>> + Send>>;
/// Provider-neutral request signer returning headers to attach to every
/// outgoing request (#929).
pub type RequestSigner = Arc<dyn Fn(SignRequestInput) -> RequestSignerFuture + Send + Sync>;

pub type RefreshTokenFuture = Pin<Box<dyn Future<Output = Result<String, SDKError>> + Send>>;
pub type RefreshTokenCallback = Arc<dyn Fn() -> RefreshTokenFuture + Send + Sync>;

pub type ServiceTokenFuture = Pin<Box<dyn Future<Output = Result<String, String>> + Send>>;
/// Returns the calling service's credential; `fresh` asks for a new token
/// rather than a cached one. The HTTP runtime's credential sources have this
/// shape.
pub type ServiceTokenSource = Arc<dyn Fn(bool) -> ServiceTokenFuture + Send + Sync>;

pub type TransportFuture =
    Pin<Box<dyn Future<Output = Result<reqwest::Response, reqwest::Error>> + Send>>;
/// Sends each request the client builds, in place of
/// `reqwest::Client::execute`. A stack deployable's trace export sends each
/// call in a client span and carries its trace context (D67), as Go's
/// `Transport` and TypeScript's `fetch` do. The HTTP runtime's
/// `telemetry::transport` has this shape.
pub type Transport = Arc<dyn Fn(reqwest::Client, reqwest::Request) -> TransportFuture + Send + Sync>;

/// The calling service's own credential, beside the end user's (D37). The
/// client sends `Bearer <token>` in each header on every request. A 401
/// whose problem code is `service_unauthorized` asks `token(true)` for a
/// fresh token once and retries, without the end-user refresh; any other
/// 401 never asks this source.
#[derive(Clone)]
pub struct ServiceCredential {
    pub token: ServiceTokenSource,
    /// Headers that carry the token; empty means `Service-Authorization`
    /// alone.
    pub headers: Vec<String>,
}

impl ServiceCredential {
    /// A credential sent in `Service-Authorization`.
    pub fn new(token: ServiceTokenSource) -> Self {
        Self {
            token,
            headers: vec!["Service-Authorization".to_string()],
        }
    }
}

/// The application an SDK runs in, as it names itself to the API (D143):
/// a command-line client, a desktop app. `name` is letters, digits, `.`,
/// `_` and `-`, starting with a letter or a digit, 64 characters at most.
/// `version` is the application's own version, a semantic version such as
/// `0.5.0` for the API to compare it; any other version is sent and never
/// refused.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ClientIdentity {
    pub name: String,
    pub version: String,
}

impl ClientIdentity {
    pub fn new(name: impl Into<String>, version: impl Into<String>) -> Self {
        Self {
            name: name.into(),
            version: version.into(),
        }
    }

    /// The `X-Client-Version` header of the client, `<name>/<version>`. A
    /// name or a version the header cannot carry is a config error, so a
    /// typo is found where the SDK is built.
    fn header(&self) -> Result<HeaderValue, SDKError> {
        let starts = |text: &str| text.bytes().next().is_some_and(|byte| byte.is_ascii_alphanumeric());
        let holds = |text: &str, others: &[u8]| {
            text.bytes().all(|byte| byte.is_ascii_alphanumeric() || others.contains(&byte))
        };
        if !starts(&self.name) || self.name.len() > 64 || !holds(&self.name, b"._-") {
            return Err(SDKError::config(format!(
                "client.name {:?} must start with a letter or a digit and hold letters, digits, '.', '_' and '-', 64 characters at most",
                self.name
            )));
        }
        if !starts(&self.version) || self.version.len() > 128 || !holds(&self.version, b".+_-") {
            return Err(SDKError::config(format!(
                "client.version {:?} must start with a letter or a digit and hold letters, digits, '.', '+', '_' and '-', 128 characters at most",
                self.version
            )));
        }
        HeaderValue::from_str(&format!("{}/{}", self.name, self.version))
            .map_err(|err| SDKError::config(format!("invalid client: {err}")))
    }
}

#[derive(Clone, Default)]
pub struct ClientConfig {
    pub base_url: String,
    /// How long an attempt of a call may take: until the last byte of its
    /// answer, or, for a stream or an export, until the response headers.
    /// `None` is [`DEFAULT_TIMEOUT`], and five seconds more than the
    /// operation's `@timeout` when that is longer.
    pub timeout_ms: Option<u64>,
    pub auth_token: Option<String>,
    pub auth_token_provider: Option<TokenProvider>,
    pub refresh_auth_token: Option<RefreshTokenCallback>,
    pub auth_header: Option<String>,
    /// Optional provider-neutral request signer called on every outgoing
    /// request with its method, full URL, host, path+query, and raw body (#929).
    pub request_signer: Option<RequestSigner>,
    pub service_credential: Option<ServiceCredential>,
    /// The client this SDK runs in (D143): every call then sends
    /// `X-Client-Version: <name>/<version>`, and an API that lists the
    /// client answers a version under its minimum with an error whose
    /// [`SDKError::client_too_old`] holds the minimum. `None` sends no such
    /// header.
    pub client: Option<ClientIdentity>,
    /// Optional config-level interceptor applied to every outgoing request
    /// after the auth header is attached. Use for header injection that is
    /// constant for the lifetime of the SDK (eg. service identity, scope
    /// routing, tracing baggage). Per-call dynamic headers should use
    /// [`RequestOptions::request_hook`] instead.
    pub request_interceptor: Option<RequestInterceptor>,
    /// Sends each request in place of the client's own `execute`; see
    /// [`Transport`].
    pub transport: Option<Transport>,
    /// How many times a call is sent again after a 429. `None` is
    /// [`DEFAULT_RATE_LIMIT_RETRIES`]; `Some(0)` returns the first 429.
    pub max_rate_limit_retries: Option<u32>,
}

impl ClientConfig {
    /// Config carrying only the fields every service consumer sets: base
    /// URL, optional service auth token, optional timeout. The remaining
    /// auth customization hooks stay at their defaults.
    pub fn with_base_url(
        base_url: impl Into<String>,
        auth_token: Option<String>,
        timeout_ms: Option<u64>,
    ) -> Self {
        Self {
            base_url: base_url.into(),
            timeout_ms,
            auth_token,
            ..Default::default()
        }
    }
}

/// The SDK's client. It is one `Arc` of its state, so it is a pointer's
/// size and a clone of it is cheap: the SDK and each of its namespaces hold
/// one, and a future that holds the SDK holds a pointer per namespace, not
/// a copy of the client's state. Its methods read the state through
/// `Deref`.
#[derive(Clone)]
pub struct HttpClient {
    inner: Arc<HttpClientInner>,
}

impl std::ops::Deref for HttpClient {
    type Target = HttpClientInner;

    fn deref(&self) -> &HttpClientInner {
        &self.inner
    }
}

/// The state an [`HttpClient`] shares among its clones. Its fields are
/// private; it is public only as the client's `Deref` target.
#[doc(hidden)]
#[derive(Clone)]
pub struct HttpClientInner {
    /// The reqwest client and its idle time, which every clone of this
    /// client shares.
    pool: Arc<RwLock<ConnectionPool>>,
    /// What the pool's reqwest client is built with again when its idle
    /// time changes.
    follow_redirects: bool,
    /// `ClientConfig::timeout_ms`.
    timeout: Option<Duration>,
    base_url: Url,
    auth: Arc<AuthState>,
    request_signer: Option<RequestSigner>,
    service: Option<Arc<ServiceState>>,
    request_interceptor: Option<RequestInterceptor>,
    transport: Option<Transport>,
    /// The `X-Client-Version` every call sends (D143).
    client_version: Option<HeaderValue>,
    max_rate_limit_retries: u32,
    json_response_observer: Option<JsonResponseObserver>,
    response_observer: Option<ResponseObserver>,
}

/// The reqwest client and the idle time its connection pool was built with.
/// reqwest fixes the idle time when it builds a client, so a new idle time
/// is a new client.
struct ConnectionPool {
    client: reqwest::Client,
    idle_timeout: Duration,
}

/// The client has no timeout: `build_request` and `request_stream` give each
/// attempt its own.
fn build_client(pool_idle_timeout: Duration, follow_redirects: bool) -> reqwest::Result<reqwest::Client> {
    let redirects = if follow_redirects {
        reqwest::redirect::Policy::default()
    } else {
        reqwest::redirect::Policy::none()
    };
    reqwest::Client::builder()
        .pool_idle_timeout(pool_idle_timeout)
        .redirect(redirects)
        .build()
}

/// The `timeout` parameter of a `Keep-Alive` response header, such as
/// `Keep-Alive: timeout=60, max=100`: how long the server keeps an idle
/// connection. `None` when the header states no timeout of 1 second or
/// more.
fn keep_alive_timeout(headers: &HeaderMap) -> Option<Duration> {
    for value in headers.get_all("keep-alive") {
        let Ok(value) = value.to_str() else {
            continue;
        };
        for parameter in value.split(',') {
            let Some((name, seconds)) = parameter.split_once('=') else {
                continue;
            };
            if !name.trim().eq_ignore_ascii_case("timeout") {
                continue;
            }
            let seconds: u64 = seconds.trim().trim_matches('"').parse().ok()?;
            return (seconds >= 1).then_some(Duration::from_secs(seconds));
        }
    }
    None
}

struct AuthState {
    token: RwLock<Option<String>>,
    token_provider: Option<TokenProvider>,
    refresh_token_callback: Option<RefreshTokenCallback>,
    auth_header: HeaderName,
}

struct ServiceState {
    token: ServiceTokenSource,
    headers: Vec<HeaderName>,
}

/// When an attempt that a configured [`Transport`] sends is over.
#[derive(Clone, Copy)]
struct Ends {
    at: tokio::time::Instant,
    timeout: Duration,
}

/// Waits for a part of an attempt, unless the attempt is over first.
async fn before<T>(
    ends: Option<Ends>,
    part: impl Future<Output = Result<T, reqwest::Error>>,
) -> Result<T, SDKError> {
    let Some(ends) = ends else {
        return part.await.map_err(SDKError::from);
    };
    match tokio::time::timeout_at(ends.at, part).await {
        Ok(answer) => answer.map_err(SDKError::from),
        Err(_) => Err(SDKError::Timeout(ends.timeout)),
    }
}

/// A response whose body is still to be read. reqwest ends the body of its own
/// request in time, and `ends` that of a configured [`Transport`]'s.
struct Answer {
    response: reqwest::Response,
    ends: Option<Ends>,
}

/// A response read whole.
struct ResponseText {
    status: reqwest::StatusCode,
    headers: HeaderMap,
    body: String,
}

impl ResponseText {
    async fn read(answer: Answer) -> Result<Self, SDKError> {
        let Answer { response, ends } = answer;
        let status = response.status();
        let headers = response.headers().clone();
        let body = before(ends, response.text()).await?;
        Ok(Self {
            status,
            headers,
            body,
        })
    }
}

/// The retries one call has spent: at most one end-user refresh, at most
/// one fresh service credential, and the sends after a 429.
#[derive(Default)]
struct Retries {
    user_refreshed: bool,
    service_retried: bool,
    /// Ask the service credential source for a fresh token on this attempt.
    fresh_service_token: bool,
    /// How many times the call was sent again after a 429.
    rate_limited: u32,
}

impl HttpClient {
    pub fn new(config: ClientConfig) -> Result<Self, SDKError> {
        Self::build(config, true)
    }

    /// A client that follows no redirect, so a 3xx is the call's error. For
    /// a caller whose requests carry a credential that must reach no host
    /// but the one `base_url` names.
    pub fn new_without_redirects(config: ClientConfig) -> Result<Self, SDKError> {
        Self::build(config, false)
    }

    fn build(config: ClientConfig, follow_redirects: bool) -> Result<Self, SDKError> {
        let base_url = config.base_url.trim();
        if base_url.is_empty() {
            return Err(SDKError::config("base_url is required"));
        }

        let normalized = base_url.trim_end_matches('/');
        let parsed_base_url = Url::parse(normalized)
            .map_err(|err| SDKError::config(format!("invalid base_url: {err}")))?;

        let client = build_client(POOL_IDLE_TIMEOUT, follow_redirects)
            .map_err(|err| SDKError::request(format!("failed to build http client: {err}")))?;

        let auth_header_raw = config
            .auth_header
            .unwrap_or_else(|| "Authorization".to_string());
        let auth_header = HeaderName::from_bytes(auth_header_raw.as_bytes()).map_err(|err| {
            SDKError::config(format!("invalid auth_header value {auth_header_raw:?}: {err}"))
        })?;

        let service = match config.service_credential {
            Some(credential) => {
                let names = if credential.headers.is_empty() {
                    vec!["Service-Authorization".to_string()]
                } else {
                    credential.headers
                };
                let headers = names
                    .iter()
                    .map(|name| {
                        HeaderName::from_bytes(name.as_bytes()).map_err(|err| {
                            SDKError::config(format!(
                                "invalid service_credential header {name:?}: {err}"
                            ))
                        })
                    })
                    .collect::<Result<Vec<_>, _>>()?;
                Some(Arc::new(ServiceState {
                    token: credential.token,
                    headers,
                }))
            }
            None => None,
        };
        let client_version = config.client.as_ref().map(ClientIdentity::header).transpose()?;

        Ok(Self {
            inner: Arc::new(HttpClientInner {
                pool: Arc::new(RwLock::new(ConnectionPool {
                    client,
                    idle_timeout: POOL_IDLE_TIMEOUT,
                })),
                follow_redirects,
                timeout: config.timeout_ms.map(Duration::from_millis),
                base_url: parsed_base_url,
                auth: Arc::new(AuthState {
                    token: RwLock::new(config.auth_token),
                    token_provider: config.auth_token_provider,
                    refresh_token_callback: config.refresh_auth_token,
                    auth_header,
                }),
                request_signer: config.request_signer,
                service,
                request_interceptor: config.request_interceptor,
                transport: config.transport,
                client_version,
                max_rate_limit_retries: config
                    .max_rate_limit_retries
                    .unwrap_or(DEFAULT_RATE_LIMIT_RETRIES),
                json_response_observer: None,
                response_observer: None,
            }),
        })
    }

    /// This client with another count of sends after a 429. The SDK's
    /// `with_max_rate_limit_retries` gives it to every namespace.
    pub(crate) fn with_max_rate_limit_retries(&self, retries: u32) -> Self {
        let mut inner = HttpClientInner::clone(&self.inner);
        inner.max_rate_limit_retries = retries;
        Self {
            inner: Arc::new(inner),
        }
    }

    /// This client with `observer` seeing each successful JSON response.
    /// The SDK's `with_json_response_observer` gives it to every namespace.
    pub(crate) fn with_json_response_observer(&self, observer: JsonResponseObserver) -> Self {
        let mut inner = HttpClientInner::clone(&self.inner);
        inner.json_response_observer = Some(observer);
        Self {
            inner: Arc::new(inner),
        }
    }

    /// This client with `observer` seeing every response's status and
    /// headers. The SDK's `with_response_observer` gives it to every
    /// namespace.
    pub(crate) fn with_response_observer(&self, observer: ResponseObserver) -> Self {
        let mut inner = HttpClientInner::clone(&self.inner);
        inner.response_observer = Some(observer);
        Self {
            inner: Arc::new(inner),
        }
    }

    /// How long the client keeps an idle connection now:
    /// [`POOL_IDLE_TIMEOUT`], or half of the shortest idle timeout a server
    /// has stated when that is less. Every clone of this client, and every
    /// SDK made from one with a `with_` method, shares it.
    pub fn pool_idle_timeout(&self) -> Duration {
        self.pool
            .read()
            .unwrap_or_else(|poisoned| poisoned.into_inner())
            .idle_timeout
    }

    /// The reqwest client of the current connection pool.
    fn reqwest_client(&self) -> reqwest::Client {
        self.pool
            .read()
            .unwrap_or_else(|poisoned| poisoned.into_inner())
            .client
            .clone()
    }

    /// Lowers the pool's idle time to half of the time the server states in
    /// the `Keep-Alive: timeout=N` header of a response, so the client drops
    /// an idle connection before the server closes it, with no setting on
    /// the caller's side. The time only goes down: two servers behind one
    /// name can state different times while a release rolls out, and the
    /// shorter one is safe for both. The new pool has the client's redirect
    /// rule. A request in flight ends on the pool it started on. HTTP/2 has
    /// no such header.
    fn follow_keep_alive(&self, version: reqwest::Version, headers: &HeaderMap) {
        if !matches!(version, reqwest::Version::HTTP_10 | reqwest::Version::HTTP_11) {
            return;
        }
        let Some(stated) = keep_alive_timeout(headers) else {
            return;
        };
        let idle_timeout = stated / 2;
        if idle_timeout >= self.pool_idle_timeout() {
            return;
        }
        // A client that cannot be built leaves the current pool in use.
        let Ok(client) = build_client(idle_timeout, self.follow_redirects) else {
            return;
        };
        let mut pool = self
            .pool
            .write()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        if idle_timeout < pool.idle_timeout {
            *pool = ConnectionPool {
                client,
                idle_timeout,
            };
        }
    }

    pub fn set_token(&self, token: impl Into<String>) {
        let mut auth_token = self
            .auth
            .token
            .write()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        *auth_token = Some(token.into());
    }

    pub fn clear_token(&self) {
        let mut auth_token = self
            .auth
            .token
            .write()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        *auth_token = None;
    }

    pub async fn request_json<T>(
        &self,
        method: &str,
        path: &str,
        query: &[(String, String)],
        body: Option<Value>,
        request_options: Option<&RequestOptions>,
    ) -> Result<T, SDKError>
    where
        T: DeserializeOwned,
    {
        let response = self
            .send_json_with_refresh(method, path, query, body, request_options, None)
            .await?;
        self.decode_response(response)
    }

    /// `request_json` for a call to an @idempotent operation (D140): every
    /// send of the call, a retry after a refreshed credential among them,
    /// carries `Idempotency-Key: <idempotency_key>`.
    pub async fn request_json_idempotent<T>(
        &self,
        method: &str,
        path: &str,
        query: &[(String, String)],
        body: Option<Value>,
        request_options: Option<&RequestOptions>,
        idempotency_key: &str,
    ) -> Result<T, SDKError>
    where
        T: DeserializeOwned,
    {
        let response = self
            .send_json_with_refresh(method, path, query, body, request_options, Some(idempotency_key))
            .await?;
        self.decode_response(response)
    }

    /// Sends a request whose success body is a stream of `content_type`, an
    /// `@httpBinaryStream` operation's (D167), and returns the body unread.
    /// It asks for the media type or a problem in `Accept`. A refusal is the
    /// `SDKError::Api` that `request_json` returns, after the same retries; a
    /// success of another media type is `SDKError::Contract`. The timeout of
    /// the call ends with the response headers, `SDKError::Timeout`, and only
    /// dropping the stream ends the rest.
    pub async fn request_stream(
        &self,
        method: &str,
        path: &str,
        query: &[(String, String)],
        body: Option<Value>,
        content_type: &str,
        request_options: Option<&RequestOptions>,
    ) -> Result<BinaryStream, SDKError> {
        let accept = format!("{content_type}, application/problem+json");
        let timeout = request_options
            .and_then(|options| options.timeout_ms)
            .map_or_else(|| self.attempt_timeout(), Duration::from_millis);
        let mut retries = Retries::default();
        loop {
            let request = self
                .build_request(method, path, query, request_options, retries.fresh_service_token, true)
                .await?;
            let request = json_body(request, method, body.clone());
            let attempt = async {
                let answer = self.send(request.header(ACCEPT, accept.as_str())).await?;
                if answer.response.status().is_success() {
                    return Ok(Ok(answer.response));
                }
                // A refusal is no stream: it is read whole within the timeout.
                ResponseText::read(answer).await.map(Err)
            };
            let answer = match tokio::time::timeout(timeout, attempt).await {
                Ok(answer) => answer?,
                Err(_) => return Err(SDKError::Timeout(timeout)),
            };
            let response = match answer {
                Ok(response) => response,
                Err(refusal) => {
                    if !self.retry(&refusal, &mut retries, request_options).await? {
                        return Err(SDKError::api(refusal.status.as_u16(), &refusal.headers, &refusal.body));
                    }
                    continue;
                }
            };
            let received = response
                .headers()
                .get(CONTENT_TYPE)
                .and_then(|value| value.to_str().ok())
                .unwrap_or("")
                .to_string();
            let media_type = received.split(';').next().unwrap_or("").trim().to_ascii_lowercase();
            if media_type != content_type {
                let received = if received.is_empty() { "no content type" } else { received.as_str() };
                return Err(SDKError::contract(format!(
                    "SDK contract error: expected {content_type} in streamed success response, got {received}"
                )));
            }
            return Ok(BinaryStream {
                content_type: content_type.to_string(),
                response,
            });
        }
    }

    pub async fn request_multipart<T>(
        &self,
        method: &str,
        path: &str,
        query: &[(String, String)],
        body: MultipartBody,
        request_options: Option<&RequestOptions>,
    ) -> Result<T, SDKError>
    where
        T: DeserializeOwned,
    {
        let response = self
            .send_multipart_with_refresh(method, path, query, body, request_options)
            .await?;
        self.decode_response(response)
    }

    async fn send_json_with_refresh(
        &self,
        method: &str,
        path: &str,
        query: &[(String, String)],
        body: Option<Value>,
        request_options: Option<&RequestOptions>,
        idempotency_key: Option<&str>,
    ) -> Result<ResponseText, SDKError> {
        let mut retries = Retries::default();
        loop {
            let answer = self
                .send_json_once(
                    method,
                    path,
                    query,
                    body.clone(),
                    request_options,
                    retries.fresh_service_token,
                    idempotency_key,
                )
                .await?;
            let response = ResponseText::read(answer).await?;
            if !self.retry(&response, &mut retries, request_options).await? {
                return Ok(response);
            }
        }
    }

    #[allow(clippy::too_many_arguments)]
    async fn send_json_once(
        &self,
        method: &str,
        path: &str,
        query: &[(String, String)],
        body: Option<Value>,
        request_options: Option<&RequestOptions>,
        fresh_service_token: bool,
        idempotency_key: Option<&str>,
    ) -> Result<Answer, SDKError> {
        let mut request = self
            .build_request(method, path, query, request_options, fresh_service_token, false)
            .await?;
        if let Some(key) = idempotency_key {
            // A call to an @idempotent operation: each send carries the
            // call's one key (D140).
            let key = HeaderValue::from_str(key).map_err(|_| {
                SDKError::config("idempotency_key is 1 to 255 printable ASCII characters")
            })?;
            request = request.header("idempotency-key", key);
        }
        self.send(json_body(request, method, body)).await
    }

    /// Sends a request through the configured [`Transport`], or the
    /// client's own `send` without one, follows the idle timeout the
    /// response states, and shows the response to the response observer.
    /// The transport is handed the reqwest client the request was built on,
    /// the pool's at that time.
    async fn send(&self, request: reqwest::RequestBuilder) -> Result<Answer, SDKError> {
        let (client, request) = request.build_split();
        let mut built_request = request.map_err(SDKError::from)?;
        if let Some(signer) = &self.request_signer {
            if !built_request.headers().contains_key(AUTHORIZATION) {
                let method = built_request.method().as_str().to_string();
                let url_str = built_request.url().to_string();
                let host = built_request.url().authority().to_ascii_lowercase();
                let path_and_query = match built_request.url().query() {
                    Some(q) => format!("{}?{q}", built_request.url().path()),
                    None => built_request.url().path().to_string(),
                };
                let body = built_request
                    .body()
                    .and_then(|b| b.as_bytes())
                    .map(|b| b.to_vec())
                    .unwrap_or_default();
                let signed_headers = signer(SignRequestInput {
                    method,
                    url: url_str,
                    host,
                    path_and_query,
                    body,
                })
                .await?;
                for (name, value) in signed_headers {
                    let hn = HeaderName::from_bytes(name.as_bytes()).map_err(|err| {
                        SDKError::request(format!("invalid signed header name {name:?}: {err}"))
                    })?;
                    let hv = HeaderValue::from_str(&value).map_err(|err| {
                        SDKError::request(format!(
                            "invalid signed header value for {name:?}: {err}"
                        ))
                    })?;
                    built_request.headers_mut().insert(hn, hv);
                }
            }
        }
        let mut ends = None;
        let response = match &self.transport {
            Some(transport) => {
                // The request of a stream has no timeout: `request_stream` ends
                // it. One that is longer than any clock ends nothing.
                ends = built_request.timeout().copied().and_then(|timeout| {
                    let at = tokio::time::Instant::now().checked_add(timeout + TRANSPORT_GRACE)?;
                    Some(Ends { at, timeout })
                });
                before(ends, transport(client, built_request)).await?
            }
            None => client.execute(built_request).await.map_err(SDKError::from)?,
        };
        self.follow_keep_alive(response.version(), response.headers());
        if let Some(observer) = &self.response_observer {
            observer(response.status().as_u16(), response.headers());
        }
        Ok(Answer { response, ends })
    }

    async fn send_multipart_with_refresh(
        &self,
        method: &str,
        path: &str,
        query: &[(String, String)],
        body: MultipartBody,
        request_options: Option<&RequestOptions>,
    ) -> Result<ResponseText, SDKError> {
        let mut retries = Retries::default();
        loop {
            let answer = self
                .send_multipart_once(
                    method,
                    path,
                    query,
                    body.clone(),
                    request_options,
                    retries.fresh_service_token,
                )
                .await?;
            let response = ResponseText::read(answer).await?;
            if !self.retry(&response, &mut retries, request_options).await? {
                return Ok(response);
            }
        }
    }

    async fn send_multipart_once(
        &self,
        method: &str,
        path: &str,
        query: &[(String, String)],
        body: MultipartBody,
        request_options: Option<&RequestOptions>,
        fresh_service_token: bool,
    ) -> Result<Answer, SDKError> {
        let mut request = self
            .build_request(method, path, query, request_options, fresh_service_token, false)
            .await?;
        let mut form = reqwest::multipart::Form::new();

        if let Some(json_data) = body.json_data {
            let serialized = serde_json::to_string(&json_data)?;
            form = form.text("data", serialized);
        }

        for (field_name, file) in body.files {
            let mut part = reqwest::multipart::Part::bytes(file.bytes).file_name(file.filename);
            if let Some(content_type) = file.content_type {
                part = part
                    .mime_str(&content_type)
                    .map_err(|err| SDKError::request(format!("invalid content type: {err}")))?;
            }
            form = form.part(field_name, part);
        }

        request = request.multipart(form);
        self.send(request).await
    }

    /// Whether a response is retried, spending the retry: a 401 whose code
    /// is `service_unauthorized` asks the service credential source for a
    /// fresh token once and never refreshes the end user; any other 401
    /// refreshes the end user once, unless the call forwards one. A 429 is
    /// sent again after its wait (`rate_limit_wait`), `max_rate_limit_retries`
    /// times at most, counted apart from the 401s. Each send builds its
    /// request again, the body included, and a streamed response is
    /// returned on success alone, so no retry needs a body already read.
    async fn retry(
        &self,
        response: &ResponseText,
        retries: &mut Retries,
        request_options: Option<&RequestOptions>,
    ) -> Result<bool, SDKError> {
        retries.fresh_service_token = false;
        if response.status == reqwest::StatusCode::TOO_MANY_REQUESTS {
            if retries.rate_limited >= self.max_rate_limit_retries {
                return Ok(false);
            }
            tokio::time::sleep(rate_limit_wait(&response.headers, retries.rate_limited)).await;
            retries.rate_limited += 1;
            return Ok(true);
        }
        if response.status != reqwest::StatusCode::UNAUTHORIZED {
            return Ok(false);
        }
        if problem_code(&response.body).as_deref() == Some("service_unauthorized") {
            if self.service.is_none() || retries.service_retried {
                return Ok(false);
            }
            retries.service_retried = true;
            retries.fresh_service_token = true;
            return Ok(true);
        }
        let forwards = request_options.is_some_and(|options| options.forward.is_some());
        if forwards || retries.user_refreshed {
            return Ok(false);
        }
        retries.user_refreshed = true;
        self.refresh_token().await
    }

    /// How long an attempt of a call may take when its options do not say it:
    /// `ClientConfig::timeout_ms`, else 30 seconds.
    fn attempt_timeout(&self) -> Duration {
        self.timeout.unwrap_or(DEFAULT_TIMEOUT)
    }

    /// The request of one attempt, whose timeout holds until the last byte of
    /// the answer. The one of a `stream` ends with the response headers, so
    /// `request_stream` applies it itself.
    async fn build_request(
        &self,
        method: &str,
        path: &str,
        query: &[(String, String)],
        request_options: Option<&RequestOptions>,
        fresh_service_token: bool,
        stream: bool,
    ) -> Result<reqwest::RequestBuilder, SDKError> {
        let parsed_method = Method::from_bytes(method.as_bytes())
            .map_err(|err| SDKError::request(format!("invalid http method {method:?}: {err}")))?;
        let mut url = self.base_url.clone();
        let base_path = self.base_url.path().trim_end_matches('/');
        let endpoint_path = path.strip_prefix('/').unwrap_or(path);
        url.set_path(&format!("{base_path}/{endpoint_path}"));

        let mut request = self.reqwest_client().request(parsed_method, url);
        if !stream {
            request = request.timeout(self.attempt_timeout());
        }
        if !query.is_empty() {
            request = request.query(query);
        }
        if let Some(client_version) = &self.client_version {
            request = request.header("x-client-version", client_version.clone());
        }

        // A forwarded end user replaces the configured auth: its token, or no
        // Authorization when the request being served has no end user.
        match request_options.and_then(|options| options.forward.as_ref()) {
            Some(forward) => {
                if let Some(token) = forward.bearer_token.as_deref() {
                    if !token.trim().is_empty() {
                        request =
                            request.header(AUTHORIZATION, bearer_value("Authorization", token)?);
                    }
                }
            }
            None => {
                if let Some(token) = self.resolve_auth_token().await? {
                    request = self.apply_auth_header(request, &token)?;
                }
            }
        }
        request = self.apply_service_credential(request, fresh_service_token).await?;

        // Config-level interceptor runs before per-call hooks so caller
        // hooks observe (and can override) any default headers injected
        // here. Used for cross-cutting concerns: scope routing, tracing
        // baggage, service identity.
        if let Some(interceptor) = &self.request_interceptor {
            request = interceptor(request);
        }

        if let Some(options) = request_options {
            if let Some(timeout_ms) = options.timeout_ms.filter(|_| !stream) {
                request = request.timeout(Duration::from_millis(timeout_ms));
            }
            if let Some(request_hook) = &options.request_hook {
                request = request_hook(request);
            }
        }

        Ok(request)
    }

    async fn resolve_auth_token(&self) -> Result<Option<String>, SDKError> {
        let current_token = self
            .auth
            .token
            .read()
            .unwrap_or_else(|poisoned| poisoned.into_inner())
            .clone();
        if let Some(token) = current_token {
            if !token.trim().is_empty() {
                return Ok(Some(token));
            }
        }

        // Consult the provider on every resolve, and never write its result into
        // the static slot. Caching it there short-circuits this method for the
        // life of the client, so a provider that mints short-lived credentials
        // would be called exactly once and its token reused past expiry. The Go
        // client has always resolved per call; this keeps the two in step.
        // Providers are expected to do their own caching (a service-token provider's
        // CachedMinter re-mints only inside a refresh margin), so the per-request
        // cost here is a mutex lock rather than a signing operation.
        if let Some(token_provider) = &self.auth.token_provider {
            if let Some(provided_token) = token_provider().await? {
                if !provided_token.trim().is_empty() {
                    return Ok(Some(provided_token));
                }
            }
        }

        Ok(None)
    }

    async fn refresh_token(&self) -> Result<bool, SDKError> {
        let Some(refresh_token_callback) = &self.auth.refresh_token_callback else {
            return Ok(false);
        };

        let refreshed_token = refresh_token_callback().await?;
        if refreshed_token.trim().is_empty() {
            self.clear_token();
            return Ok(false);
        }

        self.set_token(refreshed_token);
        Ok(true)
    }

    /// Sends the service credential, `Bearer <token>`, in each configured
    /// header. `fresh` asks the source for a new token.
    async fn apply_service_credential(
        &self,
        mut request: reqwest::RequestBuilder,
        fresh: bool,
    ) -> Result<reqwest::RequestBuilder, SDKError> {
        let Some(service) = &self.service else {
            return Ok(request);
        };
        let token = (service.token)(fresh)
            .await
            .map_err(|err| SDKError::request(format!("service credential: {err}")))?;
        if token.trim().is_empty() {
            return Ok(request);
        }
        for name in &service.headers {
            request = request.header(name.clone(), bearer_value(name.as_str(), &token)?);
        }
        Ok(request)
    }

    fn apply_auth_header(
        &self,
        request: reqwest::RequestBuilder,
        token: &str,
    ) -> Result<reqwest::RequestBuilder, SDKError> {
        let value = if self.auth.auth_header == AUTHORIZATION {
            format!("Bearer {token}")
        } else {
            token.to_string()
        };
        let header_value = HeaderValue::from_str(&value).map_err(|err| {
            SDKError::request(format!(
                "invalid auth token for header {}: {err}",
                self.auth.auth_header
            ))
        })?;
        Ok(request.header(self.auth.auth_header.clone(), header_value))
    }

    fn decode_response<T>(&self, response: ResponseText) -> Result<T, SDKError>
    where
        T: DeserializeOwned,
    {
        let ResponseText {
            status,
            headers,
            body,
        } = response;
        if !status.is_success() {
            return Err(SDKError::api(status.as_u16(), &headers, &body));
        }

        if body.trim().is_empty() {
            return serde_json::from_value(Value::Null).map_err(SDKError::from);
        }

        let payload: Value = serde_json::from_str(&body).map_err(SDKError::from)?;
        let data = unwrap_envelope(payload)?;
        if let Some(observer) = &self.json_response_observer {
            observer(&data);
        }
        // serde_path_to_error names the failing field (e.g. "connector.taps[3].sync")
        // instead of serde_json's bare "invalid type" message -- essential when the
        // response type is a deep generated tree.
        serde_path_to_error::deserialize(data).map_err(|err| {
            let path = err.path().to_string();
            SDKError::contract(format!(
                "response deserialization failed at {path}: {}",
                err.into_inner()
            ))
        })
    }
}

/// Sets a request's JSON body. A POST, PUT or PATCH without one says
/// `Content-Length: 0`, as RFC 9110 section 8.6 asks and as the Go SDK
/// sends: reqwest writes no length for a request without a body, and a
/// proxy may answer that with 411 Length Required.
fn json_body(request: reqwest::RequestBuilder, method: &str, body: Option<Value>) -> reqwest::RequestBuilder {
    match body {
        Some(payload) => request.json(&payload),
        None if matches!(method, "POST" | "PUT" | "PATCH") => request.header(CONTENT_LENGTH, "0"),
        None => request,
    }
}

/// The wait before a call is sent again after its 429, as the Go and
/// Python SDKs wait: the response's `Retry-After` when it is more than zero
/// seconds, else 1 second, then 2, then 4, doubling with each send, and
/// [`MAX_RATE_LIMIT_WAIT`] at most.
fn rate_limit_wait(headers: &HeaderMap, attempt: u32) -> Duration {
    retry_after(headers)
        .filter(|wait| !wait.is_zero())
        .unwrap_or_else(|| Duration::from_secs(1 << attempt.min(16)))
        .min(MAX_RATE_LIMIT_WAIT)
}

/// A `Retry-After` header: a number of seconds, or an HTTP date, which is
/// the whole seconds until then and zero once it has passed. `None` for
/// any other value.
fn retry_after(headers: &HeaderMap) -> Option<Duration> {
    let value = headers.get(RETRY_AFTER)?.to_str().ok()?.trim();
    if let Ok(seconds) = value.parse::<u64>() {
        return Some(Duration::from_secs(seconds));
    }
    let at = httpdate::parse_http_date(value).ok()?;
    let until = at.duration_since(SystemTime::now()).unwrap_or_default();
    Some(Duration::from_secs(until.as_secs()))
}

/// `Bearer <token>` as a header value.
fn bearer_value(header: &str, token: &str) -> Result<HeaderValue, SDKError> {
    HeaderValue::from_str(&format!("Bearer {token}"))
        .map_err(|err| SDKError::request(format!("invalid token for header {header}: {err}")))
}

/// The problem code of an error body: `code` of an RFC 9457 problem, or
/// `error.code` of the legacy `{"error": {...}}` envelope.
fn problem_code(body: &str) -> Option<String> {
    let value: Value = serde_json::from_str(body).ok()?;
    value
        .get("code")
        .and_then(Value::as_str)
        .or_else(|| value.get("error")?.get("code")?.as_str())
        .map(str::to_string)
}

fn unwrap_envelope(payload: Value) -> Result<Value, SDKError> {
    let mut object = match payload {
        Value::Object(object) => object,
        _ => {
            return Err(SDKError::contract(
                "SDK contract error: expected RFC 9457 envelope object with data/meta.requestId in success response",
            ));
        }
    };

    {
        let meta = object.get("meta").ok_or_else(|| {
            SDKError::contract("SDK contract error: expected RFC 9457 envelope fields data and meta in success response")
        })?;

        let meta_object = meta.as_object().ok_or_else(|| {
            SDKError::contract("SDK contract error: expected RFC 9457 envelope meta.requestId in success response")
        })?;

        if !meta_object.contains_key("requestId") {
            return Err(SDKError::contract(
                "SDK contract error: expected RFC 9457 envelope meta.requestId in success response",
            ));
        }
    }

    let data = object.remove("data").ok_or_else(|| {
        SDKError::contract("SDK contract error: expected RFC 9457 envelope fields data and meta in success response")
    })?;

    Ok(data)
}
