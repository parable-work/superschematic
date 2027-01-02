//! A statement over one borrowed driver. The runner supplies column
//! metadata and traces its own plans. Features, calendar and search can
//! also run statements spanning tables on that same connection.

use std::future::Future;

use serde_json::Value;

use super::plan::Statement;
use super::{Bound, Column, Dialect, Error, Session, Table, Values};

#[derive(Clone, Copy)]
pub(super) struct Input<'a> {
    pub sql: &'a str,
    pub args: &'a [Bound],
    pub table: Option<&'a Table>,
    /// References and attachments have a narrower result contract than
    /// arbitrary SQL: reading an untyped blob there is a definition error.
    #[cfg(feature = "sqlite")]
    pub feature: bool,
}

impl<'a> Input<'a> {
    pub fn raw(sql: &'a str, args: &'a [Bound]) -> Self {
        Self {
            sql,
            args,
            table: None,
            #[cfg(feature = "sqlite")]
            feature: false,
        }
    }

    pub fn feature(sql: &'a str, args: &'a [Bound]) -> Self {
        Self {
            #[cfg(feature = "sqlite")]
            feature: true,
            ..Self::raw(sql, args)
        }
    }

    pub fn planned(table: &'a Table, statement: &'a Statement) -> Self {
        Self {
            table: Some(table),
            ..Self::raw(&statement.sql, &statement.args)
        }
    }

    pub fn failure(&self, sql: &str, failed: impl FnOnce(&str) -> Error) -> Error {
        match self.table {
            Some(table) => failed(&format!("{}: {sql}", table.name)).on(table),
            None => failed(sql),
        }
    }

    pub fn invalid(&self, dialect: Dialect, reason: String) -> Error {
        let message = match self.table {
            Some(table) => format!("{}: {reason}", table.name),
            None if dialect == Dialect::Sqlite => format!("{}: {reason}", self.sql),
            None => reason,
        };
        Error::Invalid(message)
    }

    pub fn conversion(&self, dialect: Dialect, column: &Column, reason: String) -> Error {
        let message = match self.table {
            None => format!("{}: {reason}", self.sql),
            Some(table) if !column.name.is_empty() => {
                format!("{}.{}: {reason}", table.name, column.name)
            }
            Some(table) if dialect == Dialect::Postgres => format!("{}: {reason}", table.name),
            Some(_) => reason,
        };
        Error::Definition(message)
    }
}

/// Select only the cells the caller requested. Typed rows go straight
/// into their member maps without an intermediate untyped result set.
pub(super) trait Projection {
    type Output;
    const FIRST_ONLY: bool = false;
    fn read(
        &self,
        width: usize,
        cell: impl Fn(usize, &Column) -> Result<Value, Error>,
    ) -> Result<Self::Output, Error>;
}

pub(super) struct All;

impl Projection for All {
    type Output = Vec<Value>;

    fn read(
        &self,
        width: usize,
        cell: impl Fn(usize, &Column) -> Result<Value, Error>,
    ) -> Result<Self::Output, Error> {
        let column = Column::default();
        (0..width).map(|i| cell(i, &column)).collect()
    }
}

pub(super) struct Members<'a>(pub &'a Table, pub usize);

impl Projection for Members<'_> {
    type Output = (Values, Vec<Value>);

    fn read(
        &self,
        _: usize,
        cell: impl Fn(usize, &Column) -> Result<Value, Error>,
    ) -> Result<Self::Output, Error> {
        let mut members = Values::new();
        for (i, column) in self.0.columns.iter().enumerate() {
            members.insert(column.name.clone(), cell(i, column)?);
        }
        let mut extras = Vec::with_capacity(self.1);
        for i in self.0.columns.len()..self.0.columns.len() + self.1 {
            extras.push(cell(i, &Column::default())?);
        }
        Ok((members, extras))
    }
}

pub(super) struct Columns<'a>(pub &'a [&'a Column]);

impl Projection for Columns<'_> {
    type Output = Vec<Value>;

    fn read(
        &self,
        _: usize,
        cell: impl Fn(usize, &Column) -> Result<Value, Error>,
    ) -> Result<Self::Output, Error> {
        self.0
            .iter()
            .enumerate()
            .map(|(i, column)| cell(i, column))
            .collect()
    }
}

pub(super) struct Scalar<'a>(pub &'a Table, pub &'a str);

impl Projection for Scalar<'_> {
    type Output = i64;
    const FIRST_ONLY: bool = true;

    fn read(
        &self,
        _: usize,
        cell: impl Fn(usize, &Column) -> Result<Value, Error>,
    ) -> Result<i64, Error> {
        match cell(0, &Column::default())? {
            Value::Bool(held) => Ok(i64::from(held)),
            Value::Number(number) => number.as_i64().ok_or_else(|| {
                Error::Definition(format!("{}: {number} is no integer", self.0.name))
            }),
            other => Err(Error::Definition(format!(
                "{}: the statement read {other}, no integer: {}",
                self.0.name, self.1
            ))),
        }
    }
}

pub(super) trait SqlHost {
    fn dialect(&self) -> Dialect;
    fn session(&self) -> &Session<'_>;
    fn ensure_tenant_local(&self, scoped: bool) -> impl Future<Output = Result<(), Error>>;
    fn query<P: Projection>(
        &self,
        input: Input<'_>,
        projection: P,
    ) -> impl Future<Output = Result<Vec<P::Output>, Error>>;
    fn execute_sql(&self, input: Input<'_>) -> impl Future<Output = Result<u64, Error>>;

    async fn raw(&self, sql: &str, args: &[Bound]) -> Result<Vec<Vec<Value>>, Error> {
        self.query(Input::raw(sql, args), All).await
    }
}

/// The same projections implement the statement portion of both clients.
/// Core commands stay with their drivers and their bindings.
macro_rules! statements {
    () => {
        async fn rows(
            &self,
            table: &Table,
            statement: &Statement,
            extra: usize,
        ) -> Result<Vec<(Values, Vec<Value>)>, Error> {
            self.query(
                Input::planned(table, statement),
                sql_host::Members(table, extra),
            )
            .await
        }

        async fn cells(
            &self,
            table: &Table,
            statement: &Statement,
            columns: &[&Column],
        ) -> Result<Vec<Vec<Value>>, Error> {
            self.query(Input::planned(table, statement), sql_host::Columns(columns))
                .await
        }

        async fn execute(&self, table: &Table, statement: &Statement) -> Result<u64, Error> {
            self.execute_sql(Input::planned(table, statement)).await
        }

        async fn scalar(&self, table: &Table, statement: &Statement) -> Result<Option<i64>, Error> {
            Ok(self
                .query(
                    Input::planned(table, statement),
                    sql_host::Scalar(table, &statement.sql),
                )
                .await?
                .pop())
        }
    };
}

pub(super) use statements;

#[cfg(test)]
mod tests {
    use super::*;
    use crate::orm::Marks;
    use crate::uuid62::uuid_to_base62;
    use serde_json::json;

    #[cfg(feature = "sqlite")]
    #[test]
    fn sqlite_feature_literals_and_typed_bounds_share_the_connection() {
        use crate::orm::run::finish;
        use crate::orm::sqlite::{execute_rows, query_rows, SqliteClient};

        let mut connection = rusqlite::Connection::open_in_memory().unwrap();
        connection
            .execute_batch("CREATE TABLE test (id TEXT, at TEXT, bytes BLOB)")
            .unwrap();
        let id = uuid::Uuid::new_v4();
        let wire = uuid_to_base62(id);
        let at = "2026-09-11T11:34:55.678912+02:00";
        let typed = [
            Bound {
                value: json!(&wire),
                marks: Marks {
                    uuid: true,
                    ..Marks::TEXT
                },
            },
            Bound {
                value: json!(at),
                marks: Marks::TIMESTAMP,
            },
            Bound {
                value: json!("AQI="),
                marks: Marks {
                    binary: true,
                    ..Marks::TEXT
                },
            },
        ];
        {
            let tx = connection.transaction().unwrap();
            let session = Session::default();
            let db = SqliteClient::new(&tx, &session, None);
            let literal = [
                Bound {
                    value: json!(&wire),
                    marks: Marks::TEXT,
                },
                Bound {
                    value: json!(at),
                    marks: Marks::TEXT,
                },
            ];
            let result = finish(db.query(Input::feature("SELECT ?1, ?2", &literal), All)).unwrap();
            assert_eq!(result, vec![vec![json!(&wire), json!(at)]]);

            execute_rows(&tx, "INSERT INTO test VALUES(?1, ?2, ?3)", &typed).unwrap();
            let sql = "SELECT id, at, bytes FROM test";
            let result = query_rows(&tx, sql, &[]).unwrap();
            assert_eq!(
                result,
                vec![vec![
                    json!(id.to_string()),
                    json!("2026-09-11T09:34:55.678Z"),
                    json!([1, 2])
                ]]
            );
            let uuid = Column {
                uuid: true,
                ..Column::default()
            };
            let bytes = Column {
                binary: true,
                ..Column::default()
            };
            let projected = finish(db.query(
                Input::raw("SELECT id, bytes FROM test", &[]),
                Columns(&[&uuid, &bytes]),
            ))
            .unwrap();
            assert_eq!(projected, vec![vec![json!(wire), json!("AQI=")]]);
            let err = finish(db.query(Input::feature(sql, &[]), All)).unwrap_err();
            assert!(
                matches!(err, Error::Definition(ref msg) if msg.contains("blob")),
                "{err}"
            );
            // Dropping the caller's transaction must undo all the writes.
        }
        assert!(query_rows(&connection, "SELECT id FROM test", &[])
            .unwrap()
            .is_empty());
    }

    #[cfg(feature = "postgres")]
    #[tokio::test]
    async fn postgres_retries_failed_tenant_setup_and_shares_a_success() {
        use std::sync::atomic::{AtomicUsize, Ordering};

        use crate::orm::postgres::PostgresClient;
        use crate::tenancy::TenantContext;

        let Some(url) = std::env::var("SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL")
            .ok()
            .filter(|s| !s.is_empty())
        else {
            return;
        };
        let pool = crate::postgres::connect(&crate::stackconfig::Database::Url(url)).unwrap();
        let mut connection = pool.get().await.unwrap();
        let tx = connection.transaction().await.unwrap();
        let tenant_id = uuid::Uuid::new_v4().to_string();
        let trace_count = AtomicUsize::new(0);
        let trace = |sql: &str| {
            if sql.contains("set_config") {
                trace_count.fetch_add(1, Ordering::Relaxed);
            }
        };
        let session = Session {
            tenant: Some(TenantContext::for_test(&tenant_id, None)),
            trace: Some(&trace),
            ..Session::default()
        };
        let host = PostgresClient::new(&tx, &session, None);
        host.ensure_tenant_local(false).await.unwrap();
        assert_eq!(trace_count.load(Ordering::Relaxed), 0);
        tx.batch_execute("SAVEPOINT setup").await.unwrap();
        assert!(tx.batch_execute("SELECT 1 / 0").await.is_err());
        assert!(host.ensure_tenant_local(true).await.is_err());
        tx.batch_execute("ROLLBACK TO SAVEPOINT setup")
            .await
            .unwrap();
        let (first, second) = tokio::join!(
            host.ensure_tenant_local(true),
            host.ensure_tenant_local(true)
        );
        first.unwrap();
        second.unwrap();
        assert_eq!(trace_count.load(Ordering::Relaxed), 2);
        let id = uuid_to_base62(uuid::Uuid::new_v4());
        let args = [Bound {
            value: json!(&id),
            marks: Marks::TEXT,
        }];
        let rows = host
            .raw("SELECT current_setting('app.tenant_id'), $1::uuid", &args)
            .await
            .unwrap();
        assert_eq!(rows, vec![vec![json!(tenant_id), json!(id)]]);
        let err = host.raw("SELECT $1::uuid", &[]).await.unwrap_err();
        assert!(matches!(err, Error::Definition(_)));
    }
}
