//! Prepared statements live exactly as long as the connection (or
//! shorter-lived borrow) that prepared them. A reconnect starts empty.

use std::collections::VecDeque;

use tokio_postgres::{Error, GenericClient, Statement};

const CAPACITY: usize = 64;
// Do not retain an exceptionally large bulk statement after it runs.
const MAX_SQL_BYTES: usize = 64 * 1024;

/// A small least-recently-used set of prepared statements on one client.
/// There is no way to change the connection under a cached statement.
pub struct Cached<C> {
    client: C,
    statements: VecDeque<(String, Statement)>,
}

impl<C> Cached<C> {
    pub fn new(client: C) -> Self {
        Self {
            client,
            statements: VecDeque::new(),
        }
    }

    fn get(&mut self, sql: &str) -> Option<Statement> {
        let index = self.statements.iter().position(|(key, _)| key == sql)?;
        let entry = self.statements.remove(index)?;
        let statement = entry.1.clone();
        self.statements.push_front(entry);
        Some(statement)
    }

    fn remember(&mut self, sql: &str, statement: &Statement) {
        if sql.len() > MAX_SQL_BYTES {
            return;
        }
        if self.statements.len() == CAPACITY {
            self.statements.pop_back();
        }
        self.statements
            .push_front((sql.to_owned(), statement.clone()));
    }
}

impl<C: GenericClient + Sync> Cached<&C> {
    /// The adapter borrows a transaction for just one unit. Prepare only
    /// its repeated writes, using a single typed exchange for the others.
    pub async fn prepare(&mut self, sql: &str) -> Result<Statement, Error> {
        if let Some(statement) = self.get(sql) {
            return Ok(statement);
        }
        let statement = self.client.prepare(sql).await?;
        self.remember(sql, &statement);
        Ok(statement)
    }
}

#[cfg(feature = "sync")]
impl Cached<postgres::Client> {
    /// Drop statements and driver type metadata before a schema change.
    pub fn invalidate(&mut self) {
        self.statements.clear();
        self.client.clear_type_cache();
    }

    /// Hand the operator the client for arbitrary SQL, including DDL.
    pub fn client_mut(&mut self) -> &mut postgres::Client {
        self.invalidate();
        &mut self.client
    }

    pub fn is_closed(&self) -> bool {
        self.client.is_closed()
    }

    /// Run transaction control without discarding the session's plans.
    /// An arbitrary batch may contain DDL, even if it ultimately fails.
    pub fn batch_execute(&mut self, sql: &str) -> Result<(), Error> {
        if !sql.split(';').all(|statement| {
            matches!(
                statement.split_ascii_whitespace().next(),
                None | Some("BEGIN" | "COMMIT" | "ROLLBACK" | "RELEASE" | "SAVEPOINT")
            ) || statement.trim_start().starts_with("SELECT pg_advisory_")
        }) {
            self.invalidate();
        }
        self.client.batch_execute(sql)
    }

    fn prepared(&mut self, sql: &str) -> Result<Statement, Error> {
        // Cache ordinary engine reads and writes only. DDL and other
        // session changes can also arrive through execute, outside a batch.
        if !matches!(
            sql.split_ascii_whitespace().next(),
            Some("SELECT" | "INSERT" | "UPDATE" | "DELETE" | "WITH" | "VALUES")
        ) {
            self.invalidate();
            return self.client.prepare(sql);
        }
        if let Some(statement) = self.get(sql) {
            return Ok(statement);
        }
        let statement = self.client.prepare(sql)?;
        self.remember(sql, &statement);
        Ok(statement)
    }

    /// Execute only if every column supports the requested decoder.
    /// Otherwise return None before sending Bind or Execute, so the caller
    /// can safely ask Postgres to convert the results instead.
    pub fn query_if(
        &mut self,
        sql: &str,
        args: &[&(dyn postgres::types::ToSql + Sync)],
        accept: impl Fn(&postgres::Column) -> bool,
    ) -> Result<Option<Vec<postgres::Row>>, Error> {
        let statement = self.prepared(sql)?;
        if !statement.columns().iter().all(accept) {
            return Ok(None);
        }
        self.rows(&statement, args).map(Some)
    }

    pub fn query(
        &mut self,
        sql: &str,
        args: &[&(dyn postgres::types::ToSql + Sync)],
    ) -> Result<Vec<postgres::Row>, Error> {
        let statement = self.prepared(sql)?;
        self.rows(&statement, args)
    }

    fn rows(
        &mut self,
        statement: &Statement,
        args: &[&(dyn postgres::types::ToSql + Sync)],
    ) -> Result<Vec<postgres::Row>, Error> {
        self.client
            .query(statement, args)
            .inspect_err(|_| self.invalidate())
    }

    pub fn execute(
        &mut self,
        sql: &str,
        args: &[&(dyn postgres::types::ToSql + Sync)],
    ) -> Result<u64, Error> {
        let statement = self.prepared(sql)?;
        self.client
            .execute(&statement, args)
            .inspect_err(|_| self.invalidate())
    }
}

#[cfg(all(test, feature = "sync", feature = "tls"))]
mod tests {
    use super::*;
    use crate::tls_for;
    use postgres::{types::Type, Client};

    fn database() -> Option<String> {
        std::env::var("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
            .ok()
            .filter(|url| !url.is_empty())
    }

    fn session(url: &str) -> Cached<Client> {
        let (url, tls) = tls_for(url).unwrap();
        Cached::new(Client::connect(&url, tls).unwrap())
    }

    fn usage(session: &mut Cached<Client>, sql: &str) -> Option<i64> {
        session.client.query_typed_opt(
            "SELECT generic_plans + custom_plans FROM pg_prepared_statements WHERE statement = $1",
            &[(&sql, Type::TEXT)]
        ).unwrap().map(|row| row.get(0))
    }

    #[test]
    fn reads_and_writes_reuse_local_plans_across_transactions_until_ddl() {
        let Some(url) = database() else {
            return;
        };
        let mut a = session(&url);
        let mut b = session(&url);
        let read = "SELECT * FROM cached WHERE id = $1";
        let insert = "INSERT INTO cached VALUES ($1)";
        for db in [&mut a, &mut b] {
            db.batch_execute("CREATE TEMP TABLE cached(id INT PRIMARY KEY)")
                .unwrap();
        }
        for id in [1, 2] {
            a.batch_execute("BEGIN").unwrap();
            assert_eq!(a.execute(insert, &[&id]).unwrap(), 1);
            assert_eq!(a.query(read, &[&id]).unwrap()[0].get::<_, i32>(0), id);
            a.batch_execute("COMMIT").unwrap();
        }
        assert_eq!(usage(&mut a, read), Some(2));
        assert_eq!(usage(&mut a, insert), Some(2));
        assert!(b.query(read, &[&1]).unwrap().is_empty());
        assert_eq!(usage(&mut b, read), Some(1));
        a.batch_execute("ALTER TABLE cached ADD COLUMN value TEXT DEFAULT 'new'")
            .unwrap();
        assert_eq!(usage(&mut a, read), None);
        let rows = a.query(read, &[&1]).unwrap();
        assert_eq!(rows[0].get::<_, &str>("value"), "new");
        a.client_mut()
            .batch_execute("ALTER TABLE cached DROP COLUMN value")
            .unwrap();
        assert_eq!(a.query(read, &[&2]).unwrap()[0].len(), 1);
        a.execute("ALTER TABLE cached ADD COLUMN flag BOOL DEFAULT true", &[])
            .unwrap();
        assert_eq!(a.query(read, &[&2]).unwrap()[0].len(), 2);
        assert_eq!(usage(&mut b, read), Some(1));
    }

    #[test]
    fn recently_used_queries_survive_eviction_and_errors_are_never_replayed() {
        let Some(url) = database() else {
            return;
        };
        let mut db = session(&url);
        for n in 0..CAPACITY {
            db.query(&format!("SELECT {n}"), &[]).unwrap();
        }
        db.query("SELECT 0", &[]).unwrap();
        db.query("SELECT -1", &[]).unwrap();
        assert_eq!(db.statements.len(), CAPACITY);
        assert_eq!(usage(&mut db, "SELECT 0"), Some(2));
        assert_eq!(usage(&mut db, "SELECT 1"), None);
        let long = format!("SELECT 1 /*{}*/", "x".repeat(MAX_SQL_BYTES));
        db.query(&long, &[]).unwrap();
        assert_eq!(usage(&mut db, &long), None);
        // Sequence increments persist despite rollback. The failed query
        // must execute exactly once, with no automatic retry.
        db.batch_execute("CREATE TEMP SEQUENCE called").unwrap();
        let fail = "SELECT nextval('called') / $1::bigint";
        assert!(db.query(fail, &[&0i64]).is_err());
        assert_eq!(usage(&mut db, fail), None);
        assert_eq!(db.query(fail, &[&1i64]).unwrap()[0].get::<_, i64>(0), 2);
    }
}
