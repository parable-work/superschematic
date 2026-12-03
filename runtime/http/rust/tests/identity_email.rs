//! A login that is an email address as its user's email channel identity
//! (#815), on SQLite always and on Postgres with the `identity-postgres`
//! feature and `SUPERSCHEMATIC_IDENTITY_TEST_DATABASE_URL`: register and
//! createUser write it unverified, or entered under emailConfirmation
//! "trusted"; a sign-in writes it for a user who has none; and the email
//! confirmation routes send and check a code through a verifier, here a
//! fake that stands for the notifier.

mod support;

use std::sync::{Arc, Mutex};
use std::time::Duration;

use async_trait::async_trait;
use axum::body::Body;
use axum::Router;
use http::{Method, Request, StatusCode};
use serde_json::{json, Value};
use superschematic_http_runtime::identity::{
    api_key_hint, hash_token, login_address, new_api_key, parse_uuid, Client, Config, Dialect,
    EmailConfirmation, EmailVerifier, LoginIdentityTrust, NewApiKey, NewUser, NewUserGrants,
    Service, SqlStore, SqlValue, Store, UserSessions, CODE_FORBIDDEN,
};
use support::{at, databases, TestDb};
use tower::ServiceExt;

const TEST_CONFIG: &str =
    r#"{"password": {"argon2": {"memoryKiB": 64, "iterations": 1, "parallelism": 1}}}"#;
const PASSWORD: &str = "user password";
const CODE: &str = "123456";

type BoxError = Box<dyn std::error::Error + Send + Sync>;

/// The fixture's descriptor with the channel identity table (#815).
fn descriptor() -> String {
    support::descriptor(|d| {
        d["channelIdentity"] = json!({
            "table": "channel_identity",
            "columns": {
                "id": "id", "kind": "kind", "address": "address",
                "principalKind": "principal_kind", "principal": "principal",
                "trust": "trust", "verifiedAt": "verified_at",
                "createdAt": "created_at", "revokedAt": "revoked_at"
            }
        });
    })
}

/// The table the loader gives a `@channelIdentities` class, in the
/// database's dialect.
async fn add_identity_table(db: &TestDb) {
    let ddl = match db.client.dialect() {
        Dialect::Sqlite => {
            r#"CREATE TABLE "channel_identity" ("id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL PRIMARY KEY, "kind" TEXT NOT NULL, "address" TEXT NOT NULL, "principal_kind" TEXT DEFAULT 'user' NOT NULL, "principal_table" TEXT, "principal" TEXT NOT NULL, "trust" TEXT DEFAULT 'unverified' NOT NULL, "verified_at" TEXT, "code_hash" TEXT, "code_purpose" TEXT, "code_expires_at" TEXT, "code_attempts" INTEGER DEFAULT 0 NOT NULL, "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, "revoked_at" TEXT, "opted_out_at" TEXT)"#
        }
        Dialect::Postgres => {
            "CREATE TABLE channel_identity (id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY, kind TEXT NOT NULL, address TEXT NOT NULL, principal_kind TEXT DEFAULT 'user' NOT NULL, principal_table TEXT, principal UUID NOT NULL, trust TEXT DEFAULT 'unverified' NOT NULL, verified_at TIMESTAMPTZ, code_hash TEXT, code_purpose TEXT, code_expires_at TIMESTAMPTZ, code_attempts BIGINT DEFAULT 0 NOT NULL, created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL, revoked_at TIMESTAMPTZ, opted_out_at TIMESTAMPTZ)"
        }
    };
    db.client.execute(ddl, &[]).await.unwrap();
}

/// The rows of the channel identity table: address, principal (as the
/// user id's wire form compares), trust, and whether verifiedAt is set.
async fn identities(db: &TestDb) -> Vec<(String, String, String, bool)> {
    let query = match db.client.dialect() {
        Dialect::Sqlite => "SELECT address, principal, trust, verified_at IS NOT NULL FROM channel_identity WHERE revoked_at IS NULL ORDER BY address",
        Dialect::Postgres => "SELECT address, principal::text, trust, (verified_at IS NOT NULL)::text FROM channel_identity WHERE revoked_at IS NULL ORDER BY address",
    };
    let text = |v: &SqlValue| match v {
        SqlValue::Text(s) => s.clone(),
        SqlValue::Int(n) => n.to_string(),
        SqlValue::Bool(b) => b.to_string(),
        other => format!("{other:?}"),
    };
    db.client
        .query(query, &[])
        .await
        .unwrap()
        .iter()
        .map(|row| {
            let principal = parse_uuid(&text(&row[1]))
                .map(superschematic_http_runtime::identity::uuid_to_base62)
                .unwrap_or_default();
            let verified = matches!(text(&row[3]).as_str(), "1" | "true");
            (text(&row[0]), principal, text(&row[2]), verified)
        })
        .collect()
}

/// A verifier that stands for the notifier: it records the identities it
/// sent a code to, and confirms CODE by writing the row verified, as
/// `checkCode` does.
struct FakeVerifier {
    client: Arc<dyn Client>,
    sent: Mutex<Vec<String>>,
}

#[async_trait]
impl EmailVerifier for FakeVerifier {
    async fn start_verification(&self, identity: &str) -> Result<(), BoxError> {
        self.sent.lock().unwrap().push(identity.to_owned());
        Ok(())
    }

    async fn confirm_identity(&self, identity: &str, code: &str) -> Result<bool, BoxError> {
        if code != CODE {
            return Ok(false);
        }
        let id = parse_uuid(identity).unwrap().hyphenated().to_string();
        let sql = match self.client.dialect() {
            Dialect::Sqlite => "UPDATE channel_identity SET trust = 'verified' WHERE id = ?",
            Dialect::Postgres => {
                "UPDATE channel_identity SET trust = 'verified' WHERE id = $1::uuid"
            }
        };
        self.client.execute(sql, &[SqlValue::Text(id)]).await?;
        Ok(true)
    }
}

struct Harness {
    db: TestDb,
    store: Arc<SqlStore>,
    service: Arc<Service>,
    verifier: Arc<FakeVerifier>,
    router: Router,
}

async fn harness(db: TestDb, mode: Option<EmailConfirmation>) -> Harness {
    add_identity_table(&db).await;
    let store = Arc::new(db.store(&descriptor()));
    let config = Config::parse(TEST_CONFIG.as_bytes()).unwrap();
    let verifier = Arc::new(FakeVerifier {
        client: Arc::clone(&db.client),
        sent: Mutex::new(Vec::new()),
    });
    let mut service = Service::new(store.clone(), config)
        .unwrap()
        .with_clock(Arc::new(|| at(Duration::ZERO)))
        .with_verifier(verifier.clone());
    if let Some(mode) = mode {
        service = service.with_email_confirmation(mode);
    }
    let service = Arc::new(service);
    let router = service.router(
        Some(&UserSessions {
            register: true,
            ..UserSessions::default()
        }),
        None,
    );
    Harness {
        db,
        store,
        service,
        verifier,
        router,
    }
}

impl Harness {
    async fn send(
        &self,
        path: &str,
        body: Option<Value>,
        token: Option<&str>,
    ) -> (StatusCode, Value) {
        let mut request = Request::builder()
            .method(Method::POST)
            .uri(path)
            .header("host", "api.example.com");
        if let Some(token) = token {
            request = request.header("authorization", format!("Bearer {token}"));
        }
        let body = body.map_or_else(Body::empty, |b| Body::from(b.to_string()));
        let response = self
            .router
            .clone()
            .oneshot(request.body(body).unwrap())
            .await
            .unwrap();
        let status = response.status();
        let bytes = axum::body::to_bytes(response.into_body(), usize::MAX)
            .await
            .unwrap();
        (
            status,
            serde_json::from_slice(&bytes).unwrap_or(Value::Null),
        )
    }

    /// Registers login and answers the user's id and session token.
    async fn register(&self, login: &str) -> (String, String) {
        let (status, body) = self
            .send(
                "/auth/register",
                Some(json!({"login": login, "password": PASSWORD})),
                None,
            )
            .await;
        assert_eq!(status, StatusCode::OK, "register {login}: {body}");
        (
            body["data"]["user"]["id"].as_str().unwrap().to_owned(),
            body["data"]["token"].as_str().unwrap().to_owned(),
        )
    }
}

/// register writes the login's identity unverified, in the transaction
/// that creates the user, and a taken login writes none.
#[tokio::test]
async fn register_writes_an_unverified_identity() {
    for db in databases().await {
        let h = harness(db, Some(EmailConfirmation::Code)).await;
        let (id, _) = h.register(" Ada@Example.COM ").await;
        assert_eq!(
            identities(&h.db).await,
            [(
                "ada@example.com".to_owned(),
                id.clone(),
                "unverified".to_owned(),
                false
            )],
            "{}",
            h.db.name
        );
        let (status, _) = h
            .send(
                "/auth/register",
                Some(json!({"login": "ada@example.com", "password": PASSWORD})),
                None,
            )
            .await;
        assert_eq!(status, StatusCode::CONFLICT, "{}", h.db.name);
        assert_eq!(identities(&h.db).await.len(), 1, "{}", h.db.name);
        h.db.close().await;
    }
}

/// emailConfirmation "trusted" writes it entered and verified at, for
/// register and an administrator's createUser alike.
#[tokio::test]
async fn trusted_writes_an_entered_identity() {
    for db in databases().await {
        let h = harness(db, Some(EmailConfirmation::Trusted)).await;
        let (id, token) = h.register("grace@example.com").await;
        assert_eq!(
            identities(&h.db).await,
            [(
                "grace@example.com".to_owned(),
                id,
                "entered".to_owned(),
                true
            )],
            "{}",
            h.db.name
        );
        // An entered address is still sent a code, which makes it verified.
        let (status, _) = h.send("/auth/email/code", None, Some(&token)).await;
        assert_eq!(status, StatusCode::OK, "{}", h.db.name);
        assert_eq!(h.verifier.sent.lock().unwrap().len(), 1, "{}", h.db.name);
        h.db.close().await;
    }
}

/// A sign-in writes the identity for a user created before the table was,
/// once; without the descriptor member a store writes none.
#[tokio::test]
async fn sign_in_writes_an_identity_for_a_user_with_none() {
    for db in databases().await {
        let h = harness(db, None).await;
        let hash = superschematic_http_runtime::identity::hash_password(
            PASSWORD,
            h.service.config().argon2_params(),
        )
        .unwrap();
        // A store built from a descriptor before #815 writes no identity.
        let before = h.db.store(&support::descriptor(|_| {}));
        let user = before
            .create_user(NewUser {
                login: "linus@example.com".to_owned(),
                name: String::new(),
                password_hash: hash,
                at: at(Duration::ZERO),
            })
            .await
            .unwrap();
        assert!(identities(&h.db).await.is_empty(), "{}", h.db.name);
        for _ in 0..2 {
            let (status, body) = h
                .send(
                    "/auth/login",
                    Some(json!({"login": "linus@example.com", "password": PASSWORD})),
                    None,
                )
                .await;
            assert_eq!(status, StatusCode::OK, "{}: {body}", h.db.name);
        }
        assert_eq!(
            identities(&h.db).await,
            [(
                "linus@example.com".to_owned(),
                user.id.clone(),
                "unverified".to_owned(),
                false
            )],
            "{}",
            h.db.name
        );
        // The store answers the same row, and none for a store without the
        // table.
        let found = h
            .store
            .login_identity(&user.id, LoginIdentityTrust::Unverified, at(Duration::ZERO))
            .await
            .unwrap()
            .unwrap();
        assert_eq!(
            (found.address.as_str(), found.trust.as_str()),
            ("linus@example.com", "unverified")
        );
        assert!(before
            .login_identity(&user.id, LoginIdentityTrust::Unverified, at(Duration::ZERO))
            .await
            .unwrap()
            .is_none());
        // Without the routes turned on, the session set serves neither.
        let (status, _) = h.send("/auth/email/code", None, None).await;
        assert_eq!(status, StatusCode::NOT_FOUND, "{}", h.db.name);
        h.db.close().await;
    }
}

/// The confirmation routes: a code is sent to an unverified address, a
/// wrong one is 400 on code, the right one verifies it, and a verified
/// address is sent nothing more.
#[tokio::test]
async fn send_and_confirm() {
    for db in databases().await {
        let h = harness(db, Some(EmailConfirmation::Code)).await;
        let (_, token) = h.register("ada@example.com").await;

        let (status, _) = h.send("/auth/email/code", None, None).await;
        assert_eq!(status, StatusCode::UNAUTHORIZED, "{}", h.db.name);

        let (status, body) = h.send("/auth/email/code", None, Some(&token)).await;
        assert_eq!(
            (status, &body["data"]),
            (StatusCode::OK, &json!(true)),
            "{}",
            h.db.name
        );
        assert_eq!(h.verifier.sent.lock().unwrap().len(), 1, "{}", h.db.name);

        let (status, body) = h
            .send(
                "/auth/email/confirm",
                Some(json!({"code": ""})),
                Some(&token),
            )
            .await;
        assert_eq!(status, StatusCode::BAD_REQUEST, "{}: {body}", h.db.name);
        assert_eq!(body["errors"]["code"][0]["validator"], "required", "{body}");

        let (status, body) = h
            .send(
                "/auth/email/confirm",
                Some(json!({"code": "000000"})),
                Some(&token),
            )
            .await;
        assert_eq!(status, StatusCode::BAD_REQUEST, "{}: {body}", h.db.name);
        assert_eq!(body["errors"]["code"][0]["validator"], "invalid", "{body}");

        let (status, body) = h
            .send(
                "/auth/email/confirm",
                Some(json!({"code": CODE})),
                Some(&token),
            )
            .await;
        assert_eq!(
            (status, &body["data"]),
            (StatusCode::OK, &json!(true)),
            "{}",
            h.db.name
        );
        assert_eq!(identities(&h.db).await[0].2, "verified", "{}", h.db.name);

        // Verified: nothing more is sent, and confirming again is true.
        let (status, _) = h.send("/auth/email/code", None, Some(&token)).await;
        assert_eq!(status, StatusCode::OK, "{}", h.db.name);
        assert_eq!(h.verifier.sent.lock().unwrap().len(), 1, "{}", h.db.name);
        let (status, _) = h
            .send(
                "/auth/email/confirm",
                Some(json!({"code": "999999"})),
                Some(&token),
            )
            .await;
        assert_eq!(status, StatusCode::OK, "{}", h.db.name);
        h.db.close().await;
    }
}

/// An API key does not confirm its user's address: 403, as listSessions
/// answers one.
#[tokio::test]
async fn an_api_key_is_refused() {
    for db in databases().await {
        let h = harness(db, Some(EmailConfirmation::Code)).await;
        let (id, _) = h.register("ada@example.com").await;
        let token = new_api_key().unwrap();
        h.store
            .create_api_key(NewApiKey {
                user_id: id,
                name: "ci".to_owned(),
                token_hash: hash_token(&token),
                token_hint: Some(api_key_hint(&token)),
                permissions: None,
                allowed_origins: None,
                allowed_addresses: None,
                created_at: at(Duration::ZERO),
                expires_at: at(Duration::from_secs(3600)),
            })
            .await
            .unwrap();
        for path in ["/auth/email/code", "/auth/email/confirm"] {
            let (status, body) = h
                .send(path, Some(json!({"code": CODE})), Some(&token))
                .await;
            assert_eq!(
                status,
                StatusCode::FORBIDDEN,
                "{} {path}: {body}",
                h.db.name
            );
            assert_eq!(body["code"], CODE_FORBIDDEN);
        }
        assert!(h.verifier.sent.lock().unwrap().is_empty());
        h.db.close().await;
    }
}

/// A store whose descriptor has the table but a login that is no address
/// answers none; the route answers 404.
#[tokio::test]
async fn a_login_with_no_address_has_no_identity() {
    assert_eq!(login_address("admin"), None);
    for db in databases().await {
        let h = harness(db, Some(EmailConfirmation::Code)).await;
        let user = h
            .store
            .create_user_with(
                NewUser {
                    login: "x@example.com".to_owned(),
                    name: String::new(),
                    password_hash: "x".to_owned(),
                    at: at(Duration::ZERO),
                },
                NewUserGrants::default(),
            )
            .await
            .unwrap();
        // Rewrite the login to one with no @, past the scalar.
        let sql = match h.db.client.dialect() {
            Dialect::Sqlite => {
                r#"UPDATE "user" SET email = 'nobody' WHERE email = 'x@example.com'"#
            }
            Dialect::Postgres => {
                r#"UPDATE "user" SET email = 'nobody' WHERE email = 'x@example.com'"#
            }
        };
        h.db.client.execute(sql, &[]).await.unwrap();
        assert!(h
            .store
            .login_identity(&user.id, LoginIdentityTrust::Unverified, at(Duration::ZERO))
            .await
            .unwrap()
            .is_none());
        h.db.close().await;
    }
}
