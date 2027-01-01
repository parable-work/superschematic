//! Where the callback of the OIDC routes sends a browser, as the TypeScript
//! runtime's `oidc-return.test.ts` holds it: the cases of
//! `runtime/http/testdata/oidc_return_parity.json`, and both sets of routes
//! as an API on a site's own origin, behind a proxy that puts the API's path
//! before a bare path the API answers.

use super::*;
use crate::jws::testing::Signer;
use axum::body::Body;
use axum::Router;
use http::header::{HOST, LOCATION, SET_COOKIE};
use http::{HeaderValue, Request, Response};
use serde_json::json;
use tower::ServiceExt;

const ISSUER: &str = "https://login.example.net";
const CLIENT_ID: &str = "client-1";
const REDIRECT_URI: &str = "https://app.example.com/auth/callback";

#[derive(Deserialize)]
struct Corpus {
    returns: Vec<ReturnCase>,
    refusals: Vec<RefusalCase>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct ReturnCase {
    name: String,
    redirect_uri: Option<String>,
    default_return_to: Option<String>,
    return_to: Option<String>,
    want: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct RefusalCase {
    name: String,
    redirect_uri: Option<String>,
    refusal_return_to: String,
    want: String,
}

fn corpus() -> Corpus {
    let path = std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../testdata/oidc_return_parity.json");
    serde_json::from_slice(&std::fs::read(path).unwrap()).unwrap()
}

/// The issuer: its key set, and a token endpoint whose tokens have `nonce`.
struct Issuer {
    key: Signer,
    nonce: Mutex<String>,
}

#[async_trait]
impl KeyFetcher for Issuer {
    async fn fetch(&self, _: &str, _: Option<&str>) -> Result<Vec<u8>, String> {
        let keys = json!({ "keys": [self.key.jwk("key-1")] });
        Ok(keys.to_string().into_bytes())
    }
}

#[async_trait]
impl OidcTokenClient for Issuer {
    async fn exchange_token(
        &self,
        _: &str,
        _: Option<&str>,
        _: &[(String, String)],
    ) -> Result<TokenResponse, String> {
        let now = unix_secs(&(Arc::new(SystemTime::now) as Clock));
        let claims = json!({
            "iss": ISSUER, "sub": "subject-1", "aud": CLIENT_ID, "iat": now, "exp": now + 300,
            "nonce": *self.nonce.lock().unwrap(), "email": "ada@acme.test", "email_verified": true,
        });
        let token = |typ: &str| {
            let header = json!({ "alg": "ES256", "kid": "key-1", "typ": typ });
            self.key.token(&header, &claims)
        };
        Ok(TokenResponse {
            access_token: token("at+jwt"),
            refresh_token: None,
            id_token: Some(token("JWT")),
            expires_in: Some(300),
        })
    }

    async fn revoke_token(
        &self,
        _: &str,
        _: Option<&str>,
        _: &[(String, String)],
    ) -> Result<(), String> {
        Ok(())
    }
}

struct Sessions;

#[async_trait]
impl OidcSessions for Sessions {
    async fn find_user(&self, _: &str) -> Result<Option<String>, ApiError> {
        Ok(Some("ada".to_string()))
    }

    async fn start_session(&self, _: &str) -> Result<String, ApiError> {
        Ok("session=session-1".to_string())
    }
}

#[derive(Clone, Copy, Debug)]
enum Routes {
    Bff,
    SignIn,
}

const ROUTES: [Routes; 2] = [Routes::Bff, Routes::SignIn];

/// What a case says of the routes it builds.
#[derive(Default)]
struct Options<'a> {
    redirect_uri: Option<&'a str>,
    default_return_to: Option<&'a str>,
    refusal_return_to: Option<&'a str>,
}

impl Routes {
    fn build(self, options: &Options<'_>) -> Result<(Router, Arc<Issuer>), String> {
        let issuer = Arc::new(Issuer {
            key: Signer::p256(),
            nonce: Mutex::default(),
        });
        let oidc = OidcConfig {
            issuer_url: ISSUER.to_string(),
            client_id: CLIENT_ID.to_string(),
            redirect_uri: Some(options.redirect_uri.unwrap_or(REDIRECT_URI).to_string()),
            session_secret: Some("super-secret-session-key-at-least-32-chars".to_string()),
            default_return_to: options.default_return_to.unwrap_or("/").to_string(),
            ..OidcConfig::default()
        };
        let keys = Arc::clone(&issuer) as Arc<dyn KeyFetcher>;
        let client = Arc::clone(&issuer) as Arc<dyn OidcTokenClient>;
        let router = match self {
            Self::Bff => {
                let verifier = OidcVerifier::new(oidc.clone())?.with_key_fetcher(keys);
                oidc_router(Arc::new(OidcBff::new(oidc, Arc::new(verifier), client)?))
            }
            Self::SignIn => {
                let config = OidcSignInConfig {
                    oidc,
                    allowed_domains: None,
                    refusal_return_to: options.refusal_return_to.map(ToString::to_string),
                };
                let flow = OidcSignInFlow::new(config, Arc::new(Sessions), None, client)?;
                oidc_sign_in_router(Arc::new(flow.with_key_fetcher(keys)))
            }
        };
        Ok((router, issuer))
    }
}

async fn get(router: &Router, uri: &str, headers: &[(&str, &str)]) -> Response<Body> {
    let request = Request::get(uri);
    let request = headers.iter().fold(request, |request, (name, value)| {
        request.header(*name, *value)
    });
    let request = request.body(Body::empty()).unwrap();
    router.clone().oneshot(request).await.unwrap()
}

fn location(response: &Response<Body>) -> &str {
    response.headers()[LOCATION].to_str().unwrap()
}

/// Runs a login at the routes under `base`, and the callback the issuer
/// sends the browser to, each request with `headers`.
async fn sign_in(
    router: &Router,
    issuer: &Issuer,
    base: &str,
    return_to: Option<&str>,
    headers: &[(&str, &str)],
) -> Response<Body> {
    let query = return_to.map_or_else(String::new, |path| {
        format!("?return_to={}", percent_encode(path))
    });
    let login = get(router, &format!("{base}/login{query}"), headers).await;
    assert_eq!(login.status(), StatusCode::FOUND);
    let sent = location(&login).split_once('?').unwrap().1;
    let param = |name: &str| {
        let mut pairs = sent.split('&').filter_map(|pair| pair.split_once('='));
        pairs.find(|(key, _)| *key == name).unwrap().1.to_string()
    };
    *issuer.nonce.lock().unwrap() = param("nonce");
    let cookie = login.headers()[SET_COOKIE].to_str().unwrap();
    let mut headers = headers.to_vec();
    headers.push(("cookie", cookie.split(';').next().unwrap()));
    let uri = format!("{base}/callback?code=code-1&state={}", param("state"));
    get(router, &uri, &headers).await
}

#[tokio::test]
async fn the_callback_goes_to_return_to_on_the_redirect_uris_origin() {
    for case in corpus().returns {
        for routes in ROUTES {
            let options = Options {
                redirect_uri: case.redirect_uri.as_deref(),
                default_return_to: case.default_return_to.as_deref(),
                refusal_return_to: None,
            };
            let (router, issuer) = routes.build(&options).unwrap();
            let answer = sign_in(&router, &issuer, "", case.return_to.as_deref(), &[]).await;
            assert_eq!(
                answer.status(),
                StatusCode::FOUND,
                "{routes:?}: {}",
                case.name
            );
            assert_eq!(location(&answer), case.want, "{routes:?}: {}", case.name);
        }
    }
}

#[tokio::test]
async fn a_refusal_goes_to_refusal_return_to_on_the_redirect_uris_origin() {
    for case in corpus().refusals {
        let options = Options {
            redirect_uri: case.redirect_uri.as_deref(),
            default_return_to: None,
            refusal_return_to: Some(&case.refusal_return_to),
        };
        let (router, _) = Routes::SignIn.build(&options).unwrap();
        let cookie = [("cookie", "oidc_session_tx=v1.other")];
        let answer = get(&router, "/callback?code=code-1&state=other", &cookie).await;
        assert_eq!(answer.status(), StatusCode::FOUND, "{}", case.name);
        assert_eq!(location(&answer), case.want, "{}", case.name);
    }
}

#[tokio::test]
async fn the_requests_host_does_not_name_the_origin() {
    let options = Options {
        redirect_uri: Some("http://localhost:5173/auth/callback"),
        refusal_return_to: Some("/sign-in"),
        ..Options::default()
    };
    // The same server at another of its names, and forged ones.
    let headers = [
        (HOST.as_str(), "127.0.0.1:5173"),
        ("x-forwarded-host", "evil.example"),
        ("x-forwarded-proto", "https"),
        ("forwarded", "host=evil.example"),
    ];
    for routes in ROUTES {
        let (router, issuer) = routes.build(&options).unwrap();
        let answer = sign_in(&router, &issuer, "", Some("/reports"), &headers).await;
        assert_eq!(location(&answer), "http://localhost:5173/reports");
    }
    // A login begun at 127.0.0.1 left its cookie there: the callback at
    // localhost refuses it, and stays at localhost.
    let (router, _) = Routes::SignIn.build(&options).unwrap();
    let refused = get(&router, "/callback?code=code-1&state=state-1", &[]).await;
    assert_eq!(
        location(&refused),
        "http://localhost:5173/sign-in?signin_error=invalid_request"
    );
}

#[test]
fn the_routes_need_a_redirect_uri_that_has_an_origin() {
    for redirect_uri in [
        "/auth/callback",
        "app.example.com/auth/callback",
        "com.example.app:/callback",
    ] {
        for routes in ROUTES {
            let options = Options {
                redirect_uri: Some(redirect_uri),
                ..Options::default()
            };
            let err = routes.build(&options).err().unwrap();
            assert!(err.contains("redirect_uri"), "{err}");
        }
    }
}

const SITE: &str = "https://app.example.com";
const API: &str = "/api/people-api";

/// A site's origin that forwards what is under `API` to `api` with that path
/// taken off, and puts it back on a bare path `api` answers, as the script of
/// a site's Worker on Cloudflare (`extensions/cloudflare/site.js`), the proxy
/// of `stack dev` and the router of a workerd bundle do.
fn behind_the_site(api: Router) -> Router {
    let prefix = axum::middleware::map_response(|mut response: axum::response::Response| async {
        let own = |path: &str| path == API || path.starts_with(&format!("{API}/"));
        let headers = response.headers_mut();
        let bare = headers
            .get(LOCATION)
            .and_then(|value| value.to_str().ok())
            .filter(|to| to.starts_with('/') && !to.starts_with("//"))
            .filter(|to| !own(to.split(['?', '#']).next().unwrap_or_default()))
            .map(|to| HeaderValue::from_str(&format!("{API}{to}")).unwrap());
        if let Some(value) = bare {
            headers.insert(LOCATION, value);
        }
        response
    });
    Router::new().nest(API, api).layer(prefix)
}

#[tokio::test]
async fn an_api_on_a_sites_origin_reaches_the_sites_pages_and_its_own() {
    let redirect_uri = format!("{SITE}{API}/auth/callback");
    let options = Options {
        redirect_uri: Some(&redirect_uri),
        refusal_return_to: Some("/sign-in"),
        ..Options::default()
    };
    let old = axum::routing::get(|| async { (StatusCode::FOUND, [(LOCATION, "/new")]) });
    for routes in ROUTES {
        let (router, issuer) = routes.build(&options).unwrap();
        let api = Router::new()
            .nest("/auth", router)
            .route("/old", old.clone());
        let site = behind_the_site(api);
        // The proxy does put the API's path before a bare path.
        let moved = get(&site, &format!("{API}/old"), &[]).await;
        assert_eq!(location(&moved), format!("{API}/new"));

        let base = format!("{API}/auth");
        let consent = format!("{API}/oauth/consent?request=7");
        for path in ["/reports?tab=1", "/", &consent] {
            let answer = sign_in(&site, &issuer, &base, Some(path), &[]).await;
            assert_eq!(answer.status(), StatusCode::FOUND, "{routes:?}: {path}");
            assert_eq!(location(&answer), format!("{SITE}{path}"), "{routes:?}");
        }
    }

    let (router, _) = Routes::SignIn.build(&options).unwrap();
    let site = behind_the_site(Router::new().nest("/auth", router));
    let refused = get(&site, &format!("{API}/auth/callback?code=code-1"), &[]).await;
    assert_eq!(
        location(&refused),
        format!("{SITE}/sign-in?signin_error=invalid_request")
    );
}
