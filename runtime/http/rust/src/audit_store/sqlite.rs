use super::sql::Statements;
use super::*;
use crate::orm::store::{sqlite_execute, sqlite_query, SqlRow, SqlValue};
use rusqlite::{params_from_iter, Connection, TransactionBehavior};

/// Append one hash-chained entry on SQLite inside a `BEGIN IMMEDIATE` transaction.
pub fn append_audit_chain(
    conn: &mut Connection,
    table: &str,
    scope_column: Option<&str>,
    scope_id_input: Option<&str>,
    payload: &Value,
    created_at_micros: Option<i64>,
) -> Result<AppendAuditResult, String> {
    let scope = shared::scope_id(scope_id_input);
    let sql = Statements::for_table(table, scope_column, false);
    let tx = conn
        .transaction_with_behavior(TransactionBehavior::Immediate)
        .map_err(|e| format!("sqlite begin immediate: {e}"))?;
    let filter = scope_column.map(|_| SqlValue::Text(Some(scope.to_owned())));
    let head = sqlite_query(&tx, &sql.head, filter.as_slice(), shared::head)
        .map_err(|e| format!("read sqlite audit head: {e}"))?
        .pop();
    let (entry, values) = sql.next_entry(scope, head, payload, created_at_micros)?;
    sqlite_execute(&tx, &sql.insert, &values)
        .map_err(|e| format!("insert sqlite audit entry: {e}"))?;
    tx.commit()
        .map_err(|e| format!("commit sqlite audit entry: {e}"))?;
    Ok(entry)
}

/// Read all audit chain entries for a scope in sequence order from SQLite.
pub fn read_audit_chain_entries(
    conn: &Connection,
    table: &str,
    scope_column: Option<&str>,
    scope_id: Option<&str>,
) -> Result<Vec<ChainEntry>, AuditError> {
    let sql = Statements::for_table(table, scope_column, false);
    let serialization = |e: rusqlite::Error| AuditError::Serialization(e.to_string());
    let mut stmt = conn.prepare_cached(&sql.entries).map_err(serialization)?;
    let mut rows = stmt
        .query(params_from_iter(
            scope_column.map(|_| shared::scope_id(scope_id)),
        ))
        .map_err(serialization)?;
    let mut entries = Vec::new();
    while let Some(row) = rows.next().map_err(serialization)? {
        entries.push(sql.entry(&SqlRow::Sqlite(row))?);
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
    let entries = read_audit_chain_entries(conn, table, scope_column, scope_id)?;
    shared::verify(shared::scope_id(scope_id), &entries)
}

/// Verify and export a scope's audit chain from SQLite as a signed JSON bundle.
pub fn export_audit_chain(
    conn: &Connection,
    table: &str,
    scope_column: Option<&str>,
    scope_id: Option<&str>,
    signer: Option<&AuditSigner>,
) -> Result<ChainExportBundle, AuditError> {
    let entries = read_audit_chain_entries(conn, table, scope_column, scope_id)?;
    shared::export(table, shared::scope_id(scope_id), entries, signer)
}

/// Compute the canonical digest, optionally sign, and persist a decision receipt in SQLite.
pub fn persist_decision_receipt(
    conn: &Connection,
    table: &str,
    body: DecisionReceiptBody,
    signer: Option<&AuditSigner>,
) -> Result<DecisionReceipt, String> {
    let sql = Statements::for_table(table, None, false);
    let (receipt, values) = shared::receipt(body, signer)?;
    sqlite_execute(conn, &sql.receipt, &values)
        .map_err(|e| format!("insert sqlite decision receipt: {e}"))?;
    Ok(receipt)
}
