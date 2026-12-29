//! A share link on a request (#1360): what its token opens, who then calls,
//! and the authenticator every generated server resolves it with.
//!
//! A token travels in the header `Share-Link` alone. It is never logged,
//! put in a URL or answered again once its link is made; the table keeps its
//! SHA-256, as the grants' table keeps theirs.

use std::sync::Arc;
use std::time::SystemTime;

use async_trait::async_trait;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use base64::Engine as _;
use http::request::Parts;
use http::{HeaderMap, Method, StatusCode};
use serde_json::{json, Value};

use super::{SHARE_LINK_HEADER, SHARE_LINK_TOKEN_PREFIX};
use crate::access::grant_token_hash;
use crate::auth::{Authenticator, Principal};
use crate::civil::parse_rfc3339;
use crate::error::ApiError;
use crate::orm::store::{in_tenant, Db, PgClient, Store};
use crate::orm::{Definition, Error, FindOptions, Values};
use crate::tenancy::{tenant_of, TenantContext};

/// The code of the 403 a link that opens nothing answers, whether it never
/// was, was revoked or has ended: the three answer the same, so an answer
/// tells nobody that a link once was.
pub const LINK_ENDED: &str = "link_ended";

/// The code of the 401 a link of level `edit` answers with nobody signed in:
/// it lets a person in who accepts it, and nobody else.
pub const SIGN_IN_REQUIRED: &str = "sign_in_required";

/// The 403 of a link that opens nothing.
pub(crate) fn link_ended() -> ApiError {
    ApiError::new(
        StatusCode::FORBIDDEN,
        LINK_ENDED,
        "This link has ended or was revoked",
    )
}

pub(super) fn sign_in_required() -> ApiError {
    ApiError::new(
        StatusCode::UNAUTHORIZED,
        SIGN_IN_REQUIRED,
        "Sign in to use this link",
    )
}

/// A new link's token: `link_` and 43 characters of base64url, 32 random
/// bytes.
pub(crate) fn new_token() -> Result<String, Error> {
    use aws_lc_rs::rand::SecureRandom as _;
    let mut random = [0u8; 32];
    aws_lc_rs::rand::SystemRandom::new()
        .fill(&mut random)
        .map_err(|_| Error::Database("a share link's token: no random bytes".to_owned()))?;
    Ok(format!(
        "{SHARE_LINK_TOKEN_PREFIX}{}",
        URL_SAFE_NO_PAD.encode(random)
    ))
}

/// Whether `token` has a link token's form. One that has not is no link's,
/// so nothing is read for it.
fn is_well_formed(token: &str) -> bool {
    token
        .strip_prefix(SHARE_LINK_TOKEN_PREFIX)
        .is_some_and(|rest| {
            rest.len() == 43
                && rest
                    .bytes()
                    .all(|byte| byte.is_ascii_alphanumeric() || byte == b'-' || byte == b'_')
        })
}

/// The token of a request's header: an error where the header is there and
/// holds none, or is there twice.
fn token_of(headers: &HeaderMap) -> Result<Option<&str>, ApiError> {
    let mut held = headers.get_all(SHARE_LINK_HEADER).iter();
    let Some(first) = held.next() else {
        return Ok(None);
    };
    if held.next().is_some() {
        return Err(link_ended());
    }
    first
        .to_str()
        .ok()
        .filter(|token| is_well_formed(token))
        .map(Some)
        .ok_or_else(link_ended)
}

/// What an open link lets in: its id, the row it opens and how far.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct OpenLink {
    pub id: String,
    pub target_type: String,
    pub target_id: String,
    pub level: String,
}

fn text(row: &Values, member: &str) -> Option<String> {
    row.get(member).and_then(Value::as_str).map(str::to_owned)
}

/// The link a row of the `@shareLinks` table is at `now`, and none for one
/// that was revoked, has ended or opens a row of a table that takes no link.
/// A time nothing reads counts as past.
fn open_link(definition: &Definition, row: &Values, now: SystemTime) -> Option<OpenLink> {
    let links = definition.share.as_ref()?.links.as_ref()?;
    if row.get("revokedAt").is_some_and(|at| !at.is_null()) {
        return None;
    }
    match row.get("endsAt") {
        None | Some(Value::Null) => {}
        Some(at) => {
            if !at
                .as_str()
                .and_then(parse_rfc3339)
                .is_some_and(|at| at > now)
            {
                return None;
            }
        }
    }
    let link = OpenLink {
        id: text(row, "id")?,
        target_type: text(row, "targetType")?,
        target_id: text(row, "targetId")?,
        level: text(row, "level")?,
    };
    links.targets.contains(&link.target_type).then_some(link)
}

/// The open link whose token is `token`, read on `db` in `tenant` where the
/// database keeps a tenant's rows: a link of another tenant is no link here.
pub(super) async fn find_open_link_on<C: PgClient>(
    db: Db<'_, C>,
    definition: &Definition,
    tenant: Option<&TenantContext>,
    token: &str,
    now: SystemTime,
) -> Result<Option<OpenLink>, Error> {
    let Some(links) = definition.share.as_ref().and_then(|s| s.links.as_ref()) else {
        return Ok(None);
    };
    if !is_well_formed(token) {
        return Ok(None);
    }
    let filter = Values::from_iter([(
        "tokenHash".to_owned(),
        json!({ "eq": grant_token_hash(token) }),
    )]);
    let found = db
        .repositories(definition)?
        .system_in(tenant)
        .table(&links.type_name)?
        .find_one(Some(&filter), &FindOptions::default())
        .await;
    match found {
        // A tenant's table and no tenant: whose link it is nobody can say.
        Err(Error::NoTenant(_)) => Ok(None),
        found => Ok(found?.and_then(|row| open_link(definition, &row, now))),
    }
}

/// [`find_open_link_on`] a connection of `store`.
async fn find_open_link(
    store: &Store,
    tenant: Option<&TenantContext>,
    token: &str,
    now: SystemTime,
) -> Result<Option<OpenLink>, Error> {
    if !is_well_formed(token) {
        return Ok(None);
    }
    let definition = store.definition()?;
    in_tenant!(store, tenant, |db, tenant| {
        find_open_link_on(db, definition, tenant, token, now).await
    })
}

/// The router's [`Authenticator`] for share links (#1360): a request that
/// carries one in its header is let in as far as the link says, and every
/// other request is `inner`'s to establish.
///
/// Who is signed in keeps their subject and permissions and gains the link,
/// which an audience may name. With nobody signed in the caller is the link
/// ([`Principal::share_link`]), which only routes that say so let in. A
/// credential that `inner` refuses stays refused: the link is no way around
/// it.
///
/// The link is read on every call, so one that ended or was revoked is
/// refused at the very next: 403 `link_ended`, to whoever is signed in too.
pub struct ShareLinkAuthenticator {
    stores: Vec<Store>,
    inner: Option<Arc<dyn Authenticator>>,
    now: Option<Arc<dyn Fn() -> SystemTime + Send + Sync>>,
}

impl ShareLinkAuthenticator {
    /// The links of the database `tables` reaches; refuses one with no
    /// `@shareLinks` table.
    pub fn new(tables: impl Into<Store>) -> Result<Self, Error> {
        let mut out = Self {
            stores: Vec::new(),
            inner: None,
            now: None,
        };
        out.stores.push(checked(tables.into())?);
        Ok(out)
    }

    /// The links of another database beside them, for a server whose APIs
    /// are of two: a token is looked for in each.
    pub fn and(mut self, tables: impl Into<Store>) -> Result<Self, Error> {
        self.stores.push(checked(tables.into())?);
        Ok(self)
    }

    /// The authenticator establishing who is signed in as `inner` does.
    #[must_use]
    pub fn with_inner(mut self, inner: Arc<dyn Authenticator>) -> Self {
        self.inner = Some(inner);
        self
    }

    /// The time a link is held to, the clock's unless set.
    #[must_use]
    pub fn with_clock(mut self, now: Arc<dyn Fn() -> SystemTime + Send + Sync>) -> Self {
        self.now = Some(now);
        self
    }

    async fn link(
        &self,
        token: &str,
        tenant: Option<&TenantContext>,
    ) -> Result<OpenLink, ApiError> {
        let now = self.now.as_ref().map_or_else(SystemTime::now, |now| now());
        for store in &self.stores {
            if let Some(link) = find_open_link(store, tenant, token, now).await? {
                return Ok(link);
            }
        }
        Err(link_ended())
    }
}

fn checked(store: Store) -> Result<Store, Error> {
    let share = store.definition()?.share.as_ref();
    if share.and_then(|share| share.links.as_ref()).is_none() {
        return Err(Error::Definition(
            "the ORM has no @shareLinks table (#1360)".to_owned(),
        ));
    }
    Ok(store)
}

/// Who calls with the open link `link`, where `inner` found `caller`.
fn caller_with(link: OpenLink, caller: Option<Principal>) -> Result<Principal, ApiError> {
    match (caller, link.level.as_str()) {
        // An `edit` link adds nothing until it is accepted, which writes who
        // accepted it into the row's list.
        (Some(mut caller), level) => {
            if level != "edit" {
                let links = caller.links.get_or_insert_with(Vec::new);
                if !links.contains(&link.id) {
                    links.push(link.id);
                }
            }
            Ok(caller)
        }
        (None, "read" | "comment") => Ok(Principal::share_link(link.id)),
        (None, _) => Err(sign_in_required()),
    }
}

#[async_trait]
impl Authenticator for ShareLinkAuthenticator {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        let link = match token_of(&request.headers)? {
            Some(token) => {
                let tenant = tenant_of(&request.extensions);
                Some(self.link(token, tenant.as_ref()).await?)
            }
            None => None,
        };
        let caller = match &self.inner {
            Some(inner) => inner.authenticate(request).await?,
            None => None,
        };
        // What an authenticator within says of links is not what this
        // request carries.
        let caller = caller.and_then(Principal::without_links);
        match link {
            Some(link) => caller_with(link, caller).map(Some),
            None => Ok(caller),
        }
    }

    fn permits(&self, held: &[String], required: &[String]) -> bool {
        match &self.inner {
            Some(inner) => inner.permits(held, required),
            None => crate::auth::has_any_permission(held, required),
        }
    }

    fn has_own_matcher(&self) -> bool {
        self.inner
            .as_ref()
            .is_some_and(|inner| inner.has_own_matcher())
    }

    async fn called(
        &self,
        principal: Option<&Principal>,
        operation: &str,
        method: &Method,
    ) -> Result<(), ApiError> {
        match &self.inner {
            Some(inner) => inner.called(principal, operation, method).await,
            None => Ok(()),
        }
    }
}
