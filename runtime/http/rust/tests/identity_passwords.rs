//! `Service::issue_session`, which starts a session for a person the server
//! verified itself, and a service without passwords (`@userSessions({
//! passwords: false })`), which checks and stores none, on each database the
//! store tests run on. The TypeScript runtime's `passwords.test.ts` and the
//! Go runtime's `passwords_test.go` hold theirs to the same.

mod support;

use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use axum::body::Body;
use axum::Router;
use http::{HeaderMap, Method, Request, StatusCode};
use serde_json::{json, Value};
use superschematic_http_runtime::identity::{
    hash_password, mount_oauth_routes, ChangePasswordInput, Config, CreateUserInput,
    ExternalCaller, ExternalSignIn, IdentityPrincipal, LoginInput, NewUser, NewUserGrants,
    OAuthOptions, RegisterInput, Service, SetPasswordInput, SqlStore, Store, Transport,
    UserAdministration, UserSessions, OPERATIONS, OP_CHANGE_PASSWORD, OP_CREATE_USER, OP_LOGIN,
    OP_REGISTER, OP_SET_USER_PASSWORD,
};
use superschematic_http_runtime::{request_ids, ApiError, RouterOptions};
use support::{at, databases, sqlite, TestDb};
use tower::ServiceExt;

const TEST_CONFIG: &str = r#"{"cookie": {"secure": false}, "password": {"argon2": {"memoryKiB": 64, "iterations": 1, "parallelism": 1}}}"#;
const PASSWORD: &str = "correct horse battery";
const OTHER: &str = "another password";
const NO_PASSWORDS: &str = "This API takes no passwords";
const PASSWORD_OPS: [&str; 4] = [
    OP_LOGIN,
    OP_CHANGE_PASSWORD,
    OP_REGISTER,
    OP_SET_USER_PASSWORD,
];

/// Two services over one database, as two APIs over one `authDb` are, so a
/// user's stored password is there for the one without to refuse.
struct Harness {
    db: TestDb,
    store: Arc<SqlStore>,
    with: Arc<Service>,
    without: Arc<Service>,
    admin_id: String,
    member_id: String,
}

fn service(store: &Arc<SqlStore>) -> Service {
    let config = Config::parse(TEST_CONFIG.as_bytes()).unwrap();
    Service::new(store.clone(), config)
        .unwrap()
        .with_clock(Arc::new(|| at(Duration::ZERO)))
}

fn new_user(login: &str, password_hash: String) -> NewUser {
    NewUser {
        login: login.to_owned(),
        name: String::new(),
        password_hash,
        at: at(Duration::ZERO),
    }
}

async fn harness(db: TestDb) -> Harness {
    let store = Arc::new(db.store(&support::descriptor(|_| {})));
    let with = Arc::new(service(&store));
    let without = Arc::new(service(&store).without_passwords());
    let hash = hash_password(PASSWORD, with.config().argon2_params()).unwrap();
    let admin = store
        .create_user(new_user("admin@example.com", hash.clone()))
        .await
        .unwrap();
    let member = store
        .create_user(new_user("member@example.com", hash))
        .await
        .unwrap();
    let role = store
        .create_role("admin", &["identity".to_owned()])
        .await
        .unwrap();
    store
        .grant_role(&admin.id, &role.id, at(Duration::ZERO))
        .await
        .unwrap();
    Harness {
        db,
        store,
        with,
        without,
        admin_id: admin.id,
        member_id: member.id,
    }
}

#[track_caller]
fn refused<T>(result: Result<T, ApiError>, status: u16, code: &str) -> ApiError {
    let Err(err) = result else {
        panic!("the call was not refused, want {status} {code}");
    };
    assert_eq!((err.status.as_u16(), &*err.code), (status, code), "{err:?}");
    err
}

async fn caller(service: &Service, token: &str) -> IdentityPrincipal {
    let (parts, ()) = Request::builder()
        .uri("/auth/me")
        .header("host", "api.example.com")
        .header("authorization", format!("Bearer {token}"))
        .body(())
        .unwrap()
        .into_parts();
    service.authenticate(&parts).await.unwrap().unwrap()
}

fn login_input(login: &str) -> LoginInput {
    LoginInput {
        login: login.to_owned(),
        password: PASSWORD.to_owned(),
        session: String::new(),
    }
}

async fn send(
    router: &Router,
    method: &str,
    path: &str,
    body: Option<Value>,
    token: &str,
) -> (StatusCode, String) {
    let mut request = Request::builder()
        .method(Method::from_bytes(method.as_bytes()).unwrap())
        .uri(path)
        .header("host", "api.example.com");
    if !token.is_empty() {
        request = request.header("authorization", format!("Bearer {token}"));
    }
    let body = body.map_or_else(Body::empty, |b| Body::from(b.to_string()));
    let response = router
        .clone()
        .oneshot(request.body(body).unwrap())
        .await
        .unwrap();
    let status = response.status();
    let bytes = axum::body::to_bytes(response.into_body(), usize::MAX)
        .await
        .unwrap();
    (status, String::from_utf8(bytes.to_vec()).unwrap())
}

#[tokio::test]
async fn issue_session_starts_the_session_login_would() {
    for db in databases().await {
        let h = harness(db).await;
        let signed_in = h
            .with
            .login(&login_input("member@example.com"))
            .await
            .unwrap();
        let before = h.store.find_credential(&h.member_id).await.unwrap();
        for service in [&h.with, &h.without] {
            let issued = service
                .issue_session(&h.member_id, Transport::Bearer)
                .await
                .unwrap();
            assert_eq!(issued.transport, Transport::Bearer);
            assert_eq!(issued.result.user, signed_in.result.user);
            assert_eq!(issued.expires_at, signed_in.expires_at);
            assert_eq!(issued.result.token.as_ref(), Some(&issued.token));
            // Either service takes a session the other started.
            for api in [&h.with, &h.without] {
                assert_eq!(caller(api, &issued.token).await.id, h.member_id);
            }
        }
        let cookie = h
            .without
            .issue_session(&h.member_id, Transport::Cookie)
            .await
            .unwrap();
        assert_eq!(cookie.transport, Transport::Cookie);
        assert_eq!(cookie.result.token, None);
        assert_eq!(caller(&h.with, &signed_in.token).await.id, h.member_id);
        let after = h.store.find_credential(&h.member_id).await.unwrap();
        assert_eq!(after.password_hash, before.password_hash);
        h.db.close().await;
    }
}

struct NoOne;

#[async_trait]
impl ExternalSignIn for NoOne {
    fn link_by_email(&self) -> bool {
        false
    }

    async fn authenticate(&self, _headers: &HeaderMap) -> Result<Option<ExternalCaller>, ApiError> {
        Ok(None)
    }
}

#[tokio::test]
async fn issue_session_refuses_whom_login_refuses() {
    for db in databases().await {
        let h = harness(db).await;
        let issue = |id: String| {
            let service = Arc::clone(&h.without);
            async move { service.issue_session(&id, Transport::Bearer).await }
        };
        for id in ["1aB2cD3eF4gH5iJ6kL7mN8", "no id"] {
            let err = refused(issue(id.to_owned()).await, 404, "not_found");
            assert_eq!(err.message, "User not found");
        }
        h.store
            .set_disabled(&h.member_id, true, at(Duration::ZERO))
            .await
            .unwrap();
        let err = refused(issue(h.member_id.clone()).await, 403, "forbidden");
        assert_eq!(err.message, "The user is disabled");
        let waits = h
            .store
            .create_user_with(
                new_user("waits@example.com", String::new()),
                NewUserGrants {
                    pending: true,
                    ..NewUserGrants::default()
                },
            )
            .await
            .unwrap();
        refused(issue(waits.id).await, 403, "pending_approval");
        h.db.close().await;
    }
}

#[tokio::test]
async fn issue_session_is_refused_where_the_auth_provider_signs_users_in() {
    let db = sqlite();
    let store = Arc::new(db.store(&support::descriptor(|d| {
        d["externalIdentity"] = json!({
            "table": "user_external_identity",
            "columns": {
                "id": "id", "user": "user_id", "issuer": "issuer", "subject": "subject",
                "createdAt": "created_at", "lastSeenAt": "last_seen_at",
            },
        });
    })));
    let user = store
        .create_user(new_user("ada@example.com", String::new()))
        .await
        .unwrap();
    let service = service(&store)
        .with_external_sign_in(Arc::new(NoOne))
        .unwrap();
    let err = refused(
        service.issue_session(&user.id, Transport::Bearer).await,
        403,
        "forbidden",
    );
    assert_eq!(
        err.message,
        "This API issues no session: its auth provider signs its users in"
    );
}

#[tokio::test]
async fn user_of_login_finds_a_user_by_login_and_no_other() {
    for db in databases().await {
        let h = harness(db).await;
        assert_eq!(
            h.without.user_of_login("member@example.com").await.unwrap(),
            Some(h.member_id.clone())
        );
        for login in ["nobody@example.com", ""] {
            assert_eq!(h.without.user_of_login(login).await.unwrap(), None);
        }
        h.db.close().await;
    }
}

#[tokio::test]
async fn a_service_without_passwords_refuses_every_password() {
    for db in databases().await {
        let h = harness(db).await;
        let token = h
            .without
            .issue_session(&h.admin_id, Transport::Bearer)
            .await
            .unwrap()
            .token;
        let admin = caller(&h.without, &token).await;
        let before = h.store.find_credential(&h.member_id).await.unwrap();
        let register = RegisterInput {
            login: "new@example.com".to_owned(),
            password: OTHER.to_owned(),
            ..RegisterInput::default()
        };
        let change = ChangePasswordInput {
            current: PASSWORD.to_owned(),
            password: OTHER.to_owned(),
        };
        let set = SetPasswordInput {
            password: OTHER.to_owned(),
        };
        for result in [
            h.without
                .login(&login_input("member@example.com"))
                .await
                .map(|_| ()),
            h.without.register(&register).await.map(|_| ()),
            h.without.change_password(&admin, &change).await,
            h.without
                .set_user_password(&admin, &h.member_id, &set)
                .await,
            h.without.reset_password(&h.member_id, OTHER).await,
        ] {
            assert_eq!(refused(result, 403, "forbidden").message, NO_PASSWORDS);
        }
        let with_password = CreateUserInput {
            login: "new@example.com".to_owned(),
            password: OTHER.to_owned(),
            ..CreateUserInput::default()
        };
        refused(
            h.without.create_user(&admin, &with_password).await,
            400,
            "bad_request",
        );
        assert_eq!(
            h.without.user_of_login("new@example.com").await.unwrap(),
            None
        );
        let after = h.store.find_credential(&h.member_id).await.unwrap();
        assert_eq!(after.password_hash, before.password_hash);
        // The other API over the database still takes the password.
        h.with
            .login(&login_input("member@example.com"))
            .await
            .unwrap();
        h.db.close().await;
    }
}

#[tokio::test]
async fn its_api_serves_no_route_that_takes_a_password() {
    for db in databases().await {
        let h = harness(db).await;
        let sessions = UserSessions {
            register: true,
            ..UserSessions::default()
        };
        let administration = UserAdministration::default();
        let paths = |service: &Arc<Service>| {
            service
                .routes::<()>(Some(&sessions), Some(&administration))
                .into_iter()
                .map(|(method, path, _)| format!("{method} {path}"))
                .collect::<Vec<_>>()
        };
        let mut want = paths(&h.with);
        let all = want.len();
        want.retain(|p| {
            ![
                "POST /auth/login",
                "POST /auth/password",
                "POST /auth/register",
                "PUT /auth/admin/users/{id}/password",
            ]
            .contains(&p.as_str())
        });
        assert_eq!(all - want.len(), PASSWORD_OPS.len());
        assert_eq!(paths(&h.without), want);
        for operation in OPERATIONS {
            assert_eq!(operation.password, PASSWORD_OPS.contains(&operation.name));
            assert_eq!(
                h.without.handler::<()>(operation.name).is_some(),
                !operation.password
            );
        }

        let router = h
            .without
            .router(Some(&sessions), Some(&administration))
            .layer(axum::middleware::from_fn(request_ids));
        let token = h
            .without
            .issue_session(&h.admin_id, Transport::Bearer)
            .await
            .unwrap()
            .token;
        let body = json!({"login": "new@example.com", "name": "New", "password": OTHER});
        for (method, path) in [
            ("POST", "/auth/login".to_owned()),
            ("POST", "/auth/register".to_owned()),
            ("POST", "/auth/password".to_owned()),
            ("PUT", format!("/auth/admin/users/{}/password", h.member_id)),
        ] {
            let (status, _) = send(&router, method, &path, Some(body.clone()), &token).await;
            assert_eq!(status, StatusCode::NOT_FOUND, "{method} {path}");
        }
        // Called by name, as a host without a router does, each refuses
        // before it reads the body.
        for op in PASSWORD_OPS {
            let request = Request::builder()
                .method("POST")
                .uri("/")
                .header("host", "api.example.com")
                .body(bytes::Bytes::from(body.to_string()))
                .unwrap();
            let response = h
                .without
                .serve_bytes(op, request, std::collections::HashMap::new())
                .await;
            assert_eq!(response.status(), StatusCode::FORBIDDEN, "{op}");
        }

        let (status, text) = send(&router, "POST", "/auth/admin/users", Some(body), &token).await;
        assert_eq!(status, StatusCode::BAD_REQUEST, "{OP_CREATE_USER}: {text}");
        let (status, text) = send(
            &router,
            "POST",
            "/auth/admin/users",
            Some(json!({"login": "new@example.com", "name": "New"})),
            &token,
        )
        .await;
        assert_eq!(status, StatusCode::OK, "{text}");
        let made: Value = serde_json::from_str(&text).unwrap();
        let id = made["data"]["id"].as_str().unwrap();
        let credential = h.store.find_credential(id).await.unwrap();
        assert_eq!(credential.password_hash, "");
        refused(
            h.with.login(&login_input("new@example.com")).await,
            401,
            "invalid_credentials",
        );
        h.without
            .issue_session(id, Transport::Bearer)
            .await
            .unwrap();
        h.db.close().await;
    }
}

/// Whether a page still holds a `__PLACEHOLDER__` of its template, beside
/// its nonce, whose random text may hold `__` itself.
fn holds_a_placeholder(page: &str) -> bool {
    let (_, rest) = page.split_once("nonce=\"").unwrap();
    let (nonce, _) = rest.split_once('"').unwrap();
    nonce.starts_with("__NONCE") || page.replace(nonce, "").contains("__")
}

#[tokio::test]
async fn the_consent_page_has_no_form_and_goes_to_the_sign_in_path() {
    let h = harness(sqlite()).await;
    let page = |service: Service| async move {
        let router = mount_oauth_routes(Arc::new(service), &RouterOptions::default());
        send(&router, "GET", "/oauth/consent?request=abc", None, "")
            .await
            .1
    };
    let oauth = || {
        service(&h.store)
            .without_passwords()
            .with_oauth(OAuthOptions::default())
            .unwrap()
    };

    let named = page(oauth().with_oauth_sign_in_path("/auth/login").unwrap()).await;
    assert!(!named.contains("login-password") && !named.contains("'/login'"));
    assert!(
        named.contains(r#""signIn":{"path":"/auth/login","returnTo":"/oauth/consent?request="}"#)
    );
    assert!(named.contains(r#"<a id="sign-in">Sign in</a>"#));

    let unnamed = page(oauth()).await;
    assert!(!unnamed.contains("login-password") && !holds_a_placeholder(&unnamed));
    assert!(unnamed.contains("Sign in to this site, then open this page again."));
    assert!(unnamed.contains(r#""signIn":{"path":null,"returnTo":"/oauth/consent?request="}"#));

    let with = page(
        service(&h.store)
            .with_oauth(OAuthOptions::default())
            .unwrap(),
    )
    .await;
    assert!(with.contains("login-password") && !holds_a_placeholder(&with));

    let page_of = |base: &str| {
        let service = oauth();
        service
            .oauth()
            .unwrap()
            .consent_sign_in(&service, base)
            .unwrap()
            .return_to
    };
    // The return path never reads as another host's.
    assert_eq!(
        page_of("https://app.example.com//evil.example.com"),
        "/evil.example.com/oauth/consent?request="
    );
    assert_eq!(
        page_of("https://app.example.com/api/notes"),
        "/api/notes/oauth/consent?request="
    );
}

#[tokio::test]
async fn the_sign_in_path_is_a_path_on_the_api_origin() {
    let store = Arc::new(sqlite().store(&support::descriptor(|_| {})));
    let oauth = |service: Service| service.with_oauth(OAuthOptions::default()).unwrap();
    for path in ["/", "/auth/login", "/sign-in/okta"] {
        let service = oauth(service(&store).without_passwords())
            .with_oauth_sign_in_path(path)
            .unwrap();
        assert_eq!(service.oauth().unwrap().sign_in_path(), Some(path));
    }
    for path in [
        "",
        "sign-in",
        "//evil.example.com",
        "/\\evil.example.com",
        "https://evil.example.com",
        "/a?b=c",
        "/a#b",
        "/a b",
        "/a\n",
    ] {
        let refused = oauth(service(&store).without_passwords()).with_oauth_sign_in_path(path);
        assert!(refused.is_err(), "{path:?} was taken");
    }
    assert!(oauth(service(&store))
        .with_oauth_sign_in_path("/auth/login")
        .is_err());
    assert!(service(&store)
        .without_passwords()
        .with_oauth_sign_in_path("/auth/login")
        .is_err());
}
