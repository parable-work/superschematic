//! A borrowed tokio-postgres connection or transaction has no deadpool
//! statement cache. Typed queries bind in a single round trip and leave
//! the caller's transaction, including its RLS settings, untouched.

use super::sql::Statements;
use super::*;
use crate::orm::store::{SqlRow, SqlValue};
use tokio_postgres::types::{ToSql, Type};
use tokio_postgres::{Client, Transaction};

type Parameter<'a> = (&'a (dyn ToSql + Sync), Type);

fn typed(values: &[SqlValue]) -> Vec<Parameter<'_>> {
    values
        .iter()
        .map(|v| -> Parameter<'_> {
            match v {
                SqlValue::Text(text) => (text, Type::TEXT),
                SqlValue::Int(n) => (n, Type::INT8),
                SqlValue::Float(n) => (n, Type::FLOAT8),
            }
        })
        .collect()
}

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
    let scope = shared::scope_id(scope_id_input);
    let sql = Statements::for_table(table, scope_column, true);
    let lock_key = format!("{table}:{scope}");
    tx.query_typed(
        "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))",
        &[(&lock_key, Type::TEXT)],
    )
    .await
    .map_err(|e| format!("acquire advisory lock: {e}"))?;

    let filter = [(&scope as &(dyn ToSql + Sync), Type::TEXT)];
    let head = tx
        .query_typed_opt(&sql.head, if sql.scoped() { &filter } else { &[] })
        .await
        .map_err(|e| format!("read audit head: {e}"))?
        .as_ref()
        .map(|row| shared::head(&SqlRow::Postgres(row)))
        .transpose()
        .map_err(|e| format!("read audit head: {e}"))?;

    let (entry, values) = sql.next_entry(scope, head, payload, created_at_micros)?;
    tx.query_typed(&sql.insert, &typed(&values))
        .await
        .map_err(|e| format!("insert audit entry: {e}"))?;
    Ok(entry)
}

/// Read all entries for a scope ordered by `seq ASC`.
pub async fn read_entries(
    client: &Client,
    table: &str,
    scope_column: Option<&str>,
    scope_id_input: Option<&str>,
) -> Result<Vec<ChainEntry>, String> {
    let scope = shared::scope_id(scope_id_input);
    let sql = Statements::for_table(table, scope_column, true);
    let filter = [(&scope as &(dyn ToSql + Sync), Type::TEXT)];
    client
        .query_typed(&sql.entries, if sql.scoped() { &filter } else { &[] })
        .await
        .map_err(|e| format!("read audit entries: {e}"))?
        .iter()
        .map(|row| {
            sql.entry(&SqlRow::Postgres(row)).map_err(|e| match e {
                AuditError::Serialization(message) => message,
                other => other.to_string(),
            })
        })
        .collect()
}

/// Verify a scope's chain in Postgres.
pub async fn verify_audit_chain(
    client: &Client,
    table: &str,
    scope_column: Option<&str>,
    scope_id: Option<&str>,
) -> Result<ChainVerificationResult, AuditError> {
    let entries = read_entries(client, table, scope_column, scope_id)
        .await
        .map_err(AuditError::Serialization)?;
    shared::verify(shared::scope_id(scope_id), &entries)
}

/// Export a scope's verified chain with an optionally signed head checkpoint.
pub async fn export_audit_chain(
    client: &Client,
    table: &str,
    scope_column: Option<&str>,
    scope_id: Option<&str>,
    signer: Option<&AuditSigner>,
) -> Result<ChainExportBundle, AuditError> {
    let entries = read_entries(client, table, scope_column, scope_id)
        .await
        .map_err(AuditError::Serialization)?;
    shared::export(table, shared::scope_id(scope_id), entries, signer)
}

/// Persist a signed decision receipt on a Postgres client.
pub async fn persist_decision_receipt(
    client: &Client,
    table: &str,
    mut body: DecisionReceiptBody,
    signer: Option<&AuditSigner>,
) -> Result<DecisionReceipt, String> {
    // This API supplies missing defaults before signing. SQLite takes the
    // caller's exact receipt body, including any empty fields.
    if body.id.is_empty() {
        body.id = uuid::Uuid::new_v4().to_string();
    }
    if body.scope_id.is_empty() {
        body.scope_id = GLOBAL_SCOPE_ID.to_owned();
    }
    if body.created_at_micros == 0 {
        body.created_at_micros = now_micros();
    }
    let sql = Statements::for_table(table, None, true);
    let (receipt, values) = shared::receipt(body, signer)?;
    client
        .query_typed(&sql.receipt, &typed(&values))
        .await
        .map_err(|e| format!("insert decision receipt: {e}"))?;
    Ok(receipt)
}
