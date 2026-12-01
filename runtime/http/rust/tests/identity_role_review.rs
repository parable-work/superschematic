//! Reviewed role edits and grants (#625): descriptor parsing, SQLite store
//! atomicity (including AFTER INSERT triggers on `user_role_grant`), Postgres
//! dialect SQL formatting, and the full HTTP flow (propose, list, filter,
//! approve, deny, self-approval 403, replay 409, stale/missing 404).

mod support;

use std::sync::{Arc, Mutex};
use std::time::Duration;

use async_trait::async_trait;
use axum::body::Body;
use axum::Router;
use http::{Method, Request};
use serde_json::{json, Value};
use superschematic_http_runtime::identity::{
    hash_password, Client, ClientError, Config, Conn, Descriptor, Dialect, NewRoleProposal,
    NewUser, RoleInput, RoleReview, Service, SqlStore, SqlValue, Store, StoreError,
    UserAdministration, UserSessions, CODE_CONFLICT, CODE_FORBIDDEN, CODE_NOT_FOUND,
    CODE_NOT_PENDING, OPERATIONS, OP_APPROVE_ROLE_PROPOSAL, OP_DENY_ROLE_PROPOSAL,
    OP_LIST_ROLE_PROPOSALS, ROLE_PROPOSAL_KIND_GRANT_ROLE, ROLE_PROPOSAL_KIND_UPDATE_ROLE,
};
use superschematic_http_runtime::request_ids;
use support::{at, catalog, fixture, sqlite_with, TestDb};
use tower::ServiceExt;

const TEST_CONFIG: &str = r#"{"password": {"argon2": {"memoryKiB": 64, "iterations": 1, "parallelism": 1}}, "trustedOrigins": ["https://app.example.com"]}"#;
const PASSWORD: &str = "correct horse battery staple";
const MISSING_ID: &str = "0000000000000000000000";

const PROPOSAL_TABLE_DDL: &str = r#"
CREATE TABLE IF NOT EXISTS "user_role_proposal" (
    "id" TEXT PRIMARY KEY DEFAULT (
        lower(hex(randomblob(4))) || '-' ||
        lower(hex(randomblob(2))) || '-4' ||
        substr(lower(hex(randomblob(2))), 2) || '-' ||
        substr('89ab', abs(random()) % 4 + 1, 1) ||
        substr(lower(hex(randomblob(2))), 2) || '-' ||
        lower(hex(randomblob(6)))
    ),
    "kind" TEXT NOT NULL,
    "status" TEXT NOT NULL DEFAULT 'pending',
    "role" TEXT NOT NULL REFERENCES "role"("id") ON DELETE CASCADE,
    "user" TEXT REFERENCES "user"("id") ON DELETE CASCADE,
    "role_name" TEXT,
    "permissions" TEXT,
    "proposed_by" TEXT NOT NULL REFERENCES "user"("id") ON DELETE CASCADE,
    "proposed_at" TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    "decided_by" TEXT REFERENCES "user"("id") ON DELETE SET NULL,
    "decided_at" TEXT
);
CREATE TABLE IF NOT EXISTS "grant_audit_log" (
    "user_id" TEXT NOT NULL,
    "role_id" TEXT NOT NULL
);
CREATE TRIGGER IF NOT EXISTS "tr_grant_audit"
AFTER INSERT ON "user_role_grant"
BEGIN
    INSERT INTO "grant_audit_log" ("user_id", "role_id") VALUES (NEW."user_id", NEW."role_id");
END;
"#;

fn review_descriptor() -> String {
    support::descriptor(|d| {
        d["roleProposal"] = json!({
            "table": "user_role_proposal",
            "columns": {
                "id": "id",
                "kind": "kind",
                "status": "status",
                "role": "role",
                "user": "user",
                "roleName": "role_name",
                "permissions": "permissions",
                "proposedBy": "proposed_by",
                "proposedAt": "proposed_at",
                "decidedBy": "decided_by",
                "decidedAt": "decided_at"
            }
        });
    })
}

fn sqlite_review_db() -> TestDb {
    let ddl = format!("{}\n{PROPOSAL_TABLE_DDL}", fixture("sqlite/create.sql"));
    sqlite_with(&ddl)
}

struct Reply {
    status: u16,
    body: Value,
}

impl Reply {
    fn data(&self) -> &Value {
        &self.body["data"]
    }
}

struct Harness {
    db: TestDb,
    store: Arc<SqlStore>,
    service: Arc<Service>,
    router: Router,
    proposer_id: String,
    reviewer_id: String,
    target_id: String,
    role_id: String,
    proposer_token: String,
    reviewer_token: String,
}

async fn setup_harness() -> Harness {
    let db = sqlite_review_db();
    let store = Arc::new(db.store(&review_descriptor()));
    let config = Config::parse(TEST_CONFIG.as_bytes()).unwrap();
    let service = Arc::new(
        Service::new(store.clone(), config.clone())
            .unwrap()
            .with_clock(Arc::new(|| at(Duration::ZERO)))
            .with_role_review(RoleReview {
                permission: "identity.roles.review".to_owned(),
            })
            .unwrap(),
    );
    let router = service
        .router(
            Some(&UserSessions::default()),
            Some(&UserAdministration::default()),
        )
        .layer(axum::middleware::from_fn(request_ids));

    let make_user = |login: &str, name: &str| NewUser {
        login: login.to_owned(),
        name: name.to_owned(),
        password_hash: hash_password(PASSWORD, config.argon2_params()).unwrap(),
        at: at(Duration::ZERO),
    };
    let proposer = store
        .create_user(make_user("proposer@example.com", "Proposer"))
        .await
        .unwrap();
    let reviewer = store
        .create_user(make_user("reviewer@example.com", "Reviewer"))
        .await
        .unwrap();
    let target = store
        .create_user(make_user("target@example.com", "Target"))
        .await
        .unwrap();

    let writer_role = store
        .create_role(
            "role-writer",
            &[
                "identity.roles.read".to_owned(),
                "identity.roles.write".to_owned(),
                "orders.read".to_owned(),
                "orders.write".to_owned(),
            ],
        )
        .await
        .unwrap();
    let reviewer_role = store
        .create_role(
            "role-reviewer",
            &[
                "identity.roles.read".to_owned(),
                "identity.roles.write".to_owned(),
                "identity.roles.review".to_owned(),
                "orders.read".to_owned(),
                "orders.write".to_owned(),
            ],
        )
        .await
        .unwrap();
    let editor_role = store
        .create_role("editor", &["orders.read".to_owned()])
        .await
        .unwrap();

    store
        .grant_role(&proposer.id, &writer_role.id, at(Duration::ZERO))
        .await
        .unwrap();
    store
        .grant_role(&reviewer.id, &reviewer_role.id, at(Duration::ZERO))
        .await
        .unwrap();

    // Clear initial seed grant audit entries so tests observe only approval grants.
    db.client
        .execute(r#"DELETE FROM "grant_audit_log""#, &[])
        .await
        .unwrap();

    let mut h = Harness {
        db,
        store,
        service,
        router,
        proposer_id: proposer.id,
        reviewer_id: reviewer.id,
        target_id: target.id,
        role_id: editor_role.id,
        proposer_token: String::new(),
        reviewer_token: String::new(),
    };
    h.proposer_token = h.login("proposer@example.com").await;
    h.reviewer_token = h.login("reviewer@example.com").await;
    h
}

impl Harness {
    async fn send(&self, method: &str, path: &str, body: Option<Value>, token: &str) -> Reply {
        let mut request = Request::builder()
            .method(Method::from_bytes(method.as_bytes()).unwrap())
            .uri(path)
            .header("host", "api.example.com")
            .header("sec-fetch-site", "same-origin");
        if !token.is_empty() {
            request = request.header("authorization", format!("Bearer {token}"));
        }
        let body = body.map_or_else(Body::empty, |b| Body::from(b.to_string()));
        let response = self
            .router
            .clone()
            .oneshot(request.body(body).unwrap())
            .await
            .unwrap();
        let (parts, body) = response.into_parts();
        let bytes = axum::body::to_bytes(body, usize::MAX).await.unwrap();
        Reply {
            status: parts.status.as_u16(),
            body: serde_json::from_slice(&bytes).unwrap_or(Value::Null),
        }
    }

    async fn login(&self, login: &str) -> String {
        let reply = self
            .send(
                "POST",
                "/auth/login",
                Some(json!({"login": login, "password": PASSWORD})),
                "",
            )
            .await;
        assert_eq!(reply.status, 200, "login {login}: {}", reply.body);
        reply.data()["token"].as_str().unwrap().to_owned()
    }

    async fn grant_audit_count(&self) -> i64 {
        let rows = self
            .db
            .client
            .query(r#"SELECT COUNT(*) FROM "grant_audit_log""#, &[])
            .await
            .unwrap();
        match rows[0][0] {
            SqlValue::Int(n) => n,
            ref other => panic!("unexpected count value: {other:?}"),
        }
    }
}

#[test]
fn descriptor_parses_optional_role_proposal() {
    let parsed = Descriptor::parse(&review_descriptor()).unwrap();
    let proposal = parsed.role_proposal.as_ref().expect("roleProposal parsed");
    assert_eq!(proposal.table, "user_role_proposal");
    assert_eq!(proposal.columns.role_name, "role_name");
    assert_eq!(proposal.columns.proposed_by, "proposed_by");
    assert_eq!(proposal.columns.decided_at, "decided_at");

    let without_roles = support::descriptor(|d| {
        let obj = d.as_object_mut().unwrap();
        obj.remove("role");
        obj.remove("roleGrant");
        obj.insert(
            "roleProposal".to_owned(),
            json!({
                "table": "user_role_proposal",
                "columns": {
                    "id": "id",
                    "kind": "kind",
                    "status": "status",
                    "role": "role",
                    "user": "user",
                    "roleName": "role_name",
                    "permissions": "permissions",
                    "proposedBy": "proposed_by",
                    "proposedAt": "proposed_at",
                    "decidedBy": "decided_by",
                    "decidedAt": "decided_at"
                }
            }),
        );
    });
    assert!(matches!(
        Descriptor::parse(&without_roles),
        Err(StoreError::Descriptor(_))
    ));
}

#[tokio::test]
async fn routes_and_direct_mutation_guards() {
    let h = setup_harness().await;
    let paths: Vec<String> = h
        .service
        .routes::<()>(
            Some(&UserSessions::default()),
            Some(&UserAdministration::default()),
        )
        .into_iter()
        .map(|(method, path, _)| format!("{method} {path}"))
        .collect();
    for expected in [
        "GET /auth/admin/role-proposals",
        "POST /auth/admin/role-proposals/{id}/approve",
        "POST /auth/admin/role-proposals/{id}/deny",
    ] {
        assert!(paths.contains(&expected.to_owned()), "missing {expected}");
    }
    let review_ops = [
        OP_LIST_ROLE_PROPOSALS,
        OP_APPROVE_ROLE_PROPOSAL,
        OP_DENY_ROLE_PROPOSAL,
    ];
    for op in OPERATIONS {
        assert_eq!(op.role_review, review_ops.contains(&op.name));
    }

    // Invalid permission refused at Service::with_role_review.
    let cfg = Config::parse(TEST_CONFIG.as_bytes()).unwrap();
    let bad = Service::new(h.store.clone(), cfg)
        .unwrap()
        .with_role_review(RoleReview {
            permission: "not valid!".to_owned(),
        });
    assert!(bad.is_err());

    // Direct update_role and grant_role are refused when review is active.
    let caller = h
        .service
        .authenticate_token(
            &h.proposer_token,
            superschematic_http_runtime::identity::Transport::Bearer,
        )
        .await
        .unwrap();
    let err = h
        .service
        .update_role(
            &caller,
            &h.role_id,
            &RoleInput {
                name: "editor-2".to_owned(),
                permissions: vec!["orders.read".to_owned()],
            },
        )
        .await
        .unwrap_err();
    assert_eq!(err.code, CODE_FORBIDDEN);

    let err = h
        .service
        .grant_role(&caller, &h.target_id, &h.role_id)
        .await
        .unwrap_err();
    assert_eq!(err.code, CODE_FORBIDDEN);
}

#[tokio::test]
async fn update_role_proposal_flow_and_edge_cases() {
    let h = setup_harness().await;

    // Proposer submits an updateRole edit with empty permissions ([] must stay present).
    let proposed = h
        .send(
            "PUT",
            &format!("/auth/admin/roles/{}", h.role_id),
            Some(json!({"name": "editor-renamed", "permissions": []})),
            &h.proposer_token,
        )
        .await;
    assert_eq!(proposed.status, 200, "{}", proposed.body);
    let p = proposed.data();
    let proposal_id = p["id"].as_str().unwrap().to_owned();
    assert_eq!(p["kind"], ROLE_PROPOSAL_KIND_UPDATE_ROLE);
    assert_eq!(p["status"], "pending");
    assert_eq!(p["roleId"], h.role_id);
    assert_eq!(p["name"], "editor-renamed");
    assert_eq!(p["permissions"], json!([]));
    assert!(p.get("userId").is_none());
    assert_eq!(p["proposedBy"], h.proposer_id);
    assert!(p.get("decidedBy").is_none());

    // Role was NOT mutated yet.
    let unchanged = h.store.get_role(&h.role_id).await.unwrap();
    assert_eq!(unchanged.name, "editor");
    assert_eq!(unchanged.permissions, vec!["orders.read"]);

    // Proposer without review permission cannot list proposals.
    let forbidden_list = h
        .send("GET", "/auth/admin/role-proposals", None, &h.proposer_token)
        .await;
    assert_eq!(forbidden_list.status, 403);
    assert_eq!(forbidden_list.body["code"], CODE_FORBIDDEN);

    // Invalid ?status is refused with 400.
    let bad_status = h
        .send(
            "GET",
            "/auth/admin/role-proposals?status=bogus",
            None,
            &h.reviewer_token,
        )
        .await;
    assert_eq!(bad_status.status, 400);

    // Reviewer can list pending proposals.
    let listed = h
        .send(
            "GET",
            "/auth/admin/role-proposals?status=pending",
            None,
            &h.reviewer_token,
        )
        .await;
    assert_eq!(listed.status, 200);
    assert_eq!(listed.data().as_array().unwrap().len(), 1);

    // Reviewer cannot self-approve a proposal they opened.
    let self_proposed = h
        .send(
            "PUT",
            &format!("/auth/admin/roles/{}", h.role_id),
            Some(json!({"name": "self-edit", "permissions": ["orders.read"]})),
            &h.reviewer_token,
        )
        .await;
    assert_eq!(self_proposed.status, 200);
    let self_id = self_proposed.data()["id"].as_str().unwrap();
    let self_approve = h
        .send(
            "POST",
            &format!("/auth/admin/role-proposals/{self_id}/approve"),
            None,
            &h.reviewer_token,
        )
        .await;
    assert_eq!(self_approve.status, 403);
    assert_eq!(self_approve.body["code"], CODE_FORBIDDEN);

    // Reviewer approves proposer's updateRole proposal.
    let approved = h
        .send(
            "POST",
            &format!("/auth/admin/role-proposals/{proposal_id}/approve"),
            None,
            &h.reviewer_token,
        )
        .await;
    assert_eq!(approved.status, 200, "{}", approved.body);
    assert_eq!(approved.data()["status"], "approved");
    assert_eq!(approved.data()["decidedBy"], h.reviewer_id);
    assert!(approved.data()["decidedAt"].is_string());

    // Role is now updated atomically.
    let updated = h.store.get_role(&h.role_id).await.unwrap();
    assert_eq!(updated.name, "editor-renamed");
    assert!(updated.permissions.is_empty());

    // Re-approving or denying an already-approved proposal is 409 not_pending.
    let reapprove = h
        .send(
            "POST",
            &format!("/auth/admin/role-proposals/{proposal_id}/approve"),
            None,
            &h.reviewer_token,
        )
        .await;
    assert_eq!(reapprove.status, 409);
    assert_eq!(reapprove.body["code"], CODE_NOT_PENDING);

    let deny_after = h
        .send(
            "POST",
            &format!("/auth/admin/role-proposals/{proposal_id}/deny"),
            None,
            &h.reviewer_token,
        )
        .await;
    assert_eq!(deny_after.status, 409);
    assert_eq!(deny_after.body["code"], CODE_NOT_PENDING);
}

#[tokio::test]
async fn grant_role_proposal_triggers_and_deny_and_stale() {
    let h = setup_harness().await;

    // Propose a grantRole.
    let proposed = h
        .send(
            "PUT",
            &format!("/auth/admin/users/{}/roles/{}", h.target_id, h.role_id),
            None,
            &h.proposer_token,
        )
        .await;
    assert_eq!(proposed.status, 200, "{}", proposed.body);
    let p = proposed.data();
    let grant_id = p["id"].as_str().unwrap().to_owned();
    assert_eq!(p["kind"], ROLE_PROPOSAL_KIND_GRANT_ROLE);
    assert_eq!(p["status"], "pending");
    assert_eq!(p["userId"], h.target_id);
    assert_eq!(p["roleId"], h.role_id);
    assert!(p.get("name").is_none());
    assert!(p.get("permissions").is_none());

    // Grant has NOT fired yet.
    assert_eq!(h.grant_audit_count().await, 0);
    assert!(h.store.user_roles(&h.target_id).await.unwrap().is_empty());

    // Approving grantRole writes to user_role_grant and fires the trigger.
    let approved = h
        .send(
            "POST",
            &format!("/auth/admin/role-proposals/{grant_id}/approve"),
            None,
            &h.reviewer_token,
        )
        .await;
    assert_eq!(approved.status, 200, "{}", approved.body);
    assert_eq!(approved.data()["status"], "approved");
    assert_eq!(h.grant_audit_count().await, 1);
    let roles = h.store.user_roles(&h.target_id).await.unwrap();
    assert_eq!(roles.len(), 1);
    assert_eq!(roles[0].id, h.role_id);

    // Denying a pending proposal leaves role unchanged and refuses replay 409.
    let to_deny = h
        .send(
            "PUT",
            &format!("/auth/admin/roles/{}", h.role_id),
            Some(json!({"name": "never-applied", "permissions": ["orders.write"]})),
            &h.proposer_token,
        )
        .await;
    let deny_id = to_deny.data()["id"].as_str().unwrap().to_owned();
    let denied = h
        .send(
            "POST",
            &format!("/auth/admin/role-proposals/{deny_id}/deny"),
            None,
            &h.reviewer_token,
        )
        .await;
    assert_eq!(denied.status, 200, "{}", denied.body);
    assert_eq!(denied.data()["status"], "denied");
    assert_eq!(denied.data()["decidedBy"], h.reviewer_id);
    assert_eq!(h.store.get_role(&h.role_id).await.unwrap().name, "editor");

    let redeny = h
        .send(
            "POST",
            &format!("/auth/admin/role-proposals/{deny_id}/deny"),
            None,
            &h.reviewer_token,
        )
        .await;
    assert_eq!(redeny.status, 409);
    assert_eq!(redeny.body["code"], CODE_NOT_PENDING);

    // Missing proposal returns 404.
    let missing = h
        .send(
            "POST",
            &format!("/auth/admin/role-proposals/{MISSING_ID}/approve"),
            None,
            &h.reviewer_token,
        )
        .await;
    assert_eq!(missing.status, 404);
    assert_eq!(missing.body["code"], CODE_NOT_FOUND);

    // Rename conflict at approval returns 409 conflict and keeps proposal pending.
    let conflict_prop = h
        .send(
            "PUT",
            &format!("/auth/admin/roles/{}", h.role_id),
            Some(json!({"name": "taken-later", "permissions": ["orders.read"]})),
            &h.proposer_token,
        )
        .await;
    assert_eq!(conflict_prop.status, 200);
    let conflict_id = conflict_prop.data()["id"].as_str().unwrap().to_owned();
    h.store.create_role("taken-later", &[]).await.unwrap();
    let conflicted = h
        .send(
            "POST",
            &format!("/auth/admin/role-proposals/{conflict_id}/approve"),
            None,
            &h.reviewer_token,
        )
        .await;
    assert_eq!(conflicted.status, 409);
    assert_eq!(conflicted.body["code"], CODE_CONFLICT);

    // Deleting the target role makes the proposal stale -> 404.
    let temp = h.store.create_role("temp-role", &[]).await.unwrap();
    let stale_prop = h
        .send(
            "PUT",
            &format!("/auth/admin/roles/{}", temp.id),
            Some(json!({"name": "temp-renamed", "permissions": []})),
            &h.proposer_token,
        )
        .await;
    assert_eq!(stale_prop.status, 200);
    let stale_id = stale_prop.data()["id"].as_str().unwrap().to_owned();
    h.store.delete_role(&temp.id).await.unwrap();
    let stale_approve = h
        .send(
            "POST",
            &format!("/auth/admin/role-proposals/{stale_id}/approve"),
            None,
            &h.reviewer_token,
        )
        .await;
    assert_eq!(stale_approve.status, 404);
    assert_eq!(stale_approve.body["code"], CODE_NOT_FOUND);
}

struct RecordingPostgres {
    queries: Arc<Mutex<Vec<String>>>,
}

struct RecordingConn {
    queries: Arc<Mutex<Vec<String>>>,
}

#[async_trait]
impl Conn for RecordingConn {
    async fn query(
        &mut self,
        sql: &str,
        _args: &[SqlValue],
    ) -> Result<Vec<Vec<SqlValue>>, ClientError> {
        self.queries.lock().unwrap().push(sql.to_owned());
        if sql.starts_with("SELECT 1 FROM") {
            if sql.contains("<>") {
                return Ok(Vec::new());
            }
            return Ok(vec![vec![SqlValue::Int(1)]]);
        }
        if sql.starts_with("INSERT INTO") {
            return Ok(vec![vec![SqlValue::Text(
                "00000000-0000-4000-8000-000000000099".to_owned(),
            )]]);
        }
        Ok(vec![vec![
            SqlValue::Text("00000000-0000-4000-8000-000000000099".to_owned()),
            SqlValue::Text(ROLE_PROPOSAL_KIND_UPDATE_ROLE.to_owned()),
            SqlValue::Text("pending".to_owned()),
            SqlValue::Text("00000000-0000-4000-8000-000000000001".to_owned()),
            SqlValue::Null,
            SqlValue::Text("renamed".to_owned()),
            SqlValue::TextList(vec!["orders.read".to_owned()]),
            SqlValue::Text("00000000-0000-4000-8000-000000000002".to_owned()),
            SqlValue::Time(at(Duration::ZERO)),
            SqlValue::Null,
            SqlValue::Null,
        ]])
    }

    async fn execute(&mut self, sql: &str, _args: &[SqlValue]) -> Result<u64, ClientError> {
        self.queries.lock().unwrap().push(sql.to_owned());
        Ok(1)
    }

    async fn commit(self: Box<Self>) -> Result<(), ClientError> {
        Ok(())
    }

    async fn rollback(self: Box<Self>) -> Result<(), ClientError> {
        Ok(())
    }
}

#[async_trait]
impl Client for RecordingPostgres {
    fn dialect(&self) -> Dialect {
        Dialect::Postgres
    }

    async fn query(
        &self,
        sql: &str,
        _args: &[SqlValue],
    ) -> Result<Vec<Vec<SqlValue>>, ClientError> {
        self.queries.lock().unwrap().push(sql.to_owned());
        Ok(Vec::new())
    }

    async fn execute(&self, sql: &str, _args: &[SqlValue]) -> Result<u64, ClientError> {
        self.queries.lock().unwrap().push(sql.to_owned());
        Ok(1)
    }

    async fn begin(&self) -> Result<Box<dyn Conn + '_>, ClientError> {
        Ok(Box::new(RecordingConn {
            queries: Arc::clone(&self.queries),
        }))
    }
}

#[tokio::test]
async fn postgres_dialect_uses_numbered_placeholders_and_for_update() {
    let queries = Arc::new(Mutex::new(Vec::new()));
    let client = RecordingPostgres {
        queries: Arc::clone(&queries),
    };
    let store = SqlStore::new(client, &review_descriptor(), catalog()).unwrap();

    let created = store
        .create_role_proposal(NewRoleProposal {
            kind: ROLE_PROPOSAL_KIND_UPDATE_ROLE.to_owned(),
            role_id: "00000000-0000-4000-8000-000000000001".to_owned(),
            user_id: None,
            role_name: Some("renamed".to_owned()),
            permissions: Some(vec!["orders.read".to_owned()]),
            proposed_by: "00000000-0000-4000-8000-000000000002".to_owned(),
            proposed_at: at(Duration::ZERO),
        })
        .await
        .unwrap();
    assert_eq!(created.status, "pending");

    let denied = store
        .deny_role_proposal(
            &created.id,
            "00000000-0000-4000-8000-000000000003",
            at(Duration::from_secs(10)),
        )
        .await
        .unwrap();
    assert_eq!(denied.status, "denied");

    let recorded = queries.lock().unwrap().clone();
    assert!(
        recorded
            .iter()
            .any(|q| q.contains("INSERT INTO \"user_role_proposal\"") && q.contains("$7")),
        "expected Postgres numbered placeholders in insert: {recorded:?}"
    );
    assert!(
        recorded
            .iter()
            .any(|q| q.contains("FOR UPDATE") && q.contains("$1")),
        "expected FOR UPDATE in Postgres proposal lock: {recorded:?}"
    );
}
