//! End-to-end tests of the Rust OAuth 2.1 authorization server (#695) over
//! Axum, `SqlStore` (SQLite, and Postgres when
//! `SUPERSCHEMATIC_IDENTITY_TEST_DATABASE_URL` is set), `AccessLog`, and the
//! MCP endpoint's 401 `WWW-Authenticate` challenge.

mod support;

use std::collections::HashMap;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime};

use async_trait::async_trait;
use axum::body::Body;
use axum::extract::Extension;
use axum::routing::get;
use axum::Router;
use http::header::{AUTHORIZATION, CONTENT_TYPE, LOCATION, WWW_AUTHENTICATE};
use http::{HeaderMap, Request, StatusCode};
use serde_json::{json, Value};
use superschematic_http_runtime::access::{AccessLog, AccessLogEntry, AccessLogKind, Logged};
use superschematic_http_runtime::identity::{
    code_challenge_of, hash_password, oauth_challenge, parse_form_urlencoded, Argon2Params,
    ClientMetadata, ClientMetadataError, ClientMetadataFetcher, Config, IdentityAuthenticator,
    NewUser, NewUserGrants, OAuthOptions, Route, Service, Store, UserAdministration, UserSessions,
};
use superschematic_http_runtime::mcp::{EndpointOptions, Mount};
use superschematic_http_runtime::{
    request_ids, ApiError, Authenticator, OperationInfo, Principal, RouteControls, RouterOptions,
};
use support::{at, databases, sqlite, TestDb};
use tower::ServiceExt;

const TEST_CONFIG: &str = r#"{
  "password": { "argon2": { "memoryKiB": 64, "iterations": 1, "parallelism": 1 } },
  "trustedOrigins": ["https://app.example.com"],
  "oauth": { "publicBaseUrl": "https://app.example.com/api/notes" }
}"#;

const ADMIN_PASS: &str = "admin password";
const MEMBER_PASS: &str = "member password";
const VERIFIER: &str = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk";
const PUBLIC_BASE: &str = "https://app.example.com/api/notes";
const RESOURCE: &str = "https://app.example.com/api/notes/api/mcp";

#[derive(Clone)]
struct TestClock(Arc<Mutex<SystemTime>>);

impl TestClock {
    fn new() -> Self {
        Self(Arc::new(Mutex::new(at(Duration::ZERO))))
    }

    fn now(&self) -> SystemTime {
        *self.0.lock().unwrap()
    }

    fn advance(&self, d: Duration) {
        *self.0.lock().unwrap() += d;
    }
}

#[derive(Default)]
struct RecordingLog {
    entries: Mutex<Vec<AccessLogEntry>>,
}

impl RecordingLog {
    fn snapshot(&self) -> Vec<AccessLogEntry> {
        self.entries.lock().unwrap().clone()
    }
}

#[async_trait]
impl AccessLog for RecordingLog {
    async fn record(&self, entry: AccessLogEntry) -> Result<(), ApiError> {
        self.entries.lock().unwrap().push(entry);
        Ok(())
    }
}

struct MockMetadataFetcher {
    docs: Mutex<HashMap<String, ClientMetadata>>,
    calls: AtomicUsize,
}

impl MockMetadataFetcher {
    fn new(docs: Vec<ClientMetadata>) -> Self {
        let map = docs.into_iter().map(|m| (m.client_id.clone(), m)).collect();
        Self {
            docs: Mutex::new(map),
            calls: AtomicUsize::new(0),
        }
    }

    fn calls(&self) -> usize {
        self.calls.load(Ordering::SeqCst)
    }
}

#[async_trait]
impl ClientMetadataFetcher for MockMetadataFetcher {
    async fn fetch(&self, client_id: &str) -> Result<ClientMetadata, ClientMetadataError> {
        self.calls.fetch_add(1, Ordering::SeqCst);
        self.docs
            .lock()
            .unwrap()
            .get(client_id)
            .cloned()
            .ok_or_else(|| ClientMetadataError::new("not found"))
    }
}

struct Reply {
    status: StatusCode,
    headers: HeaderMap,
    text: String,
    json: Value,
}

struct Harness {
    db: TestDb,
    service: Arc<Service>,
    clock: TestClock,
    log: Arc<RecordingLog>,
    fetcher: Arc<MockMetadataFetcher>,
    router: Router,
    admin_id: String,
    member_id: String,
}

static NOTES_OPS: &[OperationInfo] = &[OperationInfo {
    namespace: "notes",
    name: "listNotes",
    method: "GET",
    path: "/api/notes",
    requires_auth: true,
    permissions: &["notes.read"],
    require_ownership: false,
    manual: false,
    rate_limit: None,
    body_limit: None,
    service: None,
}];

fn routes() -> Vec<Route> {
    vec![
        Route {
            operation_id: "NotesRead".to_owned(),
            requires_auth: true,
            permissions: vec!["notes.read".to_owned()],
            require_ownership: false,
            service_only: false,
        },
        Route {
            operation_id: "NotesWrite".to_owned(),
            requires_auth: true,
            permissions: vec!["notes.write".to_owned()],
            require_ownership: false,
            service_only: false,
        },
    ]
}

async fn build_harness(db: TestDb, config_json: &str, oauth_opts: OAuthOptions) -> Harness {
    let store = Arc::new(db.store(&support::descriptor(|_| {})));
    let config = Config::parse(config_json.as_bytes()).unwrap();
    let clock = TestClock::new();
    let log = Arc::new(RecordingLog::default());
    let fetcher = Arc::new(MockMetadataFetcher::new(vec![ClientMetadata {
        client_id: "https://claude.ai/oauth/claude-code-client-metadata".to_owned(),
        name: "Claude".to_owned(),
        uri: Some("https://claude.ai".to_owned()),
        redirect_uris: vec!["https://claude.ai/api/mcp/auth_callback".to_owned()],
        ttl_seconds: 600,
    }]));
    let opts = if oauth_opts.fetch_metadata.is_some() {
        oauth_opts
    } else {
        oauth_opts.with_fetch_metadata(Arc::clone(&fetcher) as Arc<dyn ClientMetadataFetcher>)
    };
    let now = clock.clone();
    let service = Arc::new(
        Service::new(store.clone(), config.clone())
            .unwrap()
            .with_clock(Arc::new(move || now.now()))
            .with_routes(routes())
            .with_access_log(Arc::clone(&log) as Arc<dyn AccessLog>)
            .with_oauth(opts)
            .unwrap()
            .with_oauth_administration(),
    );

    let params = Argon2Params {
        memory_kib: 64,
        iterations: 1,
        parallelism: 1,
    };
    let admin_hash = hash_password(ADMIN_PASS, params).unwrap();
    let member_hash = hash_password(MEMBER_PASS, params).unwrap();
    let admin = store
        .create_user_with(
            NewUser {
                login: "admin@example.com".to_owned(),
                name: "Admin".to_owned(),
                password_hash: admin_hash,
                at: clock.now(),
            },
            NewUserGrants::default(),
        )
        .await
        .unwrap();
    let member = store
        .create_user_with(
            NewUser {
                login: "member@example.com".to_owned(),
                name: "Member".to_owned(),
                password_hash: member_hash,
                at: clock.now(),
            },
            NewUserGrants::default(),
        )
        .await
        .unwrap();
    let admin_role = store
        .create_role(
            "admin",
            &[
                "identity".to_owned(),
                "notes.read".to_owned(),
                "notes.write".to_owned(),
            ],
        )
        .await
        .unwrap();
    let member_role = store
        .create_role(
            "member",
            &["notes.read".to_owned(), "notes.write".to_owned()],
        )
        .await
        .unwrap();
    store
        .grant_role(&admin.id, &admin_role.id, clock.now())
        .await
        .unwrap();
    store
        .grant_role(&member.id, &member_role.id, clock.now())
        .await
        .unwrap();

    let logged_auth: Arc<dyn Authenticator> = Arc::new(Logged::new(
        IdentityAuthenticator::new(Arc::clone(&service)),
        Arc::clone(&log) as Arc<dyn AccessLog>,
    ));
    let notes_read = RouteControls::new()
        .authorize(Arc::clone(&logged_auth), &["notes.read"])
        .operation("listNotes")
        .apply(get(|Extension(p): Extension<Principal>| async move {
            serde_json::to_string(&json!({ "subject": p.subject, "permissions": p.permissions }))
                .unwrap()
        }));
    let notes_write = RouteControls::new()
        .authorize(Arc::clone(&logged_auth), &["notes.write"])
        .operation("writeNotes")
        .apply(get(|Extension(p): Extension<Principal>| async move {
            p.subject
        }));
    let api_routes = Router::new()
        .nest(
            "/api",
            service.router(
                Some(&UserSessions::default()),
                Some(&UserAdministration::default()),
            ),
        )
        .route("/api/notes", notes_read)
        .route("/api/notes/write", notes_write)
        .layer(axum::middleware::from_fn(request_ids));

    let mcp_tools = json!([{
        "operation": "notes.listNotes",
        "name": "list_notes",
        "description": "List notes",
        "inputSchema": { "type": "object", "properties": {} },
        "arguments": []
    }])
    .to_string();
    let mcp_options = EndpointOptions {
        challenge: oauth_challenge(Arc::clone(&service)),
        ..EndpointOptions::default()
    };
    let mcp_router = Mount {
        api: "notes",
        version: "1.0.0",
        requires_auth: true,
        tools: &mcp_tools,
        operations: NOTES_OPS,
        routes: api_routes.clone(),
        checks: None,
        manual_routes: false,
        authenticator: Some(Arc::clone(&logged_auth)),
        service_authenticator: None,
        transport: true,
    }
    .router(&mcp_options)
    .unwrap();

    let router = api_routes
        .merge(mcp_router)
        .layer(service.cors())
        .merge(service.oauth_router(&RouterOptions::default()));

    Harness {
        db,
        service,
        clock,
        log,
        fetcher,
        router,
        admin_id: admin.id,
        member_id: member.id,
    }
}

async fn send(
    router: &Router,
    method: &str,
    uri: &str,
    headers: &[(&str, &str)],
    body: Option<String>,
) -> Reply {
    let mut builder = Request::builder().method(method).uri(uri);
    for (k, v) in headers {
        builder = builder.header(*k, *v);
    }
    let req = builder
        .body(body.map_or_else(Body::empty, Body::from))
        .unwrap();
    let resp = router.clone().oneshot(req).await.unwrap();
    let status = resp.status();
    let resp_headers = resp.headers().clone();
    let bytes = axum::body::to_bytes(resp.into_body(), 1024 * 1024)
        .await
        .unwrap();
    let text = String::from_utf8_lossy(&bytes).into_owned();
    let json = serde_json::from_slice(&bytes).unwrap_or(Value::Null);
    Reply {
        status,
        headers: resp_headers,
        text,
        json,
    }
}

async fn login_bearer(router: &Router, login: &str, password: &str) -> String {
    let body = json!({ "login": login, "password": password, "session": "bearer" }).to_string();
    let reply = send(
        router,
        "POST",
        "/api/auth/login",
        &[("content-type", "application/json")],
        Some(body),
    )
    .await;
    assert_eq!(reply.status, StatusCode::OK, "login failed: {}", reply.text);
    reply.json["data"]["token"].as_str().unwrap().to_owned()
}

async fn register_client(router: &Router, name: &str, redirects: &[&str]) -> String {
    let body = json!({
        "client_name": name,
        "redirect_uris": redirects,
        "token_endpoint_auth_method": "none",
    })
    .to_string();
    let reply = send(
        router,
        "POST",
        "/oauth/register",
        &[("content-type", "application/json")],
        Some(body),
    )
    .await;
    assert_eq!(
        reply.status,
        StatusCode::CREATED,
        "register failed: {}",
        reply.text
    );
    reply.json["client_id"].as_str().unwrap().to_owned()
}

fn query_param(url: &str, name: &str) -> Option<String> {
    let (_, q) = url.split_once('?')?;
    parse_form_urlencoded(q)
        .into_iter()
        .find(|(k, _)| k == name)
        .map(|(_, v)| v)
}

fn form_body(pairs: &[(&str, &str)]) -> String {
    pairs
        .iter()
        .map(|(k, v)| format!("{k}={}", url_encode(v)))
        .collect::<Vec<_>>()
        .join("&")
}

fn url_encode(v: &str) -> String {
    let mut out = String::new();
    for b in v.bytes() {
        if b.is_ascii_alphanumeric() || matches!(b, b'-' | b'.' | b'_' | b'~') {
            out.push(char::from(b));
        } else {
            out.push_str(&format!("%{b:02X}"));
        }
    }
    out
}

async fn run_full_authorization_code_flow(
    h: &Harness,
    session_token: &str,
    client_id: &str,
    redirect_uri: &str,
    scope: &str,
    approved_perms: Option<&[&str]>,
) -> Value {
    let challenge = code_challenge_of(VERIFIER);
    let auth_query = form_body(&[
        ("response_type", "code"),
        ("client_id", client_id),
        ("redirect_uri", redirect_uri),
        ("code_challenge", &challenge),
        ("code_challenge_method", "S256"),
        ("state", "st-1"),
        ("scope", scope),
        ("resource", RESOURCE),
    ]);
    let auth = send(
        &h.router,
        "GET",
        &format!("/oauth/authorize?{auth_query}"),
        &[],
        None,
    )
    .await;
    assert_eq!(auth.status, StatusCode::FOUND, "authorize: {}", auth.text);
    let consent_loc = auth.headers[LOCATION].to_str().unwrap();
    let req_id = query_param(consent_loc, "request").unwrap();

    let bearer = format!("Bearer {session_token}");
    let view = send(
        &h.router,
        "GET",
        &format!("/api/auth/oauth/requests/{req_id}"),
        &[("authorization", &bearer)],
        None,
    )
    .await;
    assert_eq!(view.status, StatusCode::OK, "getRequest: {}", view.text);
    let nonce = view.json["data"]["nonce"].as_str().unwrap();

    let approve_body = match approved_perms {
        Some(perms) => json!({ "nonce": nonce, "permissions": perms }),
        None => json!({ "nonce": nonce }),
    };
    let decision = send(
        &h.router,
        "POST",
        &format!("/api/auth/oauth/requests/{req_id}/approve"),
        &[
            ("authorization", &bearer),
            ("content-type", "application/json"),
        ],
        Some(approve_body.to_string()),
    )
    .await;
    assert_eq!(
        decision.status,
        StatusCode::OK,
        "approve: {}",
        decision.text
    );
    let redirect_to = decision.json["data"]["redirectTo"].as_str().unwrap();
    assert_eq!(query_param(redirect_to, "state").as_deref(), Some("st-1"));
    assert_eq!(
        query_param(redirect_to, "iss").as_deref(),
        Some(PUBLIC_BASE)
    );
    let code = query_param(redirect_to, "code").unwrap();

    let token_resp = send(
        &h.router,
        "POST",
        "/oauth/token",
        &[("content-type", "application/x-www-form-urlencoded")],
        Some(form_body(&[
            ("grant_type", "authorization_code"),
            ("code", &code),
            ("code_verifier", VERIFIER),
            ("redirect_uri", redirect_uri),
            ("client_id", client_id),
            ("resource", RESOURCE),
        ])),
    )
    .await;
    assert_eq!(
        token_resp.status,
        StatusCode::OK,
        "token: {}",
        token_resp.text
    );
    token_resp.json
}

#[tokio::test]
async fn discovery_and_consent_page_and_mcp_challenge() {
    let h = build_harness(sqlite(), TEST_CONFIG, OAuthOptions::default()).await;

    // Protected resource metadata at bare and path-inserted URLs.
    for path in [
        "/.well-known/oauth-protected-resource",
        "/.well-known/oauth-protected-resource/api/notes/api/mcp",
    ] {
        let r = send(&h.router, "GET", path, &[], None).await;
        assert_eq!(r.status, StatusCode::OK, "{path}: {}", r.text);
        assert_eq!(r.json["resource"], RESOURCE);
        assert_eq!(r.json["authorization_servers"], json!([PUBLIC_BASE]));
        assert_eq!(r.headers["access-control-allow-origin"], "*");
        assert_eq!(r.headers["cache-control"], "public, max-age=300");
    }

    // Authorization server metadata at bare and path-inserted URLs.
    for path in [
        "/.well-known/oauth-authorization-server",
        "/.well-known/oauth-authorization-server/api/notes",
        "/.well-known/openid-configuration",
        "/.well-known/openid-configuration/api/notes",
    ] {
        let r = send(&h.router, "GET", path, &[], None).await;
        assert_eq!(r.status, StatusCode::OK, "{path}: {}", r.text);
        assert_eq!(r.json["issuer"], PUBLIC_BASE);
        assert_eq!(
            r.json["registration_endpoint"],
            format!("{PUBLIC_BASE}/oauth/register")
        );
    }

    // Wrong path under .well-known returns 404.
    let miss = send(
        &h.router,
        "GET",
        "/.well-known/oauth-authorization-server/wrong",
        &[],
        None,
    )
    .await;
    assert_eq!(miss.status, StatusCode::NOT_FOUND);

    // Default consent page sets strict security headers and CSP nonce.
    let consent = send(&h.router, "GET", "/oauth/consent?request=abc", &[], None).await;
    assert_eq!(consent.status, StatusCode::OK);
    assert!(consent.headers[CONTENT_TYPE]
        .to_str()
        .unwrap()
        .starts_with("text/html"));
    assert_eq!(consent.headers["x-frame-options"], "DENY");
    assert_eq!(consent.headers["x-content-type-options"], "nosniff");
    assert_eq!(consent.headers["referrer-policy"], "no-referrer");
    assert_eq!(consent.headers["cache-control"], "no-store");
    let csp = consent.headers["content-security-policy"].to_str().unwrap();
    assert!(csp.contains("frame-ancestors 'none'"), "csp={csp}");
    assert!(csp.contains("script-src 'nonce-"), "csp={csp}");
    assert!(consent.text.is_ascii(), "consent page must be plain ASCII");
    assert!(consent.text.contains(&format!("{PUBLIC_BASE}/api/auth")));

    // MCP endpoint 401 carries RFC 9728 WWW-Authenticate header without & with invalid_token.
    let mcp_no_auth = send(
        &h.router,
        "POST",
        "/api/mcp",
        &[("content-type", "application/json")],
        Some(json!({"jsonrpc":"2.0","id":1,"method":"tools/list"}).to_string()),
    )
    .await;
    assert_eq!(mcp_no_auth.status, StatusCode::UNAUTHORIZED);
    let challenge = mcp_no_auth.headers[WWW_AUTHENTICATE].to_str().unwrap();
    assert_eq!(
        challenge,
        "Bearer resource_metadata=\"https://app.example.com/.well-known/oauth-protected-resource/api/notes/api/mcp\""
    );

    let mcp_bad_auth = send(
        &h.router,
        "POST",
        "/api/mcp",
        &[
            ("content-type", "application/json"),
            (
                AUTHORIZATION.as_str(),
                "Bearer oat_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
            ),
        ],
        Some(json!({"jsonrpc":"2.0","id":1,"method":"tools/list"}).to_string()),
    )
    .await;
    assert_eq!(mcp_bad_auth.status, StatusCode::UNAUTHORIZED);
    let bad_challenge = mcp_bad_auth.headers[WWW_AUTHENTICATE].to_str().unwrap();
    assert!(
        bad_challenge.contains("error=\"invalid_token\""),
        "{bad_challenge}"
    );

    h.db.close().await;
}

#[tokio::test]
async fn dcr_authorize_code_replay_refresh_rotation_and_access_token() {
    for db in databases().await {
        let h = build_harness(db, TEST_CONFIG, OAuthOptions::default()).await;
        let member_session = login_bearer(&h.router, "member@example.com", MEMBER_PASS).await;
        let admin_session = login_bearer(&h.router, "admin@example.com", ADMIN_PASS).await;

        // Register a loopback client (port ignored per RFC 8252).
        let client_id = register_client(&h.router, "CLI Tool", &["http://127.0.0.1/cb"]).await;
        assert!(client_id.starts_with("dcr_"));

        // Invalid client or redirect returns 400 HTML error page (never redirects).
        let bad_redir = send(
            &h.router,
            "GET",
            &format!(
                "/oauth/authorize?client_id={client_id}&redirect_uri=https://evil.example.com/cb&response_type=code"
            ),
            &[],
            None,
        )
        .await;
        assert_eq!(bad_redir.status, StatusCode::BAD_REQUEST);
        assert_eq!(bad_redir.headers["x-frame-options"], "DENY");
        assert!(bad_redir.text.contains("invalid_request"));

        // Full code flow with narrowed permission (notes.read only, not notes.write).
        let tokens = run_full_authorization_code_flow(
            &h,
            &member_session,
            &client_id,
            "http://127.0.0.1:43210/cb",
            "notes.read notes.write offline_access",
            Some(&["notes.read"]),
        )
        .await;
        let access1 = tokens["access_token"].as_str().unwrap().to_owned();
        let refresh1 = tokens["refresh_token"].as_str().unwrap().to_owned();
        assert!(access1.starts_with("oat_"));
        assert!(refresh1.starts_with("ort_"));
        assert_eq!(tokens["token_type"], "Bearer");
        assert_eq!(tokens["scope"], "notes.read offline_access");

        // Grant approval was recorded in the access log.
        assert!(h
            .log
            .snapshot()
            .iter()
            .any(|e| e.kind == AccessLogKind::OAuthGrant
                && e.operation.as_deref() == Some("approveOAuthRequest")));

        // Refresh token is refused as a bearer token on API routes.
        let refresh_as_bearer = send(
            &h.router,
            "GET",
            "/api/notes",
            &[("authorization", &format!("Bearer {refresh1}"))],
            None,
        )
        .await;
        assert_eq!(refresh_as_bearer.status, StatusCode::UNAUTHORIZED);

        // Access token calls notes.read (200), is refused on notes.write (403) and session-only routes (403).
        let auth_hdr = format!("Bearer {access1}");
        let read_ok = send(
            &h.router,
            "GET",
            "/api/notes",
            &[("authorization", &auth_hdr)],
            None,
        )
        .await;
        assert_eq!(read_ok.status, StatusCode::OK, "{}", read_ok.text);
        assert_eq!(read_ok.json["permissions"], json!(["notes.read"]));
        assert!(h
            .log
            .snapshot()
            .iter()
            .any(|e| e.kind == AccessLogKind::OAuthCall
                && e.operation.as_deref() == Some("listNotes")));

        let write_denied = send(
            &h.router,
            "GET",
            "/api/notes/write",
            &[("authorization", &auth_hdr)],
            None,
        )
        .await;
        assert_eq!(write_denied.status, StatusCode::FORBIDDEN);

        let session_only = send(
            &h.router,
            "GET",
            "/api/auth/oauth/grants",
            &[("authorization", &auth_hdr)],
            None,
        )
        .await;
        assert_eq!(session_only.status, StatusCode::FORBIDDEN);

        // Access token authenticates the MCP endpoint (200).
        let mcp_ok = send(
            &h.router,
            "POST",
            "/api/mcp",
            &[
                ("content-type", "application/json"),
                ("accept", "application/json, text/event-stream"),
                ("authorization", &auth_hdr),
            ],
            Some(json!({"jsonrpc":"2.0","id":1,"method":"tools/list"}).to_string()),
        )
        .await;
        assert_eq!(mcp_ok.status, StatusCode::OK, "mcp: {}", mcp_ok.text);
        assert!(mcp_ok.text.contains("list_notes"), "mcp: {}", mcp_ok.text);

        // Connected apps lists the grant with lastUsedAt set.
        let grants = send(
            &h.router,
            "GET",
            "/api/auth/oauth/grants",
            &[("authorization", &format!("Bearer {member_session}"))],
            None,
        )
        .await;
        assert_eq!(grants.status, StatusCode::OK, "{}", grants.text);
        let apps = grants.json["data"].as_array().unwrap();
        assert_eq!(apps.len(), 1);
        assert_eq!(apps[0]["client"]["name"], "CLI Tool");
        assert_eq!(apps[0]["client"]["loopbackOnly"], true);
        assert!(apps[0]["lastUsedAt"].is_string());

        // Refresh rotation yields fresh tokens; reusing refresh1 revokes the grant.
        let rotated = send(
            &h.router,
            "POST",
            "/oauth/token",
            &[("content-type", "application/x-www-form-urlencoded")],
            Some(form_body(&[
                ("grant_type", "refresh_token"),
                ("refresh_token", &refresh1),
                ("client_id", &client_id),
            ])),
        )
        .await;
        assert_eq!(rotated.status, StatusCode::OK, "{}", rotated.text);
        let access2 = rotated.json["access_token"].as_str().unwrap().to_owned();
        let refresh2 = rotated.json["refresh_token"].as_str().unwrap().to_owned();
        assert_ne!(access1, access2);
        assert_ne!(refresh1, refresh2);

        let reuse = send(
            &h.router,
            "POST",
            "/oauth/token",
            &[("content-type", "application/x-www-form-urlencoded")],
            Some(form_body(&[
                ("grant_type", "refresh_token"),
                ("refresh_token", &refresh1),
                ("client_id", &client_id),
            ])),
        )
        .await;
        assert_eq!(reuse.status, StatusCode::BAD_REQUEST);
        assert_eq!(reuse.json["error"], "invalid_grant");
        assert!(h
            .log
            .snapshot()
            .iter()
            .any(|e| e.kind == AccessLogKind::OAuthRevoke
                && e.operation.as_deref() == Some("refreshToken")));

        // After refresh reuse revoked the grant, both access2 and refresh2 fail.
        let after_revoke = send(
            &h.router,
            "GET",
            "/api/notes",
            &[("authorization", &format!("Bearer {access2}"))],
            None,
        )
        .await;
        assert_eq!(after_revoke.status, StatusCode::UNAUTHORIZED);

        // Admin grant management & user disable.
        let tokens2 = run_full_authorization_code_flow(
            &h,
            &member_session,
            &client_id,
            "http://127.0.0.1:43211/cb",
            "notes.read offline_access",
            None,
        )
        .await;
        let access3 = tokens2["access_token"].as_str().unwrap().to_owned();
        let admin_list = send(
            &h.router,
            "GET",
            &format!("/api/auth/admin/users/{}/oauth/grants", h.member_id),
            &[("authorization", &format!("Bearer {admin_session}"))],
            None,
        )
        .await;
        assert_eq!(admin_list.status, StatusCode::OK, "{}", admin_list.text);
        let grant_id = admin_list.json["data"][0]["id"]
            .as_str()
            .unwrap()
            .to_owned();

        let admin_revoke = send(
            &h.router,
            "DELETE",
            &format!(
                "/api/auth/admin/users/{}/oauth/grants/{grant_id}",
                h.member_id
            ),
            &[("authorization", &format!("Bearer {admin_session}"))],
            None,
        )
        .await;
        assert_eq!(admin_revoke.status, StatusCode::OK);
        let revoked_call = send(
            &h.router,
            "GET",
            "/api/notes",
            &[("authorization", &format!("Bearer {access3}"))],
            None,
        )
        .await;
        assert_eq!(revoked_call.status, StatusCode::UNAUTHORIZED);

        h.db.close().await;
    }
}

#[tokio::test]
async fn cimd_caching_code_replay_pkce_revocation_and_disable_user() {
    let h = build_harness(sqlite(), TEST_CONFIG, OAuthOptions::default()).await;
    let member_session = login_bearer(&h.router, "member@example.com", MEMBER_PASS).await;
    let admin_session = login_bearer(&h.router, "admin@example.com", ADMIN_PASS).await;
    let cimd_id = "https://claude.ai/oauth/claude-code-client-metadata";
    let cimd_cb = "https://claude.ai/api/mcp/auth_callback";

    // First authorize fetches CIMD once; second within TTL hits cache.
    let challenge = code_challenge_of(VERIFIER);
    let q = form_body(&[
        ("response_type", "code"),
        ("client_id", cimd_id),
        ("redirect_uri", cimd_cb),
        ("code_challenge", &challenge),
        ("code_challenge_method", "S256"),
        ("scope", "notes.read offline_access"),
    ]);
    let a1 = send(
        &h.router,
        "GET",
        &format!("/oauth/authorize?{q}"),
        &[],
        None,
    )
    .await;
    assert_eq!(a1.status, StatusCode::FOUND);
    assert_eq!(h.fetcher.calls(), 1);
    let a2 = send(
        &h.router,
        "GET",
        &format!("/oauth/authorize?{q}"),
        &[],
        None,
    )
    .await;
    assert_eq!(a2.status, StatusCode::FOUND);
    assert_eq!(h.fetcher.calls(), 1);

    // Advance past 600s CIMD TTL: refetches.
    h.clock.advance(Duration::from_secs(601));
    let a3 = send(
        &h.router,
        "GET",
        &format!("/oauth/authorize?{q}"),
        &[],
        None,
    )
    .await;
    assert_eq!(a3.status, StatusCode::FOUND);
    assert_eq!(h.fetcher.calls(), 2);

    // Deny flow redirects with access_denied.
    let req_id_deny = query_param(a3.headers[LOCATION].to_str().unwrap(), "request").unwrap();
    let bearer = format!("Bearer {member_session}");
    let view = send(
        &h.router,
        "GET",
        &format!("/api/auth/oauth/requests/{req_id_deny}"),
        &[("authorization", &bearer)],
        None,
    )
    .await;
    assert_eq!(view.status, StatusCode::OK);
    assert_eq!(view.json["data"]["client"]["kind"], "metadataDocument");
    let nonce = view.json["data"]["nonce"].as_str().unwrap();
    let denied = send(
        &h.router,
        "POST",
        &format!("/api/auth/oauth/requests/{req_id_deny}/deny"),
        &[
            ("authorization", &bearer),
            ("content-type", "application/json"),
        ],
        Some(json!({ "nonce": nonce }).to_string()),
    )
    .await;
    assert_eq!(denied.status, StatusCode::OK);
    assert_eq!(
        query_param(denied.json["data"]["redirectTo"].as_str().unwrap(), "error").as_deref(),
        Some("access_denied")
    );

    // Approve + PKCE failure does not spend code + code replay revokes grant.
    let a4 = send(
        &h.router,
        "GET",
        &format!("/oauth/authorize?{q}"),
        &[],
        None,
    )
    .await;
    let req_id = query_param(a4.headers[LOCATION].to_str().unwrap(), "request").unwrap();
    let v4 = send(
        &h.router,
        "GET",
        &format!("/api/auth/oauth/requests/{req_id}"),
        &[("authorization", &bearer)],
        None,
    )
    .await;
    let nonce4 = v4.json["data"]["nonce"].as_str().unwrap();
    let app4 = send(
        &h.router,
        "POST",
        &format!("/api/auth/oauth/requests/{req_id}/approve"),
        &[
            ("authorization", &bearer),
            ("content-type", "application/json"),
        ],
        Some(json!({ "nonce": nonce4 }).to_string()),
    )
    .await;
    let code = query_param(app4.json["data"]["redirectTo"].as_str().unwrap(), "code").unwrap();

    // Bad verifier fails without spending the code.
    let bad_pkce = send(
        &h.router,
        "POST",
        "/oauth/token",
        &[("content-type", "application/x-www-form-urlencoded")],
        Some(form_body(&[
            ("grant_type", "authorization_code"),
            ("code", &code),
            (
                "code_verifier",
                "wrong_verifier_that_is_at_least_43_characters_long",
            ),
            ("redirect_uri", cimd_cb),
            ("client_id", cimd_id),
        ])),
    )
    .await;
    assert_eq!(bad_pkce.status, StatusCode::BAD_REQUEST);
    assert_eq!(bad_pkce.json["error"], "invalid_grant");

    // Valid redemption succeeds.
    let ok = send(
        &h.router,
        "POST",
        "/oauth/token",
        &[("content-type", "application/x-www-form-urlencoded")],
        Some(form_body(&[
            ("grant_type", "authorization_code"),
            ("code", &code),
            ("code_verifier", VERIFIER),
            ("redirect_uri", cimd_cb),
            ("client_id", cimd_id),
        ])),
    )
    .await;
    assert_eq!(ok.status, StatusCode::OK, "{}", ok.text);
    let access = ok.json["access_token"].as_str().unwrap().to_owned();

    // Code replay fails and revokes the issued grant.
    let replay = send(
        &h.router,
        "POST",
        "/oauth/token",
        &[("content-type", "application/x-www-form-urlencoded")],
        Some(form_body(&[
            ("grant_type", "authorization_code"),
            ("code", &code),
            ("code_verifier", VERIFIER),
            ("redirect_uri", cimd_cb),
            ("client_id", cimd_id),
        ])),
    )
    .await;
    assert_eq!(replay.status, StatusCode::BAD_REQUEST);
    assert_eq!(replay.json["error"], "invalid_grant");
    let after_replay = send(
        &h.router,
        "GET",
        "/api/notes",
        &[("authorization", &format!("Bearer {access}"))],
        None,
    )
    .await;
    assert_eq!(after_replay.status, StatusCode::UNAUTHORIZED);

    // Revocation RFC 7009: access token alone vs refresh token revoking grant.
    let tokens = run_full_authorization_code_flow(
        &h,
        &member_session,
        cimd_id,
        cimd_cb,
        "notes.read offline_access",
        None,
    )
    .await;
    let acc = tokens["access_token"].as_str().unwrap().to_owned();
    let ref_tok = tokens["refresh_token"].as_str().unwrap().to_owned();
    let rev_acc = send(
        &h.router,
        "POST",
        "/oauth/revoke",
        &[("content-type", "application/x-www-form-urlencoded")],
        Some(form_body(&[("token", &acc), ("client_id", cimd_id)])),
    )
    .await;
    assert_eq!(rev_acc.status, StatusCode::OK);
    // Access token is revoked, but refresh token still works!
    assert_eq!(
        send(
            &h.router,
            "GET",
            "/api/notes",
            &[("authorization", &format!("Bearer {acc}"))],
            None,
        )
        .await
        .status,
        StatusCode::UNAUTHORIZED
    );
    let refreshed = send(
        &h.router,
        "POST",
        "/oauth/token",
        &[("content-type", "application/x-www-form-urlencoded")],
        Some(form_body(&[
            ("grant_type", "refresh_token"),
            ("refresh_token", &ref_tok),
            ("client_id", cimd_id),
        ])),
    )
    .await;
    assert_eq!(refreshed.status, StatusCode::OK);
    let new_acc = refreshed.json["access_token"].as_str().unwrap().to_owned();

    // Disabling user revokes their OAuth grants immediately.
    let disabled = send(
        &h.router,
        "POST",
        &format!("/api/auth/admin/users/{}/disable", h.member_id),
        &[("authorization", &format!("Bearer {admin_session}"))],
        None,
    )
    .await;
    assert_eq!(disabled.status, StatusCode::OK);
    assert_eq!(
        send(
            &h.router,
            "GET",
            "/api/notes",
            &[("authorization", &format!("Bearer {new_acc}"))],
            None,
        )
        .await
        .status,
        StatusCode::UNAUTHORIZED
    );

    assert!(h.service.oauth().is_some());
    assert!(h.service.oauth_administration());
    assert!(!h.admin_id.is_empty());
    h.db.close().await;
}
