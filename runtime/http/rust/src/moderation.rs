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
//! - Hierarchy guardrails ([`check_restriction_hierarchy`]) prevent restricting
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
use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};

use crate::auth::{covers, Authenticator, Principal};
use crate::civil;
use crate::memorystore::{self, MemoryStore, Ref, Subscription};
use crate::page::{Cursor, Page};
use crate::tenancy::{tenant_of, TenantContext};
use crate::uuid62::{parse_uuid, uuid_to_base62};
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

/// The texts a restriction may name `subjects` by. A row holds a UUID author
/// hyphenated, which `act` writes as it reads it, and a subject holds the
/// same UUID in base62. So a subject is looked for as it is, and a UUID in
/// its other form too. A text that is only shaped as base62 keeps its
/// spelling: `007` and `7` are two subjects.
fn stored_forms<S: AsRef<str>>(subjects: &[S]) -> Vec<String> {
    let mut out: Vec<String> = Vec::new();
    let mut add = |form: String| {
        if !out.contains(&form) {
            out.push(form);
        }
    };
    for subject in subjects {
        let subject = subject.as_ref();
        add(subject.to_owned());
        if let Some(id) = parse_uuid(subject) {
            add(id.hyphenated().to_string());
            if subject.len() == 36 {
                add(uuid_to_base62(id));
            }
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
/// - Cannot restrict an owner unless you hold `owner_permission`. An owner
///   holds `owner_permission` or the bare permission `owner`.
/// - Cannot restrict a peer moderator unless you hold `owner_permission`.
pub fn check_restriction_hierarchy(
    actor_id: &str,
    actor_permissions: &[String],
    target_principal_id: &str,
    target_permissions: &[String],
    moderator_permission: &str,
    owner_permission: Option<&str>,
) -> Result<(), ApiError> {
    if stored_forms(&[actor_id])
        .iter()
        .any(|form| form == target_principal_id)
    {
        return Err(cannot_restrict_peer_or_owner(
            "Cannot restrict your own account",
        ));
    }
    let actor_is_owner = owner_permission.is_some_and(|p| has_permission(actor_permissions, p));
    if actor_is_owner {
        return Ok(());
    }
    let target_is_owner = owner_permission.is_some_and(|p| has_permission(target_permissions, p))
        || has_permission(target_permissions, "owner");
    if target_is_owner {
        return Err(cannot_restrict_peer_or_owner(
            "Cannot restrict an owner without owner permission",
        ));
    }
    if has_permission(target_permissions, moderator_permission) {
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

#[cfg_attr(not(any(feature = "sqlite", feature = "postgres")), allow(dead_code))]
impl TargetConfig {
    /// The column of the table's key, `id` by default.
    fn key(&self) -> &str {
        if self.key_column.is_empty() {
            "id"
        } else {
            &self.key_column
        }
    }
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
    pub note: Option<String>,
}

/// Output of `POST /api/<table>/{id}/report`.
#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ReportReceipt {
    pub report_id: String,
    pub status: String,
}

/// What `GET /api/moderation/queue` asks for: a page of the open reports.
#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct QueueQuery {
    #[serde(default)]
    pub scope_id: String,
    #[serde(default)]
    pub target_type: Option<String>,
    /// The `next` of the page before; the first page for none.
    #[serde(default)]
    pub cursor: Option<Cursor>,
    /// The most items the page holds, 20 for none.
    #[serde(default)]
    pub limit: Option<i64>,
}

/// One reported target of `GET /api/moderation/queue`.
#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct QueueItem {
    pub target_type: String,
    pub target_id: String,
    /// The author as the target's row holds it: a UUID hyphenated.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub target_author_id: Option<String>,
    pub report_count: i64,
    pub latest_reported_at: String,
    pub reasons: Vec<String>,
    pub reports: Vec<QueueReport>,
    pub author_history: AuthorHistory,
}

/// One open report of a [`QueueItem`].
#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct QueueReport {
    pub id: String,
    pub reporter_id: String,
    pub reason: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub note: Option<String>,
    pub created_at: String,
}

/// The restrictions on a target's author.
#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct AuthorHistory {
    pub prior_restrictions_count: i64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub active_restriction_kind: Option<RestrictionKind>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub active_restriction_expires_at: Option<String>,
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

/// A service's `permissions_of` over an identity store: the permissions of
/// the roles a user holds now, in the request's tenant where the store's
/// roles are a tenant's (#923), and none for someone who is no user of the
/// store.
#[cfg(feature = "identity")]
#[must_use]
pub fn identity_permissions(store: Arc<dyn crate::identity::Store>) -> PermissionsOfFn {
    use crate::identity::StoreError;

    Arc::new(move |principal_id, _| {
        let store = Arc::clone(&store);
        let forms = stored_forms(&[principal_id]);
        let tenant = crate::tenancy::current_tenant().filter(|_| store.has_tenancy());
        Box::pin(async move {
            for id in &forms {
                let roles = match &tenant {
                    Some(tenant) => store.user_roles_in_tenant(tenant.tenant_id(), id).await,
                    None => store.user_roles(id).await,
                };
                match roles {
                    Ok(roles) if roles.is_empty() => {}
                    Ok(roles) => {
                        return Ok(crate::identity::effective_permissions(
                            roles.iter().map(|role| role.permissions.as_slice()),
                        ))
                    }
                    Err(StoreError::NotFound) => {}
                    Err(err) => {
                        return Err(ApiError::internal(format!("the roles of {id}: {err}")))
                    }
                }
            }
            Ok(Vec::new())
        })
    })
}

/// Best-effort error logger for post-commit side effects (notifier, revocation).
pub type BestEffortErrorFn = Arc<dyn Fn(&str, &str) + Send + Sync>;

#[cfg_attr(not(any(feature = "sqlite", feature = "postgres")), allow(dead_code))]
pub(crate) fn quote_ident(name: &str) -> String {
    format!("\"{}\"", name.replace('"', "\"\""))
}

#[cfg_attr(not(any(feature = "sqlite", feature = "postgres")), allow(dead_code))]
fn validate_action_input(
    actor: &Principal,
    target: &TargetConfig,
    input: &ActInput,
    escalations_table: Option<&str>,
) -> Result<(), ApiError> {
    // Escalating takes the escalate permission too, and a queue.
    let escalate = input.action == "escalate";
    let escalate_permission = target
        .escalate_permission
        .as_ref()
        .filter(|_| escalate)
        .unwrap_or(&target.moderator_permission);
    for required in [&target.moderator_permission, escalate_permission] {
        if !has_permission(&actor.permissions, required) {
            return Err(ApiError::forbidden("Insufficient moderation permission"));
        }
    }
    if escalate && escalations_table.is_none() {
        return Err(ApiError::internal(
            "Platform escalation queue is not configured in this database",
        ));
    }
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

#[cfg_attr(not(any(feature = "sqlite", feature = "postgres")), allow(dead_code))]
fn extract_author_id(row: &Map<String, Value>, target: &TargetConfig) -> Option<String> {
    row.get(&target.author_field)
        .or_else(|| row.get(&target.author_column))
        .and_then(|author| match author {
            Value::String(text) => Some(text.clone()),
            Value::Number(number) => Some(number.to_string()),
            _ => None,
        })
        .filter(|s| !s.is_empty())
}

#[cfg_attr(not(any(feature = "sqlite", feature = "postgres")), allow(dead_code))]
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

#[cfg_attr(not(any(feature = "sqlite", feature = "postgres")), allow(dead_code))]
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

/// One open report, as the queue reads it.
#[cfg_attr(not(any(feature = "sqlite", feature = "postgres")), allow(dead_code))]
struct OpenReport {
    target_type: String,
    target_id: String,
    target_author_id: Option<String>,
    report: QueueReport,
}

/// The position of a page of the queue: how many items come before it.
#[derive(Deserialize, Serialize)]
struct QueueOffset {
    offset: usize,
}

/// The page of the queue `query` asks for, of the open reports `rows` holds
/// newest first. An item's `author_history` is the caller's to fill.
#[cfg_attr(not(any(feature = "sqlite", feature = "postgres")), allow(dead_code))]
fn queue_page(rows: Vec<OpenReport>, query: &QueueQuery) -> Result<Page<QueueItem>, ApiError> {
    let offset = match &query.cursor {
        Some(cursor) => cursor.decode::<QueueOffset>()?.offset,
        None => 0,
    };
    let limit = query
        .limit
        .and_then(|limit| usize::try_from(limit).ok())
        .filter(|limit| *limit > 0)
        .unwrap_or(20);
    let mut items: Vec<QueueItem> = Vec::new();
    let mut places: BTreeMap<(String, String), usize> = BTreeMap::new();
    for row in rows {
        let place = *places
            .entry((row.target_type.clone(), row.target_id.clone()))
            .or_insert_with(|| {
                items.push(QueueItem {
                    target_type: row.target_type,
                    target_id: row.target_id,
                    target_author_id: None,
                    report_count: 0,
                    latest_reported_at: row.report.created_at.clone(),
                    reasons: Vec::new(),
                    reports: Vec::new(),
                    author_history: AuthorHistory::default(),
                });
                items.len() - 1
            });
        let item = &mut items[place];
        if item.target_author_id.is_none() {
            item.target_author_id = row.target_author_id;
        }
        if let Err(at) = item.reasons.binary_search(&row.report.reason) {
            item.reasons.insert(at, row.report.reason.clone());
        }
        item.report_count += 1;
        item.reports.push(row.report);
    }
    let mut items: Vec<QueueItem> = items.into_iter().skip(offset).collect();
    if items.len() <= limit {
        return Ok(Page::last(items));
    }
    items.truncate(limit);
    let next = Cursor::encode(&QueueOffset {
        offset: offset + limit,
    })?;
    Ok(Page::more(items, next))
}

/// An argument of a moderation route as text: a UUID in base62.
pub fn wire_text<T: Serialize>(value: &T) -> Result<String, ApiError> {
    match serde_json::to_value(value) {
        Ok(Value::String(text)) => Ok(text),
        Ok(other) => Ok(other.to_string()),
        Err(err) => Err(ApiError::internal(format!("moderation argument: {err}"))),
    }
}

/// What the handler answers in the generated API's types.
pub fn recode<S: Serialize, T: DeserializeOwned>(value: &S) -> Result<T, ApiError> {
    serde_json::to_value(value)
        .and_then(serde_json::from_value)
        .map_err(|err| ApiError::internal(format!("moderation answer: {err}")))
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
    async fn queue(
        &self,
        actor: &Principal,
        query: QueueQuery,
    ) -> Result<Page<QueueItem>, ApiError>;
    async fn act(&self, actor: &Principal, input: ActInput) -> Result<ActResult, ApiError>;
}

#[cfg(any(feature = "sqlite", feature = "postgres"))]
mod service {
    //! What the services of both dialects share: what one holds beside its
    //! database, the checks of an operation, and the rows it writes.

    use std::collections::{BTreeMap, BTreeSet};
    use std::sync::Arc;
    use std::time::{Duration, SystemTime, UNIX_EPOCH};

    use serde_json::Value;

    use super::{
        check_restriction_hierarchy, emit_post_commit_effects, format_rfc3339, has_permission,
        quote_ident, ActInput, ActResult, BestEffortErrorFn, ClockFn, ModerationNotifier,
        PermissionsOfFn, PostCommitEffects, QueueQuery, ReportInput, TargetConfig,
    };
    use crate::auth::Principal;
    use crate::memorystore::MemoryStore;
    use crate::orm::Error;
    use crate::tenancy::TenantContext;
    use crate::ApiError;

    /// The column that holds a row's tenant in a `@tenantScoped` table.
    pub(super) const TENANT_COLUMN: &str = "tenant_id";

    /// How a dialect marks a statement's parameter: by its number, and the
    /// type on Postgres of what its text is compared with or written to.
    pub(super) type Mark = fn(usize, &str) -> String;

    /// The tenant the service's statements over one table name (#923), its
    /// `id` none for a table that is no tenant's. On Postgres row-level
    /// security holds them to it too, but for a role that bypasses it.
    pub(super) struct InTenant {
        pub(super) id: Option<String>,
        mark: Mark,
    }

    impl InTenant {
        /// The tenant the statements over `table` name, `scoped` if it is a
        /// tenant's; refuses a tenant's table with no tenant.
        pub(super) fn of(
            table: &str,
            scoped: bool,
            tenant: Option<&TenantContext>,
            mark: Mark,
        ) -> Result<Self, ApiError> {
            if !scoped {
                return Ok(Self { id: None, mark });
            }
            let tenant = tenant.ok_or_else(|| {
                Error::NoTenant(format!("tenant context is required for {table}"))
            })?;
            let id = Some(tenant.tenant_id().to_owned());
            Ok(Self { id, mark })
        }

        /// The condition that keeps a statement to the tenant, its
        /// parameter the one after the statement's own `params`.
        pub(super) fn condition(&self, params: usize) -> String {
            self.id.as_ref().map_or_else(String::new, |_| {
                format!(" AND {TENANT_COLUMN} = {}", (self.mark)(params + 1, "uuid"))
            })
        }

        /// The insert of `row` into `table`, in the tenant, and its
        /// parameters.
        pub(super) fn insert(&self, table: &str, mut row: Vec<Cell>) -> Insert {
            if let Some(id) = &self.id {
                row.push(Cell(TENANT_COLUMN, "uuid", Some(id.clone())));
            }
            let columns: Vec<&str> = row.iter().map(|cell| cell.0).collect();
            let marks: Vec<String> = (1..)
                .zip(&row)
                .map(|(n, cell)| (self.mark)(n, cell.1))
                .collect();
            let sql = format!(
                "INSERT INTO {} ({}) VALUES ({})",
                quote_ident(table),
                columns.join(", "),
                marks.join(", ")
            );
            let values = row.into_iter().map(|cell| cell.2).collect();
            Insert { sql, values }
        }
    }

    /// A column a service writes, its type on Postgres, and its text.
    pub(super) struct Cell(&'static str, &'static str, Option<String>);

    impl Cell {
        fn text(column: &'static str, value: &str) -> Self {
            Self(column, "text", Some(value.to_owned()))
        }
    }

    /// An insert and its parameters, each a text or NULL.
    pub(super) struct Insert {
        pub(super) sql: String,
        pub(super) values: Vec<Option<String>>,
    }

    /// The row of a report that `actor` makes.
    pub(super) fn report_row(
        actor: &Principal,
        input: &ReportInput,
        id: &str,
        author: Option<String>,
        now_iso: &str,
    ) -> Vec<Cell> {
        vec![
            Cell("id", "uuid", Some(id.to_owned())),
            Cell::text("scope_id", &input.scope_id),
            Cell::text("target_type", &input.target_type),
            Cell::text("target_id", &input.target_id),
            Cell("target_author_id", "text", author),
            Cell::text("reporter_id", &actor.subject),
            Cell::text("reason", &input.reason),
            Cell("note", "text", input.note.clone()),
            Cell("created_at", "timestamptz", Some(now_iso.to_owned())),
            Cell::text("status", "open"),
        ]
    }

    /// Whether `action` restricts the target's author.
    pub(super) fn restricts(action: &str) -> bool {
        matches!(action, "timeout" | "ban")
    }

    /// The open reports a decision resolves, and who made them.
    #[derive(Default)]
    pub(super) struct Resolved {
        pub(super) ids: Vec<String>,
        pub(super) reporters: BTreeSet<String>,
    }

    impl Resolved {
        pub(super) fn add(&mut self, id: String, reporter: String) {
            self.ids.push(id);
            self.reporters.insert(reporter);
        }
    }

    /// The last second of the year 9999, past which a timestamp's text is
    /// no RFC 3339.
    const LAST_SECOND: u64 = 253_402_300_799;

    /// A decision an `act` makes, as its statements write it.
    pub(super) struct Decision {
        id: String,
        /// The status of the reports it resolves.
        pub(super) status: &'static str,
        /// The restriction of a `timeout` or a `ban`.
        restriction_id: Option<String>,
        /// The message of an `escalate`.
        escalation_id: Option<String>,
        /// When a `timeout` ends.
        expires_at: Option<String>,
        pub(super) now_iso: String,
    }

    impl Decision {
        /// The decision `input` asks for, made at `now`.
        pub(super) fn new(input: &ActInput, now: SystemTime) -> Result<Self, ApiError> {
            let action = input.action.as_str();
            let new_id = |wanted: bool| wanted.then(|| uuid::Uuid::new_v4().to_string());
            let expires_at = if action == "timeout" {
                let seconds = u64::try_from(input.duration_seconds.unwrap_or(0)).unwrap_or(0);
                let ends = now
                    .checked_add(Duration::from_secs(seconds))
                    .filter(|ends| *ends <= UNIX_EPOCH + Duration::from_secs(LAST_SECOND))
                    .ok_or_else(|| ApiError::bad_request("durationSeconds is too long"))?;
                Some(format_rfc3339(ends))
            } else {
                None
            };
            Ok(Self {
                id: uuid::Uuid::new_v4().to_string(),
                status: match action {
                    "dismiss" => "dismissed",
                    "escalate" => "escalated",
                    _ => "resolved",
                },
                restriction_id: new_id(restricts(action)),
                escalation_id: new_id(action == "escalate"),
                expires_at,
                now_iso: format_rfc3339(now),
            })
        }

        /// The row of the restriction the decision puts on `author`.
        pub(super) fn restriction_row(
            &self,
            actor: &Principal,
            input: &ActInput,
            author: Option<&str>,
        ) -> Vec<Cell> {
            vec![
                Cell("id", "uuid", self.restriction_id.clone()),
                Cell::text("scope_id", &input.scope_id),
                Cell("principal_id", "text", author.map(ToOwned::to_owned)),
                Cell::text("kind", &input.action),
                Cell::text("sanitized_reason", &input.sanitized_reason),
                Cell("internal_note", "text", input.internal_note.clone()),
                Cell::text("issued_by", &actor.subject),
                Cell("starts_at", "timestamptz", Some(self.now_iso.clone())),
                Cell("expires_at", "timestamptz", self.expires_at.clone()),
            ]
        }

        /// The message of the escalations queue, a column per field, with
        /// the target's row in `snapshot`, a JSON text. The queue's own
        /// columns take their defaults, so it is due at once.
        pub(super) fn escalation_row(
            &self,
            actor: &Principal,
            input: &ActInput,
            resolved: &Resolved,
            snapshot: String,
        ) -> Vec<Cell> {
            vec![
                Cell("id", "uuid", self.escalation_id.clone()),
                Cell("report_ids", "jsonb", Some(json_list(&resolved.ids))),
                Cell::text("scope_id", &input.scope_id),
                Cell::text("target_type", &input.target_type),
                Cell::text("target_id", &input.target_id),
                Cell("target_snapshot", "jsonb", Some(snapshot)),
                Cell::text("escalated_by", &actor.subject),
                Cell::text("reason", &input.sanitized_reason),
                Cell("internal_note", "text", input.internal_note.clone()),
            ]
        }

        /// The row of the audit table.
        pub(super) fn audit_row(
            &self,
            actor: &Principal,
            input: &ActInput,
            author: Option<&str>,
            resolved: &Resolved,
        ) -> Vec<Cell> {
            let restricted = author.filter(|_| restricts(&input.action));
            vec![
                Cell("id", "uuid", Some(self.id.clone())),
                Cell::text("scope_id", &input.scope_id),
                Cell::text("decision_kind", &input.action),
                Cell::text("actor_id", &actor.subject),
                Cell::text("target_type", &input.target_type),
                Cell::text("target_id", &input.target_id),
                Cell(
                    "restricted_principal_id",
                    "text",
                    restricted.map(ToOwned::to_owned),
                ),
                Cell::text("sanitized_reason", &input.sanitized_reason),
                Cell("internal_reason", "text", input.internal_note.clone()),
                Cell("report_ids", "jsonb", Some(json_list(&resolved.ids))),
                Cell("enforced_at", "timestamptz", Some(self.now_iso.clone())),
            ]
        }
    }

    fn json_list(ids: &[String]) -> String {
        Value::from(ids.to_vec()).to_string()
    }

    /// What a service holds beside its database.
    pub(super) struct Host {
        pub(super) targets: BTreeMap<String, TargetConfig>,
        pub(super) permissions_of: Option<PermissionsOfFn>,
        pub(super) memory_store: Option<Arc<dyn MemoryStore>>,
        pub(super) notifier: Option<Arc<dyn ModerationNotifier>>,
        pub(super) clock: ClockFn,
        pub(super) on_best_effort_err: Option<BestEffortErrorFn>,
    }

    impl Host {
        /// The target a route names by its type.
        pub(super) fn target(&self, name: &str) -> Result<&TargetConfig, ApiError> {
            self.targets
                .get(name)
                .ok_or_else(|| ApiError::not_found(format!("Unknown moderation target {name:?}")))
        }

        /// The target of a report, whose reason is one the target takes.
        pub(super) fn reported(&self, input: &ReportInput) -> Result<&TargetConfig, ApiError> {
            let target = self.target(&input.target_type)?;
            if !target.reasons.contains(&input.reason) {
                return Err(ApiError::bad_request(format!(
                    "Invalid report reason {:?}",
                    input.reason
                )));
            }
            Ok(target)
        }

        /// The type of target whose reports `query` asks for, none for
        /// every one's; refuses an actor that does not moderate them.
        pub(super) fn queued<'q>(
            &self,
            actor: &Principal,
            query: &'q QueueQuery,
        ) -> Result<Option<&'q str>, ApiError> {
            let target_type = query.target_type.as_deref().filter(|name| !name.is_empty());
            let holds =
                |t: &TargetConfig| has_permission(&actor.permissions, &t.moderator_permission);
            let allowed = match target_type.and_then(|name| self.targets.get(name)) {
                Some(target) => holds(target),
                None => self.targets.values().all(holds),
            };
            if !allowed {
                return Err(ApiError::forbidden("Insufficient moderation permission"));
            }
            Ok(target_type)
        }

        /// Refuses a restriction with no `author` to hold, or of one
        /// `actor` may not restrict.
        pub(super) async fn restrictable(
            &self,
            actor: &Principal,
            target: &TargetConfig,
            input: &ActInput,
            author: Option<&str>,
        ) -> Result<(), ApiError> {
            if !restricts(&input.action) {
                return Ok(());
            }
            let author = author.ok_or_else(|| {
                ApiError::bad_request("Target has no resolvable author principal")
            })?;
            let held = match &self.permissions_of {
                Some(permissions_of) => permissions_of(author, &input.scope_id).await?,
                None => Vec::new(),
            };
            check_restriction_hierarchy(
                &actor.subject,
                &actor.permissions,
                author,
                &held,
                &target.moderator_permission,
                target.owner_permission.as_deref(),
            )
        }

        /// Tells who a committed decision concerns, and answers it.
        pub(super) async fn decided(
            &self,
            input: ActInput,
            decision: Decision,
            author: Option<&str>,
            resolved: Resolved,
        ) -> ActResult {
            emit_post_commit_effects(PostCommitEffects {
                memory_store: self.memory_store.as_deref(),
                notifier: self.notifier.as_deref(),
                on_err: self.on_best_effort_err.as_ref(),
                action: &input.action,
                next_status: decision.status,
                scope_id: &input.scope_id,
                target_type: &input.target_type,
                target_id: &input.target_id,
                target_author_id: author,
                sanitized_reason: &input.sanitized_reason,
                expires_at: decision.expires_at.as_deref(),
                now_iso: &decision.now_iso,
                reporters: &resolved.reporters,
            })
            .await;
            ActResult {
                decision_id: decision.id,
                action: input.action,
                target_type: input.target_type,
                target_id: input.target_id,
                resolved_report_ids: resolved.ids,
                restriction_id: decision.restriction_id,
                expires_at: decision.expires_at,
                escalation_id: decision.escalation_id,
                enforced_at: decision.now_iso,
            }
        }
    }
}

#[cfg(feature = "sqlite")]
pub mod sqlite {
    //! SQLite moderation service and restriction reader (#931).

    use std::collections::BTreeMap;
    use std::sync::{Arc, Mutex, MutexGuard};
    use std::time::SystemTime;

    use async_trait::async_trait;
    use rusqlite::{
        params_from_iter, types::Value as SqlValue, Connection, OptionalExtension, ToSql,
        TransactionBehavior,
    };
    use serde_json::{Map, Value};

    use super::service::{
        report_row, restricts, Decision, Host, InTenant, Insert, Resolved, TENANT_COLUMN,
    };
    use super::{
        duplicate_report, extract_author_id, format_rfc3339, queue_page, quote_ident, stored_forms,
        validate_action_input, ActInput, ActResult, ActiveRestriction, BestEffortErrorFn, ClockFn,
        ModerationNotifier, OpenReport, PermissionsOfFn, QueueItem, QueueQuery, QueueReport,
        ReadTargetFn, ReportInput, ReportReceipt, RestrictionKind, RestrictionReader, TargetConfig,
    };
    use crate::auth::Principal;
    use crate::memorystore::MemoryStore;
    use crate::orm::sqlite::Tables;
    use crate::page::Page;
    use crate::tenancy::{current_tenant, TenantContext};
    use crate::ApiError;

    /// Whether `table` is a tenant's (#923), as the file defines it.
    fn tenant_scoped(connection: &Connection, table: &str) -> rusqlite::Result<bool> {
        connection
            .prepare_cached("SELECT 1 FROM pragma_table_info(?1) WHERE name = ?2")?
            .exists([table, TENANT_COLUMN])
    }

    fn mark(n: usize, _: &str) -> String {
        format!("?{n}")
    }

    /// The task's tenant, for the statements over `table`: SQLite has no
    /// row-level security, so each names it itself.
    fn in_tenant(connection: &Connection, table: &str) -> Result<InTenant, ApiError> {
        let scoped = tenant_scoped(connection, table)
            .map_err(|e| ApiError::internal(format!("read the columns of {table}: {e}")))?;
        InTenant::of(table, scoped, current_tenant().as_ref(), mark)
    }

    /// A statement's `params`, and the tenant's after them.
    fn params<'a>(tenant: &'a InTenant, params: &[&'a dyn ToSql]) -> Vec<&'a dyn ToSql> {
        let tenant = tenant.id.as_ref().map(|id| id as &dyn ToSql);
        params.iter().copied().chain(tenant).collect()
    }

    fn insert(connection: &Connection, insert: Insert) -> rusqlite::Result<usize> {
        connection.execute(&insert.sql, params_from_iter(insert.values))
    }

    /// Configuration for [`SqliteModerationService`].
    pub struct SqliteServiceOptions {
        pub connection: Arc<Mutex<Connection>>,
        pub reports_table: String,
        pub restrictions_table: String,
        pub audit_table: String,
        pub escalations_table: Option<String>,
        pub targets: BTreeMap<String, TargetConfig>,
        /// Reads the row a report names as its caller sees it, none for one
        /// they may not see ([`read_as_caller`]). For none the row is read
        /// from its table, whoever sees it, as a moderator's decision always
        /// reads it. A row it answers without its author has the stored
        /// row's.
        pub read_target: Option<ReadTargetFn>,
        pub permissions_of: Option<PermissionsOfFn>,
        pub memory_store: Option<Arc<dyn MemoryStore>>,
        pub notifier: Option<Arc<dyn ModerationNotifier>>,
        pub clock: Option<ClockFn>,
        pub on_best_effort_err: Option<BestEffortErrorFn>,
    }

    /// Reads a report's target through the repositories of `tables`, as its
    /// caller: none for a row that is not there, or that they may not see
    /// (D156). It answers the row empty, and the service reads its author
    /// from the stored row.
    #[must_use]
    pub fn read_as_caller(tables: Tables) -> ReadTargetFn {
        Arc::new(move |actor, target_type, id| {
            let (tables, actor) = (tables.clone(), actor.clone());
            let (target_type, id) = (target_type.to_owned(), Value::from(id));
            let tenant = current_tenant();
            Box::pin(async move {
                let seen = tables.sees(&actor, tenant, &target_type, id).await?;
                Ok(seen.then(Map::new))
            })
        })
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
            let principals = stored_forms(subjects);
            let placeholders = vec!["?"; principals.len()].join(", ");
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
            let mut bind: Vec<SqlValue> = principals.into_iter().map(SqlValue::Text).collect();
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
            let principals = stored_forms(subjects);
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
                        let placeholders = vec!["?"; principals.len()].join(", ");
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
                            principals.into_iter().map(SqlValue::Text).collect();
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
        read_target: Option<ReadTargetFn>,
        host: Host,
    }

    /// An open report a decision is about.
    struct Decided {
        id: String,
        reporter: String,
        /// The target's author as the report found it.
        author: Option<String>,
    }

    fn failed(doing: &str) -> impl Fn(rusqlite::Error) -> ApiError + '_ {
        move |err| ApiError::internal(format!("{doing}: {err}"))
    }

    /// The key of the row of `target` that `id` names, as its column holds
    /// it: a UUID hyphenated. The column does not say what it holds, so a
    /// text key is matched as it is before a UUID it is only shaped as.
    fn target_key(
        conn: &Connection,
        target: &TargetConfig,
        id: &str,
        tenant: &InTenant,
    ) -> Result<Option<String>, rusqlite::Error> {
        let mut bind = stored_forms(&[id]);
        let marks = vec!["?"; bind.len()].join(", ");
        let in_tenant = tenant.condition(bind.len());
        bind.extend(tenant.id.clone());
        bind.push(id.to_owned());
        let key = quote_ident(target.key());
        let sql = format!(
            "SELECT CAST({key} AS TEXT) FROM {} WHERE {key} IN ({marks}){in_tenant} ORDER BY {key} = ? DESC LIMIT 1",
            quote_ident(&target.sql_table)
        );
        conn.query_row(&sql, params_from_iter(bind), |row| row.get(0))
            .optional()
    }

    /// The row of `target` that `id` names, by column.
    fn target_row(
        conn: &Connection,
        target: &TargetConfig,
        id: &str,
        tenant: &InTenant,
    ) -> Result<Option<Map<String, Value>>, rusqlite::Error> {
        let Some(key) = target_key(conn, target, id, tenant)? else {
            return Ok(None);
        };
        let mut statement = conn.prepare(&format!(
            "SELECT * FROM {} WHERE {} = ?1{}",
            quote_ident(&target.sql_table),
            quote_ident(target.key()),
            tenant.condition(1)
        ))?;
        let columns: Vec<String> = statement
            .column_names()
            .into_iter()
            .map(ToOwned::to_owned)
            .collect();
        statement
            .query_row(&*params(tenant, &[&key]), |row| {
                let mut out = Map::new();
                for (i, column) in columns.into_iter().enumerate() {
                    let value = match row.get::<_, SqlValue>(i)? {
                        SqlValue::Integer(number) => Value::from(number),
                        SqlValue::Real(number) => Value::from(number),
                        SqlValue::Text(text) => Value::from(text),
                        SqlValue::Null | SqlValue::Blob(_) => Value::Null,
                    };
                    out.insert(column, value);
                }
                Ok(out)
            })
            .optional()
    }

    impl SqliteModerationService {
        fn locked(&self) -> Result<MutexGuard<'_, Connection>, ApiError> {
            self.connection
                .lock()
                .map_err(|_| ApiError::internal("moderation sqlite lock poisoned"))
        }

        /// The stored row of a target, whoever sees it.
        fn read_row(
            &self,
            target: &TargetConfig,
            id: &str,
        ) -> Result<Option<Map<String, Value>>, ApiError> {
            let conn = self.locked()?;
            let tenant = in_tenant(&conn, &target.sql_table)?;
            target_row(&conn, target, id, &tenant).map_err(failed("read moderation target"))
        }

        #[must_use]
        pub fn new(opts: SqliteServiceOptions) -> Self {
            Self {
                connection: opts.connection,
                reports_table: opts.reports_table,
                restrictions_table: opts.restrictions_table,
                audit_table: opts.audit_table,
                escalations_table: opts.escalations_table,
                read_target: opts.read_target,
                host: Host {
                    targets: opts.targets,
                    permissions_of: opts.permissions_of,
                    memory_store: opts.memory_store,
                    notifier: opts.notifier,
                    clock: opts.clock.unwrap_or_else(|| Arc::new(SystemTime::now)),
                    on_best_effort_err: opts.on_best_effort_err,
                },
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

        /// How many restrictions `author` has ever had, in either form of a
        /// UUID, in `scope_id` or in all.
        fn count_restrictions(&self, author: &str, scope_id: &str) -> Result<i64, ApiError> {
            let conn = self.locked()?;
            let table = &self.restrictions_table;
            let tenant = in_tenant(&conn, table)?;
            let mut bind = stored_forms(&[author]);
            let sql = format!(
                "SELECT COUNT(*) FROM {} WHERE principal_id IN ({}) AND (scope_id = '' OR scope_id = ?){}",
                quote_ident(table),
                vec!["?"; bind.len()].join(", "),
                tenant.condition(bind.len() + 1)
            );
            bind.push(scope_id.to_owned());
            bind.extend(tenant.id);
            conn.query_row(&sql, params_from_iter(bind), |row| row.get(0))
                .map_err(failed("count moderation restrictions"))
        }

        /// Submits a private moderation report (`POST /api/<table>/{id}/report`).
        pub async fn report(
            &self,
            actor: &Principal,
            input: ReportInput,
        ) -> Result<ReportReceipt, ApiError> {
            let target = self.host.reported(&input)?;
            let seen = match &self.read_target {
                Some(read) => read(actor, &input.target_type, &input.target_id).await?,
                None => self.read_row(target, &input.target_id)?,
            }
            .ok_or_else(|| ApiError::not_found("Target not found"))?;
            let author = match extract_author_id(&seen, target) {
                None if self.read_target.is_some() => self
                    .read_row(target, &input.target_id)?
                    .and_then(|row| extract_author_id(&row, target)),
                author => author,
            };
            let report_id = uuid::Uuid::new_v4().to_string();
            let now_iso = format_rfc3339((self.host.clock)());
            let conn = self.locked()?;
            let row = report_row(actor, &input, &report_id, author, &now_iso);
            let tenant = in_tenant(&conn, &self.reports_table)?;
            if let Err(err) = insert(&conn, tenant.insert(&self.reports_table, row)) {
                if err.to_string().to_lowercase().contains("unique") {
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
                status: "open".to_owned(),
            })
        }

        /// Lists the open reports by target, newest first
        /// (`GET /api/moderation/queue`).
        pub async fn queue(
            &self,
            actor: &Principal,
            query: QueueQuery,
        ) -> Result<Page<QueueItem>, ApiError> {
            let target_type = self.host.queued(actor, &query)?;
            let rows = {
                let conn = self.locked()?;
                let tenant = in_tenant(&conn, &self.reports_table)?;
                let mut bind = vec![query.scope_id.clone()];
                let mut of_type = "";
                if let Some(name) = target_type {
                    of_type = " AND target_type = ?2";
                    bind.push(name.to_owned());
                }
                let of_tenant = tenant.condition(bind.len());
                bind.extend(tenant.id);
                let sql = format!(
                    "SELECT target_type, target_id, target_author_id, id, reporter_id, reason, note, created_at \
                     FROM {} WHERE status = 'open' AND scope_id = ?1{of_type}{of_tenant} \
                     ORDER BY created_at DESC, id DESC",
                    quote_ident(&self.reports_table)
                );
                let read = |conn: &Connection| {
                    conn.prepare(&sql)?
                        .query_map(params_from_iter(bind), |row| {
                            Ok(OpenReport {
                                target_type: row.get(0)?,
                                target_id: row.get(1)?,
                                target_author_id: row.get(2)?,
                                report: QueueReport {
                                    id: row.get(3)?,
                                    reporter_id: row.get(4)?,
                                    reason: row.get(5)?,
                                    note: row.get(6)?,
                                    created_at: row.get(7)?,
                                },
                            })
                        })?
                        .collect::<Result<Vec<_>, _>>()
                };
                read(&conn).map_err(failed("read moderation queue"))?
            };
            let mut page = queue_page(rows, &query)?;
            let (reader, now) = (self.reader(), (self.host.clock)());
            for item in &mut page.items {
                let Some(author) = item.target_author_id.clone() else {
                    continue;
                };
                item.author_history.prior_restrictions_count =
                    self.count_restrictions(&author, &query.scope_id)?;
                if let Some(active) = reader
                    .active_restriction(&[author], &query.scope_id, now)
                    .await?
                {
                    item.author_history.active_restriction_kind = Some(active.kind);
                    item.author_history.active_restriction_expires_at = active.expires_at;
                }
            }
            Ok(page)
        }

        /// Executes an atomic moderation action (`POST /api/moderation/act`).
        pub async fn act(&self, actor: &Principal, input: ActInput) -> Result<ActResult, ApiError> {
            let target = self.host.target(&input.target_type)?;
            validate_action_input(actor, target, &input, self.escalations_table.as_deref())?;

            let (target_row, author) = {
                let conn = self.locked()?;
                let tenant = in_tenant(&conn, &target.sql_table)?;
                let row = target_row(&conn, target, &input.target_id, &tenant)
                    .map_err(failed("read moderation target"))?;
                let mut author = row.as_ref().and_then(|row| extract_author_id(row, target));
                if author.is_none() && restricts(&input.action) {
                    author = self.reported_author(&conn, &input)?;
                }
                (row, author)
            };
            // The connection is unlocked, which the host may read the
            // author's permissions through.
            self.host
                .restrictable(actor, target, &input, author.as_deref())
                .await?;
            let decision = Decision::new(&input, (self.host.clock)())?;
            let resolved = self.enforce(
                actor,
                target,
                &input,
                &decision,
                author.as_deref(),
                target_row,
            )?;
            Ok(self
                .host
                .decided(input, decision, author.as_deref(), resolved)
                .await)
        }

        /// The author a report the decision resolves names, for a target
        /// whose row is gone.
        fn reported_author(
            &self,
            conn: &Connection,
            input: &ActInput,
        ) -> Result<Option<String>, ApiError> {
            let tenant = in_tenant(conn, &self.reports_table)?;
            let reports = self
                .open_reports(conn, input, &tenant)
                .map_err(failed("read moderation reports"))?;
            let mut authors = reports.into_iter().filter_map(|report| report.author);
            Ok(authors.find(|author| !author.is_empty()))
        }

        /// Writes `decision` in one transaction: the open reports it
        /// resolves.
        fn enforce(
            &self,
            actor: &Principal,
            target: &TargetConfig,
            input: &ActInput,
            decision: &Decision,
            author: Option<&str>,
            target_row: Option<Map<String, Value>>,
        ) -> Result<Resolved, ApiError> {
            let mut conn = self.locked()?;
            // It reads before it writes, and would meet SQLITE_BUSY where
            // another connection wrote in between.
            let tx = conn
                .transaction_with_behavior(TransactionBehavior::Immediate)
                .map_err(failed("begin moderation tx"))?;
            let reports_tenant = in_tenant(&tx, &self.reports_table)?;
            let mut resolved = Resolved::default();
            for report in self
                .open_reports(&tx, input, &reports_tenant)
                .map_err(failed("read moderation reports"))?
            {
                resolved.add(report.id, report.reporter);
            }

            match (input.action.as_str(), &self.escalations_table) {
                ("remove", _) => {
                    let tenant = in_tenant(&tx, &target.sql_table)?;
                    // None is a row that is gone, whose reports resolve.
                    let key = target_key(&tx, target, &input.target_id, &tenant)
                        .map_err(failed("read moderation target"))?;
                    let q = format!(
                        "UPDATE {} SET moderation_removed_at = ?1, moderation_tombstone_reason = ?2, moderation_removed_by = ?3 WHERE {} = ?4{}",
                        quote_ident(&target.sql_table),
                        quote_ident(target.key()),
                        tenant.condition(4)
                    );
                    let bind = rusqlite::params![
                        decision.now_iso,
                        input.sanitized_reason,
                        actor.subject,
                        key
                    ];
                    tx.execute(&q, &*params(&tenant, bind))
                        .map_err(failed("tombstone target"))?;
                }
                ("timeout" | "ban", _) => {
                    let table = &self.restrictions_table;
                    let row = decision.restriction_row(actor, input, author);
                    insert(&tx, in_tenant(&tx, table)?.insert(table, row))
                        .map_err(failed("insert restriction"))?;
                }
                ("escalate", Some(table)) => {
                    let snapshot = Value::Object(target_row.unwrap_or_default()).to_string();
                    let row = decision.escalation_row(actor, input, &resolved, snapshot);
                    insert(&tx, in_tenant(&tx, table)?.insert(table, row))
                        .map_err(failed("insert escalation"))?;
                }
                _ => {}
            }

            for id in &resolved.ids {
                let q = format!(
                    "UPDATE {} SET status = ?1, resolved_at = ?2, resolved_by = ?3 WHERE id = ?4 AND status = 'open'{}",
                    quote_ident(&self.reports_table),
                    reports_tenant.condition(4)
                );
                let bind = rusqlite::params![decision.status, decision.now_iso, actor.subject, id];
                tx.execute(&q, &*params(&reports_tenant, bind))
                    .map_err(failed("resolve report"))?;
            }

            let table = &self.audit_table;
            let row = decision.audit_row(actor, input, author, &resolved);
            insert(&tx, in_tenant(&tx, table)?.insert(table, row))
                .map_err(failed("insert moderation audit"))?;
            tx.commit().map_err(failed("commit moderation tx"))?;
            Ok(resolved)
        }

        /// The open reports a decision resolves, oldest first. A report
        /// holds the target's id as its reporter gave it, and a decision
        /// names a report in either form of its id.
        fn open_reports(
            &self,
            conn: &Connection,
            input: &ActInput,
            tenant: &InTenant,
        ) -> Result<Vec<Decided>, rusqlite::Error> {
            let named = stored_forms(&input.report_ids);
            let mut bind = vec![input.scope_id.clone(), input.target_type.clone()];
            let targets = stored_forms(&[&input.target_id]);
            let sql = format!(
                "SELECT id, reporter_id, target_author_id FROM {} \
                 WHERE scope_id = ? AND target_type = ? AND target_id IN ({}) AND status = 'open'{} \
                 ORDER BY created_at, id",
                quote_ident(&self.reports_table),
                vec!["?"; targets.len()].join(", "),
                tenant.condition(2 + targets.len())
            );
            bind.extend(targets);
            bind.extend(tenant.id.clone());
            let mut reports = conn
                .prepare(&sql)?
                .query_map(params_from_iter(bind), |row| {
                    Ok(Decided {
                        id: row.get(0)?,
                        reporter: row.get(1)?,
                        author: row.get(2)?,
                    })
                })?
                .collect::<Result<Vec<_>, _>>()?;
            reports.retain(|report| named.is_empty() || named.contains(&report.id));
            Ok(reports)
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

        async fn queue(
            &self,
            actor: &Principal,
            query: QueueQuery,
        ) -> Result<Page<QueueItem>, ApiError> {
            self.queue(actor, query).await
        }

        async fn act(&self, actor: &Principal, input: ActInput) -> Result<ActResult, ApiError> {
            self.act(actor, input).await
        }
    }
}

#[cfg(feature = "postgres")]
pub mod postgres {
    //! Postgres moderation service and restriction reader (#931).

    use std::collections::BTreeMap;
    use std::sync::Arc;
    use std::time::SystemTime;

    use async_trait::async_trait;
    use deadpool_postgres::{Client, GenericClient, Pool, Transaction};
    use serde_json::{Map, Value};
    use tokio::sync::OnceCell;
    use tokio_postgres::types::ToSql;

    use super::service::{
        report_row, restricts, Decision, Host, InTenant, Insert, Resolved, TENANT_COLUMN,
    };
    use super::{
        duplicate_report, extract_author_id, format_rfc3339, queue_page, quote_ident, stored_forms,
        validate_action_input, ActInput, ActResult, ActiveRestriction, BestEffortErrorFn, ClockFn,
        ModerationHandler, ModerationNotifier, OpenReport, PermissionsOfFn, QueueItem, QueueQuery,
        QueueReport, ReadTargetFn, ReportInput, ReportReceipt, RestrictionKind, RestrictionReader,
        TargetConfig,
    };
    use crate::auth::Principal;
    use crate::memorystore::MemoryStore;
    use crate::orm::postgres::{begin_in_tenant, commit, failure, Tables};
    use crate::orm::{ConstraintKind, Error};
    use crate::page::Page;
    use crate::tenancy::{current_tenant, TenantContext};
    use crate::uuid62::parse_uuid;
    use crate::ApiError;

    fn failed(doing: &str) -> impl Fn(tokio_postgres::Error) -> ApiError + '_ {
        move |err| failure(doing, &err).into()
    }

    async fn connection(pool: &Pool) -> Result<Client, ApiError> {
        pool.get().await.map_err(|err| {
            ApiError::service_unavailable(format!("the database is unreachable: {err}"))
        })
    }

    /// The type of `table`'s `column` as the database defines it, without a
    /// length, to which a cast would cut a text. None for a column the
    /// table has not.
    async fn column_type<C: GenericClient + Sync>(
        client: &C,
        table: &str,
        column: &str,
    ) -> Result<Option<String>, ApiError> {
        let sql = "SELECT format_type(atttypid, -1) FROM pg_attribute \
                   WHERE attrelid = to_regclass($1) AND attname = $2 AND NOT attisdropped";
        let doing = "read a moderation table's columns";
        let statement = client.prepare_cached(sql).await.map_err(failed(doing))?;
        let row = client
            .query_opt(&statement, &[&quote_ident(table), &column])
            .await
            .map_err(failed(doing))?;
        Ok(row.map(|row| row.get(0)))
    }

    /// Reads active moderation restrictions from Postgres on every call.
    /// Where they are a tenant's, a call reads the request's tenant's, and
    /// finds none with no tenant.
    pub struct PostgresRestrictions {
        pool: Pool,
        restrictions_table: String,
        /// Whether the restrictions are a tenant's, once a call has asked.
        scoped: OnceCell<bool>,
    }

    impl PostgresRestrictions {
        /// The reader of a table by its SQL name.
        #[must_use]
        pub fn new(pool: Pool, restrictions_table: String) -> Self {
            Self {
                pool,
                restrictions_table,
                scoped: OnceCell::new(),
            }
        }

        #[must_use]
        pub fn from_tables(tables: &Tables, restrictions_table: impl Into<String>) -> Self {
            Self::new(tables.pool().clone(), restrictions_table.into())
        }
    }

    /// Reads the active restriction on `subjects` from `table` on `client`,
    /// in `tenant`, by its id, where the table is a tenant's.
    async fn active_on<C: GenericClient + Sync>(
        client: &C,
        table: &str,
        tenant: Option<&str>,
        subjects: &[String],
        scope_id: &str,
        now: SystemTime,
    ) -> Result<Option<ActiveRestriction>, ApiError> {
        let principals = stored_forms(subjects);
        let now_iso = format_rfc3339(now);
        let mut params: Vec<&(dyn ToSql + Sync)> = vec![&principals, &scope_id, &now_iso];
        let mut in_tenant = String::new();
        if let Some(id) = &tenant {
            params.push(id);
            in_tenant = format!("AND {TENANT_COLUMN} = $4::text::uuid ");
        }
        let sql = format!(
            "SELECT id::text, principal_id::text, kind::text, sanitized_reason, starts_at, expires_at \
             FROM {} \
             WHERE principal_id::text = ANY($1) \
               AND (scope_id = $2 OR scope_id = '') \
               AND revoked_at IS NULL \
               AND starts_at <= $3::text::timestamptz \
               AND (expires_at IS NULL OR expires_at > $3::text::timestamptz) \
               {in_tenant}\
             ORDER BY CASE WHEN kind::text = 'ban' THEN 0 ELSE 1 END, starts_at DESC \
             LIMIT 1",
            quote_ident(table)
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
            starts_at: format_rfc3339(row.get(4)),
            expires_at: row.get::<_, Option<SystemTime>>(5).map(format_rfc3339),
        }))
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
            let table = &self.restrictions_table;
            let mut client = connection(&self.pool).await?;
            let scoped = *self
                .scoped
                .get_or_try_init(|| async {
                    let column = column_type(&client, table, TENANT_COLUMN).await?;
                    Ok::<_, ApiError>(column.is_some())
                })
                .await?;
            if !scoped {
                return active_on(&client, table, None, subjects, scope_id, now).await;
            }
            let Some(tenant) = tenant else {
                return Ok(None);
            };
            let tx = begin_in_tenant(&mut client, tenant).await?;
            let id = Some(tenant.tenant_id());
            let active = active_on(&tx, table, id, subjects, scope_id, now).await?;
            commit(tx).await?;
            Ok(active)
        }
    }

    /// Configuration for [`PostgresModerationService`].
    pub struct PostgresServiceOptions {
        pub pool: Pool,
        pub reports_table: String,
        pub restrictions_table: String,
        pub audit_table: String,
        pub escalations_table: Option<String>,
        pub targets: BTreeMap<String, TargetConfig>,
        /// Reads the row a report names as its caller sees it, none for one
        /// they may not see ([`read_as_caller`]). For none the row is read
        /// from its table, whoever sees it, as a moderator's decision always
        /// reads it. A row it answers without its author has the stored
        /// row's.
        pub read_target: Option<ReadTargetFn>,
        pub permissions_of: Option<PermissionsOfFn>,
        pub memory_store: Option<Arc<dyn MemoryStore>>,
        pub notifier: Option<Arc<dyn ModerationNotifier>>,
        pub clock: Option<ClockFn>,
        pub on_best_effort_err: Option<BestEffortErrorFn>,
    }

    /// Reads a report's target through the repositories of `tables`, as its
    /// caller: none for a row that is not there, or that they may not see
    /// (D156). It answers the row empty, and the service reads its author
    /// from the stored row.
    #[must_use]
    pub fn read_as_caller(tables: Tables) -> ReadTargetFn {
        Arc::new(move |actor, target_type, id| {
            let (tables, actor) = (tables.clone(), actor.clone());
            let (target_type, id) = (target_type.to_owned(), Value::from(id));
            let tenant = current_tenant();
            Box::pin(async move {
                let seen = tables.sees(&actor, tenant, &target_type, &id).await?;
                Ok(seen.then(Map::new))
            })
        })
    }

    /// Postgres-backed moderation operations service (`report`, `queue`,
    /// `act`), each over connections of the pool.
    /// Over a tenant's tables (#923) each operation reads and writes the rows
    /// of the task's tenant, which the tenant layer sets for a request, and
    /// is refused, 403, with none.
    pub struct PostgresModerationService {
        pool: Pool,
        reports_table: String,
        restrictions_table: String,
        audit_table: String,
        escalations_table: Option<String>,
        read_target: Option<ReadTargetFn>,
        host: Host,
    }

    fn mark(n: usize, kind: &str) -> String {
        format!("${n}::text::{kind}")
    }

    /// Opens a transaction for an operation's statements, which names the
    /// task's tenant to row-level security.
    async fn begin(client: &mut Client) -> Result<Transaction<'_>, ApiError> {
        match current_tenant() {
            Some(tenant) => Ok(begin_in_tenant(client, &tenant).await?),
            None => client.transaction().await.map_err(failed("BEGIN")),
        }
    }

    /// The task's tenant, for the statements over `table`, which name it
    /// beside row-level security: a role may bypass the policies.
    async fn in_tenant(tx: &Transaction<'_>, table: &str) -> Result<InTenant, ApiError> {
        let scoped = column_type(tx, table, TENANT_COLUMN).await?.is_some();
        InTenant::of(table, scoped, current_tenant().as_ref(), mark)
    }

    /// A statement's `params`, and the tenant's after them.
    fn params<'a>(
        tenant: &'a InTenant,
        params: &[&'a (dyn ToSql + Sync)],
    ) -> Vec<&'a (dyn ToSql + Sync)> {
        let tenant = tenant.id.as_ref().map(|id| id as &(dyn ToSql + Sync));
        params.iter().copied().chain(tenant).collect()
    }

    async fn insert(tx: &Transaction<'_>, doing: &str, insert: Insert) -> Result<(), Error> {
        let values: Vec<&(dyn ToSql + Sync)> = insert
            .values
            .iter()
            .map(|value| value as &(dyn ToSql + Sync))
            .collect();
        tx.execute(&insert.sql, &values)
            .await
            .map(|_| ())
            .map_err(|err| failure(doing, &err))
    }

    /// How a statement finds a target's row.
    struct Keyed {
        /// The type of the key's column.
        kind: String,
        tenant: InTenant,
    }

    impl Keyed {
        async fn of(tx: &Transaction<'_>, target: &TargetConfig) -> Result<Self, ApiError> {
            let kind = column_type(tx, &target.sql_table, target.key()).await?;
            Ok(Self {
                kind: kind.unwrap_or_else(|| "text".to_owned()),
                tenant: in_tenant(tx, &target.sql_table).await?,
            })
        }

        /// The key `id` names, as its column holds it: a UUID hyphenated.
        /// None for a text that is no UUID, which no row has as its key.
        fn key(&self, id: &str) -> Option<String> {
            if self.kind == "uuid" {
                return parse_uuid(id).map(|id| id.hyphenated().to_string());
            }
            Some(id.to_owned())
        }

        /// The texts a report may hold `id` by: a UUID in either form, and
        /// any other key as it is, though it be shaped as base62.
        fn forms(&self, id: &str) -> Vec<String> {
            if self.kind == "uuid" {
                return stored_forms(&[id]);
            }
            vec![id.to_owned()]
        }

        /// The row of `target` that `id` names, by column, as a JSON text,
        /// which holds a number to its last digit.
        async fn row(
            &self,
            tx: &Transaction<'_>,
            target: &TargetConfig,
            id: &str,
        ) -> Result<Option<String>, ApiError> {
            let Some(key) = self.key(id) else {
                return Ok(None);
            };
            let sql = format!(
                "SELECT to_jsonb(r.*)::text FROM {} AS r WHERE {} = {}{}",
                quote_ident(&target.sql_table),
                quote_ident(target.key()),
                mark(1, &self.kind),
                self.tenant.condition(1)
            );
            let row = tx
                .query_opt(&sql, &params(&self.tenant, &[&key]))
                .await
                .map_err(failed("read moderation target"))?;
            Ok(row.map(|row| row.get(0)))
        }
    }

    fn by_column(row: &str) -> Result<Map<String, Value>, ApiError> {
        serde_json::from_str(row)
            .map_err(|err| ApiError::internal(format!("read moderation target: {err}")))
    }

    /// The author `row` names, as the target's column holds it: a host's
    /// row may hold a UUID in base62.
    async fn author_of(
        tx: &Transaction<'_>,
        target: &TargetConfig,
        row: &Map<String, Value>,
    ) -> Result<Option<String>, ApiError> {
        let Some(author) = extract_author_id(row, target) else {
            return Ok(None);
        };
        let kind = column_type(tx, &target.sql_table, &target.author_column).await?;
        let id = parse_uuid(&author).filter(|_| kind.as_deref() == Some("uuid"));
        Ok(Some(id.map_or(author, |id| id.hyphenated().to_string())))
    }

    /// The open reports a decision resolves: of its scope, `$1`, its
    /// target's type, `$2`, and id in the forms `$3`, and those `$4` names,
    /// or all for none.
    const DECIDED: &str = "scope_id = $1 AND target_type = $2 AND target_id = ANY($3) \
         AND status = 'open' AND (cardinality($4::text[]) = 0 OR id::text = ANY($4::text[]))";

    impl PostgresModerationService {
        #[must_use]
        pub fn new(opts: PostgresServiceOptions) -> Self {
            Self {
                pool: opts.pool,
                reports_table: opts.reports_table,
                restrictions_table: opts.restrictions_table,
                audit_table: opts.audit_table,
                escalations_table: opts.escalations_table,
                read_target: opts.read_target,
                host: Host {
                    targets: opts.targets,
                    permissions_of: opts.permissions_of,
                    memory_store: opts.memory_store,
                    notifier: opts.notifier,
                    clock: opts.clock.unwrap_or_else(|| Arc::new(SystemTime::now)),
                    on_best_effort_err: opts.on_best_effort_err,
                },
            }
        }

        /// Returns a [`PostgresRestrictions`] reader over the same pool.
        #[must_use]
        pub fn reader(&self) -> Arc<PostgresRestrictions> {
            Arc::new(PostgresRestrictions::new(
                self.pool.clone(),
                self.restrictions_table.clone(),
            ))
        }

        /// The author a report the decision resolves names, for a target
        /// whose row is gone.
        async fn reported_author(
            &self,
            tx: &Transaction<'_>,
            input: &ActInput,
            keyed: &Keyed,
        ) -> Result<Option<String>, ApiError> {
            let tenant = in_tenant(tx, &self.reports_table).await?;
            let sql = format!(
                "SELECT target_author_id FROM {} WHERE {DECIDED} AND target_author_id <> ''{} \
                 ORDER BY created_at, id LIMIT 1",
                quote_ident(&self.reports_table),
                tenant.condition(4)
            );
            let (targets, named) = (
                keyed.forms(&input.target_id),
                stored_forms(&input.report_ids),
            );
            let bind = params(
                &tenant,
                &[&input.scope_id, &input.target_type, &targets, &named],
            );
            let row = tx
                .query_opt(&sql, &bind)
                .await
                .map_err(failed("read moderation reports"))?;
            Ok(row.map(|row| row.get(0)))
        }

        /// Resolves the open reports a decision is about. A second decision
        /// waits for the first's, and resolves what that left open.
        async fn resolve(
            &self,
            tx: &Transaction<'_>,
            actor: &Principal,
            input: &ActInput,
            decision: &Decision,
            keyed: &Keyed,
        ) -> Result<Resolved, ApiError> {
            let tenant = in_tenant(tx, &self.reports_table).await?;
            let sql = format!(
                "WITH resolved AS (\
                 UPDATE {} SET status = $5, resolved_at = $6::text::timestamptz, resolved_by = $7 \
                 WHERE {DECIDED}{} RETURNING id, reporter_id, created_at) \
                 SELECT id::text, reporter_id FROM resolved ORDER BY created_at, id",
                quote_ident(&self.reports_table),
                tenant.condition(7)
            );
            let (targets, named) = (
                keyed.forms(&input.target_id),
                stored_forms(&input.report_ids),
            );
            let bind = params(
                &tenant,
                &[
                    &input.scope_id,
                    &input.target_type,
                    &targets,
                    &named,
                    &decision.status,
                    &decision.now_iso,
                    &actor.subject,
                ],
            );
            let rows = tx
                .query(&sql, &bind)
                .await
                .map_err(failed("resolve moderation reports"))?;
            let mut resolved = Resolved::default();
            for row in rows {
                resolved.add(row.get(0), row.get(1));
            }
            Ok(resolved)
        }

        /// Fills the history of each item's author.
        async fn read_histories(
            &self,
            tx: &Transaction<'_>,
            items: &mut [QueueItem],
            scope_id: &str,
        ) -> Result<(), ApiError> {
            let table = &self.restrictions_table;
            let tenant = in_tenant(tx, table).await?;
            let now = (self.host.clock)();
            let count = format!(
                "SELECT COUNT(*) FROM {} WHERE principal_id = ANY($1) AND (scope_id = '' OR scope_id = $2){}",
                quote_ident(table),
                tenant.condition(2)
            );
            for item in items {
                let Some(author) = item.target_author_id.clone() else {
                    continue;
                };
                let authors = [author];
                let history = &mut item.author_history;
                history.prior_restrictions_count = tx
                    .query_one(
                        &count,
                        &params(&tenant, &[&stored_forms(&authors), &scope_id]),
                    )
                    .await
                    .map_err(failed("count moderation restrictions"))?
                    .get(0);
                let id = tenant.id.as_deref();
                if let Some(active) = active_on(tx, table, id, &authors, scope_id, now).await? {
                    history.active_restriction_kind = Some(active.kind);
                    history.active_restriction_expires_at = active.expires_at;
                }
            }
            Ok(())
        }
    }

    #[async_trait]
    impl ModerationHandler for PostgresModerationService {
        async fn report(
            &self,
            actor: &Principal,
            input: ReportInput,
        ) -> Result<ReportReceipt, ApiError> {
            if actor.subject.is_empty() {
                return Err(ApiError::unauthorized("Authentication required"));
            }
            let target = self.host.reported(&input)?;
            // The host reads before the service takes a connection, since it
            // may read through the same pool.
            let seen = match &self.read_target {
                Some(read) => Some(read(actor, &input.target_type, &input.target_id).await?),
                None => None,
            };
            let mut client = connection(&self.pool).await?;
            let tx = begin(&mut client).await?;
            let stored = async || {
                let keyed = Keyed::of(&tx, target).await?;
                let row = keyed.row(&tx, target, &input.target_id).await?;
                row.as_deref().map(by_column).transpose()
            };
            let hosted = seen.is_some();
            let row = match seen {
                Some(row) => row,
                None => stored().await?,
            };
            let row = row.ok_or_else(|| ApiError::not_found("Target not found"))?;
            let mut author = author_of(&tx, target, &row).await?;
            if author.is_none() && hosted {
                if let Some(row) = stored().await? {
                    author = author_of(&tx, target, &row).await?;
                }
            }
            let report_id = uuid::Uuid::new_v4().to_string();
            let now_iso = format_rfc3339((self.host.clock)());
            let row = report_row(actor, &input, &report_id, author, &now_iso);
            let tenant = in_tenant(&tx, &self.reports_table).await?;
            let report = tenant.insert(&self.reports_table, row);
            match insert(&tx, "insert moderation report", report).await {
                Err(Error::Constraint(refused)) if refused.kind == ConstraintKind::Unique => {
                    return Err(duplicate_report(
                        "You already have an open report on this item",
                    ));
                }
                inserted => inserted?,
            }
            commit(tx).await?;
            Ok(ReportReceipt {
                report_id,
                status: "open".to_owned(),
            })
        }

        async fn queue(
            &self,
            actor: &Principal,
            query: QueueQuery,
        ) -> Result<Page<QueueItem>, ApiError> {
            let target_type = self.host.queued(actor, &query)?;
            let mut client = connection(&self.pool).await?;
            let tx = begin(&mut client).await?;
            let tenant = in_tenant(&tx, &self.reports_table).await?;
            let sql = format!(
                "SELECT target_type, target_id, target_author_id, id::text, reporter_id, reason, note, created_at \
                 FROM {} WHERE status = 'open' AND scope_id = $1 AND ($2::text IS NULL OR target_type = $2){} \
                 ORDER BY created_at DESC, id DESC",
                quote_ident(&self.reports_table),
                tenant.condition(2)
            );
            let rows = tx
                .query(&sql, &params(&tenant, &[&query.scope_id, &target_type]))
                .await
                .map_err(failed("read moderation queue"))?;
            let rows = rows.iter().map(|row| OpenReport {
                target_type: row.get(0),
                target_id: row.get(1),
                target_author_id: row.get(2),
                report: QueueReport {
                    id: row.get(3),
                    reporter_id: row.get(4),
                    reason: row.get(5),
                    note: row.get(6),
                    created_at: format_rfc3339(row.get(7)),
                },
            });
            let mut page = queue_page(rows.collect(), &query)?;
            self.read_histories(&tx, &mut page.items, &query.scope_id)
                .await?;
            commit(tx).await?;
            Ok(page)
        }

        async fn act(&self, actor: &Principal, input: ActInput) -> Result<ActResult, ApiError> {
            let target = self.host.target(&input.target_type)?;
            validate_action_input(actor, target, &input, self.escalations_table.as_deref())?;

            let (keyed, row, author) = {
                let mut client = connection(&self.pool).await?;
                let tx = begin(&mut client).await?;
                let keyed = Keyed::of(&tx, target).await?;
                let row = keyed.row(&tx, target, &input.target_id).await?;
                let mut author = match &row {
                    Some(row) => author_of(&tx, target, &by_column(row)?).await?,
                    None => None,
                };
                if author.is_none() && restricts(&input.action) {
                    author = self.reported_author(&tx, &input, &keyed).await?;
                }
                commit(tx).await?;
                (keyed, row, author)
            };
            // The connection is back in the pool, which the host may read
            // the author's permissions through.
            let author = author.as_deref();
            self.host
                .restrictable(actor, target, &input, author)
                .await?;

            let decision = Decision::new(&input, (self.host.clock)())?;
            let mut client = connection(&self.pool).await?;
            let tx = begin(&mut client).await?;
            let resolved = self.resolve(&tx, actor, &input, &decision, &keyed).await?;
            match (input.action.as_str(), &self.escalations_table) {
                ("remove", _) => {
                    // None is no key, whose reports resolve.
                    if let Some(key) = keyed.key(&input.target_id) {
                        let sql = format!(
                            "UPDATE {} SET moderation_removed_at = $1::text::timestamptz, \
                             moderation_tombstone_reason = $2, moderation_removed_by = $3 WHERE {} = {}{}",
                            quote_ident(&target.sql_table),
                            quote_ident(target.key()),
                            mark(4, &keyed.kind),
                            keyed.tenant.condition(4)
                        );
                        let bind = params(
                            &keyed.tenant,
                            &[
                                &decision.now_iso,
                                &input.sanitized_reason,
                                &actor.subject,
                                &key,
                            ],
                        );
                        tx.execute(&sql, &bind)
                            .await
                            .map_err(failed("tombstone target"))?;
                    }
                }
                ("timeout" | "ban", _) => {
                    let table = &self.restrictions_table;
                    let row = decision.restriction_row(actor, &input, author);
                    let restriction = in_tenant(&tx, table).await?.insert(table, row);
                    insert(&tx, "insert restriction", restriction).await?;
                }
                ("escalate", Some(table)) => {
                    let snapshot = row.unwrap_or_else(|| "{}".to_owned());
                    let row = decision.escalation_row(actor, &input, &resolved, snapshot);
                    let message = in_tenant(&tx, table).await?.insert(table, row);
                    insert(&tx, "insert escalation", message).await?;
                }
                _ => {}
            }
            let table = &self.audit_table;
            let row = decision.audit_row(actor, &input, author, &resolved);
            let audit = in_tenant(&tx, table).await?.insert(table, row);
            insert(&tx, "insert moderation audit", audit).await?;
            commit(tx).await?;
            // As the callbacks above: a notifier may write through the pool.
            drop(client);
            Ok(self.host.decided(input, decision, author, resolved).await)
        }
    }
}
