//! The moderation service over a tenant's tables (#923, #931): each
//! statement keeps to the request's tenant, which the task holds as the
//! tenant layer sets it.

use std::collections::BTreeMap;
use std::sync::Arc;

use http::StatusCode;
use serde_json::{json, Value};
use superschematic_http_runtime::moderation::{ModerationHandler, ReadTargetFn, RestrictionReader};
use superschematic_http_runtime::tenancy::{scope_tenant, TenantContext};
use superschematic_http_runtime::{ApiError, Principal};

use super::{target, Options};
use crate::Store;

const ALPHA: &str = "00000000-0000-4000-8000-0000000000a1";
const BETA: &str = "00000000-0000-4000-8000-0000000000b2";

/// The moderation tables and a reported table, each a tenant's, as the
/// generator writes their tenant column. Each tenant has a post `post-1`.
pub const SCHEMA: &str = "CREATE TABLE post (
                tenant_id {uuid} NOT NULL, id TEXT NOT NULL, created_by TEXT NOT NULL,
                moderation_removed_at {time}, moderation_tombstone_reason TEXT, moderation_removed_by TEXT,
                PRIMARY KEY (tenant_id, id)
            );
            CREATE TABLE moderation_report (
                tenant_id {uuid} NOT NULL, id {uuid} PRIMARY KEY, scope_id TEXT NOT NULL DEFAULT '',
                target_type TEXT NOT NULL, target_id TEXT NOT NULL, target_author_id TEXT,
                reporter_id TEXT NOT NULL, reason TEXT NOT NULL, note TEXT,
                status TEXT NOT NULL DEFAULT 'open', created_at {time} NOT NULL,
                resolved_at {time}, resolved_by TEXT
            );
            CREATE UNIQUE INDEX one_open_report ON moderation_report
                (tenant_id, reporter_id, target_type, target_id) WHERE status = 'open';
            CREATE TABLE moderation_restriction (
                tenant_id {uuid} NOT NULL, id {uuid} PRIMARY KEY, scope_id TEXT NOT NULL DEFAULT '',
                principal_id TEXT NOT NULL, kind TEXT NOT NULL, sanitized_reason TEXT NOT NULL,
                internal_note TEXT, issued_by TEXT NOT NULL, starts_at {time} NOT NULL,
                expires_at {time}, revoked_at {time}
            );
            CREATE TABLE moderation_decision (
                tenant_id {uuid} NOT NULL, id {uuid} PRIMARY KEY, scope_id TEXT NOT NULL DEFAULT '',
                decision_kind TEXT NOT NULL, actor_id TEXT NOT NULL, target_type TEXT NOT NULL,
                target_id TEXT NOT NULL, restricted_principal_id TEXT, sanitized_reason TEXT NOT NULL,
                internal_reason TEXT, report_ids {json} NOT NULL, enforced_at {time} NOT NULL
            );
            CREATE TABLE escalation (
                tenant_id {uuid} NOT NULL, id {uuid} PRIMARY KEY, report_ids {json} NOT NULL,
                scope_id TEXT NOT NULL, target_type TEXT NOT NULL, target_id TEXT NOT NULL,
                target_snapshot {json} NOT NULL, escalated_by TEXT NOT NULL, reason TEXT NOT NULL,
                internal_note TEXT
            );
            INSERT INTO post (tenant_id, id, created_by) VALUES
                ('00000000-0000-4000-8000-0000000000a1', 'post-1', 'ada'),
                ('00000000-0000-4000-8000-0000000000b2', 'post-1', 'ada');";

type Service = Arc<dyn ModerationHandler>;
type Readers = [Arc<dyn RestrictionReader>; 2];

fn service(store: &Store) -> (Service, Readers) {
    let read_target: ReadTargetFn = Arc::new(|_, _, id| {
        let row = json!({ "id": id, "createdBy": "ada" });
        Box::pin(async move { Ok(row.as_object().cloned()) })
    });
    service_reading(store, Some(read_target))
}

/// The service, which for no `read_target` reads a target's row itself.
fn service_reading(store: &Store, read_target: Option<ReadTargetFn>) -> (Service, Readers) {
    store.service(Options {
        escalations_table: Some("escalation".to_owned()),
        targets: BTreeMap::from([("Post".to_owned(), target("post", "id"))]),
        read_target,
        ..Options::default()
    })
}

fn within(tenant: &str) -> TenantContext {
    TenantContext::for_test(tenant, None)
}

async fn report(service: &Service) -> Result<String, ApiError> {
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
async fn queue(service: &Service) -> Result<String, ApiError> {
    let page = service.queue(&moderator(), Default::default()).await?;
    Ok(serde_json::to_string(&page.items).unwrap())
}

/// The reports `action` on the post resolved.
async fn act(service: &Service, action: &str) -> Result<Vec<String>, ApiError> {
    let input: Value = json!({ "targetType": "Post", "targetId": "post-1", "action": action, "sanitizedReason": "Spam" });
    let done = service
        .act(&moderator(), serde_json::from_value(input).unwrap())
        .await?;
    Ok(done.resolved_report_ids)
}

/// Each row of `sql`'s one column, in order.
async fn column(store: &Store, sql: &str) -> Vec<String> {
    let rows = store.rows(sql).await;
    rows.into_iter().flatten().flatten().collect()
}

pub async fn the_queue_is_the_tenants(store: Store) {
    let seed = format!(
        "INSERT INTO moderation_report (tenant_id, id, target_type, target_id, reporter_id, reason, created_at)
         VALUES ('{ALPHA}', '00000000-0000-4000-8000-00000000000a', 'Post', 'post-1', 'ben', 'spam', '2026-01-01T00:00:00Z'),
                ('{BETA}', '00000000-0000-4000-8000-00000000000b', 'Post', 'post-2', 'ben', 'spam', '2026-01-01T00:00:00Z');"
    );
    store.execute(&seed).await;
    let (service, _) = service(&store);
    for (tenant, own, other) in [(ALPHA, "post-1", "post-2"), (BETA, "post-2", "post-1")] {
        let text = scope_tenant(within(tenant), queue(&service)).await.unwrap();
        assert!(text.contains(own) && !text.contains(other), "{text}");
    }
}

pub async fn a_report_and_a_decision_are_the_tenants(store: Store) {
    let (service, readers) = service(&store);
    let alpha = scope_tenant(within(ALPHA), report(&service)).await.unwrap();
    let beta = scope_tenant(within(BETA), report(&service)).await.unwrap();

    // A removal in alpha resolves and marks alpha's rows alone.
    let resolved = scope_tenant(within(ALPHA), act(&service, "remove")).await;
    assert_eq!(resolved.unwrap(), [alpha]);
    assert_eq!(
        column(
            &store,
            "SELECT tenant_id FROM moderation_report WHERE status = 'open'"
        )
        .await,
        [BETA]
    );
    assert_eq!(
        column(
            &store,
            "SELECT tenant_id FROM post WHERE moderation_removed_at IS NOT NULL"
        )
        .await,
        [ALPHA]
    );

    // A ban in beta holds in beta alone.
    let resolved = scope_tenant(within(BETA), act(&service, "ban")).await;
    assert_eq!(resolved.unwrap(), [beta]);
    for (tenant, banned, reader) in readers
        .iter()
        .flat_map(|reader| [(ALPHA, false, reader), (BETA, true, reader)])
    {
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
        column(&store, "SELECT tenant_id FROM escalation").await,
        [ALPHA]
    );
    assert_eq!(
        column(
            &store,
            "SELECT tenant_id || ' ' || decision_kind FROM moderation_decision ORDER BY 1"
        )
        .await,
        [
            format!("{ALPHA} escalate"),
            format!("{ALPHA} remove"),
            format!("{BETA} ban")
        ]
    );
}

pub async fn with_no_tenant_the_service_refuses(store: Store) {
    let (service, _) = service(&store);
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
            &store,
            "SELECT tenant_id FROM moderation_report WHERE status = 'open'"
        )
        .await,
        [ALPHA]
    );
}

/// With no `read_target` the service reads a target's row itself, and the
/// queue counts its author's restrictions: each in the tenant alone.
pub async fn a_target_and_its_authors_history_are_the_tenants(store: Store) {
    let seed = format!(
        "UPDATE post SET created_by = 'bea' WHERE tenant_id = '{BETA}';
         INSERT INTO post (tenant_id, id, created_by) VALUES ('{ALPHA}', 'post-a', 'ada');
         INSERT INTO moderation_restriction
            (tenant_id, id, principal_id, kind, sanitized_reason, issued_by, starts_at)
         VALUES ('{ALPHA}', '00000000-0000-4000-8000-00000000000c', 'bea', 'ban', 'Spam', 'mod', '2026-01-01T00:00:00Z');"
    );
    store.execute(&seed).await;
    let (service, _) = service_reading(&store, None);

    // Both tenants have a post-1: each report names its own post's author.
    for tenant in [ALPHA, BETA] {
        scope_tenant(within(tenant), report(&service))
            .await
            .unwrap();
    }
    assert_eq!(
        column(
            &store,
            "SELECT tenant_id || ' ' || target_author_id FROM moderation_report ORDER BY tenant_id"
        )
        .await,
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
            &store,
            &format!("SELECT principal_id FROM moderation_restriction WHERE tenant_id = '{BETA}'")
        )
        .await,
        ["bea"]
    );
    assert_eq!(
        column(
            &store,
            "SELECT tenant_id FROM post WHERE moderation_removed_at IS NOT NULL"
        )
        .await,
        [BETA]
    );
}

/// The same warmed reader must follow inserts and revocations immediately,
/// including when its next request comes from a different tenant.
pub async fn restriction_plans_never_cache_decisions(store: Store) {
    let (_, readers) = service(&store);
    let check = async |tenant: Option<&str>, expected: Option<&str>| {
        let tenant = tenant.map(within);
        for reader in &readers {
            let verdict = reader
                .active_restriction_in(
                    tenant.as_ref(),
                    &["ada".to_owned()],
                    "",
                    std::time::SystemTime::UNIX_EPOCH
                        + std::time::Duration::from_secs(1_770_000_000),
                )
                .await
                .unwrap();
            assert_eq!(
                verdict.as_ref().map(|v| v.sanitized_reason.as_str()),
                expected
            );
        }
    };
    check(Some(ALPHA), None).await;
    for (tenant, reason) in [(ALPHA, "first"), (BETA, "second")] {
        store
            .execute(&format!(
                "INSERT INTO moderation_restriction \
                 (tenant_id, id, principal_id, kind, sanitized_reason, issued_by, starts_at) \
                 VALUES ('{tenant}', '{tenant}', 'ada', 'ban', '{reason}', 'mod', \
                         '2024-01-01T00:00:00.000Z')"
            ))
            .await;
        check(Some(tenant), Some(reason)).await;
    }
    check(None, None).await;
    store
        .execute(&format!(
            "UPDATE moderation_restriction SET revoked_at = '2025-01-01T00:00:00.000Z' \
             WHERE tenant_id = '{ALPHA}'"
        ))
        .await;
    check(Some(ALPHA), None).await;
    check(Some(BETA), Some("second")).await;
    check(None, None).await;
}
