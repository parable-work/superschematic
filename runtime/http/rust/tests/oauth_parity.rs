//! The shared OAuth 2.1 parity vectors (#695): `runtime/http/testdata/oauth_parity.json`,
//! run through the Rust `identity` module for every section: tokens,
//! credentials, config, PKCE verifiers and verification, redirect matching
//! (including RFC 8252 loopback port handling), redirect kinds, public base
//! URL derivation, PRM/AS metadata, discovery paths, MCP 401 challenges,
//! scope parsing, CIMD URL rules, SSRF private address detection, and
//! `Cache-Control` TTL calculation.

use http::{HeaderMap, HeaderName, HeaderValue};
use serde::Deserialize;
use serde_json::{json, Value};
use superschematic_http_runtime::identity::{
    audience_holds, authorization_server_metadata, bearer_challenge, cache_seconds_of,
    check_host_addresses, code_challenge_of, discovery_paths, extract_credential, hash_token,
    is_allowed_redirect, is_api_key, is_loopback_redirect, is_oauth_access_token,
    is_oauth_refresh_token, is_private_address, metadata_document_url_problem,
    oauth_access_token_from_bytes, oauth_refresh_token_from_bytes, protected_resource_metadata,
    public_base_of, read_client_metadata, redirect_matches, scope_names, verify_code_challenge,
    Config, CredentialOutcome, OAuthAudience, OAuthMetadataOptions, OAuthOptions, OAuthServer,
    TOKEN_BYTES,
};

const VECTORS: &str = "../testdata/oauth_parity.json";

#[derive(Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct OAuthParityFile {
    #[allow(dead_code)]
    comment: String,
    tokens: Vec<TokenCase>,
    credentials: Vec<CredentialCase>,
    config: Vec<ConfigCase>,
    verifiers: Vec<VerifierCase>,
    pkce: Vec<PkceCase>,
    redirects: Vec<RedirectCase>,
    redirect_kinds: Vec<RedirectKindCase>,
    public_bases: Vec<PublicBaseCase>,
    metadata: Vec<MetadataCase>,
    scopes: Vec<ScopeCase>,
    metadata_urls: Vec<MetadataUrlCase>,
    private_addresses: Vec<PrivateAddressCase>,
    cache_seconds: Vec<CacheSecondsCase>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct TokenCase {
    bytes: String,
    access: String,
    access_hash: String,
    refresh: String,
    refresh_hash: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct CredentialCase {
    name: String,
    headers: Vec<(String, String)>,
    want: Value,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ConfigCase {
    name: String,
    input: Value,
    want: Value,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct VerifierCase {
    verifier: String,
    challenge: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct PkceCase {
    verifier: String,
    challenge: String,
    want: bool,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct RedirectCase {
    registered: Vec<String>,
    given: String,
    want: bool,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct RedirectKindCase {
    uri: String,
    allowed: bool,
    loopback: bool,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct PublicBaseCase {
    configured: String,
    url: String,
    host: String,
    prefix: Option<String>,
    want: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct MetadataCase {
    options: MetadataOptionsInput,
    protected_resource: Value,
    authorization_server: Value,
    paths: Value,
    challenge: String,
    invalid_token_challenge: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct MetadataOptionsInput {
    base: String,
    scopes: Vec<String>,
    metadata_documents: bool,
    registration: bool,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ScopeCase {
    scope: String,
    want: Option<Vec<String>>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct MetadataUrlCase {
    url: String,
    want: Option<String>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct PrivateAddressCase {
    address: String,
    want: bool,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct CacheSecondsCase {
    cache_control: Option<String>,
    want: u64,
}

fn load_vectors() -> OAuthParityFile {
    let path = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join(VECTORS);
    let data = std::fs::read_to_string(&path)
        .unwrap_or_else(|err| panic!("read {}: {err}", path.display()));
    serde_json::from_str(&data).unwrap_or_else(|err| panic!("parse {}: {err}", path.display()))
}

fn decode_hex_32(hex: &str) -> [u8; TOKEN_BYTES] {
    assert_eq!(hex.len(), TOKEN_BYTES * 2);
    let mut out = [0u8; TOKEN_BYTES];
    for i in 0..TOKEN_BYTES {
        out[i] = u8::from_str_radix(&hex[i * 2..i * 2 + 2], 16).unwrap();
    }
    out
}

#[test]
fn oauth_parity_tokens_and_credentials() {
    let file = load_vectors();
    for case in &file.tokens {
        let bytes = decode_hex_32(&case.bytes);
        let access = oauth_access_token_from_bytes(&bytes);
        assert_eq!(access, case.access, "access token for {}", case.bytes);
        assert_eq!(hash_token(&access), case.access_hash);
        assert!(is_oauth_access_token(access.as_bytes()));
        assert!(!is_oauth_refresh_token(access.as_bytes()));
        assert!(!is_api_key(access.as_bytes()));

        let refresh = oauth_refresh_token_from_bytes(&bytes);
        assert_eq!(refresh, case.refresh, "refresh token for {}", case.bytes);
        assert_eq!(hash_token(&refresh), case.refresh_hash);
        assert!(is_oauth_refresh_token(refresh.as_bytes()));
        assert!(!is_oauth_access_token(refresh.as_bytes()));
        assert!(!is_api_key(refresh.as_bytes()));
    }

    for case in &file.credentials {
        let mut headers = HeaderMap::new();
        for (k, v) in &case.headers {
            headers.append(
                HeaderName::from_bytes(k.as_bytes()).unwrap(),
                HeaderValue::from_str(v).unwrap(),
            );
        }
        let got = match extract_credential(&headers, "session") {
            CredentialOutcome::None => json!({
                "outcome": "none",
                "transport": null,
                "token": null,
                "apiKey": false,
            }),
            CredentialOutcome::Invalid(t) => json!({
                "outcome": "invalid",
                "transport": t.as_str(),
                "token": null,
                "apiKey": false,
            }),
            CredentialOutcome::Usable(c) => json!({
                "outcome": "usable",
                "transport": c.transport.as_str(),
                "token": c.token,
                "apiKey": is_api_key(c.token.as_bytes()),
            }),
        };
        assert_eq!(got, case.want, "credential case: {}", case.name);
    }
}

#[test]
fn oauth_parity_config() {
    let file = load_vectors();
    for case in &file.config {
        let parsed = Config::from_value(&case.input);
        if case.want.is_null() {
            assert!(
                parsed.is_err(),
                "config case {:?}: expected error, got {parsed:?}",
                case.name
            );
        } else {
            let cfg = parsed.unwrap_or_else(|err| panic!("config case {:?}: {err}", case.name));
            let got = serde_json::to_value(&cfg.oauth).unwrap();
            assert_eq!(got, case.want, "config case: {}", case.name);
        }
    }
}

#[test]
fn oauth_parity_pkce_redirects_and_bases() {
    let file = load_vectors();
    for case in &file.verifiers {
        assert_eq!(code_challenge_of(&case.verifier), case.challenge);
    }
    for case in &file.pkce {
        assert_eq!(
            verify_code_challenge(&case.verifier, &case.challenge),
            case.want,
            "pkce verifier={} challenge={}",
            case.verifier,
            case.challenge
        );
    }
    for case in &file.redirects {
        assert_eq!(
            redirect_matches(&case.registered, &case.given),
            case.want,
            "redirect given={} registered={:?}",
            case.given,
            case.registered
        );
    }
    for case in &file.redirect_kinds {
        assert_eq!(
            is_allowed_redirect(&case.uri),
            case.allowed,
            "is_allowed_redirect({})",
            case.uri
        );
        assert_eq!(
            is_loopback_redirect(&case.uri),
            case.loopback,
            "is_loopback_redirect({})",
            case.uri
        );
    }
    for case in &file.public_bases {
        let got = public_base_of(
            &case.configured,
            &case.url,
            &case.host,
            case.prefix.as_deref(),
        );
        assert_eq!(got, case.want, "publicBaseOf for {}", case.url);
    }
}

#[test]
fn oauth_parity_metadata_scopes_and_cimd() {
    let file = load_vectors();
    for case in &file.metadata {
        let opts = OAuthMetadataOptions {
            base: case.options.base.clone(),
            scopes: case.options.scopes.clone(),
            metadata_documents: case.options.metadata_documents,
            registration: case.options.registration,
        };
        assert_eq!(protected_resource_metadata(&opts), case.protected_resource);
        assert_eq!(
            authorization_server_metadata(&opts),
            case.authorization_server
        );
        assert_eq!(
            serde_json::to_value(discovery_paths(&opts.base)).unwrap(),
            case.paths
        );
        assert_eq!(bearer_challenge(&opts.base, false), case.challenge);
        assert_eq!(
            bearer_challenge(&opts.base, true),
            case.invalid_token_challenge
        );
    }
    for case in &file.scopes {
        assert_eq!(
            scope_names(&case.scope),
            case.want,
            "scope {:?}",
            case.scope
        );
    }
    for case in &file.metadata_urls {
        let got = metadata_document_url_problem(&case.url).map(str::to_owned);
        assert_eq!(got, case.want, "metadata url {}", case.url);
    }
    for case in &file.private_addresses {
        assert_eq!(
            is_private_address(&case.address),
            case.want,
            "private address {}",
            case.address
        );
    }
    for case in &file.cache_seconds {
        assert_eq!(
            cache_seconds_of(case.cache_control.as_deref()),
            case.want,
            "cache control {:?}",
            case.cache_control
        );
    }
}

#[test]
fn oauth_server_options_and_cimd_validation() {
    assert!(OAuthServer::new(OAuthOptions::default()).is_ok());
    assert!(OAuthServer::new(OAuthOptions::default().with_access_token_ttl_seconds(0)).is_err());
    assert!(OAuthServer::new(
        OAuthOptions::default()
            .with_access_token_ttl_seconds(7200)
            .with_refresh_token_ttl_seconds(3600)
    )
    .is_err());
    assert!(OAuthServer::new(
        OAuthOptions::default()
            .with_refresh_token_ttl_seconds(1000)
            .with_grant_max_ttl_seconds(500)
    )
    .is_err());
    assert!(OAuthServer::new(OAuthOptions::default().with_clients(false, false)).is_err());

    // SSRF host address checks.
    assert!(check_host_addresses("localhost", &["93.184.216.34".into()]).is_err());
    assert!(check_host_addresses("sub.localhost", &["93.184.216.34".into()]).is_err());
    assert!(check_host_addresses("127.0.0.1", &[]).is_err());
    assert!(check_host_addresses("client.example.com", &[]).is_err());
    assert!(check_host_addresses(
        "client.example.com",
        &["93.184.216.34".into(), "10.0.0.1".into()]
    )
    .is_err());
    assert!(check_host_addresses("client.example.com", &["93.184.216.34".into()]).is_ok());

    // Metadata document schema validation.
    let client_id = "https://client.example.com/oauth.json";
    let valid = json!({
        "client_id": client_id,
        "client_name": "Example App",
        "client_uri": "https://client.example.com",
        "redirect_uris": ["https://client.example.com/cb"],
        "token_endpoint_auth_method": "none",
    });
    let meta = read_client_metadata(client_id, &valid, 600).unwrap();
    assert_eq!(meta.name, "Example App");
    assert_eq!(meta.uri.as_deref(), Some("https://client.example.com"));
    assert_eq!(meta.ttl_seconds, 600);
    assert!(read_client_metadata(
        client_id,
        &json!({ "client_id": "https://other.example.com/oauth.json", "redirect_uris": ["https://client.example.com/cb"] }),
        600
    )
    .is_err());
    assert!(read_client_metadata(
        client_id,
        &json!({ "client_id": client_id, "redirect_uris": ["https://client.example.com/cb"], "token_endpoint_auth_method": "client_secret_basic" }),
        600
    )
    .is_err());

    // Audience checks.
    assert!(audience_holds(
        "https://app.example.com/api/notes/api/mcp",
        &OAuthAudience {
            configured: "https://app.example.com/api/notes".to_owned(),
            host: "10.0.0.5:8080".to_owned(),
            forwarded_prefix: None,
        }
    ));
    assert!(!audience_holds(
        "https://app.example.com/api/other/api/mcp",
        &OAuthAudience {
            configured: "https://app.example.com/api/notes".to_owned(),
            host: "10.0.0.5:8080".to_owned(),
            forwarded_prefix: None,
        }
    ));
    assert!(audience_holds(
        "https://app.example.com/api/notes/api/mcp",
        &OAuthAudience {
            configured: String::new(),
            host: "app.example.com".to_owned(),
            forwarded_prefix: Some("/api/notes".to_owned()),
        }
    ));
}
