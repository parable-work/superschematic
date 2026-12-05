use async_trait::async_trait;
use axum::body::Body;
use axum::extract::Request;
use axum::http::{HeaderName, HeaderValue, StatusCode};
use axum::routing::post;
use axum::Router;
use serde::Deserialize;
use std::collections::HashMap;
use std::path::PathBuf;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;
use superschematic_http_runtime::keysig::{
    body_sha256, canonical_string, ed25519_public_jwk, format_header, hex_decode, hex_encode,
    owner_canonical_string, parse_header, parse_owner_attestation, sign_ed25519_voucher,
    sign_owner_attestation, verify_signature, FederatedIssuerConfig, InMemoryBindingStore,
    JwksFetcher, KeySigAuthenticator, KeySigConfig, KeySigLayer, KeySigVerifier, KeypairSigner,
    PermissionStore, PrivateKey, PublicKeyBinding, VoucherVerifier, ACTOR_KIND_PERSON,
    ACTOR_KIND_WORKLOAD, ALG_ED25519, ALG_SCHNORR, CODE_OWNER_MISMATCH,
};
use superschematic_http_runtime::memorystore::{DisabledMemoryStore, InProcessMemoryStore};
use superschematic_http_runtime::{Authenticator, PrincipalKind};
use tower::ServiceExt;

#[derive(Deserialize)]
struct GoldenVectors {
    request_vectors: Vec<RequestVector>,
    owner_attestation_vectors: Vec<OwnerAttestVector>,
    invalid_headers: Vec<InvalidHeaderVector>,
}

#[derive(Deserialize)]
struct RequestVector {
    name: String,
    alg: String,
    secret_hex: String,
    pub_hex: String,
    #[serde(default)]
    aux_hex: String,
    method: String,
    host: String,
    path_and_query: String,
    body_utf8: String,
    body_sha256: String,
    ts: i64,
    nonce: String,
    canonical: String,
    sig_hex: String,
    authorization_header: String,
}

#[derive(Deserialize)]
struct OwnerAttestVector {
    name: String,
    alg: String,
    owner_secret_hex: String,
    #[serde(default)]
    aux_hex: String,
    agent_pub_hex: String,
    scope_host: String,
    issued_at: i64,
    canonical: String,
    header_value: String,
}

#[derive(Deserialize)]
struct InvalidHeaderVector {
    name: String,
    header: String,
}

fn load_vectors() -> GoldenVectors {
    let path = PathBuf::from(env!("CARGO_MANIFEST_DIR")).join("../testdata/keysig/vectors.json");
    let raw =
        std::fs::read_to_string(&path).unwrap_or_else(|e| panic!("read {}: {e}", path.display()));
    serde_json::from_str(&raw).expect("parse vectors.json")
}

#[test]
fn golden_vectors_match_byte_for_byte() {
    let vf = load_vectors();
    for vec in &vf.request_vectors {
        let secret = hex_decode(&vec.secret_hex).unwrap();
        let key = PrivateKey::new(&vec.alg, &secret).unwrap();
        assert_eq!(key.public_hex(), vec.pub_hex, "pub {}", vec.name);
        let digest = body_sha256(vec.body_utf8.as_bytes());
        assert_eq!(digest, vec.body_sha256, "body_sha256 {}", vec.name);
        let canon = canonical_string(
            &vec.method,
            &vec.host,
            &vec.path_and_query,
            &digest,
            vec.ts,
            &vec.nonce,
        );
        assert_eq!(canon, vec.canonical, "canonical {}", vec.name);
        let aux = if vec.aux_hex.is_empty() {
            None
        } else {
            Some(hex_decode(&vec.aux_hex).unwrap())
        };
        let sig = key.sign_with_aux(&canon, aux.as_deref()).unwrap();
        assert_eq!(hex_encode(&sig), vec.sig_hex, "sig {}", vec.name);
        let hdr = format_header(
            &vec.alg,
            &key.public_hex(),
            vec.ts,
            &vec.nonce,
            &digest,
            &vec.sig_hex,
        );
        assert_eq!(hdr, vec.authorization_header, "header {}", vec.name);
        let parsed = parse_header(&hdr).unwrap();
        assert!(verify_signature(
            &parsed.alg,
            &parsed.pub_bytes,
            &parsed.sig_bytes,
            &canon
        ));
    }

    for vec in &vf.owner_attestation_vectors {
        let secret = hex_decode(&vec.owner_secret_hex).unwrap();
        let key = PrivateKey::new(&vec.alg, &secret).unwrap();
        let aux = if vec.aux_hex.is_empty() {
            None
        } else {
            Some(hex_decode(&vec.aux_hex).unwrap())
        };
        let hdr = sign_owner_attestation(
            &key,
            &vec.agent_pub_hex,
            &vec.scope_host,
            vec.issued_at,
            aux.as_deref(),
        )
        .unwrap();
        assert_eq!(hdr, vec.header_value, "owner header {}", vec.name);
        let att = parse_owner_attestation(&hdr).unwrap();
        let canon = owner_canonical_string(&vec.agent_pub_hex, &att.scope_host, att.issued_at);
        assert_eq!(canon, vec.canonical, "owner canonical {}", vec.name);
        assert!(verify_signature(
            &att.alg,
            &att.owner_pub,
            &att.sig_bytes,
            &canon
        ));
    }

    for bad in &vf.invalid_headers {
        assert!(
            parse_header(&bad.header).is_err(),
            "expected invalid header {} to fail",
            bad.name
        );
    }
}

struct MapPerms(Mutex<HashMap<String, Vec<String>>>);

#[async_trait]
impl PermissionStore for MapPerms {
    async fn permissions_for_principal(&self, principal_id: &str) -> Result<Vec<String>, String> {
        Ok(self
            .0
            .lock()
            .unwrap()
            .get(principal_id)
            .cloned()
            .unwrap_or_default())
    }
}

fn build_axum_request(
    method: &str,
    url: &str,
    headers: Vec<(String, String)>,
    body: &str,
) -> Request {
    let uri: http::Uri = url.parse().unwrap();
    let host = uri.authority().unwrap().as_str().to_string();
    let pq = uri.path_and_query().map(|p| p.as_str()).unwrap_or("/");
    let mut builder = Request::builder()
        .method(method)
        .uri(pq)
        .header("host", host);
    for (k, v) in headers {
        builder = builder.header(
            HeaderName::from_bytes(k.as_bytes()).unwrap(),
            HeaderValue::from_str(&v).unwrap(),
        );
    }
    builder.body(Body::from(body.to_string())).unwrap()
}

#[tokio::test]
async fn axum_layer_security_tampering_skew_replay_and_body_limit() {
    let now = 1_700_000_100i64;
    let key = PrivateKey::generate(ALG_ED25519).unwrap();
    let bindings = Arc::new(InMemoryBindingStore::new([PublicKeyBinding {
        id: "b1".to_string(),
        pubkey: key.public_hex(),
        algorithm: ALG_ED25519.to_string(),
        principal_id: "user-1".to_string(),
        principal_kind: "user".to_string(),
        pinned_owner_pubkey: None,
        pinned_owner_principal_id: None,
        revoked_at_secs: None,
        disabled: false,
    }]));
    let nonce_store = Arc::new(InProcessMemoryStore::new("cache"));

    let verifier = Arc::new(
        KeySigVerifier::new(KeySigConfig {
            max_clock_skew_secs: 60,
            nonce_store: Some(nonce_store),
            max_body_bytes: 64,
            bindings: Some(bindings.clone()),
            clock: Some(Arc::new(move || now)),
            ..KeySigConfig::default()
        })
        .unwrap(),
    );
    let auth = Arc::new(KeySigAuthenticator::new(verifier.clone()));

    let app = Router::new()
        .route(
            "/v1/items",
            post({
                let auth = auth.clone();
                move |req: Request| {
                    let auth = auth.clone();
                    async move {
                        let (parts, body) = req.into_parts();
                        let principal = auth.authenticate(&parts).await.unwrap().unwrap();
                        let bytes = axum::body::to_bytes(body, 1024).await.unwrap();
                        format!("{}:{}", principal.subject, String::from_utf8_lossy(&bytes))
                    }
                }
            }),
        )
        .layer(KeySigLayer::new(verifier));

    let sign = |method: &str, url: &str, body: &str, ts: i64, nonce: &str| {
        let nonce_owned = nonce.to_string();
        KeypairSigner::new(key.clone())
            .with_clock(move || ts)
            .with_nonce_generator(move || nonce_owned.clone())
            .sign_headers(method, url, body.as_bytes())
            .unwrap()
    };

    // Valid request succeeds and body is intact.
    let hdrs = sign(
        "POST",
        "https://api.example.org/v1/items?a=1",
        r#"{"ok":true}"#,
        now,
        "n1",
    );
    let resp = app
        .clone()
        .oneshot(build_axum_request(
            "POST",
            "https://api.example.org/v1/items?a=1",
            hdrs.clone(),
            r#"{"ok":true}"#,
        ))
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::OK);
    let body = axum::body::to_bytes(resp.into_body(), 1024).await.unwrap();
    assert_eq!(&body[..], br#"user-1:{"ok":true}"#);

    // Replayed nonce -> 401.
    let resp = app
        .clone()
        .oneshot(build_axum_request(
            "POST",
            "https://api.example.org/v1/items?a=1",
            hdrs,
            r#"{"ok":true}"#,
        ))
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::UNAUTHORIZED);

    // 1-byte body tamper -> 401.
    let hdrs = sign(
        "POST",
        "https://api.example.org/v1/items?a=1",
        r#"{"ok":true}"#,
        now,
        "n2",
    );
    let resp = app
        .clone()
        .oneshot(build_axum_request(
            "POST",
            "https://api.example.org/v1/items?a=1",
            hdrs,
            r#"{"ok":truf}"#,
        ))
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::UNAUTHORIZED);

    // Tampered query -> 401.
    let hdrs = sign(
        "POST",
        "https://api.example.org/v1/items?a=1",
        r#"{"ok":true}"#,
        now,
        "n3",
    );
    let resp = app
        .clone()
        .oneshot(build_axum_request(
            "POST",
            "https://api.example.org/v1/items?a=2",
            hdrs,
            r#"{"ok":true}"#,
        ))
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::UNAUTHORIZED);

    // Conflicting X-Forwarded-Host -> 401.
    let mut hdrs = sign(
        "POST",
        "https://api.example.org/v1/items?a=1",
        r#"{"ok":true}"#,
        now,
        "n4",
    );
    hdrs.push((
        "X-Forwarded-Host".to_string(),
        "spoof.example.org".to_string(),
    ));
    let resp = app
        .clone()
        .oneshot(build_axum_request(
            "POST",
            "https://api.example.org/v1/items?a=1",
            hdrs,
            r#"{"ok":true}"#,
        ))
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::UNAUTHORIZED);

    // Expired timestamp -> 401.
    let hdrs = sign(
        "POST",
        "https://api.example.org/v1/items?a=1",
        r#"{"ok":true}"#,
        now - 61,
        "n5",
    );
    let resp = app
        .clone()
        .oneshot(build_axum_request(
            "POST",
            "https://api.example.org/v1/items?a=1",
            hdrs,
            r#"{"ok":true}"#,
        ))
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::UNAUTHORIZED);

    // Oversized body (> 64 bytes) -> 413.
    let big = "a".repeat(100);
    let hdrs = sign(
        "POST",
        "https://api.example.org/v1/items?a=1",
        &big,
        now,
        "n6",
    );
    let resp = app
        .clone()
        .oneshot(build_axum_request(
            "POST",
            "https://api.example.org/v1/items?a=1",
            hdrs,
            &big,
        ))
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::PAYLOAD_TOO_LARGE);

    // Revoked key -> 401.
    bindings.put(PublicKeyBinding {
        id: "b1".to_string(),
        pubkey: key.public_hex(),
        algorithm: ALG_ED25519.to_string(),
        principal_id: "user-1".to_string(),
        principal_kind: "user".to_string(),
        pinned_owner_pubkey: None,
        pinned_owner_principal_id: None,
        revoked_at_secs: Some(now - 1),
        disabled: false,
    });
    let hdrs = sign(
        "POST",
        "https://api.example.org/v1/items?a=1",
        r#"{"ok":true}"#,
        now,
        "n7",
    );
    let resp = app
        .oneshot(build_axum_request(
            "POST",
            "https://api.example.org/v1/items?a=1",
            hdrs,
            r#"{"ok":true}"#,
        ))
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::UNAUTHORIZED);
}

#[tokio::test]
async fn replay_fail_closed_vs_graceful_degrade() {
    let now = 1_700_000_100i64;
    let key = PrivateKey::generate(ALG_ED25519).unwrap();
    let bindings = Arc::new(InMemoryBindingStore::new([PublicKeyBinding {
        id: "b1".to_string(),
        pubkey: key.public_hex(),
        algorithm: ALG_ED25519.to_string(),
        principal_id: "u1".to_string(),
        principal_kind: "user".to_string(),
        pinned_owner_pubkey: None,
        pinned_owner_principal_id: None,
        revoked_at_secs: None,
        disabled: false,
    }]));

    for (fail_closed, expect_err) in [(true, true), (false, false)] {
        let verifier = KeySigVerifier::new(KeySigConfig {
            nonce_store: Some(Arc::new(DisabledMemoryStore::new("cache"))),
            replay_fail_closed: fail_closed,
            bindings: Some(bindings.clone()),
            clock: Some(Arc::new(move || now)),
            ..KeySigConfig::default()
        })
        .unwrap();
        let hdrs = KeypairSigner::new(key.clone())
            .with_clock(move || now)
            .sign_headers("GET", "https://api.example.org/ping", &[])
            .unwrap();
        let req = build_axum_request("GET", "https://api.example.org/ping", hdrs, "");
        let res = verifier
            .verify_request(req.method(), req.uri(), req.headers(), &[])
            .await;
        assert_eq!(res.is_err(), expect_err);
        if expect_err {
            assert_eq!(res.unwrap_err().status, StatusCode::SERVICE_UNAVAILABLE);
        }
    }
}

#[tokio::test]
async fn agent_owner_pinning_mismatch_and_permission_intersection() {
    let now = 1_700_000_200i64;
    let owner1 = PrivateKey::generate(ALG_ED25519).unwrap();
    let owner2 = PrivateKey::generate(ALG_SCHNORR).unwrap();
    let agent = PrivateKey::generate(ALG_ED25519).unwrap();

    let bindings = Arc::new(InMemoryBindingStore::new([
        PublicKeyBinding {
            id: "o1".to_string(),
            pubkey: owner1.public_hex(),
            algorithm: ALG_ED25519.to_string(),
            principal_id: "owner-1".to_string(),
            principal_kind: "user".to_string(),
            pinned_owner_pubkey: None,
            pinned_owner_principal_id: None,
            revoked_at_secs: None,
            disabled: false,
        },
        PublicKeyBinding {
            id: "o2".to_string(),
            pubkey: owner2.public_hex(),
            algorithm: ALG_SCHNORR.to_string(),
            principal_id: "owner-2".to_string(),
            principal_kind: "user".to_string(),
            pinned_owner_pubkey: None,
            pinned_owner_principal_id: None,
            revoked_at_secs: None,
            disabled: false,
        },
        PublicKeyBinding {
            id: "a1".to_string(),
            pubkey: agent.public_hex(),
            algorithm: ALG_ED25519.to_string(),
            principal_id: "agent-1".to_string(),
            principal_kind: "agent".to_string(),
            pinned_owner_pubkey: None,
            pinned_owner_principal_id: None,
            revoked_at_secs: None,
            disabled: false,
        },
    ]));
    let perms = Arc::new(MapPerms(Mutex::new(HashMap::from([
        (
            "agent-1".to_string(),
            vec![
                "orders.read".to_string(),
                "orders.write".to_string(),
                "billing.refund".to_string(),
            ],
        ),
        ("owner-1".to_string(), vec!["orders".to_string()]),
    ]))));

    let verifier = KeySigVerifier::new(KeySigConfig {
        require_owner_attestation_for_agents: true,
        bindings: Some(bindings),
        permissions: Some(perms),
        clock: Some(Arc::new(move || now)),
        ..KeySigConfig::default()
    })
    .unwrap();

    // Unpinned agent without attestation -> 401.
    let hdrs = KeypairSigner::new(agent.clone())
        .with_clock(move || now)
        .sign_headers("GET", "https://api.example.org/orders", &[])
        .unwrap();
    let req = build_axum_request("GET", "https://api.example.org/orders", hdrs, "");
    let err = verifier
        .verify_request(req.method(), req.uri(), req.headers(), &[])
        .await
        .unwrap_err();
    assert_eq!(err.status, StatusCode::UNAUTHORIZED);

    // First owner pins successfully and intersects permissions.
    let att1 =
        sign_owner_attestation(&owner1, &agent.public_hex(), "api.example.org", now, None).unwrap();
    let hdrs = KeypairSigner::new(agent.clone())
        .with_clock(move || now)
        .with_owner_attestation(att1)
        .sign_headers("GET", "https://api.example.org/orders", &[])
        .unwrap();
    let req = build_axum_request("GET", "https://api.example.org/orders", hdrs, "");
    let principal = verifier
        .verify_request(req.method(), req.uri(), req.headers(), &[])
        .await
        .unwrap()
        .unwrap();
    assert_eq!(principal.kind, PrincipalKind::Agent);
    assert_eq!(
        principal.acting_for.as_ref().map(|a| a.subject.as_str()),
        Some("owner-1")
    );
    assert_eq!(principal.permissions, vec!["orders.read", "orders.write"]);

    // Second owner attempt -> 403 owner_mismatch.
    let att2 =
        sign_owner_attestation(&owner2, &agent.public_hex(), "api.example.org", now, None).unwrap();
    let hdrs = KeypairSigner::new(agent.clone())
        .with_clock(move || now)
        .with_owner_attestation(att2)
        .sign_headers("GET", "https://api.example.org/orders", &[])
        .unwrap();
    let req = build_axum_request("GET", "https://api.example.org/orders", hdrs, "");
    let err = verifier
        .verify_request(req.method(), req.uri(), req.headers(), &[])
        .await
        .unwrap_err();
    assert_eq!(err.status, StatusCode::FORBIDDEN);
    assert_eq!(err.code, CODE_OWNER_MISMATCH);
}

struct ScriptedJwks {
    body: String,
    fail: AtomicBool,
    fetches: AtomicUsize,
}

#[async_trait]
impl JwksFetcher for ScriptedJwks {
    async fn fetch_jwks(&self, _url: &str) -> Result<String, String> {
        self.fetches.fetch_add(1, Ordering::SeqCst);
        if self.fail.load(Ordering::SeqCst) {
            return Err("idp down".to_string());
        }
        Ok(self.body.clone())
    }
}

#[tokio::test]
async fn federated_voucher_verification_and_actor_kind() {
    let clock_val = Arc::new(Mutex::new(1_700_001_000i64));
    let clock = {
        let c = clock_val.clone();
        Arc::new(move || *c.lock().unwrap())
    };
    let idp_seed = [42u8; 32];
    let idp_key = PrivateKey::new(ALG_ED25519, &idp_seed).unwrap();
    let client_key = PrivateKey::generate(ALG_ED25519).unwrap();
    let other_key = PrivateKey::generate(ALG_ED25519).unwrap();

    let jwks = serde_json::json!({
        "keys": [ed25519_public_jwk("idp-k1", idp_key.public_bytes())]
    })
    .to_string();
    let fetcher = Arc::new(ScriptedJwks {
        body: jwks,
        fail: AtomicBool::new(false),
        fetches: AtomicUsize::new(0),
    });

    let voucher_verifier = Arc::new(
        VoucherVerifier::new(
            FederatedIssuerConfig {
                enabled: true,
                jwks_url: "https://idp.example.org/.well-known/jwks.json".to_string(),
                issuer: "https://idp.example.org".to_string(),
                audience: "https://api.example.org".to_string(),
                max_voucher_ttl_secs: 3600,
                max_clock_skew_secs: 60,
                jwks_max_age: Duration::from_secs(300),
                stale_while_revalidate: Duration::from_secs(600),
                refresh_min_interval: Duration::from_secs(30),
            },
            fetcher.clone(),
            Some(clock.clone()),
        )
        .unwrap(),
    );

    let verifier = KeySigVerifier::new(KeySigConfig {
        federated_issuer: FederatedIssuerConfig {
            enabled: true,
            ..FederatedIssuerConfig::default()
        },
        voucher_verifier: Some(voucher_verifier),
        clock: Some(clock.clone()),
        ..KeySigConfig::default()
    })
    .unwrap();

    let verify_voucher = |claims: serde_json::Value| {
        let tok = sign_ed25519_voucher(&idp_seed, "idp-k1", &claims).unwrap();
        let now = clock();
        let hdrs = KeypairSigner::new(client_key.clone())
            .with_clock(move || now)
            .with_voucher(tok)
            .sign_headers("GET", "https://api.example.org/me", &[])
            .unwrap();
        let req = build_axum_request("GET", "https://api.example.org/me", hdrs, "");
        let v = &verifier;
        async move {
            v.verify_request(req.method(), req.uri(), req.headers(), &[])
                .await
        }
    };

    let now = clock();
    // Valid person voucher -> PrincipalKind::User.
    let p = verify_voucher(serde_json::json!({
        "iss": "https://idp.example.org",
        "aud": "https://api.example.org",
        "sub": "alice",
        "pubkey": client_key.public_hex(),
        "actor_kind": ACTOR_KIND_PERSON,
        "iat": now - 10,
        "exp": now + 600,
    }))
    .await
    .unwrap()
    .unwrap();
    assert_eq!(p.kind, PrincipalKind::User);

    // Workload voucher -> PrincipalKind::Extension (not User/person for D200 Approvals).
    let p = verify_voucher(serde_json::json!({
        "iss": "https://idp.example.org",
        "aud": "https://api.example.org",
        "sub": "ci-runner",
        "pubkey": client_key.public_hex(),
        "actor_kind": ACTOR_KIND_WORKLOAD,
        "iat": now - 10,
        "exp": now + 600,
    }))
    .await
    .unwrap()
    .unwrap();
    assert_eq!(p.kind, PrincipalKind::Extension);

    // Expired voucher -> 401.
    let err = verify_voucher(serde_json::json!({
        "iss": "https://idp.example.org",
        "aud": "https://api.example.org",
        "sub": "alice",
        "pubkey": client_key.public_hex(),
        "actor_kind": ACTOR_KIND_PERSON,
        "iat": now - 100,
        "exp": now - 1,
    }))
    .await
    .unwrap_err();
    assert_eq!(err.status, StatusCode::UNAUTHORIZED);

    // Mismatched voucher.pubkey -> 401.
    let err = verify_voucher(serde_json::json!({
        "iss": "https://idp.example.org",
        "aud": "https://api.example.org",
        "sub": "alice",
        "pubkey": other_key.public_hex(),
        "actor_kind": ACTOR_KIND_PERSON,
        "iat": now - 10,
        "exp": now + 600,
    }))
    .await
    .unwrap_err();
    assert_eq!(err.status, StatusCode::UNAUTHORIZED);

    // Stale-while-revalidate succeeds within window and fails closed past window.
    fetcher.fail.store(true, Ordering::SeqCst);
    *clock_val.lock().unwrap() = now + 360;
    let p = verify_voucher(serde_json::json!({
        "iss": "https://idp.example.org",
        "aud": "https://api.example.org",
        "sub": "alice",
        "pubkey": client_key.public_hex(),
        "actor_kind": ACTOR_KIND_PERSON,
        "iat": now + 350,
        "exp": now + 900,
    }))
    .await
    .unwrap()
    .unwrap();
    assert_eq!(p.subject, "alice");

    *clock_val.lock().unwrap() = now + 1000;
    let err = verify_voucher(serde_json::json!({
        "iss": "https://idp.example.org",
        "aud": "https://api.example.org",
        "sub": "alice",
        "pubkey": client_key.public_hex(),
        "actor_kind": ACTOR_KIND_PERSON,
        "iat": now + 990,
        "exp": now + 1500,
    }))
    .await
    .unwrap_err();
    assert_eq!(err.status, StatusCode::SERVICE_UNAVAILABLE);
}
