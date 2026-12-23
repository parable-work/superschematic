//! Composable Moderation runtime and identity-seam enforcement (#931).
//!
//! Mirrors the TypeScript (`moderation.ts`) and Go (`moderation`) runtimes:
//! - [`ModerationAuthenticator`] wraps an inner [`Authenticator`] and checks
//!   active, unexpired, unrevoked restrictions for `principal.subject` and
//!   `principal.acting_for.subject` on every authenticated request.
//! - `ban` returns `403 account_banned` `{ reason, expiresAt: null }` across
//!   REST, behavior operations, and MCP (except status/logout escape hatches).
//! - `timeout` allows read-only methods (`GET`/`HEAD`/`OPTIONS`) and rejects
//!   mutating HTTP methods, mutating behavior ops, and mutating MCP tools with
//!   `403 account_timed_out` `{ reason, expiresAt }`.
//! - Hierarchy guardrails ([`check_restriction_hierarchy`]) prevent moderating
//!   peers or owners without an explicit `owner_permission`.
//! - Best-effort post-commit `MemoryStore` ban revocation publication and
//!   `@notifier` closed-loop notices never block or roll back enforcement.

use std::collections::{BTreeMap, BTreeSet};
use std::future::Future;
use std::pin::Pin;
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use async_trait::async_trait;
use http::request::Parts;
use http::{Method, StatusCode};
use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};

use crate::auth::{covers, Authenticator, Principal};
use crate::civil;
use crate::memorystore::{self, MemoryStore, Ref, Subscription};
use crate::tenancy::{tenant_of, TenantContext};
use crate::ApiError;

/// Canonical error codes raised by moderation enforcement and actions.
pub const CODE_ACCOUNT_BANNED: &str = "account_banned";
pub const CODE_ACCOUNT_TIMED_OUT: &str = "account_timed_out";
pub const CODE_CANNOT_RESTRICT_PEER_OR_OWNER: &str = "cannot_restrict_peer_or_owner";
pub const CODE_DUPLICATE_REPORT: &str = "duplicate_report";

/// Reserved `MemoryStore` declaration for real-time ban revocation signals.
pub const MODERATION_REVOCATION_DECLARATION: &str = "moderation-revocation";

/// Returns the `MemoryStore` channel [`Ref`] for ban revocation broadcasts.
#[must_use]
pub fn revocation_ref() -> Ref {
    Ref::new(MODERATION_REVOCATION_DECLARATION, "moderation:revocations")
}

/// Kind of active account restriction.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum RestrictionKind {
    Timeout,
    Ban,
}

impl RestrictionKind {
    #[must_use]
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Timeout => "timeout",
            Self::Ban => "ban",
        }
    }

    #[must_use]
    pub fn parse(value: &str) -> Option<Self> {
        match value {
            "timeout" => Some(Self::Timeout),
            "ban" => Some(Self::Ban),
            _ => None,
        }
    }
}

/// An active, unrevoked, unexpired restriction returned by a [`RestrictionReader`].
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ActiveRestriction {
    pub id: String,
    pub principal_id: String,
    pub kind: RestrictionKind,
    pub sanitized_reason: String,
    pub starts_at: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub expires_at: Option<String>,
}

/// Builds the canonical `403 account_banned` [`ApiError`].
#[must_use]
pub fn account_banned(reason: &str) -> ApiError {
    ApiError::new(StatusCode::FORBIDDEN, CODE_ACCOUNT_BANNED, reason).with_details(json!({
        "reason": reason,
        "expiresAt": Value::Null,
    }))
}

/// Builds the canonical `403 account_timed_out` [`ApiError`].
#[must_use]
pub fn account_timed_out(reason: &str, expires_at: Option<&str>) -> ApiError {
    ApiError::new(StatusCode::FORBIDDEN, CODE_ACCOUNT_TIMED_OUT, reason).with_details(json!({
        "reason": reason,
        "expiresAt": expires_at,
    }))
}

/// Builds the canonical `403 cannot_restrict_peer_or_owner` [`ApiError`].
#[must_use]
pub fn cannot_restrict_peer_or_owner(message: &str) -> ApiError {
    ApiError::new(
        StatusCode::FORBIDDEN,
        CODE_CANNOT_RESTRICT_PEER_OR_OWNER,
        message,
    )
}

/// Builds the canonical `409 duplicate_report` [`ApiError`].
#[must_use]
pub fn duplicate_report(message: &str) -> ApiError {
    ApiError::new(StatusCode::CONFLICT, CODE_DUPLICATE_REPORT, message)
}

/// Formats `t` as UTC RFC 3339 (`2026-06-01T12:00:00.000Z`).
#[must_use]
pub fn format_rfc3339(t: SystemTime) -> String {
    let dur = t.duration_since(UNIX_EPOCH).unwrap_or(Duration::ZERO);
    let total_secs = i64::try_from(dur.as_secs()).unwrap_or(i64::MAX);
    let millis = dur.subsec_millis();
    let (year, month, day) = civil::from_days(total_secs.div_euclid(86_400));
    let of_day = total_secs.rem_euclid(86_400);
    let hour = of_day / 3600;
    let minute = (of_day % 3600) / 60;
    let second = of_day % 60;
    format!("{year:04}-{month:02}-{day:02}T{hour:02}:{minute:02}:{second:02}.{millis:03}Z")
}

/// Subjects to check for active moderation restrictions: `principal.subject`
/// and `principal.acting_for.subject` when an agent acts for another principal.
#[must_use]
pub fn restriction_subjects(principal: &Principal) -> Vec<String> {
    let mut out = Vec::new();
    if !principal.subject.is_empty() {
        out.push(principal.subject.clone());
    }
    if let Some(acting_for) = &principal.acting_for {
        if !acting_for.subject.is_empty() && !out.iter().any(|s| s == &acting_for.subject) {
            out.push(acting_for.subject.clone());
        }
    }
    out
}

/// Reads active, unexpired, unrevoked restrictions for `subjects` within `scope_id`.
#[async_trait]
pub trait RestrictionReader: Send + Sync + 'static {
    async fn active_restriction(
        &self,
        subjects: &[String],
        scope_id: &str,
        now: SystemTime,
    ) -> Result<Option<ActiveRestriction>, ApiError>;

    /// Reads as [`RestrictionReader::active_restriction`] does, in `tenant`,
    /// the one the request resolved, which [`ModerationAuthenticator`] reads
    /// (#923). A reader of a tenant's restrictions implements it, and finds
    /// none with no tenant; one that does not, whose restrictions are no
    /// tenant's, answers its `active_restriction`.
    async fn active_restriction_in(
        &self,
        tenant: Option<&TenantContext>,
        subjects: &[String],
        scope_id: &str,
        now: SystemTime,
    ) -> Result<Option<ActiveRestriction>, ApiError> {
        let _ = tenant;
        self.active_restriction(subjects, scope_id, now).await
    }
}

/// Clock callback used for restriction expiry and audit timestamps.
pub type ClockFn = Arc<dyn Fn() -> SystemTime + Send + Sync>;

/// Scope extraction callback from an incoming HTTP request.
pub type ScopeIdFn = Arc<dyn Fn(&Parts) -> String + Send + Sync>;

/// Default status/logout paths that remain reachable while banned so a client
/// can inspect restriction state or sign out cleanly.
const DEFAULT_BAN_ALLOW_PATHS: &[&str] = &[
    "/api/auth/logout",
    "/api/auth/status",
    "/api/auth/me",
    "/api/auth/session",
    "/api/session/logout",
    "/api/moderation/status",
];

fn is_allowed_while_banned(path: &str, extra: &[String]) -> bool {
    let normalized = path.trim_end_matches('/');
    DEFAULT_BAN_ALLOW_PATHS
        .iter()
        .any(|p| p.trim_end_matches('/') == normalized)
        || extra.iter().any(|p| p.trim_end_matches('/') == normalized)
}

fn is_mcp_endpoint(path: &str) -> bool {
    let normalized = path.trim_end_matches('/');
    normalized == "/api/mcp" || normalized.ends_with("/api/mcp")
}

/// Options for [`ModerationAuthenticator`].
#[derive(Clone, Default)]
pub struct AuthenticatorOptions {
    /// Additional paths that remain accessible while banned.
    pub allow_paths_while_banned: Vec<String>,
    /// Extracts the scope id from the request (defaults to `X-Scope-Id` header or `""`).
    pub scope_id_of: Option<ScopeIdFn>,
    /// Clock used to compare restriction expiry (defaults to `SystemTime::now`).
    pub clock: Option<ClockFn>,
}

/// Identity-seam [`Authenticator`] wrapper enforcing active moderation
/// restrictions (`ban` and `timeout`) on every authenticated request (#931).
pub struct ModerationAuthenticator {
    reader: Arc<dyn RestrictionReader>,
    inner: Arc<dyn Authenticator>,
    allow_paths_while_banned: Vec<String>,
    scope_id_of: Option<ScopeIdFn>,
    clock: ClockFn,
}

impl ModerationAuthenticator {
    /// Wraps `inner` with moderation restriction enforcement backed by `reader`.
    #[must_use]
    pub fn new(
        reader: Arc<dyn RestrictionReader>,
        inner: Arc<dyn Authenticator>,
        options: AuthenticatorOptions,
    ) -> Self {
        Self {
            reader,
            inner,
            allow_paths_while_banned: options.allow_paths_while_banned,
            scope_id_of: options.scope_id_of,
            clock: options.clock.unwrap_or_else(|| Arc::new(SystemTime::now)),
        }
    }

    fn scope_id(&self, request: &Parts) -> String {
        if let Some(extract) = &self.scope_id_of {
            return extract(request);
        }
        request
            .headers
            .get("x-scope-id")
            .and_then(|v| v.to_str().ok())
            .map(|s| s.trim().to_owned())
            .unwrap_or_default()
    }
}

#[async_trait]
impl Authenticator for ModerationAuthenticator {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        let Some(principal) = self.inner.authenticate(request).await? else {
            return Ok(None);
        };
        let subjects = restriction_subjects(&principal);
        if subjects.is_empty() {
            return Ok(Some(principal));
        }
        let scope_id = self.scope_id(request);
        let now = (self.clock)();
        let tenant = tenant_of(&request.extensions);
        let Some(active) = self
            .reader
            .active_restriction_in(tenant.as_ref(), &subjects, &scope_id, now)
            .await?
        else {
            return Ok(Some(principal));
        };

        let path = request.uri.path();
        if active.kind == RestrictionKind::Ban {
            if is_allowed_while_banned(path, &self.allow_paths_while_banned) {
                return Ok(Some(principal));
            }
            return Err(account_banned(&active.sanitized_reason));
        }

        // Timeout: allow read-only HTTP methods and outer POST /api/mcp (the
        // inner route call re-runs this authenticator with its actual HTTP
        // method, rejecting mutating tools while allowing read-only tools).
        if matches!(request.method, Method::GET | Method::HEAD | Method::OPTIONS) {
            return Ok(Some(principal));
        }
        if is_mcp_endpoint(path) {
            return Ok(Some(principal));
        }
        Err(account_timed_out(
            &active.sanitized_reason,
            active.expires_at.as_deref(),
        ))
    }

    fn permits(&self, held: &[String], required: &[String]) -> bool {
        self.inner.permits(held, required)
    }

    fn has_own_matcher(&self) -> bool {
        self.inner.has_own_matcher()
    }

    async fn called(
        &self,
        principal: Option<&Principal>,
        operation: &str,
        method: &Method,
    ) -> Result<(), ApiError> {
        self.inner.called(principal, operation, method).await
    }
}

/// Checks whether any granted permission in `held` covers `required`.
#[must_use]
pub fn has_permission(held: &[String], required: &str) -> bool {
    !required.is_empty() && held.iter().any(|g| covers(g, required))
}

/// Enforces moderator hierarchy guardrails (#931):
/// - Cannot restrict yourself.
/// - Cannot restrict an owner unless you also hold `owner_permission`.
/// - Cannot restrict a peer moderator unless you hold `owner_permission`.
pub fn check_restriction_hierarchy(
    actor_id: &str,
    actor_permissions: &[String],
    target_principal_id: &str,
    target_permissions: &[String],
    moderator_permission: &str,
    owner_permission: Option<&str>,
) -> Result<(), ApiError> {
    if actor_id == target_principal_id {
        return Err(cannot_restrict_peer_or_owner(
            "Cannot restrict your own account",
        ));
    }
    let actor_is_owner = owner_permission.is_some_and(|p| has_permission(actor_permissions, p));
    let target_is_owner = owner_permission.is_some_and(|p| has_permission(target_permissions, p));
    if target_is_owner && !actor_is_owner {
        return Err(cannot_restrict_peer_or_owner(
            "Cannot restrict an account with owner permission",
        ));
    }
    let target_is_mod = has_permission(target_permissions, moderator_permission);
    if target_is_mod && !actor_is_owner {
        return Err(cannot_restrict_peer_or_owner(
            "Cannot restrict a peer moderator without owner permission",
        ));
    }
    Ok(())
}

/// Tombstone masking configuration carried by `@tableOperation` read/list views (#931).
#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ModerationTombstone {
    /// Wire field name masked to `null` when the row is tombstoned (e.g. `"body"`).
    pub field: String,
    /// Permission whose holders continue to see unmasked content and `moderationRemovedBy`.
    pub moderator_permission: String,
}

/// Masks a tombstoned row's content field for non-moderators and strips
/// internal moderator attribution (`moderationRemovedBy`) from public views.
pub fn apply_tombstone(
    view: &mut Map<String, Value>,
    removed_at: Option<&str>,
    tombstone_reason: Option<&str>,
    principal: Option<&Principal>,
    tombstone: &ModerationTombstone,
) {
    let is_mod =
        principal.is_some_and(|p| has_permission(&p.permissions, &tombstone.moderator_permission));
    if !is_mod {
        view.remove("moderationRemovedBy");
        view.remove("moderation_removed_by");
    }
    let is_removed = removed_at.is_some_and(|s| !s.is_empty());
    if !is_removed || is_mod {
        return;
    }
    if view.contains_key(&tombstone.field) {
        view.insert(tombstone.field.clone(), Value::Null);
    }
    view.insert(
        "tombstone".to_owned(),
        json!({
            "removed": true,
            "reason": tombstone_reason,
        }),
    );
}

/// Real-time ban revocation event published to `MemoryStore` when a `ban` commits.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct BanRevocationEvent {
    pub kind: String,
    pub principal_id: String,
    pub scope_id: String,
    pub reason: String,
    pub revoked_at: String,
}

/// Publishes a best-effort ban revocation signal to `MemoryStore`.
/// Never returns an error so enforcement cannot be blocked by cache/pubsub outages.
pub async fn publish_ban_revocation(
    store: Option<&dyn MemoryStore>,
    event: &BanRevocationEvent,
    on_error: Option<&(dyn Fn(&str) + Send + Sync)>,
) {
    let Some(store) = store else {
        return;
    };
    let payload = match serde_json::to_vec(event) {
        Ok(bytes) => bytes,
        Err(err) => {
            if let Some(cb) = on_error {
                cb(&err.to_string());
            }
            return;
        }
    };
    if let Err(err) = store.publish(&revocation_ref(), &payload).await {
        if let Some(cb) = on_error {
            cb(&err.to_string());
        }
    }
}

/// Subscribes to ban revocation broadcasts on `MemoryStore`.
pub async fn subscribe_ban_revocations<F>(
    store: &dyn MemoryStore,
    handler: F,
) -> Result<Subscription, memorystore::MemoryStoreError>
where
    F: Fn(BanRevocationEvent) + Send + Sync + 'static,
{
    let h: memorystore::Handler = Arc::new(move |bytes: &[u8]| {
        if let Ok(event) = serde_json::from_slice::<BanRevocationEvent>(bytes) {
            handler(event);
        }
    });
    store.subscribe(&revocation_ref(), h).await
}

/// Operations expanded by `@moderationOperations(Table)`.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum ModerationOp {
    Report,
    Queue,
    Act,
}

/// Configuration for one reportable table.
#[derive(Clone, Debug)]
pub struct TargetConfig {
    pub table: String,
    pub sql_table: String,
    pub key_column: String,
    pub reasons: Vec<String>,
    pub moderator_permission: String,
    pub escalate_permission: Option<String>,
    pub owner_permission: Option<String>,
    pub tombstone_field: String,
    pub author_field: String,
    pub author_column: String,
}

/// Input to `POST /api/<table>/{id}/report`.
#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ReportInput {
    #[serde(default)]
    pub scope_id: String,
    pub target_type: String,
    pub target_id: String,
    pub reason: String,
    #[serde(default)]
    pub details: Option<String>,
}

/// Output of `POST /api/<table>/{id}/report`.
#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ReportReceipt {
    pub report_id: String,
    pub target_type: String,
    pub target_id: String,
    pub status: String,
    pub created_at: String,
}

/// Query parameters for `GET /api/moderation/queue`.
#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct QueueQuery {
    #[serde(default)]
    pub scope_id: String,
    #[serde(default)]
    pub status: Option<String>,
    #[serde(default)]
    pub target_type: Option<String>,
    #[serde(default)]
    pub limit: Option<usize>,
    #[serde(default)]
    pub offset: Option<usize>,
}

/// Aggregated queue item for `GET /api/moderation/queue`.
#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct QueueItem {
    pub target_type: String,
    pub target_id: String,
    pub status: String,
    pub open_count: i64,
    pub reasons: Vec<String>,
    pub report_ids: Vec<String>,
    pub first_reported_at: String,
    pub latest_reported_at: String,
}

/// Paginated queue response.
#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct QueuePage {
    pub items: Vec<QueueItem>,
    pub has_more: bool,
}

/// Input to `POST /api/moderation/act`.
#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ActInput {
    #[serde(default)]
    pub scope_id: String,
    pub target_type: String,
    pub target_id: String,
    /// One of `"dismiss" | "remove" | "timeout" | "ban" | "escalate"`.
    pub action: String,
    pub sanitized_reason: String,
    #[serde(default)]
    pub internal_note: Option<String>,
    #[serde(default)]
    pub duration_seconds: Option<i64>,
    #[serde(default)]
    pub report_ids: Vec<String>,
}

/// Output of `POST /api/moderation/act`.
#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ActResult {
    pub decision_id: String,
    pub action: String,
    pub target_type: String,
    pub target_id: String,
    pub resolved_report_ids: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub restriction_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub expires_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub escalation_id: Option<String>,
    pub enforced_at: String,
}

/// Best-effort async notifier invoked after moderation enforcement commits.
#[async_trait]
pub trait ModerationNotifier: Send + Sync + 'static {
    async fn notify(&self, event: &str, recipient_id: &str, payload: Value) -> Result<(), String>;
}

/// Async future alias for target/permission callbacks.
pub type BoxFuture<'a, T> = Pin<Box<dyn Future<Output = T> + Send + 'a>>;

/// Reads a target row visible to `actor` (returns `Ok(None)` when absent or private).
pub type ReadTargetFn = Arc<
    dyn Fn(
            &Principal,
            &str,
            &str,
        ) -> BoxFuture<'static, Result<Option<Map<String, Value>>, ApiError>>
        + Send
        + Sync,
>;

/// Reads effective permissions of a target principal for hierarchy checks.
pub type PermissionsOfFn =
    Arc<dyn Fn(&str, &str) -> BoxFuture<'static, Result<Vec<String>, ApiError>> + Send + Sync>;

/// Best-effort error logger for post-commit side effects (notifier, revocation).
pub type BestEffortErrorFn = Arc<dyn Fn(&str, &str) + Send + Sync>;

#[cfg_attr(not(any(feature = "sqlite", feature = "postgres")), allow(dead_code))]
fn quote_ident(name: &str) -> String {
    format!("\"{}\"", name.replace('"', "\"\""))
}

#[cfg_attr(not(feature = "sqlite"), allow(dead_code))]
fn validate_action_input(
    actor: &Principal,
    target: &TargetConfig,
    input: &ActInput,
) -> Result<(), ApiError> {
    if !matches!(
        input.action.as_str(),
        "dismiss" | "remove" | "timeout" | "ban" | "escalate"
    ) {
        return Err(ApiError::bad_request(format!(
            "Unsupported moderation action {:?}",
            input.action
        )));
    }
    if input.sanitized_reason.trim().is_empty() {
        return Err(ApiError::bad_request("sanitizedReason is required"));
    }
    let required_perm = if input.action == "escalate" {
        target
            .escalate_permission
            .as_deref()
            .unwrap_or(&target.moderator_permission)
    } else {
        &target.moderator_permission
    };
    if !has_permission(&actor.permissions, required_perm) {
        return Err(ApiError::forbidden("Insufficient moderation permission"));
    }
    if input.action == "timeout" {
        match input.duration_seconds {
            Some(secs) if secs > 0 => {}
            _ => {
                return Err(ApiError::bad_request(
                    "timeout requires a positive durationSeconds",
                ));
            }
        }
    }
    Ok(())
}

#[cfg_attr(not(feature = "sqlite"), allow(dead_code))]
fn extract_author_id(row: &Map<String, Value>, target: &TargetConfig) -> Option<String> {
    row.get(&target.author_field)
        .or_else(|| row.get(&target.author_column))
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
        .map(ToOwned::to_owned)
}

#[cfg_attr(not(feature = "sqlite"), allow(dead_code))]
struct PostCommitEffects<'a> {
    memory_store: Option<&'a dyn MemoryStore>,
    notifier: Option<&'a dyn ModerationNotifier>,
    on_err: Option<&'a BestEffortErrorFn>,
    action: &'a str,
    next_status: &'a str,
    scope_id: &'a str,
    target_type: &'a str,
    target_id: &'a str,
    target_author_id: Option<&'a str>,
    sanitized_reason: &'a str,
    expires_at: Option<&'a str>,
    now_iso: &'a str,
    reporters: &'a BTreeSet<String>,
}

#[cfg_attr(not(feature = "sqlite"), allow(dead_code))]
async fn emit_post_commit_effects(fx: PostCommitEffects<'_>) {
    if fx.action == "ban" {
        if let Some(author) = fx.target_author_id {
            let ev = BanRevocationEvent {
                kind: "ban".to_owned(),
                principal_id: author.to_owned(),
                scope_id: fx.scope_id.to_owned(),
                reason: fx.sanitized_reason.to_owned(),
                revoked_at: fx.now_iso.to_owned(),
            };
            let cb_ref = fx.on_err.map(|f| {
                let f = Arc::clone(f);
                move |msg: &str| f("revocation", msg)
            });
            publish_ban_revocation(
                fx.memory_store,
                &ev,
                cb_ref.as_ref().map(|f| f as &(dyn Fn(&str) + Send + Sync)),
            )
            .await;
        }
    }

    if let Some(notifier) = fx.notifier {
        if matches!(fx.action, "timeout" | "ban") {
            if let Some(author) = fx.target_author_id {
                let payload = json!({
                    "kind": fx.action,
                    "sanitizedReason": fx.sanitized_reason,
                    "expiresAt": fx.expires_at,
                    "targetType": fx.target_type,
                    "targetId": fx.target_id,
                });
                if let Err(err) = notifier
                    .notify("moderation.restricted", author, payload)
                    .await
                {
                    if let Some(cb) = fx.on_err {
                        cb("notifier", &err);
                    }
                }
            }
        }
        for reporter in fx.reporters {
            let payload = json!({
                "outcome": fx.next_status,
                "targetType": fx.target_type,
                "targetId": fx.target_id,
            });
            if let Err(err) = notifier
                .notify("moderation.reportResolved", reporter, payload)
                .await
            {
                if let Some(cb) = fx.on_err {
                    cb("notifier", &err);
                }
            }
        }
    }
}

#[cfg_attr(not(feature = "sqlite"), allow(dead_code))]
fn aggregate_queue_rows(
    rows: Vec<(String, String, String, String, String, String)>,
    offset: usize,
    limit: usize,
) -> QueuePage {
    struct Bucket {
        target_type: String,
        target_id: String,
        status: String,
        open_count: i64,
        reasons: BTreeSet<String>,
        report_ids: Vec<String>,
        first_reported_at: String,
        latest_reported_at: String,
    }
    let mut order: Vec<(String, String)> = Vec::new();
    let mut buckets: BTreeMap<(String, String), Bucket> = BTreeMap::new();
    for (id, ttype, tid, reason, status, created_at) in rows {
        let key = (ttype.clone(), tid.clone());
        let entry = buckets.entry(key.clone()).or_insert_with(|| {
            order.push(key);
            Bucket {
                target_type: ttype,
                target_id: tid,
                status: status.clone(),
                open_count: 0,
                reasons: BTreeSet::new(),
                report_ids: Vec::new(),
                first_reported_at: created_at.clone(),
                latest_reported_at: created_at.clone(),
            }
        });
        entry.open_count += 1;
        entry.reasons.insert(reason);
        entry.report_ids.push(id);
        if created_at < entry.first_reported_at {
            entry.first_reported_at = created_at.clone();
        }
        if created_at > entry.latest_reported_at {
            entry.latest_reported_at = created_at;
        }
    }
    let all: Vec<QueueItem> = order
        .into_iter()
        .filter_map(|k| buckets.remove(&k))
        .map(|b| QueueItem {
            target_type: b.target_type,
            target_id: b.target_id,
            status: b.status,
            open_count: b.open_count,
            reasons: b.reasons.into_iter().collect(),
            report_ids: b.report_ids,
            first_reported_at: b.first_reported_at,
            latest_reported_at: b.latest_reported_at,
        })
        .collect();
    let total = all.len();
    let start = offset.min(total);
    let end = (start + limit).min(total);
    QueuePage {
        items: all[start..end].to_vec(),
        has_more: end < total,
    }
}

/// Transport- and database-agnostic moderation operations handler (#931),
/// held by generated Rust API crates so hostless builds stay driver-free.
#[async_trait]
pub trait ModerationHandler: Send + Sync + 'static {
    async fn report(
        &self,
        actor: &Principal,
        input: ReportInput,
    ) -> Result<ReportReceipt, ApiError>;
    async fn queue(&self, actor: &Principal, query: QueueQuery) -> Result<QueuePage, ApiError>;
    async fn act(&self, actor: &Principal, input: ActInput) -> Result<ActResult, ApiError>;
}

#[cfg(feature = "sqlite")]
pub mod sqlite {
    //! SQLite moderation service and restriction reader (#931).

    use std::collections::{BTreeMap, BTreeSet};
    use std::sync::{Arc, Mutex};
    use std::time::{Duration, SystemTime};

    use async_trait::async_trait;
    use rusqlite::{params_from_iter, types::Value as SqlValue, Connection, ToSql};
    use serde_json::{json, Value};

    use super::{
        aggregate_queue_rows, check_restriction_hierarchy, duplicate_report,
        emit_post_commit_effects, extract_author_id, format_rfc3339, has_permission, quote_ident,
        validate_action_input, ActInput, ActResult, ActiveRestriction, BestEffortErrorFn, ClockFn,
        ModerationNotifier, PermissionsOfFn, QueuePage, QueueQuery, ReadTargetFn, ReportInput,
        ReportReceipt, RestrictionKind, RestrictionReader, TargetConfig,
    };
    use crate::auth::Principal;
    use crate::memorystore::MemoryStore;
    use crate::orm::Error;
    use crate::tenancy::{current_tenant, TenantContext};
    use crate::ApiError;

    /// The column that holds a row's tenant in a `@tenantScoped` table.
    const TENANT_COLUMN: &str = "tenant_id";

    /// Whether `table` is a tenant's (#923), as the file defines it.
    fn tenant_scoped(connection: &Connection, table: &str) -> rusqlite::Result<bool> {
        connection
            .prepare_cached("SELECT 1 FROM pragma_table_info(?1) WHERE name = ?2")?
            .exists([table, TENANT_COLUMN])
    }

    /// The tenant the service's statements over one table name (#923):
    /// SQLite has no row-level security, so each names it itself. None for a
    /// table that is no tenant's.
    struct InTenant(Option<String>);

    impl InTenant {
        /// The tenant the statements over `table` name; refuses a tenant's
        /// table with no tenant.
        fn of(
            connection: &Connection,
            table: &str,
            tenant: Option<&TenantContext>,
        ) -> Result<Self, ApiError> {
            let scoped = tenant_scoped(connection, table)
                .map_err(|e| ApiError::internal(format!("read the columns of {table}: {e}")))?;
            if !scoped {
                return Ok(Self(None));
            }
            let tenant = tenant.ok_or_else(|| {
                Error::NoTenant(format!("tenant context is required for {table}"))
            })?;
            Ok(Self(Some(tenant.tenant_id().to_owned())))
        }

        /// The condition that keeps a statement to the tenant, its
        /// parameter the one after the statement's own `params`.
        fn condition(&self, params: usize) -> String {
            self.0.as_ref().map_or_else(String::new, |_| {
                format!(" AND {TENANT_COLUMN} = ?{}", params + 1)
            })
        }

        /// An insert into `table` of `columns`, each a parameter in order,
        /// and of the tenant.
        fn insert(&self, table: &str, columns: &[&str]) -> String {
            let tenant = self.0.as_ref().map(|_| TENANT_COLUMN);
            let columns: Vec<&str> = columns.iter().copied().chain(tenant).collect();
            let values: Vec<String> = (1..=columns.len()).map(|n| format!("?{n}")).collect();
            format!(
                "INSERT INTO {} ({}) VALUES ({})",
                quote_ident(table),
                columns.join(", "),
                values.join(", ")
            )
        }

        /// A statement's `params`, and the tenant after them.
        fn params<'a>(&'a self, params: &[&'a dyn ToSql]) -> Vec<&'a dyn ToSql> {
            let tenant = self.0.as_ref().map(|id| id as &dyn ToSql);
            params.iter().copied().chain(tenant).collect()
        }
    }

    /// Configuration for [`SqliteModerationService`].
    pub struct SqliteServiceOptions {
        pub connection: Arc<Mutex<Connection>>,
        pub reports_table: String,
        pub restrictions_table: String,
        pub audit_table: String,
        pub escalations_table: Option<String>,
        pub targets: BTreeMap<String, TargetConfig>,
        pub read_target: Option<ReadTargetFn>,
        pub permissions_of: Option<PermissionsOfFn>,
        pub memory_store: Option<Arc<dyn MemoryStore>>,
        pub notifier: Option<Arc<dyn ModerationNotifier>>,
        pub clock: Option<ClockFn>,
        pub on_best_effort_err: Option<BestEffortErrorFn>,
    }

    /// Reads active moderation restrictions from SQLite on every call. Where
    /// they are a tenant's, a call reads the request's tenant's, and finds
    /// none with no tenant.
    pub struct SqliteRestrictions {
        connection: Arc<Mutex<Connection>>,
        restrictions_table: String,
    }

    impl SqliteRestrictions {
        #[must_use]
        pub fn new(connection: Arc<Mutex<Connection>>, restrictions_table: String) -> Self {
            Self {
                connection,
                restrictions_table,
            }
        }
    }

    #[async_trait]
    impl RestrictionReader for SqliteRestrictions {
        async fn active_restriction(
            &self,
            subjects: &[String],
            scope_id: &str,
            now: SystemTime,
        ) -> Result<Option<ActiveRestriction>, ApiError> {
            self.active_restriction_in(current_tenant().as_ref(), subjects, scope_id, now)
                .await
        }

        async fn active_restriction_in(
            &self,
            tenant: Option<&TenantContext>,
            subjects: &[String],
            scope_id: &str,
            now: SystemTime,
        ) -> Result<Option<ActiveRestriction>, ApiError> {
            if subjects.is_empty() {
                return Ok(None);
            }
            let conn = self
                .connection
                .lock()
                .map_err(|_| ApiError::internal("moderation sqlite lock poisoned"))?;
            let scoped = tenant_scoped(&conn, &self.restrictions_table)
                .map_err(|e| ApiError::internal(format!("read active restriction: {e}")))?;
            let tenant = tenant.filter(|_| scoped);
            if scoped && tenant.is_none() {
                return Ok(None);
            }
            let in_tenant = tenant.map_or("", |_| "AND tenant_id = ? ");
            let now_iso = format_rfc3339(now);
            let placeholders = vec!["?"; subjects.len()].join(", ");
            let sql = format!(
                "SELECT id, principal_id, kind, sanitized_reason, starts_at, expires_at \
                 FROM {} \
                 WHERE principal_id IN ({placeholders}) \
                   AND (scope_id = ? OR scope_id = '') \
                   AND revoked_at IS NULL \
                   AND starts_at <= ? \
                   AND (expires_at IS NULL OR expires_at > ?) \
                   {in_tenant}\
                 ORDER BY CASE WHEN kind = 'ban' THEN 0 ELSE 1 END, starts_at DESC \
                 LIMIT 1",
                quote_ident(&self.restrictions_table),
            );
            let mut bind: Vec<SqlValue> =
                subjects.iter().map(|s| SqlValue::Text(s.clone())).collect();
            bind.push(SqlValue::Text(scope_id.to_owned()));
            bind.push(SqlValue::Text(now_iso.clone()));
            bind.push(SqlValue::Text(now_iso));
            bind.extend(tenant.map(|t| SqlValue::Text(t.tenant_id().to_owned())));
            let mut stmt = conn
                .prepare(&sql)
                .map_err(|e| ApiError::internal(format!("read active restriction: {e}")))?;
            let mut rows = stmt
                .query(params_from_iter(bind))
                .map_err(|e| ApiError::internal(format!("query active restriction: {e}")))?;
            let Some(row) = rows
                .next()
                .map_err(|e| ApiError::internal(format!("scan active restriction: {e}")))?
            else {
                return Ok(None);
            };
            let kind_str: String = row
                .get(2)
                .map_err(|e| ApiError::internal(format!("scan kind: {e}")))?;
            let kind = RestrictionKind::parse(&kind_str).unwrap_or(RestrictionKind::Ban);
            Ok(Some(ActiveRestriction {
                id: row.get(0).map_err(|e| ApiError::internal(e.to_string()))?,
                principal_id: row.get(1).map_err(|e| ApiError::internal(e.to_string()))?,
                kind,
                sanitized_reason: row.get(3).map_err(|e| ApiError::internal(e.to_string()))?,
                starts_at: row.get(4).map_err(|e| ApiError::internal(e.to_string()))?,
                expires_at: row.get(5).map_err(|e| ApiError::internal(e.to_string()))?,
            }))
        }
    }

    /// Reads active moderation restrictions from a SQLite ORM [`crate::orm::sqlite::Tables`] handle.
    /// Where they are a tenant's, a call reads the request's tenant's, and
    /// finds none with no tenant.
    pub struct SqliteTableRestrictions {
        tables: crate::orm::sqlite::Tables,
        restrictions_table: String,
    }

    impl SqliteTableRestrictions {
        #[must_use]
        pub fn new(
            tables: crate::orm::sqlite::Tables,
            restrictions_table: impl Into<String>,
        ) -> Self {
            Self {
                tables,
                restrictions_table: restrictions_table.into(),
            }
        }
    }

    #[async_trait]
    impl RestrictionReader for SqliteTableRestrictions {
        async fn active_restriction(
            &self,
            subjects: &[String],
            scope_id: &str,
            now: SystemTime,
        ) -> Result<Option<ActiveRestriction>, ApiError> {
            self.active_restriction_in(current_tenant().as_ref(), subjects, scope_id, now)
                .await
        }

        async fn active_restriction_in(
            &self,
            tenant: Option<&TenantContext>,
            subjects: &[String],
            scope_id: &str,
            now: SystemTime,
        ) -> Result<Option<ActiveRestriction>, ApiError> {
            if subjects.is_empty() {
                return Ok(None);
            }
            let tenant = tenant.cloned();
            let subjects = subjects.to_vec();
            let scope_id = scope_id.to_owned();
            let table = self.restrictions_table.clone();
            let now_iso = format_rfc3339(now);
            let res = self
                .tables
                .database()
                .read_async(
                    move |conn| -> Result<Option<ActiveRestriction>, crate::orm::Error> {
                        let scoped = tenant_scoped(conn, &table)
                            .map_err(|e| crate::orm::Error::Database(e.to_string()))?;
                        let tenant = tenant.filter(|_| scoped);
                        if scoped && tenant.is_none() {
                            return Ok(None);
                        }
                        let in_tenant = tenant.as_ref().map_or("", |_| "AND tenant_id = ? ");
                        let placeholders = vec!["?"; subjects.len()].join(", ");
                        let sql = format!(
                        "SELECT id, principal_id, kind, sanitized_reason, starts_at, expires_at \
                         FROM {} \
                         WHERE principal_id IN ({placeholders}) \
                           AND (scope_id = ? OR scope_id = '') \
                           AND revoked_at IS NULL \
                           AND starts_at <= ? \
                           AND (expires_at IS NULL OR expires_at > ?) \
                           {in_tenant}\
                         ORDER BY CASE WHEN kind = 'ban' THEN 0 ELSE 1 END, starts_at DESC \
                         LIMIT 1",
                        quote_ident(&table),
                    );
                        let mut bind: Vec<SqlValue> =
                            subjects.into_iter().map(SqlValue::Text).collect();
                        bind.push(SqlValue::Text(scope_id));
                        bind.push(SqlValue::Text(now_iso.clone()));
                        bind.push(SqlValue::Text(now_iso));
                        bind.extend(tenant.map(|t| SqlValue::Text(t.tenant_id().to_owned())));
                        let mut stmt = conn
                            .prepare(&sql)
                            .map_err(|e| crate::orm::Error::Database(e.to_string()))?;
                        let mut rows = stmt
                            .query(params_from_iter(bind))
                            .map_err(|e| crate::orm::Error::Database(e.to_string()))?;
                        let Some(row) = rows
                            .next()
                            .map_err(|e| crate::orm::Error::Database(e.to_string()))?
                        else {
                            return Ok(None);
                        };
                        let kind_str: String = row
                            .get(2)
                            .map_err(|e| crate::orm::Error::Database(e.to_string()))?;
                        Ok(Some(ActiveRestriction {
                            id: row
                                .get(0)
                                .map_err(|e| crate::orm::Error::Database(e.to_string()))?,
                            principal_id: row
                                .get(1)
                                .map_err(|e| crate::orm::Error::Database(e.to_string()))?,
                            kind: RestrictionKind::parse(&kind_str).unwrap_or(RestrictionKind::Ban),
                            sanitized_reason: row
                                .get(3)
                                .map_err(|e| crate::orm::Error::Database(e.to_string()))?,
                            starts_at: row
                                .get(4)
                                .map_err(|e| crate::orm::Error::Database(e.to_string()))?,
                            expires_at: row
                                .get(5)
                                .map_err(|e| crate::orm::Error::Database(e.to_string()))?,
                        }))
                    },
                )
                .await?;
            Ok(res)
        }
    }

    /// SQLite-backed moderation operations service (`report`, `queue`, `act`).
    /// Over a tenant's tables (#923) each operation reads and writes the rows
    /// of the task's tenant, which the tenant layer sets for a request, and
    /// is refused, 403, with none.
    pub struct SqliteModerationService {
        connection: Arc<Mutex<Connection>>,
        reports_table: String,
        restrictions_table: String,
        audit_table: String,
        escalations_table: Option<String>,
        targets: BTreeMap<String, TargetConfig>,
        read_target: Option<ReadTargetFn>,
        permissions_of: Option<PermissionsOfFn>,
        memory_store: Option<Arc<dyn MemoryStore>>,
        notifier: Option<Arc<dyn ModerationNotifier>>,
        clock: ClockFn,
        on_best_effort_err: Option<BestEffortErrorFn>,
    }

    impl SqliteModerationService {
        #[must_use]
        pub fn new(opts: SqliteServiceOptions) -> Self {
            Self {
                connection: opts.connection,
                reports_table: opts.reports_table,
                restrictions_table: opts.restrictions_table,
                audit_table: opts.audit_table,
                escalations_table: opts.escalations_table,
                targets: opts.targets,
                read_target: opts.read_target,
                permissions_of: opts.permissions_of,
                memory_store: opts.memory_store,
                notifier: opts.notifier,
                clock: opts.clock.unwrap_or_else(|| Arc::new(SystemTime::now)),
                on_best_effort_err: opts.on_best_effort_err,
            }
        }

        /// Returns a [`SqliteRestrictions`] reader backed by the same connection.
        #[must_use]
        pub fn reader(&self) -> Arc<SqliteRestrictions> {
            Arc::new(SqliteRestrictions::new(
                Arc::clone(&self.connection),
                self.restrictions_table.clone(),
            ))
        }

        /// Submits a private moderation report (`POST /api/<table>/{id}/report`).
        pub async fn report(
            &self,
            actor: &Principal,
            input: ReportInput,
        ) -> Result<ReportReceipt, ApiError> {
            let target = self.targets.get(&input.target_type).ok_or_else(|| {
                ApiError::not_found(format!("Unknown moderation target {:?}", input.target_type))
            })?;
            if !target.reasons.iter().any(|r| r == &input.reason) {
                return Err(ApiError::bad_request(format!(
                    "Invalid report reason {:?}",
                    input.reason
                )));
            }
            if let Some(read_target) = &self.read_target {
                let visible = read_target(actor, &input.target_type, &input.target_id).await?;
                if visible.is_none() {
                    return Err(ApiError::not_found("Target not found"));
                }
            }
            let report_id = uuid::Uuid::new_v4().to_string();
            let now_iso = format_rfc3339((self.clock)());
            let conn = self
                .connection
                .lock()
                .map_err(|_| ApiError::internal("moderation sqlite lock poisoned"))?;
            let tenant = InTenant::of(&conn, &self.reports_table, current_tenant().as_ref())?;
            let sql = tenant.insert(
                &self.reports_table,
                &[
                    "id",
                    "scope_id",
                    "target_type",
                    "target_id",
                    "reporter_id",
                    "reason",
                    "details",
                    "created_at",
                    "status",
                ],
            );
            if let Err(err) = conn.execute(
                &sql,
                &*tenant.params(rusqlite::params![
                    report_id,
                    input.scope_id,
                    input.target_type,
                    input.target_id,
                    actor.subject,
                    input.reason,
                    input.details,
                    now_iso,
                    "open"
                ]),
            ) {
                let msg = err.to_string().to_lowercase();
                if msg.contains("unique") || msg.contains("constraint") {
                    return Err(duplicate_report(
                        "You already have an open report on this item",
                    ));
                }
                return Err(ApiError::internal(format!(
                    "insert moderation report: {err}"
                )));
            }
            Ok(ReportReceipt {
                report_id,
                target_type: input.target_type,
                target_id: input.target_id,
                status: "open".to_owned(),
                created_at: now_iso,
            })
        }

        /// Lists aggregated moderation reports (`GET /api/moderation/queue`).
        pub async fn queue(
            &self,
            actor: &Principal,
            query: QueueQuery,
        ) -> Result<QueuePage, ApiError> {
            let allowed = self
                .targets
                .values()
                .any(|t| has_permission(&actor.permissions, &t.moderator_permission));
            if !allowed {
                return Err(ApiError::forbidden("Insufficient moderation permission"));
            }
            let status = query.status.unwrap_or_else(|| "open".to_owned());
            let limit = query.limit.unwrap_or(50).clamp(1, 200);
            let offset = query.offset.unwrap_or(0);

            let conn = self
                .connection
                .lock()
                .map_err(|_| ApiError::internal("moderation sqlite lock poisoned"))?;
            let tenant = InTenant::of(&conn, &self.reports_table, current_tenant().as_ref())?;
            let mut where_parts = vec!["status = ?".to_owned()];
            let mut bind = vec![SqlValue::Text(status)];
            if !query.scope_id.is_empty() {
                where_parts.push("scope_id = ?".to_owned());
                bind.push(SqlValue::Text(query.scope_id));
            }
            if let Some(tt) = query.target_type.filter(|s| !s.is_empty()) {
                where_parts.push("target_type = ?".to_owned());
                bind.push(SqlValue::Text(tt));
            }
            if let InTenant(Some(id)) = tenant {
                where_parts.push(format!("{TENANT_COLUMN} = ?"));
                bind.push(SqlValue::Text(id));
            }
            let sql = format!(
                "SELECT id, target_type, target_id, reason, status, created_at \
                 FROM {} WHERE {} ORDER BY created_at DESC",
                quote_ident(&self.reports_table),
                where_parts.join(" AND ")
            );
            let mut stmt = conn
                .prepare(&sql)
                .map_err(|e| ApiError::internal(format!("prepare moderation queue: {e}")))?;
            let mapped = stmt
                .query_map(params_from_iter(bind), |row| {
                    Ok((
                        row.get::<_, String>(0)?,
                        row.get::<_, String>(1)?,
                        row.get::<_, String>(2)?,
                        row.get::<_, String>(3)?,
                        row.get::<_, String>(4)?,
                        row.get::<_, String>(5)?,
                    ))
                })
                .map_err(|e| ApiError::internal(format!("query moderation queue: {e}")))?;
            let mut rows = Vec::new();
            for item in mapped {
                rows.push(item.map_err(|e| ApiError::internal(e.to_string()))?);
            }
            Ok(aggregate_queue_rows(rows, offset, limit))
        }

        /// Executes an atomic moderation action (`POST /api/moderation/act`).
        pub async fn act(&self, actor: &Principal, input: ActInput) -> Result<ActResult, ApiError> {
            let target = self.targets.get(&input.target_type).ok_or_else(|| {
                ApiError::not_found(format!("Unknown moderation target {:?}", input.target_type))
            })?;
            validate_action_input(actor, target, &input)?;

            let target_row = if let Some(read_target) = &self.read_target {
                read_target(actor, &input.target_type, &input.target_id).await?
            } else {
                None
            };
            let target_author_id = target_row
                .as_ref()
                .and_then(|row| extract_author_id(row, target));

            if matches!(input.action.as_str(), "timeout" | "ban") {
                let author = target_author_id.as_deref().ok_or_else(|| {
                    ApiError::bad_request("Target has no resolvable author principal")
                })?;
                let target_perms = if let Some(perms_of) = &self.permissions_of {
                    perms_of(author, &input.scope_id).await?
                } else {
                    Vec::new()
                };
                check_restriction_hierarchy(
                    &actor.subject,
                    &actor.permissions,
                    author,
                    &target_perms,
                    &target.moderator_permission,
                    target.owner_permission.as_deref(),
                )?;
            }

            let now = (self.clock)();
            let now_iso = format_rfc3339(now);
            let decision_id = uuid::Uuid::new_v4().to_string();
            let mut restriction_id = None;
            let mut expires_at = None;
            let mut escalation_id = None;
            let next_status = match input.action.as_str() {
                "dismiss" => "dismissed",
                "escalate" => "escalated",
                _ => "actioned",
            };

            let (resolved_ids, reporters) = {
                let mut conn = self
                    .connection
                    .lock()
                    .map_err(|_| ApiError::internal("moderation sqlite lock poisoned"))?;
                let tx = conn
                    .transaction()
                    .map_err(|e| ApiError::internal(format!("begin moderation tx: {e}")))?;
                let current = current_tenant();
                let in_tenant = |table: &str| InTenant::of(&tx, table, current.as_ref());
                let reports_tenant = in_tenant(&self.reports_table)?;

                // Collect open reports on this target.
                let mut resolved_ids = Vec::new();
                let mut reporters = BTreeSet::new();
                let filter_set: BTreeSet<&str> =
                    input.report_ids.iter().map(String::as_str).collect();
                {
                    let rep_sql = format!(
                        "SELECT id, reporter_id FROM {} WHERE target_type = ?1 AND target_id = ?2 AND status = 'open'{}",
                        quote_ident(&self.reports_table),
                        reports_tenant.condition(2)
                    );
                    let mut stmt = tx
                        .prepare(&rep_sql)
                        .map_err(|e| ApiError::internal(e.to_string()))?;
                    let mapped = stmt
                        .query_map(
                            &*reports_tenant
                                .params(rusqlite::params![input.target_type, input.target_id]),
                            |row| Ok((row.get::<_, String>(0)?, row.get::<_, String>(1)?)),
                        )
                        .map_err(|e| ApiError::internal(e.to_string()))?;
                    for row in mapped {
                        let (id, reporter_id) =
                            row.map_err(|e| ApiError::internal(e.to_string()))?;
                        if filter_set.is_empty() || filter_set.contains(id.as_str()) {
                            resolved_ids.push(id);
                            reporters.insert(reporter_id);
                        }
                    }
                }

                match input.action.as_str() {
                    "remove" => {
                        let key_col = if target.key_column.is_empty() {
                            "id"
                        } else {
                            &target.key_column
                        };
                        let tenant = in_tenant(&target.sql_table)?;
                        let q = format!(
                            "UPDATE {} SET moderation_removed_at = ?1, moderation_tombstone_reason = ?2, moderation_removed_by = ?3 WHERE {} = ?4{}",
                            quote_ident(&target.sql_table),
                            quote_ident(key_col),
                            tenant.condition(4)
                        );
                        tx.execute(
                            &q,
                            &*tenant.params(rusqlite::params![
                                now_iso,
                                input.sanitized_reason,
                                actor.subject,
                                input.target_id
                            ]),
                        )
                        .map_err(|e| ApiError::internal(format!("tombstone target: {e}")))?;
                    }
                    "timeout" | "ban" => {
                        let rid = uuid::Uuid::new_v4().to_string();
                        if input.action == "timeout" {
                            let secs =
                                u64::try_from(input.duration_seconds.unwrap_or(0)).unwrap_or(0);
                            expires_at = Some(format_rfc3339(now + Duration::from_secs(secs)));
                        }
                        let tenant = in_tenant(&self.restrictions_table)?;
                        let q = tenant.insert(
                            &self.restrictions_table,
                            &[
                                "id",
                                "scope_id",
                                "principal_id",
                                "kind",
                                "sanitized_reason",
                                "internal_note",
                                "issued_by",
                                "starts_at",
                                "expires_at",
                            ],
                        );
                        tx.execute(
                            &q,
                            &*tenant.params(rusqlite::params![
                                rid,
                                input.scope_id,
                                target_author_id,
                                input.action,
                                input.sanitized_reason,
                                input.internal_note,
                                actor.subject,
                                now_iso,
                                expires_at
                            ]),
                        )
                        .map_err(|e| ApiError::internal(format!("insert restriction: {e}")))?;
                        restriction_id = Some(rid);
                    }
                    "escalate" => {
                        let esc_table = self.escalations_table.as_deref().ok_or_else(|| {
                            ApiError::bad_request(
                                "Platform escalation queue is not configured in this database",
                            )
                        })?;
                        let eid = uuid::Uuid::new_v4().to_string();
                        let snapshot = target_row
                            .as_ref()
                            .map(|m| Value::Object(m.clone()))
                            .unwrap_or(Value::Null);
                        let payload = json!({
                            "id": eid,
                            "scopeId": input.scope_id,
                            "targetType": input.target_type,
                            "targetId": input.target_id,
                            "reportIds": resolved_ids,
                            "targetSnapshot": snapshot,
                            "escalatedBy": actor.subject,
                            "reason": input.sanitized_reason,
                            "internalNote": input.internal_note,
                            "escalatedAt": now_iso,
                        })
                        .to_string();
                        let tenant = in_tenant(esc_table)?;
                        let q =
                            tenant.insert(esc_table, &["id", "payload", "created_at", "status"]);
                        let row = rusqlite::params![eid, payload, now_iso, "pending"];
                        tx.execute(&q, &*tenant.params(row))
                            .map_err(|e| ApiError::internal(format!("insert escalation: {e}")))?;
                        escalation_id = Some(eid);
                    }
                    _ => {}
                }

                for id in &resolved_ids {
                    let q = format!(
                        "UPDATE {} SET status = ?1, resolved_at = ?2, resolved_by = ?3 WHERE id = ?4 AND status = 'open'{}",
                        quote_ident(&self.reports_table),
                        reports_tenant.condition(4)
                    );
                    tx.execute(
                        &q,
                        &*reports_tenant.params(rusqlite::params![
                            next_status,
                            now_iso,
                            actor.subject,
                            id
                        ]),
                    )
                    .map_err(|e| ApiError::internal(format!("resolve report: {e}")))?;
                }

                let report_ids_json = serde_json::to_string(&resolved_ids)
                    .map_err(|e| ApiError::internal(e.to_string()))?;
                let restricted_principal = if matches!(input.action.as_str(), "timeout" | "ban") {
                    target_author_id.as_deref()
                } else {
                    None
                };
                let tenant = in_tenant(&self.audit_table)?;
                let audit_q = tenant.insert(
                    &self.audit_table,
                    &[
                        "id",
                        "scope_id",
                        "decision_kind",
                        "actor_id",
                        "target_type",
                        "target_id",
                        "restricted_principal_id",
                        "sanitized_reason",
                        "internal_reason",
                        "report_ids",
                        "enforced_at",
                    ],
                );
                tx.execute(
                    &audit_q,
                    &*tenant.params(rusqlite::params![
                        decision_id,
                        input.scope_id,
                        input.action,
                        actor.subject,
                        input.target_type,
                        input.target_id,
                        restricted_principal,
                        input.sanitized_reason,
                        input.internal_note,
                        report_ids_json,
                        now_iso
                    ]),
                )
                .map_err(|e| ApiError::internal(format!("insert moderation audit: {e}")))?;

                tx.commit()
                    .map_err(|e| ApiError::internal(format!("commit moderation tx: {e}")))?;
                (resolved_ids, reporters)
            };

            emit_post_commit_effects(super::PostCommitEffects {
                memory_store: self.memory_store.as_deref(),
                notifier: self.notifier.as_deref(),
                on_err: self.on_best_effort_err.as_ref(),
                action: &input.action,
                next_status,
                scope_id: &input.scope_id,
                target_type: &input.target_type,
                target_id: &input.target_id,
                target_author_id: target_author_id.as_deref(),
                sanitized_reason: &input.sanitized_reason,
                expires_at: expires_at.as_deref(),
                now_iso: &now_iso,
                reporters: &reporters,
            })
            .await;

            Ok(ActResult {
                decision_id,
                action: input.action,
                target_type: input.target_type,
                target_id: input.target_id,
                resolved_report_ids: resolved_ids,
                restriction_id,
                expires_at,
                escalation_id,
                enforced_at: now_iso,
            })
        }
    }

    #[async_trait]
    impl super::ModerationHandler for SqliteModerationService {
        async fn report(
            &self,
            actor: &Principal,
            input: ReportInput,
        ) -> Result<ReportReceipt, ApiError> {
            self.report(actor, input).await
        }

        async fn queue(&self, actor: &Principal, query: QueueQuery) -> Result<QueuePage, ApiError> {
            self.queue(actor, query).await
        }

        async fn act(&self, actor: &Principal, input: ActInput) -> Result<ActResult, ApiError> {
            self.act(actor, input).await
        }
    }
}

#[cfg(feature = "postgres")]
pub mod postgres {
    //! Postgres moderation restriction reader (#931).

    use std::time::SystemTime;

    use async_trait::async_trait;
    use deadpool_postgres::{GenericClient, Pool};

    use super::{
        format_rfc3339, quote_ident, ActiveRestriction, RestrictionKind, RestrictionReader,
    };
    use crate::orm::postgres::{begin_in_tenant, commit, Tables};
    use crate::orm::Table;
    use crate::tenancy::{current_tenant, TenantContext};
    use crate::ApiError;

    /// Reads active moderation restrictions from Postgres on every call.
    /// Where they are a tenant's, a call reads the request's tenant's, and
    /// finds none with no tenant.
    pub struct PostgresRestrictions {
        pool: Pool,
        restrictions_table: String,
        /// The database's tables, which say whether the restrictions are a
        /// tenant's; none for a reader of a pool alone.
        tables: Option<Tables>,
    }

    impl PostgresRestrictions {
        /// The reader of a table by its SQL name. It names a request's
        /// tenant to row-level security, and holds a read to it by that
        /// alone; [`PostgresRestrictions::from_tables`] also does under a
        /// role that bypasses the policies.
        #[must_use]
        pub fn new(pool: Pool, restrictions_table: String) -> Self {
            Self {
                pool,
                restrictions_table,
                tables: None,
            }
        }

        #[must_use]
        pub fn from_tables(tables: &Tables, restrictions_table: impl Into<String>) -> Self {
            Self {
                pool: tables.pool().clone(),
                restrictions_table: restrictions_table.into(),
                tables: Some(tables.clone()),
            }
        }

        /// The restrictions' table as the database defines it, if known.
        fn table(&self) -> Result<Option<&'static Table>, ApiError> {
            let Some(tables) = &self.tables else {
                return Ok(None);
            };
            let mut defined = tables.definition()?.tables.iter();
            Ok(defined.find(|t| t.table.trim_matches('"') == self.restrictions_table))
        }

        /// Reads the restriction on `client`, in the tenant's column's
        /// tenant, by its id, where `tenant` names one.
        async fn read<C: GenericClient + Sync>(
            &self,
            client: &C,
            tenant: Option<(&str, &str)>,
            subjects: &[String],
            scope_id: &str,
            now: SystemTime,
        ) -> Result<Option<ActiveRestriction>, ApiError> {
            let now_iso = format_rfc3339(now);
            let mut params: Vec<&(dyn tokio_postgres::types::ToSql + Sync)> =
                vec![&subjects, &scope_id, &now_iso];
            let mut in_tenant = String::new();
            if let Some((column, id)) = &tenant {
                params.push(id);
                in_tenant = format!("AND {} = $4::text::uuid ", quote_ident(column));
            }
            let sql = format!(
                "SELECT id::text, principal_id::text, kind::text, sanitized_reason, starts_at::text, expires_at::text \
                 FROM {} \
                 WHERE principal_id::text = ANY($1) \
                   AND (scope_id = $2 OR scope_id = '') \
                   AND revoked_at IS NULL \
                   AND starts_at <= $3::text::timestamptz \
                   AND (expires_at IS NULL OR expires_at > $3::text::timestamptz) \
                   {in_tenant}\
                 ORDER BY CASE WHEN kind::text = 'ban' THEN 0 ELSE 1 END, starts_at DESC \
                 LIMIT 1",
                quote_ident(&self.restrictions_table)
            );
            let row = client
                .query_opt(&sql, &params)
                .await
                .map_err(|err| ApiError::internal(format!("read active restriction: {err}")))?;
            let Some(row) = row else {
                return Ok(None);
            };
            let kind_str: String = row.get(2);
            Ok(Some(ActiveRestriction {
                id: row.get(0),
                principal_id: row.get(1),
                kind: RestrictionKind::parse(&kind_str).unwrap_or(RestrictionKind::Ban),
                sanitized_reason: row.get(3),
                starts_at: row.get(4),
                expires_at: row.get(5),
            }))
        }
    }

    #[async_trait]
    impl RestrictionReader for PostgresRestrictions {
        async fn active_restriction(
            &self,
            subjects: &[String],
            scope_id: &str,
            now: SystemTime,
        ) -> Result<Option<ActiveRestriction>, ApiError> {
            self.active_restriction_in(current_tenant().as_ref(), subjects, scope_id, now)
                .await
        }

        async fn active_restriction_in(
            &self,
            tenant: Option<&TenantContext>,
            subjects: &[String],
            scope_id: &str,
            now: SystemTime,
        ) -> Result<Option<ActiveRestriction>, ApiError> {
            if subjects.is_empty() {
                return Ok(None);
            }
            let table = self.table()?;
            let tenant = tenant.filter(|_| table.is_none_or(|t| t.tenant_scoped));
            let column = table
                .filter(|t| t.tenant_scoped)
                .map(Table::tenant_column_name);
            if column.is_some() && tenant.is_none() {
                return Ok(None);
            }
            let mut client = self.pool.get().await.map_err(|err| {
                ApiError::service_unavailable(format!("the database is unreachable: {err}"))
            })?;
            let Some(tenant) = tenant else {
                return self.read(&client, None, subjects, scope_id, now).await;
            };
            let tx = begin_in_tenant(&mut client, tenant).await?;
            let column = column.map(|column| (column, tenant.tenant_id()));
            let active = self.read(&tx, column, subjects, scope_id, now).await?;
            commit(tx).await?;
            Ok(active)
        }
    }
}
