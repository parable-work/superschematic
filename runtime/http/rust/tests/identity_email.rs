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
    EmailConfirmation, EmailVerifier, LoginIdentityTrust, LoginInput, NewApiKey, NewUser,
    NewUserGrants, RegisterInput, Service, SqlStore, SqlValue, Store, StoreError, UserSessions,
    CODE_CONFLICT, CODE_FORBIDDEN, CODE_NOT_FOUND,
};
use superschematic_http_runtime::tenancy::{scope_tenant, TenantContext};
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
                "createdAt": "created_at", "revokedAt": "revoked_at",
                "loginOwned": "login_owned"
            }
        });
    })
}

/// Legacy descriptor omitting `loginOwned`.
fn legacy_descriptor() -> String {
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
            r#"CREATE TABLE "channel_identity" ("id" TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL PRIMARY KEY, "kind" TEXT NOT NULL, "address" TEXT NOT NULL, "principal_kind" TEXT DEFAULT 'user' NOT NULL, "principal_table" TEXT, "principal" TEXT NOT NULL, "trust" TEXT DEFAULT 'unverified' NOT NULL, "verified_at" TEXT, "code_hash" TEXT, "code_purpose" TEXT, "code_expires_at" TEXT, "code_attempts" INTEGER DEFAULT 0 NOT NULL, "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, "revoked_at" TEXT, "opted_out_at" TEXT, "login_owned" INTEGER DEFAULT 0 NOT NULL)"#
        }
        Dialect::Postgres => {
            "CREATE TABLE channel_identity (id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY, kind TEXT NOT NULL, address TEXT NOT NULL, principal_kind TEXT DEFAULT 'user' NOT NULL, principal_table TEXT, principal UUID NOT NULL, trust TEXT DEFAULT 'unverified' NOT NULL, verified_at TIMESTAMPTZ, code_hash TEXT, code_purpose TEXT, code_expires_at TIMESTAMPTZ, code_attempts BIGINT DEFAULT 0 NOT NULL, created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL, revoked_at TIMESTAMPTZ, opted_out_at TIMESTAMPTZ, login_owned BOOLEAN DEFAULT false NOT NULL)"
        }
    };
    db.client.execute(ddl, &[]).await.unwrap();
}

/// All rows (live and revoked) of the channel identity table:
/// (address, trust, verified, revoked, login_owned).
async fn all_identities(db: &TestDb) -> Vec<(String, String, bool, bool, bool)> {
    let query = match db.client.dialect() {
        Dialect::Sqlite => {
            "SELECT address, trust, verified_at IS NOT NULL, revoked_at IS NOT NULL, login_owned FROM channel_identity ORDER BY address, created_at"
        }
        Dialect::Postgres => {
            "SELECT address, trust, (verified_at IS NOT NULL)::text, (revoked_at IS NOT NULL)::text, login_owned::text FROM channel_identity ORDER BY address, created_at"
        }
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
            let verified = matches!(text(&row[2]).as_str(), "1" | "true");
            let revoked = matches!(text(&row[3]).as_str(), "1" | "true");
            let login_owned = matches!(text(&row[4]).as_str(), "1" | "true");
            (text(&row[0]), text(&row[1]), verified, revoked, login_owned)
        })
        .collect()
}

/// Inserts an app-added (`login_owned = false`) verified email identity row for `user_id`.
async fn add_app_email(db: &TestDb, user_id: &str, address: &str) {
    let principal = parse_uuid(user_id).unwrap().hyphenated().to_string();
    let (sql, args) = match db.client.dialect() {
        Dialect::Sqlite => (
            "INSERT INTO channel_identity (kind, address, principal_kind, principal, trust, verified_at) VALUES (?, ?, ?, ?, ?, ?)",
            vec![
                SqlValue::Text("email".to_owned()),
                SqlValue::Text(address.to_owned()),
                SqlValue::Text("user".to_owned()),
                SqlValue::Text(principal),
                SqlValue::Text("verified".to_owned()),
                SqlValue::Text("2026-10-08T12:00:00.000Z".to_owned()),
            ],
        ),
        Dialect::Postgres => (
            "INSERT INTO channel_identity (kind, address, principal_kind, principal, trust, verified_at) VALUES ($1, $2, $3, $4::uuid, $5, $6)",
            vec![
                SqlValue::Text("email".to_owned()),
                SqlValue::Text(address.to_owned()),
                SqlValue::Text("user".to_owned()),
                SqlValue::Text(principal),
                SqlValue::Text("verified".to_owned()),
                SqlValue::Time(at(Duration::ZERO)),
            ],
        ),
    };
    db.client.execute(sql, &args).await.unwrap();
}

/// The rows of the channel identity table: address, principal (as the
/// user id's wire form compares), trust, and whether verifiedAt is set.
async fn identities(db: &TestDb) -> Vec<(String, String, String, bool)> {
    let query = match db.client.dialect() {
        Dialect::Sqlite => {
            "SELECT address, principal, trust, verified_at IS NOT NULL FROM channel_identity WHERE revoked_at IS NULL ORDER BY address"
        }
        Dialect::Postgres => {
            "SELECT address, principal::text, trust, (verified_at IS NOT NULL)::text FROM channel_identity WHERE revoked_at IS NULL ORDER BY address"
        }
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
    harness_over(db, &descriptor(), mode)
}

fn harness_over(db: TestDb, descriptor: &str, mode: Option<EmailConfirmation>) -> Harness {
    let store = Arc::new(db.store(descriptor));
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

/// `change_login` updates login, revokes old login-owned identity, inserts a
/// new unverified (or entered under trusted) login-owned row, and leaves
/// separate app-added (`login_owned = false`) rows untouched (#815).
#[tokio::test]
async fn change_login_rotates_login_owned_identity_and_preserves_app_added() {
    for db in databases().await {
        let h = harness(db, Some(EmailConfirmation::Code)).await;
        let (ada_id, ada_token) = h.register("ada@example.com").await;
        let (status, _) = h.send("/auth/email/code", None, Some(&ada_token)).await;
        assert_eq!(status, StatusCode::OK, "{}", h.db.name);
        let (status, _) = h
            .send(
                "/auth/email/confirm",
                Some(json!({"code": CODE})),
                Some(&ada_token),
            )
            .await;
        assert_eq!(status, StatusCode::OK, "{}", h.db.name);

        add_app_email(&h.db, &ada_id, "alt@example.com").await;

        let updated = h
            .service
            .change_login(&ada_id, "  Ada2@Example.COM  ")
            .await
            .unwrap();
        assert_eq!(updated.login, "ada2@example.com", "{}", h.db.name);
        assert_eq!(
            h.store.get_user(&ada_id).await.unwrap().login,
            "ada2@example.com",
            "{}",
            h.db.name
        );
        assert_eq!(
            all_identities(&h.db).await,
            vec![
                (
                    "ada2@example.com".to_owned(),
                    "unverified".to_owned(),
                    false,
                    false,
                    true,
                ),
                (
                    "ada@example.com".to_owned(),
                    "verified".to_owned(),
                    false,
                    true,
                    true,
                ),
                (
                    "alt@example.com".to_owned(),
                    "verified".to_owned(),
                    true,
                    false,
                    false,
                ),
            ],
            "{}",
            h.db.name
        );

        // Under "trusted", change_login inserts an entered row with verified_at set.
        let trusted_service = Service::new(
            h.store.clone(),
            Config::parse(TEST_CONFIG.as_bytes()).unwrap(),
        )
        .unwrap()
        .with_clock(Arc::new(|| at(Duration::from_secs(60))))
        .with_email_confirmation(EmailConfirmation::Trusted);
        let updated_trusted = trusted_service
            .change_login(&ada_id, "ada3@example.com")
            .await
            .unwrap();
        assert_eq!(updated_trusted.login, "ada3@example.com", "{}", h.db.name);
        assert_eq!(
            all_identities(&h.db).await,
            vec![
                (
                    "ada2@example.com".to_owned(),
                    "unverified".to_owned(),
                    false,
                    true,
                    true,
                ),
                (
                    "ada3@example.com".to_owned(),
                    "entered".to_owned(),
                    true,
                    false,
                    true,
                ),
                (
                    "ada@example.com".to_owned(),
                    "verified".to_owned(),
                    false,
                    true,
                    true,
                ),
                (
                    "alt@example.com".to_owned(),
                    "verified".to_owned(),
                    true,
                    false,
                    false,
                ),
            ],
            "{}",
            h.db.name
        );
        h.db.close().await;
    }
}

/// Direct DB edit of `users.email` followed by `login()` revokes the stale
/// `login_owned = true` row, inserts the new `unverified` row, and leaves
/// app-added (`login_owned = false`) rows untouched (#815).
#[tokio::test]
async fn direct_db_edit_followed_by_login_revokes_stale_login_owned_row() {
    for db in databases().await {
        let h = harness(db, Some(EmailConfirmation::Code)).await;
        let (ada_id, ada_token) = h.register("ada@example.com").await;
        let _ = h.send("/auth/email/code", None, Some(&ada_token)).await;
        let (status, _) = h
            .send(
                "/auth/email/confirm",
                Some(json!({"code": CODE})),
                Some(&ada_token),
            )
            .await;
        assert_eq!(status, StatusCode::OK, "{}", h.db.name);

        add_app_email(&h.db, &ada_id, "alt@example.com").await;

        let sql =
            r#"UPDATE "user" SET email = 'direct@example.com' WHERE email = 'ada@example.com'"#;
        h.db.client.execute(sql, &[]).await.unwrap();

        let (status, body) = h
            .send(
                "/auth/login",
                Some(json!({"login": "direct@example.com", "password": PASSWORD})),
                None,
            )
            .await;
        assert_eq!(status, StatusCode::OK, "{}: {body}", h.db.name);

        assert_eq!(
            all_identities(&h.db).await,
            vec![
                (
                    "ada@example.com".to_owned(),
                    "verified".to_owned(),
                    false,
                    true,
                    true,
                ),
                (
                    "alt@example.com".to_owned(),
                    "verified".to_owned(),
                    true,
                    false,
                    false,
                ),
                (
                    "direct@example.com".to_owned(),
                    "unverified".to_owned(),
                    false,
                    false,
                    true,
                ),
            ],
            "{}",
            h.db.name
        );
        h.db.close().await;
    }
}

/// `change_login` to the same login is a no-op, conflict fails with 409 and
/// rolls back, unknown user fails with 404, invalid login fails with 400,
/// and a legacy descriptor without `loginOwned` works gracefully (#815).
#[tokio::test]
async fn change_login_noop_conflict_not_found_and_legacy_descriptor() {
    for db in databases().await {
        let h = harness(db, Some(EmailConfirmation::Code)).await;
        let (ada_id, ada_token) = h.register("ada@example.com").await;
        let _ = h.send("/auth/email/code", None, Some(&ada_token)).await;
        let (status, _) = h
            .send(
                "/auth/email/confirm",
                Some(json!({"code": CODE})),
                Some(&ada_token),
            )
            .await;
        assert_eq!(status, StatusCode::OK, "{}", h.db.name);
        let (_, _) = h.register("bob@example.com").await;

        // Same login (case/whitespace variant): idempotent no-op, verified trust intact.
        let same = h
            .service
            .change_login(&ada_id, "  ADA@example.com  ")
            .await
            .unwrap();
        assert_eq!(same.login, "ada@example.com", "{}", h.db.name);
        let ada_rows: Vec<_> = all_identities(&h.db)
            .await
            .into_iter()
            .filter(|(addr, ..)| addr == "ada@example.com")
            .collect();
        assert_eq!(
            ada_rows,
            vec![(
                "ada@example.com".to_owned(),
                "verified".to_owned(),
                false,
                false,
                true,
            )],
            "{}",
            h.db.name
        );

        // Conflict with another user's email: 409 conflict and full rollback.
        let err = h
            .service
            .change_login(&ada_id, "BOB@example.com")
            .await
            .unwrap_err();
        assert_eq!(
            (err.status, err.code.as_str()),
            (StatusCode::CONFLICT, CODE_CONFLICT),
            "{}",
            h.db.name
        );
        assert_eq!(
            h.store.get_user(&ada_id).await.unwrap().login,
            "ada@example.com",
            "{}",
            h.db.name
        );
        let ada_rows: Vec<_> = all_identities(&h.db)
            .await
            .into_iter()
            .filter(|(addr, ..)| addr == "ada@example.com")
            .collect();
        assert_eq!(
            ada_rows,
            vec![(
                "ada@example.com".to_owned(),
                "verified".to_owned(),
                false,
                false,
                true,
            )],
            "{}",
            h.db.name
        );

        // Unknown user: 404 not_found.
        let err = h
            .service
            .change_login("1aB2cD3eF4gH5iJ6kL7mN8", "nobody@example.com")
            .await
            .unwrap_err();
        assert_eq!(
            (err.status, err.code.as_str()),
            (StatusCode::NOT_FOUND, CODE_NOT_FOUND),
            "{}",
            h.db.name
        );

        // Empty or invalid login: 400 bad_request.
        for bad in ["", "not-an-email"] {
            let err = h.service.change_login(&ada_id, bad).await.unwrap_err();
            assert_eq!(err.status, StatusCode::BAD_REQUEST, "{}: {bad}", h.db.name);
        }

        // Legacy descriptor omitting loginOwned works gracefully.
        let legacy_store = Arc::new(h.db.store(&legacy_descriptor()));
        let legacy_service = Service::new(
            legacy_store.clone(),
            Config::parse(TEST_CONFIG.as_bytes()).unwrap(),
        )
        .unwrap()
        .with_clock(Arc::new(|| at(Duration::ZERO)));
        let leg = legacy_store
            .create_user(NewUser {
                login: "leg@example.com".to_owned(),
                name: String::new(),
                password_hash: "h".to_owned(),
                at: at(Duration::ZERO),
            })
            .await
            .unwrap();
        add_app_email(&h.db, &leg.id, "leg-alt@example.com").await;
        let updated = legacy_service
            .change_login(&leg.id, "leg2@example.com")
            .await
            .unwrap();
        assert_eq!(updated.login, "leg2@example.com", "{}", h.db.name);
        let mut leg_rows: Vec<_> = all_identities(&h.db)
            .await
            .into_iter()
            .filter(|(addr, ..)| addr.starts_with("leg"))
            .collect();
        leg_rows.sort();
        assert_eq!(
            leg_rows,
            vec![
                (
                    "leg-alt@example.com".to_owned(),
                    "verified".to_owned(),
                    true,
                    false,
                    false,
                ),
                (
                    "leg2@example.com".to_owned(),
                    "unverified".to_owned(),
                    false,
                    false,
                    false,
                ),
                (
                    "leg@example.com".to_owned(),
                    "unverified".to_owned(),
                    false,
                    true,
                    false,
                ),
            ],
            "{}",
            h.db.name
        );
        h.db.close().await;
    }
}

const ALPHA: &str = "11111111-1111-4111-8111-111111111111";
const BETA: &str = "22222222-2222-4222-8222-222222222222";

async fn in_tenant<F: std::future::Future>(tenant: &str, fut: F) -> F::Output {
    scope_tenant(TenantContext::for_test(tenant, None), fut).await
}

/// [`harness`] over a channel identity table that is a tenant's (#923), whose
/// descriptor names the tenant's column.
async fn tenant_harness(db: TestDb) -> Harness {
    add_identity_table(&db).await;
    let column = match db.client.dialect() {
        Dialect::Sqlite => "TEXT NOT NULL DEFAULT ''",
        Dialect::Postgres => "UUID NOT NULL",
    };
    let ddl = format!("ALTER TABLE channel_identity ADD COLUMN tenant_id {column}");
    db.client.execute(&ddl, &[]).await.unwrap();
    let mut d: Value = serde_json::from_str(&descriptor()).unwrap();
    d["channelIdentity"]["columns"]["tenant"] = json!("tenant_id");
    harness_over(db, &d.to_string(), Some(EmailConfirmation::Code))
}

/// The channel identity rows as "tenant address", with " revoked" after a
/// revoked one, sorted.
async fn tenant_identities(db: &TestDb) -> Vec<String> {
    let rows = db
        .client
        .query(
            "SELECT CAST(tenant_id AS TEXT), address, CASE WHEN revoked_at IS NULL THEN '' ELSE ' revoked' END FROM channel_identity",
            &[],
        )
        .await
        .unwrap();
    let mut out: Vec<String> = rows
        .iter()
        .map(|row| match (&row[0], &row[1], &row[2]) {
            (SqlValue::Text(tenant), SqlValue::Text(address), SqlValue::Text(revoked)) => {
                let tenant = match tenant.as_str() {
                    ALPHA => "alpha",
                    BETA => "beta",
                    other => other,
                };
                format!("{tenant} {address}{revoked}")
            }
            other => panic!("a row is {other:?}"),
        })
        .collect();
    out.sort();
    out
}

/// Over a tenant's channel identity table (#923) a registration, a sign-in
/// and a changed login write and read the login's identity in the request's
/// tenant alone; a registration and a changed login in no tenant are 403 and
/// change nothing; and a sign-in in no tenant passes and writes none.
#[tokio::test]
async fn a_tenants_login_identity_is_the_requests_tenants() {
    for db in databases().await {
        let h = tenant_harness(db).await;
        let name = h.db.name;
        let register = RegisterInput {
            login: "ada@example.com".to_owned(),
            password: PASSWORD.to_owned(),
            ..RegisterInput::default()
        };
        let login = |address: &str| {
            let input = LoginInput {
                login: address.to_owned(),
                password: PASSWORD.to_owned(),
                ..LoginInput::default()
            };
            let service = Arc::clone(&h.service);
            async move { service.login(&input).await.unwrap() }
        };

        let body = json!({"login": "ada@example.com", "password": PASSWORD});
        let (status, body) = h.send("/auth/register", Some(body), None).await;
        assert_eq!(status, StatusCode::FORBIDDEN, "{name}: {body}");
        assert_eq!(body["code"], CODE_FORBIDDEN, "{name}: {body}");
        assert!(h.store.list_users().await.unwrap().is_empty(), "{name}");

        let ada = in_tenant(ALPHA, h.service.register(&register))
            .await
            .unwrap()
            .register_result()
            .user
            .id;
        assert_eq!(
            tenant_identities(&h.db).await,
            ["alpha ada@example.com"],
            "{name}"
        );
        in_tenant(ALPHA, login("ada@example.com")).await;
        login("ada@example.com").await;
        assert_eq!(
            tenant_identities(&h.db).await,
            ["alpha ada@example.com"],
            "{name}"
        );
        in_tenant(BETA, login("ada@example.com")).await;
        assert_eq!(
            tenant_identities(&h.db).await,
            ["alpha ada@example.com", "beta ada@example.com"],
            "{name}"
        );
        let find = || {
            h.store
                .login_identity(&ada, LoginIdentityTrust::Unverified, at(Duration::ZERO))
        };
        let in_alpha = in_tenant(ALPHA, find()).await.unwrap().unwrap();
        let in_beta = in_tenant(BETA, find()).await.unwrap().unwrap();
        assert_ne!(in_alpha.id, in_beta.id, "{name}");
        assert!(matches!(find().await, Err(StoreError::NoTenant)), "{name}");

        let refused = h
            .service
            .change_login(&ada, "ada2@example.com")
            .await
            .unwrap_err();
        assert_eq!(refused.code, CODE_FORBIDDEN, "{name}: {refused:?}");
        assert_eq!(
            h.store.get_user(&ada).await.unwrap().login,
            "ada@example.com",
            "{name}"
        );
        in_tenant(BETA, h.service.change_login(&ada, "ada2@example.com"))
            .await
            .unwrap();
        assert_eq!(
            tenant_identities(&h.db).await,
            [
                "alpha ada@example.com",
                "beta ada2@example.com",
                "beta ada@example.com revoked"
            ],
            "{name}"
        );
        // The other tenant's row follows at the user's next sign-in there.
        in_tenant(ALPHA, login("ada2@example.com")).await;
        assert_eq!(
            tenant_identities(&h.db).await,
            [
                "alpha ada2@example.com",
                "alpha ada@example.com revoked",
                "beta ada2@example.com",
                "beta ada@example.com revoked"
            ],
            "{name}"
        );
        h.db.close().await;
    }
}
