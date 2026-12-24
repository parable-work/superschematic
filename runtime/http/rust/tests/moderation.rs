#![cfg(all(feature = "sqlite", feature = "server"))]

use std::collections::BTreeMap;
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use async_trait::async_trait;
use bytes::Bytes;
use http::request::Parts;
use http::{Method, Request, Response, StatusCode};
use rusqlite::Connection;
use serde_json::{json, Map, Value};
use superschematic_http_runtime::mcp::{DirectMount, EndpointOptions};
use superschematic_http_runtime::memorystore::InProcessMemoryStore;
use superschematic_http_runtime::moderation::sqlite::{
    SqliteModerationService, SqliteServiceOptions, SqliteTableRestrictions,
};
use superschematic_http_runtime::moderation::{
    apply_tombstone, subscribe_ban_revocations, ActInput, AuthenticatorOptions, BanRevocationEvent,
    ModerationAuthenticator, ModerationNotifier, ModerationTombstone, QueueQuery, ReportInput,
    RestrictionReader, TargetConfig, CODE_ACCOUNT_BANNED, CODE_ACCOUNT_TIMED_OUT,
    CODE_CANNOT_RESTRICT_PEER_OR_OWNER, CODE_DUPLICATE_REPORT,
};
use superschematic_http_runtime::{
    check_service_and_auth, error_bytes_response, ActingFor, ApiError, Authenticator,
    OperationInfo, Principal, PrincipalKind,
};

fn open_moderation_db() -> Arc<Mutex<Connection>> {
    let conn = Connection::open_in_memory().expect("open sqlite");
    conn.execute_batch(
        r#"
        CREATE TABLE post (
            id TEXT PRIMARY KEY,
            body TEXT,
            created_by TEXT NOT NULL,
            private_to TEXT,
            moderation_removed_at TEXT,
            moderation_tombstone_reason TEXT,
            moderation_removed_by TEXT
        );
        CREATE TABLE moderation_report (
            id TEXT PRIMARY KEY,
            scope_id TEXT NOT NULL DEFAULT '',
            target_type TEXT NOT NULL,
            target_id TEXT NOT NULL,
            target_author_id TEXT,
            reporter_id TEXT NOT NULL,
            reason TEXT NOT NULL,
            note TEXT,
            status TEXT NOT NULL DEFAULT 'open',
            created_at TEXT NOT NULL,
            resolved_at TEXT,
            resolved_by TEXT
        );
        CREATE UNIQUE INDEX moderation_report_open_unique
            ON moderation_report (scope_id, target_type, target_id, reporter_id)
            WHERE status = 'open';
        CREATE TABLE moderation_restriction (
            id TEXT PRIMARY KEY,
            scope_id TEXT NOT NULL DEFAULT '',
            principal_id TEXT NOT NULL,
            kind TEXT NOT NULL,
            sanitized_reason TEXT NOT NULL,
            internal_note TEXT,
            issued_by TEXT NOT NULL,
            starts_at TEXT NOT NULL,
            expires_at TEXT,
            revoked_at TEXT
        );
        CREATE TABLE moderation_decision (
            id TEXT PRIMARY KEY,
            scope_id TEXT NOT NULL DEFAULT '',
            decision_kind TEXT NOT NULL,
            actor_id TEXT NOT NULL,
            target_type TEXT NOT NULL,
            target_id TEXT NOT NULL,
            restricted_principal_id TEXT,
            sanitized_reason TEXT NOT NULL,
            internal_reason TEXT,
            report_ids TEXT NOT NULL,
            enforced_at TEXT NOT NULL
        );
        CREATE TABLE platform_escalation_queue (
            id TEXT PRIMARY KEY,
            report_ids TEXT NOT NULL,
            scope_id TEXT NOT NULL DEFAULT '',
            target_type TEXT NOT NULL,
            target_id TEXT NOT NULL,
            target_snapshot TEXT NOT NULL,
            escalated_by TEXT NOT NULL,
            reason TEXT NOT NULL,
            internal_note TEXT,
            state TEXT NOT NULL DEFAULT 'ready',
            attempts INTEGER NOT NULL DEFAULT 0
        );
        INSERT INTO post (id, body, created_by, private_to) VALUES ('post-1', 'bad text', 'user-bad', NULL);
        INSERT INTO post (id, body, created_by, private_to) VALUES ('post-priv', 'secret', 'user-bad', 'user-other');
        INSERT INTO post (id, body, created_by, private_to) VALUES ('post-mod', 'mod post', 'mod-2', NULL);
        INSERT INTO post (id, body, created_by, private_to) VALUES ('post-owner', 'owner post', 'owner-1', NULL);
        "#,
    )
    .expect("create schema");
    Arc::new(Mutex::new(conn))
}

struct FailingNotifier;

#[async_trait]
impl ModerationNotifier for FailingNotifier {
    async fn notify(
        &self,
        _event: &str,
        _recipient_id: &str,
        _payload: Value,
    ) -> Result<(), String> {
        Err("notifier outage".to_owned())
    }
}

struct TokenAuth;

#[async_trait]
impl Authenticator for TokenAuth {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        let Some(auth) = request
            .headers
            .get("authorization")
            .and_then(|v| v.to_str().ok())
        else {
            return Ok(None);
        };
        match auth {
            "Bearer bad" => Ok(Some(Principal::new(
                "user-bad",
                ["posts.read", "posts.write"],
            ))),
            "Bearer agent-for-bad" => Ok(Some(
                Principal::new("agent-run-1", ["posts.read", "posts.write"])
                    .of_kind(PrincipalKind::Agent)
                    .acting_for(ActingFor {
                        kind: Some(PrincipalKind::User),
                        subject: "user-bad".to_owned(),
                    }),
            )),
            _ => Ok(None),
        }
    }
}

#[tokio::test]
async fn moderation_auth_seam_guardrails_mcp_and_tombstones() {
    let conn = open_moderation_db();
    let base_time = UNIX_EPOCH + Duration::from_secs(1_780_315_200); // 2026-06-01T12:00:00Z
    let clock_state = Arc::new(Mutex::new(base_time));
    let clock = {
        let state = Arc::clone(&clock_state);
        Arc::new(move || *state.lock().unwrap()) as Arc<dyn Fn() -> SystemTime + Send + Sync>
    };

    let store = Arc::new(InProcessMemoryStore::new("mod-test"));
    let revocations: Arc<Mutex<Vec<BanRevocationEvent>>> = Arc::new(Mutex::new(Vec::new()));
    let _sub = {
        let list = Arc::clone(&revocations);
        subscribe_ban_revocations(store.as_ref(), move |ev| {
            list.lock().unwrap().push(ev);
        })
        .await
        .expect("subscribe revocations")
    };

    let mut targets = BTreeMap::new();
    targets.insert(
        "Post".to_owned(),
        TargetConfig {
            table: "Post".to_owned(),
            sql_table: "post".to_owned(),
            key_column: "id".to_owned(),
            reasons: vec![
                "spam".to_owned(),
                "harassment".to_owned(),
                "illegal".to_owned(),
            ],
            moderator_permission: "moderation.act".to_owned(),
            escalate_permission: Some("moderation.escalate".to_owned()),
            owner_permission: Some("moderation.owner".to_owned()),
            tombstone_field: "body".to_owned(),
            author_field: "createdBy".to_owned(),
            author_column: "created_by".to_owned(),
        },
    );

    let read_target = {
        let db = Arc::clone(&conn);
        Arc::new(move |actor: &Principal, _tt: &str, tid: &str| {
            let db = Arc::clone(&db);
            let actor = actor.clone();
            let tid = tid.to_owned();
            Box::pin(async move {
                let guard = db.lock().unwrap();
                let mut stmt = guard
                    .prepare("SELECT id, body, created_by, private_to FROM post WHERE id = ?1")
                    .unwrap();
                let mut rows = stmt.query([&tid]).unwrap();
                let Some(row) = rows.next().unwrap() else {
                    return Ok(None);
                };
                let private_to: Option<String> = row.get(3).unwrap();
                if let Some(p) = private_to {
                    if p != actor.subject
                        && !actor.permissions.iter().any(|x| x == "moderation.act")
                    {
                        return Ok(None);
                    }
                }
                let mut map = Map::new();
                map.insert(
                    "id".to_owned(),
                    Value::String(row.get::<_, String>(0).unwrap()),
                );
                map.insert(
                    "body".to_owned(),
                    Value::String(row.get::<_, String>(1).unwrap()),
                );
                map.insert(
                    "createdBy".to_owned(),
                    Value::String(row.get::<_, String>(2).unwrap()),
                );
                Ok(Some(map))
            })
                as superschematic_http_runtime::moderation::BoxFuture<
                    'static,
                    Result<Option<Map<String, Value>>, ApiError>,
                >
        })
    };

    let permissions_of = Arc::new(|principal_id: &str, _scope_id: &str| {
        let pid = principal_id.to_owned();
        Box::pin(async move {
            let perms = match pid.as_str() {
                "mod-2" => vec!["moderation.act".to_owned()],
                "owner-1" => vec!["moderation.act".to_owned(), "moderation.owner".to_owned()],
                _ => vec![],
            };
            Ok(perms)
        })
            as superschematic_http_runtime::moderation::BoxFuture<
                'static,
                Result<Vec<String>, ApiError>,
            >
    });

    let svc = SqliteModerationService::new(SqliteServiceOptions {
        connection: Arc::clone(&conn),
        reports_table: "moderation_report".to_owned(),
        restrictions_table: "moderation_restriction".to_owned(),
        audit_table: "moderation_decision".to_owned(),
        escalations_table: Some("platform_escalation_queue".to_owned()),
        targets,
        read_target: Some(read_target),
        permissions_of: Some(permissions_of),
        memory_store: Some(store),
        notifier: Some(Arc::new(FailingNotifier)),
        clock: Some(Arc::clone(&clock)),
        on_best_effort_err: None,
    });

    let reporter = Principal::new("user-rep", ["posts.read"]);
    let mod1 = Principal::new("mod-1", ["moderation.act", "moderation.escalate"]);
    let owner = Principal::new("owner-1", ["moderation.act", "moderation.owner"]);

    // 1. Report private row -> 404; valid report -> 200; duplicate open report -> 409 duplicate_report.
    let priv_err = svc
        .report(
            &reporter,
            ReportInput {
                scope_id: "scope-a".to_owned(),
                target_type: "Post".to_owned(),
                target_id: "post-priv".to_owned(),
                reason: "spam".to_owned(),
                note: None,
            },
        )
        .await
        .expect_err("private row must return 404");
    assert_eq!(priv_err.status, StatusCode::NOT_FOUND);

    let receipt = svc
        .report(
            &reporter,
            ReportInput {
                scope_id: "scope-a".to_owned(),
                target_type: "Post".to_owned(),
                target_id: "post-1".to_owned(),
                reason: "spam".to_owned(),
                note: Some("repeated links".to_owned()),
            },
        )
        .await
        .expect("report succeeds");
    assert_eq!(receipt.status, "open");

    let dup_err = svc
        .report(
            &reporter,
            ReportInput {
                scope_id: "scope-a".to_owned(),
                target_type: "Post".to_owned(),
                target_id: "post-1".to_owned(),
                reason: "harassment".to_owned(),
                note: None,
            },
        )
        .await
        .expect_err("duplicate report must return 409");
    assert_eq!(dup_err.status, StatusCode::CONFLICT);
    assert_eq!(dup_err.code, CODE_DUPLICATE_REPORT);

    let queue = svc
        .queue(
            &mod1,
            QueueQuery {
                scope_id: "scope-a".to_owned(),
                ..QueueQuery::default()
            },
        )
        .await
        .expect("queue succeeds");
    assert_eq!(queue.items.len(), 1);
    assert_eq!(queue.items[0].report_count, 1);
    assert_eq!(
        queue.items[0].reports[0].note.as_deref(),
        Some("repeated links")
    );
    assert_eq!(queue.items[0].target_author_id.as_deref(), Some("user-bad"));
    assert_eq!(queue.next, None);

    // 2. Peer/owner hierarchy guardrails -> 403 cannot_restrict_peer_or_owner.
    for target_id in ["post-mod", "post-owner"] {
        let err = svc
            .act(
                &mod1,
                ActInput {
                    scope_id: "scope-a".to_owned(),
                    target_type: "Post".to_owned(),
                    target_id: target_id.to_owned(),
                    action: "ban".to_owned(),
                    sanitized_reason: "abuse".to_owned(),
                    internal_note: None,
                    duration_seconds: None,
                    report_ids: vec![],
                },
            )
            .await
            .expect_err("peer/owner ban must fail");
        assert_eq!(err.status, StatusCode::FORBIDDEN);
        assert_eq!(err.code, CODE_CANNOT_RESTRICT_PEER_OR_OWNER);
    }
    // Owner CAN restrict peer moderator.
    svc.act(
        &owner,
        ActInput {
            scope_id: "scope-a".to_owned(),
            target_type: "Post".to_owned(),
            target_id: "post-mod".to_owned(),
            action: "timeout".to_owned(),
            sanitized_reason: "cooldown".to_owned(),
            internal_note: None,
            duration_seconds: Some(30),
            report_ids: vec![],
        },
    )
    .await
    .expect("owner can restrict peer mod");

    // 3. Escalate persists durable PlatformEscalation snapshot even when notifier fails.
    let esc = svc
        .act(
            &mod1,
            ActInput {
                scope_id: "scope-a".to_owned(),
                target_type: "Post".to_owned(),
                target_id: "post-1".to_owned(),
                action: "escalate".to_owned(),
                sanitized_reason: "illegal content".to_owned(),
                internal_note: Some("internal staff note".to_owned()),
                duration_seconds: None,
                report_ids: vec![],
            },
        )
        .await
        .expect("escalate succeeds");
    let esc_id = esc.escalation_id.expect("escalation_id present");
    let (snapshot, reports, state): (String, String, String) = conn
        .lock()
        .unwrap()
        .query_row(
            "SELECT target_snapshot, report_ids, state FROM platform_escalation_queue WHERE id = ?1",
            [&esc_id],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
        )
        .expect("escalation row persisted");
    let snapshot: Value = serde_json::from_str(&snapshot).unwrap();
    assert_eq!(snapshot["body"], json!("bad text"));
    let reports: Value = serde_json::from_str(&reports).unwrap();
    assert_eq!(reports, json!([receipt.report_id]));
    assert_eq!(state, "ready");

    // 4. Timeout user-bad (60s) -> reads 200, writes 403 account_timed_out (including agent acting_for and MCP!).
    svc.act(
        &mod1,
        ActInput {
            scope_id: "scope-a".to_owned(),
            target_type: "Post".to_owned(),
            target_id: "post-1".to_owned(),
            action: "timeout".to_owned(),
            sanitized_reason: "Spam cooldown".to_owned(),
            internal_note: None,
            duration_seconds: Some(60),
            report_ids: vec![],
        },
    )
    .await
    .expect("timeout succeeds despite failing notifier");

    let auth: Arc<dyn Authenticator> = Arc::new(ModerationAuthenticator::new(
        svc.reader(),
        Arc::new(TokenAuth),
        AuthenticatorOptions {
            clock: Some(Arc::clone(&clock)),
            ..AuthenticatorOptions::default()
        },
    ));

    let route_handler: superschematic_http_runtime::mcp::BytesHandler = {
        let auth = Arc::clone(&auth);
        Arc::new(move |req: Request<Bytes>| {
            let auth = Arc::clone(&auth);
            Box::pin(async move {
                let (parts, _body) = req.into_parts();
                match check_service_and_auth(&parts, None, None, Some(auth.as_ref()), &[], None)
                    .await
                {
                    Ok(_pair) => Response::builder()
                        .status(StatusCode::OK)
                        .header("content-type", "application/json")
                        .body(Bytes::from_static(br#"{"ok":true}"#))
                        .unwrap(),
                    Err(err) => error_bytes_response(err),
                }
            })
        })
    };

    let tools_json = r#"[
        {"name":"get_post","inputSchema":{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]},"operation":"posts.get","method":"GET","path":"/api/posts/{id}","arguments":[{"name":"id","key":"id","in":"path"}]},
        {"name":"create_post","inputSchema":{"type":"object"},"operation":"posts.create","method":"POST","path":"/api/posts","arguments":[]}
    ]"#;
    let ops = [
        OperationInfo {
            namespace: "posts",
            name: "get",
            method: "GET",
            path: "/api/posts/{id}",
            requires_auth: true,
            permissions: &[],
            require_ownership: false,
            manual: false,
            rate_limit: None,
            body_limit: None,
            service: None,
        },
        OperationInfo {
            namespace: "posts",
            name: "create",
            method: "POST",
            path: "/api/posts",
            requires_auth: true,
            permissions: &[],
            require_ownership: false,
            manual: false,
            rate_limit: None,
            body_limit: None,
            service: None,
        },
    ];
    let mcp = DirectMount {
        api: "test-api",
        version: "1.0.0",
        requires_auth: true,
        tools: tools_json,
        operations: &ops,
        routes: Arc::clone(&route_handler),
        checks: None,
        manual_routes: false,
        authenticator: Some(Arc::clone(&auth)),
        service_authenticator: None,
    }
    .build(&EndpointOptions::default())
    .expect("build mcp endpoint");

    // Timed-out user: GET succeeds, POST REST & behavior op fail with 403 account_timed_out.
    let get_req = Request::builder()
        .method(Method::GET)
        .uri("/api/posts/post-1")
        .header("authorization", "Bearer bad")
        .header("x-scope-id", "scope-a")
        .body(Bytes::new())
        .unwrap();
    assert_eq!(route_handler(get_req).await.status(), StatusCode::OK);

    for (path, token) in [
        ("/api/posts", "Bearer bad"),
        ("/api/post/post-1/comments/post", "Bearer bad"),
        ("/api/posts", "Bearer agent-for-bad"),
    ] {
        let req = Request::builder()
            .method(Method::POST)
            .uri(path)
            .header("authorization", token)
            .header("x-scope-id", "scope-a")
            .body(Bytes::new())
            .unwrap();
        let resp = route_handler(req).await;
        assert_eq!(resp.status(), StatusCode::FORBIDDEN);
        let body: Value = serde_json::from_slice(resp.body()).unwrap();
        assert_eq!(body["code"], json!(CODE_ACCOUNT_TIMED_OUT));
        assert!(body["details"]["expiresAt"].is_string());
    }

    // Timed-out MCP: read tool succeeds; mutating tool for agent actingFor returns account_timed_out!
    let mcp_read = Request::builder()
        .method(Method::POST)
        .uri("/api/mcp")
        .header("content-type", "application/json")
        .header("accept", "application/json, text/event-stream")
        .header("authorization", "Bearer bad")
        .header("x-scope-id", "scope-a")
        .body(Bytes::from_static(
            br#"{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_post","arguments":{"id":"post-1"}}}"#,
        ))
        .unwrap();
    let mcp_read_resp = mcp.handle(mcp_read).await;
    assert_eq!(mcp_read_resp.status(), StatusCode::OK);
    let mcp_read_text = String::from_utf8_lossy(mcp_read_resp.body());
    assert!(
        !mcp_read_text.contains(CODE_ACCOUNT_TIMED_OUT),
        "{mcp_read_text}"
    );

    let mcp_write = Request::builder()
        .method(Method::POST)
        .uri("/api/mcp")
        .header("content-type", "application/json")
        .header("accept", "application/json, text/event-stream")
        .header("authorization", "Bearer agent-for-bad")
        .header("x-scope-id", "scope-a")
        .body(Bytes::from_static(
            br#"{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"create_post","arguments":{}}}"#,
        ))
        .unwrap();
    let mcp_write_resp = mcp.handle(mcp_write).await;
    let mcp_write_text = String::from_utf8_lossy(mcp_write_resp.body());
    assert!(
        mcp_write_text.contains(CODE_ACCOUNT_TIMED_OUT),
        "{mcp_write_text}"
    );

    // Advance clock past expiry -> writes succeed again automatically.
    *clock_state.lock().unwrap() = base_time + Duration::from_secs(120);
    let post_expiry_req = Request::builder()
        .method(Method::POST)
        .uri("/api/posts")
        .header("authorization", "Bearer bad")
        .header("x-scope-id", "scope-a")
        .body(Bytes::new())
        .unwrap();
    assert_eq!(
        route_handler(post_expiry_req).await.status(),
        StatusCode::OK
    );

    // 5. Ban user-bad -> 403 account_banned everywhere + MemoryStore revocation signal!
    svc.act(
        &mod1,
        ActInput {
            scope_id: "scope-a".to_owned(),
            target_type: "Post".to_owned(),
            target_id: "post-1".to_owned(),
            action: "ban".to_owned(),
            sanitized_reason: "Severe abuse".to_owned(),
            internal_note: None,
            duration_seconds: None,
            report_ids: vec![],
        },
    )
    .await
    .expect("ban succeeds");

    {
        let revs = revocations.lock().unwrap();
        assert_eq!(revs.len(), 1);
        assert_eq!(revs[0].principal_id, "user-bad");
        assert_eq!(revs[0].kind, "ban");
    }

    for token in ["Bearer bad", "Bearer agent-for-bad"] {
        let req = Request::builder()
            .method(Method::GET)
            .uri("/api/posts/post-1")
            .header("authorization", token)
            .header("x-scope-id", "scope-a")
            .body(Bytes::new())
            .unwrap();
        let resp = route_handler(req).await;
        assert_eq!(resp.status(), StatusCode::FORBIDDEN);
        let body: Value = serde_json::from_slice(resp.body()).unwrap();
        assert_eq!(body["code"], json!(CODE_ACCOUNT_BANNED));
        assert!(body["details"]["expiresAt"].is_null());

        // Banned user/agent is also rejected immediately on /api/mcp.
        let mcp_req = Request::builder()
            .method(Method::POST)
            .uri("/api/mcp")
            .header("content-type", "application/json")
            .header("accept", "application/json, text/event-stream")
            .header("authorization", token)
            .header("x-scope-id", "scope-a")
            .body(Bytes::from_static(
                br#"{"jsonrpc":"2.0","id":3,"method":"tools/list"}"#,
            ))
            .unwrap();
        let mcp_resp = mcp.handle(mcp_req).await;
        assert_eq!(mcp_resp.status(), StatusCode::FORBIDDEN);
        assert!(String::from_utf8_lossy(mcp_resp.body()).contains(CODE_ACCOUNT_BANNED));
    }

    // Logout stays accessible while banned.
    let logout_req = Request::builder()
        .method(Method::POST)
        .uri("/api/auth/logout")
        .header("authorization", "Bearer bad")
        .header("x-scope-id", "scope-a")
        .body(Bytes::new())
        .unwrap();
    assert_eq!(route_handler(logout_req).await.status(), StatusCode::OK);

    // 6. Tombstone masking for non-moderators vs unmasked for moderators.
    let cfg = ModerationTombstone {
        field: "body".to_owned(),
        moderator_permission: "moderation.act".to_owned(),
    };
    let mut public_view = Map::new();
    public_view.insert("id".to_owned(), json!("post-1"));
    public_view.insert("body".to_owned(), json!("bad text"));
    public_view.insert("moderationRemovedBy".to_owned(), json!("mod-1"));
    apply_tombstone(
        &mut public_view,
        Some("2026-06-01T12:00:00Z"),
        Some("Removed for spam"),
        Some(&reporter),
        &cfg,
    );
    assert!(public_view["body"].is_null());
    assert!(!public_view.contains_key("moderationRemovedBy"));
    assert_eq!(public_view["tombstone"]["removed"], json!(true));
    assert_eq!(
        public_view["tombstone"]["reason"],
        json!("Removed for spam")
    );

    let mut mod_view = Map::new();
    mod_view.insert("id".to_owned(), json!("post-1"));
    mod_view.insert("body".to_owned(), json!("bad text"));
    mod_view.insert("moderationRemovedBy".to_owned(), json!("mod-1"));
    apply_tombstone(
        &mut mod_view,
        Some("2026-06-01T12:00:00Z"),
        Some("Removed for spam"),
        Some(&mod1),
        &cfg,
    );
    assert_eq!(mod_view["body"], json!("bad text"));
    assert_eq!(mod_view["moderationRemovedBy"], json!("mod-1"));
}

/// A user's id as a database holds it, and in base62, as a principal's
/// subject holds an `Identity.UUID`.
const AUTHOR: &str = "0f8b6c4e-1b2a-4c3d-9e8f-123456789abc";
const AUTHOR_SUBJECT: &str = "TKbHsHDO6x9RCjbs5c2u4";

/// Authenticates every request as its principal.
struct As(Principal);

#[async_trait]
impl Authenticator for As {
    async fn authenticate(&self, _request: &Parts) -> Result<Option<Principal>, ApiError> {
        Ok(Some(self.0.clone()))
    }
}

/// The code a write by `principal` is refused with, through `reader`.
async fn refusal(
    reader: &Arc<dyn RestrictionReader>,
    principal: Principal,
    now: SystemTime,
) -> Option<String> {
    let auth = ModerationAuthenticator::new(
        Arc::clone(reader),
        Arc::new(As(principal)),
        AuthenticatorOptions {
            clock: Some(Arc::new(move || now)),
            ..AuthenticatorOptions::default()
        },
    );
    let (parts, ()) = Request::builder()
        .method(Method::POST)
        .uri("/api/posts")
        .body(())
        .unwrap()
        .into_parts();
    auth.authenticate(&parts).await.err().map(|err| err.code)
}

/// A database holds a UUID author hyphenated, and a caller's subject is that
/// UUID in base62: a ban or a timeout made through `act` holds the caller
/// all the same, whichever form a restriction was stored in.
#[tokio::test]
async fn restrictions_hold_an_author_whose_field_is_a_uuid() {
    let now = UNIX_EPOCH + Duration::from_secs(1_780_315_200); // 2026-06-01T12:00:00Z
    let conn = open_moderation_db();
    conn.lock()
        .unwrap()
        .execute(
            "UPDATE post SET created_by = ?1 WHERE id = 'post-1'",
            [AUTHOR],
        )
        .unwrap();
    let target = TargetConfig {
        table: "Post".to_owned(),
        sql_table: "post".to_owned(),
        key_column: "id".to_owned(),
        reasons: vec!["spam".to_owned()],
        moderator_permission: "moderation.act".to_owned(),
        escalate_permission: None,
        owner_permission: None,
        tombstone_field: "body".to_owned(),
        author_field: "createdBy".to_owned(),
        author_column: "created_by".to_owned(),
    };
    let svc = SqliteModerationService::new(SqliteServiceOptions {
        connection: Arc::clone(&conn),
        reports_table: "moderation_report".to_owned(),
        restrictions_table: "moderation_restriction".to_owned(),
        audit_table: "moderation_decision".to_owned(),
        escalations_table: None,
        targets: BTreeMap::from([("Post".to_owned(), target)]),
        // The caller sees the post alone, whose row leaves its author out,
        // as a generated repository's does a relation's key.
        read_target: Some(Arc::new(|caller: &Principal, _: &str, id: &str| {
            let seen = caller.subject == "reader" && id == "post-1";
            Box::pin(async move { Ok(seen.then(Map::new)) })
        })),
        permissions_of: None,
        memory_store: None,
        notifier: None,
        clock: Some(Arc::new(move || now)),
        on_best_effort_err: None,
    });
    let input = |action: &str| ActInput {
        scope_id: String::new(),
        target_type: "Post".to_owned(),
        target_id: "post-1".to_owned(),
        action: action.to_owned(),
        sanitized_reason: "Spam".to_owned(),
        internal_note: None,
        duration_seconds: Some(60),
        report_ids: vec![],
    };

    // A report reads the post as its caller, and its author from the stored
    // row; an act reads the stored row alone, which the moderator's caller
    // may not see.
    let report = |by: &str| {
        let (svc, by) = (&svc, Principal::new(by, Vec::<String>::new()));
        async move {
            svc.report(
                &by,
                ReportInput {
                    scope_id: String::new(),
                    target_type: "Post".to_owned(),
                    target_id: "post-1".to_owned(),
                    reason: "spam".to_owned(),
                    note: None,
                },
            )
            .await
        }
    };
    report("reader").await.unwrap();
    assert_eq!(
        report("stranger").await.unwrap_err().status,
        StatusCode::NOT_FOUND
    );
    let reported: String = conn
        .lock()
        .unwrap()
        .query_row("SELECT target_author_id FROM moderation_report", [], |r| {
            r.get(0)
        })
        .unwrap();
    assert_eq!(reported, AUTHOR);

    // The generated servers' reader, over a file with the same table.
    let dir = std::env::temp_dir().join(format!("moderation-{}", uuid::Uuid::new_v4()));
    std::fs::create_dir_all(&dir).unwrap();
    let file = dir.join("moderation.db");
    let copy = Connection::open(&file).unwrap();
    copy.execute_batch(
        "CREATE TABLE moderation_restriction (id TEXT, scope_id TEXT, principal_id TEXT, kind TEXT, \
         sanitized_reason TEXT, internal_note TEXT, issued_by TEXT, starts_at TEXT, expires_at TEXT, revoked_at TEXT);",
    )
    .unwrap();
    let database = superschematic_http_runtime::orm::sqlite::Database::open(&file).unwrap();
    let tables = superschematic_http_runtime::orm::sqlite::Tables::new(Arc::new(database), || {
        unreachable!("the reader names no table of the definition")
    });
    let readers: [Arc<dyn RestrictionReader>; 2] = [
        svc.reader(),
        Arc::new(SqliteTableRestrictions::new(
            tables,
            "moderation_restriction",
        )),
    ];
    let copy_restrictions = || {
        copy.execute("DELETE FROM moderation_restriction", [])
            .unwrap();
        let from = conn.lock().unwrap();
        let mut rows = from
            .prepare(
                "SELECT id, principal_id, kind, starts_at, expires_at FROM moderation_restriction",
            )
            .unwrap();
        let rows = rows
            .query_map([], |r| {
                Ok((
                    r.get::<_, String>(0)?,
                    r.get::<_, String>(1)?,
                    r.get::<_, String>(2)?,
                    r.get::<_, String>(3)?,
                    r.get::<_, Option<String>>(4)?,
                ))
            })
            .unwrap();
        for row in rows {
            copy.execute(
                "INSERT INTO moderation_restriction (id, scope_id, principal_id, kind, sanitized_reason, starts_at, expires_at) \
                 VALUES (?1, '', ?2, ?3, 'Spam', ?4, ?5)",
                row.unwrap(),
            )
            .unwrap();
        }
    };

    let moderator = Principal::new("mod-1", ["moderation.act"]);
    for (stored, code) in [
        ("timeout", CODE_ACCOUNT_TIMED_OUT),
        ("ban", CODE_ACCOUNT_BANNED),
        // Not by act: written by the subject's own form.
        (AUTHOR_SUBJECT, CODE_ACCOUNT_BANNED),
    ] {
        let clear = "DELETE FROM moderation_restriction";
        conn.lock().unwrap().execute(clear, []).unwrap();
        if stored == AUTHOR_SUBJECT {
            conn.lock()
                .unwrap()
                .execute(
                    "INSERT INTO moderation_restriction (id, principal_id, kind, sanitized_reason, issued_by, starts_at) \
                     VALUES ('r-1', ?1, 'ban', 'Before', 'mod-1', '2026-05-01T00:00:00.000Z')",
                    [stored],
                )
                .unwrap();
        } else {
            svc.act(&moderator, input(stored)).await.unwrap();
        }
        copy_restrictions();
        for (i, reader) in readers.iter().enumerate() {
            for subject in [AUTHOR_SUBJECT, AUTHOR] {
                let user = Principal::new(subject, ["posts.write"]);
                assert_eq!(
                    refusal(reader, user, now).await.as_deref(),
                    Some(code),
                    "{stored}: reader {i}: the author {subject}"
                );
                let agent = Principal::new("agent-1", ["posts.write"])
                    .of_kind(PrincipalKind::Agent)
                    .acting_for(ActingFor {
                        kind: Some(PrincipalKind::User),
                        subject: subject.to_owned(),
                    });
                assert_eq!(
                    refusal(reader, agent, now).await.as_deref(),
                    Some(code),
                    "{stored}: reader {i}: an agent for the author {subject}"
                );
            }
            let other = Principal::new("1JwchoUsfFfo9IGmolouwH", ["posts.write"]);
            assert_eq!(refusal(reader, other, now).await, None, "{stored}: {i}");
        }
    }

    // A moderator cannot restrict themselves, whose subject is base62.
    let own = Principal::new(AUTHOR_SUBJECT, ["moderation.act"]);
    let err = svc.act(&own, input("ban")).await.expect_err("a self-ban");
    assert_eq!(err.code, CODE_CANNOT_RESTRICT_PEER_OR_OWNER);

    drop(copy);
    let _ = std::fs::remove_dir_all(&dir);
}
