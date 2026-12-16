//! Tamper-evident hash-chained audit logs (`@auditChain`) and signed,
//! offline-verifiable decision receipts (#925).
//!
//! Byte-identical to `superschematic-audit` (engine workspace), Go's
//! `runtime/schema/go/audit`, and TypeScript's `@superschematic/http-runtime/audit`,
//! verified against the shared `testdata/audit_vectors.json` corpus.

use std::collections::BTreeMap;
use std::fmt;

use aws_lc_rs::digest::{Context, SHA256};
use aws_lc_rs::signature::{Ed25519KeyPair, KeyPair, UnparsedPublicKey, ED25519};
use base64::engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD};
use base64::Engine;
use serde::{Deserialize, Serialize};
use serde_json::Value;

/// Current TLV hash format version.
pub const HASH_VERSION: u8 = 2;

/// Genesis `prev_hash` for sequence 1 (64 ASCII zero hex chars).
pub const GENESIS_HASH: &str = "0000000000000000000000000000000000000000000000000000000000000000";

/// Domain separator for decision receipt digests.
pub const RECEIPT_DOMAIN_PREFIX: &str = "superschematic-decision-receipt-v1\n";

/// Domain separator for audit chain export checkpoint digests.
pub const CHECKPOINT_DOMAIN_PREFIX: &str = "superschematic-audit-checkpoint-v1\n";

/// Default scope identifier used for unscoped audit chains.
pub const GLOBAL_SCOPE_ID: &str = "global";

const ED25519_SPKI_PREFIX: [u8; 12] = [
    0x30, 0x2a, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x03, 0x21, 0x00,
];
const ED25519_PKCS8_PREFIX: [u8; 16] = [
    0x30, 0x2e, 0x02, 0x01, 0x00, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x04, 0x22, 0x04, 0x20,
];

/// Truncate `(secs, subsec_nanos)` to Postgres `TIMESTAMPTZ` microsecond precision.
pub fn to_storage_precision(secs: i64, subsec_nanos: u32) -> i64 {
    secs.saturating_mul(1_000_000)
        .saturating_add(i64::from(subsec_nanos / 1_000))
}

/// Format UTC microseconds as RFC 3339 UTC with 6 fractional digits.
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

/// Parse an RFC 3339 timestamp string into UTC microseconds, truncating sub-microsecond precision.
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
    // As the engine's audit crate checks them: a field out of its range is
    // no instant, and a day of 0 would underflow days_from_civil.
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
        let mut padded = [b'0'; 6];
        for (i, b) in after_dot[..digit_len].bytes().take(6).enumerate() {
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

/// Deterministic canonical JSON matching `superschematic-audit`, Go, and TypeScript.
pub fn canonical_json(value: &Value) -> Result<String, AuditError> {
    let mut out = String::new();
    write_canonical_json(value, &mut out)?;
    Ok(out)
}

fn write_canonical_json(value: &Value, out: &mut String) -> Result<(), AuditError> {
    match value {
        Value::Null => out.push_str("null"),
        Value::Bool(b) => out.push_str(if *b { "true" } else { "false" }),
        Value::Number(n) => {
            if let Some(i) = n.as_i64() {
                out.push_str(&i.to_string());
            } else if let Some(u) = n.as_u64() {
                out.push_str(&u.to_string());
            } else if let Some(f) = n.as_f64() {
                if !f.is_finite() {
                    return Err(AuditError::NonFiniteNumber);
                }
                if f == 0.0 {
                    out.push('0');
                } else if f.fract() == 0.0 && f.abs() <= 9_007_199_254_740_991.0 {
                    out.push_str(&(f as i64).to_string());
                } else {
                    out.push_str(&f.to_string());
                }
            } else {
                return Err(AuditError::NonFiniteNumber);
            }
        }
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

/// Compute the TLV SHA-256 entry hash (64 lowercase hex chars).
pub fn compute_entry_hash(
    scope_id: &str,
    seq: i64,
    prev_hash: &str,
    created_at_utc_micros: i64,
    canonical_payload: &str,
) -> String {
    let mut ctx = Context::new(&SHA256);
    ctx.update(&[HASH_VERSION]);
    update_tlv(&mut ctx, 0x01, scope_id.as_bytes());
    update_tlv(&mut ctx, 0x02, &seq.to_be_bytes());
    update_tlv(&mut ctx, 0x03, prev_hash.as_bytes());
    update_tlv(&mut ctx, 0x04, &created_at_utc_micros.to_be_bytes());
    update_tlv(&mut ctx, 0x05, canonical_payload.as_bytes());
    hex_lower(ctx.finish().as_ref())
}

/// Canonicalize `payload` and compute the TLV SHA-256 entry hash.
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

fn update_tlv(ctx: &mut Context, tag: u8, bytes: &[u8]) {
    ctx.update(&[tag]);
    ctx.update(&(bytes.len() as u32).to_be_bytes());
    ctx.update(bytes);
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

/// Compute the SHA-256 digest of a [`DecisionReceiptBody`].
pub fn compute_receipt_digest(body: &DecisionReceiptBody) -> Result<String, AuditError> {
    let value = serde_json::to_value(body).map_err(|e| AuditError::Serialization(e.to_string()))?;
    let canonical = canonical_json(&value)?;
    let mut ctx = Context::new(&SHA256);
    ctx.update(RECEIPT_DOMAIN_PREFIX.as_bytes());
    ctx.update(canonical.as_bytes());
    Ok(hex_lower(ctx.finish().as_ref()))
}

/// Input for minting a canonical decision receipt for a `@versionGraph` release (D138, #925).
#[derive(Clone, Debug)]
pub struct VersionGraphReleaseReceiptInput {
    pub id: String,
    pub scope_id: String,
    pub target_type: String,
    pub root_id: String,
    pub release_tag: String,
    pub commit_hash: String,
    pub parent_commit_hash: String,
    pub outcome: String,
    pub actor_id: String,
    pub acting_for_id: Option<String>,
    pub rule_snapshot: Option<Value>,
    pub evidence_snapshot: Option<Value>,
    pub created_at_micros: i64,
}

/// Build a canonical [`DecisionReceiptBody`] for a `@versionGraph` release (#925).
pub fn build_version_graph_release_receipt(
    input: VersionGraphReleaseReceiptInput,
) -> DecisionReceiptBody {
    let scope_id = if input.scope_id.is_empty() {
        GLOBAL_SCOPE_ID.to_owned()
    } else {
        input.scope_id
    };
    let outcome = if input.outcome.is_empty() {
        "accepted".to_owned()
    } else {
        input.outcome
    };
    let operation = if input.release_tag.is_empty() {
        "versionGraph.release".to_owned()
    } else {
        format!("versionGraph.release:{}", input.release_tag)
    };
    let rule_snapshot = input.rule_snapshot.unwrap_or_else(|| {
        serde_json::json!({
            "kind": "versionGraph.release",
            "releaseTag": input.release_tag,
            "commitHash": input.commit_hash,
            "parentCommitHash": input.parent_commit_hash,
        })
    });
    let evidence_snapshot = input.evidence_snapshot.unwrap_or_else(|| {
        serde_json::json!({
            "rootId": input.root_id,
            "commitHash": input.commit_hash,
        })
    });
    DecisionReceiptBody {
        id: input.id,
        scope_id,
        target_type: input.target_type,
        target_id: input.root_id,
        operation,
        outcome,
        rule_snapshot,
        evidence_snapshot,
        actor_id: input.actor_id,
        acting_for_id: input.acting_for_id,
        created_at_micros: input.created_at_micros,
    }
}

/// Compute the SHA-256 digest of a [`ChainCheckpointBody`].
pub fn compute_checkpoint_digest(body: &ChainCheckpointBody) -> Result<String, AuditError> {
    let value = serde_json::to_value(body).map_err(|e| AuditError::Serialization(e.to_string()))?;
    let canonical = canonical_json(&value)?;
    let mut ctx = Context::new(&SHA256);
    ctx.update(CHECKPOINT_DOMAIN_PREFIX.as_bytes());
    ctx.update(canonical.as_bytes());
    Ok(hex_lower(ctx.finish().as_ref()))
}

/// Compute the RFC 7638 JWK thumbprint `keyId` for a 32-byte raw Ed25519 public key.
pub fn ed25519_key_id(public_key_bytes: &[u8; 32]) -> String {
    let x = URL_SAFE_NO_PAD.encode(public_key_bytes);
    let jwk = format!(r#"{{"crv":"Ed25519","kty":"OKP","x":"{x}"}}"#);
    let digest = aws_lc_rs::digest::digest(&SHA256, jwk.as_bytes());
    URL_SAFE_NO_PAD.encode(digest.as_ref())
}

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

#[derive(Clone, Debug, Default)]
pub struct VerifyChainOptions {
    pub expected_scope_id: Option<String>,
    pub start_seq: Option<i64>,
    pub anchor_prev_hash: Option<String>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ChainVerificationResult {
    pub scope_id: String,
    pub entry_count: u64,
    pub head_seq: i64,
    pub head_hash: String,
}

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

/// Verify a sequence of chain entries, pinpointing exact `(scope_id, seq)` on failure.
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

/// Ed25519 signer for audit checkpoints and decision receipts.
pub struct AuditSigner {
    key_pair: Ed25519KeyPair,
    public_bytes: [u8; 32],
    key_id: String,
}

impl AuditSigner {
    pub fn from_seed(seed: &[u8; 32]) -> Result<Self, AuditError> {
        let key_pair = Ed25519KeyPair::from_seed_unchecked(seed)
            .map_err(|e| AuditError::InvalidKey(e.to_string()))?;
        let public_bytes: [u8; 32] = key_pair
            .public_key()
            .as_ref()
            .try_into()
            .map_err(|_| AuditError::InvalidKey("expected 32-byte public key".to_owned()))?;
        let key_id = ed25519_key_id(&public_bytes);
        Ok(Self {
            key_pair,
            public_bytes,
            key_id,
        })
    }

    pub fn parse(input: &str) -> Result<Self, AuditError> {
        let trimmed = input.trim();
        if trimmed.contains("-----BEGIN") {
            let der = decode_pem(trimmed)?;
            if der.len() == ED25519_PKCS8_PREFIX.len() + 32
                && der.starts_with(&ED25519_PKCS8_PREFIX)
            {
                let seed: [u8; 32] = der[ED25519_PKCS8_PREFIX.len()..].try_into().unwrap();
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

    pub fn key_id(&self) -> &str {
        &self.key_id
    }

    pub fn public_key_bytes(&self) -> [u8; 32] {
        self.public_bytes
    }

    pub fn sign_digest(&self, hex_digest: &str) -> String {
        URL_SAFE_NO_PAD.encode(self.key_pair.sign(hex_digest.as_bytes()).as_ref())
    }

    pub fn sign_receipt(&self, body: DecisionReceiptBody) -> Result<DecisionReceipt, AuditError> {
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

pub fn parse_ed25519_public_key(input: &str) -> Result<[u8; 32], AuditError> {
    let trimmed = input.trim();
    if trimmed.contains("-----BEGIN") {
        let der = decode_pem(trimmed)?;
        if der.len() == ED25519_SPKI_PREFIX.len() + 32 && der.starts_with(&ED25519_SPKI_PREFIX) {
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
        if raw.len() == ED25519_SPKI_PREFIX.len() + 32 && raw.starts_with(&ED25519_SPKI_PREFIX) {
            return Ok(raw[ED25519_SPKI_PREFIX.len()..].try_into().unwrap());
        }
    }
    Err(AuditError::InvalidKey(
        "expected Ed25519 SPKI PEM, 64-char hex, or 32-byte base64 public key".to_owned(),
    ))
}

pub fn verify_digest_signature(
    public_key: &[u8; 32],
    hex_digest: &str,
    signature_b64url: &str,
) -> Result<(), AuditError> {
    let sig_bytes = decode_b64_any(signature_b64url.trim())
        .map_err(|_| AuditError::InvalidSignature("malformed base64 signature".to_owned()))?;
    UnparsedPublicKey::new(&ED25519, public_key)
        .verify(hex_digest.as_bytes(), &sig_bytes)
        .map_err(|_| AuditError::InvalidSignature("signature verification failed".to_owned()))
}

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

pub fn verify_export(
    bundle: &ChainExportBundle,
    public_key: Option<&[u8; 32]>,
) -> Result<ChainVerificationResult, AuditError> {
    let start_seq = bundle.entries.first().map_or(1, |e| e.seq);
    let verified = verify_chain(
        &bundle.entries,
        &VerifyChainOptions {
            expected_scope_id: Some(bundle.scope_id.clone()),
            start_seq: Some(start_seq),
            anchor_prev_hash: bundle.anchor_prev_hash.clone(),
        },
    )?;
    let cp = &bundle.checkpoint.body;
    if cp.table != bundle.table
        || cp.scope_id != bundle.scope_id
        || cp.entry_count != verified.entry_count
        || cp.head_seq != verified.head_seq
        || cp.head_hash != verified.head_hash
    {
        return Err(AuditError::CheckpointMismatch {
            scope_id: bundle.scope_id.clone(),
            reason: "checkpoint header does not match verified chain".to_owned(),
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
        .filter(|l| !l.is_empty() && !l.starts_with("-----"))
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
    let mut out = Vec::with_capacity(s.len() / 2);
    for chunk in s.as_bytes().as_chunks::<2>().0 {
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
