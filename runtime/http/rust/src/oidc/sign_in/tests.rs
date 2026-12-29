//! The accepted algorithms, the discovery document and the sign-in routes'
//! flow, as the TypeScript runtime's `oidc-signin.test.ts` holds them.

use super::super::{jws, percent_encode, pkce_challenge_s256, OidcSession, TokenResponse};
use super::*;
use crate::jws::testing::Signer;
use crate::oidc::OidcBff;
use http::header::COOKIE;
use http::HeaderValue;
use serde_json::{json, Map};
use std::collections::HashMap;
use std::sync::atomic::{AtomicU64, AtomicUsize, Ordering};
use std::sync::Mutex;
use std::time::{Duration, UNIX_EPOCH};

const ISSUER: &str = "https://login.example.com";
const CLIENT_ID: &str = "client-1.apps.example.com";
const SECRET: &str = "super-secret-session-key-at-least-32-chars";
const NOW: u64 = 1_700_000_000;
const CERTS: &str = "https://keys.example.net/certs";

/// `base` with the members of `extra` over it, a null one taken out.
fn with(mut base: Value, extra: Value) -> Value {
    let members = base.as_object_mut().unwrap();
    for (name, value) in extra.as_object().unwrap() {
        if value.is_null() {
            members.remove(name);
        } else {
            members.insert(name.clone(), value.clone());
        }
    }
    base
}

fn id_claims(issuer: &str, extra: Value) -> Value {
    let base = json!({
        "iss": issuer, "sub": "subject-1", "aud": CLIENT_ID, "azp": CLIENT_ID,
        "iat": NOW, "exp": NOW + 3600, "email": "ada@acme.test", "email_verified": true,
        "hd": "acme.test", "name": "Ada",
    });
    with(base, extra)
}

fn discovery_of(issuer: &str, extra: Value) -> Value {
    let base = json!({
        "issuer": issuer,
        "authorization_endpoint": "https://signin.example.net/o/authorize",
        "token_endpoint": "https://tokens.example.net/token",
        "revocation_endpoint": "https://tokens.example.net/revoke",
        "jwks_uri": CERTS,
    });
    with(base, extra)
}

fn well_known(issuer: &str) -> String {
    format!("{issuer}/.well-known/openid-configuration")
}

/// The issuer's documents by URL, and what was fetched. A URL with none is a
/// failed fetch.
#[derive(Default)]
struct Documents {
    held: Mutex<HashMap<String, Value>>,
    fetched: Mutex<Vec<String>>,
}

impl Documents {
    fn of(held: impl IntoIterator<Item = (String, Value)>) -> Arc<Self> {
        Arc::new(Self {
            held: Mutex::new(held.into_iter().collect()),
            fetched: Mutex::default(),
        })
    }

    fn fetched(&self) -> Vec<String> {
        self.fetched.lock().unwrap().clone()
    }
}

#[async_trait]
impl KeyFetcher for Documents {
    async fn fetch(&self, url: &str, _bearer: Option<&str>) -> Result<Vec<u8>, String> {
        self.fetched.lock().unwrap().push(url.to_string());
        tokio::task::yield_now().await;
        let held = self.held.lock().unwrap();
        held.get(url)
            .map(|doc| doc.to_string().into_bytes())
            .ok_or_else(|| "404".to_string())
    }
}

type TestClock = Arc<AtomicU64>;

fn clock_of(now: &TestClock) -> Arc<dyn Fn() -> SystemTime + Send + Sync> {
    let now = Arc::clone(now);
    Arc::new(move || UNIX_EPOCH + Duration::from_secs(now.load(Ordering::SeqCst)))
}

fn verifier(config: OidcConfig, documents: &Arc<Documents>, now: &TestClock) -> OidcVerifier {
    OidcVerifier::new(config)
        .unwrap()
        .with_key_fetcher(Arc::clone(documents) as Arc<dyn KeyFetcher>)
        .with_clock(clock_of(now))
}

fn config(algorithms: &[&str]) -> OidcConfig {
    OidcConfig {
        issuer_url: ISSUER.to_string(),
        client_id: CLIENT_ID.to_string(),
        algorithms: algorithms.iter().map(ToString::to_string).collect(),
        ..OidcConfig::default()
    }
}

/// A verifier over a fixed key set.
fn over(algorithms: &[&str], keys: &[Value]) -> OidcVerifier {
    let documents = Documents::of([(format!("{ISSUER}/jwks"), json!({ "keys": keys }))]);
    let now = Arc::new(AtomicU64::new(NOW));
    verifier(config(algorithms), &documents, &now)
}

fn jwt(alg: &str, kid: &str) -> Value {
    json!({ "alg": alg, "kid": kid, "typ": "JWT" })
}

async fn status(verifier: &OidcVerifier, token: &str) -> u16 {
    match verifier.verify_id_token(token, None).await {
        Ok(_) => 200,
        Err(err) => err.status.as_u16(),
    }
}

#[tokio::test]
async fn verifies_each_accepted_algorithm_and_es256_alone_by_default() {
    let (rsa, ec) = (Signer::rsa(), Signer::p256());
    let keys = [rsa.jwk("rsa-1"), ec.jwk("ec-1")];
    let claims = id_claims(ISSUER, json!({}));
    let es = ec.token(&jwt("ES256", "ec-1"), &claims);
    let rs = rsa.token(&jwt("RS256", "rsa-1"), &claims);
    let both = over(&["ES256", "RS256"], &keys);
    assert_eq!(status(&both, &es).await, 200);
    assert_eq!(status(&both, &rs).await, 200);
    let access = rsa.token(
        &json!({ "alg": "RS256", "kid": "rsa-1", "typ": "at+jwt" }),
        &claims,
    );
    assert_eq!(
        both.verify_access_token(&access).await.unwrap().sub,
        "subject-1"
    );

    assert_eq!(OidcConfig::default().algorithms, ["ES256"]);
    assert_eq!(status(&over(&["ES256"], &keys), &es).await, 200);
    assert_eq!(status(&over(&["ES256"], &keys), &rs).await, 401);
    assert_eq!(status(&over(&["RS256"], &keys), &es).await, 401);
}

#[tokio::test]
async fn refuses_none_hmac_and_a_key_of_another_type() {
    let (rsa, ec) = (Signer::rsa(), Signer::p256());
    let verifier = over(&["ES256", "RS256"], &[rsa.jwk("rsa-1"), ec.jwk("ec-1")]);
    let claims = id_claims(ISSUER, json!({}));
    for alg in ["none", "None", "HS256", "RS384", "PS256", "EdDSA", ""] {
        let token = rsa.token(&jwt(alg, "rsa-1"), &claims);
        assert_eq!(status(&verifier, &token).await, 401, "{alg}");
    }
    let unsigned = rsa.token(&jwt("none", "rsa-1"), &claims);
    let unsigned = format!("{}.", unsigned.rsplit_once('.').unwrap().0);
    assert_eq!(status(&verifier, &unsigned).await, 401);
    let no_alg = rsa.token(&json!({ "kid": "rsa-1" }), &claims);
    assert_eq!(status(&verifier, &no_alg).await, 401);

    // Each names the other type's key, then the other algorithm.
    for token in [
        rsa.token(&jwt("RS256", "ec-1"), &claims),
        ec.token(&jwt("ES256", "rsa-1"), &claims),
        rsa.token(&jwt("ES256", "rsa-1"), &claims),
        ec.token(&jwt("RS256", "ec-1"), &claims),
        rsa.token(&jwt("ES256", "ec-1"), &claims),
        ec.token(&jwt("RS256", "rsa-1"), &claims),
    ] {
        assert_eq!(status(&verifier, &token).await, 401);
    }

    let good = rsa.token(&jwt("RS256", "rsa-1"), &claims);
    let mut parts: Vec<&str> = good.split('.').collect();
    let other = jws::encode(
        id_claims(ISSUER, json!({ "sub": "other" }))
            .to_string()
            .as_bytes(),
    );
    parts[1] = &other;
    assert_eq!(status(&verifier, &parts.join(".")).await, 401);
}

#[tokio::test]
async fn honours_a_keys_alg_and_use_and_leaves_out_a_private_or_a_small_one() {
    let rsa = Signer::rsa();
    let token = rsa.token(&jwt("RS256", "k"), &id_claims(ISSUER, json!({})));
    for (extra, expected) in [
        (json!({}), 200),
        (json!({ "alg": "RS256", "use": "sig" }), 200),
        (json!({ "alg": "RS512" }), 401),
        (json!({ "alg": "ES256" }), 401),
        (json!({ "alg": 1 }), 401),
        (json!({ "use": "enc" }), 401),
        (json!({ "d": "AQAB" }), 401),
        (json!({ "n": jws::encode(&[0xff; 128]) }), 401),
    ] {
        let key = with(rsa.jwk("k"), extra.clone());
        let verifier = over(&["ES256", "RS256"], &[key]);
        assert_eq!(status(&verifier, &token).await, expected, "{extra}");
    }
    // The key set itself leaves a small key out, whatever its padding.
    let n: Vec<u8> = [vec![0; 128], vec![0xff; 128]].concat();
    let small =
        json!({ "keys": [{ "kty": "RSA", "kid": "k", "e": "AQAB", "n": jws::encode(&n) }] });
    let accepted = [crate::JwsAlgorithm::Rs256];
    let keys = super::super::parse_jwks(small.to_string().as_bytes(), &accepted).unwrap();
    assert!(keys.is_empty());
}

#[test]
fn refuses_to_build_with_an_algorithm_it_does_not_know_or_none() {
    for (algorithms, reason) in [
        (vec!["none"], "not supported"),
        (vec!["HS256"], "not supported"),
        (vec!["EdDSA"], "not supported"),
        (vec![], "at least one"),
    ] {
        let err = OidcVerifier::new(config(&algorithms)).err().unwrap();
        assert!(err.contains(reason), "{err}");
    }
}

fn discovering(issuer: &str) -> OidcConfig {
    OidcConfig {
        issuer_url: issuer.to_string(),
        discovery: true,
        ..config(&["RS256"])
    }
}

#[tokio::test]
async fn discovery_gives_the_endpoints_and_the_keys_in_one_fetch() {
    let rsa = Signer::rsa();
    let documents = Documents::of([
        (well_known(ISSUER), discovery_of(ISSUER, json!({}))),
        (CERTS.to_string(), json!({ "keys": [rsa.jwk("rsa-1")] })),
    ]);
    let now = Arc::new(AtomicU64::new(NOW));
    let verifier = verifier(discovering(ISSUER), &documents, &now);
    let (a, b, c) = tokio::join!(
        verifier.endpoints(),
        verifier.endpoints(),
        verifier.endpoints()
    );
    assert_eq!(documents.fetched(), [well_known(ISSUER)]);
    assert_eq!(a.unwrap(), b.unwrap());
    let found = c.unwrap();
    assert_eq!(found.token_endpoint, "https://tokens.example.net/token");
    assert_eq!(
        found.revocation_endpoint.as_deref(),
        Some("https://tokens.example.net/revoke")
    );
    let token = rsa.token(&jwt("RS256", "rsa-1"), &id_claims(ISSUER, json!({})));
    assert_eq!(status(&verifier, &token).await, 200);
    assert_eq!(documents.fetched(), [well_known(ISSUER), CERTS.to_string()]);
    now.fetch_add(59 * 60, Ordering::SeqCst);
    verifier.endpoints().await.unwrap();
    assert_eq!(documents.fetched().len(), 2);
    now.fetch_add(60, Ordering::SeqCst);
    verifier.endpoints().await.unwrap();
    assert_eq!(documents.fetched().len(), 3);
}

#[tokio::test]
async fn discovery_is_a_503_while_the_document_cannot_be_read() {
    let rsa = Signer::rsa();
    let documents = Documents::of([]);
    let now = Arc::new(AtomicU64::new(NOW));
    let verifier = verifier(discovering(ISSUER), &documents, &now);
    // Callers at once share the failed fetch too.
    let (a, b) = tokio::join!(verifier.endpoints(), verifier.endpoints());
    assert_eq!(a.unwrap_err().status, StatusCode::SERVICE_UNAVAILABLE);
    assert_eq!(b.unwrap_err().status, StatusCode::SERVICE_UNAVAILABLE);
    assert_eq!(documents.fetched().len(), 1);
    let token = rsa.token(&jwt("RS256", "rsa-1"), &id_claims(ISSUER, json!({})));
    assert_eq!(status(&verifier, &token).await, 503);

    let doc = discovery_of(ISSUER, json!({}));
    documents
        .held
        .lock()
        .unwrap()
        .insert(well_known(ISSUER), doc);
    verifier.endpoints().await.unwrap();
    documents.held.lock().unwrap().clear();
    now.fetch_add(2 * 60 * 60, Ordering::SeqCst);
    verifier.endpoints().await.unwrap();
    let fetched = documents.fetched().len();
    verifier.endpoints().await.unwrap();
    assert_eq!(documents.fetched().len(), fetched);
    now.fetch_add(22 * 60 * 60, Ordering::SeqCst);
    let err = verifier.endpoints().await.unwrap_err();
    assert_eq!(err.status, StatusCode::SERVICE_UNAVAILABLE);
}

#[tokio::test]
async fn a_cancelled_discovery_fetch_lets_the_next_caller_fetch() {
    struct Stuck(AtomicUsize);
    #[async_trait]
    impl KeyFetcher for Stuck {
        async fn fetch(&self, _: &str, _: Option<&str>) -> Result<Vec<u8>, String> {
            if self.0.fetch_add(1, Ordering::SeqCst) == 0 {
                std::future::pending::<()>().await;
            }
            Ok(discovery_of(ISSUER, json!({})).to_string().into_bytes())
        }
    }
    let verifier = OidcVerifier::new(discovering(ISSUER))
        .unwrap()
        .with_key_fetcher(Arc::new(Stuck(AtomicUsize::new(0))));
    let first = async {
        tokio::time::timeout(Duration::from_millis(20), verifier.endpoints())
            .await
            .is_err()
    };
    let (cancelled, second) = tokio::join!(first, verifier.endpoints());
    assert!(cancelled);
    second.unwrap();
}

#[tokio::test]
async fn discovery_refuses_another_issuers_document_and_plain_http() {
    let now = Arc::new(AtomicU64::new(NOW));
    for extra in [
        json!({ "issuer": "https://other.example.com" }),
        json!({ "issuer": format!("{ISSUER}/") }),
        json!({ "issuer": null }),
        json!({ "token_endpoint": "http://tokens.example.net/token" }),
        json!({ "token_endpoint": "http://localhost/token" }),
        json!({ "token_endpoint": null }),
        json!({ "token_endpoint": "https://user:pass@tokens.example.net/token" }),
        json!({ "jwks_uri": "http://keys.example.net/certs" }),
        json!({ "authorization_endpoint": "javascript:alert(1)" }),
        json!({ "authorization_endpoint": "/authorize" }),
        json!({ "revocation_endpoint": "http://tokens.example.net/revoke" }),
    ] {
        let doc = discovery_of(ISSUER, extra.clone());
        let documents = Documents::of([(well_known(ISSUER), doc)]);
        let verifier = verifier(discovering(ISSUER), &documents, &now);
        let err = verifier.endpoints().await.unwrap_err();
        assert_eq!(err.status, StatusCode::SERVICE_UNAVAILABLE, "{extra}");
    }

    let local = "http://localhost:8080/realms/dev";
    let token_endpoint = format!("{local}/token");
    let doc = discovery_of(local, json!({ "token_endpoint": token_endpoint }));
    let documents = Documents::of([(well_known(local), doc)]);
    let found = verifier(discovering(local), &documents, &now)
        .endpoints()
        .await
        .unwrap();
    assert_eq!(found.token_endpoint, token_endpoint);
    for issuer in [
        "http://login.example.com",
        "http://localhost.example.com",
        "http://127.0.0.1.example.com",
    ] {
        let err = OidcVerifier::new(discovering(issuer)).err().unwrap();
        assert!(err.contains("https URL"), "{err}");
    }
}

#[tokio::test]
async fn an_explicit_jwks_url_wins() {
    let rsa = Signer::rsa();
    let mirror = "https://mirror.example.net/jwks";
    let documents = Documents::of([
        (mirror.to_string(), json!({ "keys": [rsa.jwk("rsa-1")] })),
        (well_known(ISSUER), discovery_of(ISSUER, json!({}))),
    ]);
    let config = OidcConfig {
        jwks_url: Some(mirror.to_string()),
        ..discovering(ISSUER)
    };
    let verifier = verifier(config, &documents, &Arc::new(AtomicU64::new(NOW)));
    let token = rsa.token(&jwt("RS256", "rsa-1"), &id_claims(ISSUER, json!({})));
    assert_eq!(status(&verifier, &token).await, 200);
    assert_eq!(documents.fetched(), [mirror]);
    assert_eq!(verifier.endpoints().await.unwrap().jwks_uri, mirror);
}

/// The issuer's token endpoint: it answers an ID token of `claims` with the
/// login's nonce, or `id_token` as it is, and keeps the forms it was sent.
struct TokenEndpoint {
    issuer: String,
    header: Value,
    claims: Value,
    nonce: Mutex<String>,
    answer: Option<Result<Option<String>, String>>,
    posts: Mutex<Vec<(String, HashMap<String, String>)>>,
}

#[async_trait]
impl OidcTokenClient for TokenEndpoint {
    async fn exchange_token(
        &self,
        url: &str,
        _basic: Option<&str>,
        form: &[(String, String)],
    ) -> Result<TokenResponse, String> {
        let form = form.iter().cloned().collect();
        self.posts.lock().unwrap().push((url.to_string(), form));
        let id_token = match &self.answer {
            Some(answer) => answer.clone()?,
            None => {
                let nonce = self.nonce.lock().unwrap().clone();
                let claims = id_claims(&self.issuer, json!({ "nonce": nonce }));
                let claims = with(claims, self.claims.clone());
                Some(Signer::rsa().token(&self.header, &claims))
            }
        };
        Ok(TokenResponse {
            access_token: "ya29.opaque".to_string(),
            refresh_token: None,
            id_token,
            expires_in: Some(3599),
        })
    }

    async fn revoke_token(
        &self,
        url: &str,
        _: Option<&str>,
        _: &[(String, String)],
    ) -> Result<(), String> {
        let post = (url.to_string(), HashMap::new());
        self.posts.lock().unwrap().push(post);
        Ok(())
    }
}

/// An identity service of two users, `gone@acme.test` disabled.
#[derive(Default)]
struct Users {
    started: Mutex<Vec<String>>,
}

#[async_trait]
impl OidcSessions for Users {
    async fn find_user(&self, login: &str) -> Result<Option<String>, ApiError> {
        Ok((login == "ada@acme.test").then(|| "ada".to_string()))
    }

    async fn start_session(&self, user_id: &str) -> Result<String, ApiError> {
        match user_id {
            "ada" | "new" => {
                self.started.lock().unwrap().push(user_id.to_string());
                Ok(format!("__Host-session={user_id}"))
            }
            "gone" => Err(ApiError::forbidden("The user is disabled")),
            "waits" => Err(ApiError::new(
                StatusCode::FORBIDDEN,
                "pending_approval",
                "The user waits for approval",
            )),
            "broken" => Err(ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "internal_error",
                "away",
            )),
            _ => Err(ApiError::not_found("No user has the id")),
        }
    }
}

struct Resolve(Option<&'static str>);

#[async_trait]
impl OidcUserResolver for Resolve {
    async fn resolve_user(&self, claims: &OidcClaims) -> Result<Option<String>, ApiError> {
        assert_eq!(claims.iss, GOOGLE_ISSUER_URL);
        assert!(claims.email.is_some());
        Ok(self.0.map(ToString::to_string))
    }
}

fn google() -> OidcSignInConfig {
    let mut config = google_oidc(GoogleOidc {
        client_id: CLIENT_ID.to_string(),
        client_secret: "secret-1".to_string(),
        redirect_uri: "https://app.example.com/auth/google/callback".to_string(),
        allowed_domains: Some(vec!["acme.test".to_string()]),
    });
    config.oidc.session_secret = Some(SECRET.to_string());
    config
}

/// A sign-in to run: what differs from one of Ada's that succeeds.
struct Case {
    config: OidcSignInConfig,
    header: Value,
    claims: Value,
    answer: Option<Result<Option<String>, String>>,
    resolver: Option<Arc<dyn OidcUserResolver>>,
    return_to: Option<&'static str>,
}

impl Default for Case {
    fn default() -> Self {
        Self {
            config: google(),
            header: jwt("RS256", "rsa-1"),
            claims: json!({}),
            answer: None,
            resolver: None,
            return_to: None,
        }
    }
}

struct Run {
    flow: OidcSignInFlow,
    endpoint: Arc<TokenEndpoint>,
    users: Arc<Users>,
    now: TestClock,
    url: String,
    cookie: String,
}

impl Case {
    fn claims(claims: Value) -> Self {
        Self {
            claims,
            ..Self::default()
        }
    }

    async fn start(self) -> Run {
        let issuer = self.config.oidc.issuer_url.clone();
        let endpoint = Arc::new(TokenEndpoint {
            issuer: issuer.clone(),
            header: self.header,
            claims: self.claims,
            nonce: Mutex::default(),
            answer: self.answer,
            posts: Mutex::default(),
        });
        let documents = Documents::of([
            (well_known(&issuer), discovery_of(&issuer, json!({}))),
            (
                CERTS.to_string(),
                json!({ "keys": [Signer::rsa().jwk("rsa-1")] }),
            ),
        ]);
        let users = Arc::new(Users::default());
        let now = Arc::new(AtomicU64::new(NOW));
        let sessions = Arc::clone(&users) as Arc<dyn OidcSessions>;
        let client = Arc::clone(&endpoint) as Arc<dyn OidcTokenClient>;
        let flow = OidcSignInFlow::new(self.config, sessions, self.resolver, client)
            .unwrap()
            .with_key_fetcher(documents)
            .with_clock(clock_of(&now));
        let (url, cookie) = flow.login(self.return_to).await.unwrap();
        *endpoint.nonce.lock().unwrap() = param(&url, "nonce");
        Run {
            flow,
            endpoint,
            users,
            now,
            url,
            cookie,
        }
    }

    /// The status and code of the callback of an untouched login.
    async fn status(self) -> (u16, String) {
        let run = self.start().await;
        let outcome = run.outcome().await;
        assert_eq!(
            outcome.0 == 302,
            !run.users.started.lock().unwrap().is_empty()
        );
        outcome
    }
}

/// A parameter of a login's URL; the ones the tests read need no decoding.
fn param(url: &str, name: &str) -> String {
    let query = url.split_once('?').unwrap().1;
    let mut pairs = query.split('&').filter_map(|pair| pair.split_once('='));
    let found = pairs.find(|(key, _)| *key == name);
    found.unwrap().1.to_string()
}

fn cookie_headers(set_cookie: &str) -> HeaderMap {
    let pair = set_cookie.split(';').next().unwrap();
    HeaderMap::from_iter([(COOKIE, HeaderValue::from_str(pair).unwrap())])
}

impl Run {
    fn query(&self) -> OidcCallback {
        OidcCallback {
            code: Some("code-1".to_string()),
            state: Some(param(&self.url, "state")),
            error: None,
        }
    }

    async fn callback(&self) -> Result<(String, String), ApiError> {
        let headers = cookie_headers(&self.cookie);
        self.flow.callback(&headers, &self.query()).await
    }

    async fn outcome(&self) -> (u16, String) {
        match self.callback().await {
            Ok(_) => (302, String::new()),
            Err(err) => (err.status.as_u16(), err.code),
        }
    }
}

#[tokio::test]
async fn signs_a_workspace_user_in_to_a_built_in_session() {
    let run = Case {
        return_to: Some("/reports?tab=1"),
        ..Case::default()
    }
    .start()
    .await;
    assert!(run
        .url
        .starts_with("https://signin.example.net/o/authorize?response_type=code&"));
    assert_eq!(
        param(&run.url, "scope"),
        percent_encode("openid email profile")
    );
    assert_eq!(param(&run.url, "code_challenge_method"), "S256");
    assert!(run.cookie.starts_with("oidc_session_tx=v1."));
    assert!(run.cookie.contains("; HttpOnly; SameSite=Lax; "));
    assert!(run.cookie.ends_with("; Secure"));

    let (return_to, session) = run.callback().await.unwrap();
    assert_eq!(return_to, "/reports?tab=1");
    assert_eq!(session, "__Host-session=ada");
    assert_eq!(*run.users.started.lock().unwrap(), ["ada"]);
    let posts = run.endpoint.posts.lock().unwrap();
    let (url, form) = &posts[0];
    assert_eq!(url, "https://tokens.example.net/token");
    assert_eq!(
        pkce_challenge_s256(&form["code_verifier"]),
        param(&run.url, "code_challenge")
    );
    assert_eq!(
        form["redirect_uri"],
        "https://app.example.com/auth/google/callback"
    );
}

#[tokio::test]
async fn takes_googles_iss_without_its_scheme_with_the_preset_alone() {
    let claims = json!({ "iss": "accounts.google.com" });
    let resolver: Option<Arc<dyn OidcUserResolver>> = Some(Arc::new(Resolve(Some("ada"))));
    let preset = Case {
        resolver,
        ..Case::claims(claims.clone())
    };
    assert_eq!(preset.status().await.0, 302);
    let mut config = google();
    config.oidc.issuer_aliases.clear();
    let by_hand = Case {
        config,
        ..Case::claims(claims)
    };
    assert_eq!(by_hand.status().await.0, 401);
}

#[tokio::test]
async fn refuses_an_id_token_that_does_not_verify() {
    let unverified = (401, "authentication_failed".to_string());
    for claims in [
        json!({ "nonce": "other" }),
        json!({ "nonce": null }),
        json!({ "iss": ISSUER }),
        json!({ "aud": "other" }),
        json!({ "aud": [CLIENT_ID, "other"], "azp": null }),
        json!({ "aud": [CLIENT_ID, "other"], "azp": "other" }),
        json!({ "azp": "other" }),
        json!({ "exp": NOW - 120 }),
        json!({ "exp": null }),
        json!({ "iat": null }),
        json!({ "iat": NOW + 600 }),
        json!({ "nbf": NOW + 600 }),
    ] {
        let case = Case::claims(claims.clone());
        assert_eq!(case.status().await, unverified, "{claims}");
    }
    for header in [
        jwt("none", "rsa-1"),
        jwt("HS256", "rsa-1"),
        jwt("ES256", "rsa-1"),
        jwt("RS256", "other"),
        json!({ "alg": "RS256", "kid": "rsa-1", "typ": "at+jwt" }),
    ] {
        let case = Case {
            header: header.clone(),
            ..Case::default()
        };
        assert_eq!(case.status().await, unverified, "{header}");
    }
    for answer in [Ok(None), Err("400".to_string()), Ok(Some("a.b".into()))] {
        let case = Case {
            answer: Some(answer),
            ..Case::default()
        };
        assert_eq!(case.status().await, unverified);
    }
    let several = Case::claims(json!({ "aud": [CLIENT_ID, "other"] }));
    assert_eq!(several.status().await.0, 302);
}

#[tokio::test]
async fn refuses_a_state_that_is_missing_stale_or_another_logins() {
    let run = Case::default().start().await;
    let headers = cookie_headers(&run.cookie);
    let other_secret = OidcSessionCipher::new("another-secret-of-32-characters-long").unwrap();
    let sealed = other_secret.seal(&json!({ "state": "s" })).unwrap();
    let foreign = cookie_headers(&format!("oidc_session_tx={sealed}"));
    let another = Case::default().start().await;
    let edited = |edit: fn(&mut OidcCallback)| {
        let mut query = run.query();
        edit(&mut query);
        query
    };
    for (headers, query, code) in [
        (&headers, edited(|q| q.state = None), "invalid_request"),
        (&HeaderMap::new(), run.query(), "invalid_request"),
        (
            &headers,
            edited(|q| q.state = Some("other".into())),
            "invalid_state",
        ),
        (&headers, another.query(), "invalid_state"),
        (&foreign, run.query(), "invalid_state"),
        (&headers, edited(|q| q.code = None), "invalid_request"),
        (
            &headers,
            edited(|q| q.error = Some("access_denied".into())),
            "authorization_failed",
        ),
    ] {
        let err = run.flow.callback(headers, &query).await.unwrap_err();
        assert_eq!((err.status.as_u16(), err.code.as_str()), (400, code));
    }
    run.now.fetch_add(601, Ordering::SeqCst);
    assert_eq!(run.outcome().await, (400, "invalid_state".to_string()));
    assert!(run.endpoint.posts.lock().unwrap().is_empty());
    assert!(run.users.started.lock().unwrap().is_empty());
    assert!(run
        .flow
        .clear_transaction_cookie()
        .contains("oidc_session_tx=; Path=/; HttpOnly; SameSite=Lax; Max-Age=0"));

    // A transaction of another issuer's login, sealed with the same secret.
    let mut config = google();
    config.oidc.issuer_url = ISSUER.to_string();
    let elsewhere = Case {
        config,
        ..Case::default()
    }
    .start()
    .await;
    let run = Case::default().start().await;
    let err = run
        .flow
        .callback(&cookie_headers(&elsewhere.cookie), &elsewhere.query())
        .await
        .unwrap_err();
    assert_eq!(err.code, "invalid_state");
}

#[tokio::test]
async fn refuses_an_address_not_verified_and_an_account_of_another_domain() {
    let denied = (403, "access_denied".to_string());
    for claims in [
        json!({ "email_verified": false }),
        json!({ "email_verified": "true" }),
        json!({ "email_verified": null }),
        json!({ "email": null }),
        json!({ "email": "ada" }),
        json!({ "hd": null }),
        json!({ "hd": "other.test" }),
        json!({ "hd": "sub.acme.test" }),
    ] {
        let case = Case::claims(claims.clone());
        assert_eq!(case.status().await, denied, "{claims}");
    }
    let upper = Case::claims(json!({ "hd": "ACME.test" }));
    assert_eq!(upper.status().await.0, 302);

    // Another issuer's accounts are held to the domain of the address.
    for (claims, expected) in [
        (json!({ "hd": null }), 302),
        (json!({ "email": "ada@other.test" }), 403),
        (json!({ "email": "ada@acme.test.other.test" }), 403),
    ] {
        let mut config = google();
        config.oidc.issuer_url = ISSUER.to_string();
        let case = Case {
            config,
            ..Case::claims(claims.clone())
        };
        assert_eq!(case.status().await.0, expected, "{claims}");
    }
}

#[tokio::test]
async fn a_person_who_may_not_sign_in_is_a_403() {
    let nobody = Case::claims(json!({ "email": "nobody@acme.test" }));
    assert_eq!(nobody.status().await, (403, "access_denied".to_string()));
    for (user, expected) in [
        (Some("new"), 302),
        (Some("gone"), 403),
        (Some("unknown"), 403),
        (Some(""), 403),
        (None, 403),
        (Some("broken"), 500),
    ] {
        let mut config = google();
        config.allowed_domains = None;
        let case = Case {
            config,
            resolver: Some(Arc::new(Resolve(user))),
            ..Case::claims(json!({ "hd": null, "email": "new@else.test" }))
        };
        assert_eq!(case.status().await.0, expected, "{user:?}");
    }
}

#[tokio::test]
async fn a_refusal_says_where_the_browser_goes_and_why() {
    let denied = |reason: &str| {
        Some(format!(
            "/sign-in?signin_error=access_denied&signin_reason={reason}"
        ))
    };
    let failed = Some("/sign-in?signin_error=authentication_failed".to_string());
    for (claims, user, expected) in [
        (json!({ "nonce": "other" }), None, failed),
        (json!({ "email": null }), None, denied("no_email")),
        (
            json!({ "email_verified": false }),
            None,
            denied("email_not_verified"),
        ),
        (
            json!({ "hd": "other.test" }),
            None,
            denied("domain_not_allowed"),
        ),
        (json!({}), None, denied("no_user")),
        (json!({}), Some("unknown"), denied("no_user")),
        (json!({}), Some("gone"), denied("disabled")),
        (json!({}), Some("waits"), denied("pending_approval")),
        (json!({}), Some("broken"), None),
    ] {
        let mut config = google();
        config.refusal_return_to = Some("/sign-in".to_string());
        let case = Case {
            config,
            resolver: Some(Arc::new(Resolve(user))),
            ..Case::claims(claims.clone())
        };
        let run = case.start().await;
        let err = run.callback().await.unwrap_err();
        assert_eq!(
            run.flow.refusal_location(&err),
            expected,
            "{claims} {user:?}"
        );
        assert!(run.users.started.lock().unwrap().is_empty());
    }

    for (path, expected) in [
        ("/", "/?signin_error=invalid_state"),
        ("/app?lang=en", "/app?lang=en&signin_error=invalid_state"),
        ("/#/sign-in", "/#/sign-in?signin_error=invalid_state"),
        (
            "/?lang=en#/sign-in?tab=1",
            "/?lang=en#/sign-in?tab=1&signin_error=invalid_state",
        ),
        ("/#!/sign-in", "/#!/sign-in?signin_error=invalid_state"),
        ("/app#sign-in", "/app?signin_error=invalid_state#sign-in"),
    ] {
        let mut config = google();
        config.refusal_return_to = Some(path.to_string());
        let case = Case {
            config,
            ..Case::default()
        };
        let err = refused(StatusCode::BAD_REQUEST, "invalid_state", "stale");
        let location = case.start().await.flow.refusal_location(&err);
        assert_eq!(location.as_deref(), Some(expected));
    }
    let run = Case::default().start().await;
    assert_eq!(run.flow.refusal_location(&unavailable()), None);
}

#[tokio::test]
async fn return_to_stays_on_this_origin() {
    for return_to in [
        "https://evil.example",
        "//evil.example",
        "/\\evil.example",
        "/\t/evil.example",
        "/\n/evil.example",
        "javascript:alert(1)",
        "reports",
        "",
    ] {
        let case = Case {
            return_to: Some(return_to),
            ..Case::default()
        };
        let (path, _) = case.start().await.callback().await.unwrap();
        assert_eq!(path, "/", "{return_to:?}");
    }
}

#[test]
fn refuses_to_build_without_what_it_needs() {
    fn build(edit: impl FnOnce(&mut OidcSignInConfig), resolver: bool) -> Result<(), String> {
        let mut config = google();
        edit(&mut config);
        let endpoint = TokenEndpoint {
            issuer: String::new(),
            header: Value::Object(Map::new()),
            claims: json!({}),
            nonce: Mutex::default(),
            answer: None,
            posts: Mutex::default(),
        };
        let resolver =
            resolver.then(|| Arc::new(Resolve(Some("ada"))) as Arc<dyn OidcUserResolver>);
        let users = Arc::new(Users::default());
        OidcSignInFlow::new(config, users, resolver, Arc::new(endpoint)).map(|_| ())
    }
    let domains = |names: &[&str]| Some(names.iter().map(ToString::to_string).collect());
    assert_eq!(build(|_| (), false), Ok(()));
    assert_eq!(build(|c| c.allowed_domains = None, true), Ok(()));
    assert_eq!(
        build(
            |c| c.oidc.redirect_uri = Some("http://localhost:3000/callback".to_string()),
            false
        ),
        Ok(())
    );
    let refusals = [
        (
            build(|c| c.allowed_domains = None, false),
            "anyone can have a Google account",
        ),
        (
            build(|c| c.allowed_domains = domains(&[]), true),
            "allowed_domains",
        ),
        (
            build(|c| c.allowed_domains = domains(&["@acme.test"]), false),
            "no domain",
        ),
        (
            build(
                |c| c.refusal_return_to = Some("https://evil.example".to_string()),
                false,
            ),
            "refusal_return_to",
        ),
        (
            build(|c| c.refusal_return_to = Some(String::new()), false),
            "refusal_return_to",
        ),
        (
            build(|c| c.oidc.session_secret = None, false),
            "session_secret",
        ),
        (build(|c| c.oidc.redirect_uri = None, false), "redirect_uri"),
        (
            build(
                |c| c.oidc.redirect_uri = Some("http://app.example.com/callback".to_string()),
                false,
            ),
            "redirect_uri",
        ),
        (
            build(
                |c| {
                    c.oidc.issuer_url = "http://login.example.com".to_string();
                    c.oidc.discovery = false;
                },
                false,
            ),
            "issuer_url",
        ),
    ];
    for (result, reason) in refusals {
        let err = result.unwrap_err();
        assert!(err.contains(reason), "{err}");
    }
}

fn bff(
    documents: &Arc<Documents>,
    now: &TestClock,
) -> (Arc<OidcBff>, Arc<TokenEndpoint>, HeaderMap) {
    let config = OidcConfig {
        redirect_uri: Some("https://app.example.com/auth/callback".to_string()),
        session_secret: Some(SECRET.to_string()),
        ..discovering(ISSUER)
    };
    let endpoint = Arc::new(TokenEndpoint {
        issuer: ISSUER.to_string(),
        header: json!({}),
        claims: json!({}),
        nonce: Mutex::default(),
        answer: Some(Err("400".to_string())),
        posts: Mutex::default(),
    });
    let client = Arc::clone(&endpoint) as Arc<dyn OidcTokenClient>;
    let verifier = Arc::new(verifier(config.clone(), documents, now));
    let bff = OidcBff::new(config, verifier, client).unwrap();
    let sealed = bff.cipher().seal(&OidcSession {
        access_token: "a.b.c".to_string(),
        refresh_token: Some("r".to_string()),
        id_token: None,
        expires_at: 0,
    });
    let headers = cookie_headers(&format!("oidc_session={}", sealed.unwrap()));
    (Arc::new(bff), endpoint, headers)
}

#[tokio::test]
async fn the_bff_uses_the_discovered_endpoints() {
    let now = Arc::new(AtomicU64::new(NOW));
    let doc = discovery_of(ISSUER, json!({ "revocation_endpoint": null }));
    let documents = Documents::of([(well_known(ISSUER), doc)]);
    let (bff, endpoint, headers) = bff(&documents, &now);
    let (url, _) = bff.begin_login(None).await.unwrap();
    assert!(url.starts_with("https://signin.example.net/o/authorize?response_type=code&"));
    assert!(bff.start_login(None).is_err());

    bff.logout(&headers).await;
    assert!(endpoint.posts.lock().unwrap().is_empty());
    let err = bff.refresh_session(&headers).await.unwrap_err();
    assert_eq!(err.status, StatusCode::UNAUTHORIZED);
    let posted = endpoint.posts.lock().unwrap()[0].0.clone();
    assert_eq!(posted, "https://tokens.example.net/token");
}

#[cfg(feature = "server")]
mod routes {
    use super::*;
    use crate::oidc::oidc_router;
    use axum::body::Body;
    use http::header::{CACHE_CONTROL, LOCATION, SET_COOKIE};
    use http::Request;
    use tower::ServiceExt;

    async fn send(router: &axum::Router, request: http::request::Builder) -> http::Response<Body> {
        let request = request.body(Body::empty()).unwrap();
        router.clone().oneshot(request).await.unwrap()
    }

    fn header<'a>(response: &'a http::Response<Body>, name: &http::HeaderName) -> Vec<&'a str> {
        let values = response.headers().get_all(name).iter();
        values.map(|value| value.to_str().unwrap()).collect()
    }

    #[tokio::test]
    async fn serve_the_flow() {
        let run = Case::default().start().await;
        let (endpoint, flow) = (Arc::clone(&run.endpoint), Arc::new(run.flow));
        let router = axum::Router::new().nest("/auth/google", oidc_sign_in_router(flow));
        let uri = "/auth/google/login?return_to=/caf%C3%A9%3Fq%3Da%20b";
        let login = send(&router, Request::get(uri)).await;
        assert_eq!(login.status(), StatusCode::FOUND);
        assert_eq!(header(&login, &CACHE_CONTROL), ["no-store"]);
        let url = header(&login, &LOCATION)[0].to_string();
        *endpoint.nonce.lock().unwrap() = param(&url, "nonce");
        let cookie = header(&login, &SET_COOKIE)[0].split(';').next().unwrap();

        let state = param(&url, "state");
        let uri = format!("/auth/google/callback?code=code-1&state={state}");
        let done = send(&router, Request::get(&uri).header(COOKIE, cookie)).await;
        assert_eq!(done.status(), StatusCode::FOUND);
        assert_eq!(header(&done, &LOCATION), ["/caf%C3%A9?q=a%20b"]);
        let cookies = header(&done, &SET_COOKIE);
        assert!(cookies[0].starts_with("oidc_session_tx=; "));
        assert_eq!(cookies[1], "__Host-session=ada");

        // The browser has no transaction cookie left, so the same URL again is refused.
        let again = send(&router, Request::get(&uri)).await;
        assert_eq!(again.status(), StatusCode::BAD_REQUEST);
        assert_eq!(header(&again, &CACHE_CONTROL), ["no-store"]);
        assert_eq!(header(&again, &SET_COOKIE).len(), 1);
    }

    #[tokio::test]
    async fn send_a_refused_browser_to_refusal_return_to() {
        let mut config = google();
        config.refusal_return_to = Some("/#/sign-in".to_string());
        let case = Case {
            config,
            ..Case::claims(json!({ "email": "nobody@acme.test" }))
        };
        let run = case.start().await;
        let state = param(&run.url, "state");
        let cookie = run.cookie.split(';').next().unwrap().to_string();
        let router = oidc_sign_in_router(Arc::new(run.flow));
        let uri = format!("/callback?code=code-1&state={state}");
        let refused = send(&router, Request::get(&uri).header(COOKIE, cookie)).await;
        assert_eq!(refused.status(), StatusCode::FOUND);
        assert_eq!(
            header(&refused, &LOCATION),
            ["/#/sign-in?signin_error=access_denied&signin_reason=no_user"]
        );
        assert_eq!(header(&refused, &CACHE_CONTROL), ["no-store"]);
        let cookies = header(&refused, &SET_COOKIE);
        assert_eq!(cookies.len(), 1);
        assert!(cookies[0].starts_with("oidc_session_tx=; "));
    }

    #[tokio::test]
    async fn answer_503_while_the_issuer_cannot_be_read_and_keep_the_session() {
        let now = Arc::new(AtomicU64::new(NOW));
        let (bff, _, headers) = bff(&Documents::of([]), &now);
        let router = oidc_router(bff);
        let cookie = headers.get(COOKIE).unwrap();
        for request in [
            Request::get("/login"),
            Request::post("/refresh").header(COOKIE, cookie),
            Request::get("/me").header(COOKIE, cookie),
        ] {
            let response = send(&router, request).await;
            assert_eq!(response.status(), StatusCode::SERVICE_UNAVAILABLE);
            assert!(header(&response, &SET_COOKIE).is_empty());
        }
    }
}
