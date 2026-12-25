//! Users an OIDC issuer signs in (#1323). The project's auth provider
//! verifies the request's credential and says who the token is about
//! ([`ExternalSignIn`], [`ExternalCaller`]); [`ExternalUsers`] finds their
//! row in the `User` table by the issuer and the subject, creates it at
//! their first sign-in, and keeps its login and name as the token has them.
//! When the issuer's directory keeps the users
//! ([`ExternalSignIn::directory`]), it alone creates them and writes their
//! login and name, and a caller with no row is refused. The caller's permissions are the token's. The row decides who they are,
//! and whether they may call at all: it is read on every request, so a user
//! an administrator disables is refused at the next one, whatever their
//! token or cookie says.

use std::collections::HashMap;
use std::fmt;
use std::sync::{Arc, Mutex, PoisonError};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use async_trait::async_trait;
use http::HeaderMap;
use serde_json::{Map, Value};

use crate::ApiError;

use super::directory::DirectorySettings;
use super::errors::{forbidden, pending_approval, store_failure, DISABLED_MESSAGE};
use super::service::Clock;
use super::store::{
    login_address, ExternalSubject, ExternalUserRecord, LoginIdentityTrust, NewUser, NewUserGrants,
    Store, StoreError, User,
};
use super::token::Transport;

/// The caller a verified external token is about.
#[derive(Clone, Debug, PartialEq)]
pub struct ExternalCaller {
    /// Who the issuer says the caller is.
    pub external: ExternalSubject,
    /// The token's `email` claim.
    pub email: Option<String>,
    /// Whether the token says the issuer verified that address: its
    /// `email_verified` claim is the boolean `true`.
    pub email_verified: bool,
    /// What the token calls the person.
    pub name: Option<String>,
    /// When the token was issued, in seconds after the Unix epoch.
    pub issued_at: Option<i64>,
    /// The permissions the token carries, which are the principal's.
    pub permissions: Vec<String>,
    /// The token's claims, as the principal's claims have them.
    pub claims: Map<String, Value>,
    /// The issuer's grant the token is of, which the access log records.
    pub grant: Option<String>,
    /// The token is a client's own, not a person's: no user stands for it.
    pub client: bool,
    /// [`Transport::Bearer`] for a token in the `Authorization` header,
    /// [`Transport::Cookie`] for one in a session cookie.
    pub transport: Transport,
}

/// What an identity service whose users sign in with an external issuer
/// authenticates with ([`super::Service::with_external_sign_in`]).
/// `oidc::OidcSignIn` is one.
#[async_trait]
pub trait ExternalSignIn: Send + Sync + 'static {
    /// Whether a first sign-in whose email address is a user's login
    /// already signs in as that user, when the issuer verified the address.
    fn link_by_email(&self) -> bool;
    /// The issuer's directory, when it creates the users: a sign-in then
    /// finds a row or is refused, and `link_by_email` is the directory's to
    /// act on. `None` when a first sign-in creates its user.
    fn directory(&self) -> Option<&DirectorySettings> {
        None
    }
    /// The caller a request's headers carry a credential of, `None` for a
    /// request with none. A credential that does not verify is 401.
    async fn authenticate(&self, headers: &HeaderMap) -> Result<Option<ExternalCaller>, ApiError>;
}

/// The user an [`ExternalCaller`] is.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ExternalUser {
    pub id: String,
    pub login: String,
    pub name: String,
    /// The user's login, when it is the address the token's issuer says it
    /// verified (#1360): what an invitation may be claimed by.
    pub verified_login: Option<String>,
    /// Whether this is their first request, or their first since
    /// [`EXTERNAL_TOUCH_INTERVAL_SECONDS`]: the sign-in of a session the
    /// issuer keeps.
    pub signing_in: bool,
}

/// How often a subject's `lastSeenAt` is written, and how often claims the
/// store refused (an address that is another user's login, a name out of
/// bounds) are tried again.
pub const EXTERNAL_TOUCH_INTERVAL_SECONDS: u64 = 300;

const TOUCH_INTERVAL: Duration = Duration::from_secs(EXTERNAL_TOUCH_INTERVAL_SECONDS);

const FIRST_SIGN_IN_WITHOUT_EMAIL: &str =
    "A first sign-in needs an email address, and the token has no email claim";
const FIRST_SIGN_IN_BAD_EMAIL: &str =
    "A first sign-in needs an email address, and this project does not accept the token's email claim as a login";
const EMAIL_TAKEN: &str =
    "A user has the token's email address as their login already, and this sign-in is not linked to them";
const CLIENT_TOKEN: &str = "The token is a client's own, and only a person signs in as a user";
const NOT_IN_DIRECTORY: &str = "The issuer's directory has not added the user here";

/// The address and the name a token would change its user's to.
type Changes = (Option<String>, Option<String>);

/// What a subject's newest token said, and when the store refused it.
#[derive(Clone)]
struct SeenClaims {
    issued_at: i64,
    refused: Option<Changes>,
    at: SystemTime,
}

/// The subjects whose newest claims are kept in memory: the newest, and the
/// ones before them, so that memory is bounded and no subject falls out
/// before as many others came. One that does costs a write that was already
/// refused, at most.
#[derive(Default)]
struct Seen {
    newest: HashMap<ExternalSubject, SeenClaims>,
    before: HashMap<ExternalSubject, SeenClaims>,
}

const SEEN_LIMIT: usize = 5_000;

impl Seen {
    fn get(&self, external: &ExternalSubject) -> Option<&SeenClaims> {
        self.newest
            .get(external)
            .or_else(|| self.before.get(external))
    }

    fn insert(&mut self, external: ExternalSubject, claims: SeenClaims) {
        if self.newest.len() >= SEEN_LIMIT && !self.newest.contains_key(&external) {
            self.before = std::mem::take(&mut self.newest);
        }
        self.newest.insert(external, claims);
    }
}

fn held(user: User) -> ExternalUser {
    ExternalUser {
        id: user.id,
        login: user.login,
        name: user.name,
        verified_login: None,
        signing_in: false,
    }
}

/// Finds, creates and updates the users an external issuer signs in.
pub struct ExternalUsers {
    store: Arc<dyn Store>,
    link_by_email: bool,
    /// Whether the issuer's directory creates the users and writes their
    /// login and name, and no sign-in does.
    directory: bool,
    identity_trust: LoginIdentityTrust,
    clock: Clock,
    seen: Mutex<Seen>,
}

impl fmt::Debug for ExternalUsers {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("ExternalUsers")
            .field("link_by_email", &self.link_by_email)
            .finish_non_exhaustive()
    }
}

impl ExternalUsers {
    pub(crate) fn new(
        store: Arc<dyn Store>,
        sign_in: &dyn ExternalSignIn,
        identity_trust: LoginIdentityTrust,
        clock: Clock,
    ) -> ExternalUsers {
        ExternalUsers {
            store,
            link_by_email: sign_in.link_by_email(),
            directory: sign_in.directory().is_some(),
            identity_trust,
            clock,
            seen: Mutex::new(Seen::default()),
        }
    }

    /// The user `caller` is. Their first sign-in creates the row, with the
    /// token's email address as the login; a later one writes a changed
    /// address or name, and keeps the old address when the new one is
    /// another user's login. A first sign-in without an address, one whose
    /// address is the login of a user it may not be linked to, a client's
    /// own token, and a user who is disabled or waits for approval are 403.
    /// Under a directory, so is any caller with no row, and the row stays as
    /// the directory wrote it.
    pub async fn resolve(&self, caller: &ExternalCaller) -> Result<ExternalUser, ApiError> {
        if caller.client {
            return Err(forbidden(CLIENT_TOKEN));
        }
        let now = (self.clock)();
        let (record, signed_up) = match self.find(&caller.external).await? {
            Some(record) => (record, false),
            None => (self.sign_up(caller, now).await?, true),
        };
        let user = record.user;
        if user.disabled {
            return Err(forbidden(DISABLED_MESSAGE));
        }
        if user.pending {
            return Err(pending_approval());
        }
        let stale = record.last_seen_at.is_none_or(|seen| {
            now.duration_since(seen)
                .is_ok_and(|since| since >= TOUCH_INTERVAL)
        });
        if stale {
            let stale_before = now.checked_sub(TOUCH_INTERVAL).unwrap_or(UNIX_EPOCH);
            self.store
                .touch_external_identity(&caller.external, now, stale_before)
                .await
                .map_err(store_failure)?;
        }
        let mut held = if self.directory {
            held(user)
        } else {
            self.update(user, caller, now).await?
        };
        held.signing_in = stale || signed_up;
        held.verified_login = caller
            .email
            .as_deref()
            .filter(|_| caller.email_verified)
            .and_then(login_address)
            .filter(|address| login_address(&held.login).as_ref() == Some(address));
        Ok(held)
    }

    /// Whether the user a first sign-in creates is a guest (#1360): one
    /// whose verified address an invitation waits for, where the `User`
    /// trait marks guests. With tenants, the membership the claim writes
    /// says so.
    async fn invited(&self, caller: &ExternalCaller, now: SystemTime) -> Result<bool, StoreError> {
        let Some(email) = caller.email.as_deref().filter(|_| caller.email_verified) else {
            return Ok(false);
        };
        if self.store.has_tenant_members() || !self.store.has_invitations() {
            return Ok(false);
        }
        let open = self.store.open_invitations(email, None, now).await?;
        Ok(!open.is_empty())
    }

    async fn find(
        &self,
        external: &ExternalSubject,
    ) -> Result<Option<ExternalUserRecord>, ApiError> {
        match self.store.find_external_user(external).await {
            Ok(record) => Ok(Some(record)),
            Err(StoreError::NotFound) => Ok(None),
            Err(err) => Err(store_failure(err)),
        }
    }

    /// The user of a subject no user has yet: a new one, or the one whose
    /// verified address it is.
    async fn sign_up(
        &self,
        caller: &ExternalCaller,
        now: SystemTime,
    ) -> Result<ExternalUserRecord, ApiError> {
        if self.directory {
            return Err(forbidden(NOT_IN_DIRECTORY));
        }
        let Some(email) = &caller.email else {
            return Err(forbidden(FIRST_SIGN_IN_WITHOUT_EMAIL));
        };
        let refusal = match self.create(email, caller, now).await {
            Ok(user) => {
                return Ok(ExternalUserRecord {
                    user,
                    last_seen_at: Some(now),
                })
            }
            Err(StoreError::InvalidLogin { .. }) => {
                return Err(forbidden(FIRST_SIGN_IN_BAD_EMAIL));
            }
            Err(err @ (StoreError::LoginTaken | StoreError::ExternalIdentityTaken)) => err,
            Err(err) => return Err(store_failure(err)),
        };
        // Another request of the same person's first sign-in may have
        // created them since the read: theirs is the one user.
        if let Some(created) = self.find(&caller.external).await? {
            return Ok(created);
        }
        if !matches!(refusal, StoreError::LoginTaken) {
            return Err(store_failure(refusal));
        }
        if !self.link_by_email || !caller.email_verified {
            return Err(forbidden(EMAIL_TAKEN));
        }
        match self
            .store
            .link_external_identity(email, &caller.external, now)
            .await
        {
            Ok(()) | Err(StoreError::ExternalIdentityTaken | StoreError::NotFound) => {}
            Err(err) => return Err(store_failure(err)),
        }
        self.find(&caller.external)
            .await?
            .ok_or_else(|| forbidden(EMAIL_TAKEN))
    }

    async fn create(
        &self,
        login: &str,
        caller: &ExternalCaller,
        now: SystemTime,
    ) -> Result<User, StoreError> {
        let name = caller.name.as_deref().unwrap_or_default();
        let user = |name: &str| NewUser {
            login: login.to_owned(),
            name: name.to_owned(),
            password_hash: String::new(),
            at: now,
        };
        let grants = NewUserGrants {
            identity_trust: self.identity_trust,
            external: Some(caller.external.clone()),
            guest: self.invited(caller, now).await?,
            ..NewUserGrants::default()
        };
        match self
            .store
            .create_user_with(user(name), grants.clone())
            .await
        {
            // A name the schema refuses keeps no one out: they are called
            // by their login, as a user who registers without a name is.
            Err(StoreError::InvalidName { .. }) if !name.is_empty() => {
                self.store.create_user_with(user(""), grants).await
            }
            answer => answer,
        }
    }

    /// Writes the token's address and name when they differ from the
    /// user's, and answers what the user has now.
    async fn update(
        &self,
        user: User,
        caller: &ExternalCaller,
        now: SystemTime,
    ) -> Result<ExternalUser, ApiError> {
        let mut held = held(user);
        let issued_at = caller.issued_at.unwrap_or_default();
        let login = caller
            .email
            .as_ref()
            .filter(|email| normalize(email) != normalize(&held.login));
        let name = caller.name.as_ref().filter(|name| name.trim() != held.name);
        let changes = (login.cloned(), name.cloned());
        let seen = {
            let seen = self.seen.lock().unwrap_or_else(PoisonError::into_inner);
            seen.get(&caller.external).cloned()
        };
        if let Some(seen) = seen {
            // A person holds more than one live token at once, and the
            // older of two must not put an old address back.
            if issued_at < seen.issued_at {
                return Ok(held);
            }
            let recent = now
                .duration_since(seen.at)
                .map_or(true, |since| since < TOUCH_INTERVAL);
            if recent && seen.refused.as_ref() == Some(&changes) {
                return Ok(held);
            }
        }
        let (mut refused, mut waits) = (false, false);
        if let Some(login) = login {
            match self
                .store
                .change_login(&held.id, login, self.identity_trust, now)
                .await
            {
                Ok(changed) => held.login = changed.login,
                Err(StoreError::LoginTaken | StoreError::InvalidLogin { .. }) => refused = true,
                // The address is a row of a tenant's table (#923): the
                // person's next request in a tenant changes it.
                Err(StoreError::NoTenant) => waits = true,
                Err(err) => return Err(store_failure(err)),
            }
        }
        if let Some(name) = name {
            match self.store.rename_user(&held.id, name).await {
                // A user type whose name is its login keeps it.
                Ok(written) if written == held.name => refused = true,
                Ok(written) => held.name = written,
                Err(StoreError::InvalidName { .. }) => refused = true,
                Err(err) => return Err(store_failure(err)),
            }
        }
        if waits {
            return Ok(held);
        }
        self.seen
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .insert(
                caller.external.clone(),
                SeenClaims {
                    issued_at,
                    refused: refused.then_some(changes),
                    at: now,
                },
            );
        Ok(held)
    }
}

fn normalize(login: &str) -> String {
    login.trim().to_lowercase()
}
