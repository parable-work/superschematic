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
use std::time::SystemTime;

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
    civil::wire_millis(t)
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
        ActInput, ActResult, BestEffortErrorFn, ClockFn, ModerationNotifier, PermissionsOfFn,
        PostCommitEffects, QueueQuery, ReportInput, TargetConfig,
    };
    use crate::auth::Principal;
    use crate::memorystore::MemoryStore;
    use crate::ApiError;

    /// A column a service writes, its type on Postgres, and its text.
    pub(super) struct Cell(
        pub(super) &'static str,
        pub(super) &'static str,
        pub(super) Option<String>,
    );

    impl Cell {
        fn text(column: &'static str, value: &str) -> Self {
            Self(column, "text", Some(value.to_owned()))
        }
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

#[cfg(feature = "postgres")]
pub mod postgres;
#[cfg(any(feature = "sqlite", feature = "postgres"))]
mod sql;
#[cfg(feature = "sqlite")]
pub mod sqlite;
