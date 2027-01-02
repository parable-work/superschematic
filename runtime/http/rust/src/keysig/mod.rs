//! Request-bound keypair HTTP signing (KeySig v1), immutable first-owner agent
//! key attestation, and stateless federated identity voucher verification (#929).
//!
//! Uses `aws-lc-rs` for Ed25519, SHA-256, and JWS verification (`crate::jws`) plus
//! a self-contained BIP-340 Schnorr implementation in `schnorr.rs`.

mod schnorr;

use crate::auth::{
    has_any_permission, ActingFor, Authenticator, Credential, CredentialKind, Principal,
    PrincipalKind,
};
use crate::jws::{self, Jws, JwsAlgorithm, PublicKey as JwsPublicKey};
use crate::memorystore::{MemoryStore, MemoryStoreError, Ref as MemoryRef};
use crate::ApiError;
use async_trait::async_trait;
use aws_lc_rs::digest;
use aws_lc_rs::rand::{SecureRandom, SystemRandom};
use aws_lc_rs::signature::{self, Ed25519KeyPair, KeyPair, UnparsedPublicKey};
use http::header::AUTHORIZATION;
use http::request::Parts;
use http::{HeaderMap, Method, StatusCode, Uri};
use serde_json::{Map, Value};
use std::collections::HashMap;
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

pub const SCHEME: &str = "KeySig";
pub const VERSION: &str = "v1";
pub const ALG_ED25519: &str = "ed25519";
pub const ALG_SCHNORR: &str = "secp256k1-schnorr";
pub const EMPTY_BODY_SHA256: &str =
    "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855";

pub const HEADER_VOUCHER: &str = "x-identity-voucher";
pub const HEADER_OWNER_ATTESTATION: &str = "x-agent-owner-attestation";
pub const CODE_OWNER_MISMATCH: &str = "owner_mismatch";

pub const ACTOR_KIND_PERSON: &str = "person";
pub const ACTOR_KIND_AGENT: &str = "agent";
pub const ACTOR_KIND_WORKLOAD: &str = "workload";

const DEFAULT_MAX_CLOCK_SKEW_SECS: i64 = 60;
const DEFAULT_MAX_BODY_BYTES: usize = 10 * 1024 * 1024;
const DEFAULT_MAX_VOUCHER_TTL_SECS: i64 = 3600;
const DEFAULT_JWKS_MAX_AGE_SECS: u64 = 3600;
const DEFAULT_JWKS_STALE_WINDOW_SECS: u64 = 900;
const DEFAULT_JWKS_REFRESH_MIN_INTERVAL_SECS: u64 = 60;

pub fn hex_encode(bytes: &[u8]) -> String {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    let mut out = String::with_capacity(bytes.len() * 2);
    for &b in bytes {
        out.push(HEX[(b >> 4) as usize] as char);
        out.push(HEX[(b & 0x0f) as usize] as char);
    }
    out
}

pub fn hex_decode(s: &str) -> Result<Vec<u8>, String> {
    if !s.len().is_multiple_of(2) {
        return Err("keysig: odd-length hex string".to_string());
    }
    let bytes = s.as_bytes();
    let mut out = Vec::with_capacity(bytes.len() / 2);
    for pair in bytes.as_chunks::<2>().0 {
        let hi = hex_nibble(pair[0])?;
        let lo = hex_nibble(pair[1])?;
        out.push((hi << 4) | lo);
    }
    Ok(out)
}

fn hex_nibble(b: u8) -> Result<u8, String> {
    match b {
        b'0'..=b'9' => Ok(b - b'0'),
        b'a'..=b'f' => Ok(b - b'a' + 10),
        b'A'..=b'F' => Ok(b - b'A' + 10),
        _ => Err("keysig: invalid hex character".to_string()),
    }
}

pub fn body_sha256(body: &[u8]) -> String {
    let d = digest::digest(&digest::SHA256, body);
    hex_encode(d.as_ref())
}

pub fn canonical_string(
    method: &str,
    host: &str,
    path_and_query: &str,
    body_sha256_hex: &str,
    ts: i64,
    nonce: &str,
) -> String {
    let pq = if path_and_query.is_empty() {
        "/"
    } else {
        path_and_query
    };
    format!(
        "{VERSION}\n{}\n{}\n{pq}\n{body_sha256_hex}\n{ts}\n{nonce}",
        method.to_ascii_uppercase(),
        host.to_ascii_lowercase()
    )
}

pub fn owner_canonical_string(agent_pub_hex: &str, scope_host: &str, issued_at: i64) -> String {
    format!(
        "v1-owner\n{}\n{}\n{issued_at}",
        agent_pub_hex.to_ascii_lowercase(),
        scope_host.to_ascii_lowercase()
    )
}

pub fn known_alg(alg: &str) -> bool {
    alg == ALG_ED25519 || alg == ALG_SCHNORR
}

fn signing_message(alg: &str, canonical: &str) -> Vec<u8> {
    if alg == ALG_SCHNORR {
        digest::digest(&digest::SHA256, canonical.as_bytes())
            .as_ref()
            .to_vec()
    } else {
        canonical.as_bytes().to_vec()
    }
}

pub fn verify_signature(alg: &str, pub_key: &[u8], sig: &[u8], canonical: &str) -> bool {
    if pub_key.len() != 32 || sig.len() != 64 {
        return false;
    }
    let msg = signing_message(alg, canonical);
    match alg {
        ALG_ED25519 => UnparsedPublicKey::new(&signature::ED25519, pub_key)
            .verify(&msg, sig)
            .is_ok(),
        ALG_SCHNORR => schnorr::schnorr_verify(pub_key, &msg, sig),
        _ => false,
    }
}

#[derive(Clone)]
pub struct PrivateKey {
    pub alg: String,
    secret: [u8; 32],
    public: [u8; 32],
}

impl PrivateKey {
    pub fn new(alg: &str, secret: &[u8]) -> Result<Self, String> {
        let arr: [u8; 32] = secret
            .try_into()
            .map_err(|_| format!("keysig: {alg} private key must be 32 bytes"))?;
        let public = match alg {
            ALG_ED25519 => {
                let kp = Ed25519KeyPair::from_seed_unchecked(&arr)
                    .map_err(|_| "keysig: invalid Ed25519 seed".to_string())?;
                let mut p = [0u8; 32];
                p.copy_from_slice(kp.public_key().as_ref());
                p
            }
            ALG_SCHNORR => schnorr::schnorr_public_key(&arr)?,
            _ => return Err(format!("keysig: unknown algorithm {alg:?}")),
        };
        Ok(Self {
            alg: alg.to_string(),
            secret: arr,
            public,
        })
    }

    pub fn generate(alg: &str) -> Result<Self, String> {
        let rng = SystemRandom::new();
        loop {
            let mut secret = [0u8; 32];
            rng.fill(&mut secret)
                .map_err(|_| "keysig: random generation failed".to_string())?;
            match Self::new(alg, &secret) {
                Ok(key) => return Ok(key),
                Err(_) if alg == ALG_SCHNORR => continue,
                Err(e) => return Err(e),
            }
        }
    }

    pub fn public_bytes(&self) -> &[u8; 32] {
        &self.public
    }

    pub fn public_hex(&self) -> String {
        hex_encode(&self.public)
    }

    pub fn sign(&self, canonical: &str) -> Result<Vec<u8>, String> {
        if self.alg == ALG_SCHNORR {
            let mut aux = [0u8; 32];
            SystemRandom::new()
                .fill(&mut aux)
                .map_err(|_| "keysig: random generation failed".to_string())?;
            self.sign_with_aux(canonical, Some(&aux))
        } else {
            self.sign_with_aux(canonical, None)
        }
    }

    pub fn sign_with_aux(&self, canonical: &str, aux: Option<&[u8]>) -> Result<Vec<u8>, String> {
        let msg = signing_message(&self.alg, canonical);
        match self.alg.as_str() {
            ALG_ED25519 => {
                let kp = Ed25519KeyPair::from_seed_unchecked(&self.secret)
                    .map_err(|_| "keysig: invalid Ed25519 seed".to_string())?;
                Ok(kp.sign(&msg).as_ref().to_vec())
            }
            ALG_SCHNORR => {
                let aux_bytes =
                    aux.ok_or_else(|| "keysig: BIP-340 requires aux bytes".to_string())?;
                Ok(schnorr::schnorr_sign(&self.secret, &msg, aux_bytes)?.to_vec())
            }
            _ => Err("keysig: unsupported algorithm".to_string()),
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ParsedHeader {
    pub version: String,
    pub alg: String,
    pub pub_hex: String,
    pub pub_bytes: [u8; 32],
    pub ts: i64,
    pub nonce: String,
    pub body_sha256: String,
    pub sig_hex: String,
    pub sig_bytes: [u8; 64],
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct OwnerAttestation {
    pub version: String,
    pub alg: String,
    pub owner_pub_hex: String,
    pub owner_pub: [u8; 32],
    pub scope_host: String,
    pub issued_at: i64,
    pub sig_hex: String,
    pub sig_bytes: [u8; 64],
}

pub fn has_keysig_header(headers: &HeaderMap) -> bool {
    let Some(raw) = headers.get(AUTHORIZATION).and_then(|v| v.to_str().ok()) else {
        return false;
    };
    let s = raw.trim();
    if s.len() < SCHEME.len() || !s[..SCHEME.len()].eq_ignore_ascii_case(SCHEME) {
        return false;
    }
    s.len() == SCHEME.len() || matches!(s.as_bytes()[SCHEME.len()], b' ' | b'\t')
}

pub fn format_header(
    alg: &str,
    pub_hex: &str,
    ts: i64,
    nonce: &str,
    body_sha256_hex: &str,
    sig_hex: &str,
) -> String {
    format!(
        "{SCHEME} {VERSION}, alg=\"{alg}\", pub=\"{}\", ts=\"{ts}\", nonce=\"{nonce}\", body_sha256=\"{}\", sig=\"{}\"",
        pub_hex.to_ascii_lowercase(),
        body_sha256_hex.to_ascii_lowercase(),
        sig_hex.to_ascii_lowercase()
    )
}

pub fn parse_header(raw: &str) -> Result<ParsedHeader, String> {
    let s = raw.trim();
    if s.len() <= SCHEME.len()
        || !s[..SCHEME.len()].eq_ignore_ascii_case(SCHEME)
        || !matches!(s.as_bytes()[SCHEME.len()], b' ' | b'\t')
    {
        return Err("keysig: Authorization header does not use KeySig scheme".to_string());
    }
    let rest = s[SCHEME.len()..].trim();
    let (ver, param_str) = rest
        .split_once(',')
        .ok_or_else(|| "keysig: missing version or parameters".to_string())?;
    let ver = ver.trim();
    if ver != VERSION {
        return Err(format!("keysig: unsupported version {ver:?}"));
    }
    let params = parse_quoted_params(param_str)?;
    const REQUIRED: [&str; 6] = ["alg", "pub", "ts", "nonce", "body_sha256", "sig"];
    if params.len() != REQUIRED.len() {
        return Err("keysig: unexpected parameter count".to_string());
    }
    for k in REQUIRED {
        if !params.contains_key(k) {
            return Err(format!("keysig: missing parameter {k:?}"));
        }
    }
    let alg = params["alg"].clone();
    if !known_alg(&alg) {
        return Err(format!("keysig: unknown algorithm {alg:?}"));
    }
    let (pub_hex, pub_vec) = decode_fixed_lower_hex(&params["pub"], 32, "pub")?;
    let pub_bytes: [u8; 32] = pub_vec.try_into().unwrap();
    let ts: i64 = params["ts"]
        .parse()
        .map_err(|_| "keysig: invalid ts".to_string())?;
    let nonce = params["nonce"].clone();
    if nonce.is_empty() || nonce.len() > 128 || has_forbidden_token_char(&nonce) {
        return Err("keysig: invalid nonce".to_string());
    }
    let (body_sha256, _) = decode_fixed_lower_hex(&params["body_sha256"], 32, "body_sha256")?;
    let (sig_hex, sig_vec) = decode_fixed_lower_hex(&params["sig"], 64, "sig")?;
    let sig_bytes: [u8; 64] = sig_vec.try_into().unwrap();
    Ok(ParsedHeader {
        version: ver.to_string(),
        alg,
        pub_hex,
        pub_bytes,
        ts,
        nonce,
        body_sha256,
        sig_hex,
        sig_bytes,
    })
}

pub fn format_owner_attestation(
    alg: &str,
    owner_pub_hex: &str,
    scope_host: &str,
    issued_at: i64,
    sig_hex: &str,
) -> String {
    format!(
        "{VERSION}, alg=\"{alg}\", owner_pub=\"{}\", scope_host=\"{}\", issued_at=\"{issued_at}\", sig=\"{}\"",
        owner_pub_hex.to_ascii_lowercase(),
        scope_host.to_ascii_lowercase(),
        sig_hex.to_ascii_lowercase()
    )
}

pub fn parse_owner_attestation(raw: &str) -> Result<OwnerAttestation, String> {
    let s = raw.trim();
    let (ver, param_str) = s
        .split_once(',')
        .ok_or_else(|| "keysig: malformed owner attestation".to_string())?;
    let ver = ver.trim();
    if ver != VERSION {
        return Err(format!(
            "keysig: unsupported owner attestation version {ver:?}"
        ));
    }
    let params = parse_quoted_params(param_str)?;
    const REQUIRED: [&str; 5] = ["alg", "owner_pub", "scope_host", "issued_at", "sig"];
    if params.len() != REQUIRED.len() {
        return Err("keysig: owner attestation unexpected parameter count".to_string());
    }
    for k in REQUIRED {
        if !params.contains_key(k) {
            return Err(format!("keysig: owner attestation missing {k:?}"));
        }
    }
    let alg = params["alg"].clone();
    if !known_alg(&alg) {
        return Err(format!(
            "keysig: owner attestation unknown algorithm {alg:?}"
        ));
    }
    let (owner_pub_hex, owner_vec) = decode_fixed_lower_hex(&params["owner_pub"], 32, "owner_pub")?;
    let owner_pub: [u8; 32] = owner_vec.try_into().unwrap();
    let scope_host = params["scope_host"].trim().to_ascii_lowercase();
    if scope_host.is_empty() || has_forbidden_token_char(&scope_host) {
        return Err("keysig: owner attestation invalid scope_host".to_string());
    }
    let issued_at: i64 = params["issued_at"]
        .parse()
        .map_err(|_| "keysig: owner attestation invalid issued_at".to_string())?;
    let (sig_hex, sig_vec) = decode_fixed_lower_hex(&params["sig"], 64, "sig")?;
    let sig_bytes: [u8; 64] = sig_vec.try_into().unwrap();
    Ok(OwnerAttestation {
        version: ver.to_string(),
        alg,
        owner_pub_hex,
        owner_pub,
        scope_host,
        issued_at,
        sig_hex,
        sig_bytes,
    })
}

pub fn sign_owner_attestation(
    owner_key: &PrivateKey,
    agent_pub_hex: &str,
    scope_host: &str,
    issued_at: i64,
    aux: Option<&[u8]>,
) -> Result<String, String> {
    let canon = owner_canonical_string(agent_pub_hex, scope_host, issued_at);
    let sig = if aux.is_some() {
        owner_key.sign_with_aux(&canon, aux)?
    } else {
        owner_key.sign(&canon)?
    };
    Ok(format_owner_attestation(
        &owner_key.alg,
        &owner_key.public_hex(),
        scope_host,
        issued_at,
        &hex_encode(&sig),
    ))
}

fn parse_quoted_params(input: &str) -> Result<HashMap<String, String>, String> {
    let mut out = HashMap::new();
    let mut rest = input.trim();
    if rest.is_empty() {
        return Err("keysig: empty parameter list".to_string());
    }
    while !rest.is_empty() {
        let (raw_key, after_eq) = rest
            .split_once('=')
            .ok_or_else(|| "keysig: malformed parameter".to_string())?;
        let key = raw_key.trim();
        if key.is_empty() || has_forbidden_token_char(key) {
            return Err(format!("keysig: invalid parameter name {key:?}"));
        }
        if out.contains_key(key) {
            return Err(format!("keysig: duplicate parameter {key:?}"));
        }
        let val_part = after_eq.trim();
        let Some(after_quote) = val_part.strip_prefix('"') else {
            return Err(format!("keysig: parameter {key:?} must be double-quoted"));
        };
        let (val, tail) = after_quote
            .split_once('"')
            .ok_or_else(|| format!("keysig: unterminated quote for {key:?}"))?;
        if val.contains('\r') || val.contains('\n') {
            return Err(format!("keysig: control character in {key:?}"));
        }
        out.insert(key.to_string(), val.to_string());
        let tail = tail.trim();
        if tail.is_empty() {
            break;
        }
        let Some(after_comma) = tail.strip_prefix(',') else {
            return Err(format!("keysig: expected comma after {key:?}"));
        };
        rest = after_comma.trim();
        if rest.is_empty() {
            return Err("keysig: trailing comma in header".to_string());
        }
    }
    Ok(out)
}

fn decode_fixed_lower_hex(
    raw: &str,
    want_bytes: usize,
    field: &str,
) -> Result<(String, Vec<u8>), String> {
    if raw.len() != want_bytes * 2 || raw.bytes().any(|b| b.is_ascii_uppercase()) {
        return Err(format!(
            "keysig: {field} must be {} lowercase hex characters",
            want_bytes * 2
        ));
    }
    let decoded = hex_decode(raw)?;
    Ok((raw.to_string(), decoded))
}

fn has_forbidden_token_char(s: &str) -> bool {
    s.bytes()
        .any(|c| c <= 0x20 || c >= 0x7f || c == b'"' || c == b',' || c == b'\\')
}

pub fn resolve_host(headers: &HeaderMap, uri: &Uri) -> Result<String, String> {
    let host_from_header = headers
        .get(http::header::HOST)
        .and_then(|v| v.to_str().ok())
        .map(|s| s.trim().to_ascii_lowercase())
        .filter(|s| !s.is_empty());
    let host_from_uri = uri
        .authority()
        .map(|a| a.as_str().trim().to_ascii_lowercase())
        .filter(|s| !s.is_empty());
    let host = host_from_header
        .or(host_from_uri)
        .ok_or_else(|| "keysig: missing Host header".to_string())?;
    if has_forbidden_token_char(&host) {
        return Err("keysig: invalid Host header".to_string());
    }
    for val in headers.get_all("x-forwarded-host") {
        let raw = val
            .to_str()
            .map_err(|_| "keysig: invalid X-Forwarded-Host header".to_string())?;
        if raw.contains(',') {
            return Err("keysig: conflicting multi-valued X-Forwarded-Host header".to_string());
        }
        let forwarded = raw.trim().to_ascii_lowercase();
        if forwarded.is_empty() || forwarded != host {
            return Err(format!(
                "keysig: X-Forwarded-Host {forwarded:?} conflicts with Host {host:?}"
            ));
        }
    }
    Ok(host)
}

#[derive(Clone, Debug)]
pub struct FederatedIssuerConfig {
    pub enabled: bool,
    pub jwks_url: String,
    pub issuer: String,
    pub audience: String,
    pub max_voucher_ttl_secs: i64,
    pub max_clock_skew_secs: i64,
    pub jwks_max_age: Duration,
    pub stale_while_revalidate: Duration,
    pub refresh_min_interval: Duration,
}

impl Default for FederatedIssuerConfig {
    fn default() -> Self {
        Self {
            enabled: false,
            jwks_url: String::new(),
            issuer: String::new(),
            audience: String::new(),
            max_voucher_ttl_secs: DEFAULT_MAX_VOUCHER_TTL_SECS,
            max_clock_skew_secs: DEFAULT_MAX_CLOCK_SKEW_SECS,
            jwks_max_age: Duration::from_secs(DEFAULT_JWKS_MAX_AGE_SECS),
            stale_while_revalidate: Duration::from_secs(DEFAULT_JWKS_STALE_WINDOW_SECS),
            refresh_min_interval: Duration::from_secs(DEFAULT_JWKS_REFRESH_MIN_INTERVAL_SECS),
        }
    }
}

#[derive(Clone, Debug)]
pub struct VoucherClaims {
    pub sub: String,
    pub iss: String,
    pub aud: String,
    pub actor_kind: String,
    pub pubkey: String,
    pub iat: i64,
    pub exp: i64,
    pub raw: Map<String, Value>,
}

#[async_trait]
pub trait JwksFetcher: Send + Sync + 'static {
    async fn fetch_jwks(&self, url: &str) -> Result<String, String>;
}

#[cfg(feature = "http-client")]
pub struct HttpJwksFetcher {
    client: reqwest::Client,
}

#[cfg(feature = "http-client")]
impl HttpJwksFetcher {
    pub fn new(client: reqwest::Client) -> Self {
        Self { client }
    }
}

#[cfg(feature = "http-client")]
#[async_trait]
impl JwksFetcher for HttpJwksFetcher {
    async fn fetch_jwks(&self, url: &str) -> Result<String, String> {
        let resp = self
            .client
            .get(url)
            .header(http::header::ACCEPT, "application/json")
            .send()
            .await
            .map_err(|e| format!("keysig: fetch JWKS {url}: {e}"))?;
        if !resp.status().is_success() {
            return Err(format!(
                "keysig: JWKS {url} returned HTTP {}",
                resp.status()
            ));
        }
        crate::http_client::DEFAULT
            .text(resp)
            .await
            .map_err(|e| format!("keysig: read JWKS {url}: {e}"))
    }
}

#[derive(Debug)]
pub struct VoucherError {
    pub unavailable: bool,
    pub message: String,
}

struct CachedJwksState {
    keys: Option<HashMap<String, JwsPublicKey>>,
    fetched_at_secs: i64,
    attempted_at_secs: i64,
}

pub struct VoucherVerifier {
    cfg: FederatedIssuerConfig,
    fetcher: Arc<dyn JwksFetcher>,
    clock: Arc<dyn Fn() -> i64 + Send + Sync>,
    cache: Mutex<CachedJwksState>,
}

impl VoucherVerifier {
    pub fn new(
        cfg: FederatedIssuerConfig,
        fetcher: Arc<dyn JwksFetcher>,
        clock: Option<Arc<dyn Fn() -> i64 + Send + Sync>>,
    ) -> Result<Self, String> {
        if cfg.jwks_url.is_empty() || cfg.issuer.is_empty() || cfg.audience.is_empty() {
            return Err(
                "keysig: federated issuer requires jwks_url, issuer, and audience".to_string(),
            );
        }
        Ok(Self {
            cfg,
            fetcher,
            clock: clock.unwrap_or_else(|| Arc::new(system_unix_secs)),
            cache: Mutex::new(CachedJwksState {
                keys: None,
                fetched_at_secs: 0,
                attempted_at_secs: 0,
            }),
        })
    }

    pub async fn verify(
        &self,
        token: &str,
        request_pub_hex: &str,
    ) -> Result<VoucherClaims, VoucherError> {
        let parsed = Jws::parse(token.trim()).ok_or_else(|| VoucherError {
            unavailable: false,
            message: "keysig: malformed voucher JWS".to_string(),
        })?;
        let raw_alg = parsed
            .header
            .get("alg")
            .and_then(Value::as_str)
            .unwrap_or("");
        let alg = JwsAlgorithm::from_header(raw_alg).ok_or_else(|| VoucherError {
            unavailable: false,
            message: format!("keysig: unsupported voucher alg {raw_alg:?}"),
        })?;
        let kid = parsed
            .header
            .get("kid")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .ok_or_else(|| VoucherError {
                unavailable: false,
                message: "keysig: voucher header missing kid".to_string(),
            })?;

        let key = self.lookup_key(kid).await?;
        if !key.verify(alg, parsed.signing_input.as_bytes(), &parsed.signature) {
            return Err(VoucherError {
                unavailable: false,
                message: "keysig: voucher signature verification failed".to_string(),
            });
        }

        let iss = parsed
            .payload
            .get("iss")
            .and_then(Value::as_str)
            .unwrap_or("");
        if iss != self.cfg.issuer {
            return Err(VoucherError {
                unavailable: false,
                message: "keysig: voucher issuer mismatch".to_string(),
            });
        }
        let aud_ok = match parsed.payload.get("aud") {
            Some(Value::String(s)) => s == &self.cfg.audience,
            Some(Value::Array(arr)) => arr
                .iter()
                .any(|v| v.as_str() == Some(self.cfg.audience.as_str())),
            _ => false,
        };
        if !aud_ok {
            return Err(VoucherError {
                unavailable: false,
                message: "keysig: voucher audience mismatch".to_string(),
            });
        }
        let sub = parsed
            .payload
            .get("sub")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .ok_or_else(|| VoucherError {
                unavailable: false,
                message: "keysig: voucher missing sub".to_string(),
            })?
            .to_string();

        let now = (self.clock)();
        let exp = parsed
            .payload
            .get("exp")
            .and_then(Value::as_i64)
            .ok_or_else(|| VoucherError {
                unavailable: false,
                message: "keysig: voucher missing exp".to_string(),
            })?;
        let iat = parsed
            .payload
            .get("iat")
            .and_then(Value::as_i64)
            .ok_or_else(|| VoucherError {
                unavailable: false,
                message: "keysig: voucher missing iat".to_string(),
            })?;
        if exp <= now {
            return Err(VoucherError {
                unavailable: false,
                message: "keysig: voucher expired".to_string(),
            });
        }
        if iat > now + self.cfg.max_clock_skew_secs {
            return Err(VoucherError {
                unavailable: false,
                message: "keysig: voucher issued in the future".to_string(),
            });
        }
        if let Some(nbf) = parsed.payload.get("nbf").and_then(Value::as_i64) {
            if nbf > now + self.cfg.max_clock_skew_secs {
                return Err(VoucherError {
                    unavailable: false,
                    message: "keysig: voucher not yet valid".to_string(),
                });
            }
        }
        if exp <= iat || (exp - iat) > self.cfg.max_voucher_ttl_secs {
            return Err(VoucherError {
                unavailable: false,
                message: "keysig: voucher ttl exceeds maximum".to_string(),
            });
        }

        let voucher_pub = extract_voucher_pubkey(&parsed.payload).map_err(|m| VoucherError {
            unavailable: false,
            message: m,
        })?;
        if voucher_pub != request_pub_hex.to_ascii_lowercase() {
            return Err(VoucherError {
                unavailable: false,
                message: "keysig: voucher pubkey does not match request signing key".to_string(),
            });
        }

        let actor_kind = parsed
            .payload
            .get("actor_kind")
            .and_then(Value::as_str)
            .unwrap_or("");
        if !matches!(
            actor_kind,
            ACTOR_KIND_PERSON | ACTOR_KIND_AGENT | ACTOR_KIND_WORKLOAD
        ) {
            return Err(VoucherError {
                unavailable: false,
                message: format!("keysig: invalid voucher actor_kind {actor_kind:?}"),
            });
        }

        Ok(VoucherClaims {
            sub,
            iss: self.cfg.issuer.clone(),
            aud: self.cfg.audience.clone(),
            actor_kind: actor_kind.to_string(),
            pubkey: voucher_pub,
            iat,
            exp,
            raw: parsed.payload,
        })
    }

    async fn lookup_key(&self, kid: &str) -> Result<JwsPublicKey, VoucherError> {
        let now = (self.clock)();
        let max_age = self.cfg.jwks_max_age.as_secs() as i64;
        let stale_limit = max_age + self.cfg.stale_while_revalidate.as_secs() as i64;
        let min_int = self.cfg.refresh_min_interval.as_secs() as i64;

        {
            let guard = self.cache.lock().unwrap();
            let age = now.saturating_sub(guard.fetched_at_secs);
            let existing = guard.keys.as_ref().and_then(|m| m.get(kid)).cloned();
            if let Some(ref k) = existing {
                if guard.keys.is_some() && age < max_age {
                    return Ok(k.clone());
                }
            }
            if guard.attempted_at_secs > 0 && now.saturating_sub(guard.attempted_at_secs) < min_int
            {
                if let Some(k) = existing {
                    if age < stale_limit {
                        return Ok(k);
                    }
                }
                if guard.keys.is_none() {
                    return Err(VoucherError {
                        unavailable: true,
                        message: "keysig: no cached JWKS".to_string(),
                    });
                }
                return Err(VoucherError {
                    unavailable: false,
                    message: format!("keysig: unknown voucher kid {kid:?}"),
                });
            }
        }

        {
            let mut guard = self.cache.lock().unwrap();
            guard.attempted_at_secs = now;
        }

        let fetched = self.fetcher.fetch_jwks(&self.cfg.jwks_url).await;
        let parsed = fetched.and_then(|body| parse_jwks_json(&body));

        let mut guard = self.cache.lock().unwrap();
        match parsed {
            Ok(map) => {
                guard.keys = Some(map);
                guard.fetched_at_secs = now;
                guard
                    .keys
                    .as_ref()
                    .and_then(|m| m.get(kid))
                    .cloned()
                    .ok_or_else(|| VoucherError {
                        unavailable: false,
                        message: format!("keysig: unknown voucher kid {kid:?}"),
                    })
            }
            Err(err) => {
                let age = now.saturating_sub(guard.fetched_at_secs);
                if let Some(k) = guard.keys.as_ref().and_then(|m| m.get(kid)).cloned() {
                    if age < stale_limit {
                        return Ok(k);
                    }
                }
                Err(VoucherError {
                    unavailable: true,
                    message: err,
                })
            }
        }
    }
}

fn parse_jwks_json(raw: &str) -> Result<HashMap<String, JwsPublicKey>, String> {
    let doc: Value =
        serde_json::from_str(raw).map_err(|e| format!("keysig: parse JWKS JSON: {e}"))?;
    let keys = doc
        .get("keys")
        .and_then(Value::as_array)
        .ok_or_else(|| "keysig: JWKS missing keys array".to_string())?;
    let mut out = HashMap::new();
    for item in keys {
        let Some(obj) = item.as_object() else {
            continue;
        };
        let Some(kid) = obj
            .get("kid")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
        else {
            continue;
        };
        if let Some(use_val) = obj.get("use").and_then(Value::as_str) {
            if !use_val.is_empty() && use_val != "sig" {
                continue;
            }
        }
        if out.contains_key(kid) {
            continue;
        }
        if let Ok(pk) = JwsPublicKey::from_jwk(obj) {
            out.insert(kid.to_string(), pk);
        }
    }
    Ok(out)
}

fn extract_voucher_pubkey(payload: &Map<String, Value>) -> Result<String, String> {
    if let Some(p) = payload
        .get("pubkey")
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
    {
        let lower = p.to_ascii_lowercase();
        let (hex, _) = decode_fixed_lower_hex(&lower, 32, "voucher.pubkey")?;
        return Ok(hex);
    }
    if let Some(cnf) = payload.get("cnf").and_then(Value::as_object) {
        if let Some(p) = cnf
            .get("pubkey")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
        {
            let lower = p.to_ascii_lowercase();
            let (hex, _) = decode_fixed_lower_hex(&lower, 32, "voucher.cnf.pubkey")?;
            return Ok(hex);
        }
        if let Some(jwk) = cnf.get("jwk").and_then(Value::as_object) {
            if let Some(x) = jwk.get("x").and_then(Value::as_str) {
                if let Some(raw) = jws::decode(x) {
                    if raw.len() == 32 {
                        return Ok(hex_encode(&raw));
                    }
                }
            }
        }
    }
    Err("keysig: voucher missing pubkey or cnf.jwk".to_string())
}

pub fn sign_ed25519_voucher(seed: &[u8; 32], kid: &str, claims: &Value) -> Result<String, String> {
    let kp = Ed25519KeyPair::from_seed_unchecked(seed)
        .map_err(|_| "keysig: invalid Ed25519 seed".to_string())?;
    let header = serde_json::json!({ "alg": "EdDSA", "typ": "JWT", "kid": kid });
    let h = jws::encode(header.to_string().as_bytes());
    let p = jws::encode(claims.to_string().as_bytes());
    let input = format!("{h}.{p}");
    let sig = kp.sign(input.as_bytes());
    Ok(format!("{input}.{}", jws::encode(sig.as_ref())))
}

pub fn ed25519_public_jwk(kid: &str, pub_bytes: &[u8; 32]) -> Value {
    serde_json::json!({
        "kty": "OKP",
        "crv": "Ed25519",
        "use": "sig",
        "kid": kid,
        "x": jws::encode(pub_bytes),
    })
}

#[derive(Clone, Debug)]
pub struct PublicKeyBinding {
    pub id: String,
    pub pubkey: String,
    pub algorithm: String,
    pub principal_id: String,
    pub principal_kind: String,
    pub pinned_owner_pubkey: Option<String>,
    pub pinned_owner_principal_id: Option<String>,
    pub revoked_at_secs: Option<i64>,
    pub disabled: bool,
}

#[derive(Debug, PartialEq, Eq)]
pub enum BindingError {
    OwnerMismatch,
    Internal(String),
}

#[async_trait]
pub trait PublicKeyBindingStore: Send + Sync + 'static {
    async fn find_by_pubkey(&self, pubkey: &str) -> Result<Option<PublicKeyBinding>, BindingError>;
    async fn pin_owner(&self, pubkey: &str, owner_pubkey: &str) -> Result<(), BindingError>;
}

#[derive(Default)]
pub struct InMemoryBindingStore {
    rows: Mutex<HashMap<String, PublicKeyBinding>>,
}

impl InMemoryBindingStore {
    pub fn new(initial: impl IntoIterator<Item = PublicKeyBinding>) -> Self {
        let store = Self::default();
        for row in initial {
            store.put(row);
        }
        store
    }

    pub fn put(&self, mut row: PublicKeyBinding) {
        row.pubkey = row.pubkey.to_ascii_lowercase();
        row.pinned_owner_pubkey = row.pinned_owner_pubkey.map(|s| s.to_ascii_lowercase());
        self.rows.lock().unwrap().insert(row.pubkey.clone(), row);
    }
}

#[async_trait]
impl PublicKeyBindingStore for InMemoryBindingStore {
    async fn find_by_pubkey(&self, pubkey: &str) -> Result<Option<PublicKeyBinding>, BindingError> {
        Ok(self
            .rows
            .lock()
            .unwrap()
            .get(&pubkey.to_ascii_lowercase())
            .cloned())
    }

    async fn pin_owner(&self, pubkey: &str, owner_pubkey: &str) -> Result<(), BindingError> {
        let key = pubkey.to_ascii_lowercase();
        let owner = owner_pubkey.to_ascii_lowercase();
        let mut guard = self.rows.lock().unwrap();
        let Some(row) = guard.get_mut(&key) else {
            return Err(BindingError::Internal("binding not found".to_string()));
        };
        if let Some(existing) = &row.pinned_owner_pubkey {
            if existing != &owner {
                return Err(BindingError::OwnerMismatch);
            }
        }
        row.pinned_owner_pubkey = Some(owner);
        Ok(())
    }
}

#[async_trait]
pub trait PermissionStore: Send + Sync + 'static {
    async fn permissions_for_principal(&self, principal_id: &str) -> Result<Vec<String>, String>;
}

pub struct KeySigConfig {
    pub algorithms: Vec<String>,
    pub max_clock_skew_secs: i64,
    pub nonce_ttl: Duration,
    pub nonce_store: Option<Arc<dyn MemoryStore>>,
    pub replay_fail_closed: bool,
    pub require_owner_attestation_for_agents: bool,
    pub max_body_bytes: usize,
    pub bindings: Option<Arc<dyn PublicKeyBindingStore>>,
    pub permissions: Option<Arc<dyn PermissionStore>>,
    pub federated_issuer: FederatedIssuerConfig,
    pub voucher_verifier: Option<Arc<VoucherVerifier>>,
    pub clock: Option<Arc<dyn Fn() -> i64 + Send + Sync>>,
}

impl Default for KeySigConfig {
    fn default() -> Self {
        Self {
            algorithms: vec![ALG_ED25519.to_string(), ALG_SCHNORR.to_string()],
            max_clock_skew_secs: DEFAULT_MAX_CLOCK_SKEW_SECS,
            nonce_ttl: Duration::from_secs(120),
            nonce_store: None,
            replay_fail_closed: false,
            require_owner_attestation_for_agents: false,
            max_body_bytes: DEFAULT_MAX_BODY_BYTES,
            bindings: None,
            permissions: None,
            federated_issuer: FederatedIssuerConfig::default(),
            voucher_verifier: None,
            clock: None,
        }
    }
}

pub struct KeySigVerifier {
    cfg: KeySigConfig,
    clock: Arc<dyn Fn() -> i64 + Send + Sync>,
}

impl KeySigVerifier {
    pub fn new(mut cfg: KeySigConfig) -> Result<Self, String> {
        if cfg.algorithms.is_empty() {
            cfg.algorithms = vec![ALG_ED25519.to_string(), ALG_SCHNORR.to_string()];
        }
        for alg in &cfg.algorithms {
            if !known_alg(alg) {
                return Err(format!("keysig: unsupported algorithm in config: {alg}"));
            }
        }
        if cfg.max_clock_skew_secs <= 0 {
            cfg.max_clock_skew_secs = DEFAULT_MAX_CLOCK_SKEW_SECS;
        }
        if cfg.max_body_bytes == 0 {
            cfg.max_body_bytes = DEFAULT_MAX_BODY_BYTES;
        }
        if cfg.federated_issuer.enabled && cfg.voucher_verifier.is_none() {
            return Err("keysig: federated_issuer enabled requires voucher_verifier".to_string());
        }
        let clock = cfg
            .clock
            .clone()
            .unwrap_or_else(|| Arc::new(system_unix_secs));
        Ok(Self { cfg, clock })
    }

    pub fn max_body_bytes(&self) -> usize {
        self.cfg.max_body_bytes
    }

    /// Verifies a request with its raw body bytes. Returns `Ok(None)` when the
    /// request carries no KeySig Authorization header so public routes work.
    #[allow(clippy::cognitive_complexity)]
    pub async fn verify_request(
        &self,
        method: &Method,
        uri: &Uri,
        headers: &HeaderMap,
        body: &[u8],
    ) -> Result<Option<Principal>, ApiError> {
        if !has_keysig_header(headers) {
            return Ok(None);
        }
        if body.len() > self.cfg.max_body_bytes {
            return Err(ApiError::payload_too_large(
                "Request body exceeds maximum allowed size",
            ));
        }

        let auth_raw = headers
            .get(AUTHORIZATION)
            .and_then(|v| v.to_str().ok())
            .unwrap_or("");
        let parsed = parse_header(auth_raw)
            .map_err(|_| ApiError::unauthorized("Malformed KeySig Authorization header"))?;
        if !self.cfg.algorithms.iter().any(|a| a == &parsed.alg) {
            return Err(ApiError::unauthorized("Disallowed KeySig algorithm"));
        }

        let now = (self.clock)();
        if (now - parsed.ts).abs() > self.cfg.max_clock_skew_secs {
            return Err(ApiError::unauthorized(
                "KeySig timestamp outside allowed clock skew",
            ));
        }

        let host = resolve_host(headers, uri)
            .map_err(|_| ApiError::unauthorized("Invalid or conflicting Host header"))?;

        if body_sha256(body) != parsed.body_sha256 {
            return Err(ApiError::unauthorized("Request body digest mismatch"));
        }

        let path_and_query = uri.path_and_query().map(|pq| pq.as_str()).unwrap_or("/");
        let canon = canonical_string(
            method.as_str(),
            &host,
            path_and_query,
            &parsed.body_sha256,
            parsed.ts,
            &parsed.nonce,
        );
        if !verify_signature(&parsed.alg, &parsed.pub_bytes, &parsed.sig_bytes, &canon) {
            return Err(ApiError::unauthorized("Invalid KeySig signature"));
        }

        if let Some(store) = &self.cfg.nonce_store {
            let key_ref = MemoryRef::new(
                "keysig-nonce",
                format!("keysig-nonce:{}:{}", parsed.pub_hex, parsed.nonce),
            );
            match store.claim(&key_ref, self.cfg.nonce_ttl).await {
                Ok(true) => {}
                Ok(false) => return Err(ApiError::unauthorized("Replayed KeySig nonce")),
                Err(MemoryStoreError::Unavailable) if !self.cfg.replay_fail_closed => {}
                Err(_) => {
                    return Err(ApiError::service_unavailable(
                        "Nonce replay store unavailable",
                    ))
                }
            }
        }

        let mut voucher: Option<VoucherClaims> = None;
        if self.cfg.federated_issuer.enabled {
            let raw_voucher = headers
                .get(HEADER_VOUCHER)
                .and_then(|v| v.to_str().ok())
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .ok_or_else(|| ApiError::unauthorized("Missing X-Identity-Voucher header"))?;
            let verifier = self
                .cfg
                .voucher_verifier
                .as_ref()
                .ok_or_else(|| ApiError::internal("Voucher verifier not configured"))?;
            let vc = verifier
                .verify(raw_voucher, &parsed.pub_hex)
                .await
                .map_err(|err| {
                    if err.unavailable {
                        ApiError::service_unavailable("Federated voucher JWKS unavailable")
                    } else {
                        ApiError::unauthorized("Invalid X-Identity-Voucher")
                    }
                })?;
            voucher = Some(vc);
        }

        let binding = if let Some(bindings) = &self.cfg.bindings {
            match bindings.find_by_pubkey(&parsed.pub_hex).await {
                Ok(Some(b)) => {
                    if b.disabled || b.revoked_at_secs.is_some_and(|r| r <= now) {
                        return Err(ApiError::unauthorized("Public key has been revoked"));
                    }
                    if !b.algorithm.is_empty() && b.algorithm != parsed.alg {
                        return Err(ApiError::unauthorized("Public key algorithm mismatch"));
                    }
                    Some(b)
                }
                Ok(None) => {
                    if voucher.is_none() {
                        return Err(ApiError::unauthorized("Unknown public key"));
                    }
                    None
                }
                Err(_) => {
                    return Err(ApiError::internal("Failed to load public key binding"));
                }
            }
        } else if voucher.is_none() {
            return Err(ApiError::unauthorized(
                "No public key binding store configured",
            ));
        } else {
            None
        };

        let mut principal_id = binding
            .as_ref()
            .map(|b| b.principal_id.clone())
            .unwrap_or_default();
        let mut kind = binding
            .as_ref()
            .map(|b| map_principal_kind(&b.principal_kind))
            .unwrap_or(PrincipalKind::User);
        let mut actor_kind = match kind {
            PrincipalKind::Agent => ACTOR_KIND_AGENT.to_string(),
            PrincipalKind::Extension => ACTOR_KIND_WORKLOAD.to_string(),
            _ => ACTOR_KIND_PERSON.to_string(),
        };

        if let Some(ref vc) = voucher {
            if principal_id.is_empty() {
                principal_id = vc.sub.clone();
            }
            actor_kind = vc.actor_kind.clone();
            match vc.actor_kind.as_str() {
                ACTOR_KIND_AGENT => kind = PrincipalKind::Agent,
                ACTOR_KIND_WORKLOAD => kind = PrincipalKind::Extension,
                _ => {
                    if binding.is_none() {
                        kind = PrincipalKind::User;
                    }
                }
            }
        }

        let mut pinned_owner_pub = binding
            .as_ref()
            .and_then(|b| b.pinned_owner_pubkey.clone())
            .map(|s| s.to_ascii_lowercase());
        let mut owner_principal_id = binding
            .as_ref()
            .and_then(|b| b.pinned_owner_principal_id.clone());
        let mut owner_disabled = false;

        let raw_att = headers
            .get(HEADER_OWNER_ATTESTATION)
            .and_then(|v| v.to_str().ok())
            .map(str::trim)
            .filter(|s| !s.is_empty());

        if kind == PrincipalKind::Agent {
            if let Some(raw_att) = raw_att {
                let att = parse_owner_attestation(raw_att).map_err(|_| {
                    ApiError::unauthorized("Malformed X-Agent-Owner-Attestation header")
                })?;
                if !self.cfg.algorithms.iter().any(|a| a == &att.alg) {
                    return Err(ApiError::unauthorized(
                        "Disallowed owner attestation algorithm",
                    ));
                }
                if att.scope_host != host {
                    return Err(ApiError::unauthorized(
                        "Owner attestation scope_host mismatch",
                    ));
                }
                let owner_canon =
                    owner_canonical_string(&parsed.pub_hex, &att.scope_host, att.issued_at);
                if !verify_signature(&att.alg, &att.owner_pub, &att.sig_bytes, &owner_canon) {
                    return Err(ApiError::unauthorized(
                        "Invalid owner attestation signature",
                    ));
                }
                if let Some(ref pinned) = pinned_owner_pub {
                    if pinned != &att.owner_pub_hex {
                        return Err(ApiError::new(
                            StatusCode::FORBIDDEN,
                            CODE_OWNER_MISMATCH,
                            "Agent key is already pinned to a different owner",
                        ));
                    }
                } else {
                    if let Some(bindings) = &self.cfg.bindings {
                        match bindings
                            .pin_owner(&parsed.pub_hex, &att.owner_pub_hex)
                            .await
                        {
                            Ok(()) => {}
                            Err(BindingError::OwnerMismatch) => {
                                return Err(ApiError::new(
                                    StatusCode::FORBIDDEN,
                                    CODE_OWNER_MISMATCH,
                                    "Agent key is already pinned to a different owner",
                                ));
                            }
                            Err(_) => return Err(ApiError::internal("Failed to pin agent owner")),
                        }
                    }
                    pinned_owner_pub = Some(att.owner_pub_hex);
                }
            } else if pinned_owner_pub.is_none() && self.cfg.require_owner_attestation_for_agents {
                return Err(ApiError::unauthorized(
                    "Agent key requires owner attestation",
                ));
            }

            if let (Some(owner_pub), Some(bindings)) = (&pinned_owner_pub, &self.cfg.bindings) {
                if let Ok(Some(owner_binding)) = bindings.find_by_pubkey(owner_pub).await {
                    if owner_principal_id.is_none() {
                        owner_principal_id = Some(owner_binding.principal_id);
                    }
                    if owner_binding.disabled
                        || owner_binding.revoked_at_secs.is_some_and(|r| r <= now)
                    {
                        owner_disabled = true;
                    }
                }
            }
        }

        let mut permissions = if let Some(perm_store) = &self.cfg.permissions {
            perm_store
                .permissions_for_principal(&principal_id)
                .await
                .map_err(|_| ApiError::internal("Failed to load principal permissions"))?
        } else {
            Vec::new()
        };
        if kind == PrincipalKind::Agent && (owner_principal_id.is_some() || owner_disabled) {
            if owner_disabled {
                permissions.clear();
            } else if let (Some(ref owner_id), Some(perm_store)) =
                (&owner_principal_id, &self.cfg.permissions)
            {
                let owner_perms = perm_store
                    .permissions_for_principal(owner_id)
                    .await
                    .map_err(|_| ApiError::internal("Failed to load owner permissions"))?;
                permissions = intersect_permissions(&permissions, &owner_perms);
            }
        }

        let mut claims = Map::new();
        claims.insert("pubkey".to_string(), Value::String(parsed.pub_hex.clone()));
        claims.insert("algorithm".to_string(), Value::String(parsed.alg));
        claims.insert("actorKind".to_string(), Value::String(actor_kind));
        if let Some(ref pinned) = pinned_owner_pub {
            claims.insert(
                "pinnedOwnerPubkey".to_string(),
                Value::String(pinned.clone()),
            );
        }
        if let Some(vc) = voucher {
            claims.insert("voucher".to_string(), Value::Object(vc.raw));
        }

        let mut principal = Principal::new(principal_id, permissions)
            .of_kind(kind)
            .with_credential(Credential {
                kind: CredentialKind::ApiKey,
                id: parsed.pub_hex,
            });
        principal.claims = claims;
        if kind == PrincipalKind::Agent {
            if let Some(owner_id) = owner_principal_id {
                principal = principal.acting_for(ActingFor::user(owner_id));
            }
        }
        Ok(Some(principal))
    }
}

fn map_principal_kind(kind: &str) -> PrincipalKind {
    match kind.trim().to_ascii_lowercase().as_str() {
        "" | "user" | "person" => PrincipalKind::User,
        "agent" => PrincipalKind::Agent,
        "party" => PrincipalKind::Party,
        _ => PrincipalKind::Extension,
    }
}

fn intersect_permissions(agent_perms: &[String], owner_perms: &[String]) -> Vec<String> {
    let mut out = Vec::new();
    for ap in agent_perms {
        for op in owner_perms {
            let candidate =
                if has_any_permission(std::slice::from_ref(op), std::slice::from_ref(ap)) {
                    Some(ap)
                } else if has_any_permission(std::slice::from_ref(ap), std::slice::from_ref(op)) {
                    Some(op)
                } else {
                    None
                };
            if let Some(c) = candidate {
                if !out.contains(c) {
                    out.push(c.clone());
                }
            }
        }
    }
    out
}

fn system_unix_secs() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_secs() as i64)
        .unwrap_or(0)
}

type VoucherProviderFn = Arc<dyn Fn() -> Result<String, String> + Send + Sync>;
type OwnerAttestationProviderFn = Arc<dyn Fn(&str) -> Result<String, String> + Send + Sync>;

/// Outgoing request signer for generated Rust SDKs (`ClientConfig.request_signer`, #929).
pub struct KeypairSigner {
    key: PrivateKey,
    voucher: Option<VoucherProviderFn>,
    owner_attestation: Option<OwnerAttestationProviderFn>,
    clock: Option<Arc<dyn Fn() -> i64 + Send + Sync>>,
    nonce_gen: Option<Arc<dyn Fn() -> String + Send + Sync>>,
    aux: Option<[u8; 32]>,
}

impl KeypairSigner {
    pub fn new(key: PrivateKey) -> Self {
        Self {
            key,
            voucher: None,
            owner_attestation: None,
            clock: None,
            nonce_gen: None,
            aux: None,
        }
    }

    pub fn with_voucher(mut self, voucher: impl Into<String>) -> Self {
        let v = voucher.into();
        self.voucher = Some(Arc::new(move || Ok(v.clone())));
        self
    }

    pub fn with_voucher_provider(
        mut self,
        f: impl Fn() -> Result<String, String> + Send + Sync + 'static,
    ) -> Self {
        self.voucher = Some(Arc::new(f));
        self
    }

    pub fn with_owner_attestation(mut self, att: impl Into<String>) -> Self {
        let a = att.into();
        self.owner_attestation = Some(Arc::new(move |_| Ok(a.clone())));
        self
    }

    pub fn with_clock(mut self, f: impl Fn() -> i64 + Send + Sync + 'static) -> Self {
        self.clock = Some(Arc::new(f));
        self
    }

    pub fn with_nonce_generator(mut self, f: impl Fn() -> String + Send + Sync + 'static) -> Self {
        self.nonce_gen = Some(Arc::new(f));
        self
    }

    pub fn with_aux(mut self, aux: [u8; 32]) -> Self {
        self.aux = Some(aux);
        self
    }

    pub fn sign_headers(
        &self,
        method: &str,
        raw_url: &str,
        body: &[u8],
    ) -> Result<Vec<(String, String)>, String> {
        let uri: Uri = raw_url
            .parse()
            .map_err(|e| format!("keysig: parse url {raw_url:?}: {e}"))?;
        let host = uri
            .authority()
            .map(|a| a.as_str().to_ascii_lowercase())
            .ok_or_else(|| format!("keysig: url {raw_url:?} has no host"))?;
        let path_and_query = uri.path_and_query().map(|pq| pq.as_str()).unwrap_or("/");
        let ts = self
            .clock
            .as_ref()
            .map(|f| f())
            .unwrap_or_else(system_unix_secs);
        let nonce = self
            .nonce_gen
            .as_ref()
            .map(|f| f())
            .unwrap_or_else(|| uuid::Uuid::new_v4().to_string());
        let digest = body_sha256(body);
        let canon = canonical_string(method, &host, path_and_query, &digest, ts, &nonce);
        let sig = if let Some(ref aux) = self.aux {
            self.key.sign_with_aux(&canon, Some(aux))?
        } else {
            self.key.sign(&canon)?
        };
        let mut headers = vec![(
            "Authorization".to_string(),
            format_header(
                &self.key.alg,
                &self.key.public_hex(),
                ts,
                &nonce,
                &digest,
                &hex_encode(&sig),
            ),
        )];
        if let Some(ref vp) = self.voucher {
            let tok = vp()?;
            if !tok.trim().is_empty() {
                headers.push(("X-Identity-Voucher".to_string(), tok.trim().to_string()));
            }
        }
        if let Some(ref ap) = self.owner_attestation {
            let att = ap(&host)?;
            if !att.trim().is_empty() {
                headers.push((
                    "X-Agent-Owner-Attestation".to_string(),
                    att.trim().to_string(),
                ));
            }
        }
        Ok(headers)
    }
}

/// Extension inserted into `http::Request` by [`KeySigLayer`] so
/// [`KeySigAuthenticator`] can read the body-verified principal in Axum routers.
#[derive(Clone, Debug)]
pub struct VerifiedKeySig(pub Option<Principal>);

/// Implements [`Authenticator`] for Axum routers: reads the principal established
/// by [`KeySigLayer`] from request extensions, or verifies empty-body requests
/// directly when mounted without the layer.
pub struct KeySigAuthenticator {
    verifier: Arc<KeySigVerifier>,
}

impl KeySigAuthenticator {
    pub fn new(verifier: Arc<KeySigVerifier>) -> Self {
        Self { verifier }
    }
}

#[async_trait]
impl Authenticator for KeySigAuthenticator {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        if let Some(verified) = request.extensions.get::<VerifiedKeySig>() {
            return Ok(verified.0.clone());
        }
        self.verifier
            .verify_request(&request.method, &request.uri, &request.headers, &[])
            .await
    }
}

/// Axum/Tower middleware layer that reads the request body up to
/// `verifier.max_body_bytes()`, verifies the KeySig signature (and optional
/// nonce/binding/voucher), attaches [`VerifiedKeySig`] to request extensions,
/// and restores the body for downstream handlers (#929).
#[cfg(feature = "server")]
#[derive(Clone)]
pub struct KeySigLayer {
    verifier: Arc<KeySigVerifier>,
}

#[cfg(feature = "server")]
impl KeySigLayer {
    pub fn new(verifier: Arc<KeySigVerifier>) -> Self {
        Self { verifier }
    }
}

#[cfg(feature = "server")]
impl<S> tower_layer::Layer<S> for KeySigLayer {
    type Service = KeySigService<S>;

    fn layer(&self, inner: S) -> Self::Service {
        KeySigService {
            inner,
            verifier: Arc::clone(&self.verifier),
        }
    }
}

#[cfg(feature = "server")]
#[derive(Clone)]
pub struct KeySigService<S> {
    inner: S,
    verifier: Arc<KeySigVerifier>,
}

#[cfg(feature = "server")]
impl<S> tower_service::Service<axum::extract::Request> for KeySigService<S>
where
    S: tower_service::Service<axum::extract::Request, Response = axum::response::Response>
        + Clone
        + Send
        + 'static,
    S::Future: Send + 'static,
{
    type Response = axum::response::Response;
    type Error = S::Error;
    type Future = std::pin::Pin<
        Box<dyn std::future::Future<Output = Result<Self::Response, Self::Error>> + Send>,
    >;

    fn poll_ready(
        &mut self,
        cx: &mut std::task::Context<'_>,
    ) -> std::task::Poll<Result<(), Self::Error>> {
        self.inner.poll_ready(cx)
    }

    fn call(&mut self, req: axum::extract::Request) -> Self::Future {
        let mut inner = self.inner.clone();
        let verifier = Arc::clone(&self.verifier);
        Box::pin(async move {
            if !has_keysig_header(req.headers()) {
                return inner.call(req).await;
            }
            let (mut parts, body) = req.into_parts();
            let bytes = match axum::body::to_bytes(body, verifier.max_body_bytes()).await {
                Ok(b) => b,
                Err(_) => {
                    return Ok(crate::error_response(ApiError::payload_too_large(
                        "Request body exceeds maximum allowed size",
                    )));
                }
            };
            match verifier
                .verify_request(&parts.method, &parts.uri, &parts.headers, &bytes)
                .await
            {
                Ok(principal) => {
                    parts.extensions.insert(VerifiedKeySig(principal));
                    let rebuilt =
                        axum::extract::Request::from_parts(parts, axum::body::Body::from(bytes));
                    inner.call(rebuilt).await
                }
                Err(api_err) => Ok(crate::error_response(api_err)),
            }
        })
    }
}
