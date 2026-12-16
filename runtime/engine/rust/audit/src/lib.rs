//! Pure, zero-I/O tamper-evident hash chaining and signed decision receipt core (#925).
//!
//! Implements deterministic canonical JSON, length-prefixed TLV SHA-256 entry
//! hashing (`HASH_VERSION = 2`), microsecond storage-precision truncation
//! (`to_storage_precision`) matching Postgres `TIMESTAMPTZ`, chain verification,
//! and (on native targets) Ed25519 checkpoint and decision receipt signing and
//! offline verification.

use std::collections::BTreeMap;
use std::fmt;

use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use base64::Engine;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sha2::{Digest, Sha256};

/// Current TLV hash format version.
pub const HASH_VERSION: u8 = 2;

/// Genesis `prev_hash` for sequence 1 (64 ASCII zero hex characters).
pub const GENESIS_HASH: &str = "0000000000000000000000000000000000000000000000000000000000000000";

/// Domain separator for decision receipt digests.
pub const RECEIPT_DOMAIN_PREFIX: &str = "superschematic-decision-receipt-v1\n";

/// Domain separator for audit chain export checkpoint digests.
pub const CHECKPOINT_DOMAIN_PREFIX: &str = "superschematic-audit-checkpoint-v1\n";

/// Default scope identifier used for unscoped (`@auditChain()` with no `scopeField`) chains.
pub const GLOBAL_SCOPE_ID: &str = "global";

/// Truncate a Unix timestamp `(secs, subsec_nanos)` to Postgres `TIMESTAMPTZ`
/// microsecond storage precision, returning UTC microseconds since the Unix epoch.
pub fn to_storage_precision(secs: i64, subsec_nanos: u32) -> i64 {
    let micros = i64::from(subsec_nanos / 1_000);
    secs.saturating_mul(1_000_000).saturating_add(micros)
}

/// Format UTC microseconds since the Unix epoch as RFC 3339 UTC with 6 fractional digits
/// (`YYYY-MM-DDTHH:MM:SS.ffffffZ`).
pub fn format_utc_micros(utc_micros: i64) -> String {
    let secs = utc_micros.div_euclid(1_000_000);
    let micros = utc_micros.rem_euclid(1_000_000);
    let days = secs.div_euclid(86_400);
    let secs_of_day = secs.rem_euclid(86_400);
    let hour = secs_of_day / 3_600;
    let minute = (secs_of_day % 3_600) / 60;
    let second = secs_of_day % 60;
    let (year, month, day) = civil_from_days(days);
    format!("{year:04}-{month:02}-{day:02}T{hour:02}:{minute:02}:{second:02}.{micros:06}Z")
}

/// Parse an RFC 3339 UTC timestamp string (e.g. `2026-01-15T12:34:56.789012Z` or
/// with `+00:00` / `-05:00` offset) into UTC microseconds since Unix epoch,
/// truncating any sub-microsecond nanoseconds to storage precision.
pub fn parse_utc_micros(input: &str) -> Result<i64, AuditError> {
    let s = input.trim();
    if s.len() < 20 {
        return Err(AuditError::InvalidTimestamp(input.to_owned()));
    }
    let bytes = s.as_bytes();
    if bytes[4] != b'-'
        || bytes[7] != b'-'
        || (bytes[10] != b'T' && bytes[10] != b't' && bytes[10] != b' ')
        || bytes[13] != b':'
        || bytes[16] != b':'
    {
        return Err(AuditError::InvalidTimestamp(input.to_owned()));
    }
    let year: i64 = s[0..4]
        .parse()
        .map_err(|_| AuditError::InvalidTimestamp(input.to_owned()))?;
    let month: u32 = s[5..7]
        .parse()
        .map_err(|_| AuditError::InvalidTimestamp(input.to_owned()))?;
    let day: u32 = s[8..10]
        .parse()
        .map_err(|_| AuditError::InvalidTimestamp(input.to_owned()))?;
    let hour: i64 = s[11..13]
        .parse()
        .map_err(|_| AuditError::InvalidTimestamp(input.to_owned()))?;
    let minute: i64 = s[14..16]
        .parse()
        .map_err(|_| AuditError::InvalidTimestamp(input.to_owned()))?;
    let second: i64 = s[17..19]
        .parse()
        .map_err(|_| AuditError::InvalidTimestamp(input.to_owned()))?;
    if !(1..=12).contains(&month)
        || !(1..=31).contains(&day)
        || !(0..=23).contains(&hour)
        || !(0..=59).contains(&minute)
        || !(0..=60).contains(&second)
    {
        return Err(AuditError::InvalidTimestamp(input.to_owned()));
    }
    let rest = &s[19..];
    let (frac_micros, tz_part) = if let Some(after_dot) = rest.strip_prefix('.') {
        let digit_len = after_dot.bytes().take_while(|b| b.is_ascii_digit()).count();
        if digit_len == 0 {
            return Err(AuditError::InvalidTimestamp(input.to_owned()));
        }
        let frac_str = &after_dot[..digit_len];
        let mut padded = [b'0'; 6];
        for (i, b) in frac_str.bytes().take(6).enumerate() {
            padded[i] = b;
        }
        let micros: i64 = std::str::from_utf8(&padded)
            .unwrap()
            .parse()
            .map_err(|_| AuditError::InvalidTimestamp(input.to_owned()))?;
        (micros, &after_dot[digit_len..])
    } else {
        (0, rest)
    };
    let offset_secs: i64 = if tz_part == "Z" || tz_part == "z" {
        0
    } else if tz_part.len() == 6
        && (tz_part.starts_with('+') || tz_part.starts_with('-'))
        && tz_part.as_bytes()[3] == b':'
    {
        let sign: i64 = if tz_part.starts_with('+') { 1 } else { -1 };
        let oh: i64 = tz_part[1..3]
            .parse()
            .map_err(|_| AuditError::InvalidTimestamp(input.to_owned()))?;
        let om: i64 = tz_part[4..6]
            .parse()
            .map_err(|_| AuditError::InvalidTimestamp(input.to_owned()))?;
        sign * (oh * 3600 + om * 60)
    } else if tz_part.len() == 3 && (tz_part.starts_with('+') || tz_part.starts_with('-')) {
        let sign: i64 = if tz_part.starts_with('+') { 1 } else { -1 };
        let oh: i64 = tz_part[1..3]
            .parse()
            .map_err(|_| AuditError::InvalidTimestamp(input.to_owned()))?;
        sign * oh * 3600
    } else {
        return Err(AuditError::InvalidTimestamp(input.to_owned()));
    };
    let days = days_from_civil(year, month, day);
    let utc_secs = days * 86_400 + hour * 3_600 + minute * 60 + second - offset_secs;
    Ok(utc_secs * 1_000_000 + frac_micros)
}

// Howard Hinnant's proleptic Gregorian calendar conversions.
fn days_from_civil(year: i64, month: u32, day: u32) -> i64 {
    let y = year - i64::from(month <= 2);
    let era = y.div_euclid(400);
    let yoe = y.rem_euclid(400) as u64;
    let m = u64::from(month);
    let d = u64::from(day);
    let doy = (153 * (if m > 2 { m - 3 } else { m + 9 }) + 2) / 5 + d - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146_097 + doe as i64 - 719_468
}

fn civil_from_days(z: i64) -> (i64, u32, u32) {
    let z = z + 719_468;
    let era = z.div_euclid(146_097);
    let doe = z.rem_euclid(146_097) as u64;
    let yoe = (doe - doe / 1460 + doe / 36524 - doe / 146_096) / 365;
    let y = yoe as i64 + era * 400;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let d = doy - (153 * mp + 2) / 5 + 1;
    let m = if mp < 10 { mp + 3 } else { mp - 9 };
    let year = y + i64::from(m <= 2);
    (year, m as u32, d as u32)
}

/// Deterministic canonical JSON serialization:
/// - Object keys sorted lexicographically by UTF-8 byte order (`Ord` on `str`).
/// - Compact output with no insignificant whitespace.
/// - Strings escaped per RFC 8259 without HTML escaping.
/// - Whole-valued numbers normalized cleanly (no `-0`).
pub fn canonical_json(value: &Value) -> Result<String, AuditError> {
    let mut out = String::new();
    write_canonical_json(value, &mut out)?;
    Ok(out)
}

fn write_canonical_json(value: &Value, out: &mut String) -> Result<(), AuditError> {
    match value {
        Value::Null => out.push_str("null"),
        Value::Bool(b) => out.push_str(if *b { "true" } else { "false" }),
        Value::Number(n) => write_canonical_number(n, out)?,
        Value::String(s) => write_canonical_string(s, out),
        Value::Array(arr) => {
            out.push('[');
            for (i, item) in arr.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                write_canonical_json(item, out)?;
            }
            out.push(']');
        }
        Value::Object(map) => {
            let sorted: BTreeMap<&str, &Value> = map.iter().map(|(k, v)| (k.as_str(), v)).collect();
            out.push('{');
            for (i, (k, v)) in sorted.into_iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                write_canonical_string(k, out);
                out.push(':');
                write_canonical_json(v, out)?;
            }
            out.push('}');
        }
    }
    Ok(())
}

fn write_canonical_number(n: &serde_json::Number, out: &mut String) -> Result<(), AuditError> {
    if let Some(i) = n.as_i64() {
        out.push_str(&i.to_string());
        return Ok(());
    }
    if let Some(u) = n.as_u64() {
        out.push_str(&u.to_string());
        return Ok(());
    }
    if let Some(f) = n.as_f64() {
        if !f.is_finite() {
            return Err(AuditError::NonFiniteNumber);
        }
        if f == 0.0 {
            out.push('0');
            return Ok(());
        }
        // Normalize whole finite floats within safe integer range to integer form
        // so Go, JS, and Rust agree on `1.0` vs `1`.
        if f.fract() == 0.0 && f.abs() <= 9_007_199_254_740_991.0 {
            out.push_str(&(f as i64).to_string());
            return Ok(());
        }
        out.push_str(&f.to_string());
        return Ok(());
    }
    Err(AuditError::NonFiniteNumber)
}

fn write_canonical_string(s: &str, out: &mut String) {
    out.push('"');
    for ch in s.chars() {
        match ch {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\u{08}' => out.push_str("\\b"),
            '\u{0C}' => out.push_str("\\f"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            c if (c as u32) < 0x20 => {
                use std::fmt::Write;
                let _ = write!(out, "\\u{:04x}", c as u32);
            }
            c => out.push(c),
        }
    }
    out.push('"');
}

/// Compute the deterministic TLV SHA-256 entry hash (lowercase 64-char hex)
/// folding `scope_id`, `seq`, `prev_hash`, `created_at_utc_micros`, and
/// `canonical_payload`.
pub fn compute_entry_hash(
    scope_id: &str,
    seq: i64,
    prev_hash: &str,
    created_at_utc_micros: i64,
    canonical_payload: &str,
) -> String {
    let mut hasher = Sha256::new();
    hasher.update([HASH_VERSION]);
    update_tlv_bytes(&mut hasher, 0x01, scope_id.as_bytes());
    update_tlv_bytes(&mut hasher, 0x02, &seq.to_be_bytes());
    update_tlv_bytes(&mut hasher, 0x03, prev_hash.as_bytes());
    update_tlv_bytes(&mut hasher, 0x04, &created_at_utc_micros.to_be_bytes());
    update_tlv_bytes(&mut hasher, 0x05, canonical_payload.as_bytes());
    hex_lower(&hasher.finalize())
}

/// Compute the entry hash from a JSON payload value, canonicalizing it first.
pub fn compute_entry_hash_value(
    scope_id: &str,
    seq: i64,
    prev_hash: &str,
    created_at_utc_micros: i64,
    payload: &Value,
) -> Result<String, AuditError> {
    let canonical = canonical_json(payload)?;
    Ok(compute_entry_hash(
        scope_id,
        seq,
        prev_hash,
        created_at_utc_micros,
        &canonical,
    ))
}

fn update_tlv_bytes(hasher: &mut Sha256, tag: u8, bytes: &[u8]) {
    hasher.update([tag]);
    hasher.update((bytes.len() as u32).to_be_bytes());
    hasher.update(bytes);
}

fn hex_lower(bytes: &[u8]) -> String {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    let mut out = String::with_capacity(bytes.len() * 2);
    for &b in bytes {
        out.push(HEX[(b >> 4) as usize] as char);
        out.push(HEX[(b & 0x0f) as usize] as char);
    }
    out
}

/// Compute the SHA-256 hex digest of a decision receipt body.
pub fn compute_receipt_digest(body: &DecisionReceiptBody) -> Result<String, AuditError> {
    let value = serde_json::to_value(body).map_err(|e| AuditError::Serialization(e.to_string()))?;
    let canonical = canonical_json(&value)?;
    let mut hasher = Sha256::new();
    hasher.update(RECEIPT_DOMAIN_PREFIX.as_bytes());
    hasher.update(canonical.as_bytes());
    Ok(hex_lower(&hasher.finalize()))
}

/// Compute the SHA-256 hex digest of an audit chain export checkpoint body.
pub fn compute_checkpoint_digest(checkpoint: &ChainCheckpointBody) -> Result<String, AuditError> {
    let value =
        serde_json::to_value(checkpoint).map_err(|e| AuditError::Serialization(e.to_string()))?;
    let canonical = canonical_json(&value)?;
    let mut hasher = Sha256::new();
    hasher.update(CHECKPOINT_DOMAIN_PREFIX.as_bytes());
    hasher.update(canonical.as_bytes());
    Ok(hex_lower(&hasher.finalize()))
}

/// Compute the RFC 7638 JWK thumbprint `keyId` for a 32-byte raw Ed25519 public key.
pub fn ed25519_key_id(public_key_bytes: &[u8; 32]) -> String {
    let x = URL_SAFE_NO_PAD.encode(public_key_bytes);
    let jwk = format!(r#"{{"crv":"Ed25519","kty":"OKP","x":"{x}"}}"#);
    let digest = Sha256::digest(jwk.as_bytes());
    URL_SAFE_NO_PAD.encode(digest)
}

/// One entry in a hash-chained audit log.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ChainEntry {
    pub scope_id: String,
    pub seq: i64,
    pub prev_hash: String,
    pub entry_hash: String,
    pub created_at_micros: i64,
    pub payload: Value,
}

/// Canonical unsigned body of a chain export head checkpoint.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ChainCheckpointBody {
    pub table: String,
    pub scope_id: String,
    pub head_seq: i64,
    pub head_hash: String,
    pub entry_count: u64,
    pub exported_at_micros: i64,
}

/// Signed chain export head checkpoint.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SignedChainCheckpoint {
    #[serde(flatten)]
    pub body: ChainCheckpointBody,
    pub checkpoint_digest: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub signature: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub key_id: Option<String>,
}

/// Self-contained JSON export of an audit chain scope.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ChainExportBundle {
    pub kind: String,
    pub version: u8,
    pub table: String,
    pub scope_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub anchor_prev_hash: Option<String>,
    pub entries: Vec<ChainEntry>,
    pub checkpoint: SignedChainCheckpoint,
}

/// Canonical unsigned body of a decision receipt (Approvals or @versionGraph release).
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct DecisionReceiptBody {
    pub id: String,
    pub scope_id: String,
    pub target_type: String,
    pub target_id: String,
    pub operation: String,
    pub outcome: String,
    pub rule_snapshot: Value,
    pub evidence_snapshot: Value,
    pub actor_id: String,
    #[serde(default)]
    pub acting_for_id: Option<String>,
    pub created_at_micros: i64,
}

/// Signed, offline-verifiable decision receipt.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct DecisionReceipt {
    #[serde(default = "default_receipt_kind")]
    pub kind: String,
    #[serde(flatten)]
    pub body: DecisionReceiptBody,
    pub receipt_digest: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub signature: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub key_id: Option<String>,
}

fn default_receipt_kind() -> String {
    "decisionReceipt".to_owned()
}

/// Verification options for [`verify_chain`].
#[derive(Clone, Debug, Default)]
pub struct VerifyChainOptions {
    /// Expected scope_id for every entry; if `None`, derived from the first entry.
    pub expected_scope_id: Option<String>,
    /// Starting sequence number expected for the first entry (default 1).
    pub start_seq: Option<i64>,
    /// Expected `prev_hash` of the first entry (default [`GENESIS_HASH`] when `start_seq` is 1).
    pub anchor_prev_hash: Option<String>,
}

/// Result of verifying a chain.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ChainVerificationResult {
    pub scope_id: String,
    pub entry_count: u64,
    pub head_seq: i64,
    pub head_hash: String,
}

/// Errors returned by canonical hashing, verification, or signing operations.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum AuditError {
    NonFiniteNumber,
    InvalidTimestamp(String),
    Serialization(String),
    ScopeMismatch {
        expected_scope: String,
        actual_scope: String,
        seq: i64,
    },
    SequenceMismatch {
        scope_id: String,
        expected_seq: i64,
        actual_seq: i64,
    },
    PrevHashMismatch {
        scope_id: String,
        seq: i64,
        expected: String,
        actual: String,
    },
    EntryHashMismatch {
        scope_id: String,
        seq: i64,
        expected: String,
        actual: String,
    },
    CheckpointMismatch {
        scope_id: String,
        reason: String,
    },
    DigestMismatch {
        expected: String,
        actual: String,
    },
    InvalidKey(String),
    MissingSignature,
    InvalidSignature(String),
}

impl fmt::Display for AuditError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            AuditError::NonFiniteNumber => write!(f, "canonical JSON does not allow NaN or Infinity"),
            AuditError::InvalidTimestamp(ts) => write!(f, "invalid RFC 3339 timestamp: {ts}"),
            AuditError::Serialization(msg) => write!(f, "serialization error: {msg}"),
            AuditError::ScopeMismatch {
                expected_scope,
                actual_scope,
                seq,
            } => write!(
                f,
                "tamper detected at (scope_id={actual_scope}, seq={seq}): expected scope_id={expected_scope}"
            ),
            AuditError::SequenceMismatch {
                scope_id,
                expected_seq,
                actual_seq,
            } => write!(
                f,
                "tamper detected at (scope_id={scope_id}, seq={actual_seq}): expected seq={expected_seq}"
            ),
            AuditError::PrevHashMismatch {
                scope_id,
                seq,
                expected,
                actual,
            } => write!(
                f,
                "tamper detected at (scope_id={scope_id}, seq={seq}): prev_hash mismatch (expected {expected}, got {actual})"
            ),
            AuditError::EntryHashMismatch {
                scope_id,
                seq,
                expected,
                actual,
            } => write!(
                f,
                "tamper detected at (scope_id={scope_id}, seq={seq}): entry_hash mismatch (expected {expected}, got {actual})"
            ),
            AuditError::CheckpointMismatch { scope_id, reason } => {
                write!(f, "checkpoint mismatch for scope_id={scope_id}: {reason}")
            }
            AuditError::DigestMismatch { expected, actual } => {
                write!(f, "digest mismatch (expected {expected}, got {actual})")
            }
            AuditError::InvalidKey(msg) => write!(f, "invalid Ed25519 key: {msg}"),
            AuditError::MissingSignature => write!(f, "missing Ed25519 signature"),
            AuditError::InvalidSignature(msg) => write!(f, "invalid Ed25519 signature: {msg}"),
        }
    }
}

impl std::error::Error for AuditError {}

/// Verify a sequence of audit chain entries, returning the verified head or
/// pinpointing the exact `(scope_id, seq)` where tampering or gaps occurred.
pub fn verify_chain(
    entries: &[ChainEntry],
    opts: &VerifyChainOptions,
) -> Result<ChainVerificationResult, AuditError> {
    let start_seq = opts.start_seq.unwrap_or(1);
    let anchor_prev = opts.anchor_prev_hash.as_deref().unwrap_or(GENESIS_HASH);
    if entries.is_empty() {
        return Ok(ChainVerificationResult {
            scope_id: opts
                .expected_scope_id
                .clone()
                .unwrap_or_else(|| GLOBAL_SCOPE_ID.to_owned()),
            entry_count: 0,
            head_seq: 0,
            head_hash: anchor_prev.to_owned(),
        });
    }
    let scope_id = opts
        .expected_scope_id
        .clone()
        .unwrap_or_else(|| entries[0].scope_id.clone());
    let mut expected_prev = anchor_prev.to_owned();
    let mut head_seq = 0;
    let mut head_hash = anchor_prev.to_owned();

    for (expected_seq, entry) in (start_seq..).zip(entries.iter()) {
        if entry.scope_id != scope_id {
            return Err(AuditError::ScopeMismatch {
                expected_scope: scope_id,
                actual_scope: entry.scope_id.clone(),
                seq: entry.seq,
            });
        }
        if entry.seq != expected_seq {
            return Err(AuditError::SequenceMismatch {
                scope_id,
                expected_seq,
                actual_seq: entry.seq,
            });
        }
        if entry.prev_hash != expected_prev {
            return Err(AuditError::PrevHashMismatch {
                scope_id,
                seq: entry.seq,
                expected: expected_prev,
                actual: entry.prev_hash.clone(),
            });
        }
        let recomputed = compute_entry_hash_value(
            &entry.scope_id,
            entry.seq,
            &entry.prev_hash,
            entry.created_at_micros,
            &entry.payload,
        )?;
        if entry.entry_hash != recomputed {
            return Err(AuditError::EntryHashMismatch {
                scope_id,
                seq: entry.seq,
                expected: recomputed,
                actual: entry.entry_hash.clone(),
            });
        }
        head_seq = entry.seq;
        head_hash = entry.entry_hash.clone();
        expected_prev = entry.entry_hash.clone();
    }

    Ok(ChainVerificationResult {
        scope_id,
        entry_count: entries.len() as u64,
        head_seq,
        head_hash,
    })
}

#[cfg(not(target_arch = "wasm32"))]
mod signing {
    use super::*;
    use aws_lc_rs::signature::{Ed25519KeyPair, KeyPair, UnparsedPublicKey, ED25519};
    use base64::engine::general_purpose::STANDARD;

    const ED25519_SPKI_PREFIX: [u8; 12] = [
        0x30, 0x2a, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x03, 0x21, 0x00,
    ];
    const ED25519_PKCS8_PREFIX: [u8; 16] = [
        0x30, 0x2e, 0x02, 0x01, 0x00, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x04, 0x22, 0x04,
        0x20,
    ];

    /// An Ed25519 signing key paired with its `keyId`.
    pub struct AuditSigner {
        key_pair: Ed25519KeyPair,
        public_bytes: [u8; 32],
        key_id: String,
    }

    impl AuditSigner {
        /// Construct a signer from a 32-byte raw seed.
        pub fn from_seed(seed: &[u8; 32]) -> Result<Self, AuditError> {
            let key_pair = Ed25519KeyPair::from_seed_unchecked(seed)
                .map_err(|e| AuditError::InvalidKey(e.to_string()))?;
            let pub_slice = key_pair.public_key().as_ref();
            let public_bytes: [u8; 32] = pub_slice
                .try_into()
                .map_err(|_| AuditError::InvalidKey("expected 32-byte public key".to_owned()))?;
            let key_id = ed25519_key_id(&public_bytes);
            Ok(Self {
                key_pair,
                public_bytes,
                key_id,
            })
        }

        /// Parse a private key from PKCS#8 PEM, 64-char hex seed, or base64/base64url 32-byte seed.
        pub fn parse(input: &str) -> Result<Self, AuditError> {
            let trimmed = input.trim();
            if trimmed.contains("-----BEGIN") {
                let der = decode_pem(trimmed)?;
                if der.len() == ED25519_PKCS8_PREFIX.len() + 32
                    && der.starts_with(&ED25519_PKCS8_PREFIX)
                {
                    let seed: [u8; 32] = der[ED25519_PKCS8_PREFIX.len()..]
                        .try_into()
                        .map_err(|_| AuditError::InvalidKey("invalid PKCS#8 seed".to_owned()))?;
                    return Self::from_seed(&seed);
                }
                let key_pair = Ed25519KeyPair::from_pkcs8_maybe_unchecked(&der)
                    .map_err(|e| AuditError::InvalidKey(e.to_string()))?;
                let public_bytes: [u8; 32] =
                    key_pair.public_key().as_ref().try_into().map_err(|_| {
                        AuditError::InvalidKey("expected 32-byte public key".to_owned())
                    })?;
                let key_id = ed25519_key_id(&public_bytes);
                return Ok(Self {
                    key_pair,
                    public_bytes,
                    key_id,
                });
            }
            if let Ok(raw) = decode_hex(trimmed) {
                if raw.len() == 32 {
                    let seed: [u8; 32] = raw.try_into().unwrap();
                    return Self::from_seed(&seed);
                }
            }
            if let Ok(raw) = decode_b64_any(trimmed) {
                if raw.len() == 32 {
                    let seed: [u8; 32] = raw.try_into().unwrap();
                    return Self::from_seed(&seed);
                }
                if raw.len() == ED25519_PKCS8_PREFIX.len() + 32
                    && raw.starts_with(&ED25519_PKCS8_PREFIX)
                {
                    let seed: [u8; 32] = raw[ED25519_PKCS8_PREFIX.len()..].try_into().unwrap();
                    return Self::from_seed(&seed);
                }
            }
            Err(AuditError::InvalidKey(
                "expected Ed25519 PKCS#8 PEM, 64-char hex seed, or 32-byte base64 seed".to_owned(),
            ))
        }

        /// Override the default RFC 7638 thumbprint `keyId`.
        pub fn with_key_id(mut self, key_id: impl Into<String>) -> Self {
            self.key_id = key_id.into();
            self
        }

        /// The `keyId` attached to signatures produced by this signer.
        pub fn key_id(&self) -> &str {
            &self.key_id
        }

        /// Raw 32-byte Ed25519 public key.
        pub fn public_key_bytes(&self) -> [u8; 32] {
            self.public_bytes
        }

        /// SubjectPublicKeyInfo PEM encoding of the public key.
        pub fn public_key_pem(&self) -> String {
            let mut der = Vec::with_capacity(ED25519_SPKI_PREFIX.len() + 32);
            der.extend_from_slice(&ED25519_SPKI_PREFIX);
            der.extend_from_slice(&self.public_bytes);
            let b64 = STANDARD.encode(&der);
            format!("-----BEGIN PUBLIC KEY-----\n{b64}\n-----END PUBLIC KEY-----\n")
        }

        /// Sign a hex digest string, returning unpadded base64url signature.
        pub fn sign_digest(&self, hex_digest: &str) -> String {
            let sig = self.key_pair.sign(hex_digest.as_bytes());
            URL_SAFE_NO_PAD.encode(sig.as_ref())
        }

        /// Sign a [`DecisionReceiptBody`], returning a complete [`DecisionReceipt`].
        pub fn sign_receipt(
            &self,
            body: DecisionReceiptBody,
        ) -> Result<DecisionReceipt, AuditError> {
            let digest = compute_receipt_digest(&body)?;
            let sig = self.sign_digest(&digest);
            Ok(DecisionReceipt {
                kind: default_receipt_kind(),
                body,
                receipt_digest: digest,
                signature: Some(sig),
                key_id: Some(self.key_id.clone()),
            })
        }

        /// Sign a [`ChainCheckpointBody`], returning a [`SignedChainCheckpoint`].
        pub fn sign_checkpoint(
            &self,
            body: ChainCheckpointBody,
        ) -> Result<SignedChainCheckpoint, AuditError> {
            let digest = compute_checkpoint_digest(&body)?;
            let sig = self.sign_digest(&digest);
            Ok(SignedChainCheckpoint {
                body,
                checkpoint_digest: digest,
                signature: Some(sig),
                key_id: Some(self.key_id.clone()),
            })
        }
    }

    /// Parse an Ed25519 public key from SPKI PEM, 64-char hex, or base64/base64url 32-byte raw key.
    pub fn parse_ed25519_public_key(input: &str) -> Result<[u8; 32], AuditError> {
        let trimmed = input.trim();
        if trimmed.contains("-----BEGIN") {
            let der = decode_pem(trimmed)?;
            if der.len() == ED25519_SPKI_PREFIX.len() + 32 && der.starts_with(&ED25519_SPKI_PREFIX)
            {
                return Ok(der[ED25519_SPKI_PREFIX.len()..].try_into().unwrap());
            }
            return Err(AuditError::InvalidKey(
                "not an Ed25519 SubjectPublicKeyInfo PEM".to_owned(),
            ));
        }
        if let Ok(raw) = decode_hex(trimmed) {
            if raw.len() == 32 {
                return Ok(raw.try_into().unwrap());
            }
        }
        if let Ok(raw) = decode_b64_any(trimmed) {
            if raw.len() == 32 {
                return Ok(raw.try_into().unwrap());
            }
            if raw.len() == ED25519_SPKI_PREFIX.len() + 32 && raw.starts_with(&ED25519_SPKI_PREFIX)
            {
                return Ok(raw[ED25519_SPKI_PREFIX.len()..].try_into().unwrap());
            }
        }
        Err(AuditError::InvalidKey(
            "expected Ed25519 SPKI PEM, 64-char hex, or 32-byte base64 public key".to_owned(),
        ))
    }

    /// Verify an unpadded base64url Ed25519 signature over a hex digest.
    pub fn verify_digest_signature(
        public_key: &[u8; 32],
        hex_digest: &str,
        signature_b64url: &str,
    ) -> Result<(), AuditError> {
        let sig_bytes = decode_b64_any(signature_b64url.trim())
            .map_err(|_| AuditError::InvalidSignature("malformed base64 signature".to_owned()))?;
        let verifier = UnparsedPublicKey::new(&ED25519, public_key);
        verifier
            .verify(hex_digest.as_bytes(), &sig_bytes)
            .map_err(|_| AuditError::InvalidSignature("signature verification failed".to_owned()))
    }

    /// Verify a [`DecisionReceipt`]'s canonical digest and (when a public key is provided)
    /// its Ed25519 signature.
    pub fn verify_receipt(
        receipt: &DecisionReceipt,
        public_key: Option<&[u8; 32]>,
    ) -> Result<(), AuditError> {
        let expected = compute_receipt_digest(&receipt.body)?;
        if receipt.receipt_digest != expected {
            return Err(AuditError::DigestMismatch {
                expected,
                actual: receipt.receipt_digest.clone(),
            });
        }
        if let Some(pk) = public_key {
            let sig = receipt
                .signature
                .as_deref()
                .ok_or(AuditError::MissingSignature)?;
            verify_digest_signature(pk, &receipt.receipt_digest, sig)?;
        }
        Ok(())
    }

    /// Verify a [`ChainExportBundle`]: hash chain integrity, checkpoint consistency,
    /// checkpoint digest, and (when a public key is provided) checkpoint Ed25519 signature.
    pub fn verify_export(
        bundle: &ChainExportBundle,
        public_key: Option<&[u8; 32]>,
    ) -> Result<ChainVerificationResult, AuditError> {
        let start_seq = bundle.entries.first().map_or(1, |e| e.seq);
        let opts = VerifyChainOptions {
            expected_scope_id: Some(bundle.scope_id.clone()),
            start_seq: Some(start_seq),
            anchor_prev_hash: bundle.anchor_prev_hash.clone(),
        };
        let verified = verify_chain(&bundle.entries, &opts)?;
        let cp = &bundle.checkpoint.body;
        if cp.table != bundle.table {
            return Err(AuditError::CheckpointMismatch {
                scope_id: bundle.scope_id.clone(),
                reason: format!("table mismatch ({} != {})", cp.table, bundle.table),
            });
        }
        if cp.scope_id != bundle.scope_id {
            return Err(AuditError::CheckpointMismatch {
                scope_id: bundle.scope_id.clone(),
                reason: format!("scopeId mismatch ({} != {})", cp.scope_id, bundle.scope_id),
            });
        }
        if cp.entry_count != verified.entry_count {
            return Err(AuditError::CheckpointMismatch {
                scope_id: bundle.scope_id.clone(),
                reason: format!(
                    "entryCount mismatch ({} != {})",
                    cp.entry_count, verified.entry_count
                ),
            });
        }
        if cp.head_seq != verified.head_seq || cp.head_hash != verified.head_hash {
            return Err(AuditError::CheckpointMismatch {
                scope_id: bundle.scope_id.clone(),
                reason: format!(
                    "head mismatch (checkpoint seq={} hash={}, chain seq={} hash={})",
                    cp.head_seq, cp.head_hash, verified.head_seq, verified.head_hash
                ),
            });
        }
        let expected_digest = compute_checkpoint_digest(cp)?;
        if bundle.checkpoint.checkpoint_digest != expected_digest {
            return Err(AuditError::DigestMismatch {
                expected: expected_digest,
                actual: bundle.checkpoint.checkpoint_digest.clone(),
            });
        }
        if let Some(pk) = public_key {
            let sig = bundle
                .checkpoint
                .signature
                .as_deref()
                .ok_or(AuditError::MissingSignature)?;
            verify_digest_signature(pk, &bundle.checkpoint.checkpoint_digest, sig)?;
        }
        Ok(verified)
    }

    fn decode_pem(pem: &str) -> Result<Vec<u8>, AuditError> {
        let body: String = pem
            .lines()
            .map(str::trim)
            .filter(|line| !line.is_empty() && !line.starts_with("-----"))
            .collect();
        STANDARD
            .decode(body.as_bytes())
            .map_err(|e| AuditError::InvalidKey(format!("invalid PEM base64: {e}")))
    }

    fn decode_b64_any(s: &str) -> Result<Vec<u8>, AuditError> {
        URL_SAFE_NO_PAD
            .decode(s.as_bytes())
            .or_else(|_| STANDARD.decode(s.as_bytes()))
            .map_err(|e| AuditError::InvalidKey(e.to_string()))
    }

    fn decode_hex(s: &str) -> Result<Vec<u8>, AuditError> {
        if !s.len().is_multiple_of(2) {
            return Err(AuditError::InvalidKey("odd hex length".to_owned()));
        }
        let bytes = s.as_bytes();
        let mut out = Vec::with_capacity(bytes.len() / 2);
        for chunk in bytes.as_chunks::<2>().0 {
            let hi = hex_val(chunk[0])?;
            let lo = hex_val(chunk[1])?;
            out.push((hi << 4) | lo);
        }
        Ok(out)
    }

    fn hex_val(b: u8) -> Result<u8, AuditError> {
        match b {
            b'0'..=b'9' => Ok(b - b'0'),
            b'a'..=b'f' => Ok(b - b'a' + 10),
            b'A'..=b'F' => Ok(b - b'A' + 10),
            _ => Err(AuditError::InvalidKey("invalid hex digit".to_owned())),
        }
    }
}

#[cfg(not(target_arch = "wasm32"))]
pub use signing::{
    parse_ed25519_public_key, verify_digest_signature, verify_export, verify_receipt, AuditSigner,
};

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn canonical_json_sorts_keys_and_escapes_cleanly() {
        let value = json!({
            "z": 1,
            "a": { "d": true, "b": null, "c": "hello\n<world>&\"\\" },
            "m": [3, 2, 1]
        });
        assert_eq!(
            canonical_json(&value).unwrap(),
            r#"{"a":{"b":null,"c":"hello\n<world>&\"\\","d":true},"m":[3,2,1],"z":1}"#
        );
    }

    #[test]
    fn storage_precision_truncates_nanoseconds() {
        let micros = to_storage_precision(1_735_689_600, 123_456_789);
        assert_eq!(micros, 1_735_689_600_123_456);
        let formatted = format_utc_micros(micros);
        assert_eq!(formatted, "2025-01-01T00:00:00.123456Z");
        assert_eq!(parse_utc_micros(&formatted).unwrap(), micros);
        assert_eq!(
            parse_utc_micros("2025-01-01T00:00:00.123456789Z").unwrap(),
            micros
        );
    }

    #[test]
    fn verify_chain_detects_tampering_reordering_deletion_and_scope_lift() {
        let scope = "ws-alpha";
        let t1 = 1_735_689_600_000_000;
        let t2 = 1_735_689_601_000_000;
        let t3 = 1_735_689_602_000_000;
        let p1 = json!({"action": "create", "target": "doc-1"});
        let p2 = json!({"action": "approve", "target": "doc-1"});
        let p3 = json!({"action": "release", "target": "doc-1"});

        let h1 = compute_entry_hash_value(scope, 1, GENESIS_HASH, t1, &p1).unwrap();
        let h2 = compute_entry_hash_value(scope, 2, &h1, t2, &p2).unwrap();
        let h3 = compute_entry_hash_value(scope, 3, &h2, t3, &p3).unwrap();

        let chain = vec![
            ChainEntry {
                scope_id: scope.into(),
                seq: 1,
                prev_hash: GENESIS_HASH.into(),
                entry_hash: h1.clone(),
                created_at_micros: t1,
                payload: p1,
            },
            ChainEntry {
                scope_id: scope.into(),
                seq: 2,
                prev_hash: h1,
                entry_hash: h2.clone(),
                created_at_micros: t2,
                payload: p2,
            },
            ChainEntry {
                scope_id: scope.into(),
                seq: 3,
                prev_hash: h2,
                entry_hash: h3.clone(),
                created_at_micros: t3,
                payload: p3,
            },
        ];

        let res = verify_chain(&chain, &VerifyChainOptions::default()).unwrap();
        assert_eq!(res.entry_count, 3);
        assert_eq!(res.head_seq, 3);
        assert_eq!(res.head_hash, h3);

        // 1. Modify payload of seq 2.
        let mut modified = chain.clone();
        modified[1].payload = json!({"action": "tampered", "target": "doc-1"});
        assert!(matches!(
            verify_chain(&modified, &VerifyChainOptions::default()),
            Err(AuditError::EntryHashMismatch { scope_id, seq: 2, .. }) if scope_id == scope
        ));

        // 2. Reorder seq 2 and seq 3.
        let mut reordered = chain.clone();
        reordered.swap(1, 2);
        assert!(matches!(
            verify_chain(&reordered, &VerifyChainOptions::default()),
            Err(AuditError::SequenceMismatch { scope_id, expected_seq: 2, actual_seq: 3 }) if scope_id == scope
        ));

        // 3. Delete middle row (seq 2).
        let deleted = vec![chain[0].clone(), chain[2].clone()];
        assert!(matches!(
            verify_chain(&deleted, &VerifyChainOptions::default()),
            Err(AuditError::SequenceMismatch { scope_id, expected_seq: 2, actual_seq: 3 }) if scope_id == scope
        ));

        // 4. Cross-scope lift: copy entry into ws-beta keeping hash.
        let mut lifted = vec![chain[0].clone()];
        lifted[0].scope_id = "ws-beta".into();
        assert!(matches!(
            verify_chain(
                &lifted,
                &VerifyChainOptions {
                    expected_scope_id: Some("ws-beta".into()),
                    ..Default::default()
                }
            ),
            Err(AuditError::EntryHashMismatch { scope_id, seq: 1, .. }) if scope_id == "ws-beta"
        ));
    }

    #[test]
    fn shared_cross_language_vectors_match_byte_for_byte() {
        let path = std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../../../testdata/audit_vectors.json");
        if !path.exists() {
            return;
        }
        let raw = std::fs::read_to_string(&path).expect("read audit_vectors.json");
        let doc: Value = serde_json::from_str(&raw).expect("parse audit_vectors.json");

        for case in doc["canonicalJson"].as_array().unwrap() {
            let got = canonical_json(&case["input"]).unwrap();
            assert_eq!(got, case["expected"].as_str().unwrap());
        }

        for case in doc["entryHashes"].as_array().unwrap() {
            let scope = case["scopeId"].as_str().unwrap();
            let seq = case["seq"].as_i64().unwrap();
            let prev = case["prevHash"].as_str().unwrap();
            let micros = case["createdAtMicros"].as_i64().unwrap();
            let got_canon = canonical_json(&case["payload"]).unwrap();
            assert_eq!(got_canon, case["canonicalPayload"].as_str().unwrap());
            let got_hash = compute_entry_hash(scope, seq, prev, micros, &got_canon);
            assert_eq!(got_hash, case["entryHash"].as_str().unwrap());
        }

        let seed_hex = doc["signing"]["seedHex"].as_str().unwrap();
        let signer = AuditSigner::parse(seed_hex).unwrap();
        assert_eq!(signer.key_id(), doc["signing"]["keyId"].as_str().unwrap());
        let pub_bytes =
            parse_ed25519_public_key(doc["signing"]["publicKeyPem"].as_str().unwrap()).unwrap();
        assert_eq!(pub_bytes, signer.public_key_bytes());

        let receipt: DecisionReceipt = serde_json::from_value(doc["receipt"].clone()).unwrap();
        verify_receipt(&receipt, Some(&pub_bytes)).unwrap();

        let bundle: ChainExportBundle =
            serde_json::from_value(doc["exportBundle"].clone()).unwrap();
        verify_export(&bundle, Some(&pub_bytes)).unwrap();
    }
}
