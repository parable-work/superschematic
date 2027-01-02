//! Postgres and SQLite runtime stores for `@auditChain` tables and signed
//! decision receipts (#925).

#[cfg(any(feature = "postgres", feature = "sqlite"))]
use std::time::{SystemTime, UNIX_EPOCH};

#[cfg(any(feature = "postgres", feature = "sqlite"))]
use serde_json::Value;

#[cfg(any(feature = "postgres", feature = "sqlite"))]
use crate::audit::{
    canonical_json, compute_checkpoint_digest, compute_entry_hash, compute_receipt_digest,
    format_utc_micros, parse_utc_micros, to_storage_precision, verify_chain, AuditError,
    AuditSigner, ChainCheckpointBody, ChainEntry, ChainExportBundle, ChainVerificationResult,
    DecisionReceipt, DecisionReceiptBody, SignedChainCheckpoint, VerifyChainOptions, GENESIS_HASH,
    GLOBAL_SCOPE_ID, HASH_VERSION,
};

/// Result of appending one entry into an audit chain.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct AppendAuditResult {
    pub id: String,
    pub scope_id: String,
    pub seq: i64,
    pub prev_hash: String,
    pub entry_hash: String,
    pub created_at_micros: i64,
}

#[cfg(any(feature = "postgres", feature = "sqlite"))]
fn now_micros() -> i64 {
    let dur = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default();
    to_storage_precision(dur.as_secs() as i64, dur.subsec_nanos())
}

#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod sql;

#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod shared;

#[cfg(feature = "postgres")]
pub mod postgres;

#[cfg(feature = "sqlite")]
pub mod sqlite;
