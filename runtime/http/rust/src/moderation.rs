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
    if stored_forms(&[actor_id])
        .iter()
        .any(|form| form == target_principal_id)
    {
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

#[cfg_attr(not(feature = "sqlite"), allow(dead_code))]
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

/// One open report, as the queue reads it.
#[cfg_attr(not(feature = "sqlite"), allow(dead_code))]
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
#[cfg_attr(not(feature = "sqlite"), allow(dead_code))]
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

#[cfg(feature = "sqlite")]
pub mod sqlite {
    //! SQLite moderation service and restriction reader (#931).

    use std::collections::{BTreeMap, BTreeSet};
    use std::sync::{Arc, Mutex, MutexGuard};
    use std::time::{Duration, SystemTime};

    use async_trait::async_trait;
    use rusqlite::{
        params_from_iter, types::Value as SqlValue, Connection, OptionalExtension, ToSql,
        TransactionBehavior,
    };
    use serde_json::{Map, Value};

    use super::{
        check_restriction_hierarchy, duplicate_report, emit_post_commit_effects, extract_author_id,
        format_rfc3339, has_permission, queue_page, quote_ident, stored_forms,
        validate_action_input, ActInput, ActResult, ActiveRestriction, BestEffortErrorFn, ClockFn,
        ModerationNotifier, OpenReport, PermissionsOfFn, QueueItem, QueueQuery, QueueReport,
        ReadTargetFn, ReportInput, ReportReceipt, RestrictionKind, RestrictionReader, TargetConfig,
    };
    use crate::auth::Principal;
    use crate::memorystore::MemoryStore;
    use crate::orm::sqlite::Tables;
    use crate::orm::Error;
    use crate::page::Page;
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
        /// Reads the row a report names as its caller sees it, none for one
        /// they may not see ([`read_as_caller`]). For none the row is read
        /// from its table, whoever sees it. A row it answers without its
        /// author has the stored row's.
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
        targets: BTreeMap<String, TargetConfig>,
        read_target: Option<ReadTargetFn>,
        permissions_of: Option<PermissionsOfFn>,
        memory_store: Option<Arc<dyn MemoryStore>>,
        notifier: Option<Arc<dyn ModerationNotifier>>,
        clock: ClockFn,
        on_best_effort_err: Option<BestEffortErrorFn>,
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
        bind.extend(tenant.0.clone());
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
            .query_row(&*tenant.params(&[&key]), |row| {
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
            let tenant = InTenant::of(&conn, &target.sql_table, current_tenant().as_ref())?;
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

        /// How many restrictions `author` has ever had, in either form of a
        /// UUID, in `scope_id` or in all.
        fn count_restrictions(&self, author: &str, scope_id: &str) -> Result<i64, ApiError> {
            let conn = self.locked()?;
            let table = &self.restrictions_table;
            let tenant = InTenant::of(&conn, table, current_tenant().as_ref())?;
            let mut bind = stored_forms(&[author]);
            let sql = format!(
                "SELECT COUNT(*) FROM {} WHERE principal_id IN ({}) AND (scope_id = '' OR scope_id = ?){}",
                quote_ident(table),
                vec!["?"; bind.len()].join(", "),
                tenant.condition(bind.len() + 1)
            );
            bind.push(scope_id.to_owned());
            bind.extend(tenant.0);
            conn.query_row(&sql, params_from_iter(bind), |row| row.get(0))
                .map_err(failed("count moderation restrictions"))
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
                    "target_author_id",
                    "reporter_id",
                    "reason",
                    "note",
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
                    author,
                    actor.subject,
                    input.reason,
                    input.note,
                    now_iso,
                    "open"
                ]),
            ) {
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
            let target_type = query.target_type.as_deref().filter(|name| !name.is_empty());
            let asked = target_type.and_then(|name| self.targets.get(name));
            let holds =
                |t: &TargetConfig| has_permission(&actor.permissions, &t.moderator_permission);
            let allowed = match asked {
                Some(target) => holds(target),
                None => self.targets.values().all(holds),
            };
            if !allowed {
                return Err(ApiError::forbidden("Insufficient moderation permission"));
            }
            let rows = {
                let conn = self.locked()?;
                let tenant = InTenant::of(&conn, &self.reports_table, current_tenant().as_ref())?;
                let mut bind = vec![query.scope_id.clone()];
                let mut of_type = "";
                if let Some(name) = target_type {
                    of_type = " AND target_type = ?2";
                    bind.push(name.to_owned());
                }
                let in_tenant = tenant.condition(bind.len());
                bind.extend(tenant.0);
                let sql = format!(
                    "SELECT target_type, target_id, target_author_id, id, reporter_id, reason, note, created_at \
                     FROM {} WHERE status = 'open' AND scope_id = ?1{of_type}{in_tenant} \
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
            let (reader, now) = (self.reader(), (self.clock)());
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
            let target = self.targets.get(&input.target_type).ok_or_else(|| {
                ApiError::not_found(format!("Unknown moderation target {:?}", input.target_type))
            })?;
            validate_action_input(actor, target, &input)?;

            // A moderator acts on a row whether or not they see it.
            let target_row = self.read_row(target, &input.target_id)?;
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
                _ => "resolved",
            };

            let (resolved_ids, reporters) = {
                let mut conn = self
                    .connection
                    .lock()
                    .map_err(|_| ApiError::internal("moderation sqlite lock poisoned"))?;
                let tx = conn
                    // It reads before it writes, and would meet SQLITE_BUSY
                    // where another connection wrote in between.
                    .transaction_with_behavior(TransactionBehavior::Immediate)
                    .map_err(|e| ApiError::internal(format!("begin moderation tx: {e}")))?;
                let current = current_tenant();
                let in_tenant = |table: &str| InTenant::of(&tx, table, current.as_ref());
                let reports_tenant = in_tenant(&self.reports_table)?;

                // Collect open reports on this target.
                let mut resolved_ids = Vec::new();
                let mut reporters = BTreeSet::new();
                // A report holds the target's id as its reporter gave it, and
                // a decision names a report in either form of its id.
                let named = stored_forms(&input.report_ids);
                {
                    let mut bind = vec![input.scope_id.clone(), input.target_type.clone()];
                    let targets = stored_forms(&[&input.target_id]);
                    let rep_sql = format!(
                        "SELECT id, reporter_id FROM {} WHERE scope_id = ? AND target_type = ? AND target_id IN ({}) AND status = 'open'{}",
                        quote_ident(&self.reports_table),
                        vec!["?"; targets.len()].join(", "),
                        reports_tenant.condition(2 + targets.len())
                    );
                    bind.extend(targets);
                    bind.extend(reports_tenant.0.clone());
                    let mut stmt = tx
                        .prepare(&rep_sql)
                        .map_err(|e| ApiError::internal(e.to_string()))?;
                    let mapped = stmt
                        .query_map(params_from_iter(bind), |row| {
                            Ok((row.get::<_, String>(0)?, row.get::<_, String>(1)?))
                        })
                        .map_err(|e| ApiError::internal(e.to_string()))?;
                    for row in mapped {
                        let (id, reporter_id) =
                            row.map_err(|e| ApiError::internal(e.to_string()))?;
                        if named.is_empty() || named.contains(&id) {
                            resolved_ids.push(id);
                            reporters.insert(reporter_id);
                        }
                    }
                }

                match input.action.as_str() {
                    "remove" => {
                        let tenant = in_tenant(&target.sql_table)?;
                        // None is a row that is gone, whose reports resolve.
                        let key = target_key(&tx, target, &input.target_id, &tenant)
                            .map_err(failed("read moderation target"))?;
                        let q = format!(
                            "UPDATE {} SET moderation_removed_at = ?1, moderation_tombstone_reason = ?2, moderation_removed_by = ?3 WHERE {} = ?4{}",
                            quote_ident(&target.sql_table),
                            quote_ident(target.key()),
                            tenant.condition(4)
                        );
                        tx.execute(
                            &q,
                            &*tenant.params(rusqlite::params![
                                now_iso,
                                input.sanitized_reason,
                                actor.subject,
                                key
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
                        let json = |value: Value| value.to_string();
                        // A message of the queue, a column per field: the
                        // queue's own columns take their defaults, so it is
                        // due at once.
                        let tenant = in_tenant(esc_table)?;
                        let q = tenant.insert(
                            esc_table,
                            &[
                                "id",
                                "report_ids",
                                "scope_id",
                                "target_type",
                                "target_id",
                                "target_snapshot",
                                "escalated_by",
                                "reason",
                                "internal_note",
                            ],
                        );
                        tx.execute(
                            &q,
                            &*tenant.params(rusqlite::params![
                                eid,
                                json(Value::from(resolved_ids.clone())),
                                input.scope_id,
                                input.target_type,
                                input.target_id,
                                json(Value::Object(target_row.clone().unwrap_or_default())),
                                actor.subject,
                                input.sanitized_reason,
                                input.internal_note
                            ]),
                        )
                        .map_err(failed("insert escalation"))?;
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
    //! Postgres moderation restriction reader (#931).

    use std::time::SystemTime;

    use async_trait::async_trait;
    use deadpool_postgres::{GenericClient, Pool};

    use super::{
        format_rfc3339, quote_ident, stored_forms, ActiveRestriction, RestrictionKind,
        RestrictionReader,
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
            let principals = stored_forms(subjects);
            let now_iso = format_rfc3339(now);
            let mut params: Vec<&(dyn tokio_postgres::types::ToSql + Sync)> =
                vec![&principals, &scope_id, &now_iso];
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
