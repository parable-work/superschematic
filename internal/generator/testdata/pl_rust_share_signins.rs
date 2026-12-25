//! Guests and the invitations an address claims (#1360), over the database
//! of fixture-share-db and that of fixture-share-plain-db, which has no
//! tenants, run by TestPlRustShareEndToEnd and
//! TestPlRustShareEndToEndOnSQLite. The identity service signs people in
//! through a store of its own, as the server's own role.

// Each test file uses a part of it.
#[allow(dead_code)]
mod store;

use std::future::Future;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::{Duration, SystemTime};

use api::runtime::identity::{
    claim_invitations, hash_password, parse_uuid, uuid_to_base62, Argon2Params, Clock, Config, ConfirmEmailInput, CreateApiKeyInput, EmailConfirmation, EmailVerifier,
    ExternalCaller, ExternalSignIn, ExternalSubject, IdentityPrincipal, LoginInput, NewUser, NewUserGrants, Scalars, Service,
    SqlStore, Store as Users, Transport, EXTERNAL_TOUCH_INTERVAL_SECONDS,
};
use api::runtime::share::{ShareOp, ShareOperation, ShareRequest, Sharing};
use api::runtime::tenancy::{scope_tenant, TenantContext};
use api::runtime::{ApiError, Principal};
use async_trait::async_trait;
use http::{HeaderMap, Method};
use serde_json::{json, Value};
use store::Store;

const PASSWORD: &str = "correct horse battery";
const ANA: &str = "ana@acme.test";
type BoxError = Box<dyn std::error::Error + Send + Sync>;

fn id(kind: &str, n: usize) -> String {
    format!("{kind}0000000-0000-4000-8000-{n:012}")
}

/// The scalars of the fixtures' users.
struct Catalog;

impl Scalars for Catalog {
    fn parse(&self, scalar: &str, value: &str) -> Option<Result<String, String>> {
        match scalar {
            "Contact.Email" => Some(Ok(value.trim().to_lowercase())),
            "Identity.UUID" => Some(parse_uuid(value).map(uuid_to_base62).ok_or_else(|| format!("no UUID: {value}"))),
            _ => None,
        }
    }
}

/// The issuer of an external sign-in: a request's header holds what its
/// token says.
struct Issuer;

#[async_trait]
impl ExternalSignIn for Issuer {
    fn link_by_email(&self) -> bool {
        true
    }
    async fn authenticate(&self, headers: &HeaderMap) -> Result<Option<ExternalCaller>, ApiError> {
        let said: Value = serde_json::from_slice(headers["x-token"].as_bytes()).unwrap();
        let text = |name: &str| said[name].as_str().map(str::to_owned);
        Ok(Some(ExternalCaller {
            external: ExternalSubject { issuer: "https://issuer.test".into(), subject: text("sub").unwrap() },
            email: text("email"),
            email_verified: said["verified"] == true,
            name: text("sub"),
            issued_at: None,
            permissions: Vec::new(),
            claims: serde_json::Map::new(),
            grant: None,
            client: false,
            transport: Transport::Bearer,
        }))
    }
}

/// Stands for the notifier, which writes the trust of an address whose code
/// is right.
struct Codes(Arc<Store>);

#[async_trait]
impl EmailVerifier for Codes {
    async fn start_verification(&self, _: &str) -> Result<(), BoxError> {
        Ok(())
    }
    async fn confirm_identity(&self, identity: &str, code: &str) -> Result<bool, BoxError> {
        if code != "right" {
            return Ok(false);
        }
        let identity = parse_uuid(identity).unwrap().hyphenated().to_string();
        self.0.exec(&format!("UPDATE login_identity SET trust = 'verified' WHERE id = '{identity}'")).await;
        Ok(true)
    }
}

/// A database and the service that signs its people in.
struct Door {
    store: Arc<Store>,
    users: Arc<SqlStore>,
    sessions: Service,
    issuer: Service,
    /// Seconds the services' clock is ahead of the time.
    ahead: Arc<AtomicU64>,
    tenants: bool,
}

/// The tables of the login's channel identity and of an issuer's subjects,
/// which neither fixture declares, in both dialects' words.
fn identity_tables(ddl: &str) -> String {
    let postgres = ddl.contains("UUID DEFAULT gen_random_uuid()");
    let (key, uuid, time, no) = if postgres {
        ("UUID DEFAULT gen_random_uuid()", "UUID", "TIMESTAMPTZ", "BOOLEAN DEFAULT false")
    } else {
        ("TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-a' || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6))))", "TEXT", "TEXT", "INTEGER DEFAULT 0")
    };
    format!(
        "{ddl}\n;CREATE TABLE login_identity (id {key} PRIMARY KEY, kind TEXT NOT NULL, address TEXT NOT NULL, \
         principal_kind TEXT DEFAULT 'user' NOT NULL, principal {uuid} NOT NULL, trust TEXT DEFAULT 'unverified' NOT NULL, \
         verified_at {time}, created_at {time} DEFAULT CURRENT_TIMESTAMP NOT NULL, revoked_at {time}, login_owned {no} NOT NULL);\n\
         CREATE TABLE issued_identity (id {key} PRIMARY KEY, user_id {uuid} NOT NULL, issuer TEXT NOT NULL, subject TEXT NOT NULL, \
         created_at {time} DEFAULT CURRENT_TIMESTAMP NOT NULL, last_seen_at {time});\n\
         CREATE UNIQUE INDEX uq_issued_identity ON issued_identity (issuer, subject);\n"
    )
}

fn descriptor(of: &str) -> String {
    let mut held: Value = serde_json::from_str(of).unwrap();
    held["channelIdentity"] = json!({ "table": "login_identity", "columns": {
        "id": "id", "kind": "kind", "address": "address", "principalKind": "principal_kind", "principal": "principal",
        "trust": "trust", "verifiedAt": "verified_at", "createdAt": "created_at", "revokedAt": "revoked_at",
        "loginOwned": "login_owned",
    } });
    held["externalIdentity"] = json!({ "table": "issued_identity", "columns": {
        "id": "id", "user": "user_id", "issuer": "issuer", "subject": "subject", "createdAt": "created_at",
        "lastSeenAt": "last_seen_at",
    } });
    held.to_string()
}

impl Door {
    async fn open(tenants: bool) -> Self {
        let (ddl, of) = match tenants {
            true => (include_str!("../create.sql"), include_str!("../identity.json")),
            false => (include_str!("../plain.sql"), include_str!("../plain.json")),
        };
        let store = Arc::new(Store::holding(&identity_tables(ddl)).await);
        if tenants {
            for n in 1..=3 {
                store.exec(&format!("INSERT INTO workspace (id, host) VALUES ('{}', '{n}.test')", id("0", n))).await;
            }
        }
        let users = Arc::new(SqlStore::new(store.identities(), &descriptor(of), Arc::new(Catalog)).unwrap());
        let config = Config::parse(br#"{"password": {"argon2": {"memoryKiB": 64, "iterations": 1, "parallelism": 1}}}"#).unwrap();
        let ahead = Arc::new(AtomicU64::new(0));
        let clock = |ahead: Arc<AtomicU64>| -> Clock {
            Arc::new(move || SystemTime::now() + Duration::from_secs(ahead.load(Ordering::Relaxed)))
        };
        let service = || Service::new(Arc::clone(&users) as Arc<dyn Users>, config.clone()).unwrap().with_clock(clock(Arc::clone(&ahead)));
        let sessions = service().with_email_confirmation(EmailConfirmation::Code).with_verifier(Arc::new(Codes(Arc::clone(&store)))).with_api_keys();
        let issuer = service().with_external_sign_in(Arc::new(Issuer)).unwrap();
        Self { store, users, sessions, issuer, ahead, tenants }
    }

    /// Makes a user, and answers the id as the database holds it.
    async fn user(&self, login: &str) -> String {
        let new = NewUser {
            login: login.into(),
            name: login.into(),
            password_hash: hash_password(PASSWORD, Argon2Params { memory_kib: 64, iterations: 1, parallelism: 1 }).unwrap(),
            at: SystemTime::now(),
        };
        let user = self.users.create_user_with(new, NewUserGrants::default()).await.unwrap();
        parse_uuid(&user.id).unwrap().hyphenated().to_string()
    }

    async fn trust(&self, user: &str, trust: &str) {
        self.store.exec(&format!("UPDATE login_identity SET trust = '{trust}' WHERE principal = '{user}'")).await;
    }

    /// Leaves one channel identity: its kind, its address, its principal's
    /// kind and id, its trust, and whether it ended.
    async fn identity(&self, (kind, address, of, principal, trust, ended): (&str, &str, &str, &String, &str, bool)) {
        let ended = if ended { "CURRENT_TIMESTAMP" } else { "NULL" };
        self.store
            .exec(&format!(
                "DELETE FROM login_identity; INSERT INTO login_identity (kind, address, principal_kind, principal, trust, revoked_at) \
                 VALUES ('{kind}', '{address}', '{of}', '{principal}', '{trust}', {ended})"
            ))
            .await;
    }

    async fn member(&self, user: &str, tenant: usize, more: &str) {
        let (names, values) = more.split_once('=').map_or(("", String::new()), |(name, value)| (name, format!(", {value}")));
        let names = if names.is_empty() { String::new() } else { format!(", {names}") };
        self.store
            .exec(&format!("INSERT INTO member (tenant_id, user_id{names}) VALUES ('{}', '{user}'{values})", id("0", tenant)))
            .await;
    }

    /// Makes the page `n` of a tenant.
    async fn page(&self, n: usize, tenant: usize, audience: &str) -> String {
        let key = id("5", n);
        let (name, of) = self.of(tenant);
        self.store
            .exec(&format!("INSERT INTO page (id, title, created_by, audience{name}) VALUES ('{key}', 'a page', '{}', '{audience}'{of})", id("a", 1)))
            .await;
        key
    }

    fn of(&self, tenant: usize) -> (&'static str, String) {
        match self.tenants {
            true => (", tenant_id", format!(", '{}'", id("0", tenant))),
            false => ("", String::new()),
        }
    }

    /// Invites an address to a page of a tenant, `more` setting a column of
    /// the invitation.
    async fn invite(&self, n: usize, tenant: usize, page: &str, email: &str, level: &str, more: &str) -> String {
        let key = id("e", n);
        let (name, of) = self.of(tenant);
        let (names, values) = more.split_once('=').map_or((String::new(), String::new()), |(name, value)| (format!(", {name}"), format!(", {value}")));
        self.store
            .exec(&format!(
                "INSERT INTO invitation (id, email, target_type, target_id, level, invited_by{name}{names}) \
                 VALUES ('{key}', '{email}', 'Page', '{page}', '{level}', '{}'{of}{values})",
                id("a", 1)
            ))
            .await;
        key
    }

    async fn text(&self, sql: &str) -> String {
        let rows = self.store.rows(sql).await;
        rows.into_iter().next().and_then(|row| row.into_iter().next().flatten()).unwrap_or_default()
    }

    async fn column(&self, page: &str, column: &str) -> String {
        self.text(&format!("SELECT CAST({column} AS TEXT) FROM page WHERE id = '{page}'")).await
    }

    async fn version(&self, page: &str) -> u64 {
        self.column(page, "_version").await.parse().unwrap()
    }

    /// Whom an invitation was accepted by, and nothing for one that is open.
    async fn accepted(&self, invitation: &str) -> String {
        let by = self.text(&format!("SELECT CAST(accepted_by AS TEXT) FROM invitation WHERE id = '{invitation}'")).await;
        let at = self.text(&format!("SELECT CAST(accepted_at AS TEXT) FROM invitation WHERE id = '{invitation}'")).await;
        assert_eq!(by.is_empty(), at.is_empty());
        by
    }

    /// Each membership of a user: the tenant's number, whether they are a
    /// guest, and whether it goes on.
    async fn memberships(&self, user: &str) -> Vec<(char, bool, bool)> {
        let rows = self
            .store
            .rows(&format!(
                "SELECT CAST(tenant_id AS TEXT), CASE WHEN guest THEN 'yes' ELSE 'no' END, CASE WHEN revoked_at IS NULL THEN 'yes' ELSE 'no' END \
                 FROM member WHERE user_id = '{user}' ORDER BY 1"
            ))
            .await;
        rows.into_iter()
            .map(|row| {
                let text = |at: usize| row[at].clone().unwrap();
                (text(0).pop().unwrap(), text(1) == "yes", text(2) == "yes")
            })
            .collect()
    }

    async fn login(&self, login: &str) -> Result<String, ApiError> {
        let input = LoginInput { login: login.into(), password: PASSWORD.into(), session: "bearer".into() };
        self.sessions.login(&input).await.map(|issued| issued.token.clone())
    }

    /// A request with a session's token or an API key, in a tenant or none.
    async fn ask(&self, token: &str, tenant: Option<usize>) -> Result<IdentityPrincipal, ApiError> {
        let tenant = tenant.map(|n| TenantContext::for_test(id("0", n), None));
        self.sessions.authenticate_token_in_tenant(token, Transport::Bearer, tenant.as_ref()).await
    }

    /// A request with an issuer's token, in a tenant or none.
    async fn issued(&self, subject: &str, email: &str, verified: bool, tenant: Option<usize>) -> Result<IdentityPrincipal, ApiError> {
        let mut headers = HeaderMap::new();
        let token = json!({ "sub": subject, "email": email, "verified": verified }).to_string();
        headers.insert("x-token", token.parse().unwrap());
        let tenant = tenant.map(|n| TenantContext::for_test(id("0", n), None));
        let asked = self.issuer.authenticate_head_in_tenant(&Method::GET, b"1.test", &headers, tenant.as_ref()).await;
        asked.map(Option::unwrap)
    }
}

/// Runs a test over a database of its own, which goes whatever becomes of
/// the test.
async fn over<F: Future<Output = ()> + Send + 'static>(tenants: bool, test: impl FnOnce(Arc<Door>) -> F) {
    let door = Arc::new(Door::open(tenants).await);
    let ran = tokio::spawn(test(Arc::clone(&door))).await;
    door.store.close().await;
    if let Err(failed) = ran {
        std::panic::resume_unwind(failed.into_panic());
    }
}

fn hyphenated(principal: &IdentityPrincipal) -> String {
    parse_uuid(&principal.id).unwrap().hyphenated().to_string()
}

/// Each of the four moments claims, in the invitation's own tenant, and the
/// next request there reads as a guest.
#[tokio::test(flavor = "multi_thread")]
async fn each_moment_claims() {
    over(true, |door| async move {
        // A sign-in of a user whose login is verified, in no tenant.
        let ana = door.user(ANA).await;
        door.trust(&ana, "verified").await;
        let page = door.page(1, 1, "named").await;
        let first = door.invite(1, 1, &page, ANA, "comment", "").await;
        let version = door.version(&page).await;
        let token = door.login("Ana@Acme.test").await.unwrap();
        assert_eq!(door.accepted(&first).await, ana);
        assert_eq!(door.memberships(&ana).await, [('1', true, true)]);
        assert_eq!(door.column(&page, "audience").await, "named");
        assert!(door.column(&page, "audience_comment").await.contains(&ana));
        assert!(!door.column(&page, "audience_edit").await.contains(&ana));
        assert!(!door.column(&page, "audience_named").await.contains(&ana));
        assert!(door.column(&page, "effective_audience").await.contains(&ana), "a trigger resolves the audience");
        assert!(door.column(&page, "effective_comment").await.contains(&ana));
        assert!(!door.column(&page, "effective_edit").await.contains(&ana));
        assert!(door.version(&page).await > version);
        assert!(!door.column(&page, "updated_at").await.is_empty());
        let asked = door.ask(&token, Some(1)).await.unwrap();
        assert!(asked.guest && asked.to_principal().guest);
        assert!(IdentityPrincipal::from_principal(&asked.to_principal()).unwrap().guest);

        // A request whose membership check fails, of the tenant it is in.
        let everyone = door.page(2, 2, "everyone").await;
        let second = door.invite(2, 2, &everyone, ANA, "edit", "").await;
        let third = door.page(3, 3, "named").await;
        let other = door.invite(3, 3, &third, ANA, "read", "").await;
        assert!(door.ask(&token, Some(2)).await.unwrap().guest);
        assert_eq!(door.accepted(&second).await, ana);
        assert_eq!(door.column(&everyone, "audience").await, "everyone");
        assert_eq!(door.accepted(&other).await, "", "another tenant's invitation waits for a sign-in");
        door.sessions.issue_session(&ana, Transport::Bearer).await.unwrap();
        assert_eq!(door.accepted(&other).await, ana);
        assert_eq!(door.memberships(&ana).await, [('1', true, true), ('2', true, true), ('3', true, true)]);

        // A code that verifies the address.
        let bo = door.user("bo@acme.test").await;
        let page = door.page(4, 1, "named").await;
        let invited = door.invite(4, 1, &page, "bo@acme.test", "read", "").await;
        let token = door.login("bo@acme.test").await.unwrap();
        assert_eq!(door.accepted(&invited).await, "");
        let caller = door.sessions.authenticate_token(&token, Transport::Bearer).await.unwrap();
        assert!(door.sessions.confirm_email(&caller, &ConfirmEmailInput { code: "wrong".into() }).await.is_err());
        assert_eq!(door.accepted(&invited).await, "");
        door.sessions.confirm_email(&caller, &ConfirmEmailInput { code: "right".into() }).await.unwrap();
        assert_eq!(door.accepted(&invited).await, bo);

        // An issuer's first sign-in, and a later one once it is due.
        let cy = "cy@acme.test";
        let page = door.page(5, 1, "named").await;
        let invited = door.invite(5, 1, &page, cy, "edit", "").await;
        let asked = door.issued("cy", cy, true, Some(1)).await.unwrap();
        assert!(asked.guest);
        assert_eq!(door.accepted(&invited).await, hyphenated(&asked));
        let page = door.page(6, 2, "named").await;
        let invited = door.invite(6, 2, &page, cy, "edit", "").await;
        door.issued("cy", cy, true, Some(1)).await.unwrap();
        assert_eq!(door.accepted(&invited).await, "", "the same sign-in goes on");
        door.ahead.store(EXTERNAL_TOUCH_INTERVAL_SECONDS + 1, Ordering::Relaxed);
        door.issued("cy", cy, true, Some(1)).await.unwrap();
        assert_eq!(door.accepted(&invited).await, hyphenated(&asked));
        // And one whose check of a membership fails before it is due again.
        let page = door.page(7, 3, "named").await;
        let invited = door.invite(7, 3, &page, cy, "edit", "").await;
        assert!(door.issued("cy", cy, true, Some(3)).await.unwrap().guest);
        assert_eq!(door.accepted(&invited).await, hyphenated(&asked));
    })
    .await;
}

/// An address nobody confirmed claims nothing, and the answer says the same
/// as with no invitation.
#[tokio::test(flavor = "multi_thread")]
async fn an_unconfirmed_address_claims_nothing() {
    over(true, |door| async move {
        let ana = door.user(ANA).await;
        let page = door.page(1, 1, "named").await;
        let token = door.login(ANA).await.unwrap();
        let refused = door.ask(&token, Some(1)).await.unwrap_err();
        assert_eq!((refused.status.as_u16(), refused.code.as_ref()), (403, "forbidden"));
        let invited = door.invite(1, 1, &page, ANA, "read", "").await;
        let other = id("a", 99);
        // The identity's kind, address, principal and its kind, its trust,
        // and whether it ended.
        let held = [
            ("email", ANA, "user", &ana, "unverified", false),
            ("email", ANA, "user", &ana, "entered", false),
            ("email", ANA, "user", &ana, "verified", true),
            ("email", ANA, "party", &ana, "verified", false),
            ("email", ANA, "user", &other, "verified", false),
            ("sms", ANA, "user", &ana, "verified", false),
            // Verified, and what the login was once.
            ("email", "ana.before@acme.test", "user", &ana, "verified", false),
        ];
        for identity in held {
            door.identity(identity).await;
            let again = door.ask(&token, Some(1)).await.unwrap_err();
            assert_eq!((again.status, &again.code, &again.message), (refused.status, &refused.code, &refused.message), "{identity:?}");
            door.login(ANA).await.unwrap();
            assert_eq!(door.accepted(&invited).await, "", "{identity:?}");
        }
        door.identity(("email", ANA, "user", &ana, "verified", false)).await;
        let theirs = door.invite(2, 1, &page, "bo@acme.test", "read", "").await;
        door.login(ANA).await.unwrap();
        assert_eq!(door.accepted(&invited).await, ana);
        assert_eq!(door.accepted(&theirs).await, "");

        // An issuer that did not verify the address, and one whose verified
        // address is not the user's login.
        let cy = door.invite(3, 1, &page, "cy@acme.test", "read", "").await;
        let refused = door.issued("cy", "cy@acme.test", false, Some(1)).await.unwrap_err();
        assert_eq!(refused.status, 403);
        assert_eq!(door.accepted(&cy).await, "");
        let dee = door.user("dee@acme.test").await;
        door.issued("eve", "eve@acme.test", true, None).await.unwrap();
        let theirs = door.invite(4, 1, &page, "dee@acme.test", "read", "").await;
        door.ahead.store(EXTERNAL_TOUCH_INTERVAL_SECONDS + 1, Ordering::Relaxed);
        assert_eq!(door.issued("eve", "dee@acme.test", true, Some(1)).await.unwrap_err().status, 403);
        assert_eq!(door.accepted(&theirs).await, "", "the address is another user's login: {dee}");
    })
    .await;
}

/// What an invitation may not do: bring back an ended membership, make a
/// guest of a member, or name anybody on a row that is gone.
#[tokio::test(flavor = "multi_thread")]
async fn a_claim_leaves_what_it_may_not_touch() {
    over(true, |door| async move {
        let ana = door.user(ANA).await;
        door.trust(&ana, "verified").await;
        door.member(&ana, 1, "").await;
        door.member(&ana, 2, "revoked_at=CURRENT_TIMESTAMP").await;
        let members = door.page(1, 1, "named").await;
        let taken = door.invite(1, 1, &members, ANA, "read", "").await;
        let ended = door.page(2, 2, "named").await;
        let left = door.invite(2, 2, &ended, ANA, "read", "").await;
        let trashed = door.page(3, 1, "named").await;
        door.store.exec(&format!("UPDATE page SET deleted_at = CURRENT_TIMESTAMP WHERE id = '{trashed}'")).await;
        let mut open = vec![door.invite(3, 1, &trashed, ANA, "read", "").await];
        open.push(door.invite(4, 1, &id("5", 99), ANA, "read", "").await);
        // Another tenant's page, which this tenant's invitation names.
        let elsewhere = door.page(5, 3, "named").await;
        open.push(door.invite(5, 1, &elsewhere, ANA, "read", "").await);
        let page = door.page(6, 1, "named").await;
        open.push(door.invite(6, 1, &page, ANA, "read", "ends_at='2020-01-01T00:00:00Z'").await);
        door.store.exec(&format!("UPDATE invitation SET revoked_at = CURRENT_TIMESTAMP WHERE id = '{}'", open[3])).await;
        open.push(door.invite(7, 1, &page, ANA, "read", "revoked_at=CURRENT_TIMESTAMP").await);
        open.push(door.invite(8, 1, &page, ANA, "own", "").await);
        let later = door.page(9, 1, "named").await;
        let taken_too = door.invite(9, 1, &later, ANA, "read", "ends_at='2099-01-01T00:00:00Z'").await;

        let token = door.login(ANA).await.unwrap();
        assert_eq!(door.accepted(&taken).await, ana);
        assert_eq!(door.accepted(&taken_too).await, ana);
        assert_eq!(door.memberships(&ana).await, [('1', false, true), ('2', false, false)]);
        assert!(!door.ask(&token, Some(1)).await.unwrap().guest, "a member stays one");
        assert_eq!(door.accepted(&left).await, "");
        assert_eq!(door.ask(&token, Some(2)).await.unwrap_err().status, 403, "an ended membership stays ended");
        assert_eq!(door.accepted(&left).await, "");
        for (at, invitation) in open.iter().enumerate() {
            assert_eq!(door.accepted(invitation).await, "", "{at}");
        }
        for key in [&ended, &trashed, &elsewhere, &page] {
            assert_eq!(door.column(key, "audience").await, "named");
            assert!(!door.column(key, "audience_named").await.contains(&ana));
        }

        // The page comes back, and the next sign-in claims it.
        door.store.exec(&format!("UPDATE page SET deleted_at = NULL WHERE id = '{trashed}'")).await;
        door.login(ANA).await.unwrap();
        assert_eq!(door.accepted(&open[0]).await, ana);

        // Somebody disabled or waiting for approval claims nothing, even
        // for a caller that vouches for the address.
        for column in ["disabled_at", "pending_at"] {
            let bo = door.user(&format!("{column}@acme.test")).await;
            door.trust(&bo, "verified").await;
            let waits = door.invite(if column == "pending_at" { 10 } else { 11 }, 1, &page, &format!("{column}@acme.test"), "read", "").await;
            door.store.exec(&format!("UPDATE user_credential SET {column} = CURRENT_TIMESTAMP WHERE user_id = '{bo}'")).await;
            assert!(door.login(&format!("{column}@acme.test")).await.is_err());
            assert_eq!(claim_invitations(door.users.as_ref(), &bo, &format!("{column}@acme.test")).await, 0);
            assert_eq!(door.accepted(&waits).await, "");
            assert_eq!(door.memberships(&bo).await, []);
        }
    })
    .await;
}

/// One that fails is skipped, and fails neither the sign-in nor another.
#[tokio::test(flavor = "multi_thread")]
async fn a_claim_that_fails_is_tried_again() {
    over(true, |door| async move {
        let ana = door.user(ANA).await;
        door.trust(&ana, "verified").await;
        let page = door.page(1, 1, "named").await;
        let invited = door.invite(1, 1, &page, ANA, "read", "").await;
        door.store.refuse_changes().await;
        door.login(ANA).await.unwrap();
        assert_eq!(door.accepted(&invited).await, "");
        assert_eq!(door.memberships(&ana).await, [], "a transaction of its own, all of it or none");
    })
    .await;
}

/// Two sign-ins at once claim an invitation once.
#[tokio::test(flavor = "multi_thread")]
async fn two_sign_ins_claim_once() {
    over(true, |door| async move {
        let ana = door.user(ANA).await;
        door.trust(&ana, "verified").await;
        let page = door.page(1, 1, "named").await;
        for (n, level) in ["read", "edit"].into_iter().enumerate() {
            let other = door.page(n + 2, 1, "named").await;
            door.invite(n + 2, 1, &other, ANA, level, "").await;
        }
        door.invite(1, 1, &page, ANA, "read", "").await;
        let version = door.version(&page).await;
        let claims = (0..6).map(|_| {
            let (door, ana) = (Arc::clone(&door), ana.clone());
            tokio::spawn(async move { door.sessions.claim_invitations(&ana, ANA).await })
        });
        let mut claimed = 0;
        for claim in claims.collect::<Vec<_>>() {
            claimed += claim.await.unwrap();
        }
        assert_eq!(claimed, 3);
        assert_eq!(door.column(&page, "audience_named").await.matches(&ana).count(), 1);
        let claimed = door.version(&page).await;
        assert!(claimed > version);
        assert_eq!(door.memberships(&ana).await, [('1', true, true)]);
        // Named again, the row stays as it is and the invitation is spent.
        let again = door.invite(9, 1, &page, ANA, "read", "").await;
        assert_eq!(door.sessions.claim_invitations(&ana, ANA).await, 1);
        assert_eq!(door.accepted(&again).await, ana);
        assert_eq!(door.column(&page, "audience_named").await.matches(&ana).count(), 1);
        assert_eq!(door.version(&page).await, claimed);
    })
    .await;
}

/// A claim while the owner opens the page they closed a moment before, which
/// revokes its invitations, and while they revoke the one it is of: both hold
/// the page first, so neither waits for the other for ever, and the claim
/// takes what the owner left (#1360). SQLite has one writer at a time.
#[tokio::test(flavor = "multi_thread")]
async fn a_claim_while_the_page_opens() {
    if !Store::WRITERS_WAIT {
        return;
    }
    over(true, |door| async move {
        let ana = door.user(ANA).await;
        let open = [
            (ShareOp::CreateLink, json!({ "level": "read" }), false),
            (ShareOp::Invite, json!({ "level": "read", "email": "bo@acme.test" }), false),
            // The invitation the claim is of opens the page, at a new level.
            (ShareOp::Invite, json!({ "level": "comment", "email": ANA }), true),
            (ShareOp::RevokeInvitation, json!({}), false),
        ];
        for (n, (operation, body, claims)) in open.into_iter().enumerate() {
            let page = door.page(n + 1, 1, "named").await;
            let invited = door.invite(n + 1, 1, &page, ANA, "edit", "").await;
            // Both wait for the page, the owner's operation first.
            let held = if operation == ShareOp::RevokeInvitation { "named" } else { "private" };
            door.store.exec(&format!("BEGIN; UPDATE page SET audience = '{held}' WHERE id = '{page}'")).await;
            let waiting = |count: usize| {
                let door = Arc::clone(&door);
                async move {
                    let until = SystemTime::now() + Duration::from_secs(20);
                    let sql = "SELECT CAST(COUNT(*) AS TEXT) FROM pg_stat_activity WHERE usename = current_schema() AND wait_event_type = 'Lock'";
                    loop {
                        door.store.exec("SELECT pg_stat_clear_snapshot()").await;
                        if door.text(sql).await == count.to_string() {
                            return;
                        }
                        assert!(SystemTime::now() < until, "{operation:?}: {count} do not wait for the page");
                        tokio::time::sleep(Duration::from_millis(10)).await;
                    }
                }
            };
            let sharing = Sharing::new(door.store.tables());
            let request = ShareRequest::default().with_key(&page).unwrap().with_named(&invited).unwrap().with_body(&body).unwrap();
            let opened = tokio::spawn(async move {
                let owner = Principal::new(id("a", 1), Vec::<String>::new());
                let tenant = TenantContext::for_test(id("0", 1), None);
                sharing.serve::<Value>(ShareOperation::new("Page", operation), Some(owner), Some(tenant), request).await
            });
            waiting(1).await;
            let claimed = tokio::spawn({
                let (door, ana) = (Arc::clone(&door), ana.clone());
                async move { door.sessions.claim_invitations(&ana, ANA).await }
            });
            waiting(2).await;
            door.store.exec("COMMIT").await;
            opened.await.unwrap().unwrap_or_else(|err| panic!("{operation:?}: {err:?}"));
            assert_eq!(claimed.await.unwrap(), usize::from(claims), "{operation:?}");
            assert_eq!(door.accepted(&invited).await, if claims { ana.as_str() } else { "" }, "{operation:?}");
            assert_eq!(door.column(&page, "audience").await, "named", "{operation:?}");
            let revoked = door.text(&format!("SELECT CAST(revoked_at AS TEXT) FROM invitation WHERE id = '{invited}'")).await;
            assert_eq!(revoked.is_empty(), claims, "{operation:?}: revoked at {revoked}");
            for (list, named) in [("audience_named", false), ("audience_comment", claims), ("audience_edit", false)] {
                assert_eq!(door.column(&page, list).await.contains(&ana), named, "{operation:?}: {list}");
            }
        }
    })
    .await;
}

/// The membership of the request's tenant says who is a guest, at each
/// request, whatever the credential is.
#[tokio::test(flavor = "multi_thread")]
async fn a_guest_of_one_tenant_and_a_member_of_another() {
    over(true, |door| async move {
        let ana = door.user(ANA).await;
        door.member(&ana, 1, "guest=TRUE").await;
        door.member(&ana, 2, "").await;
        let token = door.login(ANA).await.unwrap();
        let caller = door.ask(&token, Some(2)).await.unwrap();
        let key = door.sessions.create_api_key(&caller, &CreateApiKeyInput { name: "a key".into(), ..Default::default() }).await.unwrap().token;
        for credential in [&token, &key] {
            assert!(door.ask(credential, Some(1)).await.unwrap().guest);
            assert!(!door.ask(credential, Some(2)).await.unwrap().guest);
            assert!(door.ask(credential, None).await.unwrap().guest, "in no tenant nothing says they are none");
            assert_eq!(door.ask(credential, Some(3)).await.unwrap_err().status, 403);
        }
        door.store.exec("UPDATE member SET guest = NOT guest").await;
        assert!(!door.ask(&token, Some(1)).await.unwrap().guest, "read at each request");
        assert!(door.ask(&token, Some(2)).await.unwrap().guest);
        let tenant = TenantContext::for_test(id("0", 2), None);
        let standing = scope_tenant(tenant, door.users.standing(Some(&id("0", 2)), &ana)).await.unwrap();
        assert!(standing.member && standing.guest);
    })
    .await;
}

/// Without tenants the user's own row says who is a guest: one an issuer's
/// sign-in makes because an invitation lets them in, and nobody else.
#[tokio::test(flavor = "multi_thread")]
async fn guests_without_tenants() {
    over(false, |door| async move {
        let page = door.page(1, 0, "named").await;
        let invited = door.invite(1, 0, &page, "cy@acme.test", "comment", "").await;
        let cy = door.issued("cy", "cy@acme.test", true, None).await.unwrap();
        assert!(cy.guest);
        assert_eq!(door.accepted(&invited).await, hyphenated(&cy));
        assert!(door.column(&page, "effective_comment").await.contains(&hyphenated(&cy)));
        assert!(door.issued("cy", "cy@acme.test", true, None).await.unwrap().guest, "read at each request");
        assert!(!door.issued("dee", "dee@acme.test", true, None).await.unwrap().guest, "nobody invited them");
        door.invite(2, 0, &page, "eve@acme.test", "read", "").await;
        assert!(!door.issued("eve", "eve@acme.test", false, None).await.unwrap().guest, "nobody verified the address");

        // One who is there already stays what they are.
        let ana = door.user(ANA).await;
        door.trust(&ana, "verified").await;
        let theirs = door.invite(3, 0, &page, ANA, "read", "").await;
        let token = door.login(ANA).await.unwrap();
        assert_eq!(door.accepted(&theirs).await, ana);
        assert!(!door.ask(&token, None).await.unwrap().guest);
        door.store.exec(&format!("UPDATE person SET guest = TRUE WHERE id = '{ana}'")).await;
        assert!(door.ask(&token, None).await.unwrap().guest);
    })
    .await;
}

/// A page its owner made private is closed to the invitations it had, and to
/// whom its lists still name, until the owner shares it again (#1360).
#[tokio::test(flavor = "multi_thread")]
async fn a_private_page_claims_nothing() {
    for tenants in [true, false] {
        over(tenants, move |door| async move {
            let tenant = usize::from(tenants);
            let ana = door.user(ANA).await;
            door.trust(&ana, "verified").await;
            let bo = id("a", 2);
            let page = door.page(1, tenant, "named").await;
            let lists = format!("audience_named = {0}, audience_comment = {0}, audience_edit = {0}", Store::list(std::slice::from_ref(&bo)));
            door.store.exec(&format!("UPDATE page SET {lists} WHERE id = '{page}'")).await;
            assert!(door.column(&page, "effective_audience").await.contains(&bo));
            let invited = door.invite(1, tenant, &page, ANA, "edit", "").await;
            door.store.exec(&format!("UPDATE page SET audience = 'private' WHERE id = '{page}'")).await;
            let version = door.version(&page).await;
            let token = door.login(ANA).await.unwrap();
            if tenants {
                assert_eq!(door.ask(&token, Some(1)).await.unwrap_err().status, 403);
                assert_eq!(door.memberships(&ana).await, [], "nobody becomes a guest by a closed page");
            }
            assert_eq!(door.accepted(&invited).await, "", "the invitation stays open");
            assert_eq!(door.column(&page, "audience").await, "private");
            assert_eq!(door.version(&page).await, version);
            for column in ["effective_audience", "effective_comment", "effective_edit"] {
                let read = door.column(&page, column).await;
                assert!(!read.contains(&ana) && !read.contains(&bo), "{column}: {read}");
            }
            // The owner shares it again, and the next sign-in claims it.
            let none = Store::list(&[]);
            door.store
                .exec(&format!("UPDATE page SET audience = 'named', audience_named = {none}, audience_comment = {none}, audience_edit = {none} WHERE id = '{page}'"))
                .await;
            door.login(ANA).await.unwrap();
            assert_eq!(door.accepted(&invited).await, ana);
            let read = door.column(&page, "effective_audience").await;
            assert!(read.contains(&ana) && !read.contains(&bo), "{read}");
            // One revoked while the page was closed is never claimed.
            let cy = door.user("cy@acme.test").await;
            door.trust(&cy, "verified").await;
            let revoked = door.invite(2, tenant, &page, "cy@acme.test", "read", "revoked_at=CURRENT_TIMESTAMP").await;
            door.login("cy@acme.test").await.unwrap();
            assert_eq!(door.accepted(&revoked).await, "");
        })
        .await;
    }
}
