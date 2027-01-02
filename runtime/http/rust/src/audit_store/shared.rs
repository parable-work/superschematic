//! The chain contents, verification and signing are independent of the driver.

use super::sql::Statements;
use super::*;
use crate::orm::store::{SqlRow, SqlValue};
use crate::orm::Error;

pub(super) fn scope_id(scope: Option<&str>) -> &str {
    scope.filter(|s| !s.is_empty()).unwrap_or(GLOBAL_SCOPE_ID)
}

pub(super) fn head(row: &SqlRow<'_>) -> Result<(i64, String), Error> {
    Ok((row.get(0)?, row.get(1)?))
}

fn text(value: &str) -> SqlValue {
    SqlValue::Text(Some(value.to_owned()))
}

impl Statements {
    // A Postgres hash may be a padded CHAR value. SQLite stores exact text.
    fn hash(&self, value: String) -> String {
        if self.postgres {
            value.trim().to_owned()
        } else {
            value
        }
    }

    pub(super) fn next_entry(
        &self,
        scope: &str,
        head: Option<(i64, String)>,
        payload: &Value,
        created_at_micros: Option<i64>,
    ) -> Result<(AppendAuditResult, Vec<SqlValue>), String> {
        let (prev_seq, hash) = head.unwrap_or_else(|| (0, GENESIS_HASH.to_owned()));
        let prev_hash = self.hash(hash);
        let seq = prev_seq + 1;
        let micros = created_at_micros.unwrap_or_else(now_micros);
        let canon = canonical_json(payload).map_err(|e| e.to_string())?;
        let entry_hash = compute_entry_hash(scope, seq, &prev_hash, micros, &canon);
        let id = uuid::Uuid::new_v4().to_string();
        let mut values = Vec::with_capacity(7);
        values.push(text(&id));
        if self.scoped() {
            values.push(text(scope));
        }
        values.extend([
            SqlValue::Text(Some(canon)),
            SqlValue::Int(Some(seq)),
            text(&prev_hash),
            text(&entry_hash),
            SqlValue::Text(Some(format_utc_micros(micros))),
        ]);
        Ok((
            AppendAuditResult {
                id,
                scope_id: scope.to_owned(),
                seq,
                prev_hash,
                entry_hash,
                created_at_micros: micros,
            },
            values,
        ))
    }

    pub(super) fn entry(&self, row: &SqlRow<'_>) -> Result<ChainEntry, AuditError> {
        let serialization = |e: Error| AuditError::Serialization(e.to_string());
        let scope_id = row.get(0).map_err(serialization)?;
        let seq = row.get(1).map_err(serialization)?;
        let prev_hash = self.hash(row.get(2).map_err(serialization)?);
        let entry_hash = self.hash(row.get(3).map_err(serialization)?);
        let ts: String = row.get(4).map_err(serialization)?;
        let payload: String = row.get(5).map_err(serialization)?;
        Ok(ChainEntry {
            scope_id,
            seq,
            prev_hash,
            entry_hash,
            created_at_micros: parse_utc_micros(&ts)?,
            payload: serde_json::from_str(&payload).map_err(|e| {
                AuditError::Serialization(if self.postgres {
                    format!("parse payload: {e}")
                } else {
                    e.to_string()
                })
            })?,
        })
    }
}

pub(super) fn verify(
    scope: &str,
    entries: &[ChainEntry],
) -> Result<ChainVerificationResult, AuditError> {
    verify_chain(
        entries,
        &VerifyChainOptions {
            expected_scope_id: Some(scope.to_owned()),
            ..Default::default()
        },
    )
}

pub(super) fn export(
    table: &str,
    scope: &str,
    entries: Vec<ChainEntry>,
    signer: Option<&AuditSigner>,
) -> Result<ChainExportBundle, AuditError> {
    let verified = verify(scope, &entries)?;
    let body = ChainCheckpointBody {
        table: table.to_owned(),
        scope_id: verified.scope_id.clone(),
        head_seq: verified.head_seq,
        head_hash: verified.head_hash,
        entry_count: verified.entry_count,
        exported_at_micros: now_micros(),
    };
    let checkpoint = match signer {
        Some(s) => s.sign_checkpoint(body)?,
        None => SignedChainCheckpoint {
            checkpoint_digest: compute_checkpoint_digest(&body)?,
            body,
            signature: None,
            key_id: None,
        },
    };
    Ok(ChainExportBundle {
        kind: "auditChainExport".to_owned(),
        version: HASH_VERSION,
        table: table.to_owned(),
        scope_id: verified.scope_id,
        anchor_prev_hash: None,
        entries,
        checkpoint,
    })
}

pub(super) fn receipt(
    body: DecisionReceiptBody,
    signer: Option<&AuditSigner>,
) -> Result<(DecisionReceipt, [SqlValue; 14]), String> {
    let receipt = match signer {
        Some(s) => s.sign_receipt(body).map_err(|e| e.to_string())?,
        None => {
            let digest = compute_receipt_digest(&body).map_err(|e| e.to_string())?;
            DecisionReceipt {
                kind: "decisionReceipt".to_owned(),
                body,
                receipt_digest: digest,
                signature: None,
                key_id: None,
            }
        }
    };
    let body = &receipt.body;
    let rule_json = canonical_json(&body.rule_snapshot).map_err(|e| e.to_string())?;
    let ev_json = canonical_json(&body.evidence_snapshot).map_err(|e| e.to_string())?;
    let args = [
        text(&body.id),
        text(&body.scope_id),
        text(&body.target_type),
        text(&body.target_id),
        text(&body.operation),
        text(&body.outcome),
        SqlValue::Text(Some(rule_json)),
        SqlValue::Text(Some(ev_json)),
        text(&body.actor_id),
        SqlValue::Text(body.acting_for_id.clone()),
        text(&receipt.receipt_digest),
        SqlValue::Text(receipt.signature.clone()),
        SqlValue::Text(receipt.key_id.clone()),
        SqlValue::Text(Some(format_utc_micros(body.created_at_micros))),
    ];
    Ok((receipt, args))
}
