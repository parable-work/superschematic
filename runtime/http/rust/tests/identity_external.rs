//! Users an OIDC issuer signs in (#1323), as the TypeScript runtime's
//! `external.test.ts` holds them: the `UserExternalIdentity` table's
//! statements on each database the store tests run on, and the identity
//! service over it with `OidcSignIn` and tokens these tests sign.

mod support;

use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use async_trait::async_trait;
use aws_lc_rs::rand::SystemRandom;
use aws_lc_rs::signature::{EcdsaKeyPair, KeyPair, ECDSA_P256_SHA256_FIXED_SIGNING};
use axum::body::Body;
use axum::Router;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use base64::Engine;
use http::{Request, StatusCode};
use serde_json::{json, Value};
use superschematic_http_runtime::identity::{
    Config, ExternalSubject, IdentityAuthenticator, IdentityPrincipal, NewSession, NewUser,
    NewUserGrants, Service, SqlStore, SqlValue, Store, StoreError, Transport, UserAdministration,
    UserSessions,
};
use superschematic_http_runtime::oidc::{
    oidc_router, IdentitySessions, OidcBff, OidcConfig, OidcSession, OidcSessionCipher,
    OidcSessions, OidcSignIn, OidcTokenClient, OidcVerifier, TokenResponse,
};
use superschematic_http_runtime::tenancy::{scope_tenant, TenantContext};
use superschematic_http_runtime::KeyFetcher;
use superschematic_http_runtime::{request_ids, Authenticator, CredentialKind, PrincipalKind};
use support::{at, databases, fixture, sqlite_with, TestDb};
use tower::ServiceExt;

const ISSUER: &str = "https://auth.example.com/oauth";
const CLIENT_ID: &str = "app_sales";
const SESSION_SECRET: &str = "a-session-secret-of-32-characters";
const MINUTE: Duration = Duration::from_secs(60);

/// What the loader and sqlgen write for the table with the fixture's
/// schema, a statement at a time.
const POSTGRES_TABLE: [&str; 3] = [
    r#"CREATE TABLE user_external_identity (
        id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
        user_id UUID NOT NULL REFERENCES "user" (id) ON DELETE CASCADE,
        issuer TEXT NOT NULL,
        subject TEXT NOT NULL,
        created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
        last_seen_at TIMESTAMPTZ
    )"#,
    "CREATE UNIQUE INDEX user_external_identity_issuer_subject ON user_external_identity (issuer, subject)",
    "CREATE INDEX user_external_identity_user ON user_external_identity (user_id)",
];
const SQLITE_TABLE: &str = r#"
    CREATE TABLE "user_external_identity" (
        "id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-a' || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL PRIMARY KEY,
        "user_id" TEXT NOT NULL REFERENCES "user" ("id") ON DELETE CASCADE,
        "issuer" TEXT NOT NULL,
        "subject" TEXT NOT NULL,
        "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
        "last_seen_at" TEXT
    );
    CREATE UNIQUE INDEX "user_external_identity_issuer_subject" ON "user_external_identity" ("issuer", "subject");
    CREATE INDEX "user_external_identity_user" ON "user_external_identity" ("user_id");
"#;

fn with_external(d: &mut Value) {
    d["externalIdentity"] = json!({
        "table": "user_external_identity",
        "columns": {
            "id": "id", "user": "user_id", "issuer": "issuer", "subject": "subject",
            "createdAt": "created_at", "lastSeenAt": "last_seen_at",
        },
    });
}

/// The databases the store tests run on, each with the table added.
async fn external_databases() -> Vec<TestDb> {
    let mut dbs = Vec::new();
    for db in databases().await {
        if db.name == "sqlite" {
            let ddl = format!("{}\n{SQLITE_TABLE}", fixture("sqlite/create.sql"));
            dbs.push(sqlite_with(&ddl));
            continue;
        }
        for statement in POSTGRES_TABLE {
            db.client.execute(statement, &[]).await.unwrap();
        }
        dbs.push(db);
    }
    dbs
}

fn ada() -> ExternalSubject {
    subject("sub-ada")
}

fn subject(subject: &str) -> ExternalSubject {
    ExternalSubject {
        issuer: ISSUER.to_owned(),
        subject: subject.to_owned(),
    }
}

fn new_user(login: &str) -> NewUser {
    NewUser {
        login: login.to_owned(),
        name: "Ada Lovelace".to_owned(),
        password_hash: String::new(),
        at: at(Duration::ZERO),
    }
}

fn signed_in(external: ExternalSubject) -> NewUserGrants {
    NewUserGrants {
        external: Some(external),
        ..NewUserGrants::default()
    }
}

async fn count(db: &TestDb, table: &str) -> i64 {
    let rows = db
        .client
        .query(&format!(r#"SELECT count(*) FROM "{table}""#), &[])
        .await
        .unwrap();
    match &rows[0][0] {
        SqlValue::Int(n) => *n,
        SqlValue::Text(n) => n.parse().unwrap(),
        other => panic!("count is {other:?}"),
    }
}

#[tokio::test]
async fn store_statements() {
    for db in external_databases().await {
        eprintln!("on {}", db.name);
        let s = db.store(&support::descriptor(with_external));
        assert!(matches!(
            s.find_external_user(&ada()).await,
            Err(StoreError::NotFound)
        ));
        let user = s
            .create_user_with(new_user("Ada@Example.com"), signed_in(ada()))
            .await
            .unwrap();
        let found = s.find_external_user(&ada()).await.unwrap();
        assert_eq!(found.user, user);
        assert_eq!(found.last_seen_at, Some(at(Duration::ZERO)));

        // A subject that is a user already creates no second one.
        let taken = s
            .create_user_with(new_user("ada2@example.com"), signed_in(ada()))
            .await;
        assert!(matches!(taken, Err(StoreError::ExternalIdentityTaken)));
        let taken = s
            .create_user_with(new_user("ada@example.com"), signed_in(subject("other")))
            .await;
        assert!(matches!(taken, Err(StoreError::LoginTaken)));
        for table in ["user", "user_credential", "user_external_identity"] {
            assert_eq!(count(&db, table).await, 1, "{table}");
        }

        // A link is one per issuer and user.
        let at_zero = at(Duration::ZERO);
        s.create_user(new_user("bob@example.com")).await.unwrap();
        for (login, external) in [
            ("bob@example.com", ada()),
            ("ada@example.com", subject("other")),
        ] {
            assert!(matches!(
                s.link_external_identity(login, &external, at_zero).await,
                Err(StoreError::ExternalIdentityTaken)
            ));
        }
        assert!(matches!(
            s.link_external_identity("nobody@example.com", &subject("n"), at_zero)
                .await,
            Err(StoreError::NotFound)
        ));
        let (b1, b2) = (subject("b1"), subject("b2"));
        let (first, second) = tokio::join!(
            s.link_external_identity("BOB@example.com", &b1, at_zero),
            s.link_external_identity("bob@example.com", &b2, at_zero),
        );
        assert_eq!(
            usize::from(first.is_ok()) + usize::from(second.is_ok()),
            1,
            "{first:?} {second:?}"
        );
        assert_eq!(count(&db, "user_external_identity").await, 2);

        // lastSeenAt is written when it is stale.
        s.touch_external_identity(&ada(), at(MINUTE), at_zero)
            .await
            .unwrap();
        let seen = s.find_external_user(&ada()).await.unwrap().last_seen_at;
        assert_eq!(seen, Some(at_zero));
        s.touch_external_identity(&ada(), at(10 * MINUTE), at(5 * MINUTE))
            .await
            .unwrap();
        let seen = s.find_external_user(&ada()).await.unwrap().last_seen_at;
        assert_eq!(seen, Some(at(10 * MINUTE)));

        assert_eq!(
            s.rename_user(&user.id, "Ada King").await.unwrap(),
            "Ada King"
        );
        assert_eq!(s.get_user(&user.id).await.unwrap().name, "Ada King");
        assert!(matches!(
            s.rename_user(&user.id, "A").await,
            Err(StoreError::InvalidName { .. })
        ));

        // A store without the table refuses, and so does a service.
        let without = Arc::new(db.store(&support::descriptor(|_| {})));
        assert!(matches!(
            without.find_external_user(&ada()).await,
            Err(StoreError::NoExternalIdentities)
        ));
        let service = Service::new(without, Config::default())
            .unwrap()
            .with_external_sign_in(Arc::new(
                OidcSignIn::new(&config(), verifier(None)).unwrap(),
            ));
        assert!(service
            .unwrap_err()
            .to_string()
            .contains("UserExternalIdentity"));
        db.close().await;
    }
}

struct Key {
    pair: EcdsaKeyPair,
    jwk: Value,
}

fn encode(bytes: &[u8]) -> String {
    URL_SAFE_NO_PAD.encode(bytes)
}

fn key() -> &'static Key {
    static KEY: std::sync::OnceLock<Key> = std::sync::OnceLock::new();
    KEY.get_or_init(|| {
        let pkcs8 =
            EcdsaKeyPair::generate_pkcs8(&ECDSA_P256_SHA256_FIXED_SIGNING, &SystemRandom::new())
                .unwrap();
        let pair =
            EcdsaKeyPair::from_pkcs8(&ECDSA_P256_SHA256_FIXED_SIGNING, pkcs8.as_ref()).unwrap();
        let point = pair.public_key().as_ref();
        let jwk = json!({
            "kty": "EC", "crv": "P-256", "kid": "k1", "use": "sig", "alg": "ES256",
            "x": encode(&point[1..33]), "y": encode(&point[33..65]),
        });
        Key { pair, jwk }
    })
}

fn sign(typ: &str, payload: &Value) -> String {
    let header = json!({"alg": "ES256", "typ": typ, "kid": "k1"});
    let input = format!(
        "{}.{}",
        encode(header.to_string().as_bytes()),
        encode(payload.to_string().as_bytes())
    );
    let signature = key()
        .pair
        .sign(&SystemRandom::new(), input.as_bytes())
        .unwrap();
    format!("{input}.{}", encode(signature.as_ref()))
}

struct Keys;

#[async_trait]
impl KeyFetcher for Keys {
    async fn fetch(&self, _url: &str, _bearer: Option<&str>) -> Result<Vec<u8>, String> {
        Ok(json!({"keys": [key().jwk]}).to_string().into_bytes())
    }
}

type TestClock = Arc<Mutex<SystemTime>>;

fn config() -> OidcConfig {
    OidcConfig {
        issuer_url: ISSUER.to_owned(),
        client_id: CLIENT_ID.to_owned(),
        session_secret: Some(SESSION_SECRET.to_owned()),
        redirect_uri: Some("https://api.example.com/sso/callback".to_owned()),
        ..OidcConfig::default()
    }
}

fn verifier(clock: Option<TestClock>) -> Arc<OidcVerifier> {
    let verifier = OidcVerifier::new(config())
        .unwrap()
        .with_key_fetcher(Arc::new(Keys));
    Arc::new(match clock {
        Some(clock) => verifier.with_clock(Arc::new(move || *clock.lock().unwrap())),
        None => verifier,
    })
}

struct Harness {
    db: TestDb,
    store: Arc<SqlStore>,
    service: Arc<Service>,
    router: Router,
    verifier: Arc<OidcVerifier>,
    clock: TestClock,
}

struct Reply {
    status: u16,
    body: Value,
    cookies: Vec<String>,
}

async fn send(router: &Router, method: &str, path: &str, headers: &[(&str, &str)]) -> Reply {
    let mut request = Request::builder()
        .method(method)
        .uri(path)
        .header("host", "api.example.com");
    for (name, value) in headers {
        request = request.header(*name, *value);
    }
    let response = router
        .clone()
        .oneshot(request.body(Body::empty()).unwrap())
        .await
        .unwrap();
    let (parts, body) = response.into_parts();
    let bytes = axum::body::to_bytes(body, usize::MAX).await.unwrap();
    Reply {
        status: parts.status.as_u16(),
        body: serde_json::from_slice(&bytes).unwrap_or(Value::Null),
        cookies: parts
            .headers
            .get_all("set-cookie")
            .iter()
            .chain(parts.headers.get_all("location"))
            .map(|v| v.to_str().unwrap().to_owned())
            .collect(),
    }
}

fn harness(db: TestDb, link_by_email: bool) -> Harness {
    harness_over(db, &support::descriptor(with_external), link_by_email)
}

fn harness_over(db: TestDb, descriptor: &str, link_by_email: bool) -> Harness {
    let store = Arc::new(db.store(descriptor));
    let clock: TestClock = Arc::new(Mutex::new(at(Duration::ZERO)));
    let verifier = verifier(Some(Arc::clone(&clock)));
    let ticks = Arc::clone(&clock);
    let sign_in = OidcSignIn::new(&config(), Arc::clone(&verifier))
        .unwrap()
        .with_link_by_email(link_by_email);
    let config =
        r#"{"password": {"argon2": {"memoryKiB": 64, "iterations": 1, "parallelism": 1}}}"#;
    let service = Arc::new(
        Service::new(store.clone(), Config::parse(config.as_bytes()).unwrap())
            .unwrap()
            .with_external_sign_in(Arc::new(sign_in))
            .unwrap()
            .with_clock(Arc::new(move || *ticks.lock().unwrap())),
    );
    let router = service
        .router(
            Some(&UserSessions {
                no_login: true,
                ..UserSessions::default()
            }),
            Some(&UserAdministration::default()),
        )
        .layer(axum::middleware::from_fn(request_ids));
    Harness {
        db,
        store,
        service,
        router,
        verifier,
        clock,
    }
}

/// `base` with the members of `claims`, a null one removed.
fn merged(mut base: Value, claims: &Value) -> Value {
    for (name, value) in claims.as_object().unwrap() {
        if value.is_null() {
            base.as_object_mut().unwrap().remove(name);
        } else {
            base[name] = value.clone();
        }
    }
    base
}

impl Harness {
    fn seconds(&self) -> u64 {
        let now = *self.clock.lock().unwrap();
        now.duration_since(UNIX_EPOCH).unwrap().as_secs()
    }

    fn go(&self, to: Duration) {
        *self.clock.lock().unwrap() = at(to);
    }

    fn token(&self, claims: &Value) -> String {
        let iat = self.seconds();
        let base = json!({
            "iss": ISSUER, "aud": CLIENT_ID, "sub": "sub-ada", "iat": iat, "exp": iat + 3600,
            "permissions": ["identity.users.read"], "roles": [],
            "email": "ada@example.com", "name": "Ada Lovelace",
        });
        sign("at+jwt", &merged(base, claims))
    }

    fn id_token(&self, claims: &Value) -> String {
        let iat = self.seconds();
        let base = json!({
            "iss": ISSUER, "aud": CLIENT_ID, "sub": "sub-ada", "iat": iat, "exp": iat + 300,
            "email": "ada@example.com", "name": "Ada Lovelace",
        });
        sign("JWT", &merged(base, claims))
    }

    fn cookie(&self, claims: &Value, id_token: Option<String>) -> String {
        let session = OidcSession {
            access_token: self.token(claims),
            refresh_token: None,
            id_token,
            expires_at: 0,
        };
        let cipher = OidcSessionCipher::new(SESSION_SECRET).unwrap();
        format!("oidc_session={}", cipher.seal(&session).unwrap())
    }

    async fn bearer(&self, claims: Value) -> Reply {
        let header = format!("Bearer {}", self.token(&claims));
        send(
            &self.router,
            "GET",
            "/auth/me",
            &[("authorization", &header)],
        )
        .await
    }

    async fn with_cookie(&self, cookie: &str) -> Reply {
        send(&self.router, "GET", "/auth/me", &[("cookie", cookie)]).await
    }

    async fn users(&self) -> Vec<(String, String)> {
        let users = self.store.list_users().await.unwrap();
        users.into_iter().map(|u| (u.login, u.name)).collect()
    }
}

fn user(reply: &Reply) -> &Value {
    assert_eq!(reply.status, 200, "{}", reply.body);
    &reply.body["data"]["user"]
}

#[track_caller]
fn refused(reply: &Reply, detail: &str) {
    assert_eq!(reply.status, 403, "{}", reply.body);
    let found = reply.body["detail"].as_str().unwrap();
    assert!(found.contains(detail), "{found:?} is not about {detail:?}");
}

fn pairs(users: &[(&str, &str)]) -> Vec<(String, String)> {
    let pair = |(login, name): &(&str, &str)| ((*login).to_owned(), (*name).to_owned());
    users.iter().map(pair).collect()
}

#[tokio::test]
async fn sign_ins() {
    for db in external_databases().await {
        eprintln!("on {}", db.name);
        let h = harness(db, false);

        // The first sign-in creates the user, whose id is the subject and
        // whose permissions are the token's.
        let me = h.bearer(json!({})).await;
        let listed = h.store.list_users().await.unwrap();
        assert_eq!(
            user(&me),
            &json!({"id": listed[0].id, "login": "ada@example.com", "name": "Ada Lovelace"})
        );
        assert_eq!(
            me.body["data"]["permissions"],
            json!(["identity.users.read"])
        );
        let old = h.token(&json!({}));

        // A later one writes a changed address and name; an older token
        // does not put them back.
        h.go(MINUTE);
        let changed = h
            .bearer(json!({"email": "ada.king@example.com", "name": "Ada King"}))
            .await;
        assert_eq!(
            user(&changed),
            &json!({"id": listed[0].id, "login": "ada.king@example.com", "name": "Ada King"})
        );
        let header = format!("Bearer {old}");
        let stale = send(&h.router, "GET", "/auth/me", &[("authorization", &header)]).await;
        assert_eq!(user(&stale)["login"], "ada.king@example.com");
        assert_eq!(
            h.users().await,
            pairs(&[("ada.king@example.com", "Ada King")])
        );

        // An address that is another user's login is left.
        h.bearer(json!({"sub": "sub-bob", "email": "bob@example.com", "name": "B"}))
            .await;
        for _ in 0..2 {
            let kept = h
                .bearer(json!({"email": "bob@example.com", "name": "Ada King"}))
                .await;
            assert_eq!(user(&kept)["login"], "ada.king@example.com");
        }
        assert_eq!(
            h.users().await,
            pairs(&[
                ("ada.king@example.com", "Ada King"),
                ("bob@example.com", "bob@example.com")
            ])
        );

        // lastSeenAt is written every few minutes.
        let seen = || async {
            h.store
                .find_external_user(&ada())
                .await
                .unwrap()
                .last_seen_at
        };
        h.go(4 * MINUTE);
        h.bearer(json!({"email": null, "name": null})).await;
        assert_eq!(seen().await, Some(at(Duration::ZERO)));
        h.go(6 * MINUTE);
        h.bearer(json!({"email": null, "name": null})).await;
        assert_eq!(seen().await, Some(at(6 * MINUTE)));

        // A disabled user is refused at their next request, by token and
        // by cookie.
        let cookie = h.cookie(&json!({}), None);
        assert_eq!(h.with_cookie(&cookie).await.status, 200);
        h.store
            .set_disabled(&listed[0].id, true, at(6 * MINUTE))
            .await
            .unwrap();
        refused(&h.bearer(json!({})).await, "The user is disabled");
        let by_cookie = h.with_cookie(&cookie).await;
        refused(&by_cookie, "The user is disabled");
        assert!(by_cookie.cookies.is_empty(), "the refusal set a cookie");
        h.db.close().await;
    }
}

#[tokio::test]
async fn refused_sign_ins_create_no_one() {
    for db in external_databases().await {
        eprintln!("on {}", db.name);
        let h = harness(db, false);
        for email in [json!(null), json!(""), json!("not an address"), json!(7)] {
            refused(&h.bearer(json!({"email": email})).await, "email");
        }
        for client in [
            json!({"sub": CLIENT_ID, "client_id": CLIENT_ID}),
            json!({"sub": "svc", "azp": "svc"}),
        ] {
            refused(&h.bearer(client).await, "client");
        }
        assert!(h.users().await.is_empty());

        // An address that is a user's login already.
        h.store
            .create_user(new_user("ada@example.com"))
            .await
            .unwrap();
        refused(
            &h.bearer(json!({"email_verified": true})).await,
            "not linked",
        );
        assert_eq!(count(&h.db, "user").await, 1);
        assert_eq!(count(&h.db, "user_external_identity").await, 0);

        // A session of the service's own is no credential of the API's.
        let token = encode(&[7; 32]);
        let users = h.store.list_users().await.unwrap();
        h.store
            .create_session(NewSession {
                user_id: users[0].id.clone(),
                token_hash: superschematic_http_runtime::identity::hash_token(&token),
                created_at: at(Duration::ZERO),
                expires_at: at(60 * MINUTE),
            })
            .await
            .unwrap();
        let header = format!("Bearer {token}");
        let own = send(&h.router, "GET", "/auth/me", &[("authorization", &header)]).await;
        assert_eq!(own.status, 401);
        let direct = h
            .service
            .authenticate_token(&token, Transport::Bearer)
            .await;
        assert_eq!(direct.unwrap_err().status.as_u16(), 401);
        assert_eq!(
            send(&h.router, "GET", "/auth/me", &[]).await.status,
            401,
            "no credential"
        );
        h.db.close().await;
    }
}

#[tokio::test]
async fn link_by_email_links_a_verified_address_alone() {
    for db in external_databases().await {
        eprintln!("on {}", db.name);
        let h = harness(db, true);
        let existing = h
            .store
            .create_user(new_user("ada@example.com"))
            .await
            .unwrap();
        for verified in [json!(null), json!(false), json!("true"), json!(1)] {
            refused(
                &h.bearer(json!({"email_verified": verified})).await,
                "not linked",
            );
        }
        assert_eq!(count(&h.db, "user_external_identity").await, 0);
        let linked = h.bearer(json!({"email_verified": true})).await;
        assert_eq!(user(&linked)["id"], existing.id);
        // Another subject with the same address is not the same person.
        let other = h
            .bearer(json!({"sub": "sub-other", "email_verified": true}))
            .await;
        refused(&other, "not linked");
        assert_eq!(count(&h.db, "user").await, 1);
        assert_eq!(count(&h.db, "user_external_identity").await, 1);
        h.db.close().await;
    }
}

#[tokio::test]
async fn first_sign_ins_at_once_make_one_user() {
    for db in external_databases().await {
        eprintln!("on {}", db.name);
        let h = harness(db, false);
        let (a, b, c, d) = tokio::join!(
            h.bearer(json!({})),
            h.bearer(json!({})),
            h.bearer(json!({"email": "ada2@example.com"})),
            h.bearer(json!({"email": "ada3@example.com"})),
        );
        let id = user(&a)["id"].clone();
        for reply in [&b, &c, &d] {
            assert_eq!(user(reply)["id"], id);
        }
        assert_eq!(count(&h.db, "user").await, 1);
        assert_eq!(count(&h.db, "user_external_identity").await, 1);
        h.db.close().await;
    }
}

fn external_sqlite() -> TestDb {
    let ddl = format!("{}\n{SQLITE_TABLE}", fixture("sqlite/create.sql"));
    sqlite_with(&ddl)
}

#[tokio::test]
async fn the_principal_carries_the_tokens_claims() {
    let h = harness(external_sqlite(), false);
    let authenticator = IdentityAuthenticator::new(Arc::clone(&h.service));
    let token = h.token(&json!({"grant": "g-1"}));
    let (parts, ()) = Request::builder()
        .uri("/orders")
        .header("host", "api.example.com")
        .header("authorization", format!("Bearer {token}"))
        .body(())
        .unwrap()
        .into_parts();
    let principal = authenticator.authenticate(&parts).await.unwrap().unwrap();
    let users = h.store.list_users().await.unwrap();
    assert_eq!(principal.subject, users[0].id);
    assert_eq!(principal.kind, PrincipalKind::User);
    assert_eq!(principal.permissions, ["identity.users.read"]);
    assert_eq!(principal.claims["sub"], "sub-ada");
    assert_eq!(
        principal.claims["localUser"],
        json!({"login": "ada@example.com", "name": "Ada Lovelace", "transport": "bearer"})
    );
    let credential = principal.credential.clone().unwrap();
    assert_eq!(credential.kind, CredentialKind::OAuth);
    assert_eq!(credential.id, "g-1");

    // A page or a task reads the caller back from it.
    let caller = IdentityPrincipal::from_principal(&principal).unwrap();
    assert_eq!(caller.login, "ada@example.com");
    assert_eq!(caller.external.as_ref().unwrap().claims["sub"], "sub-ada");
    assert_eq!(caller.to_principal(), principal);
}

#[tokio::test]
async fn the_session_cookie() {
    let h = harness(external_sqlite(), false);
    let cookie = h.cookie(&json!({}), None);
    let cross = send(
        &h.router,
        "POST",
        "/auth/admin/roles",
        &[
            ("cookie", &cookie),
            ("origin", "https://evil.example.com"),
            ("sec-fetch-site", "cross-site"),
        ],
    )
    .await;
    assert_eq!(cross.status, 403);
    assert_eq!(cross.body["code"], "cross_origin");
    assert!(h.users().await.is_empty(), "the refused write read on");

    // The ID token gives an address the access token lacks, when it is the
    // same person's and still good.
    let bare = json!({"email": null, "name": null});
    for id in [
        json!({"sub": "sub-other"}),
        json!({"exp": h.seconds() - 600}),
    ] {
        let cookie = h.cookie(&bare, Some(h.id_token(&id)));
        refused(&h.with_cookie(&cookie).await, "no email claim");
    }
    let cookie = h.cookie(&bare, Some(h.id_token(&json!({}))));
    assert_eq!(
        user(&h.with_cookie(&cookie).await)["login"],
        "ada@example.com"
    );
}

/// A token endpoint that answers `claims`' token, with an ID token holding
/// the nonce the last login was given.
struct Tokens {
    access_token: String,
    id_claims: Value,
    nonce: Arc<Mutex<String>>,
}

#[async_trait]
impl OidcTokenClient for Tokens {
    async fn exchange_token(
        &self,
        _token_url: &str,
        _basic_auth: Option<&str>,
        _form: &[(String, String)],
    ) -> Result<TokenResponse, String> {
        let nonce = self.nonce.lock().unwrap().clone();
        let id = merged(self.id_claims.clone(), &json!({"nonce": nonce}));
        Ok(TokenResponse {
            access_token: self.access_token.clone(),
            refresh_token: Some("r1".to_owned()),
            id_token: Some(sign("JWT", &id)),
            expires_in: None,
        })
    }

    async fn revoke_token(
        &self,
        _revoke_url: &str,
        _basic_auth: Option<&str>,
        _form: &[(String, String)],
    ) -> Result<(), String> {
        Ok(())
    }
}

fn query<'a>(url: &'a str, name: &str) -> &'a str {
    let (_, rest) = url.split_once(&format!("{name}=")).unwrap();
    rest.split('&').next().unwrap()
}

/// Signs in through the BFF routes, and answers the callback's reply.
async fn bff_sign_in(app: &Router, nonce: &Mutex<String>) -> Reply {
    let login = send(app, "GET", "/login", &[]).await;
    let location = login.cookies.last().unwrap();
    *nonce.lock().unwrap() = query(location, "nonce").to_owned();
    let path = format!("/callback?code=c&state={}", query(location, "state"));
    let cookie = login.cookies[0].split(';').next().unwrap();
    send(app, "GET", &path, &[("cookie", cookie)]).await
}

fn bff(h: &Harness, claims: &Value) -> (Router, Arc<Mutex<String>>) {
    let nonce = Arc::new(Mutex::new(String::new()));
    let clock = Arc::clone(&h.clock);
    let now = h.seconds();
    let tokens = Tokens {
        access_token: h.token(claims),
        id_claims: json!({"iss": ISSUER, "aud": CLIENT_ID, "sub": "sub-ada", "iat": now, "exp": now + 300}),
        nonce: Arc::clone(&nonce),
    };
    let bff = OidcBff::new(config(), Arc::clone(&h.verifier), Arc::new(tokens))
        .unwrap()
        .with_clock(Arc::new(move || *clock.lock().unwrap()))
        .with_users(Arc::clone(h.service.external_users().unwrap()));
    (oidc_router(Arc::new(bff)), nonce)
}

fn session_cookie(reply: &Reply) -> Option<&str> {
    let pair = |c: &'_ String| c.starts_with("oidc_session=v1.");
    let found = reply.cookies.iter().find(|c| pair(c))?;
    found.split(';').next()
}

#[tokio::test]
async fn the_bff_routes_sign_the_user_in() {
    let h = harness(external_sqlite(), false);
    let (app, nonce) = bff(&h, &json!({}));
    let callback = bff_sign_in(&app, &nonce).await;
    assert_eq!(callback.status, 302, "{}", callback.body);
    let id = h.store.list_users().await.unwrap()[0].id.clone();
    let cookie = session_cookie(&callback).unwrap();
    assert_eq!(user(&h.with_cookie(cookie).await)["id"], id);
    for (method, path) in [("GET", "/me"), ("POST", "/refresh")] {
        let reply = send(&app, method, path, &[("cookie", cookie)]).await;
        assert_eq!(reply.status, 200, "{path}: {}", reply.body);
        assert_eq!(reply.body["user"]["id"], id, "{path}");
        assert_eq!(reply.body["user"]["sub"], "sub-ada", "{path}");
    }
    h.store
        .set_disabled(&id, true, at(Duration::ZERO))
        .await
        .unwrap();
    for (method, path) in [("GET", "/me"), ("POST", "/refresh")] {
        let reply = send(&app, method, path, &[("cookie", cookie)]).await;
        assert_eq!(reply.status, 403, "{path}: {}", reply.body);
        assert_eq!(reply.body["error"], "access_denied", "{path}");
    }
    let again = bff_sign_in(&app, &nonce).await;
    assert_eq!(again.status, 403);
    assert!(session_cookie(&again).is_none());

    // A sign-in the service refuses sets no cookie.
    let h = harness(external_sqlite(), false);
    let (app, nonce) = bff(&h, &json!({"email": null}));
    let callback = bff_sign_in(&app, &nonce).await;
    assert_eq!(callback.status, 403);
    assert_eq!(callback.body["error"], "access_denied");
    assert!(session_cookie(&callback).is_none());
    assert!(h.users().await.is_empty());
}

#[tokio::test]
async fn a_tenants_requests_need_a_membership() {
    use superschematic_http_runtime::tenancy::TenantContext;
    const TENANT: &str = "11111111-1111-4111-8111-111111111111";
    let ddl = format!(
        r#"{}
        {SQLITE_TABLE}
        CREATE TABLE "tenant" ("id" TEXT PRIMARY KEY);
        CREATE TABLE "membership" ("id" TEXT PRIMARY KEY, "tenant_id" TEXT NOT NULL, "user_id" TEXT NOT NULL, "created_at" TEXT, "revoked_at" TEXT);
        INSERT INTO "tenant" VALUES ('{TENANT}');"#,
        fixture("sqlite/create.sql")
    );
    let db = sqlite_with(&ddl);
    let store = Arc::new(db.store(&support::descriptor(|d| {
        with_external(d);
        d["tenancy"] = json!({
            "tenantTable": "tenant",
            "tenantKey": "id",
            "members": {
                "table": "membership",
                "columns": {"id": "id", "tenant": "tenant_id", "user": "user_id", "createdAt": "created_at", "revokedAt": "revoked_at"},
            },
        });
    })));
    let clock: TestClock = Arc::new(Mutex::new(at(Duration::ZERO)));
    let h = harness(external_sqlite(), false);
    let sign_in = OidcSignIn::new(&config(), verifier(Some(clock))).unwrap();
    let service = Service::new(store, Config::default())
        .unwrap()
        .with_external_sign_in(Arc::new(sign_in))
        .unwrap();
    let mut headers = http::HeaderMap::new();
    let token = h.token(&json!({}));
    headers.insert("authorization", format!("Bearer {token}").parse().unwrap());
    let tenant = TenantContext::for_test(TENANT, None);
    let call = |tenant| {
        service.authenticate_head_in_tenant(
            &http::Method::GET,
            b"api.example.com",
            &headers,
            tenant,
        )
    };
    let outside = call(None).await.unwrap().unwrap();
    assert_eq!(call(Some(&tenant)).await.unwrap_err().status.as_u16(), 403);
    db.client
        .execute(
            &format!(
                r#"INSERT INTO "membership" SELECT 'm1', '{TENANT}', "id", 'now', NULL FROM "user""#
            ),
            &[],
        )
        .await
        .unwrap();
    let inside = call(Some(&tenant)).await.unwrap().unwrap();
    assert_eq!(inside.id, outside.id);
}

/// `IdentitySessions`, over which the sign-in routes of a project that keeps
/// the built-in sessions find a user by their address and start a session.
/// A login's channel identity that is a tenant's row (#923): a first sign-in
/// in no tenant is refused and creates no one, and a changed address waits
/// for the person's next request in a tenant.
#[tokio::test]
async fn a_tenants_login_identity_waits_for_a_tenant() {
    let ddl = format!(
        r#"{}
{SQLITE_TABLE}
CREATE TABLE "channel_identity" ("id" TEXT DEFAULT (lower(hex(randomblob(16)))) NOT NULL PRIMARY KEY, "tenant_id" TEXT NOT NULL, "kind" TEXT NOT NULL, "address" TEXT NOT NULL, "principal_kind" TEXT NOT NULL, "principal" TEXT NOT NULL, "trust" TEXT NOT NULL, "verified_at" TEXT, "created_at" TEXT NOT NULL, "revoked_at" TEXT);"#,
        fixture("sqlite/create.sql")
    );
    let descriptor = support::descriptor(|d| {
        with_external(d);
        d["channelIdentity"] = json!({
            "table": "channel_identity",
            "columns": {
                "id": "id", "kind": "kind", "address": "address",
                "principalKind": "principal_kind", "principal": "principal",
                "trust": "trust", "verifiedAt": "verified_at",
                "createdAt": "created_at", "revokedAt": "revoked_at",
                "tenant": "tenant_id"
            }
        });
    });
    let h = harness_over(sqlite_with(&ddl), &descriptor, false);
    let tenant = || TenantContext::for_test("tenant-1", None);

    refused(&h.bearer(json!({})).await, "Tenant context required");
    assert_eq!(count(&h.db, "user").await, 0);
    let me = scope_tenant(tenant(), h.bearer(json!({}))).await;
    assert_eq!(user(&me)["login"], "ada@example.com");

    h.go(MINUTE);
    let changed = json!({"email": "ada.king@example.com"});
    let kept = h.bearer(changed.clone()).await;
    assert_eq!(user(&kept)["login"], "ada@example.com");
    let me = scope_tenant(tenant(), h.bearer(changed)).await;
    assert_eq!(user(&me)["login"], "ada.king@example.com");
    h.db.close().await;
}

#[tokio::test]
async fn sign_in_routes_start_a_session_of_the_service() {
    for db in databases().await {
        let store = Arc::new(db.store(&support::descriptor(|_| {})));
        let service = Arc::new(
            Service::new(store.clone(), Config::default())
                .unwrap()
                .without_passwords(),
        );
        let ada = store
            .create_user(new_user("ada@example.com"))
            .await
            .unwrap();
        let gone = store
            .create_user(new_user("gone@example.com"))
            .await
            .unwrap();
        store
            .set_disabled(&gone.id, true, at(Duration::ZERO))
            .await
            .unwrap();
        let waits = NewUserGrants {
            pending: true,
            ..NewUserGrants::default()
        };
        let waiting = store
            .create_user_with(new_user("waits@example.com"), waits)
            .await
            .unwrap();

        let sessions: Arc<dyn OidcSessions> = Arc::new(IdentitySessions(Arc::clone(&service)));
        for (login, expected) in [
            ("ada@example.com", Some(ada.id.clone())),
            ("nobody@example.com", None),
            ("gone@example.com", Some(gone.id.clone())),
            ("waits@example.com", Some(waiting.id.clone())),
            ("not an address", None),
        ] {
            let found = sessions.find_user(login).await.unwrap();
            assert_eq!(found, expected, "{}: {login}", db.name);
        }

        for refused in [&gone.id, &waiting.id] {
            let err = sessions.start_session(refused).await.unwrap_err();
            assert_eq!(err.status, StatusCode::FORBIDDEN, "{}", db.name);
        }
        let set_cookie = sessions.start_session(&ada.id).await.unwrap();
        assert!(set_cookie.contains("HttpOnly"), "{set_cookie}");
        let request = Request::get("https://app.example.com/api/me")
            .header("cookie", set_cookie.split(';').next().unwrap())
            .body(())
            .unwrap();
        let (parts, ()) = request.into_parts();
        let caller = service.authenticate(&parts).await.unwrap().unwrap();
        assert_eq!(caller.id, ada.id);
        db.close().await;
    }
}
