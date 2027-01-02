//! Database handles, parameter binding and transaction scope shared by
//! the durable MCP task, event and webhook stores.

#[cfg(feature = "sqlite")]
use std::sync::Arc;

use super::tasks::rfc3339_ms;
use crate::orm::store::{Db, PoolTransaction, SqlRow, SqlValue, StoreClient, StoreTx};
use crate::orm::Error;
use crate::sql_text::postgres_placeholders;

#[derive(Clone)]
pub(super) enum Database {
    #[cfg(feature = "postgres")]
    Postgres(crate::postgres::Pool),
    #[cfg(feature = "sqlite")]
    Sqlite(Arc<crate::orm::sqlite::Database>),
}

impl Database {
    pub(super) fn postgres(&self) -> bool {
        match self {
            #[cfg(feature = "postgres")]
            Self::Postgres(_) => true,
            #[cfg(feature = "sqlite")]
            Self::Sqlite(_) => false,
        }
    }

    pub(super) fn dialect(&self) -> Dialect {
        Dialect {
            postgres: self.postgres(),
        }
    }

    #[cfg_attr(not(feature = "postgres"), allow(clippy::unused_async))]
    pub(super) async fn client(&self) -> Result<StoreClient, Error> {
        match self {
            #[cfg(feature = "postgres")]
            Self::Postgres(pool) => pool
                .get()
                .await
                .map(StoreClient::Postgres)
                .map_err(|err| Error::Database(format!("the database is unreachable: {err}"))),
            #[cfg(feature = "sqlite")]
            Self::Sqlite(file) => Ok(StoreClient::Sqlite(Arc::clone(file))),
        }
    }

    /// A single read needs its own explicit transaction only when setting
    /// Postgres row-level security. It never takes the SQLite write lock.
    pub(super) async fn query<T, F>(
        &self,
        sql: &str,
        params: &[SqlValue],
        tenant: Option<&str>,
        map: F,
    ) -> Result<Vec<T>, Error>
    where
        T: Send + 'static,
        F: FnMut(&SqlRow<'_>) -> Result<T, Error> + Send + 'static,
    {
        let mut client = self.client().await?;
        if !self.postgres() || tenant.is_none() {
            return client.db().query(sql, params, map).await;
        }
        let tx = transaction(&mut client, tenant).await?;
        let rows = tx.query(sql, params, map).await?;
        tx.commit().await?;
        Ok(rows)
    }
}

/// Start a write, including SQLite's IMMEDIATE lock, or a savepoint if
/// this task already holds the file.
pub(super) async fn transaction<'a>(
    client: &'a mut StoreClient,
    tenant: Option<&str>,
) -> Result<StoreTx<'a>, Error> {
    let tx = client.transaction().await?;
    set_tenant(tx.db(), tenant).await?;
    Ok(tx)
}

/// Set the transaction-local Postgres tenant. A scoped statement on
/// either driver also binds the tenant in its predicate.
pub(super) async fn set_tenant(
    db: Db<'_, PoolTransaction<'_>>,
    tenant: Option<&str>,
) -> Result<(), Error> {
    if let Some(tenant) = tenant.filter(|_| !db.is_sqlite()) {
        db.execute(
            "SELECT set_config('app.tenant_id', $1, true)",
            &[text(tenant)],
        )
        .await?;
    }
    Ok(())
}

/// The tenant the task runs as, by its id (#923).
pub(super) fn current_tenant_id() -> Option<String> {
    crate::tenancy::current_tenant().map(|tc| tc.tenant_id().to_owned())
}

/// The Unix milliseconds of an RFC 3339 time as SQLite holds one and a
/// [`StoreTx`](crate::orm::store::StoreTx) reads one, 0 for text that is
/// none.
pub(super) fn time_of(text: &str) -> u64 {
    crate::civil::parse_rfc3339(text)
        .and_then(|t| t.duration_since(std::time::UNIX_EPOCH).ok())
        .map_or(0, |d| u64::try_from(d.as_millis()).unwrap_or(u64::MAX))
}

/// Optional single-row reads must not silently accept a duplicate.
pub(super) fn optional<T>(mut rows: Vec<T>) -> Result<Option<T>, Error> {
    if rows.len() > 1 {
        return Err(Error::Database("expected at most one row".into()));
    }
    Ok(rows.pop())
}

pub(super) fn one<T>(rows: Vec<T>) -> Result<T, Error> {
    optional(rows)?.ok_or_else(|| Error::Database("expected one row".into()))
}

pub(super) fn text(value: impl Into<String>) -> SqlValue {
    SqlValue::Text(Some(value.into()))
}

pub(super) fn int(value: i64) -> SqlValue {
    SqlValue::Int(Some(value))
}

/// Appends a tenant parameter after a statement's other predicates,
/// before any trailing LIMIT.
pub(super) fn scoped(mut params: Vec<SqlValue>, tenant: Option<&str>) -> Vec<SqlValue> {
    if let Some(tenant) = tenant {
        params.push(text(tenant));
    }
    params
}

/// How a dialect reads and writes the columns whose types differ: UUIDs,
/// JSON and times, which Postgres holds as `UUID`, `JSONB` and
/// `TIMESTAMPTZ` and SQLite as text, a time as RFC 3339 in milliseconds.
#[derive(Clone, Copy)]
pub(super) struct Dialect {
    pub(super) postgres: bool,
}

impl Dialect {
    pub(super) fn read_uuid(&self, column: &str) -> String {
        if self.postgres {
            format!("{column}::text")
        } else {
            column.to_owned()
        }
    }
    pub(super) fn write_uuid(&self) -> &'static str {
        if self.postgres {
            "?::text::uuid"
        } else {
            "?"
        }
    }
    pub(super) fn read_json(&self, column: &str) -> String {
        if self.postgres {
            format!("{column}::text")
        } else {
            column.to_owned()
        }
    }
    pub(super) fn write_json(&self) -> &'static str {
        if self.postgres {
            "?::text::jsonb"
        } else {
            "?"
        }
    }
    pub(super) fn read_time(&self, column: &str) -> String {
        if self.postgres {
            format!("(EXTRACT(EPOCH FROM {column}) * 1000)::int8")
        } else {
            column.to_owned()
        }
    }
    pub(super) fn write_time(&self) -> &'static str {
        if self.postgres {
            "to_timestamp(?::float8 / 1000.0)"
        } else {
            "?"
        }
    }
    pub(super) fn bind(&self, query: String) -> String {
        if self.postgres {
            postgres_placeholders(&query)
        } else {
            query
        }
    }

    /// PG converts a float millisecond parameter to TIMESTAMPTZ. A
    /// SQLite timestamp is already formatted when bound to its column.
    #[allow(clippy::cast_precision_loss)]
    pub(super) fn time(self, ms: u64) -> SqlValue {
        if self.postgres {
            SqlValue::Float(Some(ms as f64))
        } else {
            text(rfc3339_ms(ms))
        }
    }

    pub(super) fn millis(self, row: &SqlRow<'_>, index: usize) -> Result<u64, Error> {
        if self.postgres {
            Ok(u64::try_from(row.get::<i64>(index)?).unwrap_or(0))
        } else {
            Ok(time_of(&row.get::<String>(index)?))
        }
    }

    #[cfg(feature = "http-client")]
    pub(super) fn optional_millis(
        self,
        row: &SqlRow<'_>,
        index: usize,
    ) -> Result<Option<u64>, Error> {
        if self.postgres {
            Ok(row
                .get::<Option<i64>>(index)?
                .map(|v| u64::try_from(v).unwrap_or(0)))
        } else {
            Ok(row.get::<Option<String>>(index)?.as_deref().map(time_of))
        }
    }
}
