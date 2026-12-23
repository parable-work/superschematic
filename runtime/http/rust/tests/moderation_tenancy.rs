//! The SQLite moderation service over a tenant's tables (#923, #931):
//! SQLite has no row-level security, so each statement keeps to the
//! request's tenant itself, which the task holds as the tenant layer sets
//! it.

use std::collections::BTreeMap;
use std::sync::{Arc, Mutex};

use http::StatusCode;
use rusqlite::Connection;
use serde_json::{json, Value};
use superschematic_http_runtime::moderation::sqlite::{
    SqliteModerationService, SqliteServiceOptions,
};
use superschematic_http_runtime::moderation::{ReadTargetFn, RestrictionReader, TargetConfig};
use superschematic_http_runtime::tenancy::{scope_tenant, TenantContext};
use superschematic_http_runtime::{ApiError, Principal};

const ALPHA: &str = "00000000-0000-4000-8000-0000000000a1";
const BETA: &str = "00000000-0000-4000-8000-0000000000b2";

/// The moderation tables and a reported table, each a tenant's, as the
/// generator writes their tenant column. Each tenant has a post `post-1`.
fn open() -> Arc<Mutex<Connection>> {
    let connection = Connection::open_in_memory().unwrap();
    connection
        .execute_batch(&format!(
            "CREATE TABLE post (
                tenant_id TEXT NOT NULL, id TEXT NOT NULL, created_by TEXT NOT NULL,
                moderation_removed_at TEXT, moderation_tombstone_reason TEXT, moderation_removed_by TEXT,
                PRIMARY KEY (tenant_id, id)
            );
            CREATE TABLE moderation_report (
                tenant_id TEXT NOT NULL, id TEXT PRIMARY KEY, scope_id TEXT NOT NULL DEFAULT '',
                target_type TEXT NOT NULL, target_id TEXT NOT NULL, target_author_id TEXT,
                reporter_id TEXT NOT NULL, reason TEXT NOT NULL, note TEXT,
                status TEXT NOT NULL DEFAULT 'open', created_at TEXT NOT NULL,
                resolved_at TEXT, resolved_by TEXT
            );
            CREATE UNIQUE INDEX one_open_report ON moderation_report
                (tenant_id, reporter_id, target_type, target_id) WHERE status = 'open';
            CREATE TABLE moderation_restriction (
                tenant_id TEXT NOT NULL, id TEXT PRIMARY KEY, scope_id TEXT NOT NULL DEFAULT '',
                principal_id TEXT NOT NULL, kind TEXT NOT NULL, sanitized_reason TEXT NOT NULL,
                internal_note TEXT, issued_by TEXT NOT NULL, starts_at TEXT NOT NULL,
                expires_at TEXT, revoked_at TEXT
            );
            CREATE TABLE moderation_decision (
                tenant_id TEXT NOT NULL, id TEXT PRIMARY KEY, scope_id TEXT NOT NULL DEFAULT '',
                decision_kind TEXT NOT NULL, actor_id TEXT NOT NULL, target_type TEXT NOT NULL,
                target_id TEXT NOT NULL, restricted_principal_id TEXT, sanitized_reason TEXT NOT NULL,
                internal_reason TEXT, report_ids TEXT NOT NULL, enforced_at TEXT NOT NULL
            );
            CREATE TABLE escalation (
                tenant_id TEXT NOT NULL, id TEXT PRIMARY KEY, report_ids TEXT NOT NULL,
                scope_id TEXT NOT NULL, target_type TEXT NOT NULL, target_id TEXT NOT NULL,
                target_snapshot TEXT NOT NULL, escalated_by TEXT NOT NULL, reason TEXT NOT NULL,
                internal_note TEXT
            );
            INSERT INTO post (tenant_id, id, created_by)
                VALUES ('{ALPHA}', 'post-1', 'ada'), ('{BETA}', 'post-1', 'ada');"
        ))
        .unwrap();
    Arc::new(Mutex::new(connection))
}

fn service(connection: &Arc<Mutex<Connection>>) -> SqliteModerationService {
    let read_target: ReadTargetFn = Arc::new(|_, _, id| {
        let row = json!({ "id": id, "createdBy": "ada" });
        Box::pin(async move { Ok(row.as_object().cloned()) })
    });
    service_reading(connection, Some(read_target))
}

/// The service, which for no `read_target` reads a target's row itself.
fn service_reading(
    connection: &Arc<Mutex<Connection>>,
    read_target: Option<ReadTargetFn>,
) -> SqliteModerationService {
    let post = TargetConfig {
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
    SqliteModerationService::new(SqliteServiceOptions {
        connection: Arc::clone(connection),
        reports_table: "moderation_report".to_owned(),
        restrictions_table: "moderation_restriction".to_owned(),
        audit_table: "moderation_decision".to_owned(),
        escalations_table: Some("escalation".to_owned()),
        targets: BTreeMap::from([("Post".to_owned(), post)]),
        read_target,
        permissions_of: None,
        memory_store: None,
        notifier: None,
        clock: None,
        on_best_effort_err: None,
    })
}

fn within(tenant: &str) -> TenantContext {
    TenantContext::for_test(tenant, None)
}

async fn report(service: &SqliteModerationService) -> Result<String, ApiError> {
    let input = json!({ "targetType": "Post", "targetId": "post-1", "reason": "spam" });
    let reporter = Principal::new("ben", ["posts.read"]);
    let receipt = service
        .report(&reporter, serde_json::from_value(input).unwrap())
        .await?;
    Ok(receipt.report_id)
}

fn moderator() -> Principal {
    Principal::new("mod", ["moderation.act"])
}

/// The reports the queue holds, as JSON text.
async fn queue(service: &SqliteModerationService) -> Result<String, ApiError> {
    let page = service.queue(&moderator(), Default::default()).await?;
    Ok(serde_json::to_string(&page.items).unwrap())
}

/// The reports `action` on the post resolved.
async fn act(service: &SqliteModerationService, action: &str) -> Result<Vec<String>, ApiError> {
    let input: Value = json!({ "targetType": "Post", "targetId": "post-1", "action": action, "sanitizedReason": "Spam" });
    let done = service
        .act(&moderator(), serde_json::from_value(input).unwrap())
        .await?;
    Ok(done.resolved_report_ids)
}

/// Each row of `sql`'s one column, in order.
fn column(connection: &Mutex<Connection>, sql: &str) -> Vec<String> {
    let connection = connection.lock().unwrap();
    let mut statement = connection.prepare(sql).unwrap();
    let rows = statement.query_map([], |row| row.get(0)).unwrap();
    rows.collect::<Result<_, _>>().unwrap()
}

#[tokio::test]
async fn the_queue_is_the_tenants() {
    let connection = open();
    let seed = format!(
        "INSERT INTO moderation_report (tenant_id, id, target_type, target_id, reporter_id, reason, created_at)
         VALUES ('{ALPHA}', 'report-a', 'Post', 'post-1', 'ben', 'spam', '2026-01-01T00:00:00Z'),
                ('{BETA}', 'report-b', 'Post', 'post-2', 'ben', 'spam', '2026-01-01T00:00:00Z');"
    );
    connection.lock().unwrap().execute_batch(&seed).unwrap();
    let service = service(&connection);
    for (tenant, own, other) in [(ALPHA, "post-1", "post-2"), (BETA, "post-2", "post-1")] {
        let text = scope_tenant(within(tenant), queue(&service)).await.unwrap();
        assert!(text.contains(own) && !text.contains(other), "{text}");
    }
}

#[tokio::test]
async fn a_report_and_a_decision_are_the_tenants() {
    let connection = open();
    let service = service(&connection);
    let alpha = scope_tenant(within(ALPHA), report(&service)).await.unwrap();
    let beta = scope_tenant(within(BETA), report(&service)).await.unwrap();

    // A removal in alpha resolves and marks alpha's rows alone.
    let resolved = scope_tenant(within(ALPHA), act(&service, "remove")).await;
    assert_eq!(resolved.unwrap(), [alpha]);
    assert_eq!(
        column(
            &connection,
            "SELECT tenant_id FROM moderation_report WHERE status = 'open'"
        ),
        [BETA]
    );
    assert_eq!(
        column(
            &connection,
            "SELECT tenant_id FROM post WHERE moderation_removed_at IS NOT NULL"
        ),
        [ALPHA]
    );

    // A ban in beta holds in beta alone.
    let resolved = scope_tenant(within(BETA), act(&service, "ban")).await;
    assert_eq!(resolved.unwrap(), [beta]);
    let reader = service.reader();
    for (tenant, banned) in [(ALPHA, false), (BETA, true)] {
        let active = reader
            .active_restriction_in(
                Some(&within(tenant)),
                &["ada".to_owned()],
                "",
                std::time::SystemTime::now() + std::time::Duration::from_secs(1),
            )
            .await
            .unwrap();
        assert_eq!(active.is_some(), banned, "{tenant}");
    }

    scope_tenant(within(ALPHA), act(&service, "escalate"))
        .await
        .unwrap();
    assert_eq!(
        column(&connection, "SELECT tenant_id FROM escalation"),
        [ALPHA]
    );
    assert_eq!(
        column(
            &connection,
            "SELECT tenant_id FROM moderation_decision ORDER BY enforced_at, rowid"
        ),
        [ALPHA, BETA, ALPHA]
    );
}

#[tokio::test]
async fn with_no_tenant_the_service_refuses() {
    let connection = open();
    let service = service(&connection);
    scope_tenant(within(ALPHA), report(&service)).await.unwrap();
    for refused in [
        report(&service).await.unwrap_err(),
        queue(&service).await.unwrap_err(),
        act(&service, "remove").await.unwrap_err(),
        act(&service, "dismiss").await.unwrap_err(),
    ] {
        assert_eq!(refused.status, StatusCode::FORBIDDEN, "{refused:?}");
    }
    assert_eq!(
        column(
            &connection,
            "SELECT tenant_id FROM moderation_report WHERE status = 'open'"
        ),
        [ALPHA]
    );
}

/// With no `read_target` the service reads a target's row itself, and the
/// queue counts its author's restrictions: each in the tenant alone.
#[tokio::test]
async fn a_target_and_its_authors_history_are_the_tenants() {
    let connection = open();
    let seed = format!(
        "UPDATE post SET created_by = 'bea' WHERE tenant_id = '{BETA}';
         INSERT INTO post (tenant_id, id, created_by) VALUES ('{ALPHA}', 'post-a', 'ada');
         INSERT INTO moderation_restriction
            (tenant_id, id, principal_id, kind, sanitized_reason, issued_by, starts_at)
         VALUES ('{ALPHA}', 'ban-a', 'bea', 'ban', 'Spam', 'mod', '2026-01-01T00:00:00Z');"
    );
    connection.lock().unwrap().execute_batch(&seed).unwrap();
    let service = service_reading(&connection, None);

    // Both tenants have a post-1: each report names its own post's author.
    for tenant in [ALPHA, BETA] {
        scope_tenant(within(tenant), report(&service))
            .await
            .unwrap();
    }
    assert_eq!(
        column(
            &connection,
            "SELECT tenant_id || ' ' || target_author_id FROM moderation_report ORDER BY tenant_id"
        ),
        [format!("{ALPHA} ada"), format!("{BETA} bea")]
    );

    // Alpha's ban of bea is no part of bea's history in beta.
    let page = scope_tenant(
        within(BETA),
        service.queue(&moderator(), Default::default()),
    )
    .await
    .unwrap();
    let history = &page.items[0].author_history;
    assert_eq!(history.prior_restrictions_count, 0);
    assert!(history.active_restriction_kind.is_none());

    // Alpha's post is not found in beta, nor anywhere with no tenant.
    let input = json!({ "targetType": "Post", "targetId": "post-a", "reason": "spam" });
    let report_a = || serde_json::from_value(input.clone()).unwrap();
    let reporter = Principal::new("ben", ["posts.read"]);
    let missing = scope_tenant(within(BETA), service.report(&reporter, report_a()));
    assert_eq!(missing.await.unwrap_err().status, StatusCode::NOT_FOUND);
    let refused = service.report(&reporter, report_a()).await.unwrap_err();
    assert_eq!(refused.status, StatusCode::FORBIDDEN);

    // A ban in beta is of beta's author, and a removal marks beta's row.
    scope_tenant(within(BETA), act(&service, "ban"))
        .await
        .unwrap();
    scope_tenant(within(BETA), act(&service, "remove"))
        .await
        .unwrap();
    assert_eq!(
        column(
            &connection,
            &format!("SELECT principal_id FROM moderation_restriction WHERE tenant_id = '{BETA}'")
        ),
        ["bea"]
    );
    assert_eq!(
        column(
            &connection,
            "SELECT tenant_id FROM post WHERE moderation_removed_at IS NOT NULL"
        ),
        [BETA]
    );
}
