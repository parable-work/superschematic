//! What the moderation service and its readers do, on the `Store` of the
//! test that runs them: tests/moderation.rs on SQLite, and
//! tests/moderation_postgres.rs on Postgres.

pub mod tenancy;

use std::collections::BTreeMap;
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use async_trait::async_trait;
use bytes::Bytes;
use http::request::Parts;
use http::{Method, Request, Response, StatusCode};
use serde_json::{json, Map, Value};
use superschematic_http_runtime::mcp::{DirectMount, EndpointOptions};
use superschematic_http_runtime::memorystore::{InProcessMemoryStore, MemoryStore};
use superschematic_http_runtime::moderation::{
    apply_tombstone, subscribe_ban_revocations, ActInput, AuthenticatorOptions, BanRevocationEvent,
    ClockFn, ModerationAuthenticator, ModerationNotifier, ModerationTombstone, PermissionsOfFn,
    QueueQuery, ReadTargetFn, ReportInput, RestrictionKind, RestrictionReader, TargetConfig,
    CODE_ACCOUNT_BANNED, CODE_ACCOUNT_TIMED_OUT, CODE_CANNOT_RESTRICT_PEER_OR_OWNER,
    CODE_DUPLICATE_REPORT,
};
use superschematic_http_runtime::{
    check_service_and_auth, error_bytes_response, ActingFor, ApiError, Authenticator,
    OperationInfo, Principal, PrincipalKind,
};

use crate::Store;

/// The structural tables as the generator writes them, and the tables of
/// the targets: `{uuid}`, `{time}` and `{json}` are the dialect's types.
pub const SCHEMA: &str = r#"
        CREATE TABLE post (
            id TEXT PRIMARY KEY,
            body TEXT,
            created_by TEXT NOT NULL,
            private_to TEXT,
            moderation_removed_at {time},
            moderation_tombstone_reason TEXT,
            moderation_removed_by TEXT
        );
        CREATE TABLE moderation_report (
            id {uuid} PRIMARY KEY,
            scope_id TEXT NOT NULL DEFAULT '',
            target_type TEXT NOT NULL,
            target_id TEXT NOT NULL,
            target_author_id TEXT,
            reporter_id TEXT NOT NULL,
            reason TEXT NOT NULL,
            note TEXT,
            status TEXT NOT NULL DEFAULT 'open',
            created_at {time} NOT NULL,
            resolved_at {time},
            resolved_by TEXT
        );
        CREATE UNIQUE INDEX moderation_report_open_unique
            ON moderation_report (scope_id, target_type, target_id, reporter_id)
            WHERE status = 'open';
        CREATE TABLE moderation_restriction (
            id {uuid} PRIMARY KEY,
            scope_id TEXT NOT NULL DEFAULT '',
            principal_id TEXT NOT NULL,
            kind TEXT NOT NULL,
            sanitized_reason TEXT NOT NULL,
            internal_note TEXT,
            issued_by TEXT NOT NULL,
            starts_at {time} NOT NULL,
            expires_at {time},
            revoked_at {time}
        );
        CREATE TABLE moderation_decision (
            id {uuid} PRIMARY KEY,
            scope_id TEXT NOT NULL DEFAULT '',
            decision_kind TEXT NOT NULL,
            actor_id TEXT NOT NULL,
            target_type TEXT NOT NULL,
            target_id TEXT NOT NULL,
            restricted_principal_id TEXT,
            sanitized_reason TEXT NOT NULL,
            internal_reason TEXT,
            report_ids {json} NOT NULL,
            enforced_at {time} NOT NULL
        );
        CREATE TABLE platform_escalation_queue (
            id {uuid} PRIMARY KEY,
            report_ids {json} NOT NULL,
            scope_id TEXT NOT NULL DEFAULT '',
            target_type TEXT NOT NULL,
            target_id TEXT NOT NULL,
            target_snapshot {json} NOT NULL,
            escalated_by TEXT NOT NULL,
            reason TEXT NOT NULL,
            internal_note TEXT,
            state TEXT NOT NULL DEFAULT 'ready',
            attempts INTEGER NOT NULL DEFAULT 0
        );
        CREATE TABLE note (
            id {uuid} PRIMARY KEY,
            created_by {uuid} NOT NULL,
            moderation_removed_at {time},
            moderation_tombstone_reason TEXT,
            moderation_removed_by TEXT
        );
        CREATE TABLE topic (
            slug TEXT PRIMARY KEY,
            created_by TEXT NOT NULL,
            moderation_removed_at {time},
            moderation_tombstone_reason TEXT,
            moderation_removed_by TEXT
        );
        INSERT INTO topic (slug, created_by) VALUES ('7', 'ada'), ('007', 'bea');
        INSERT INTO post (id, body, created_by, private_to) VALUES ('post-1', 'bad text', 'user-bad', NULL);
        INSERT INTO post (id, body, created_by, private_to) VALUES ('post-priv', 'secret', 'user-bad', 'user-other');
        INSERT INTO post (id, body, created_by, private_to) VALUES ('post-mod', 'mod post', 'mod-2', NULL);
        INSERT INTO post (id, body, created_by, private_to) VALUES ('post-owner', 'owner post', 'owner-1', NULL);
        "#;

/// What a case gives a service beside its database.
#[derive(Default)]
pub struct Options {
    pub escalations_table: Option<String>,
    pub targets: BTreeMap<String, TargetConfig>,
    pub read_target: Option<ReadTargetFn>,
    pub permissions_of: Option<PermissionsOfFn>,
    pub memory_store: Option<Arc<dyn MemoryStore>>,
    pub notifier: Option<Arc<dyn ModerationNotifier>>,
    pub clock: Option<ClockFn>,
}

/// The target whose rows `sql_table` holds by `key`.
pub fn target(sql_table: &str, key: &str) -> TargetConfig {
    TargetConfig {
        table: sql_table.to_owned(),
        sql_table: sql_table.to_owned(),
        key_column: key.to_owned(),
        reasons: vec!["spam".to_owned()],
        moderator_permission: "moderation.act".to_owned(),
        escalate_permission: None,
        owner_permission: None,
        tombstone_field: "body".to_owned(),
        author_field: "createdBy".to_owned(),
        author_column: "created_by".to_owned(),
    }
}

pub fn report_input(target_type: &str, target_id: &str) -> ReportInput {
    ReportInput {
        scope_id: String::new(),
        target_type: target_type.to_owned(),
        target_id: target_id.to_owned(),
        reason: "spam".to_owned(),
        note: None,
    }
}

pub fn act_input(target_type: &str, target_id: &str, action: &str) -> ActInput {
    ActInput {
        scope_id: String::new(),
        target_type: target_type.to_owned(),
        target_id: target_id.to_owned(),
        action: action.to_owned(),
        sanitized_reason: "Spam".to_owned(),
        internal_note: None,
        duration_seconds: (action == "timeout").then_some(60),
        report_ids: vec![],
    }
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

// One sequence: each step starts from the restrictions the last one left.
#[allow(clippy::cognitive_complexity)]
pub async fn auth_seam_guardrails_mcp_and_tombstones(database: Store) {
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

    let read_target: ReadTargetFn = {
        let db = database.clone();
        Arc::new(move |actor: &Principal, _tt: &str, tid: &str| {
            let db = db.clone();
            let actor = actor.clone();
            let sql =
                format!("SELECT id, body, created_by, private_to FROM post WHERE id = '{tid}'");
            Box::pin(async move {
                let Some(row) = db.rows(&sql).await.into_iter().next() else {
                    return Ok(None);
                };
                if let Some(p) = &row[3] {
                    if *p != actor.subject
                        && !actor.permissions.iter().any(|x| x == "moderation.act")
                    {
                        return Ok(None);
                    }
                }
                let columns = ["id", "body", "createdBy"];
                let fields = columns.iter().zip(row);
                Ok(Some(
                    fields
                        .map(|(name, text)| ((*name).to_owned(), json!(text)))
                        .collect(),
                ))
            })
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

    let (svc, readers) = database.service(Options {
        escalations_table: Some("platform_escalation_queue".to_owned()),
        targets,
        read_target: Some(read_target),
        permissions_of: Some(permissions_of),
        memory_store: Some(store),
        notifier: Some(Arc::new(FailingNotifier)),
        clock: Some(Arc::clone(&clock)),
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
    let escalations = database
        .rows(&format!(
            "SELECT target_snapshot, report_ids, state FROM platform_escalation_queue WHERE id = '{esc_id}'"
        ))
        .await;
    let [Some(snapshot), Some(reports), Some(state)] = &escalations[0][..] else {
        panic!("{escalations:?}");
    };
    let snapshot: Value = serde_json::from_str(snapshot).unwrap();
    assert_eq!(snapshot["body"], json!("bad text"));
    let reports: Value = serde_json::from_str(reports).unwrap();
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
        Arc::clone(&readers[0]),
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
pub async fn restrictions_hold_an_author_whose_field_is_a_uuid(database: Store) {
    let now = UNIX_EPOCH + Duration::from_secs(1_780_315_200); // 2026-06-01T12:00:00Z
    database
        .execute(&format!(
            "UPDATE post SET created_by = '{AUTHOR}' WHERE id = 'post-1'"
        ))
        .await;
    let (svc, readers) = database.service(Options {
        targets: BTreeMap::from([("Post".to_owned(), target("post", "id"))]),
        clock: Some(Arc::new(move || now)),
        ..Options::default()
    });
    let input = |action: &str| act_input("Post", "post-1", action);

    let moderator = Principal::new("mod-1", ["moderation.act"]);
    for (stored, code) in [
        ("timeout", CODE_ACCOUNT_TIMED_OUT),
        ("ban", CODE_ACCOUNT_BANNED),
        // Not by act: written by the subject's own form.
        (AUTHOR_SUBJECT, CODE_ACCOUNT_BANNED),
    ] {
        database.execute("DELETE FROM moderation_restriction").await;
        if stored == AUTHOR_SUBJECT {
            let id = uuid::Uuid::new_v4();
            database
                .execute(&format!(
                    "INSERT INTO moderation_restriction (id, principal_id, kind, sanitized_reason, issued_by, starts_at) \
                     VALUES ('{id}', '{stored}', 'ban', 'Before', 'mod-1', '2026-05-01T00:00:00.000Z')"
                ))
                .await;
        } else {
            svc.act(&moderator, input(stored)).await.unwrap();
        }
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
}

/// A report reads its target as its caller, and the author from the stored
/// row where the caller's leaves it out, as a generated repository's does a
/// relation's key. An act reads the stored row alone, which the moderator
/// may not see.
pub async fn a_report_reads_as_its_caller_and_a_decision_does_not(database: Store) {
    database
        .execute(&format!(
            "INSERT INTO note (id, created_by) VALUES ('{AUTHOR}', '{AUTHOR}')"
        ))
        .await;
    let read_target: ReadTargetFn = Arc::new(|caller: &Principal, _: &str, _: &str| {
        let seen = caller.subject == "reader";
        Box::pin(async move { Ok(seen.then(Map::new)) })
    });
    let (svc, _) = database.service(Options {
        targets: BTreeMap::from([("Note".to_owned(), target("note", "id"))]),
        read_target: Some(read_target),
        ..Options::default()
    });
    let report = report_input("Note", AUTHOR_SUBJECT);
    let stranger = Principal::new("stranger", ["posts.read"]);
    let err = svc.report(&stranger, report.clone()).await.unwrap_err();
    assert_eq!(err.status, StatusCode::NOT_FOUND);
    let reader = Principal::new("reader", ["posts.read"]);
    svc.report(&reader, report).await.unwrap();
    let reported = "SELECT target_author_id FROM moderation_report";
    assert_eq!(database.rows(reported).await, [[Some(AUTHOR.to_owned())]]);

    let moderator = Principal::new("mod-1", ["moderation.act"]);
    svc.act(&moderator, act_input("Note", AUTHOR_SUBJECT, "ban"))
        .await
        .unwrap();
    let banned = "SELECT principal_id FROM moderation_restriction";
    assert_eq!(database.rows(banned).await, [[Some(AUTHOR.to_owned())]]);
}

/// A route carries a UUID in base62, and a row holds it hyphenated: both
/// name the row and its open reports. A text key is matched as it is.
pub async fn a_target_is_found_by_either_form_of_its_key(database: Store) {
    database
        .execute(&format!(
            "INSERT INTO note (id, created_by) VALUES ('{AUTHOR}', '{AUTHOR}')"
        ))
        .await;
    let (svc, _) = database.service(Options {
        targets: BTreeMap::from([
            ("Note".to_owned(), target("note", "id")),
            ("Topic".to_owned(), target("topic", "slug")),
        ]),
        ..Options::default()
    });
    let mut reports = Vec::new();
    for (reporter, id) in [("ada", AUTHOR_SUBJECT), ("bea", AUTHOR)] {
        let reporter = Principal::new(reporter, ["posts.read"]);
        let receipt = svc.report(&reporter, report_input("Note", id)).await;
        reports.push(receipt.unwrap().report_id);
    }
    let authors = "SELECT DISTINCT target_author_id FROM moderation_report";
    assert_eq!(database.rows(authors).await, [[Some(AUTHOR.to_owned())]]);

    let ben = Principal::new("ben", ["posts.read"]);
    for (target_type, id) in [
        ("Note", "no-uuid"),
        ("Note", "0f8b6c4e-1b2a-4c3d-9e8f-000000000000"),
        ("Topic", "07"),
    ] {
        let missing = svc.report(&ben, report_input(target_type, id)).await;
        assert_eq!(missing.unwrap_err().status, StatusCode::NOT_FOUND, "{id}");
    }

    let moderator = Principal::new("mod-1", ["moderation.act"]);
    let done = svc
        .act(&moderator, act_input("Note", AUTHOR_SUBJECT, "remove"))
        .await
        .unwrap();
    let mut resolved = done.resolved_report_ids;
    resolved.sort();
    reports.sort();
    assert_eq!(resolved, reports);
    let removed = "SELECT id FROM note WHERE moderation_removed_at IS NOT NULL \
                   AND moderation_removed_by = 'mod-1' AND moderation_tombstone_reason = 'Spam'";
    assert_eq!(database.rows(removed).await, [[Some(AUTHOR.to_owned())]]);

    // A decision may name the reports it resolves, in either form.
    let mut reports = Vec::new();
    for slug in ["7", "007"] {
        let receipt = svc.report(&ben, report_input("Topic", slug)).await;
        reports.push(receipt.unwrap().report_id);
    }
    let mut other = act_input("Topic", "7", "dismiss");
    other.report_ids = vec![reports[1].clone()];
    let done = svc.act(&moderator, other).await.unwrap();
    assert!(done.resolved_report_ids.is_empty());
    let named: uuid::Uuid = reports[0].parse().unwrap();
    let mut own = act_input("Topic", "7", "ban");
    own.report_ids = vec![base62(named)];
    let done = svc.act(&moderator, own).await.unwrap();
    assert_eq!(done.resolved_report_ids, reports[..1]);
    let banned = "SELECT principal_id FROM moderation_restriction";
    assert_eq!(database.rows(banned).await, [[Some("ada".to_owned())]]);
}

fn base62(id: uuid::Uuid) -> String {
    let digits = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
    let (mut rest, mut text) = (id.as_u128(), Vec::new());
    while rest > 0 {
        text.push(digits[(rest % 62) as usize]);
        rest /= 62;
    }
    text.reverse();
    String::from_utf8(text).unwrap()
}

/// The queue groups the open reports by target, newest first, a page at a
/// time, with what its author was restricted by.
pub async fn the_queue_is_paged(database: Store) {
    let base = UNIX_EPOCH + Duration::from_secs(1_780_315_200); // 2026-06-01T12:00:00Z
    let now = Arc::new(Mutex::new(base));
    let clock: ClockFn = {
        let now = Arc::clone(&now);
        Arc::new(move || *now.lock().unwrap())
    };
    let (svc, _) = database.service(Options {
        targets: BTreeMap::from([
            ("Post".to_owned(), target("post", "id")),
            ("Topic".to_owned(), target("topic", "slug")),
        ]),
        clock: Some(clock),
        ..Options::default()
    });
    for (second, (reporter, target_type, id)) in (0..).zip([
        ("ben", "Post", "post-1"),
        ("ben", "Topic", "7"),
        ("ben", "Topic", "007"),
        ("cy", "Post", "post-1"),
    ]) {
        *now.lock().unwrap() = base + Duration::from_secs(second);
        let reporter = Principal::new(reporter, ["posts.read"]);
        let input = report_input(target_type, id);
        svc.report(&reporter, input).await.unwrap();
    }
    let moderator = Principal::new("mod-1", ["moderation.act"]);
    // It resolves the reports it names, which are none of these.
    let mut timeout = act_input("Post", "post-1", "timeout");
    timeout.report_ids = vec![uuid::Uuid::new_v4().to_string()];
    svc.act(&moderator, timeout).await.unwrap();

    let query = QueueQuery {
        limit: Some(2),
        ..QueueQuery::default()
    };
    let first = svc.queue(&moderator, query.clone()).await.unwrap();
    let ids = |items: &[superschematic_http_runtime::moderation::QueueItem]| {
        let ids = items.iter().map(|item| item.target_id.clone());
        ids.collect::<Vec<_>>()
    };
    assert_eq!(ids(&first.items), ["post-1", "007"]);
    let post = &first.items[0];
    assert_eq!(post.report_count, 2);
    assert_eq!(post.latest_reported_at, "2026-06-01T12:00:03.000Z");
    assert_eq!(post.reports[1].created_at, "2026-06-01T12:00:00.000Z");
    assert_eq!(post.reports[0].reporter_id, "cy");
    let history = &post.author_history;
    assert_eq!(history.prior_restrictions_count, 1);
    assert_eq!(
        history.active_restriction_kind,
        Some(RestrictionKind::Timeout)
    );
    assert_eq!(
        history.active_restriction_expires_at.as_deref(),
        Some("2026-06-01T12:01:03.000Z")
    );
    assert_eq!(first.items[1].author_history.prior_restrictions_count, 0);

    assert!(first.next.is_some());
    let query = QueueQuery {
        cursor: first.next,
        ..query
    };
    let last = svc.queue(&moderator, query).await.unwrap();
    assert_eq!(ids(&last.items), ["7"]);
    assert_eq!(last.next, None);

    let topics = QueueQuery {
        target_type: Some("Topic".to_owned()),
        ..QueueQuery::default()
    };
    let topics = svc.queue(&moderator, topics).await.unwrap();
    assert_eq!(ids(&topics.items), ["007", "7"]);

    let reader = Principal::new("ben", ["posts.read"]);
    let err = svc.queue(&reader, QueueQuery::default()).await.unwrap_err();
    assert_eq!(err.status, StatusCode::FORBIDDEN);
}

/// A duration no date can hold is the caller's error.
pub async fn a_timeout_past_the_last_date_is_refused(database: Store) {
    let (svc, _) = database.service(Options {
        targets: BTreeMap::from([("Post".to_owned(), target("post", "id"))]),
        ..Options::default()
    });
    let moderator = Principal::new("mod-1", ["moderation.act"]);
    for seconds in [300_000_000_000, i64::MAX] {
        let mut input = act_input("Post", "post-1", "timeout");
        input.duration_seconds = Some(seconds);
        let err = svc.act(&moderator, input).await.unwrap_err();
        assert_eq!(err.status, StatusCode::BAD_REQUEST, "{seconds}");
    }
}

/// A decision reads the target from its table, whatever its moderator sees
/// through `read_target`, and takes the author of a row that is gone from
/// its reports. The host's callbacks read through what the service reads
/// through, which the service must not hold.
pub async fn a_decision_reads_the_row_or_else_its_reports(database: Store) {
    let store = database.clone();
    let read_target: ReadTargetFn = Arc::new(move |actor, _, id| {
        let store = store.clone();
        let hidden = actor.subject == "mod-1";
        let sql = format!("SELECT created_by FROM post WHERE id = '{id}'");
        Box::pin(async move {
            let found = store.served_rows(&sql).await.into_iter().next();
            Ok(found
                .filter(|_| !hidden)
                .map(|row| Map::from_iter([("createdBy".to_owned(), json!(row[0]))])))
        })
    });
    let store = database.clone();
    let permissions_of: PermissionsOfFn = Arc::new(move |_, _| {
        let store = store.clone();
        Box::pin(async move {
            store.served_rows("SELECT 1").await;
            Ok(Vec::new())
        })
    });
    let (svc, _) = database.service(Options {
        targets: BTreeMap::from([("Post".to_owned(), target("post", "id"))]),
        escalations_table: Some("platform_escalation_queue".to_owned()),
        read_target: Some(read_target),
        permissions_of: Some(permissions_of),
        ..Options::default()
    });
    let reporter = Principal::new("ben", ["posts.read"]);
    let moderator = Principal::new("mod-1", ["moderation.act"]);

    let input = report_input("Post", "post-1");
    let report = svc.report(&reporter, input).await.unwrap().report_id;
    let input = act_input("Post", "post-1", "escalate");
    let done = svc.act(&moderator, input).await.unwrap();
    assert_eq!(done.resolved_report_ids, [report]);
    let snapshots = database
        .rows("SELECT target_snapshot FROM platform_escalation_queue")
        .await;
    let snapshot: Value = serde_json::from_str(snapshots[0][0].as_deref().unwrap()).unwrap();
    assert_eq!(snapshot["body"], json!("bad text"));

    let input = report_input("Post", "post-1");
    let report = svc.report(&reporter, input).await.unwrap().report_id;
    database
        .execute("DELETE FROM post WHERE id = 'post-1'")
        .await;
    // No report it names has an author.
    let mut input = act_input("Post", "post-1", "ban");
    input.report_ids = vec![uuid::Uuid::new_v4().to_string()];
    let err = svc.act(&moderator, input).await.unwrap_err();
    assert_eq!(err.status, StatusCode::BAD_REQUEST);
    let input = act_input("Post", "post-1", "ban");
    let done = svc.act(&moderator, input).await.unwrap();
    assert_eq!(done.resolved_report_ids, [report]);
    let banned = "SELECT principal_id FROM moderation_restriction";
    assert_eq!(database.rows(banned).await, [[Some("user-bad".to_owned())]]);
}

/// As the Go and TypeScript services: an escalation takes the moderator's
/// permission beside its own, and a queue.
pub async fn an_escalation_takes_both_permissions_and_a_queue(database: Store) {
    let mut post = target("post", "id");
    post.escalate_permission = Some("moderation.escalate".to_owned());
    let (svc, _) = database.service(Options {
        targets: BTreeMap::from([("Post".to_owned(), post)]),
        ..Options::default()
    });
    let input = || act_input("Post", "post-1", "escalate");
    for permission in ["moderation.act", "moderation.escalate"] {
        let one = Principal::new("mod-1", [permission]);
        let err = svc.act(&one, input()).await.unwrap_err();
        assert_eq!(err.status, StatusCode::FORBIDDEN, "{permission}");
    }
    let both = Principal::new("mod-1", ["moderation.act", "moderation.escalate"]);
    let err = svc.act(&both, input()).await.unwrap_err();
    assert_eq!(err.status, StatusCode::INTERNAL_SERVER_ERROR);
    let decisions = "SELECT id FROM moderation_decision";
    assert!(database.rows(decisions).await.is_empty());
}

/// An owner holds the target's `owner_permission` or the bare `owner`, and
/// only a holder of `owner_permission` restricts one. Go and TypeScript run
/// the same table over their own check.
pub async fn an_owner_is_restricted_by_the_owner_permission(database: Store) {
    const OWNER: Option<&str> = Some("moderation.owner");
    for (owner_permission, actor, author, allowed) in [
        (OWNER, "moderation.owner", "moderation.owner", true),
        (OWNER, "moderation.owner", "owner", true),
        (OWNER, "moderation.owner", "moderation.act", true),
        (OWNER, "posts.read", "moderation.owner", false),
        (OWNER, "posts.read", "owner", false),
        (OWNER, "posts.read", "moderation.act", false),
        (OWNER, "posts.read", "posts.read", true),
        // The bare permission makes an owner, and gives no right over one.
        (OWNER, "owner", "owner", false),
        (None, "moderation.owner", "owner", false),
        (None, "moderation.owner", "moderation.act", false),
    ] {
        let mut post = target("post", "id");
        post.owner_permission = owner_permission.map(ToOwned::to_owned);
        let (svc, _) = database.service(Options {
            targets: BTreeMap::from([("Post".to_owned(), post)]),
            permissions_of: Some(Arc::new(move |_, _| {
                Box::pin(async move { Ok(vec![author.to_owned()]) })
            })),
            ..Options::default()
        });
        let actor = Principal::new("mod-1", ["moderation.act", actor]);
        let done = svc.act(&actor, act_input("Post", "post-1", "ban")).await;
        let refused = done.err().map(|err| err.code);
        let expected = (!allowed).then(|| CODE_CANNOT_RESTRICT_PEER_OR_OWNER.to_owned());
        let held = &actor.permissions[1];
        assert_eq!(
            refused, expected,
            "{owner_permission:?}: {held} over {author}"
        );
    }
}
