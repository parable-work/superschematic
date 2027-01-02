//! One claim protocol for both databases. Only opening the connection,
//! reserving the writer, and dealing with a lost race differ.

use std::sync::Arc;

use async_trait::async_trait;

use super::{Statements, Table};
use crate::idempotency::{number, Attempt, Begin, Decision, Found, Peek, Store};
use crate::orm::store::{SqlRow, SqlValue, StoreClient, StoreTx};
use crate::orm::Error;
use crate::tenancy::{current_tenant, TenantContext};
use crate::BoxError;

#[derive(Clone)]
pub struct SqlStore<D> {
    database: D,
    sql: Arc<Statements>,
}

#[async_trait]
trait Source: Send + Sync {
    const NAME: &'static str;

    async fn client(&self) -> Result<StoreClient, BoxError>;
}

impl<D: Source> std::fmt::Debug for SqlStore<D> {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct(D::NAME).finish_non_exhaustive()
    }
}

#[cfg(feature = "postgres")]
use crate::postgres::Pool;

/// The store of idempotency keys over the API's Postgres pool (`Deps.db`).
#[cfg(feature = "postgres")]
pub type PostgresStore = SqlStore<Pool>;

#[cfg(feature = "postgres")]
impl PostgresStore {
    pub fn new(pool: Pool, names: &Table) -> Self {
        Self {
            database: pool,
            sql: Arc::new(Statements::new(names, true)),
        }
    }
}

#[cfg(feature = "postgres")]
#[async_trait]
impl Source for Pool {
    const NAME: &'static str = "PostgresStore";

    async fn client(&self) -> Result<StoreClient, BoxError> {
        Ok(StoreClient::Postgres(self.get().await?))
    }
}

#[cfg(feature = "sqlite")]
use crate::orm::sqlite::Database;

/// The store of idempotency keys on the API's SQLite file (`Deps.db`, D116).
#[cfg(feature = "sqlite")]
pub type SqliteStore = SqlStore<Arc<Database>>;

#[cfg(feature = "sqlite")]
impl SqliteStore {
    pub fn new(db: Arc<Database>, names: &Table) -> Self {
        Self {
            database: db,
            sql: Arc::new(Statements::new(names, false)),
        }
    }
}

#[cfg(feature = "sqlite")]
#[async_trait]
impl Source for Arc<Database> {
    const NAME: &'static str = "SqliteStore";

    async fn client(&self) -> Result<StoreClient, BoxError> {
        Ok(StoreClient::Sqlite(Arc::clone(self)))
    }
}

enum Mode {
    Claim,
    Single,
    Sweep,
}

enum Connection<'a> {
    Direct(&'a StoreClient),
    Transaction(StoreTx<'a>),
}

struct Session<'a> {
    conn: Connection<'a>,
    tenant: Option<TenantContext>,
    sqlite: bool,
}

impl Statements {
    async fn run<T>(
        &self,
        source: &impl Source,
        operation: &str,
        mode: Mode,
        work: impl AsyncFnOnce(&Session<'_>) -> Result<T, BoxError>,
    ) -> Result<T, BoxError> {
        let failed =
            |err: BoxError| -> BoxError { format!("idempotency: {operation}: {err}").into() };
        let tenant = if self.tenant && !matches!(mode, Mode::Sweep) {
            Some(current_tenant().ok_or_else(|| {
                failed("no tenant context: the idempotency keys are a tenant's".into())
            })?)
        } else {
            None
        };
        let mut client = source.client().await.map_err(failed)?;
        let sqlite = client.db().is_sqlite();
        // SQLite claims hold one BEGIN IMMEDIATE across insert/read/takeover.
        // A peek stays on a reader. Postgres needs a transaction only to
        // install the tenant (or the sweep's bypass) for row-level security.
        let conn = if sqlite && matches!(mode, Mode::Claim) || !sqlite && self.tenant {
            let tx = client.transaction().await.map_err(|e| failed(e.into()))?;
            if let Some(tc) = &tenant {
                tx.apply_tenant(tc).await.map_err(|e| failed(e.into()))?;
            } else if self.tenant && matches!(mode, Mode::Sweep) {
                tx.apply_system_bypass()
                    .await
                    .map_err(|e| failed(e.into()))?;
            }
            Connection::Transaction(tx)
        } else {
            Connection::Direct(&client)
        };
        let session = Session {
            conn,
            tenant,
            sqlite,
        };
        let result = work(&session).await.map_err(failed)?;
        if let Connection::Transaction(tx) = session.conn {
            tx.commit().await.map_err(|e| failed(e.into()))?;
        }
        Ok(result)
    }
}

struct Stored {
    hash: String,
    state: String,
    status: Option<f64>,
    body: Option<String>,
    started_at: f64,
    expires_at: f64,
}

impl Stored {
    fn read(row: &SqlRow<'_>) -> Result<Self, Error> {
        Ok(Self {
            hash: row.get(0)?,
            state: row.get(1)?,
            status: row.get(2)?,
            body: row.get(3)?,
            started_at: row.get(4)?,
            expires_at: row.get(5)?,
        })
    }

    fn found(&mut self) -> Found<'_> {
        Found {
            request_hash: &self.hash,
            state: &self.state,
            status: self.status,
            body: self.body.take(),
            started_at: self.started_at,
            expires_at: self.expires_at,
        }
    }
}

fn text(value: &str) -> SqlValue {
    SqlValue::Text(Some(value.to_owned()))
}

fn time(value: i64) -> SqlValue {
    SqlValue::Float(Some(number(value)))
}

impl Session<'_> {
    fn bind(&self, mut args: Vec<SqlValue>) -> Vec<SqlValue> {
        if let Some(tc) = &self.tenant {
            args.push(text(tc.tenant_id()));
        }
        args
    }

    async fn execute(&self, sql: &str, args: Vec<SqlValue>) -> Result<u64, Error> {
        let args = self.bind(args);
        match &self.conn {
            Connection::Direct(client) => client.db().execute(sql, &args).await,
            Connection::Transaction(tx) => tx.execute(sql, &args).await,
        }
    }

    async fn lookup(&self, sql: &Statements, key: &str) -> Result<Option<Stored>, Error> {
        let args = self.bind(vec![text(key)]);
        let mut rows = match &self.conn {
            Connection::Direct(client) => {
                client.db().query(&sql.select, &args, Stored::read).await?
            }
            Connection::Transaction(tx) => tx.query(&sql.select, &args, Stored::read).await?,
        };
        if rows.len() > 1 {
            return Err(Error::TooManyRows("idempotency key lookup".into()));
        }
        Ok(rows.pop())
    }

    async fn claim(&self, sql: &Statements, a: &Attempt) -> Result<Begin, BoxError> {
        // On Postgres, retry if a sweep or another request wins the race
        // between the conflicting insert, the read and the conditional update.
        for _ in 0..5 {
            let inserted = self
                .execute(
                    &sql.insert,
                    vec![
                        text(&a.lookup),
                        text(&a.operation),
                        text(&a.principal),
                        text(&a.key),
                        text(&a.request_hash),
                        time(a.now),
                        time(a.expires_at),
                    ],
                )
                .await?;
            if inserted == 1 {
                return Ok(Begin::Started);
            }
            let Some(mut row) = self.lookup(sql, &a.lookup).await? else {
                if self.sqlite {
                    return Err("the row its insert found is gone".into());
                }
                continue;
            };
            if let Decision::Answer(begin) = row.found().decide(a) {
                return Ok(begin);
            }
            let taken = self
                .execute(
                    &sql.take_over,
                    vec![
                        text(&a.request_hash),
                        time(a.now),
                        time(a.expires_at),
                        text(&a.lookup),
                        SqlValue::Float(Some(row.started_at)),
                        SqlValue::Text(Some(row.state)),
                    ],
                )
                .await?;
            if taken == 1 {
                return Ok(Begin::Started);
            }
        }
        Ok(Begin::Running { started_at: a.now })
    }
}

#[async_trait]
impl<D: Source> Store for SqlStore<D> {
    async fn begin(&self, a: &Attempt) -> Result<Begin, BoxError> {
        self.sql
            .run(&self.database, "begin", Mode::Claim, async |session| {
                session.claim(&self.sql, a).await
            })
            .await
    }

    async fn peek(&self, a: &Attempt) -> Result<Peek, BoxError> {
        self.sql
            .run(&self.database, "peek", Mode::Single, async |session| {
                let Some(mut row) = session.lookup(&self.sql, &a.lookup).await? else {
                    return Ok(Peek::None);
                };
                Ok(row.found().peek(a))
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
        self.sql
            .run(&self.database, "finish", Mode::Single, async |session| {
                session
                    .execute(
                        &self.sql.finish,
                        vec![
                            SqlValue::Float(Some(f64::from(status))),
                            text(body),
                            text(lookup),
                            time(started_at),
                        ],
                    )
                    .await?;
                Ok(())
            })
            .await
    }

    async fn abandon(&self, lookup: &str, started_at: i64) -> Result<(), BoxError> {
        self.sql
            .run(&self.database, "abandon", Mode::Single, async |session| {
                session
                    .execute(&self.sql.abandon, vec![text(lookup), time(started_at)])
                    .await?;
                Ok(())
            })
            .await
    }

    async fn sweep(&self, now: i64, limit: usize) -> Result<u64, BoxError> {
        let limit = i64::try_from(limit).unwrap_or(i64::MAX);
        self.sql
            .run(&self.database, "sweep", Mode::Sweep, async |session| {
                Ok(session
                    .execute(&self.sql.sweep, vec![time(now), SqlValue::Int(Some(limit))])
                    .await?)
            })
            .await
    }
}
