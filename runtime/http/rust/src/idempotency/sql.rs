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

fn quote(identifier: &str) -> String {
    format!("\"{}\"", identifier.replace('"', "\"\""))
}

/// `query`'s `?` placeholders as Postgres numbers them.
fn numbered(query: &str) -> String {
    let mut out = String::with_capacity(query.len() + 8);
    let mut n = 0;
    for c in query.chars() {
        if c == '?' {
            n += 1;
            out.push('$');
            out.push_str(&n.to_string());
        } else {
            out.push(c);
        }
    }
    out
}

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

/// The tenant whose keys a store's statements name (#1122): the task's,
/// for a tenant's table, and none for a global one.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
fn tenant_of(sql: &Statements, operation: &str) -> Result<Option<String>, crate::BoxError> {
    if !sql.tenant {
        return Ok(None);
    }
    match crate::tenancy::current_tenant() {
        Some(tc) => Ok(Some(tc.tenant_id().to_owned())),
        None => Err(format!(
            "idempotency: {operation}: no tenant context: the idempotency keys are a tenant's"
        )
        .into()),
    }
}

#[cfg(feature = "postgres")]
mod postgres {
    use async_trait::async_trait;
    use tokio_postgres::types::ToSql;
    use tokio_postgres::Row;

    use super::super::{number, Attempt, Begin, Decision, Found, Peek, Store, Table};
    use super::{tenant_of, Statements};
    use crate::postgres::Pool;
    use crate::BoxError;

    /// Whose rows a tenant's table's statements read and write, which the
    /// transaction they run in sets for row-level security (#1122).
    enum Scope<'a> {
        Tenant(&'a str),
        Bypass,
    }

    /// A statement's connection: the pool's client, or, for a tenant's
    /// table, a transaction on it that sets the tenant, or the sweep's
    /// bypass, as the ORM sets them.
    enum Conn<'a> {
        Client(&'a deadpool_postgres::Object),
        Scoped(deadpool_postgres::Transaction<'a>),
    }

    impl<'a> Conn<'a> {
        async fn open(
            client: &'a mut deadpool_postgres::Object,
            scope: Option<Scope<'_>>,
        ) -> Result<Conn<'a>, tokio_postgres::Error> {
            let Some(scope) = scope else {
                return Ok(Conn::Client(client));
            };
            let tx = client.transaction().await?;
            match scope {
                Scope::Tenant(tenant) => {
                    tx.execute("SELECT set_config('app.tenant_id', $1, true)", &[&tenant])
                        .await?;
                }
                Scope::Bypass => {
                    tx.execute("SELECT set_config('app.tenant_bypass', 'on', true)", &[])
                        .await?;
                }
            }
            Ok(Conn::Scoped(tx))
        }

        async fn execute(
            &self,
            sql: &str,
            params: &[&(dyn ToSql + Sync)],
        ) -> Result<u64, tokio_postgres::Error> {
            match self {
                Conn::Client(client) => client.execute(sql, params).await,
                Conn::Scoped(tx) => tx.execute(sql, params).await,
            }
        }

        async fn query_opt(
            &self,
            sql: &str,
            params: &[&(dyn ToSql + Sync)],
        ) -> Result<Option<Row>, tokio_postgres::Error> {
            match self {
                Conn::Client(client) => client.query_opt(sql, params).await,
                Conn::Scoped(tx) => tx.query_opt(sql, params).await,
            }
        }

        async fn done(self) -> Result<(), tokio_postgres::Error> {
            match self {
                Conn::Client(_) => Ok(()),
                Conn::Scoped(tx) => tx.commit().await,
            }
        }
    }

    /// `params`, and the tenant after them for a tenant's table.
    fn with_tenant<'p>(
        params: &[&'p (dyn ToSql + Sync)],
        tenant: Option<&'p String>,
    ) -> Vec<&'p (dyn ToSql + Sync)> {
        let mut out = params.to_vec();
        if let Some(tenant) = tenant {
            out.push(tenant);
        }
        out
    }

    /// How often `begin` starts over when another request changes the row
    /// under it.
    const BEGIN_ATTEMPTS: usize = 5;

    /// The store of idempotency keys on Postgres, over the pool of the
    /// API's database (`Deps.db`), in the table `names` names.
    #[derive(Clone)]
    pub struct PostgresStore {
        pool: Pool,
        sql: Statements,
    }

    impl PostgresStore {
        pub fn new(pool: Pool, names: &Table) -> Self {
            Self {
                pool,
                sql: Statements::new(names, true),
            }
        }
    }

    impl std::fmt::Debug for PostgresStore {
        fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
            f.debug_struct("PostgresStore").finish_non_exhaustive()
        }
    }

    fn failed(operation: &str, err: impl std::fmt::Display) -> BoxError {
        format!("idempotency: {operation}: {err}").into()
    }

    #[async_trait]
    impl Store for PostgresStore {
        async fn begin(&self, a: &Attempt) -> Result<Begin, BoxError> {
            let tenant = tenant_of(&self.sql, "begin")?;
            let mut client = self.pool.get().await.map_err(|err| failed("begin", err))?;
            let conn = Conn::open(&mut client, tenant.as_deref().map(Scope::Tenant))
                .await
                .map_err(|err| failed("begin", err))?;
            let begun = self.begin_on(&conn, a, tenant.as_ref()).await?;
            conn.done().await.map_err(|err| failed("begin", err))?;
            Ok(begun)
        }

        async fn peek(&self, a: &Attempt) -> Result<Peek, BoxError> {
            let tenant = tenant_of(&self.sql, "peek")?;
            let mut client = self.pool.get().await.map_err(|err| failed("peek", err))?;
            let conn = Conn::open(&mut client, tenant.as_deref().map(Scope::Tenant))
                .await
                .map_err(|err| failed("peek", err))?;
            let row = conn
                .query_opt(
                    self.sql.select.as_str(),
                    &with_tenant(&[&a.lookup], tenant.as_ref()),
                )
                .await
                .map_err(|err| failed("peek", err))?;
            conn.done().await.map_err(|err| failed("peek", err))?;
            let Some(row) = row else {
                return Ok(Peek::None);
            };
            let (hash, state): (String, String) = (row.get(0), row.get(1));
            let found = Found {
                request_hash: &hash,
                state: &state,
                status: row.get(2),
                body: row.get(3),
                started_at: row.get(4),
                expires_at: row.get(5),
            };
            Ok(found.peek(a))
        }

        async fn finish(
            &self,
            lookup: &str,
            started_at: i64,
            status: u16,
            body: &str,
        ) -> Result<(), BoxError> {
            let tenant = tenant_of(&self.sql, "finish")?;
            let mut client = self.pool.get().await.map_err(|err| failed("finish", err))?;
            let conn = Conn::open(&mut client, tenant.as_deref().map(Scope::Tenant))
                .await
                .map_err(|err| failed("finish", err))?;
            let (status, started_at) = (f64::from(status), number(started_at));
            conn.execute(
                self.sql.finish.as_str(),
                &with_tenant(&[&status, &body, &lookup, &started_at], tenant.as_ref()),
            )
            .await
            .map_err(|err| failed("finish", err))?;
            conn.done().await.map_err(|err| failed("finish", err))
        }

        async fn abandon(&self, lookup: &str, started_at: i64) -> Result<(), BoxError> {
            let tenant = tenant_of(&self.sql, "abandon")?;
            let mut client = self
                .pool
                .get()
                .await
                .map_err(|err| failed("abandon", err))?;
            let conn = Conn::open(&mut client, tenant.as_deref().map(Scope::Tenant))
                .await
                .map_err(|err| failed("abandon", err))?;
            let started_at = number(started_at);
            conn.execute(
                self.sql.abandon.as_str(),
                &with_tenant(&[&lookup, &started_at], tenant.as_ref()),
            )
            .await
            .map_err(|err| failed("abandon", err))?;
            conn.done().await.map_err(|err| failed("abandon", err))
        }

        async fn sweep(&self, now: i64, limit: usize) -> Result<u64, BoxError> {
            let mut client = self.pool.get().await.map_err(|err| failed("sweep", err))?;
            // Every tenant's expired rows, under the bypass.
            let conn = Conn::open(&mut client, self.sql.tenant.then_some(Scope::Bypass))
                .await
                .map_err(|err| failed("sweep", err))?;
            let limit = i64::try_from(limit).unwrap_or(i64::MAX);
            let swept = conn
                .execute(self.sql.sweep.as_str(), &[&number(now), &limit])
                .await
                .map_err(|err| failed("sweep", err))?;
            conn.done().await.map_err(|err| failed("sweep", err))?;
            Ok(swept)
        }
    }

    impl PostgresStore {
        /// `begin`, on `conn`, for the attempt `a` at `tenant`.
        async fn begin_on(
            &self,
            conn: &Conn<'_>,
            a: &Attempt,
            tenant: Option<&String>,
        ) -> Result<Begin, BoxError> {
            let (now, expires_at) = (number(a.now), number(a.expires_at));
            for _ in 0..BEGIN_ATTEMPTS {
                let inserted = conn
                    .execute(
                        self.sql.insert.as_str(),
                        &with_tenant(
                            &[
                                &a.lookup,
                                &a.operation,
                                &a.principal,
                                &a.key,
                                &a.request_hash,
                                &now,
                                &expires_at,
                            ],
                            tenant,
                        ),
                    )
                    .await
                    .map_err(|err| failed("begin", err))?;
                if inserted == 1 {
                    return Ok(Begin::Started);
                }
                let Some(row) = conn
                    .query_opt(self.sql.select.as_str(), &with_tenant(&[&a.lookup], tenant))
                    .await
                    .map_err(|err| failed("begin", err))?
                else {
                    // Swept or abandoned since the insert found it: insert
                    // again.
                    continue;
                };
                let (hash, state): (String, String) = (row.get(0), row.get(1));
                let started_at: f64 = row.get(4);
                let found = Found {
                    request_hash: &hash,
                    state: &state,
                    status: row.get(2),
                    body: row.get(3),
                    started_at,
                    expires_at: row.get(5),
                };
                if let Decision::Answer(begin) = found.decide(a) {
                    return Ok(begin);
                }
                let taken = conn
                    .execute(
                        self.sql.take_over.as_str(),
                        &with_tenant(
                            &[
                                &a.request_hash,
                                &now,
                                &expires_at,
                                &a.lookup,
                                &started_at,
                                &state,
                            ],
                            tenant,
                        ),
                    )
                    .await
                    .map_err(|err| failed("begin", err))?;
                if taken == 1 {
                    return Ok(Begin::Started);
                }
            }
            // Every try lost its row to another request: one of them runs.
            Ok(Begin::Running { started_at: a.now })
        }
    }
}

#[cfg(feature = "postgres")]
pub use postgres::PostgresStore;

#[cfg(feature = "sqlite")]
mod sqlite {
    use std::sync::Arc;

    use async_trait::async_trait;
    use rusqlite::OptionalExtension as _;

    use super::super::{number, Attempt, Begin, Decision, Found, Peek, Store, Table};
    use super::{tenant_of, Statements};
    use crate::orm::sqlite::Database;
    use rusqlite::ToSql;

    /// `params`, and the tenant after them for a tenant's table (#1122).
    fn with_tenant<'p>(params: &[&'p dyn ToSql], tenant: Option<&'p String>) -> Vec<&'p dyn ToSql> {
        let mut out = params.to_vec();
        if let Some(tenant) = tenant {
            out.push(tenant);
        }
        out
    }
    use crate::BoxError;

    /// The store of idempotency keys on the API's SQLite file (`Deps.db`,
    /// D116), in the table `names` names. Each call is one write
    /// transaction on the file's writing connection, so `begin` reads and
    /// writes its row in one step.
    #[derive(Clone)]
    pub struct SqliteStore {
        db: Arc<Database>,
        sql: Arc<Statements>,
    }

    impl SqliteStore {
        pub fn new(db: Arc<Database>, names: &Table) -> Self {
            Self {
                db,
                sql: Arc::new(Statements::new(names, false)),
            }
        }
    }

    impl std::fmt::Debug for SqliteStore {
        fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
            f.debug_struct("SqliteStore").finish_non_exhaustive()
        }
    }

    /// The error a store's statement fails with.
    #[derive(Debug)]
    struct Failed(String);

    impl std::fmt::Display for Failed {
        fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
            f.write_str(&self.0)
        }
    }

    impl std::error::Error for Failed {}

    impl From<crate::orm::Error> for Failed {
        fn from(err: crate::orm::Error) -> Self {
            Self(err.to_string())
        }
    }

    impl From<rusqlite::Error> for Failed {
        fn from(err: rusqlite::Error) -> Self {
            Self(err.to_string())
        }
    }

    impl SqliteStore {
        async fn read<T: Send + 'static>(
            &self,
            operation: &'static str,
            work: impl FnOnce(&rusqlite::Connection, &Statements) -> Result<T, Failed> + Send + 'static,
        ) -> Result<T, BoxError> {
            let sql = Arc::clone(&self.sql);
            self.db
                .read_async(move |connection| work(connection, &sql))
                .await
                .map_err(|err| format!("idempotency: {operation}: {err}").into())
        }

        async fn write<T: Send + 'static>(
            &self,
            operation: &'static str,
            work: impl FnOnce(&rusqlite::Connection, &Statements) -> Result<T, Failed> + Send + 'static,
        ) -> Result<T, BoxError> {
            let sql = Arc::clone(&self.sql);
            self.db
                .write_async(move |connection| work(connection, &sql))
                .await
                .map_err(|err| format!("idempotency: {operation}: {err}").into())
        }
    }

    #[async_trait]
    impl Store for SqliteStore {
        async fn begin(&self, attempt: &Attempt) -> Result<Begin, BoxError> {
            let a = attempt.clone();
            let tenant = tenant_of(&self.sql, "begin")?;
            self.write("begin", move |connection, sql| {
                let tenant = tenant.as_ref();
                let (now, expires_at) = (number(a.now), number(a.expires_at));
                let inserted = connection.execute(
                    &sql.insert,
                    &*with_tenant(
                        &[
                            &a.lookup,
                            &a.operation,
                            &a.principal,
                            &a.key,
                            &a.request_hash,
                            &now,
                            &expires_at,
                        ],
                        tenant,
                    ),
                )?;
                if inserted == 1 {
                    return Ok(Begin::Started);
                }
                let row = connection
                    .query_row(&sql.select, &*with_tenant(&[&a.lookup], tenant), |row| {
                        Ok((
                            row.get::<_, String>(0)?,
                            row.get::<_, String>(1)?,
                            row.get::<_, Option<f64>>(2)?,
                            row.get::<_, Option<String>>(3)?,
                            row.get::<_, f64>(4)?,
                            row.get::<_, f64>(5)?,
                        ))
                    })
                    .optional()?;
                // The insert and the read are one transaction: the row is
                // there.
                let Some((hash, state, status, body, started_at, expires)) = row else {
                    return Err(Failed("the row its insert found is gone".into()));
                };
                let found = Found {
                    request_hash: &hash,
                    state: &state,
                    status,
                    body,
                    started_at,
                    expires_at: expires,
                };
                if let Decision::Answer(begin) = found.decide(&a) {
                    return Ok(begin);
                }
                connection.execute(
                    &sql.take_over,
                    &*with_tenant(
                        &[
                            &a.request_hash,
                            &now,
                            &expires_at,
                            &a.lookup,
                            &started_at,
                            &state,
                        ],
                        tenant,
                    ),
                )?;
                Ok(Begin::Started)
            })
            .await
        }

        async fn peek(&self, attempt: &Attempt) -> Result<Peek, BoxError> {
            let a = attempt.clone();
            let tenant = tenant_of(&self.sql, "peek")?;
            self.read("peek", move |connection, sql| {
                let row = connection
                    .query_row(
                        &sql.select,
                        &*with_tenant(&[&a.lookup], tenant.as_ref()),
                        |row| {
                            Ok((
                                row.get::<_, String>(0)?,
                                row.get::<_, String>(1)?,
                                row.get::<_, Option<f64>>(2)?,
                                row.get::<_, Option<String>>(3)?,
                                row.get::<_, f64>(4)?,
                                row.get::<_, f64>(5)?,
                            ))
                        },
                    )
                    .optional()?;
                let Some((hash, state, status, body, started_at, expires)) = row else {
                    return Ok(Peek::None);
                };
                let found = Found {
                    request_hash: &hash,
                    state: &state,
                    status,
                    body,
                    started_at,
                    expires_at: expires,
                };
                Ok(found.peek(&a))
            })
            .await
        }

        async fn finish(
            &self,
            lookup: &str,
            started_at: i64,
            status: u16,
            body: &str,
        ) -> Result<(), BoxError> {
            let (lookup, body) = (lookup.to_string(), body.to_string());
            let tenant = tenant_of(&self.sql, "finish")?;
            self.write("finish", move |connection, sql| {
                let (status, started_at) = (f64::from(status), number(started_at));
                connection.execute(
                    &sql.finish,
                    &*with_tenant(&[&status, &body, &lookup, &started_at], tenant.as_ref()),
                )?;
                Ok(())
            })
            .await
        }

        async fn abandon(&self, lookup: &str, started_at: i64) -> Result<(), BoxError> {
            let lookup = lookup.to_string();
            let tenant = tenant_of(&self.sql, "abandon")?;
            self.write("abandon", move |connection, sql| {
                let started_at = number(started_at);
                connection.execute(
                    &sql.abandon,
                    &*with_tenant(&[&lookup, &started_at], tenant.as_ref()),
                )?;
                Ok(())
            })
            .await
        }

        async fn sweep(&self, now: i64, limit: usize) -> Result<u64, BoxError> {
            let limit = i64::try_from(limit).unwrap_or(i64::MAX);
            self.write("sweep", move |connection, sql| {
                let swept =
                    connection.execute(&sql.sweep, rusqlite::params![number(now), limit])?;
                Ok(swept as u64)
            })
            .await
        }
    }
}

#[cfg(feature = "sqlite")]
pub use sqlite::SqliteStore;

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
