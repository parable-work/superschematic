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
fn quote_ident(ident: &str) -> String {
    format!("\"{}\"", ident.replace('"', "\"\""))
}

#[cfg(feature = "postgres")]
pub mod postgres {
    use super::*;
    use tokio_postgres::Transaction;

    /// Append an entry inside an active Postgres transaction, serialized per
    /// `(table, scope_id)` via `pg_advisory_xact_lock(hashtextextended($1, 0))`.
    pub async fn append_audit_chain_tx(
        tx: &Transaction<'_>,
        table: &str,
        scope_column: Option<&str>,
        scope_id_input: Option<&str>,
        payload: &Value,
        created_at_micros: Option<i64>,
    ) -> Result<AppendAuditResult, String> {
        let scope_id = scope_id_input
            .filter(|s| !s.is_empty())
            .unwrap_or(GLOBAL_SCOPE_ID);
        let lock_key = format!("{table}:{scope_id}");
        tx.execute(
            "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))",
            &[&lock_key],
        )
        .await
        .map_err(|e| format!("acquire advisory lock: {e}"))?;

        let table_q = quote_ident(table);
        let head = if let Some(sc) = scope_column {
            let q = format!(
                "SELECT \"seq\", \"entry_hash\" FROM {table_q} WHERE {}::text = $1 ORDER BY \"seq\" DESC LIMIT 1",
                quote_ident(sc)
            );
            tx.query_opt(&q, &[&scope_id])
                .await
                .map_err(|e| format!("read audit head: {e}"))?
        } else {
            let q = format!(
                "SELECT \"seq\", \"entry_hash\" FROM {table_q} ORDER BY \"seq\" DESC LIMIT 1"
            );
            tx.query_opt(&q, &[])
                .await
                .map_err(|e| format!("read audit head: {e}"))?
        };

        let (prev_seq, prev_hash): (i64, String) = match head {
            Some(row) => (
                row.get::<_, i64>(0),
                row.get::<_, String>(1).trim().to_owned(),
            ),
            None => (0, GENESIS_HASH.to_owned()),
        };

        let next_seq = prev_seq + 1;
        let micros = created_at_micros.unwrap_or_else(now_micros);
        let canon = canonical_json(payload).map_err(|e| e.to_string())?;
        let entry_hash = compute_entry_hash(scope_id, next_seq, &prev_hash, micros, &canon);
        let id = uuid::Uuid::new_v4().to_string();
        let ts_str = format_utc_micros(micros);

        if let Some(sc) = scope_column {
            let q = format!(
                "INSERT INTO {table_q} (\"id\", {}, \"payload\", \"seq\", \"prev_hash\", \"entry_hash\", \"created_at\") VALUES ($1::uuid, $2::uuid, $3::jsonb, $4, $5, $6, $7::timestamptz)",
                quote_ident(sc)
            );
            tx.execute(
                &q,
                &[
                    &id,
                    &scope_id,
                    &canon,
                    &next_seq,
                    &prev_hash,
                    &entry_hash,
                    &ts_str,
                ],
            )
            .await
            .map_err(|e| format!("insert audit entry: {e}"))?;
        } else {
            let q = format!(
                "INSERT INTO {table_q} (\"id\", \"payload\", \"seq\", \"prev_hash\", \"entry_hash\", \"created_at\") VALUES ($1::uuid, $2::jsonb, $3, $4, $5, $6::timestamptz)"
            );
            tx.execute(
                &q,
                &[&id, &canon, &next_seq, &prev_hash, &entry_hash, &ts_str],
            )
            .await
            .map_err(|e| format!("insert audit entry: {e}"))?;
        }

        Ok(AppendAuditResult {
            id,
            scope_id: scope_id.to_owned(),
            seq: next_seq,
            prev_hash,
            entry_hash,
            created_at_micros: micros,
        })
    }

    /// Read all entries for a scope ordered by `seq ASC`.
    pub async fn read_entries(
        client: &tokio_postgres::Client,
        table: &str,
        scope_column: Option<&str>,
        scope_id_input: Option<&str>,
    ) -> Result<Vec<ChainEntry>, String> {
        let scope_id = scope_id_input
            .filter(|s| !s.is_empty())
            .unwrap_or(GLOBAL_SCOPE_ID);
        let table_q = quote_ident(table);
        let rows = if let Some(sc) = scope_column {
            let q = format!(
                "SELECT {}::text, \"seq\", \"prev_hash\", \"entry_hash\", to_char(\"created_at\" AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.US\"Z\"'), \"payload\"::text FROM {table_q} WHERE {}::text = $1 ORDER BY \"seq\" ASC",
                quote_ident(sc),
                quote_ident(sc)
            );
            client
                .query(&q, &[&scope_id])
                .await
                .map_err(|e| format!("read audit entries: {e}"))?
        } else {
            let q = format!(
                "SELECT 'global', \"seq\", \"prev_hash\", \"entry_hash\", to_char(\"created_at\" AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.US\"Z\"'), \"payload\"::text FROM {table_q} ORDER BY \"seq\" ASC"
            );
            client
                .query(&q, &[])
                .await
                .map_err(|e| format!("read audit entries: {e}"))?
        };
        let mut out = Vec::with_capacity(rows.len());
        for row in rows {
            let row_scope: String = row.get(0);
            let seq: i64 = row.get(1);
            let prev_hash: String = row.get::<_, String>(2).trim().to_owned();
            let entry_hash: String = row.get::<_, String>(3).trim().to_owned();
            let ts_str: String = row.get(4);
            let payload_str: String = row.get(5);
            let micros = parse_utc_micros(&ts_str).map_err(|e| e.to_string())?;
            let payload: Value =
                serde_json::from_str(&payload_str).map_err(|e| format!("parse payload: {e}"))?;
            out.push(ChainEntry {
                scope_id: row_scope,
                seq,
                prev_hash,
                entry_hash,
                created_at_micros: micros,
                payload,
            });
        }
        Ok(out)
    }

    /// Verify a scope's chain in Postgres.
    pub async fn verify_audit_chain(
        client: &tokio_postgres::Client,
        table: &str,
        scope_column: Option<&str>,
        scope_id: Option<&str>,
    ) -> Result<ChainVerificationResult, AuditError> {
        let effective = scope_id
            .filter(|s| !s.is_empty())
            .unwrap_or(GLOBAL_SCOPE_ID);
        let entries = read_entries(client, table, scope_column, Some(effective))
            .await
            .map_err(AuditError::Serialization)?;
        verify_chain(
            &entries,
            &VerifyChainOptions {
                expected_scope_id: Some(effective.to_owned()),
                ..Default::default()
            },
        )
    }

    /// Export a scope's verified chain with an optionally signed head checkpoint.
    pub async fn export_audit_chain(
        client: &tokio_postgres::Client,
        table: &str,
        scope_column: Option<&str>,
        scope_id: Option<&str>,
        signer: Option<&AuditSigner>,
    ) -> Result<ChainExportBundle, AuditError> {
        let effective = scope_id
            .filter(|s| !s.is_empty())
            .unwrap_or(GLOBAL_SCOPE_ID);
        let entries = read_entries(client, table, scope_column, Some(effective))
            .await
            .map_err(AuditError::Serialization)?;
        let verified = verify_chain(
            &entries,
            &VerifyChainOptions {
                expected_scope_id: Some(effective.to_owned()),
                ..Default::default()
            },
        )?;
        let cp_body = ChainCheckpointBody {
            table: table.to_owned(),
            scope_id: effective.to_owned(),
            head_seq: verified.head_seq,
            head_hash: verified.head_hash,
            entry_count: verified.entry_count,
            exported_at_micros: now_micros(),
        };
        let checkpoint = match signer {
            Some(s) => s.sign_checkpoint(cp_body)?,
            None => SignedChainCheckpoint {
                checkpoint_digest: compute_checkpoint_digest(&cp_body)?,
                body: cp_body,
                signature: None,
                key_id: None,
            },
        };
        Ok(ChainExportBundle {
            kind: "auditChainExport".to_owned(),
            version: HASH_VERSION,
            table: table.to_owned(),
            scope_id: effective.to_owned(),
            anchor_prev_hash: None,
            entries,
            checkpoint,
        })
    }

    /// Persist a signed decision receipt on a Postgres client/transaction.
    pub async fn persist_decision_receipt(
        client: &tokio_postgres::Client,
        table: &str,
        mut body: DecisionReceiptBody,
        signer: Option<&AuditSigner>,
    ) -> Result<DecisionReceipt, String> {
        if body.id.is_empty() {
            body.id = uuid::Uuid::new_v4().to_string();
        }
        if body.scope_id.is_empty() {
            body.scope_id = GLOBAL_SCOPE_ID.to_owned();
        }
        if body.created_at_micros == 0 {
            body.created_at_micros = now_micros();
        }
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
        let rule_json = canonical_json(&receipt.body.rule_snapshot).map_err(|e| e.to_string())?;
        let ev_json = canonical_json(&receipt.body.evidence_snapshot).map_err(|e| e.to_string())?;
        let ts_str = format_utc_micros(receipt.body.created_at_micros);
        let q = format!(
            "INSERT INTO {} (\"id\", \"scope_id\", \"target_type\", \"target_id\", \"operation\", \"outcome\", \"rule_snapshot\", \"evidence_snapshot\", \"actor_id\", \"acting_for_id\", \"receipt_digest\", \"signature\", \"key_id\", \"created_at\") VALUES ($1::uuid,$2,$3,$4,$5,$6,$7::jsonb,$8::jsonb,$9,$10,$11,$12,$13,$14::timestamptz)",
            quote_ident(table)
        );
        client
            .execute(
                &q,
                &[
                    &receipt.body.id,
                    &receipt.body.scope_id,
                    &receipt.body.target_type,
                    &receipt.body.target_id,
                    &receipt.body.operation,
                    &receipt.body.outcome,
                    &rule_json,
                    &ev_json,
                    &receipt.body.actor_id,
                    &receipt.body.acting_for_id,
                    &receipt.receipt_digest,
                    &receipt.signature,
                    &receipt.key_id,
                    &ts_str,
                ],
            )
            .await
            .map_err(|e| format!("insert decision receipt: {e}"))?;
        Ok(receipt)
    }
}

#[cfg(feature = "sqlite")]
pub mod sqlite {
    use super::*;
    use rusqlite::{params, Connection, OptionalExtension, TransactionBehavior};

    /// Append one hash-chained entry on SQLite inside a `BEGIN IMMEDIATE` transaction.
    pub fn append_audit_chain(
        conn: &mut Connection,
        table: &str,
        scope_column: Option<&str>,
        scope_id_input: Option<&str>,
        payload: &Value,
        created_at_micros: Option<i64>,
    ) -> Result<AppendAuditResult, String> {
        let scope_id = scope_id_input
            .filter(|s| !s.is_empty())
            .unwrap_or(GLOBAL_SCOPE_ID);
        let tx = conn
            .transaction_with_behavior(TransactionBehavior::Immediate)
            .map_err(|e| format!("sqlite begin immediate: {e}"))?;
        let table_q = quote_ident(table);
        let head: Option<(i64, String)> = if let Some(sc) = scope_column {
            let q = format!(
                "SELECT \"seq\", \"entry_hash\" FROM {table_q} WHERE {} = ?1 ORDER BY \"seq\" DESC LIMIT 1",
                quote_ident(sc)
            );
            tx.query_row(&q, params![scope_id], |r| Ok((r.get(0)?, r.get(1)?)))
                .optional()
                .map_err(|e| format!("read sqlite audit head: {e}"))?
        } else {
            let q = format!(
                "SELECT \"seq\", \"entry_hash\" FROM {table_q} ORDER BY \"seq\" DESC LIMIT 1"
            );
            tx.query_row(&q, [], |r| Ok((r.get(0)?, r.get(1)?)))
                .optional()
                .map_err(|e| format!("read sqlite audit head: {e}"))?
        };
        let (prev_seq, prev_hash) = head.unwrap_or_else(|| (0, GENESIS_HASH.to_owned()));
        let next_seq = prev_seq + 1;
        let micros = created_at_micros.unwrap_or_else(now_micros);
        let canon = canonical_json(payload).map_err(|e| e.to_string())?;
        let entry_hash = compute_entry_hash(scope_id, next_seq, &prev_hash, micros, &canon);
        let id = uuid::Uuid::new_v4().to_string();
        let ts_str = format_utc_micros(micros);

        if let Some(sc) = scope_column {
            let q = format!(
                "INSERT INTO {table_q} (\"id\", {}, \"payload\", \"seq\", \"prev_hash\", \"entry_hash\", \"created_at\") VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)",
                quote_ident(sc)
            );
            tx.execute(
                &q,
                params![id, scope_id, canon, next_seq, prev_hash, entry_hash, ts_str],
            )
            .map_err(|e| format!("insert sqlite audit entry: {e}"))?;
        } else {
            let q = format!(
                "INSERT INTO {table_q} (\"id\", \"payload\", \"seq\", \"prev_hash\", \"entry_hash\", \"created_at\") VALUES (?1, ?2, ?3, ?4, ?5, ?6)"
            );
            tx.execute(
                &q,
                params![id, canon, next_seq, prev_hash, entry_hash, ts_str],
            )
            .map_err(|e| format!("insert sqlite audit entry: {e}"))?;
        }
        tx.commit()
            .map_err(|e| format!("commit sqlite audit entry: {e}"))?;
        Ok(AppendAuditResult {
            id,
            scope_id: scope_id.to_owned(),
            seq: next_seq,
            prev_hash,
            entry_hash,
            created_at_micros: micros,
        })
    }

    /// Read all audit chain entries for a scope in sequence order from SQLite.
    pub fn read_audit_chain_entries(
        conn: &Connection,
        table: &str,
        scope_column: Option<&str>,
        scope_id: Option<&str>,
    ) -> Result<Vec<ChainEntry>, AuditError> {
        let effective = scope_id
            .filter(|s| !s.is_empty())
            .unwrap_or(GLOBAL_SCOPE_ID);
        let table_q = quote_ident(table);
        let mut entries = Vec::new();
        if let Some(sc) = scope_column {
            let q = format!(
                "SELECT {}, \"seq\", \"prev_hash\", \"entry_hash\", \"created_at\", \"payload\" FROM {table_q} WHERE {} = ?1 ORDER BY \"seq\" ASC",
                quote_ident(sc),
                quote_ident(sc)
            );
            let mut stmt = conn
                .prepare(&q)
                .map_err(|e| AuditError::Serialization(e.to_string()))?;
            let rows = stmt
                .query_map(params![effective], |r| {
                    Ok((
                        r.get::<_, String>(0)?,
                        r.get::<_, i64>(1)?,
                        r.get::<_, String>(2)?,
                        r.get::<_, String>(3)?,
                        r.get::<_, String>(4)?,
                        r.get::<_, String>(5)?,
                    ))
                })
                .map_err(|e| AuditError::Serialization(e.to_string()))?;
            for row in rows {
                let (row_scope, seq, prev_hash, entry_hash, ts_str, payload_str) =
                    row.map_err(|e| AuditError::Serialization(e.to_string()))?;
                entries.push(ChainEntry {
                    scope_id: row_scope,
                    seq,
                    prev_hash,
                    entry_hash,
                    created_at_micros: parse_utc_micros(&ts_str)?,
                    payload: serde_json::from_str(&payload_str)
                        .map_err(|e| AuditError::Serialization(e.to_string()))?,
                });
            }
        } else {
            let q = format!(
                "SELECT 'global', \"seq\", \"prev_hash\", \"entry_hash\", \"created_at\", \"payload\" FROM {table_q} ORDER BY \"seq\" ASC"
            );
            let mut stmt = conn
                .prepare(&q)
                .map_err(|e| AuditError::Serialization(e.to_string()))?;
            let rows = stmt
                .query_map([], |r| {
                    Ok((
                        r.get::<_, String>(0)?,
                        r.get::<_, i64>(1)?,
                        r.get::<_, String>(2)?,
                        r.get::<_, String>(3)?,
                        r.get::<_, String>(4)?,
                        r.get::<_, String>(5)?,
                    ))
                })
                .map_err(|e| AuditError::Serialization(e.to_string()))?;
            for row in rows {
                let (row_scope, seq, prev_hash, entry_hash, ts_str, payload_str) =
                    row.map_err(|e| AuditError::Serialization(e.to_string()))?;
                entries.push(ChainEntry {
                    scope_id: row_scope,
                    seq,
                    prev_hash,
                    entry_hash,
                    created_at_micros: parse_utc_micros(&ts_str)?,
                    payload: serde_json::from_str(&payload_str)
                        .map_err(|e| AuditError::Serialization(e.to_string()))?,
                });
            }
        }
        Ok(entries)
    }

    /// Verify a scope's chain in SQLite.
    pub fn verify_audit_chain(
        conn: &Connection,
        table: &str,
        scope_column: Option<&str>,
        scope_id: Option<&str>,
    ) -> Result<ChainVerificationResult, AuditError> {
        let effective = scope_id
            .filter(|s| !s.is_empty())
            .unwrap_or(GLOBAL_SCOPE_ID);
        let entries = read_audit_chain_entries(conn, table, scope_column, Some(effective))?;
        verify_chain(
            &entries,
            &VerifyChainOptions {
                expected_scope_id: Some(effective.to_owned()),
                ..Default::default()
            },
        )
    }

    /// Verify and export a scope's audit chain from SQLite as a signed JSON bundle.
    pub fn export_audit_chain(
        conn: &Connection,
        table: &str,
        scope_column: Option<&str>,
        scope_id: Option<&str>,
        signer: Option<&AuditSigner>,
    ) -> Result<ChainExportBundle, AuditError> {
        let effective = scope_id
            .filter(|s| !s.is_empty())
            .unwrap_or(GLOBAL_SCOPE_ID);
        let entries = read_audit_chain_entries(conn, table, scope_column, Some(effective))?;
        let verified = verify_chain(
            &entries,
            &VerifyChainOptions {
                expected_scope_id: Some(effective.to_owned()),
                ..Default::default()
            },
        )?;
        let body = ChainCheckpointBody {
            table: table.to_owned(),
            scope_id: verified.scope_id.clone(),
            head_seq: verified.head_seq,
            head_hash: verified.head_hash.clone(),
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

    /// Compute canonical digest, optionally sign, and persist a DecisionReceipt in SQLite.
    pub fn persist_decision_receipt(
        conn: &Connection,
        table: &str,
        body: DecisionReceiptBody,
        signer: Option<&AuditSigner>,
    ) -> Result<DecisionReceipt, String> {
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
        let rule_json = canonical_json(&receipt.body.rule_snapshot).map_err(|e| e.to_string())?;
        let ev_json = canonical_json(&receipt.body.evidence_snapshot).map_err(|e| e.to_string())?;
        let ts = format_utc_micros(receipt.body.created_at_micros);
        let q = format!(
            "INSERT INTO {} (\"id\", \"scope_id\", \"target_type\", \"target_id\", \"operation\", \"outcome\", \"rule_snapshot\", \"evidence_snapshot\", \"actor_id\", \"acting_for_id\", \"receipt_digest\", \"signature\", \"key_id\", \"created_at\") VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?13, ?14)",
            quote_ident(table)
        );
        conn.execute(
            &q,
            params![
                receipt.body.id,
                receipt.body.scope_id,
                receipt.body.target_type,
                receipt.body.target_id,
                receipt.body.operation,
                receipt.body.outcome,
                rule_json,
                ev_json,
                receipt.body.actor_id,
                receipt.body.acting_for_id,
                receipt.receipt_digest,
                receipt.signature,
                receipt.key_id,
                ts,
            ],
        )
        .map_err(|e| format!("insert sqlite decision receipt: {e}"))?;
        Ok(receipt)
    }
}
