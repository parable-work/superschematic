//! The permission gate, with the semantics of the Go runtime's session
//! package and the TypeScript runtime's `authorize`: no caller on a route
//! that needs one is 401 "Authentication required"; a caller whose
//! permissions cover none of the route's is 403 "Insufficient permissions".
//! Permissions are dotted paths. A granted permission covers a required one
//! when they are equal or the required one is nested under it (`reports`
//! covers `reports.export`; `report` does not). There is no root permission
//! that covers everything.
//!
//! How a caller is established is the service's business: the generated
//! `Implementations` takes an [`Authenticator`]. A project with its own
//! permission vocabulary (a root permission, roles resolved elsewhere)
//! overrides [`Authenticator::permits`].
//!
//! Every caller is one principal, of a kind (D156): a user, signed in by a
//! session or an API key; a party, a row of an app table that holds a
//! grant; an agent run; or a runtime provider calling as itself (D159). A
//! principal says whom it acts for, the grants it calls through and the
//! credential it called with, as the TypeScript runtime's `Principal` does.

use crate::ApiError;
use async_trait::async_trait;
use http::header::AUTHORIZATION;
use http::request::Parts;
use http::{HeaderMap, Method};
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};
use std::collections::BTreeMap;
use std::fmt;
use std::sync::Arc;

/// The caller an [`Authenticator`] established for a request.
#[derive(Clone, Default, PartialEq)]
pub struct Principal {
    /// Stable subject identifier: a user id, an API key's owner, a party's
    /// or an agent run's id. A calling service is the request's
    /// `ServiceCaller`, not a principal (D37).
    pub subject: String,
    pub permissions: Vec<String>,
    /// Verified claims for the implementation's own checks; never echoed.
    pub claims: Map<String, Value>,
    /// What the principal is (D156): a user unless an authenticator says
    /// otherwise, as every authenticator's was before D156.
    pub kind: PrincipalKind,
    /// Whom the principal acts for (D156): the user an agent run serves,
    /// the party it answers. An audience admits a row an agent run or whom
    /// it acts for may see, and the access log records both. `None` for a
    /// principal that acts for itself.
    pub acting_for: Option<ActingFor>,
    /// The grants a party or an agent run calls through (D156): each one's
    /// target and the relation paths its role reaches from it. A principal
    /// with grants reaches, of a table, only the rows one of them reaches.
    /// `None` for a user, who reaches rows through roles and row rules.
    pub grants: Option<Vec<GrantReach>>,
    /// The teams the principal belongs to (#735), directly or through
    /// another team, by their ids, which [`crate::access::TeamAuthenticator`]
    /// reads on every call: an audience that names one admits the
    /// principal. `None` for a principal in no team.
    pub teams: Option<Vec<String>>,
    /// The credential the call came with, for the access log (D114, D156):
    /// an API key's or a grant's id; `None` for a session.
    pub credential: Option<Credential>,
    /// How the authenticator verified the principal for this call (D200),
    /// which an Approvals requirement's proof reads. `None` proves nothing.
    pub assurance: Option<Assurance>,
    /// Whether the principal is a guest (#1360): somebody invited to single
    /// rows who is no full member, or an agent run that acts for one. What
    /// `everyone` may see on a table with public rows or share links, a
    /// guest may not. A runtime adds the flag and never takes it off.
    pub guest: bool,
    /// The share links the request resolved (#1360), by their ids: an
    /// audience that names one admits the principal.
    /// [`crate::share::ShareLinkAuthenticator`] sets it on every call, from
    /// the request's own header. Never take it from a client, or keep it in
    /// a session, a job or an agent run.
    pub links: Option<Vec<String>>,
}

/// How an authenticator verified a principal for one call (D200).
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Assurance {
    /// When the principal's session last signed in, in epoch milliseconds.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub signed_in_at: Option<i64>,
    /// Whether the call carried a passkey assertion with user verification,
    /// over a challenge bound to it.
    #[serde(default)]
    pub user_verified: bool,
}

impl Principal {
    pub fn new(
        subject: impl Into<String>,
        permissions: impl IntoIterator<Item = impl Into<String>>,
    ) -> Self {
        Self {
            subject: subject.into(),
            permissions: permissions.into_iter().map(Into::into).collect(),
            ..Self::default()
        }
    }

    /// The principal as one of `kind` (D156).
    #[must_use]
    pub fn of_kind(mut self, kind: PrincipalKind) -> Self {
        self.kind = kind;
        self
    }

    /// The principal acting for `acting_for` (D156).
    #[must_use]
    pub fn acting_for(mut self, acting_for: ActingFor) -> Self {
        self.acting_for = Some(acting_for);
        self
    }

    /// The principal calling through `grants` (D156).
    #[must_use]
    pub fn with_grants(mut self, grants: Vec<GrantReach>) -> Self {
        self.grants = Some(grants);
        self
    }

    /// The principal that called with `credential` (D114, D156).
    #[must_use]
    pub fn with_credential(mut self, credential: Credential) -> Self {
        self.credential = Some(credential);
        self
    }

    /// The principal as a guest (#1360). There is no way back: a runtime
    /// adds the flag and never takes it off.
    #[must_use]
    pub fn as_guest(mut self) -> Self {
        self.guest = true;
        self
    }

    /// Whoever carries the share link `id` and no credential (#1360): its
    /// subject is the link's id, so everyone who holds one link is one
    /// caller, with no permission, no team and no role.
    pub fn share_link(id: impl Into<String>) -> Self {
        let id = id.into();
        Self {
            links: Some(vec![id.clone()]),
            subject: id,
            kind: PrincipalKind::Link,
            ..Self::default()
        }
    }

    /// Whether the principal is a share link with nobody signed in (#1360).
    pub fn is_link(&self) -> bool {
        self.kind == PrincipalKind::Link
    }

    /// The principal without the links its request carried (#1360): what a
    /// session, a job, a task or an agent run may keep of it. None for a
    /// link alone, of which nothing may be kept.
    pub fn without_links(mut self) -> Option<Self> {
        if self.is_link() {
            return None;
        }
        self.links = None;
        Some(self)
    }

    /// Whether the principal claims an id that stands for every member
    /// ([`crate::share::MEMBERS_PRINCIPAL`], #1360), as its subject, a team,
    /// a link or whom it acts for: an authenticator that passes a claimed
    /// id on would otherwise make a member of anyone.
    pub fn claims_members(&self) -> bool {
        let reserved = crate::share::is_members_principal;
        reserved(&self.subject)
            || self
                .acting_for
                .as_ref()
                .is_some_and(|acting| reserved(&acting.subject))
            || self.teams.iter().flatten().any(|team| reserved(team))
            || self.links.iter().flatten().any(|link| reserved(link))
    }

    /// The principal, or the 401 of one that claims to be every member
    /// ([`Principal::claims_members`]).
    pub fn checked(self) -> Result<Self, ApiError> {
        if self.claims_members() {
            tracing::warn!("a caller named the reserved id of every member; refused");
            return Err(ApiError::unauthorized("Authentication required"));
        }
        Ok(self)
    }

    /// The principal as its authenticator verified it for the call (D200).
    #[must_use]
    pub fn with_assurance(mut self, assurance: Assurance) -> Self {
        self.assurance = Some(assurance);
        self
    }

    /// The Agent whose run the principal is (D158, D200): an agent run's
    /// `agent` claim, which the agents' authenticator sets; `None` for any
    /// other principal.
    pub fn agent(&self) -> Option<&str> {
        if self.kind != PrincipalKind::Agent {
            return None;
        }
        self.claims
            .get("agent")
            .and_then(Value::as_str)
            .filter(|agent| !agent.is_empty())
    }
}

// Debug leaves the claims' values out, so a logged context does not carry
// a token's contents.
impl fmt::Debug for Principal {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Principal")
            .field("subject", &self.subject)
            .field("permissions", &self.permissions)
            .field("claims", &self.claims.keys().collect::<Vec<_>>())
            .field("kind", &self.kind)
            .field("acting_for", &self.acting_for)
            .field("grants", &self.grants)
            .field("teams", &self.teams)
            .field("credential", &self.credential)
            .field("guest", &self.guest)
            .field("links", &self.links)
            .finish()
    }
}

/// The kinds of principal (D156): a user, a party, an agent run, or a
/// runtime provider (D159), which acts as itself with the narrow role its
/// package declares. Their wire names are the TypeScript runtime's.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum PrincipalKind {
    /// A user, signed in by a session or an API key.
    #[default]
    User,
    /// A row of an app table that holds a grant.
    Party,
    /// An agent run.
    Agent,
    /// A runtime provider calling as itself (D159).
    Extension,
    /// A share link with nobody signed in (#1360): it reads what its link
    /// opens, and may comment where the link says so.
    Link,
}

impl PrincipalKind {
    /// The kind's wire name: `user`, `party`, `agent`, `extension` or
    /// `link`.
    pub fn as_str(self) -> &'static str {
        match self {
            PrincipalKind::User => "user",
            PrincipalKind::Party => "party",
            PrincipalKind::Agent => "agent",
            PrincipalKind::Extension => "extension",
            PrincipalKind::Link => "link",
        }
    }
}

impl fmt::Display for PrincipalKind {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

/// Whom a principal acts for (D156): its kind and its subject. The
/// engine's principal names the subject alone (D77), and passes as this
/// one, so an absent kind reads as user, as the principal's own does.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ActingFor {
    /// What it is, a user unless set.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub kind: Option<PrincipalKind>,
    /// Its subject.
    pub subject: String,
}

impl ActingFor {
    /// The user whose id is `subject`.
    pub fn user(subject: impl Into<String>) -> Self {
        Self {
            kind: Some(PrincipalKind::User),
            subject: subject.into(),
        }
    }
}

/// What one grant reaches (D156): its target row, by its table's type and
/// its key, and the relation paths its role reaches other rows by, by
/// table: `{"Request": ["unit.contract"]}` reaches a request whose unit's
/// contract is the target. The target's own table reaches the target, and
/// a path `*` every row of its table.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct GrantReach {
    /// The grant's id.
    pub id: String,
    /// The target's table type.
    pub target_type: String,
    /// The target's key, in its wire form.
    pub target_id: String,
    /// The paths the grant's role reaches rows by, by table type.
    #[serde(default)]
    pub reaches: BTreeMap<String, Vec<String>>,
}

/// The credential a call came with (D114, D156), which the access log
/// records: an API key's id or a grant's.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct Credential {
    /// What it is.
    pub kind: CredentialKind,
    /// Its id.
    pub id: String,
}

/// What a credential is (D156, #695).
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum CredentialKind {
    /// An API key (D114).
    ApiKey,
    /// A grant's token (D156).
    Grant,
    /// An OAuth 2.1 access token (#695).
    #[serde(rename = "oauth")]
    OAuth,
}

/// Establishes the caller of a request to a route that needs one: a route
/// declared `@auth`, `@requirePermission` or `@requireOwnership`, or in an
/// `Authenticated` operation set. The router calls it after the webhook
/// verifier, the rate limit and the body limit, and before the timeout and
/// the handler; it sees the request's head, not its body.
#[async_trait]
pub trait Authenticator: Send + Sync + 'static {
    /// The caller, or `Ok(None)` when the request carries none (401). An
    /// `Err` answers with that error, for a failure that is not the caller's
    /// (an identity service that is down, say).
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError>;

    /// Whether the caller's permissions satisfy a route's
    /// `@requirePermission` list (403 otherwise). The router calls it only
    /// for a route that lists permissions. The default is
    /// [`has_any_permission`]: dotted-path coverage, no root permission.
    fn permits(&self, held: &[String], required: &[String]) -> bool {
        has_any_permission(held, required)
    }

    /// Whether [`Authenticator::permits`] is a rule of the project's own
    /// rather than the default [`has_any_permission`]. A generated server's
    /// behavior operations then hand the behaviors' core the permissions
    /// their API names that `permits` grants the caller, which the core
    /// holds the caller to by name, so it admits what the routes would and
    /// no more (D103, [`matched_permissions`]). An authenticator that
    /// overrides `permits` says so here; one that wraps another answers
    /// what the one whose `permits` it answers with does. The default is
    /// `false`: the core checks the caller's own permissions by its dotted
    /// rule.
    fn has_own_matcher(&self) -> bool {
        false
    }

    /// Told of each call of the operation `operation` once its caller is
    /// established, and before its permissions are checked, so a refused
    /// call is told too (D156): what records a call in the access log
    /// (`access::Logged`). The router tells it on a route that needs a
    /// caller whose controls name the operation; `principal` is `None` for
    /// a request that carries none. An `Err` answers the request with it.
    /// The default does nothing.
    async fn called(
        &self,
        principal: Option<&Principal>,
        operation: &str,
        method: &Method,
    ) -> Result<(), ApiError> {
        let _ = (principal, operation, method);
        Ok(())
    }
}

/// A shared authenticator is the one it shares, so a wrapper of one
/// (`access::Logged`, say) takes an `Arc<dyn Authenticator>` as it takes
/// any other: the generated server wraps the implementation's this way
/// (#610).
#[async_trait]
impl<A: Authenticator + ?Sized> Authenticator for Arc<A> {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        (**self).authenticate(request).await
    }

    fn permits(&self, held: &[String], required: &[String]) -> bool {
        (**self).permits(held, required)
    }

    fn has_own_matcher(&self) -> bool {
        (**self).has_own_matcher()
    }

    async fn called(
        &self,
        principal: Option<&Principal>,
        operation: &str,
        method: &Method,
    ) -> Result<(), ApiError> {
        (**self).called(principal, operation, method).await
    }
}

/// Whether a granted permission covers a required one: equal, or the
/// required one nested under it.
pub fn covers(granted: &str, required: &str) -> bool {
    granted == required
        || required
            .strip_prefix(granted)
            .is_some_and(|rest| rest.starts_with('.'))
}

/// True when `required` is empty or any held permission covers any
/// required one.
pub fn has_any_permission(held: &[String], required: &[String]) -> bool {
    required.is_empty()
        || required
            .iter()
            .any(|need| held.iter().any(|have| covers(have, need)))
}

/// Each of `catalog` that `authenticator.permits` grants a caller holding
/// `held`, once and in the catalog's order: the permissions a generated
/// server hands the behaviors' core for a caller under an authenticator
/// with a matcher of its own ([`Authenticator::has_own_matcher`]), which
/// the core holds the caller to by name (D103). A permission the catalog
/// does not name is one the matcher was not asked about, and the caller
/// does not hold it.
pub fn matched_permissions(
    authenticator: &dyn Authenticator,
    held: &[String],
    catalog: &[&str],
) -> Vec<String> {
    let mut matched: Vec<String> = Vec::new();
    for permission in catalog {
        if permission.is_empty() || matched.iter().any(|m| m == permission) {
            continue;
        }
        if authenticator.permits(held, &[(*permission).to_owned()]) {
            matched.push((*permission).to_owned());
        }
    }
    matched
}

/// The permission gate for a caller already established: the rule the
/// router applies to a request's caller (`RouteControls::authorize`), and
/// an in-process caller to its own (`OperationInfo::admit`). No caller is
/// 401 "Authentication required", and so is a share link with nobody signed
/// in (#1360), which only an operation open to links admits
/// ([`admit_open_to_links`]); a caller whose permissions
/// `authenticator.permits` finds do not satisfy a non-empty `required` is
/// 403 "Insufficient permissions".
pub fn admit(
    authenticator: &dyn Authenticator,
    principal: Option<Principal>,
    required: &[String],
) -> Result<Principal, ApiError> {
    admit_open_to_links(
        authenticator,
        principal.filter(|principal| !principal.is_link()),
        required,
    )
}

/// [`admit`] of an operation the build found open to share links (#1360): a
/// link with nobody signed in passes too. It holds no permission, so an
/// operation that needs one refuses it 401, as a caller of no credential.
pub fn admit_open_to_links(
    authenticator: &dyn Authenticator,
    principal: Option<Principal>,
    required: &[String],
) -> Result<Principal, ApiError> {
    let principal = principal
        .filter(|principal| required.is_empty() || !principal.is_link())
        .ok_or_else(|| ApiError::unauthorized("Authentication required"))?
        .checked()?;
    if !required.is_empty() && !authenticator.permits(&principal.permissions, required) {
        return Err(ApiError::forbidden("Insufficient permissions"));
    }
    Ok(principal)
}

/// The token of an `Authorization: Bearer <token>` header, for an
/// authenticator that reads one; `None` without the header or another scheme.
pub fn bearer_token(headers: &HeaderMap) -> Option<&str> {
    parse_bearer(headers.get(AUTHORIZATION)?.to_str().ok()?)
}

/// The token of a `Bearer <token>` header value.
pub(crate) fn parse_bearer(value: &str) -> Option<&str> {
    let (scheme, token) = value.split_once(' ')?;
    let token = token.trim();
    (scheme.eq_ignore_ascii_case("bearer") && !token.is_empty()).then_some(token)
}

/// Static `@autonomy` metadata attached to a generated route (D158, #622):
/// the operation name (`<namespace>.<name>`), HTTP method, optional class
/// (`read`, `internalWrite`, `messageParty`, `moneyMovement`), and optional
/// mode (`auto`, `tell`, `ask`).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct RouteAutonomy {
    pub operation: &'static str,
    pub method: &'static str,
    pub class: Option<&'static str>,
    pub mode: Option<&'static str>,
}

/// The caller an in-process call runs as, which a durable MCP task's run
/// puts on the request it makes to its tool's route (#1106): the route's
/// auth step takes it in place of authenticating the request, then tells
/// the authenticator of the call and checks the route's permissions
/// against it, as for any caller. It holds no more than the task's caller
/// held when it made the task. Only code in the process puts a request
/// extension on a request, and the MCP endpoint drops one an incoming
/// request carries.
#[derive(Clone, PartialEq)]
pub struct TaskPrincipal(pub Principal);

impl fmt::Debug for TaskPrincipal {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_tuple("TaskPrincipal")
            .field(&self.0.subject)
            .finish()
    }
}

/// The caller `parts` carries: its [`TaskPrincipal`] when an in-process
/// call put one on it, else the one `authenticator` establishes.
pub(crate) async fn caller_of_request(
    authenticator: &dyn Authenticator,
    parts: &Parts,
) -> Result<Option<Principal>, ApiError> {
    if let Some(TaskPrincipal(principal)) = parts.extensions.get::<TaskPrincipal>() {
        return principal.clone().checked().map(Some);
    }
    authenticator
        .authenticate(parts)
        .await?
        .map(Principal::checked)
        .transpose()
}

/// The caller of a request to a route that no share link alone reaches
/// (#1360), for a router that is not a generated one and answers its own
/// 401: none for a link with nobody signed in, as for no credential.
pub async fn person_of_request(
    authenticator: &dyn Authenticator,
    parts: &Parts,
) -> Result<Option<Principal>, ApiError> {
    Ok(caller_of_request(authenticator, parts)
        .await?
        .filter(|principal| !principal.is_link()))
}

/// The caller of a request to a public route (#1360): none, as ever, unless
/// the request carries a share link, which is resolved there as on any other
/// route, so that it may open its row, and refuses the request when it has
/// ended.
pub async fn caller_of_public_request(
    authenticator: &dyn Authenticator,
    parts: &Parts,
) -> Result<Option<Principal>, ApiError> {
    if !crate::share::carries_share_link(&parts.headers) {
        return Ok(None);
    }
    caller_of_request(authenticator, parts).await
}

/// Request extension marker inserted by the MCP endpoint when its `CallGate`
/// has already gated a tool call, so the underlying route handler does not
/// gate the same agent run call a second time (#622).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct McpGated;

/// What holds a direct HTTP route call to an agent run's autonomy policy
/// before the route's implementation runs (D158, D183, #622): a problem
/// document refuses the call (428 `approval_required` or 403 `approval_denied`);
/// `None` lets it run.
#[async_trait]
pub trait RouteGate: Send + Sync {
    async fn check(
        &self,
        principal: Option<&Principal>,
        route: RouteAutonomy,
        arguments: &Map<String, Value>,
    ) -> Result<Option<Value>, crate::BoxError>;
}

/// Assembles the parameter map bound to an approval from a route's decoded
/// path parameters, query parameters, and JSON body.
pub fn route_gate_args(
    path_params: &std::collections::HashMap<String, String>,
    query: &crate::QueryValues,
    body: Option<&Value>,
) -> Map<String, Value> {
    let mut args = Map::new();
    for (name, value) in query.last_values() {
        args.insert(name, Value::String(value));
    }
    if let Some(body) = body {
        match body {
            Value::Object(obj) => {
                for (k, v) in obj {
                    args.insert(k.clone(), v.clone());
                }
            }
            Value::Null => {}
            other => {
                args.insert("body".to_owned(), other.clone());
            }
        }
    }
    for (name, value) in path_params {
        args.insert(name.clone(), Value::String(value.clone()));
    }
    args
}

/// Runs `gate` on a direct route invocation unless `mcp_gated` is true,
/// returning a whole `http::Response<Bytes>` problem response when the gate
/// refuses or fails.
#[allow(clippy::too_many_arguments)]
pub async fn check_route_gate_bytes(
    gate: Option<&Arc<dyn RouteGate>>,
    mcp_gated: bool,
    principal: Option<&Principal>,
    route: RouteAutonomy,
    path_params: &std::collections::HashMap<String, String>,
    query: &crate::QueryValues,
    body: Option<&Value>,
    request_id: Option<&str>,
) -> Option<http::Response<bytes::Bytes>> {
    if mcp_gated {
        return None;
    }
    let gate = gate?;
    let principal = principal?;
    if principal.kind != PrincipalKind::Agent || !principal.claims.contains_key("run") {
        return None;
    }
    let args = route_gate_args(path_params, query, body);
    match gate.check(Some(principal), route, &args).await {
        Ok(None) => None,
        Ok(Some(problem)) => Some(crate::response::problem_bytes_response(problem, request_id)),
        Err(err) => Some(crate::response::error_bytes_response(ApiError::internal(
            format!("route gate failed: {err}"),
        ))),
    }
}

/// Runs `gate` on a direct route invocation unless `mcp_gated` is true,
/// returning a problem response when the gate refuses or fails.
#[cfg(feature = "server")]
#[allow(clippy::too_many_arguments)]
pub async fn check_route_gate(
    gate: Option<&Arc<dyn RouteGate>>,
    mcp_gated: bool,
    principal: Option<&Principal>,
    route: RouteAutonomy,
    path_params: &std::collections::HashMap<String, String>,
    query: &crate::QueryValues,
    body: Option<&Value>,
    request_id: Option<&str>,
) -> Option<axum::response::Response> {
    check_route_gate_bytes(
        gate,
        mcp_gated,
        principal,
        route,
        path_params,
        query,
        body,
        request_id,
    )
    .await
    .map(|response| response.map(axum::body::Body::from))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn strings(values: &[&str]) -> Vec<String> {
        values.iter().map(ToString::to_string).collect()
    }

    /// An authenticator whose `permits` is the project's own: root holds
    /// every permission, and every other permission holds itself alone.
    struct RootWins;

    #[async_trait]
    impl Authenticator for RootWins {
        async fn authenticate(&self, _: &Parts) -> Result<Option<Principal>, ApiError> {
            Ok(None)
        }

        fn permits(&self, held: &[String], required: &[String]) -> bool {
            held.iter().any(|h| h == "root") || required.iter().any(|r| held.contains(r))
        }

        fn has_own_matcher(&self) -> bool {
            true
        }
    }

    /// An authenticator with the default rule.
    struct Dotted;

    #[async_trait]
    impl Authenticator for Dotted {
        async fn authenticate(&self, _: &Parts) -> Result<Option<Principal>, ApiError> {
            Ok(None)
        }
    }

    #[test]
    fn matched_permissions_are_the_catalogs_that_the_matcher_grants_by_name() {
        let catalog = ["orders.ship", "orders.cancel", "orders.ship", ""];
        let own: Arc<dyn Authenticator> = Arc::new(RootWins);
        assert!(own.has_own_matcher(), "an Arc answers what it holds");
        assert_eq!(
            matched_permissions(own.as_ref(), &strings(&["root"]), &catalog),
            strings(&["orders.ship", "orders.cancel"])
        );
        // orders covers orders.ship by the dotted rule, not by this one.
        assert!(matched_permissions(own.as_ref(), &strings(&["orders"]), &catalog).is_empty());
        assert_eq!(
            matched_permissions(own.as_ref(), &strings(&["orders.cancel"]), &catalog),
            strings(&["orders.cancel"])
        );
        let dotted: Arc<dyn Authenticator> = Arc::new(Dotted);
        assert!(!dotted.has_own_matcher());
        assert_eq!(
            matched_permissions(dotted.as_ref(), &strings(&["orders"]), &catalog),
            strings(&["orders.ship", "orders.cancel"])
        );
    }

    #[test]
    fn a_permission_covers_itself_and_what_is_nested_under_it() {
        assert!(covers("reports", "reports"));
        assert!(covers("reports", "reports.export"));
        assert!(!covers("report", "reports.export"));
        assert!(!covers("reports.export", "reports"));
        assert!(!covers("", "reports"));
    }

    #[test]
    fn any_held_permission_covering_any_required_one_permits() {
        assert!(has_any_permission(&[], &[]));
        assert!(has_any_permission(
            &strings(&["orders"]),
            &strings(&["orders.read"])
        ));
        assert!(has_any_permission(
            &strings(&["a", "orders.write"]),
            &strings(&["orders.read", "orders.write"])
        ));
        assert!(!has_any_permission(
            &strings(&["orders.read"]),
            &strings(&["orders.write"])
        ));
        assert!(!has_any_permission(&[], &strings(&["orders.read"])));
    }

    #[test]
    fn a_bearer_token_is_read_from_the_authorization_header() {
        let mut headers = HeaderMap::new();
        assert_eq!(bearer_token(&headers), None);
        headers.insert(AUTHORIZATION, "Bearer abc.def".parse().unwrap());
        assert_eq!(bearer_token(&headers), Some("abc.def"));
        headers.insert(AUTHORIZATION, "bearer xyz".parse().unwrap());
        assert_eq!(bearer_token(&headers), Some("xyz"));
        headers.insert(AUTHORIZATION, "Basic dXNlcjpwdw==".parse().unwrap());
        assert_eq!(bearer_token(&headers), None);
        headers.insert(AUTHORIZATION, "Bearer ".parse().unwrap());
        assert_eq!(bearer_token(&headers), None);
    }

    #[test]
    fn debug_leaves_out_the_claims_values() {
        let mut principal = Principal::new("user-1", ["orders.read"]);
        principal
            .claims
            .insert("token".to_string(), Value::String("secret".to_string()));
        let printed = format!("{principal:?}");
        assert!(
            printed.contains("user-1") && printed.contains("token"),
            "{printed}"
        );
        assert!(!printed.contains("secret"), "{printed}");
    }
}
