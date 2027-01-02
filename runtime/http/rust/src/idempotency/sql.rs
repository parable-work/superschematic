//! The stores of idempotency keys over the API's database (D140): the
//! statements the Go runtime's `SQLStore` writes, on Postgres through the
//! `postgres` feature's pool and on a SQLite file through the `sqlite`
//! feature's. Times and the status are numbers, as the SQL generator
//! writes the reserved table's columns: `DOUBLE PRECISION` on Postgres and
//! `REAL` on SQLite.

#![cfg_attr(not(any(feature = "postgres", feature = "sqlite")), allow(dead_code))]

use super::Table;

/// The statements of a store, with `?` placeholders, or Postgres's `$n`.
#[derive(Clone, Debug)]
pub(super) struct Statements {
    /// Inserts the running row of an attempt, unless its lookup is held:
    /// lookup, operation, principal, key, request hash, started at,
    /// expires at.
    pub(super) insert: String,
    /// The row of a lookup: its request hash, state, status, body, started
    /// at and expires at.
    pub(super) select: String,
    /// Takes the row over for an attempt, unless another request changed
    /// it since it was read: request hash, started at, expires at, then the
    /// lookup, started at and state it was read with.
    pub(super) take_over: String,
    /// Stores an attempt's answer: status, body, lookup, started at.
    pub(super) finish: String,
    /// Deletes an attempt's running row: lookup, started at.
    pub(super) abandon: String,
    /// Deletes up to a limit of the rows expired at a time: the time, the
    /// limit.
    pub(super) sweep: String,
    /// Whether the table is a tenant's (#1122): each statement but the
    /// sweep then takes the tenant as its last value.
    pub(super) tenant: bool,
}

use crate::sql_text::{postgres_placeholders as numbered, quote_identifier as quote};

impl Statements {
    pub(super) fn new(names: &Table, postgres: bool) -> Self {
        let t = quote(names.table);
        let c = &names.columns;
        let [lookup, operation, principal, key, hash, state, status, body, started, expires] = [
            c.lookup,
            c.operation,
            c.principal,
            c.key,
            c.request_hash,
            c.state,
            c.status,
            c.body,
            c.started_at,
            c.expires_at,
        ]
        .map(quote);
        let bind = |query: String| if postgres { numbered(&query) } else { query };
        // A tenant's keys (#1122): the tenant column leads the conflict
        // target and the sweep's row key, and its value, the statement's
        // last, closes the insert's values and every WHERE. On Postgres the
        // column is a uuid, which the tenant's text is cast to.
        let tenant = names.tenant.map(quote);
        let value = if postgres {
            "CAST(CAST(? AS text) AS uuid)"
        } else {
            "?"
        };
        let (column, values, target, and, row) = match &tenant {
            Some(tenant) => (
                format!(", {tenant}"),
                format!(", {value}"),
                format!("{tenant}, {lookup}"),
                format!(" AND {tenant} = {value}"),
                (
                    format!("({tenant}, {lookup})"),
                    format!("{tenant}, {lookup}"),
                ),
            ),
            None => (
                String::new(),
                String::new(),
                lookup.clone(),
                String::new(),
                (lookup.clone(), lookup.clone()),
            ),
        };
        let (named, selected) = row;
        Self {
            insert: bind(format!(
                "INSERT INTO {t} ({lookup}, {operation}, {principal}, {key}, {hash}, {state}, {started}, {expires}{column}) \
                 VALUES (?, ?, ?, ?, ?, 'running', ?, ?{values}) ON CONFLICT ({target}) DO NOTHING"
            )),
            select: bind(format!(
                "SELECT {hash}, {state}, {status}, {body}, {started}, {expires} FROM {t} WHERE {lookup} = ?{and}"
            )),
            take_over: bind(format!(
                "UPDATE {t} SET {hash} = ?, {state} = 'running', {status} = NULL, {body} = NULL, {started} = ?, {expires} = ? \
                 WHERE {lookup} = ? AND {started} = ? AND {state} = ?{and}"
            )),
            finish: bind(format!(
                "UPDATE {t} SET {state} = 'done', {status} = ?, {body} = ? WHERE {lookup} = ? AND {started} = ? AND {state} = 'running'{and}"
            )),
            abandon: bind(format!(
                "DELETE FROM {t} WHERE {lookup} = ? AND {started} = ? AND {state} = 'running'{and}"
            )),
            sweep: bind(format!(
                "DELETE FROM {t} WHERE {named} IN (SELECT {selected} FROM {t} WHERE {expires} <= ? ORDER BY {expires} LIMIT ?)"
            )),
            tenant: tenant.is_some(),
        }
    }
}

#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod database;

#[cfg(feature = "postgres")]
pub use database::PostgresStore;
#[cfg(feature = "sqlite")]
pub use database::SqliteStore;

#[cfg(test)]
mod tests {
    use super::super::{Columns, Table};
    use super::Statements;

    const NAMES: Table = Table {
        table: "idempotency_key",
        columns: Columns {
            lookup: "lookup",
            operation: "operation",
            principal: "principal",
            key: "key",
            request_hash: "request_hash",
            state: "state",
            status: "status",
            body: "body",
            started_at: "started_at",
            expires_at: "expires_at",
        },
        tenant: None,
    };

    #[test]
    fn a_tenants_table_names_the_tenant_in_the_insert_its_conflict_target_and_every_where() {
        let names = Table {
            tenant: Some("tenant_id"),
            ..NAMES
        };
        let sqlite = Statements::new(&names, false);
        let postgres = Statements::new(&names, true);
        assert!(sqlite.tenant && postgres.tenant && !Statements::new(&NAMES, true).tenant);
        assert!(sqlite.insert.contains(r#""expires_at", "tenant_id") VALUES (?, ?, ?, ?, ?, 'running', ?, ?, ?) ON CONFLICT ("tenant_id", "lookup") DO NOTHING"#));
        assert!(postgres.insert.ends_with(
            r#"VALUES ($1, $2, $3, $4, $5, 'running', $6, $7, CAST(CAST($8 AS text) AS uuid)) ON CONFLICT ("tenant_id", "lookup") DO NOTHING"#
        ));
        assert!(sqlite
            .select
            .ends_with(r#"WHERE "lookup" = ? AND "tenant_id" = ?"#));
        assert!(postgres
            .take_over
            .ends_with(r#""state" = $6 AND "tenant_id" = CAST(CAST($7 AS text) AS uuid)"#));
        assert!(postgres
            .finish
            .ends_with(r#"'running' AND "tenant_id" = CAST(CAST($5 AS text) AS uuid)"#));
        assert_eq!(
            sqlite.abandon,
            r#"DELETE FROM "idempotency_key" WHERE "lookup" = ? AND "started_at" = ? AND "state" = 'running' AND "tenant_id" = ?"#
        );
        assert_eq!(
            postgres.sweep,
            r#"DELETE FROM "idempotency_key" WHERE ("tenant_id", "lookup") IN (SELECT "tenant_id", "lookup" FROM "idempotency_key" WHERE "expires_at" <= $1 ORDER BY "expires_at" LIMIT $2)"#
        );
    }

    #[test]
    fn postgres_numbers_its_placeholders_and_sqlite_takes_question_marks() {
        let sqlite = Statements::new(&NAMES, false);
        let postgres = Statements::new(&NAMES, true);
        assert_eq!(
            sqlite.abandon,
            r#"DELETE FROM "idempotency_key" WHERE "lookup" = ? AND "started_at" = ? AND "state" = 'running'"#
        );
        assert_eq!(
            postgres.abandon,
            r#"DELETE FROM "idempotency_key" WHERE "lookup" = $1 AND "started_at" = $2 AND "state" = 'running'"#
        );
        assert!(postgres
            .take_over
            .ends_with(r#""started_at" = $5 AND "state" = $6"#));
        assert!(postgres.sweep.ends_with(r#"LIMIT $2)"#));
    }
}
