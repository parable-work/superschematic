//! The adapter through its public functions on a real database of each
//! dialect, rusqlite and Postgres (a transaction per command, committed
//! when it applies and rolled back when it is refused), on tables written
//! by hand as sqlgen writes one that composes Workflow on `status`: the
//! owned columns `status` and `status_entered_at` beside the own `title`,
//! and `@optimistic`'s `_version` with its trigger. The cases of the HTTP
//! runtime's `src/rules-store.test.ts`; the Postgres ones are skipped,
//! saying so, without `SUPERSCHEMATIC_RULES_TEST_DATABASE_URL`. What needs a
//! row moved between a command's read and its apply is the crate's own
//! tests', over a store that moves it.

#![cfg(any(feature = "sqlite", feature = "postgres"))]

mod common;

use serde_json::{json, Map, Value};
use superschematic_rules::Code;
use superschematic_rules_adapter::{
    Caller, ChangeRun, Claim, Column, CreateOptions, Deadline, DeadlineRun, Error, EventRun,
    ExecuteOptions, Host, Layout, Owned, Permissions, QueuedEvent, Refusal, Row, SubRow,
    TableChange,
};

use common::{iso, p, Param};

/// A database of a dialect, holding the tables of `common::store_ddl`.
enum Db {
    #[cfg(feature = "sqlite")]
    Sqlite(rusqlite::Connection),
    #[cfg(feature = "postgres")]
    Postgres(tokio_postgres::Client),
}

/// A message of a change queue as the trigger wrote it (D103): its id, the
/// row's key, the write, its time, its images' JSON text, and its state.
#[derive(Debug)]
struct Written {
    id: String,
    row_key: String,
    write: String,
    at: i64,
    before: Option<String>,
    after: Option<String>,
    state: String,
}

impl Written {
    /// The message as a worker hands it to the adapter: its images the
    /// JSON Postgres's `jsonb` holds, or SQLite's text as it is.
    fn change(&self, postgres: bool) -> TableChange {
        let image = |text: &Option<String>| match text {
            None => Value::Null,
            Some(text) if postgres => serde_json::from_str(text).expect("an image of JSON"),
            Some(text) => Value::String(text.clone()),
        };
        TableChange {
            key: self.row_key.clone(),
            write: self.write.clone(),
            at: self.at,
            before: image(&self.before),
            after: image(&self.after),
        }
    }
}

/// A message of a queue as a release leaves it: its state, its attempts,
/// whether a claim's token is on it, and how many seconds from the
/// database's now it falls due.
#[derive(Debug)]
struct Queued {
    state: String,
    attempts: i64,
    token: bool,
    due_in: f64,
}

/// A row of Order's shape as the database holds it, its timestamp as ISO
/// text.
#[derive(Debug, PartialEq)]
struct Stored {
    title: String,
    status: Option<String>,
    entered_at: Option<String>,
    version: i64,
}

/// Runs a call of the adapter's in a transaction of its own on a
/// connection, committing it when the call returns Ok and rolling it back
/// otherwise; the call is the dialect's function applied to the host and
/// the transaction.
macro_rules! in_transaction {
    ($db:expr, |$host_tx:ident| $sqlite:expr, $postgres:expr) => {
        match $db {
            #[cfg(feature = "sqlite")]
            Db::Sqlite(conn) => {
                let $host_tx = conn.transaction().expect("a transaction");
                let outcome = $sqlite;
                if outcome.is_ok() {
                    $host_tx.commit().expect("the transaction commits");
                }
                outcome
            }
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => {
                let $host_tx = client.transaction().await.expect("a transaction");
                let outcome = $postgres;
                if outcome.is_ok() {
                    $host_tx.commit().await.expect("the transaction commits");
                } else {
                    $host_tx
                        .rollback()
                        .await
                        .expect("the transaction rolls back");
                }
                outcome
            }
        }
    };
}

impl Db {
    fn postgres(&self) -> bool {
        match self {
            #[cfg(feature = "sqlite")]
            Db::Sqlite(_) => false,
            #[cfg(feature = "postgres")]
            Db::Postgres(_) => true,
        }
    }

    async fn exec(&mut self, text: &str, values: &[Param]) -> u64 {
        match self {
            #[cfg(feature = "sqlite")]
            Db::Sqlite(conn) => {
                conn.execute(
                    text,
                    rusqlite::params_from_iter(common::sqlite_params(values)),
                )
                .unwrap_or_else(|error| panic!("{text}: {error}")) as u64
            }
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => {
                let texts = common::pg::texts(values);
                client
                    .execute(text, &common::pg::refs(&texts))
                    .await
                    .unwrap_or_else(|error| panic!("{text}: {error}"))
            }
        }
    }

    /// The ids a table holds, in order.
    async fn ids(&mut self, table: &str) -> Vec<String> {
        let text = format!("SELECT id FROM \"{table}\" ORDER BY id");
        match self {
            #[cfg(feature = "sqlite")]
            Db::Sqlite(conn) => {
                let mut statement = conn.prepare(&text).expect("the read prepares");
                let ids = statement
                    .query_map([], |row| row.get(0))
                    .expect("the read runs");
                ids.collect::<Result<_, _>>().expect("the ids read")
            }
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => client
                .query(&text, &[])
                .await
                .expect("the read runs")
                .iter()
                .map(|row| row.get(0))
                .collect(),
        }
    }

    /// The row as the table holds it.
    async fn stored(&mut self, table: &str, id: &str) -> Option<Stored> {
        match self {
            #[cfg(feature = "sqlite")]
            Db::Sqlite(conn) => {
                let text = format!("SELECT title, status, status_entered_at, _version FROM \"{table}\" WHERE id = ?1");
                let mut statement = conn.prepare(&text).expect("the read prepares");
                let mut rows = statement.query([id]).expect("the read runs");
                let row = rows.next().expect("a row reads")?;
                Some(Stored {
                    title: row.get(0).expect("title"),
                    status: row.get(1).expect("status"),
                    entered_at: row.get(2).expect("status_entered_at"),
                    version: row.get(3).expect("_version"),
                })
            }
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => {
                let text = format!(
                    "SELECT title, status, to_char(status_entered_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.MS\"Z\"'), _version FROM \"{table}\" WHERE id = $1"
                );
                let row = client
                    .query_opt(&text, &[&id])
                    .await
                    .expect("the read runs")?;
                Some(Stored {
                    title: row.get(0),
                    status: row.get(1),
                    entered_at: row.get(2),
                    version: row.get(3),
                })
            }
        }
    }

    async fn create(
        &mut self,
        host: &Host<'_>,
        type_name: &str,
        own: Value,
        id: Option<&str>,
    ) -> Result<String, Error> {
        let options = CreateOptions {
            id: id.map(str::to_owned),
            ..CreateOptions::default()
        };
        self.create_with(host, type_name, own, &options).await
    }

    /// A create as alice with what it takes beside its own fields.
    async fn create_with(
        &mut self,
        host: &Host<'_>,
        type_name: &str,
        own: Value,
        options: &CreateOptions,
    ) -> Result<String, Error> {
        let own = object(own);
        in_transaction!(
            self,
            |tx| superschematic_rules_adapter::sqlite::run_create(
                host,
                &tx,
                type_name,
                own,
                alice(),
                options
            ),
            superschematic_rules_adapter::postgres::run_create(
                host,
                &tx,
                type_name,
                own,
                alice(),
                options
            )
            .await
        )
    }

    /// Runs an operation of a use on a row as a caller.
    #[allow(clippy::too_many_arguments)]
    async fn operate(
        &mut self,
        host: &Host<'_>,
        type_name: &str,
        key: &str,
        use_id: &str,
        operation: &str,
        params: Value,
        caller: Caller,
    ) -> Result<Value, Error> {
        in_transaction!(
            self,
            |tx| superschematic_rules_adapter::sqlite::run_operation(
                host, &tx, type_name, key, use_id, operation, params, caller
            ),
            superschematic_rules_adapter::postgres::run_operation(
                host, &tx, type_name, key, use_id, operation, params, caller
            )
            .await
        )
    }

    /// Runs an operation of a use on a row as a caller with what the
    /// options give it beside, its preconditions among them (D104).
    #[allow(clippy::too_many_arguments)]
    async fn operate_with(
        &mut self,
        host: &Host<'_>,
        type_name: &str,
        key: &str,
        use_id: &str,
        operation: &str,
        params: Value,
        caller: Caller,
        options: &ExecuteOptions,
    ) -> Result<Value, Error> {
        in_transaction!(
            self,
            |tx| superschematic_rules_adapter::sqlite::run_operation_with(
                host, &tx, type_name, key, use_id, operation, params, caller, options
            ),
            superschematic_rules_adapter::postgres::run_operation_with(
                host, &tx, type_name, key, use_id, operation, params, caller, options
            )
            .await
        )
    }

    /// Runs an operation of a use on the table as a whole as a caller
    /// (D104), a command without a row, with what the options give it
    /// beside.
    #[allow(clippy::too_many_arguments)]
    async fn operate_table(
        &mut self,
        host: &Host<'_>,
        type_name: &str,
        use_id: &str,
        operation: &str,
        params: Value,
        caller: Caller,
        options: &ExecuteOptions,
    ) -> Result<Value, Error> {
        in_transaction!(
            self,
            |tx| superschematic_rules_adapter::sqlite::run_table_operation(
                host, &tx, type_name, use_id, operation, params, caller, options
            ),
            superschematic_rules_adapter::postgres::run_table_operation(
                host, &tx, type_name, use_id, operation, params, caller, options
            )
            .await
        )
    }

    /// An update of a row's own fields as a caller with what the options
    /// give it beside.
    async fn update_with(
        &mut self,
        host: &Host<'_>,
        type_name: &str,
        key: &str,
        patch: Value,
        caller: Caller,
        options: &ExecuteOptions,
    ) -> Result<(), Error> {
        let patch = object(patch);
        in_transaction!(
            self,
            |tx| superschematic_rules_adapter::sqlite::run_update(
                host, &tx, type_name, key, patch, caller, options
            ),
            superschematic_rules_adapter::postgres::run_update(
                host, &tx, type_name, key, patch, caller, options
            )
            .await
        )
    }

    /// A delete of a row as a caller with what the options give it beside.
    async fn delete_with(
        &mut self,
        host: &Host<'_>,
        type_name: &str,
        key: &str,
        caller: Caller,
        options: &ExecuteOptions,
    ) -> Result<(), Error> {
        in_transaction!(
            self,
            |tx| superschematic_rules_adapter::sqlite::run_delete(
                host, &tx, type_name, key, caller, options
            ),
            superschematic_rules_adapter::postgres::run_delete(
                host, &tx, type_name, key, caller, options
            )
            .await
        )
    }

    /// An update of a row's own fields as a caller.
    async fn update_as(
        &mut self,
        host: &Host<'_>,
        type_name: &str,
        key: &str,
        patch: Value,
        caller: Caller,
    ) -> Result<(), Error> {
        let patch = object(patch);
        let options = ExecuteOptions::default();
        in_transaction!(
            self,
            |tx| superschematic_rules_adapter::sqlite::run_update(
                host, &tx, type_name, key, patch, caller, &options
            ),
            superschematic_rules_adapter::postgres::run_update(
                host, &tx, type_name, key, patch, caller, &options
            )
            .await
        )
    }

    async fn transition(
        &mut self,
        host: &Host<'_>,
        type_name: &str,
        key: &str,
        to: &str,
        caller: Caller,
    ) -> Result<Value, Error> {
        let params = json!({ "to": to });
        in_transaction!(
            self,
            |tx| superschematic_rules_adapter::sqlite::run_operation(
                host,
                &tx,
                type_name,
                key,
                "status",
                "transition",
                params,
                caller
            ),
            superschematic_rules_adapter::postgres::run_operation(
                host,
                &tx,
                type_name,
                key,
                "status",
                "transition",
                params,
                caller
            )
            .await
        )
    }

    async fn update(
        &mut self,
        host: &Host<'_>,
        type_name: &str,
        key: &str,
        patch: Value,
    ) -> Result<(), Error> {
        let patch = object(patch);
        let options = ExecuteOptions::default();
        in_transaction!(
            self,
            |tx| superschematic_rules_adapter::sqlite::run_update(
                host,
                &tx,
                type_name,
                key,
                patch,
                alice(),
                &options
            ),
            superschematic_rules_adapter::postgres::run_update(
                host,
                &tx,
                type_name,
                key,
                patch,
                alice(),
                &options
            )
            .await
        )
    }

    async fn delete(
        &mut self,
        host: &Host<'_>,
        type_name: &str,
        key: &str,
        soft: Option<Value>,
    ) -> Result<(), Error> {
        let options = ExecuteOptions {
            own_columns: None,
            soft_delete: soft.map(object),
            ..ExecuteOptions::default()
        };
        in_transaction!(
            self,
            |tx| superschematic_rules_adapter::sqlite::run_delete(
                host,
                &tx,
                type_name,
                key,
                alice(),
                &options
            ),
            superschematic_rules_adapter::postgres::run_delete(
                host,
                &tx,
                type_name,
                key,
                alice(),
                &options
            )
            .await
        )
    }

    async fn read(
        &mut self,
        host: &Host<'_>,
        type_name: &str,
        key: &str,
    ) -> Result<Option<Row>, Error> {
        in_transaction!(
            self,
            |tx| superschematic_rules_adapter::sqlite::read_row(host, &tx, type_name, key),
            superschematic_rules_adapter::postgres::read_row(host, &tx, type_name, key).await
        )
    }

    async fn prepare(
        &mut self,
        host: &Host<'_>,
        type_name: &str,
        own: Value,
    ) -> Result<Owned, Error> {
        let own = object(own);
        let options = CreateOptions::default();
        in_transaction!(
            self,
            |tx| superschematic_rules_adapter::sqlite::prepare_create(
                host,
                &tx,
                type_name,
                own,
                alice(),
                &options
            ),
            superschematic_rules_adapter::postgres::prepare_create(
                host,
                &tx,
                type_name,
                own,
                alice(),
                &options
            )
            .await
        )
    }

    /// Runs a due deadline in a transaction of its own, with a claim or
    /// none.
    async fn run_deadline(
        &mut self,
        host: &Host<'_>,
        type_name: &str,
        deadline: &Deadline,
        claim: Option<&Claim>,
    ) -> Result<DeadlineRun, Error> {
        let worker = || Caller::new("stock-api/Expiry", Vec::<String>::new());
        in_transaction!(
            self,
            |tx| superschematic_rules_adapter::sqlite::run_deadline(
                host,
                &tx,
                type_name,
                deadline,
                worker(),
                claim
            ),
            superschematic_rules_adapter::postgres::run_deadline(
                host,
                &tx,
                type_name,
                deadline,
                worker(),
                claim
            )
            .await
        )
    }

    /// Claims a row's messages of a queue as a worker's claim does, and
    /// answers the claim of the first.
    async fn claim(&mut self, queue: &str, row_key: &str) -> Claim {
        let postgres = self.postgres();
        let (token, cast) = if postgres {
            ("gen_random_uuid()", "::text")
        } else {
            ("lower(hex(randomblob(16)))", "")
        };
        let text = format!(
            "UPDATE \"{queue}\" SET state = 'claimed', attempts = attempts + 1, claim_token = {token} WHERE row_key = {} AND state = 'ready' RETURNING id{cast}, claim_token{cast}",
            p(postgres, 1)
        );
        let (id, token): (String, String) = match self {
            #[cfg(feature = "sqlite")]
            Db::Sqlite(conn) => conn
                .query_row(&text, [row_key], |row| Ok((row.get(0)?, row.get(1)?)))
                .expect("a message is claimed"),
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => {
                let row = client
                    .query_one(&text, &[&row_key])
                    .await
                    .expect("a message is claimed");
                (row.get(0), row.get(1))
            }
        };
        Claim { id, token }
    }

    /// A row's messages of a queue: each its name, its time and its state,
    /// by time.
    async fn messages(&mut self, queue: &str, row_key: &str) -> Vec<(String, i64, String)> {
        let text = format!(
            "SELECT name, at, state FROM \"{queue}\" WHERE row_key = {} ORDER BY at",
            p(self.postgres(), 1)
        );
        match self {
            #[cfg(feature = "sqlite")]
            Db::Sqlite(conn) => {
                let mut statement = conn.prepare(&text).expect("the read prepares");
                let rows = statement
                    .query_map([row_key], |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)))
                    .expect("the read runs");
                rows.collect::<Result<_, _>>().expect("the messages read")
            }
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => client
                .query(&text, &[&row_key])
                .await
                .expect("the read runs")
                .iter()
                .map(|row| (row.get(0), row.get(1), row.get(2)))
                .collect(),
        }
    }

    /// The writes a row's messages of a change queue's table name, sorted:
    /// what the table's change trigger heard of it.
    async fn heard(&mut self, table: &str, row_key: &str) -> Vec<String> {
        let text = format!(
            "SELECT \"write\" FROM \"{table}\" WHERE row_key = {} ORDER BY \"write\"",
            p(self.postgres(), 1)
        );
        match self {
            #[cfg(feature = "sqlite")]
            Db::Sqlite(conn) => {
                let mut statement = conn.prepare(&text).expect("the read prepares");
                let rows = statement
                    .query_map([row_key], |row| row.get(0))
                    .expect("the read runs");
                rows.collect::<Result<_, _>>().expect("the messages read")
            }
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => client
                .query(&text, &[&row_key])
                .await
                .expect("the read runs")
                .iter()
                .map(|row| row.get(0))
                .collect(),
        }
    }

    /// A row's rows of a use's sub-table, read in a transaction of its own.
    async fn sub_rows(
        &mut self,
        host: &Host<'_>,
        type_name: &str,
        key: &str,
        use_id: &str,
        table: &str,
    ) -> Vec<SubRow> {
        let read: Result<Vec<SubRow>, Error> = in_transaction!(
            self,
            |tx| superschematic_rules_adapter::sqlite::read_sub_rows(
                host, &tx, type_name, key, use_id, table
            ),
            superschematic_rules_adapter::postgres::read_sub_rows(
                host, &tx, type_name, key, use_id, table
            )
            .await
        );
        read.expect("the sub-table rows read")
    }

    /// A row's messages of Probe's change queue, in the order they fall
    /// due.
    async fn written(&mut self, row_key: &str) -> Vec<Written> {
        match self {
            #[cfg(feature = "sqlite")]
            Db::Sqlite(conn) => {
                let text = "SELECT id, row_key, \"write\", at, \"before\", \"after\", state FROM probe_change_queue WHERE row_key = ?1 ORDER BY due_at, at, rowid";
                let mut statement = conn.prepare(text).expect("the read prepares");
                let rows = statement
                    .query_map([row_key], |row| {
                        Ok(Written {
                            id: row.get(0)?,
                            row_key: row.get(1)?,
                            write: row.get(2)?,
                            at: row.get(3)?,
                            before: row.get(4)?,
                            after: row.get(5)?,
                            state: row.get(6)?,
                        })
                    })
                    .expect("the read runs");
                rows.collect::<Result<_, _>>().expect("the messages read")
            }
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => {
                let text = "SELECT id::text, row_key, \"write\", at, \"before\"::text, \"after\"::text, state FROM probe_change_queue WHERE row_key = $1 ORDER BY due_at, at";
                client
                    .query(text, &[&row_key])
                    .await
                    .expect("the read runs")
                    .iter()
                    .map(|row| Written {
                        id: row.get(0),
                        row_key: row.get(1),
                        write: row.get(2),
                        at: row.get(3),
                        before: row.get(4),
                        after: row.get(5),
                        state: row.get(6),
                    })
                    .collect()
            }
        }
    }

    /// Claims a message of Probe's change queue by its id, as a worker's
    /// claim does, and answers the claim.
    async fn claim_change(&mut self, id: &str) -> Claim {
        let postgres = self.postgres();
        let (token, cast) = if postgres {
            ("gen_random_uuid()", "::text")
        } else {
            ("lower(hex(randomblob(16)))", "")
        };
        let text = format!(
            "UPDATE probe_change_queue SET state = 'claimed', attempts = attempts + 1, claim_token = {token} WHERE id{cast} = {} AND state = 'ready' RETURNING id{cast}, claim_token{cast}",
            p(postgres, 1)
        );
        let (id, token): (String, String) = match self {
            #[cfg(feature = "sqlite")]
            Db::Sqlite(conn) => conn
                .query_row(&text, [id], |row| Ok((row.get(0)?, row.get(1)?)))
                .expect("the message is claimed"),
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => {
                let row = client
                    .query_one(&text, &[&id])
                    .await
                    .expect("the message is claimed");
                (row.get(0), row.get(1))
            }
        };
        Claim { id, token }
    }

    /// A message's state and whether a claim's token is on it, by its id.
    async fn change_state(&mut self, id: &str) -> Option<(String, bool)> {
        match self {
            #[cfg(feature = "sqlite")]
            Db::Sqlite(conn) => conn
                .query_row(
                    "SELECT state, claim_token IS NOT NULL FROM probe_change_queue WHERE id = ?1",
                    [id],
                    |row| Ok((row.get(0)?, row.get(1)?)),
                )
                .ok(),
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => client
                .query_opt(
                    "SELECT state, claim_token IS NOT NULL FROM probe_change_queue WHERE id::text = $1",
                    &[&id],
                )
                .await
                .expect("the read runs")
                .map(|row| (row.get(0), row.get(1))),
        }
    }

    /// Runs a change in a transaction of its own, with a claim or none, as
    /// a behavior worker of Probe.
    async fn run_change(
        &mut self,
        host: &Host<'_>,
        change: &TableChange,
        claim: Option<&Claim>,
    ) -> Result<ChangeRun, Error> {
        let worker = || Caller::new("probe-api/ProbeWorker", Vec::<String>::new());
        in_transaction!(
            self,
            |tx| superschematic_rules_adapter::sqlite::run_change(
                host,
                &tx,
                "Probe",
                change,
                worker(),
                claim
            ),
            superschematic_rules_adapter::postgres::run_change(
                host,
                &tx,
                "Probe",
                change,
                worker(),
                claim
            )
            .await
        )
    }

    /// A row's messages of a queue as a release leaves them: each its
    /// state, its attempts, whether it holds a claim's token, and how many
    /// seconds from the database's now it falls due.
    async fn queued(&mut self, queue: &str, row_key: &str) -> Vec<Queued> {
        match self {
            #[cfg(feature = "sqlite")]
            Db::Sqlite(conn) => {
                let text = format!(
                    "SELECT state, attempts, claim_token IS NOT NULL, (julianday(due_at) - julianday('now')) * 86400.0 FROM \"{queue}\" WHERE row_key = ?1"
                );
                let mut statement = conn.prepare(&text).expect("the read prepares");
                let rows = statement
                    .query_map([row_key], |row| {
                        Ok(Queued {
                            state: row.get(0)?,
                            attempts: row.get(1)?,
                            token: row.get(2)?,
                            due_in: row.get(3)?,
                        })
                    })
                    .expect("the read runs");
                rows.collect::<Result<_, _>>().expect("the messages read")
            }
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => {
                let text = format!(
                    "SELECT state, attempts::bigint, claim_token IS NOT NULL, extract(epoch FROM due_at - now())::float8 FROM \"{queue}\" WHERE row_key = $1"
                );
                client
                    .query(&text, &[&row_key])
                    .await
                    .expect("the read runs")
                    .iter()
                    .map(|row| Queued {
                        state: row.get(0),
                        attempts: row.get(1),
                        token: row.get(2),
                        due_in: row.get(3),
                    })
                    .collect()
            }
        }
    }

    /// A type's queued events, read through the adapter in a transaction of
    /// their own (D104).
    async fn events(&mut self, host: &Host<'_>, type_name: &str) -> Vec<QueuedEvent> {
        let read: Result<Vec<QueuedEvent>, Error> = in_transaction!(
            self,
            |tx| superschematic_rules_adapter::sqlite::read_queued_events(host, &tx, type_name),
            superschematic_rules_adapter::postgres::read_queued_events(host, &tx, type_name).await
        );
        read.expect("the events read")
    }

    /// Spends a claim of a message of a type's event queue in a transaction
    /// of its own (D104), committed when `commit` says so and rolled back
    /// otherwise, as a handler that fails rolls back its spend.
    async fn spend_event(
        &mut self,
        host: &Host<'_>,
        type_name: &str,
        claim: Option<&Claim>,
        commit: bool,
    ) -> EventRun {
        let spent = match self {
            #[cfg(feature = "sqlite")]
            Db::Sqlite(conn) => {
                let tx = conn.transaction().expect("a transaction");
                let spent =
                    superschematic_rules_adapter::sqlite::spend_event(host, &tx, type_name, claim);
                if commit {
                    tx.commit().expect("the transaction commits");
                }
                spent
            }
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => {
                let tx = client.transaction().await.expect("a transaction");
                let spent = superschematic_rules_adapter::postgres::spend_event(
                    host, &tx, type_name, claim,
                )
                .await;
                if commit {
                    tx.commit().await.expect("the transaction commits");
                } else {
                    tx.rollback().await.expect("the transaction rolls back");
                }
                spent
            }
        };
        spent.expect("the claim is spent or lost")
    }

    /// A row's messages of an event queue's table, each its kind and its
    /// state, in the order written.
    async fn event_states(&mut self, table: &str, row_key: &str) -> Vec<(String, String)> {
        let text = format!(
            "SELECT kind, state FROM \"{table}\" WHERE row_key = {} ORDER BY created_at, {}",
            p(self.postgres(), 1),
            if self.postgres() { "id" } else { "rowid" }
        );
        match self {
            #[cfg(feature = "sqlite")]
            Db::Sqlite(conn) => {
                let mut statement = conn.prepare(&text).expect("the read prepares");
                let rows = statement
                    .query_map([row_key], |row| Ok((row.get(0)?, row.get(1)?)))
                    .expect("the read runs");
                rows.collect::<Result<_, _>>().expect("the messages read")
            }
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => client
                .query(&text, &[&row_key])
                .await
                .expect("the read runs")
                .iter()
                .map(|row| (row.get(0), row.get(1)))
                .collect(),
        }
    }

    /// A transition the core vetoes, then one it takes, in one transaction:
    /// the first's failure leaves the caller's transaction going on.
    async fn vetoed_then_moved(&mut self, host: &Host<'_>, key: &str) -> Result<Value, Error> {
        let (veto, move_on) = (json!({"to": "shipped"}), json!({"to": "paid"}));
        in_transaction!(
            self,
            |tx| {
                let vetoed = superschematic_rules_adapter::sqlite::run_operation(
                    host,
                    &tx,
                    "Order",
                    key,
                    "status",
                    "transition",
                    veto,
                    alice(),
                );
                assert_eq!(code(vetoed), Code::Vetoed);
                superschematic_rules_adapter::sqlite::run_operation(
                    host,
                    &tx,
                    "Order",
                    key,
                    "status",
                    "transition",
                    move_on,
                    alice(),
                )
            },
            {
                let vetoed = superschematic_rules_adapter::postgres::run_operation(
                    host,
                    &tx,
                    "Order",
                    key,
                    "status",
                    "transition",
                    veto,
                    alice(),
                )
                .await;
                assert_eq!(code(vetoed), Code::Vetoed);
                superschematic_rules_adapter::postgres::run_operation(
                    host,
                    &tx,
                    "Order",
                    key,
                    "status",
                    "transition",
                    move_on,
                    alice(),
                )
                .await
            }
        )
    }
}

fn object(value: Value) -> Map<String, Value> {
    value.as_object().cloned().unwrap_or_default()
}

fn alice() -> Caller {
    Caller::new("alice", Vec::<String>::new())
}

fn shipper() -> Caller {
    Caller::new("sam", ["orders.ship"])
}

fn refusal<T: std::fmt::Debug>(result: Result<T, Error>) -> Refusal {
    match result {
        Err(Error::Refused(refusal)) => *refusal,
        other => panic!("not refused: {other:?}"),
    }
}

fn code<T: std::fmt::Debug>(result: Result<T, Error>) -> Code {
    refusal(result).code
}

#[cfg(feature = "sqlite")]
async fn on_sqlite<F, Fut>(case: F)
where
    F: FnOnce(Db) -> Fut,
    Fut: std::future::Future<Output = ()>,
{
    let conn = rusqlite::Connection::open_in_memory().expect("SQLite opens");
    for ddl in common::store_ddl(false) {
        conn.execute_batch(&ddl).expect("the table is made");
    }
    case(Db::Sqlite(conn)).await;
}

#[cfg(feature = "postgres")]
async fn on_postgres<F, Fut>(case: F)
where
    F: FnOnce(Db) -> Fut + Send + 'static,
    Fut: std::future::Future<Output = ()> + Send + 'static,
{
    let Some(url) = common::pg::dsn(
        "set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the behaviors' adapter on Postgres",
    ) else {
        return;
    };
    common::pg::on_schema(url, |schema| async move {
        let client = schema.client().await;
        for ddl in common::store_ddl(true) {
            client.batch_execute(&ddl).await.expect("the table is made");
        }
        case(Db::Postgres(client)).await;
    })
    .await;
}

/// The case on each dialect: `on_sqlite` and `on_postgres` in a module of
/// its name.
macro_rules! on_each_dialect {
    ($case:ident) => {
        mod $case {
            #[cfg(feature = "sqlite")]
            #[tokio::test]
            async fn on_sqlite() {
                super::on_sqlite(super::$case).await;
            }

            #[cfg(feature = "postgres")]
            #[tokio::test]
            async fn on_postgres() {
                super::on_postgres(super::$case).await;
            }
        }
    };
}

on_each_dialect!(a_create_initializes_the_status_and_a_transition_moves_it);
on_each_dialect!(a_veto_and_a_missing_permission_write_nothing);
on_each_dialect!(a_raw_write_of_an_owned_column_is_never_refused_and_the_core_reads_it);
on_each_dialect!(an_update_writes_own_fields_and_refuses_owned_ones);
on_each_dialect!(a_held_key_is_a_conflict_and_a_deleted_row_is_not_found);
on_each_dialect!(a_refused_command_leaves_the_callers_transaction_going_on);
on_each_dialect!(a_create_with_no_id_gets_a_uuid_key_and_a_type_the_layout_lacks_is_internal);
on_each_dialect!(soft_deletable_rows);
on_each_dialect!(rules_across_rows_and_writes_taken_later);
on_each_dialect!(a_row_read_holds_the_audit_fields);
on_each_dialect!(a_sub_table_with_no_queue_and_own_columns_read_as_the_core_holds_them);
on_each_dialect!(
    a_leased_row_keeps_its_token_its_sub_tables_and_its_deadline_and_a_write_presents_the_token
);
on_each_dialect!(an_event_is_written_to_its_rows_tables_event_queue_in_the_commands_unit_with_the_commands_time_and_its_payload_and_stays_when_the_row_is_deleted);
on_each_dialect!(a_refused_or_moved_command_writes_no_event);
on_each_dialect!(a_change_set_with_an_event_on_a_table_with_no_event_queue_is_refused_as_internal_naming_the_table_and_the_use);
on_each_dialect!(spend_event_spends_a_claimed_message_and_a_lost_claim_spends_nothing);
on_each_dialect!(read_queued_events_reads_one_rows_events_in_the_order_written);
on_each_dialect!(
    a_read_across_a_table_reads_the_live_rows_its_equality_keeps_each_with_its_sub_table_rows
);
on_each_dialect!(a_read_across_a_table_as_the_caller_reads_the_rows_the_read_filter_keeps);
on_each_dialect!(an_operation_of_the_table_writes_each_row_its_calls_reach_held_to_its_version);
on_each_dialect!(a_neighbor_read_reads_the_one_row_next_to_a_value_in_a_fields_order);
on_each_dialect!(a_page_of_a_sub_table_reads_the_rows_it_asks_for_and_no_more);

/// Creates Order o1, titled Desk, at `at`.
async fn desk(
    db: &mut Db,
    core: &superschematic_rules::Core,
    layout: &superschematic_rules_adapter::Layout,
    at: i64,
) {
    let host = Host::new(core, layout).with_clock(move || at);
    let key = db
        .create(&host, "Order", json!({"title": "Desk"}), Some("o1"))
        .await
        .expect("created");
    assert_eq!(key, "o1");
}

/// A create runs Workflow's initializer: the owned columns at the
/// command's time, at version 1. A transition writes the status and when
/// it was entered, and moves the version on.
async fn a_create_initializes_the_status_and_a_transition_moves_it(mut db: Db) {
    let (core, layout) = (common::core(), common::store_layout());
    desk(&mut db, &core, &layout, 1_001_000).await;
    let created = Stored {
        title: "Desk".into(),
        status: Some("draft".into()),
        entered_at: Some(iso(1_001_000)),
        version: 1,
    };
    assert_eq!(db.stored("order", "o1").await, Some(created));
    let host = Host::new(&core, &layout).with_clock(|| 1_002_000);
    let row = db
        .read(&host, "Order", "o1")
        .await
        .expect("read")
        .expect("a row");
    assert_eq!(
        serde_json::to_value(row).expect("json"),
        json!({"own": {"title": "Desk"}, "owned": {"status": {"status": "draft", "enteredAt": 1_001_000}}, "version": 1})
    );
    let moved = db
        .transition(&host, "Order", "o1", "paid", alice())
        .await
        .expect("moved");
    assert_eq!(moved, json!({"from": "draft", "to": "paid"}));
    let paid = Stored {
        title: "Desk".into(),
        status: Some("paid".into()),
        entered_at: Some(iso(1_002_000)),
        version: 2,
    };
    assert_eq!(db.stored("order", "o1").await, Some(paid));
}

/// A veto and a permission the caller lacks refuse, whole, and write
/// nothing.
async fn a_veto_and_a_missing_permission_write_nothing(mut db: Db) {
    let (core, layout) = (common::core(), common::store_layout());
    desk(&mut db, &core, &layout, 1_001_000).await;
    let host = Host::new(&core, &layout).with_clock(|| 1_002_000);
    db.transition(&host, "Order", "o1", "paid", alice())
        .await
        .expect("moved");
    let before = db.stored("order", "o1").await;
    let vetoed = refusal(db.transition(&host, "Order", "o1", "draft", alice()).await);
    assert_eq!(
        (vetoed.code, vetoed.status, vetoed.class.as_str()),
        (Code::Vetoed, 409, "BehaviorVetoError")
    );
    assert_eq!(
        vetoed.message,
        "behavior Workflow vetoes transition of Order o1: no transition leads from paid to draft; from paid it can move to shipped"
    );
    let forbidden = refusal(
        db.transition(&host, "Order", "o1", "shipped", alice())
            .await,
    );
    assert_eq!(
        (forbidden.code, forbidden.status, forbidden.class.as_str()),
        (Code::Forbidden, 403, "EngineError")
    );
    assert_eq!(db.stored("order", "o1").await, before);
    // The caller who holds the permission moves it.
    let shipped = db
        .transition(&host, "Order", "o1", "shipped", shipper())
        .await
        .expect("moved");
    assert_eq!(shipped, json!({"from": "paid", "to": "shipped"}));
}

/// A raw SQL write of an owned column is accepted and moves the version,
/// and the core reads what it wrote: the escape hatch D103 keeps open.
async fn a_raw_write_of_an_owned_column_is_never_refused_and_the_core_reads_it(mut db: Db) {
    let (core, layout) = (common::core(), common::store_layout());
    desk(&mut db, &core, &layout, 1_001_000).await;
    let raw = format!(
        "UPDATE \"order\" SET status = 'shipped', status_entered_at = NULL WHERE id = {}",
        p(db.postgres(), 1)
    );
    assert_eq!(db.exec(&raw, &[Param::text("o1")]).await, 1);
    let host = Host::new(&core, &layout);
    let row = db
        .read(&host, "Order", "o1")
        .await
        .expect("read")
        .expect("a row");
    assert_eq!(
        serde_json::to_value(&row.owned).expect("json"),
        json!({"status": {"status": "shipped"}})
    );
    assert_eq!(row.version, 2);
    // shipped is terminal: no transition leaves it.
    let terminal = refusal(db.transition(&host, "Order", "o1", "paid", shipper()).await);
    assert_eq!(terminal.code, Code::Vetoed);
    assert_eq!(
        terminal.message,
        "behavior Workflow vetoes transition of Order o1: shipped is a terminal state: no transition leaves it"
    );
}

/// An update writes the own fields and keeps the states; one that names an
/// owned field is refused, the anchor in the core's words and another owned
/// field in the adapter's, and writes nothing.
async fn an_update_writes_own_fields_and_refuses_owned_ones(mut db: Db) {
    let (core, layout) = (common::core(), common::store_layout());
    desk(&mut db, &core, &layout, 1_001_000).await;
    let host = Host::new(&core, &layout);
    db.update(&host, "Order", "o1", json!({"title": "Lamp"}))
        .await
        .expect("updated");
    let lamp = db.stored("order", "o1").await.expect("a row");
    assert_eq!(
        (lamp.title.as_str(), lamp.status.as_deref(), lamp.version),
        ("Lamp", Some("draft"), 2)
    );
    let anchor = refusal(
        db.update(&host, "Order", "o1", json!({"status": "paid"}))
            .await,
    );
    assert_eq!((anchor.code, anchor.status), (Code::InvalidInstance, 422));
    let entered = refusal(
        db.update(&host, "Order", "o1", json!({"statusEnteredAt": null}))
            .await,
    );
    assert_eq!(
        entered.message,
        "Order: statusEnteredAt: statusEnteredAt is behavior Workflow's field: only its operations change it"
    );
    assert_eq!(db.stored("order", "o1").await.expect("a row").version, 2);
}

/// A create of a key the table holds is conflict, a delete takes the row,
/// and a command on a row that is gone is not_found.
async fn a_held_key_is_a_conflict_and_a_deleted_row_is_not_found(mut db: Db) {
    let (core, layout) = (common::core(), common::store_layout());
    desk(&mut db, &core, &layout, 1_001_000).await;
    let host = Host::new(&core, &layout);
    let again = refusal(
        db.create(&host, "Order", json!({"title": "Again"}), Some("o1"))
            .await,
    );
    assert_eq!(
        again,
        Refusal::new(Code::Conflict, "Order o1 already exists")
    );
    db.delete(&host, "Order", "o1", None)
        .await
        .expect("deleted");
    assert_eq!(db.stored("order", "o1").await, None);
    let gone = refusal(db.delete(&host, "Order", "o1", None).await);
    assert_eq!(
        (gone.code, gone.status, gone.message.as_str()),
        (Code::NotFound, 404, "Order o1 does not exist")
    );
}

/// A command the core refuses leaves the caller's transaction going on:
/// the next command in it applies.
async fn a_refused_command_leaves_the_callers_transaction_going_on(mut db: Db) {
    let (core, layout) = (common::core(), common::store_layout());
    desk(&mut db, &core, &layout, 1_001_000).await;
    let host = Host::new(&core, &layout);
    let moved = db.vetoed_then_moved(&host, "o1").await.expect("moved");
    assert_eq!(moved, json!({"from": "draft", "to": "paid"}));
    assert_eq!(
        db.stored("order", "o1")
            .await
            .expect("a row")
            .status
            .as_deref(),
        Some("paid")
    );
}

/// A UUID subject in its two forms: base62, a principal's subject and the
/// core's value of a UUID field, and hyphenated, as its column holds it.
const DANA: (&str, &str) = (
    "TMXp8QPR6yGvKuV2GZQ10",
    "0f8fad5b-d9cb-469f-a165-70867728950e",
);
const ERIN: (&str, &str) = (
    "3n9R8RlRyqVJBUQUv6toL1",
    "7c9e6679-7425-40de-944b-e07fc1f90ae7",
);

/// A row read holds the audit fields the layout names among its own fields
/// (D104), a UUID in base62 as an own UUID column is and a NULL one absent,
/// and no command writes one: a Workflow transition whose by names
/// createdBy is made by the subject the repository stamped it with and
/// refused to any other as not_principal, one whose by names an own field
/// by the subject it holds, and a repeat answered unchanged leaves the row
/// as it was, its version and when its status was entered, and queues no
/// change message.
async fn a_row_read_holds_the_audit_fields(mut db: Db) {
    let postgres = db.postgres();
    for ddl in common::question_ddl(postgres) {
        db.exec(&ddl, &[]).await;
    }
    let core = common::core();
    let layout = Layout::new([common::question_table()]);
    let host = Host::new(&core, &layout).with_clock(|| 1_001_000);
    ask_stamped_and_unstamped(&mut db, &host).await;
    let host = Host::new(&core, &layout).with_clock(|| 1_002_000);
    moved_by_the_subject_a_field_holds(&mut db, &host).await;
    let later = Host::new(&core, &layout).with_clock(|| 1_003_000);
    a_repeat_writes_nothing(&mut db, &later).await;

    // An update that names the audit field is refused, as one of a field
    // the layout has no own column for, and the stamp stays.
    let refused = refusal(
        db.update(&host, "Question", "q1", json!({"createdBy": ERIN.0}))
            .await,
    );
    assert_eq!(
        (refused.code, refused.message.as_str()),
        (
            Code::Internal,
            "rules: Question has no own field createdBy in the behaviors' layout"
        )
    );
    let row = read_question(&mut db, &host, "q1").await;
    assert_eq!(row.own.get("createdBy"), Some(&json!(DANA.0)));
}

/// A question by its key, which the table holds.
async fn read_question(db: &mut Db, host: &Host<'_>, key: &str) -> Row {
    db.read(host, "Question", key)
        .await
        .expect("read")
        .expect("a row")
}

/// Creates q1, which a repository's create stamps with its caller beside
/// the own columns it encodes, and q2, which nothing stamps: q1's read
/// holds createdBy in base62 among its own fields, and q2's none.
async fn ask_stamped_and_unstamped(db: &mut Db, host: &Host<'_>) {
    let stamped = CreateOptions {
        id: Some("q1".into()),
        execute: ExecuteOptions {
            own_columns: Some(object(json!({
                "prompt": "Which table?",
                "asked_of": ERIN.1,
                "created_by": DANA.1
            }))),
            ..ExecuteOptions::default()
        },
        ..CreateOptions::default()
    };
    let asked = json!({"prompt": "Which table?", "askedOf": ERIN.0});
    db.create_with(host, "Question", asked.clone(), &stamped)
        .await
        .expect("created");
    let row = read_question(db, host, "q1").await;
    assert_eq!(
        serde_json::to_value(&row.own).expect("json"),
        json!({"prompt": "Which table?", "askedOf": ERIN.0, "createdBy": DANA.0})
    );
    db.create(host, "Question", asked, Some("q2"))
        .await
        .expect("created");
    let unstamped = read_question(db, host, "q2").await;
    assert_eq!(
        serde_json::to_value(&unstamped.own).expect("json"),
        json!({"prompt": "Which table?", "askedOf": ERIN.0})
    );
}

fn subject(subject: &str) -> Caller {
    Caller::new(subject, Vec::<String>::new())
}

/// The veto code of a vetoed command.
fn veto_code<T: std::fmt::Debug>(result: Result<T, Error>) -> Option<Value> {
    let refused = refusal(result);
    assert_eq!(refused.code, Code::Vetoed, "{refused:?}");
    refused
        .details
        .as_ref()
        .and_then(|details| details.get("vetoCode"))
        .cloned()
}

/// q1's withdrawal is made by the subject its createdBy holds alone, and
/// q2, which holds none, is withdrawn by no one; q2's answer is made by the
/// subject its askedOf holds.
async fn moved_by_the_subject_a_field_holds(db: &mut Db, host: &Host<'_>) {
    let not_principal = Some(json!("not_principal"));
    let refused = db
        .transition(host, "Question", "q1", "withdrawn", subject(ERIN.0))
        .await;
    assert_eq!(veto_code(refused), not_principal);
    // A field with no value names no one.
    let refused = db
        .transition(host, "Question", "q2", "withdrawn", subject(DANA.0))
        .await;
    assert_eq!(veto_code(refused), not_principal);
    let withdrawn = db
        .transition(host, "Question", "q1", "withdrawn", subject(DANA.0))
        .await
        .expect("moved");
    assert_eq!(withdrawn, json!({"from": "open", "to": "withdrawn"}));
    let answered = db
        .transition(host, "Question", "q2", "answered", subject(ERIN.0))
        .await
        .expect("moved");
    assert_eq!(answered, json!({"from": "open", "to": "answered"}));
}

/// A move of q2 to the state it is in, by any caller, answers unchanged
/// and writes nothing: its version and enteredAt stay, and the table's
/// change trigger, which heard its create and its answer, hears nothing
/// more.
async fn a_repeat_writes_nothing(db: &mut Db, host: &Host<'_>) {
    let before = read_question(db, host, "q2").await;
    assert_eq!(before.version, 2);
    let heard = db.heard("question_change_queue", "q2").await;
    assert_eq!(heard, ["insert", "update"]);
    let repeated = db
        .transition(host, "Question", "q2", "answered", subject(DANA.0))
        .await
        .expect("answered");
    assert_eq!(
        repeated,
        json!({"from": "answered", "to": "answered", "unchanged": true})
    );
    let after = read_question(db, host, "q2").await;
    assert_eq!(
        (after.version, &after.owned),
        (before.version, &before.owned)
    );
    assert_eq!(
        serde_json::to_value(&after.owned).expect("json"),
        json!({"status": {"status": "answered", "enteredAt": 1_002_000}})
    );
    assert_eq!(db.heard("question_change_queue", "q2").await, heard);
}

/// Task (D104), whose Approvals keeps a sub-table and which arms no
/// deadline and hears no change, so it has neither queue. Its own columns
/// read back as the core holds them, whatever the dialect stores, and
/// Constants' one-way veto names the values so read; its `createdBy`,
/// which StateRules' `by` and a gate that excludes the creator read, is
/// among its own fields; and its sign-offs live in the sub-table, a hard
/// delete deleting them.
async fn a_sub_table_with_no_queue_and_own_columns_read_as_the_core_holds_them(mut db: Db) {
    let postgres = db.postgres();
    for ddl in common::task_ddl(postgres) {
        db.exec(&ddl, &[]).await;
    }
    let core = common::core();
    let layout = Layout::new([common::task_table()]);
    let host = Host::new(&core, &layout).with_clock(|| 1_001_000);
    let given = json!({
        "title": "Launch", "owner": "bob", "reviewer": "carol", "plan": "First plan",
        "urgent": false, "attempts": 0, "data": {"tags": ["a"]}
    });
    let mut columns = object(given.clone());
    columns.insert("created_by".into(), json!("alice"));
    let stamped = CreateOptions {
        id: Some("t1".into()),
        execute: ExecuteOptions {
            own_columns: Some(columns),
            ..ExecuteOptions::default()
        },
        ..CreateOptions::default()
    };
    db.create_with(&host, "Task", given, &stamped)
        .await
        .expect("created");
    let task = read_task(&mut db, &host).await;
    assert_eq!(
        serde_json::to_value(&task.own).expect("json").to_string(),
        json!({
            "title": "Launch", "owner": "bob", "reviewer": "carol", "plan": "First plan",
            "urgent": false, "attempts": 0, "data": {"tags": ["a"]}, "createdBy": "alice"
        })
        .to_string()
    );
    own_columns_read_back_as_the_update_gave_them(&mut db, &host).await;
    a_move_back_names_the_values_as_the_core_read_them(&mut db, &host).await;
    let later = Host::new(&core, &layout).with_clock(|| 1_002_000);
    sign_offs_live_in_the_sub_table(&mut db, &host, &later).await;

    // A hard delete deletes the row's sub-table rows with it.
    db.delete(&host, "Task", "t1", None).await.expect("deleted");
    assert!(db.read(&host, "Task", "t1").await.expect("read").is_none());
    assert!(sign_offs_of(&mut db, &host).await.is_empty());
}

/// Task t1, which the table holds.
async fn read_task(db: &mut Db, host: &Host<'_>) -> Row {
    db.read(host, "Task", "t1")
        .await
        .expect("read")
        .expect("a row")
}

/// An own field of a row as its JSON text; `None` for one with no value.
fn own_text(row: &Row, field: &str) -> Option<String> {
    row.own.get(field).map(Value::to_string)
}

/// Each own column of t1 reads back as the update gave it: a boolean as a
/// boolean (SQLite's 1), a number as its digits (SQLite's `REAL` 2.0 as
/// 2), and a JSON column's list and string each as it was; and its
/// creator, whom StateRules' `by` names by `createdBy`, clears the plan it
/// freezes.
async fn own_columns_read_back_as_the_update_gave_them(db: &mut Db, host: &Host<'_>) {
    let patch = json!({"urgent": true, "attempts": 2, "data": ["x", 1]});
    db.update_as(host, "Task", "t1", patch, subject("bob"))
        .await
        .expect("saved");
    db.update_as(host, "Task", "t1", json!({"plan": null}), alice())
        .await
        .expect("saved");
    let task = read_task(db, host).await;
    assert_eq!(own_text(&task, "urgent").as_deref(), Some("true"));
    assert_eq!(own_text(&task, "attempts").as_deref(), Some("2"));
    assert_eq!(own_text(&task, "data").as_deref(), Some(r#"["x",1]"#));
    assert_eq!(own_text(&task, "plan"), None);
    db.update_as(host, "Task", "t1", json!({"data": "5"}), subject("bob"))
        .await
        .expect("saved");
    let task = read_task(db, host).await;
    assert_eq!(own_text(&task, "data").as_deref(), Some(r#""5""#));
}

/// A move of a one-way field back is Constants' veto, naming the values as
/// the core read them from t1's columns: a number and a boolean as they
/// are, and a date-time, which the layout converts to epoch milliseconds,
/// as the ISO 8601 text the table's API gives it in (D104).
async fn a_move_back_names_the_values_as_the_core_read_them(db: &mut Db, host: &Host<'_>) {
    db.update_as(
        host,
        "Task",
        "t1",
        json!({"due": 1_769_990_400_000_i64}),
        subject("bob"),
    )
    .await
    .expect("saved");
    for (patch, field, current, attempted, moved) in [
        (
            json!({"attempts": 1.5}),
            "attempts",
            json!(2),
            json!(1.5),
            "grows: an update may not move it from 2 to 1.5",
        ),
        (
            json!({"urgent": false}),
            "urgent",
            json!(true),
            json!(false),
            "turns true: an update may not move it from true to false",
        ),
        (
            json!({"due": 1_769_904_000_000_i64}),
            "due",
            json!("2026-02-02T00:00:00.000Z"),
            json!("2026-02-01T00:00:00.000Z"),
            "grows: an update may not move it from \"2026-02-02T00:00:00.000Z\" to \"2026-02-01T00:00:00.000Z\"",
        ),
    ] {
        let refused = refusal(
            db.update_as(host, "Task", "t1", patch, subject("bob"))
                .await,
        );
        assert_eq!(
            refused.message,
            format!("behavior Constants vetoes update of Task t1: Task t1's {field} only {moved}; only a caller with tasks.admin may move it back")
        );
        let details = refused.details.as_ref().expect("details");
        assert_eq!(details.get("vetoCode"), Some(&json!("one_way")));
        assert_eq!(
            details.get("vetoDetails").map(Value::to_string),
            Some(
                json!({"field": field, "direction": "up", "current": current, "attempted": attempted})
                    .to_string()
            )
        );
    }
}

/// carol, who reviews tasks.
fn reviewer() -> Caller {
    Caller::new("carol", ["tasks.review"])
}

/// An operation of t1's Approvals as a caller.
async fn approvals(
    db: &mut Db,
    host: &Host<'_>,
    operation: &str,
    params: Value,
    caller: Caller,
) -> Result<Value, Error> {
    db.operate(host, "Task", "t1", "Approvals", operation, params, caller)
        .await
}

/// t1's sign-offs as its sub-table holds them, in key order.
async fn sign_offs_of(db: &mut Db, host: &Host<'_>) -> Vec<SubRow> {
    db.sub_rows(host, "Task", "t1", "Approvals", "signOffs")
        .await
}

/// A sign-off of carol's as the sub-table holds it: its number, its state,
/// when it was given and when it was consumed.
fn carols(number: &str, state: &str, consumed: Option<i64>) -> Value {
    let mut values = object(json!({"state": state, "subject": "carol", "at": 1_001_000}));
    if let Some(at) = consumed {
        values.insert("consumedAt".into(), json!(at));
    }
    json!({"key": number, "values": values})
}

/// The creator, read from `createdBy`, signs off on no gate. A sign-off
/// inserts its row of the sub-table and moves the row's version, which the
/// pinned gate's names; then the rest of [`sign_offs_are_read_withdrawn_and_consumed`].
async fn sign_offs_live_in_the_sub_table(db: &mut Db, host: &Host<'_>, later: &Host<'_>) {
    let creator = Caller::new("alice", ["tasks.review"]);
    let refused = approvals(db, host, "signOff", json!({"state": "proving"}), creator).await;
    assert_eq!(veto_code(refused), Some(json!("creator_cannot_sign")));

    let before = read_task(db, host).await.version;
    let signed = approvals(db, host, "signOff", json!({"state": "proving"}), reviewer())
        .await
        .expect("signed");
    assert_eq!(
        signed,
        json!({"state": "proving", "subject": "carol", "at": 1_001_000, "signedBy": ["carol"], "count": 1})
    );
    let version = read_task(db, host).await.version;
    assert_eq!(version, before + 1);
    let params = json!({"state": "done", "version": before});
    let stale = refusal(approvals(db, host, "signOff", params, reviewer()).await);
    let details = stale.details.as_ref().expect("details");
    assert_eq!(details.get("vetoCode"), Some(&json!("stale")));
    assert_eq!(
        details.get("vetoDetails"),
        Some(&json!({"version": before, "current": version}))
    );
    let params = json!({"state": "done", "version": version});
    approvals(db, host, "signOff", params, reviewer())
        .await
        .expect("signed");
    assert_eq!(
        json!(sign_offs_of(db, host).await),
        json!([
            carols("0000000001", "proving", None),
            carols("0000000002", "done", None)
        ])
    );
    sign_offs_are_read_withdrawn_and_consumed(db, host, later).await;
}

/// `listSignOffs` writes nothing and leaves the version; a withdrawal
/// deletes its row, and the next sign-off takes the number after the
/// greatest; and an update of the proof, at `later`, consumes the done
/// gate's sign-off, whose resetOn names it, by an update of its row, and
/// keeps the proving gate's, whose resetOn is [].
async fn sign_offs_are_read_withdrawn_and_consumed(db: &mut Db, host: &Host<'_>, later: &Host<'_>) {
    let version = read_task(db, host).await.version;
    let listed = approvals(db, host, "listSignOffs", json!({}), reviewer())
        .await
        .expect("listed");
    assert_eq!(
        listed,
        json!({"items": [
            {"state": "proving", "subject": "carol", "at": 1_001_000},
            {"state": "done", "subject": "carol", "at": 1_001_000}
        ], "next": null})
    );
    assert_eq!(read_task(db, host).await.version, version);

    let params = json!({"state": "proving"});
    approvals(db, host, "withdrawSignOff", params.clone(), reviewer())
        .await
        .expect("withdrawn");
    assert_eq!(
        json!(sign_offs_of(db, host).await),
        json!([carols("0000000002", "done", None)])
    );
    approvals(db, host, "signOff", params, reviewer())
        .await
        .expect("signed");

    let patch = json!({"proof": "Screenshots"});
    db.update_as(later, "Task", "t1", patch, subject("bob"))
        .await
        .expect("saved");
    assert_eq!(
        json!(sign_offs_of(db, host).await),
        json!([
            carols("0000000002", "done", Some(1_002_000)),
            carols("0000000003", "proving", None)
        ])
    );
}

/// A create with no id of a UUID-keyed table gets a UUID's wire form, which
/// its column holds hyphenated; a type the layout lacks is the adapter's
/// internal refusal.
async fn a_create_with_no_id_gets_a_uuid_key_and_a_type_the_layout_lacks_is_internal(mut db: Db) {
    let (core, layout) = (common::core(), common::store_layout());
    let host = Host::new(&core, &layout);
    let key = db
        .create(&host, "Item", json!({"title": "Bolt"}), None)
        .await
        .expect("created");
    assert!(
        (1..=22).contains(&key.len()) && key.chars().all(|c| c.is_ascii_alphanumeric()),
        "{key}"
    );
    let ids = db.ids("item").await;
    assert_eq!(ids.len(), 1);
    assert_eq!(ids[0].len(), 36);
    let row = db
        .read(&host, "Item", &key)
        .await
        .expect("read")
        .expect("a row");
    assert_eq!(row.owned["status"]["status"], json!("draft"));

    let unknown = refusal(db.read(&host, "Invoice", "i1").await);
    assert_eq!(
        (unknown.code, unknown.status, unknown.class.as_str()),
        (Code::Internal, 500, "Error")
    );
    assert_eq!(
        unknown.message,
        "rules: the behaviors' layout has no type Invoice; it holds Booking, Held, Item, Loud, Order, Probe, Shout, Ticket, Timed"
    );
}

/// A soft-deletable table: a delete through the core stamps the live row in
/// place of deleting it, after which the core holds it not_found, and a row
/// another stamps deleted is not_found as well.
async fn soft_deletable_rows(mut db: Db) {
    let core = common::core();
    let layout = common::store_layout();
    let host = Host::new(&core, &layout).with_clock(|| 2_000_000);
    db.create(&host, "Ticket", json!({"title": "Leak"}), Some("t1"))
        .await
        .expect("created");
    db.delete(
        &host,
        "Ticket",
        "t1",
        Some(json!({"deleted_at": iso(2_000_000)})),
    )
    .await
    .expect("deleted");
    let stamped = db.stored("ticket", "t1").await.expect("the row stays");
    assert_eq!(
        (stamped.status.as_deref(), stamped.version),
        (Some("draft"), 2)
    );
    assert!(db
        .read(&host, "Ticket", "t1")
        .await
        .expect("read")
        .is_none());
    assert_eq!(
        code(db.transition(&host, "Ticket", "t1", "paid", alice()).await),
        Code::NotFound
    );
    assert_eq!(
        code(
            db.delete(
                &host,
                "Ticket",
                "t1",
                Some(json!({"deleted_at": iso(2_000_000)}))
            )
            .await
        ),
        Code::NotFound
    );

    db.create(&host, "Ticket", json!({"title": "Drip"}), Some("t2"))
        .await
        .expect("created");
    let postgres = db.postgres();
    let soft = format!(
        "UPDATE ticket SET deleted_at = {}, _version = _version + 1 WHERE id = {}",
        p(postgres, 1),
        p(postgres, 2)
    );
    assert_eq!(
        db.exec(&soft, &[Param::text(iso(2_000_000)), Param::text("t2")])
            .await,
        1
    );
    assert_eq!(
        code(db.transition(&host, "Ticket", "t2", "paid", alice()).await),
        Code::NotFound
    );
    assert_eq!(
        db.stored("ticket", "t2")
            .await
            .expect("the row stays")
            .status
            .as_deref(),
        Some("draft")
    );
    // A key a live row does not hold is a create's to take, the deleted row
    // included: a create probes every row.
    assert_eq!(
        code(
            db.create(&host, "Ticket", json!({"title": "Again"}), Some("t2"))
                .await
        ),
        Code::Conflict
    );
}

/// A rule across rows decides under its lock, and of two creates that each
/// take one room the second is refused; a create whose change set holds an
/// event of a table with no event queue is refused as internal with nothing
/// written (D104); one that arms a deadline writes its message; a prepared
/// create applies nothing.
async fn rules_across_rows_and_writes_taken_later(mut db: Db) {
    let core = common::core();
    let layout = common::store_layout();
    let host = Host::new(&core, &layout).with_clock(|| 3_000_000);
    // A create that decides under a lock prepares on a store that holds
    // its locks, which hold for the upsert that follows; one whose locks
    // are fenced could check its read only in a unit of its own.
    let prepared = db.prepare(&host, "Booking", json!({})).await;
    if db.postgres() {
        assert_eq!(prepared.expect("prepared"), Owned::new());
    } else {
        assert_eq!(
            refusal(prepared).message,
            "rules: an upsert of Booking binds what a create of the core gives the row, and that create reads under a lock this store holds only in a unit of its own; create the row with a create of its own"
        );
    }
    assert!(db.ids("booking").await.is_empty());

    db.create(&host, "Booking", json!({}), Some("b1"))
        .await
        .expect("created");
    let booked = refusal(db.create(&host, "Booking", json!({}), Some("b2")).await);
    assert_eq!(booked, Refusal::new(Code::Conflict, "room r1 is booked"));
    assert_eq!(db.ids("booking").await, ["b1"]);

    let loud = refusal(db.create(&host, "Loud", json!({}), Some("l1")).await);
    assert_eq!(
        loud,
        Refusal::internal("rules: create of Loud emits created of OneRoom on Loud l1, and Loud's table loud keeps no event queue in the behaviors' layout: a behavior whose declaration lists its events gives its table one (D104)")
    );
    assert!(db.ids("loud").await.is_empty());
    db.create(&host, "Timed", json!({}), Some("d1"))
        .await
        .expect("created");
    assert_eq!(
        db.messages("timed_deadline_queue", "d1").await,
        [("expire".to_owned(), 3_001_000, "ready".to_owned())]
    );

    let owned = db
        .prepare(&host, "Order", json!({"title": "Desk"}))
        .await
        .expect("prepared");
    assert_eq!(
        serde_json::to_value(owned).expect("json"),
        json!({"status": {"status": "draft", "enteredAt": 3_000_000}})
    );
    assert!(db.ids("order").await.is_empty());
}

/// Timed's deadline `expire` of a row, armed at 3_001_000 with `payload`.
fn expire(key: &str, payload: Value) -> Deadline {
    Deadline {
        key: key.into(),
        use_id: "OneRoom".into(),
        name: "expire".into(),
        at: 3_001_000,
        payload,
    }
}

/// The queue Timed's deadlines are armed in.
const TIMED_QUEUE: &str = "timed_deadline_queue";

/// A deadline (D103): a create arms its message; a run with a claim whose
/// token is not the message's runs nothing and leaves it claimed; one with
/// the message's claim runs it and spends the message in its commit, and
/// the same claim again finds it spent.
async fn a_deadline_runs_on_its_claim_and_a_lost_claim_runs_nothing(mut db: Db) {
    let core = common::core();
    let layout = common::store_layout();
    let host = Host::new(&core, &layout).with_clock(|| 3_000_000);
    db.create(&host, "Timed", json!({}), Some("d1"))
        .await
        .expect("created");
    let claim = db.claim(TIMED_QUEUE, "d1").await;
    let stranger = Claim {
        token: if db.postgres() {
            "00000000-0000-4000-8000-000000000000".into()
        } else {
            "0".into()
        },
        ..claim.clone()
    };
    let lost = db
        .run_deadline(&host, "Timed", &expire("d1", Value::Null), Some(&stranger))
        .await
        .expect("ran nothing");
    assert!(matches!(lost, DeadlineRun::ClaimLost), "{lost:?}");
    assert_eq!(
        db.messages(TIMED_QUEUE, "d1").await,
        [("expire".to_owned(), 3_001_000, "claimed".to_owned())]
    );
    let ran = db
        .run_deadline(&host, "Timed", &expire("d1", Value::Null), Some(&claim))
        .await
        .expect("ran");
    let DeadlineRun::Ran(executed) = ran else {
        panic!("not run: {ran:?}");
    };
    assert_eq!(executed.attempts, 1);
    assert!(db.messages(TIMED_QUEUE, "d1").await.is_empty());
    let again = db
        .run_deadline(&host, "Timed", &expire("d1", Value::Null), Some(&claim))
        .await
        .expect("ran nothing");
    assert!(matches!(again, DeadlineRun::ClaimLost), "{again:?}");
}

/// A deadline that arms itself again survives the spend of the one it ran,
/// armed a second after the time it ran at, not the host's lagging clock's;
/// without a claim a deadline runs only while it is armed at its time; a
/// row a raw SQL delete removed leaves its message, which a run spends and
/// reports gone; and a delete through the core deletes the row's messages
/// (D103).
async fn a_deadline_armed_again_survives_its_spend_and_a_rows_go_with_it(mut db: Db) {
    let core = common::core();
    let layout = common::store_layout();
    let host = Host::new(&core, &layout).with_clock(|| 3_000_000);
    db.create(&host, "Timed", json!({}), Some("d2"))
        .await
        .expect("created");
    let claim = db.claim(TIMED_QUEUE, "d2").await;
    db.run_deadline(
        &host,
        "Timed",
        &expire("d2", json!({"again": true})),
        Some(&claim),
    )
    .await
    .expect("ran");
    assert_eq!(
        db.messages(TIMED_QUEUE, "d2").await,
        [("expire".to_owned(), 3_002_000, "ready".to_owned())]
    );
    let refused = refusal(
        db.run_deadline(&host, "Timed", &expire("d2", Value::Null), None)
            .await,
    );
    assert_eq!(
        (refused.code, refused.message.as_str()),
        (
            Code::NotFound,
            "Timed d2 has no deadline OneRoom.expire armed at 3001000"
        )
    );

    db.exec("DELETE FROM timed WHERE id = 'd2'", &[]).await;
    let claim = db.claim(TIMED_QUEUE, "d2").await;
    let rearmed = Deadline {
        at: 3_002_000,
        ..expire("d2", Value::Null)
    };
    let gone = db
        .run_deadline(&host, "Timed", &rearmed, Some(&claim))
        .await
        .expect("ran nothing");
    assert!(
        matches!(&gone, DeadlineRun::Gone(refusal) if refusal.code == Code::NotFound),
        "{gone:?}"
    );
    assert!(db.messages(TIMED_QUEUE, "d2").await.is_empty());

    db.create(&host, "Timed", json!({}), Some("d3"))
        .await
        .expect("created");
    db.delete(&host, "Timed", "d3", None)
        .await
        .expect("deleted");
    assert!(db.messages(TIMED_QUEUE, "d3").await.is_empty());
}

/// An unclaimed run must match the payload as well as the deadline's time.
/// Refusing a stale snapshot leaves the current message available to run.
async fn a_stale_payload_cannot_spend_the_current_deadline(mut db: Db) {
    let core = common::core();
    let layout = common::store_layout();
    let host = Host::new(&core, &layout).with_clock(|| 3_000_000);
    db.create(&host, "Timed", json!({}), Some("d4"))
        .await
        .expect("created");
    let stale = db
        .run_deadline(&host, "Timed", &expire("d4", json!({"again":true})), None)
        .await;
    assert_eq!(refusal(stale).code, Code::NotFound);
    let current = db
        .run_deadline(&host, "Timed", &expire("d4", Value::Null), None)
        .await
        .expect("ran");
    assert!(matches!(current, DeadlineRun::Ran(_)));
    assert!(db.messages(TIMED_QUEUE, "d4").await.is_empty());
}

/// The queue Held's deadlines are armed in.
const HELD_QUEUE: &str = "held_deadline_queue";

/// A fire a guard vetoes (D103): with a claim, the run releases the claimed
/// message, ready again and due in a minute, the claim's attempt given
/// back and its token gone, and leaves the deadline's sub-table row
/// pending, as it was; a second release of the same claim finds it lost.
/// Hold, the tests' toy, vetoes every fireTimer of Held's Timers.
async fn a_vetoed_fire_is_released_counting_no_attempt(mut db: Db) {
    let core = common::core();
    let layout = common::store_layout();
    let host = Host::new(&core, &layout).with_clock(|| 3_000_000);
    db.create(&host, "Held", json!({}), Some("h1"))
        .await
        .expect("created");
    let pending = db
        .sub_rows(&host, "Held", "h1", "Timers", "deadlines")
        .await;
    assert_eq!(pending.len(), 1, "{pending:?}");
    assert_eq!(pending[0].values.get("fired"), Some(&json!(false)));
    let before = db.queued(HELD_QUEUE, "h1").await;
    assert_eq!(before.len(), 1, "{before:?}");
    let claim = db.claim(HELD_QUEUE, "h1").await;
    let expire = Deadline {
        key: "h1".into(),
        use_id: "Timers".into(),
        name: "expire".into(),
        at: 3_001_000,
        payload: Value::Null,
    };
    let run = db
        .run_deadline(&host, "Held", &expire, Some(&claim))
        .await
        .expect("ran nothing");
    assert_eq!((run.ran(), run.why()), (false, "vetoed"));
    let DeadlineRun::Vetoed(veto) = &run else {
        panic!("not released: {run:?}");
    };
    assert_eq!(
        (veto.code, veto.status, veto.class.as_str()),
        (Code::Vetoed, 409, "BehaviorVetoError")
    );
    let details = veto.details.as_ref().expect("the veto's details");
    assert_eq!(
        (details.get("behavior"), details.get("vetoCode")),
        (Some(&json!("Hold")), Some(&json!("held")))
    );
    let released = db.queued(HELD_QUEUE, "h1").await;
    let [message] = released.as_slice() else {
        panic!("one message: {released:?}");
    };
    assert_eq!(
        (message.state.as_str(), message.attempts, message.token),
        ("ready", before[0].attempts, false)
    );
    assert!(
        (59.0..=61.0).contains(&message.due_in),
        "due in {}s",
        message.due_in
    );
    assert_eq!(
        db.sub_rows(&host, "Held", "h1", "Timers", "deadlines")
            .await,
        pending
    );
    let again = db
        .run_deadline(&host, "Held", &expire, Some(&claim))
        .await
        .expect("ran nothing");
    assert!(matches!(again, DeadlineRun::ClaimLost), "{again:?}");
}

/// Probe rows' keys, in their columns' hyphenated form.
const P1: &str = "00000000-0000-4000-8000-0000000000a1";
const P2: &str = "00000000-0000-4000-8000-0000000000a2";
const P3: &str = "00000000-0000-4000-8000-0000000000a3";
const P4: &str = "00000000-0000-4000-8000-0000000000a4";

/// A UUID an own column holds, hyphenated, and its wire form.
const OWNER: (&str, &str) = (
    "db360f43-5530-c407-56da-9cd8e0c971dd",
    "6fe1XoZ0UJpMNNdUOSMC2X",
);

/// The change Echo heard last on a Probe row, as the core got it.
async fn echoed(db: &mut Db, host: &Host<'_>, key: &str) -> Value {
    let row = db
        .read(host, "Probe", key)
        .await
        .expect("read")
        .expect("a row");
    let mark = row.owned["Echo"]["heard"]
        .as_str()
        .expect("a mark")
        .to_owned();
    serde_json::from_str(&mark).expect("the mark is JSON")
}

/// Inserts Probe's row P1 with SQL, past the adapter, in the database's
/// session time zone of +05:30 on Postgres, and answers the one message
/// the trigger wrote, an insert, whose image holds the offset there.
async fn insert_raw(db: &mut Db) -> Written {
    let postgres = db.postgres();
    if postgres {
        db.exec("SET TIME ZONE 'Asia/Kolkata'", &[]).await;
    }
    let insert = format!(
        "INSERT INTO probe (id, title, due, owner_id, done, data) VALUES ({}, 'Desk', {}, {}, {}, {})",
        p(postgres, 1),
        p(postgres, 2),
        p(postgres, 3),
        if postgres { "true" } else { "1" },
        p(postgres, 4)
    );
    let values = [
        Param::text(P1),
        Param::text(iso(1234)),
        Param::text(OWNER.0),
        Param::text(r#"{"a":1}"#),
    ];
    assert_eq!(db.exec(&insert, &values).await, 1);
    let mut written = db.written(P1).await;
    assert_eq!(written.len(), 1, "one message: {written:?}");
    let message = written.remove(0);
    assert_eq!(
        (
            message.write.as_str(),
            message.state.as_str(),
            message.before.as_deref()
        ),
        ("insert", "ready", None)
    );
    if postgres {
        let after = message.after.as_deref().unwrap_or_default();
        assert!(after.contains("+05:30"), "{after}");
    }
    message
}

/// After P1's insert ran, its message is spent, and Echo's mark is a write
/// of its own, which the trigger wrote and whose run writes nothing more.
async fn its_own_write_writes_nothing_more(db: &mut Db, host: &Host<'_>) {
    let written = db.written(P1).await;
    let [marked] = written.as_slice() else {
        panic!("one message: {written:?}");
    };
    assert_eq!(marked.write, "update");
    let version = db
        .read(host, "Probe", P1)
        .await
        .expect("read")
        .expect("a row")
        .version;
    let claim = db.claim_change(&marked.id).await;
    let ChangeRun::Ran(executed) = db
        .run_change(host, &marked.change(db.postgres()), Some(&claim))
        .await
        .expect("ran")
    else {
        panic!("not run");
    };
    assert!(executed.changes.rows.is_empty(), "{executed:?}");
    assert!(db.written(P1).await.is_empty());
    let after = db.read(host, "Probe", P1).await.expect("read");
    assert_eq!(after.map(|row| row.version), Some(version));
}

/// A raw SQL insert is heard (D103): the table's trigger writes a message
/// of its change queue, its image the JSON its dialect writes (Postgres a
/// timestamp with the session's offset, SQLite a boolean 1 and JSON as
/// text); a worker's run of it on its claim hands the core the row's own
/// fields converted as a row read converts them, Timers arms the create
/// deadline from the write's time, and the message is spent in the same
/// commit. The write the run made is heard in turn and writes nothing more;
/// the first claim again finds its message gone.
async fn a_raw_write_is_heard_through_the_change_queue_its_images_converted_as_its_dialect_wrote_them(
    mut db: Db,
) {
    let core = common::core();
    let layout = common::store_layout();
    let host = Host::new(&core, &layout).with_clock(|| 9_000_000);
    let postgres = db.postgres();
    let message = insert_raw(&mut db).await;
    let at = message.at;
    let claim = db.claim_change(&message.id).await;
    let change = message.change(postgres);
    let run = db
        .run_change(&host, &change, Some(&claim))
        .await
        .expect("ran");
    assert_eq!((run.ran(), run.why()), (true, ""));
    assert_eq!(
        echoed(&mut db, &host, P1).await,
        json!({
            "write": "insert",
            "at": at,
            "after": {"own": {"title": "Desk", "due": 1234, "ownerId": OWNER.1, "done": true, "data": {"a": 1}}, "owned": {}}
        })
    );
    assert_eq!(
        db.messages("probe_deadline_queue", P1).await,
        [("expire".to_owned(), at + 1000, "ready".to_owned())]
    );
    its_own_write_writes_nothing_more(&mut db, &host).await;
    let lost = db
        .run_change(&host, &change, Some(&claim))
        .await
        .expect("ran nothing");
    assert!(matches!(lost, ChangeRun::ClaimLost), "{lost:?}");
    assert_eq!(lost.why(), "claim lost");
}

/// A change of a row that is gone (D103): a soft-deleted row's deadlines
/// go and its sub-table rows stay, a row deleted for good loses both, and
/// a row a change names as deleted that is still there keeps everything.
async fn a_change_of_a_row_that_is_gone_clears_its_deadlines_and_a_soft_deleted_row_keeps_its_sub_table_rows(
    mut db: Db,
) {
    let core = common::core();
    let layout = common::store_layout();
    let host = Host::new(&core, &layout).with_clock(|| 9_000_000);
    let postgres = db.postgres();
    db.create(&host, "Probe", json!({"title": "Desk"}), Some(P2))
        .await
        .expect("created");
    assert_eq!(
        db.messages("probe_deadline_queue", P2).await,
        [("expire".to_owned(), 9_001_000, "ready".to_owned())]
    );
    let soft = format!(
        "UPDATE probe SET deleted_at = {} WHERE id = {}",
        p(postgres, 1),
        p(postgres, 2)
    );
    db.exec(&soft, &[Param::text(iso(9_100_000)), Param::text(P2)])
        .await;
    let change = |write: &str, key: &str| TableChange {
        key: key.into(),
        write: write.into(),
        at: 9_200_000,
        before: Value::Null,
        after: Value::Null,
    };
    let ChangeRun::Ran(executed) = db
        .run_change(&host, &change("update", P2), None)
        .await
        .expect("ran")
    else {
        panic!("not run");
    };
    let key = executed.key.clone().expect("the row's key");
    assert_eq!(
        serde_json::to_value(&executed.changes.rows).expect("json"),
        json!([{"kind": "gone", "type": "Probe", "key": key}])
    );
    assert!(db.messages("probe_deadline_queue", P2).await.is_empty());
    assert_eq!(
        db.sub_rows(&host, "Probe", P2, "Timers", "deadlines")
            .await
            .len(),
        1
    );

    // Deleted for good, its trigger's message runs: its sub-table rows go
    // too, which SQLite keeps without its foreign keys enforced.
    db.exec(
        &format!("DELETE FROM probe WHERE id = {}", p(postgres, 1)),
        &[Param::text(P2)],
    )
    .await;
    let written = db.written(P2).await;
    let deleted = written
        .iter()
        .find(|message| message.write == "delete")
        .expect("the delete's message");
    db.run_change(&host, &deleted.change(postgres), None)
        .await
        .expect("ran");
    assert!(db
        .sub_rows(&host, "Probe", P2, "Timers", "deadlines")
        .await
        .is_empty());

    // A row that is there keeps its deadlines and sub-table rows whatever
    // a change names.
    db.create(&host, "Probe", json!({"title": "Lamp"}), Some(P3))
        .await
        .expect("created");
    let ChangeRun::Ran(executed) = db
        .run_change(&host, &change("delete", P3), None)
        .await
        .expect("ran")
    else {
        panic!("not run");
    };
    assert!(
        !executed
            .changes
            .rows
            .iter()
            .any(|write| matches!(write, superschematic_rules::RowWrite::Gone { .. })),
        "{executed:?}"
    );
    assert_eq!(db.messages("probe_deadline_queue", P3).await.len(), 1);
    assert_eq!(
        db.sub_rows(&host, "Probe", P3, "Timers", "deadlines")
            .await
            .len(),
        1
    );
}

/// A change that concerns more rows than one command judges (#1315): its
/// claim's unit puts the message back, ready, with where it left off, and
/// the claim that takes it goes on from there and spends it. Without a
/// claim every command of it runs in the call.
async fn a_change_of_many_rows_goes_on_from_where_its_last_command_left_off(mut db: Db) {
    let core = common::core();
    let mut layout = common::store_layout();
    if let Some(probe) = layout.types.get_mut("Probe") {
        probe
            .spec
            .uses
            .push(superschematic_rules::UseSpec::on_type("Crowd", json!({})));
        probe.spec.heard_by = vec!["Probe".into()];
        let mut crowd = probe.uses[0].clone();
        crowd.id = "Crowd".into();
        crowd.behavior = "Crowd".into();
        crowd.member = "crowd".into();
        crowd.fields.clear();
        probe.uses.push(crowd);
    }
    let host = Host::new(&core, &layout).with_clock(|| 9_000_000);
    let postgres = db.postgres();
    db.create(&host, "Probe", json!({"title": "Desk"}), Some(P1))
        .await
        .expect("created");
    let message = db.written(P1).await.remove(0);
    let claim = db.claim_change(&message.id).await;
    let ChangeRun::Ran(first) = db
        .run_change(&host, &message.change(postgres), Some(&claim))
        .await
        .expect("ran")
    else {
        panic!("not run");
    };
    let resume = json!({"type": 0, "use": 2, "after": "100"});
    assert_eq!(first.result, json!({ "resume": resume }));

    let back = db.written(P1).await;
    let back = back
        .iter()
        .find(|written| written.id == message.id)
        .expect("the message is there");
    assert_eq!(back.state, "ready");
    let image: Value =
        serde_json::from_str(back.after.as_deref().expect("an image")).expect("an image of JSON");
    assert_eq!(image["$resume"], resume);
    let claim = db.claim_change(&back.id).await;
    let ChangeRun::Ran(last) = db
        .run_change(&host, &back.change(postgres), Some(&claim))
        .await
        .expect("ran")
    else {
        panic!("not run");
    };
    assert_eq!(last.result, Value::Null);
    assert_eq!(db.change_state(&back.id).await, None);

    let ChangeRun::Ran(whole) = db
        .run_change(&host, &message.change(postgres), None)
        .await
        .expect("ran")
    else {
        panic!("not run");
    };
    assert_eq!(whole.result, Value::Null);
}

/// A change the adapter refuses rolls its transaction back and leaves its
/// message claimed, for the claim loop to fail and retry (D103).
async fn a_refused_change_leaves_its_message_claimed(mut db: Db) {
    let core = common::core();
    let layout = common::store_layout();
    let host = Host::new(&core, &layout).with_clock(|| 9_000_000);
    db.create(&host, "Probe", json!({"title": "Desk"}), Some(P4))
        .await
        .expect("created");
    let written = db.written(P4).await;
    let [message] = written.as_slice() else {
        panic!("one message: {written:?}");
    };
    let claim = db.claim_change(&message.id).await;
    let tampered = TableChange {
        write: "upsert".into(),
        ..message.change(db.postgres())
    };
    let refused = refusal(db.run_change(&host, &tampered, Some(&claim)).await);
    assert_eq!(refused.code, superschematic_rules::Code::Internal);
    assert!(
        refused
            .message
            .ends_with("is a write of upsert, which is no insert, update or delete"),
        "{}",
        refused.message
    );
    assert_eq!(
        db.change_state(&message.id).await,
        Some(("claimed".to_owned(), true))
    );
}

on_each_dialect!(
    a_raw_write_is_heard_through_the_change_queue_its_images_converted_as_its_dialect_wrote_them
);
on_each_dialect!(a_change_of_a_row_that_is_gone_clears_its_deadlines_and_a_soft_deleted_row_keeps_its_sub_table_rows);
on_each_dialect!(a_change_of_many_rows_goes_on_from_where_its_last_command_left_off);
on_each_dialect!(a_refused_change_leaves_its_message_claimed);
on_each_dialect!(a_deadline_runs_on_its_claim_and_a_lost_claim_runs_nothing);
on_each_dialect!(a_deadline_armed_again_survives_its_spend_and_a_rows_go_with_it);
on_each_dialect!(a_stale_payload_cannot_spend_the_current_deadline);
on_each_dialect!(a_vetoed_fire_is_released_counting_no_attempt);

// ---- a behavior's own events (D104) ----

/// The event Shout's create of s1 emits, at `at`.
fn hello(at: i64) -> QueuedEvent {
    said("s1", at, "hello")
}

/// An event `said` of Shout's row `key`, at `at`, of `word`.
fn said(key: &str, at: i64, word: &str) -> QueuedEvent {
    QueuedEvent {
        key: key.into(),
        use_id: "Shout".into(),
        kind: "said".into(),
        at,
        payload: json!({ "word": word }),
    }
}

/// Runs Shout's say of `words` on a row as alice at the host's time.
async fn say(db: &mut Db, host: &Host<'_>, key: &str, words: &[&str]) -> Result<Value, Error> {
    db.operate(
        host,
        "Shout",
        key,
        "Shout",
        "say",
        json!({ "words": words }),
        alice(),
    )
    .await
}

/// A create's event is a message of its table's event queue, written in
/// the command's unit with the command's time and its payload, ready for a
/// worker to claim; a delete of the row leaves it there, for the app may
/// still need to hear it.
async fn an_event_is_written_to_its_rows_tables_event_queue_in_the_commands_unit_with_the_commands_time_and_its_payload_and_stays_when_the_row_is_deleted(
    mut db: Db,
) {
    let core = common::core();
    let layout = common::store_layout();
    let host = Host::new(&core, &layout).with_clock(|| 1_000);
    db.create(&host, "Shout", json!({}), Some("s1"))
        .await
        .expect("created");
    assert_eq!(db.events(&host, "Shout").await, [hello(1_000)]);
    assert_eq!(
        db.event_states("shout_event_queue", "s1").await,
        [("said".to_owned(), "ready".to_owned())]
    );
    let later = Host::new(&core, &layout).with_clock(|| 2_000);
    let deleted: Result<(), Error> = in_transaction!(
        &mut db,
        |tx| superschematic_rules_adapter::sqlite::run_delete(
            &later,
            &tx,
            "Shout",
            "s1",
            alice(),
            &ExecuteOptions::default()
        ),
        superschematic_rules_adapter::postgres::run_delete(
            &later,
            &tx,
            "Shout",
            "s1",
            alice(),
            &ExecuteOptions::default()
        )
        .await
    );
    deleted.expect("deleted");
    assert!(db.ids("shout").await.is_empty());
    assert_eq!(db.events(&host, "Shout").await, [hello(1_000)]);
}

/// A command the core or the adapter refuses writes no event: a create of
/// a key the table holds, an operation on a row that is not there. A
/// command whose row moved writes the event of the run that applies alone
/// (the crate's own tests move the row under a command).
async fn a_refused_or_moved_command_writes_no_event(mut db: Db) {
    let core = common::core();
    let layout = common::store_layout();
    let host = Host::new(&core, &layout).with_clock(|| 1_000);
    db.create(&host, "Shout", json!({}), Some("s1"))
        .await
        .expect("created");
    assert_eq!(
        code(db.create(&host, "Shout", json!({}), Some("s1")).await),
        Code::Conflict
    );
    assert_eq!(
        code(say(&mut db, &host, "s9", &["lost"]).await),
        Code::NotFound
    );
    assert_eq!(db.events(&host, "Shout").await, [hello(1_000)]);
}

/// A change set whose event is of a table the layout gives no event queue
/// is refused as internal, naming the command, the table and the use, and
/// nothing of it is written.
async fn a_change_set_with_an_event_on_a_table_with_no_event_queue_is_refused_as_internal_naming_the_table_and_the_use(
    mut db: Db,
) {
    let core = common::core();
    let layout = common::store_layout();
    let host = Host::new(&core, &layout).with_clock(|| 1_000);
    let refused = refusal(db.create(&host, "Loud", json!({}), Some("l1")).await);
    assert_eq!(
        refused,
        Refusal::internal("rules: create of Loud emits created of OneRoom on Loud l1, and Loud's table loud keeps no event queue in the behaviors' layout: a behavior whose declaration lists its events gives its table one (D104)")
    );
    assert!(db.ids("loud").await.is_empty());
}

/// A worker's claim of an event's message is spent in the transaction its
/// handler runs in: rolled back, the message stays claimed; committed, it
/// is gone, and the same claim again, or a claim whose token is not the
/// message's, spends nothing. Without a claim nothing is spent.
async fn spend_event_spends_a_claimed_message_and_a_lost_claim_spends_nothing(mut db: Db) {
    let core = common::core();
    let layout = common::store_layout();
    let host = Host::new(&core, &layout).with_clock(|| 1_000);
    db.create(&host, "Shout", json!({}), Some("s1"))
        .await
        .expect("created");
    let claim = db.claim("shout_event_queue", "s1").await;
    let stolen = Claim {
        token: if db.postgres() {
            "00000000-0000-4000-8000-000000000000".into()
        } else {
            "not-the-token".into()
        },
        ..claim.clone()
    };
    assert_eq!(
        db.spend_event(&host, "Shout", Some(&stolen), true).await,
        EventRun::ClaimLost
    );
    assert_eq!(
        db.spend_event(&host, "Shout", Some(&claim), false).await,
        EventRun::Spent
    );
    assert_eq!(
        db.event_states("shout_event_queue", "s1").await,
        [("said".to_owned(), "claimed".to_owned())],
        "a spend rolled back with its handler leaves the message claimed"
    );
    assert_eq!(
        db.spend_event(&host, "Shout", None, true).await,
        EventRun::Spent
    );
    assert_eq!(
        db.event_states("shout_event_queue", "s1").await.len(),
        1,
        "without a claim nothing is spent"
    );
    let spent = db.spend_event(&host, "Shout", Some(&claim), true).await;
    assert_eq!(
        (spent, spent.ran(), spent.why()),
        (EventRun::Spent, true, "")
    );
    assert!(db.event_states("shout_event_queue", "s1").await.is_empty());
    let again = db.spend_event(&host, "Shout", Some(&claim), true).await;
    assert_eq!(
        (again, again.ran(), again.why()),
        (EventRun::ClaimLost, false, "claim lost")
    );
}

/// One row's events come back in the order the core wrote them, one
/// command's several among them, each with its command's time; another
/// row's beside them.
async fn read_queued_events_reads_one_rows_events_in_the_order_written(mut db: Db) {
    let core = common::core();
    let layout = common::store_layout();
    let host = Host::new(&core, &layout).with_clock(|| 1_000);
    db.create(&host, "Shout", json!({}), Some("s1"))
        .await
        .expect("created");
    let later = Host::new(&core, &layout).with_clock(|| 2_000);
    say(&mut db, &later, "s1", &["one", "two", "three"])
        .await
        .expect("said");
    let latest = Host::new(&core, &layout).with_clock(|| 3_000);
    db.create(&latest, "Shout", json!({}), Some("s2"))
        .await
        .expect("created");
    say(&mut db, &latest, "s1", &["four"]).await.expect("said");
    assert_eq!(
        db.events(&host, "Shout").await,
        [
            hello(1_000),
            said("s1", 2_000, "one"),
            said("s1", 2_000, "two"),
            said("s1", 2_000, "three"),
            said("s2", 3_000, "hello"),
            said("s1", 3_000, "four"),
        ]
    );
}

/// Of two creates that each take one room, in transactions of their own on
/// two connections to one SQLite file, the second waits for the first and
/// reads its row: each transaction begins IMMEDIATE, as the store asks, so
/// the second's BEGIN waits for the one writer the first holds.
#[cfg(feature = "sqlite")]
#[test]
fn two_commands_that_take_one_lock_on_sqlite_write_one_row() {
    use rusqlite::TransactionBehavior::Immediate;

    let file = std::sync::Arc::new(common::SqliteFile::new());
    let mut conn = file.open();
    for ddl in common::store_ddl(false) {
        conn.execute_batch(&ddl).expect("the table is made");
    }
    let booking = |conn: &rusqlite::Connection, id: &str| {
        let (core, layout) = (common::core(), common::store_layout());
        let host = Host::new(&core, &layout);
        let options = CreateOptions {
            id: Some(id.into()),
            ..CreateOptions::default()
        };
        superschematic_rules_adapter::sqlite::run_create(
            &host,
            conn,
            "Booking",
            Map::new(),
            alice(),
            &options,
        )
    };
    let first = conn
        .transaction_with_behavior(Immediate)
        .expect("a transaction");
    booking(&first, "b1").expect("created");
    let (ran, done) = std::sync::mpsc::channel();
    let second = std::thread::spawn({
        let file = file.clone();
        move || {
            let mut conn = file.open();
            let tx = conn
                .transaction_with_behavior(Immediate)
                .expect("a transaction");
            let outcome = booking(&tx, "b2");
            let _ = ran.send(());
            outcome
        }
    });
    assert!(
        done.recv_timeout(std::time::Duration::from_millis(300))
            .is_err(),
        "the second command ran past the writer the first holds"
    );
    first.commit().expect("the first commits");
    let booked = refusal(second.join().expect("the second finishes"));
    assert_eq!(booked, Refusal::new(Code::Conflict, "room r1 is booked"));
    let ids: Vec<String> = conn
        .prepare("SELECT id FROM booking ORDER BY id")
        .expect("the read prepares")
        .query_map([], |row| row.get(0))
        .expect("the read runs")
        .collect::<Result<_, _>>()
        .expect("the ids read");
    assert_eq!(ids, ["b1"]);
}

/// On Postgres a rule's lock is the transaction's advisory lock, which no
/// other connection takes until the transaction ends.
#[cfg(feature = "postgres")]
#[tokio::test]
async fn a_rules_lock_on_postgres_is_held_until_the_transaction_ends() {
    let Some(url) = common::pg::dsn(
        "set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the behaviors' adapter on Postgres",
    ) else {
        return;
    };
    common::pg::on_schema(url, |schema| async move {
        let mut client = schema.client().await;
        for ddl in common::store_ddl(true) {
            client.batch_execute(&ddl).await.expect("the table is made");
        }
        let other = schema.client().await;
        let core = common::core();
        let room = common::room();
        let layout = common::store_layout_in(&room);
        let host = Host::new(&core, &layout);
        let tx = client.transaction().await.expect("a transaction");
        let options = CreateOptions {
            id: Some("b1".into()),
            ..CreateOptions::default()
        };
        superschematic_rules_adapter::postgres::run_create(
            &host,
            &tx,
            "Booking",
            Map::new(),
            alice(),
            &options,
        )
        .await
        .expect("created");
        let take = "SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))";
        let taken: bool = other.query_one(take, &[&room]).await.expect("tried").get(0);
        assert!(
            !taken,
            "another connection took the lock the transaction holds"
        );
        tx.commit().await.expect("committed");
        let taken: bool = other.query_one(take, &[&room]).await.expect("tried").get(0);
        assert!(taken, "the lock outlived its transaction");
    })
    .await;
}

/// The caller's preconditions (D104), each use's entry by its use id.
fn presenting(preconditions: Value) -> ExecuteOptions {
    ExecuteOptions {
        preconditions: object(preconditions),
        ..ExecuteOptions::default()
    }
}

/// Lease's token presented as its precondition.
fn token(token: i64) -> ExecuteOptions {
    presenting(json!({"Lease": {"token": token}}))
}

/// wren, a worker.
fn wren() -> Caller {
    Caller::new("wren", Vec::<String>::new())
}

/// otto, another.
fn otto() -> Caller {
    Caller::new("otto", Vec::<String>::new())
}

/// A refusal's veto code, `None` for none.
fn vetoed_as<T: std::fmt::Debug>(result: Result<T, Error>) -> Option<Value> {
    refusal(result)
        .details
        .and_then(|details| details.get("vetoCode").cloned())
}

/// The commands of j1, a row of [`common::job_table`], on a core and its
/// layout.
struct Jobs<'a> {
    core: &'a superschematic_rules::Core,
    layout: &'a Layout,
}

impl Jobs<'_> {
    /// The host at a time.
    fn at(&self, at: i64) -> Host<'_> {
        Host::new(self.core, self.layout).with_clock(move || at)
    }

    /// An operation of a use of j1, `(use, operation)`, as a caller,
    /// presenting the options' preconditions, at a time.
    async fn run(
        &self,
        db: &mut Db,
        at: i64,
        (use_id, operation): (&str, &str),
        params: Value,
        caller: Caller,
        options: &ExecuteOptions,
    ) -> Result<Value, Error> {
        let host = self.at(at);
        db.operate_with(
            &host, "Job", "j1", use_id, operation, params, caller, options,
        )
        .await
    }

    /// j1 as the core reads it.
    async fn row(&self, db: &mut Db) -> Row {
        db.read(&self.at(0), "Job", "j1")
            .await
            .expect("read")
            .expect("a row")
    }

    /// j1's rows of a use's sub-table.
    async fn sub_rows(&self, db: &mut Db, use_id: &str, table: &str) -> Vec<SubRow> {
        db.sub_rows(&self.at(0), "Job", "j1", use_id, table).await
    }
}

/// Job (D104), Lease and Retries implemented beside a Workflow: the
/// adapter needs nothing of either behavior's own. A create reads back its
/// owned whole numbers as JSON numbers and its JSON as it was; then
/// [`a_lease_is_acquired_directed_and_renewed`],
/// [`an_attempt_and_a_holder_are_read_by_their_columns`],
/// [`a_write_presents_the_token_and_a_release_clears_the_expiry`] and
/// [`a_lapsed_lease_is_taken_again_and_a_delete_presents_the_token`].
async fn a_leased_row_keeps_its_token_its_sub_tables_and_its_deadline_and_a_write_presents_the_token(
    mut db: Db,
) {
    let postgres = db.postgres();
    for ddl in common::job_ddl(postgres) {
        db.exec(&ddl, &[]).await;
    }
    let core = common::core();
    let layout = Layout::new([common::job_table()]);
    let jobs = Jobs {
        core: &core,
        layout: &layout,
    };
    let created = json!({"title": "Build", "revision": 1});
    db.create(&jobs.at(1_000_000), "Job", created, Some("j1"))
        .await
        .expect("created");
    let row = jobs.row(&mut db).await;
    assert_eq!(
        json!(row.owned),
        json!({
            "Lease": {"token": 0, "expiries": 0},
            "Retries": {"total": 0, "classAttempts": {"timeout": 0, "rejected": 0}, "exhausted": false, "stuck": false, "keyedBy": "1"},
            "status": {"status": "queued", "enteredAt": 1_000_000}
        })
    );
    assert_eq!(row.own.get("revision"), Some(&json!(1)));
    a_lease_is_acquired_directed_and_renewed(&mut db, &jobs).await;
    an_attempt_and_a_holder_are_read_by_their_columns(&mut db, &jobs).await;
    a_write_presents_the_token_and_a_release_clears_the_expiry(&mut db, &jobs).await;
    a_lapsed_lease_is_taken_again_and_a_delete_presents_the_token(&mut db, &jobs).await;
}

/// An acquire writes Lease's owned timestamps and arms its expiry in the
/// table's deadline queue; a directive is a row of its sub-table, its
/// whole number, its JSON and its timestamp read back as the core wrote
/// them; and a heartbeat presenting the token through the options moves
/// the expiry, its message cleared and armed again in one change set, one
/// live message, while one presenting none is refused.
async fn a_lease_is_acquired_directed_and_renewed(db: &mut Db, jobs: &Jobs<'_>) {
    let (none, one) = (ExecuteOptions::default(), token(1));
    let acquire = ("Lease", "acquire");
    let acquired = jobs
        .run(db, 1_000_000, acquire, json!({}), wren(), &none)
        .await;
    assert_eq!(
        acquired.expect("acquired"),
        json!({"token": 1, "expiresAt": 1_060_000, "heartbeatMs": 20_000})
    );
    assert_eq!(
        db.messages("job_deadline_queue", "j1").await,
        [("expire".to_owned(), 1_060_000, "ready".to_owned())]
    );
    let overrides = Caller::new("otto", ["jobs.override"]);
    let params = json!({"name": "rebase", "data": {"to": "main"}});
    let sent = jobs.run(db, 1_001_000, ("Lease", "direct"), params, overrides, &none);
    assert_eq!(sent.await.expect("sent"), json!({"id": 1, "created": true}));
    assert_eq!(
        json!(jobs.sub_rows(db, "Lease", "directives").await),
        json!([{"key": "0000000001", "values": {"token": 1, "name": "rebase", "data": {"to": "main"}, "sentBy": "otto", "sentAt": 1_001_000}}])
    );
    let heartbeat = ("Lease", "heartbeat");
    let beat = jobs.run(db, 1_010_000, heartbeat, json!({}), wren(), &one);
    assert_eq!(beat.await.expect("renewed")["expiresAt"], json!(1_070_000));
    assert_eq!(
        db.messages("job_deadline_queue", "j1").await,
        [("expire".to_owned(), 1_070_000, "ready".to_owned())]
    );
    let bare = jobs.run(db, 1_010_000, heartbeat, json!({}), wren(), &none);
    assert_eq!(vetoed_as(bare.await), Some(json!("token_required")));
}

/// An attempt is a row of Retries' attempts sub-table, a timestamp, text,
/// a number, a boolean and JSON each read back as the core wrote it, and
/// its owned columns hold the counts as JSON and the wait as a timestamp;
/// and a read of the rows whose Lease's holder is a subject finds the row
/// by its owned column, and none for another.
async fn an_attempt_and_a_holder_are_read_by_their_columns(db: &mut Db, jobs: &Jobs<'_>) {
    let one = token(1);
    let params = json!({"failure": "timeout", "score": 0.5, "detail": {"log": ["x"]}});
    let attempt = ("Retries", "recordAttempt");
    let recorded = jobs.run(db, 1_020_000, attempt, params, wren(), &one);
    assert_eq!(
        recorded.await.expect("recorded")["retryAt"],
        json!(1_080_000)
    );
    assert_eq!(
        json!(jobs.sub_rows(db, "Retries", "attempts").await),
        json!([{"key": "0000000001", "values": {
            "at": 1_020_000, "failure": "timeout", "score": 0.5, "kept": false,
            "detail": {"log": ["x"]}, "subject": "wren", "keyedBy": "1"
        }}])
    );
    assert_eq!(
        json!(jobs.row(db).await.owned["Retries"]),
        json!({"total": 1, "classAttempts": {"timeout": 1, "rejected": 0}, "exhausted": false, "stuck": false, "retryAt": 1_080_000, "keyedBy": "1"})
    );
    let none = ExecuteOptions::default();
    let find =
        |value: &str| json!({"type": "Job", "use": "Lease", "field": "holder", "value": value});
    let found = jobs.run(
        db,
        1_020_000,
        ("Finder", "find"),
        find("wren"),
        wren(),
        &none,
    );
    let found = found.await.expect("found");
    assert_eq!(found["rows"][0]["key"], json!("j1"), "{found}");
    assert_eq!(
        (found["rows"].as_array().map(Vec::len), &found["more"]),
        (Some(1), &json!(false))
    );
    let found = jobs.run(
        db,
        1_020_000,
        ("Finder", "find"),
        find("otto"),
        wren(),
        &none,
    );
    assert_eq!(
        found.await.expect("found"),
        json!({"rows": [], "more": false})
    );
}

/// An update presents the token, refused without it under requireToken;
/// a malformed precondition is refused as PreconditionsError before the
/// row is read, so one of a row the table lacks is refused alike; and a
/// release clears the expiry and deletes the directives.
async fn a_write_presents_the_token_and_a_release_clears_the_expiry(db: &mut Db, jobs: &Jobs<'_>) {
    let (none, one) = (ExecuteOptions::default(), token(1));
    let later = jobs.at(1_030_000);
    let patch = json!({"title": "Rebuild"});
    let bare = db.update_with(&later, "Job", "j1", patch.clone(), wren(), &none);
    assert_eq!(vetoed_as(bare.await), Some(json!("token_required")));
    let fenced = db.update_with(&later, "Job", "j1", patch.clone(), wren(), &one);
    fenced.await.expect("saved");
    let malformed = presenting(json!({"Lease": {}}));
    for key in ["j1", "j9"] {
        let refused = db.update_with(&later, "Job", key, patch.clone(), wren(), &malformed);
        let refused = refusal(refused.await);
        assert_eq!(
            (
                refused.code,
                refused.class.as_str(),
                refused.message.as_str()
            ),
            (
                Code::InvalidArgument,
                "PreconditionsError",
                "preconditions of Job: /Lease: must have required property 'token'"
            )
        );
    }
    let release = jobs.run(db, 1_040_000, ("Lease", "release"), json!({}), wren(), &one);
    release.await.expect("released");
    assert!(db.messages("job_deadline_queue", "j1").await.is_empty());
    assert!(jobs.sub_rows(db, "Lease", "directives").await.is_empty());
    assert_eq!(
        json!(jobs.row(db).await.owned["Lease"]),
        json!({"token": 2, "expiries": 0, "ended": {"reason": "release", "at": 1_040_000}})
    );
}

/// An acquire over a lapsed lease expires it and takes a new one in one
/// change set, the expiry cleared and armed again, in order, one live
/// message; and a delete presents the token too, a stale one refused and
/// the holder's current one deleting the row, its sub-table rows and its
/// deadline's message.
async fn a_lapsed_lease_is_taken_again_and_a_delete_presents_the_token(
    db: &mut Db,
    jobs: &Jobs<'_>,
) {
    let (none, three, five) = (ExecuteOptions::default(), token(3), token(5));
    let acquire = ("Lease", "acquire");
    let acquired = jobs.run(db, 1_100_000, acquire, json!({}), wren(), &none);
    acquired.await.expect("acquired");
    let taken = jobs.run(db, 1_200_000, acquire, json!({}), otto(), &none);
    assert_eq!(taken.await.expect("acquired")["token"], json!(5));
    assert_eq!(
        db.messages("job_deadline_queue", "j1").await,
        [("expire".to_owned(), 1_260_000, "ready".to_owned())]
    );
    let expiries = jobs.row(db).await.owned["Lease"].get("expiries").cloned();
    assert_eq!(expiries, Some(json!(1)));
    let at = jobs.at(1_210_000);
    let stale = db.delete_with(&at, "Job", "j1", wren(), &three);
    assert_eq!(vetoed_as(stale.await), Some(json!("token_stale")));
    let deleted = db.delete_with(&at, "Job", "j1", otto(), &five);
    deleted.await.expect("deleted");
    assert!(db.read(&at, "Job", "j1").await.expect("read").is_none());
    assert!(jobs.sub_rows(db, "Retries", "attempts").await.is_empty());
    assert!(db.messages("job_deadline_queue", "j1").await.is_empty());
}

/// A UUID's hyphenated text in its base62 wire form, as the core names a
/// row of a UUID key (D79).
fn wire(hyphenated: &str) -> String {
    const BASE62: &[u8; 62] = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
    let mut n = u128::from_str_radix(&hyphenated.replace('-', ""), 16).expect("a UUID");
    let mut out = Vec::new();
    while n > 0 {
        out.push(BASE62[(n % 62) as usize]);
        n /= 62;
    }
    out.reverse();
    String::from_utf8(out).expect("base62 is ASCII")
}

/// Probe's rows P1 to P4 created through the core at 9,000,000, each of
/// whose Timers arms its `expire` a second on, a row of its sub-table: P1
/// and P2 Desks of OWNER, in either of its forms, P1 done; P3 a Chair; and
/// P4 a Desk of OWNER soft-deleted. Answers the versions of P1 to P3.
async fn probes(db: &mut Db, host: &Host<'_>) -> Vec<i64> {
    let postgres = db.postgres();
    for (key, own) in [
        (
            P1,
            json!({"title": "Desk", "ownerId": OWNER.1, "done": true}),
        ),
        (P2, json!({"title": "Desk", "ownerId": OWNER.0})),
        (P3, json!({"title": "Chair"})),
        (P4, json!({"title": "Desk", "ownerId": OWNER.1})),
    ] {
        db.create(host, "Probe", own, Some(key))
            .await
            .expect("created");
    }
    let deleted = format!(
        "UPDATE probe SET deleted_at = {} WHERE id = {}",
        p(postgres, 1),
        p(postgres, 2)
    );
    let values = [Param::text(iso(9_000_500)), Param::text(P4)];
    assert_eq!(db.exec(&deleted, &values).await, 1);
    let mut versions = Vec::new();
    for key in [P1, P2, P3] {
        let row = db.read(host, "Probe", key).await.expect("read");
        versions.push(row.expect("a row").version);
    }
    versions
}

/// Finder's `rows` of Probe, an operation of Job's table as a whole, with
/// what params give it beside the type, as alice.
async fn rows_of_probe(db: &mut Db, host: &Host<'_>, params: Value) -> Result<Value, Error> {
    let mut params = params;
    params["type"] = json!("Probe");
    let none = ExecuteOptions::default();
    db.operate_table(host, "Job", "Finder", "rows", params, alice(), &none)
        .await
}

/// The keys of a page of a read across a table, in its order.
fn keys_of(page: &Value) -> Vec<String> {
    page["rows"]
        .as_array()
        .expect("rows")
        .iter()
        .map(|row| row["key"].as_str().expect("a key").to_owned())
        .collect()
}

/// A read across a table (D104), through Finder's `rows`, an operation of
/// Job's table as a whole, of Probe's rows: the live rows each own field
/// equal names holds, a UUID in either form and a null as none, in key
/// order, each with its Timers deadlines, its rows of the sub-table, in one
/// read; a soft-deleted row is left out; after a key, the rows past it; a
/// UUID field's value that is no UUID matches no row; a field that is no
/// own field of the table is internal; and the read-only
/// operation writes nothing, its rows' versions where they were.
async fn a_read_across_a_table_reads_the_live_rows_its_equality_keeps_each_with_its_sub_table_rows(
    mut db: Db,
) {
    for ddl in common::job_ddl(db.postgres()) {
        db.exec(&ddl, &[]).await;
    }
    let core = common::core();
    let layout = Layout::new([common::job_table(), common::probe_table()]);
    let host = Host::new(&core, &layout).with_clock(|| 9_000_000);
    let versions = probes(&mut db, &host).await;
    let timers = json!([{"useId": "Timers", "table": "deadlines"}]);
    for owner in [OWNER.0, OWNER.1] {
        let params = json!({"equal": {"title": "Desk", "ownerId": owner}, "tables": timers});
        let page = rows_of_probe(&mut db, &host, params).await.expect("read");
        assert_eq!(keys_of(&page), [wire(P1), wire(P2)], "{page}");
        assert_eq!(page["more"], json!(false));
        for row in page["rows"].as_array().expect("rows") {
            assert_eq!(row["row"]["own"]["ownerId"], json!(OWNER.1), "{row}");
            let deadlines = &row["tables"]["Timers"]["deadlines"];
            assert_eq!(deadlines[0]["key"], json!("expire"), "{row}");
            assert_eq!(deadlines[0]["values"]["dueAt"], json!(9_001_000), "{row}");
        }
    }
    let params = json!({"equal": {"title": "Desk", "done": null}});
    let page = rows_of_probe(&mut db, &host, params).await.expect("read");
    assert_eq!(keys_of(&page), [wire(P2)], "a null is no value: {page}");
    assert!(page["rows"][0].get("tables").is_none(), "{page}");
    let params = json!({"after": wire(P1)});
    let page = rows_of_probe(&mut db, &host, params).await.expect("read");
    assert_eq!(keys_of(&page), [wire(P2), wire(P3)], "{page}");
    for value in [json!("x"), json!(7)] {
        let params = json!({"equal": {"ownerId": value}});
        let page = rows_of_probe(&mut db, &host, params).await.expect("read");
        assert!(keys_of(&page).is_empty(), "no UUID matches no row: {page}");
    }
    let refused = rows_of_probe(&mut db, &host, json!({"equal": {"owner": "x"}})).await;
    assert_eq!(
        refusal(refused),
        Refusal::internal("rules: Probe has no own field owner in the behaviors' layout")
    );
    for (key, version) in [P1, P2, P3].into_iter().zip(versions) {
        let row = db.read(&host, "Probe", key).await.expect("read");
        assert_eq!(row.map(|row| row.version), Some(version), "{key}");
    }
}

/// A read across a table as its caller (#1260), through Finder's `rows`, on
/// a host with a read filter: the rows the filter keeps alone, among those
/// `equal` names, past a key and with their sub-table rows as the plain read
/// answers them, and the rows filter's on a host that has one; the plain
/// read answers every row on the same host, and a host with no filter, a
/// job's, every row either way.
async fn a_read_across_a_table_as_the_caller_reads_the_rows_the_read_filter_keeps(mut db: Db) {
    for ddl in common::job_ddl(db.postgres()) {
        db.exec(&ddl, &[]).await;
    }
    let core = common::core();
    let layout = Layout::new([common::job_table(), common::probe_table()]);
    let plain = Host::new(&core, &layout).with_clock(|| 9_000_000);
    probes(&mut db, &plain).await;
    // The caller reads the probes that are not done: P2 and P3.
    let postgres = db.postgres();
    let seen = move |type_name: &str, offset: usize| {
        assert_eq!(type_name, "Probe");
        Ok((
            vec![format!(
                r#""probe"."done" IS NULL OR "probe"."title" = {}"#,
                p(postgres, offset + 1)
            )],
            vec![json!("Lamp")],
        ))
    };
    let host = Host::new(&core, &layout)
        .with_clock(|| 9_000_000)
        .with_read_filter(seen);
    // A host with a rows filter goes by it, and not by its read filter.
    let ranged = Host::new(&core, &layout)
        .with_clock(|| 9_000_000)
        .with_read_filter(|_, _| Ok((vec!["1 = 0".into()], vec![])))
        .with_rows_filter(seen);
    let timers = json!([{"useId": "Timers", "table": "deadlines"}]);
    for (params, seen, every) in [
        (json!({}), vec![P2, P3], vec![P1, P2, P3]),
        (
            json!({"equal": {"title": "Desk", "ownerId": OWNER.0}, "tables": timers}),
            vec![P2],
            vec![P1, P2],
        ),
        (json!({"after": wire(P2)}), vec![P3], vec![P3]),
        (json!({"equal": {"done": true}}), vec![], vec![P1]),
    ] {
        let wires = |keys: &[&str]| keys.iter().map(|key| wire(key)).collect::<Vec<_>>();
        let mut as_caller = params.clone();
        as_caller["asCaller"] = json!(true);
        for (host, params, keys) in [
            (&host, &as_caller, &seen),
            (&host, &params, &every),
            (&ranged, &as_caller, &seen),
            (&ranged, &params, &every),
            (&plain, &as_caller, &every),
        ] {
            let page = rows_of_probe(&mut db, host, params.clone())
                .await
                .expect("read");
            assert_eq!(keys_of(&page), wires(keys), "{params}: {page}");
            assert_eq!(page["more"], json!(false));
            if params.get("tables").is_some() {
                for row in page["rows"].as_array().expect("rows") {
                    let deadlines = &row["tables"]["Timers"]["deadlines"];
                    assert_eq!(deadlines[0]["key"], json!("expire"), "{row}");
                }
            }
        }
    }
}

/// A neighbor read (#1316), through Finder's `neighbor`, an operation of
/// Job's table as a whole, in the order of Lease's holder, a string
/// column: the one live row whose holder is nearest below or above a value,
/// by its bytes (an upper-case letter before every lower-case one, whatever
/// the database's collation), never a row that holds the value; of rows
/// that hold one value the first by key; a key in `except` aside; among the
/// rows `equal` keeps; none where there is none, for a value that is no
/// string and for a type the layout lacks; and a field that is no string
/// column, or no field of the use, is internal.
async fn a_neighbor_read_reads_the_one_row_next_to_a_value_in_a_fields_order(mut db: Db) {
    for ddl in common::job_ddl(db.postgres()) {
        db.exec(&ddl, &[]).await;
    }
    let core = common::core();
    let layout = Layout::new([common::job_table(), common::probe_table()]);
    let host = Host::new(&core, &layout).with_clock(|| 1_000_000);
    let none = ExecuteOptions::default();
    let worker = |subject: &str| Caller::new(subject, Vec::<String>::new());
    // Zed sorts before abe and bob by its bytes; j5 holds no lease.
    for (key, holder) in [
        ("j1", Some("abe")),
        ("j2", Some("abe")),
        ("j3", Some("Zed")),
        ("j4", Some("bob")),
        ("j5", None),
    ] {
        let own = json!({"title": key, "revision": 1});
        db.create(&host, "Job", own, Some(key))
            .await
            .expect("created");
        if let Some(holder) = holder {
            let lease = ("Lease", "acquire");
            db.operate_with(
                &host,
                "Job",
                key,
                lease.0,
                lease.1,
                json!({}),
                worker(holder),
                &none,
            )
            .await
            .expect("acquired");
        }
    }
    let read = |params: Value| {
        let mut asked = json!({"type": "Job", "use": "Lease", "field": "holder"});
        for (name, value) in params.as_object().expect("params") {
            asked[name] = value.clone();
        }
        asked
    };
    for (params, found) in [
        (json!({"value": "abe", "side": "before"}), Some("j3")),
        (json!({"value": "abe", "side": "after"}), Some("j4")),
        (json!({"value": "Zed", "side": "after"}), Some("j1")),
        (
            json!({"value": "Zed", "side": "after", "except": ["j1"]}),
            Some("j2"),
        ),
        (
            json!({"value": "Zed", "side": "after", "except": ["j1", "j2"]}),
            Some("j4"),
        ),
        (json!({"value": "bob", "side": "before"}), Some("j1")),
        (
            json!({"value": "bob", "side": "before", "equal": {"title": "j2"}}),
            Some("j2"),
        ),
        (
            json!({"value": "bob", "side": "before", "equal": {"title": "j4"}}),
            None,
        ),
        (json!({"value": "a", "side": "before"}), Some("j3")),
        (json!({"value": "zz", "side": "before"}), Some("j4")),
        (json!({"value": "Zed", "side": "before"}), None),
        (json!({"value": "bob", "side": "after"}), None),
        (json!({"value": 7, "side": "after"}), None),
        (
            json!({"type": "Ghost", "value": "abe", "side": "after"}),
            None,
        ),
    ] {
        let asked = read(params);
        let answer = db
            .operate_table(
                &host,
                "Job",
                "Finder",
                "neighbor",
                asked.clone(),
                alice(),
                &none,
            )
            .await
            .expect("read");
        assert_eq!(answer["row"]["key"].as_str(), found, "{asked}: {answer}");
        if found.is_some() {
            let held = &answer["row"]["row"]["owned"]["Lease"]["holder"];
            assert!(held.is_string(), "{asked}: {answer}");
        }
    }
    let refused = db
        .operate_table(
            &host,
            "Job",
            "Finder",
            "neighbor",
            read(json!({"field": "token", "value": "1", "side": "after"})),
            alice(),
            &none,
        )
        .await;
    assert_eq!(
        refusal(refused),
        Refusal::internal(
            "rules: the adapter reads a neighbor in the order of a string field alone, and Job.leaseToken is Generic.Int64"
        )
    );
    let refused = db
        .operate_table(
            &host,
            "Job",
            "Finder",
            "neighbor",
            read(json!({"field": "nothing", "value": "1", "side": "after"})),
            alice(),
            &none,
        )
        .await;
    assert_eq!(refusal(refused).code, Code::Internal);
}

/// Jobs j1 and j2 leased by wren and j3 by otto at 1,000,000, each its
/// expiry armed a minute on; answers their versions.
async fn leased_jobs(db: &mut Db, host: &Host<'_>) -> Vec<i64> {
    let none = ExecuteOptions::default();
    let mut held = Vec::new();
    for (key, holder) in [("j1", wren()), ("j2", wren()), ("j3", otto())] {
        let own = json!({"title": key, "revision": 1});
        db.create(host, "Job", own, Some(key))
            .await
            .expect("created");
        let lease = ("Lease", "acquire");
        db.operate_with(host, "Job", key, lease.0, lease.1, json!({}), holder, &none)
            .await
            .expect("acquired");
        held.push(job_version(db, host, key).await);
    }
    held
}

/// Lease's expireHolder of a holder on Job as a caller, with what the
/// options give it beside.
async fn expire_holder(
    db: &mut Db,
    host: &Host<'_>,
    holder: &str,
    caller: Caller,
    options: &ExecuteOptions,
) -> Result<Value, Error> {
    let params = json!({ "holder": holder });
    db.operate_table(
        host,
        "Job",
        "Lease",
        "expireHolder",
        params,
        caller,
        options,
    )
    .await
}

/// An operation of the table as a whole that writes (D104), Lease's
/// expireHolder on Job: without the override permission it is forbidden
/// and writes nothing; with it, it expires each lease the holder holds, a
/// command without a row whose change set holds each row its calls of
/// Lease's expire wrote, each held to its version and moved on by one, its
/// expiry's message cleared, and another holder's lease untouched; one that
/// expires none applies nothing; and a precondition is refused, since a
/// precondition is a row's.
async fn an_operation_of_the_table_writes_each_row_its_calls_reach_held_to_its_version(mut db: Db) {
    for ddl in common::job_ddl(db.postgres()) {
        db.exec(&ddl, &[]).await;
    }
    let core = common::core();
    let layout = Layout::new([common::job_table()]);
    let held = leased_jobs(&mut db, &Host::new(&core, &layout).with_clock(|| 1_000_000)).await;
    let host = Host::new(&core, &layout).with_clock(|| 1_010_000);
    let none = ExecuteOptions::default();
    let forbidden = expire_holder(&mut db, &host, "wren", wren(), &none).await;
    assert_eq!(code(forbidden), Code::Forbidden);
    for (key, version) in ["j1", "j2", "j3"].into_iter().zip(&held) {
        assert_eq!(job_version(&mut db, &host, key).await, *version, "{key}");
    }
    let overrides = Caller::new("otto", ["jobs.override"]);
    let presented = expire_holder(&mut db, &host, "wren", overrides.clone(), &token(1)).await;
    assert_eq!(refusal(presented).class, "PreconditionsError");
    let expired = expire_holder(&mut db, &host, "wren", overrides.clone(), &none)
        .await
        .expect("expired");
    assert_eq!(
        (&expired["expired"], &expired["reasons"]),
        (&json!(2), &json!({"holder": 2})),
        "{expired}"
    );
    expired_wrens(&mut db, &host, &expired, &held).await;
    let again = expire_holder(&mut db, &host, "wren", overrides, &none)
        .await
        .expect("expired none");
    assert_eq!(again["expired"], json!(0), "{again}");
    assert_eq!(
        job_version(&mut db, &host, "j1").await,
        held[0] + 1,
        "an empty unit"
    );
}

/// What expireHolder of wren wrote: j1 and j2 among its ids, each moved on
/// by one, its holder gone and its expiry's message cleared; otto's j3 as it
/// was, its expiry armed.
async fn expired_wrens(db: &mut Db, host: &Host<'_>, expired: &Value, held: &[i64]) {
    let mut ids: Vec<&str> = expired["ids"]
        .as_array()
        .expect("ids")
        .iter()
        .filter_map(Value::as_str)
        .collect();
    ids.sort_unstable();
    assert_eq!(ids, ["j1", "j2"]);
    for (key, version) in ["j1", "j2"].into_iter().zip(held) {
        let row = db.read(host, "Job", key).await.expect("read");
        let row = row.expect("a row");
        assert_eq!(row.version, version + 1, "{key}");
        assert!(row.owned["Lease"].get("holder").is_none(), "{key}: {row:?}");
        let messages = db.messages("job_deadline_queue", key).await;
        assert!(messages.is_empty(), "{key}: {messages:?}");
    }
    assert_eq!(job_version(db, host, "j3").await, held[2], "otto's lease");
    assert_eq!(
        db.messages("job_deadline_queue", "j3").await,
        [("expire".to_owned(), 1_060_000, "ready".to_owned())]
    );
}

/// A Job row's version, as the core reads it.
async fn job_version(db: &mut Db, host: &Host<'_>, key: &str) -> i64 {
    let row = db.read(host, "Job", key).await.expect("read");
    row.expect("a row").version
}

on_each_dialect!(a_permissions_read_answers_from_the_identity_tables);

/// The identity runtime's users, as their key columns hold them.
const ANN: &str = "0e5c7d2a-4b1f-4c3e-9a8d-7f6e5d4c3b2a";
const BEN: &str = "1f6d8e3b-5c2a-4d4f-8b9e-8a7f6e5d4c3b";
const CAM: &str = "2a7e9f4c-6d3b-4e5a-9caf-9b8a7f6e5d4c";
const DOV: &str = "3b8fa05d-7e4c-4f6b-8db0-ac9b8a7f6e5d";
const EVE: &str = "4c9ab16e-8f5d-4a7c-9ec1-bdac9b8a7f6e";
const NOBODY: &str = "5dabc27f-9a6e-4b8d-8fd2-cebdac9b8a7f";

/// Where fixture-approvals-identity-db's layout names its identity tables
/// (behaviorlayout.Permissions).
fn identity_permissions() -> Permissions {
    Permissions {
        users: "account".into(),
        user: Column::new("id", "id", "Identity.UUID"),
        credentials: "user_credential".into(),
        credential_user: "user_id".into(),
        disabled_at: "disabled_at".into(),
        pending_at: "pending_at".into(),
        grants: "user_role_grant".into(),
        grant_user: "user_id".into(),
        grant_role: "role_id".into(),
        roles: "role".into(),
        role_key: "id".into(),
        role_permissions: "permissions".into(),
        agents: None,
        agent: None,
        agent_role: None,
        role_name: None,
    }
}

/// The same with the agents' definitions table (#625), whose role column
/// names a role by its name.
fn agent_permissions() -> Permissions {
    Permissions {
        agents: Some("agent".into()),
        agent: Some(Column::new("id", "id", "Identity.UUID")),
        agent_role: Some("role".into()),
        role_name: Some("name".into()),
        ..identity_permissions()
    }
}

/// The Agents, as their definitions' key column holds them.
const TRIAGE: &str = "6ebcd380-ab7f-4c9e-90e3-dfcebdac9b8a";
const ROLELESS: &str = "80def5a2-cd91-4eb0-92a5-f1e0dfcebdac";

/// The identity tables as sqlgen writes them: ann holds two roles, which
/// share a permission; ben holds none; cam holds one and is disabled; dov
/// holds one and waits for approval; eve holds one and has no credential.
async fn identity_tables(db: &mut Db) {
    let postgres = db.postgres();
    let (uuid, texts, ts) = if postgres {
        ("UUID", "TEXT[]", "TIMESTAMPTZ")
    } else {
        ("TEXT", "TEXT", "TEXT")
    };
    let list = |items: &[&str]| {
        if postgres {
            let quoted: Vec<String> = items.iter().map(|p| format!("'{p}'")).collect();
            format!("ARRAY[{}]::TEXT[]", quoted.join(", "))
        } else {
            format!("'{}'", serde_json::to_string(items).expect("a list"))
        }
    };
    let now = if postgres {
        "now()"
    } else {
        "'2026-01-02T03:04:05Z'"
    };
    let mut statements = vec![
        format!("CREATE TABLE \"account\" (id {uuid} PRIMARY KEY, email TEXT)"),
        format!("CREATE TABLE \"user_credential\" (id {uuid} PRIMARY KEY, user_id {uuid}, disabled_at {ts}, pending_at {ts})"),
        format!("CREATE TABLE \"role\" (id {uuid} PRIMARY KEY, name TEXT, permissions {texts})"),
        format!("CREATE TABLE \"user_role_grant\" (id {uuid} PRIMARY KEY, user_id {uuid}, role_id {uuid})"),
    ];
    for (i, user) in [ANN, BEN, CAM, DOV, EVE].iter().enumerate() {
        statements.push(format!(
            "INSERT INTO \"account\" (id, email) VALUES ('{user}', 'user{i}@example.com')"
        ));
    }
    let credentials = [
        (ANN, "NULL", "NULL"),
        (BEN, "NULL", "NULL"),
        (CAM, now, "NULL"),
        (DOV, "NULL", now),
    ];
    for (i, (user, disabled, pending)) in credentials.iter().enumerate() {
        statements.push(format!("INSERT INTO \"user_credential\" (id, user_id, disabled_at, pending_at) VALUES ('00000000-0000-4000-8000-00000000000{i}', '{user}', {disabled}, {pending})"));
    }
    let (reviewer, lead) = (
        "00000000-0000-4000-8000-0000000000a1",
        "00000000-0000-4000-8000-0000000000a2",
    );
    statements.push(format!(
        "INSERT INTO \"role\" (id, name, permissions) VALUES ('{reviewer}', 'reviewer', {})",
        list(&["changes.read", "changes.approve"])
    ));
    statements.push(format!(
        "INSERT INTO \"role\" (id, name, permissions) VALUES ('{lead}', 'lead', {})",
        list(&["changes.approve", "changes.lead"])
    ));
    let grants = [
        (ANN, reviewer),
        (ANN, lead),
        (CAM, reviewer),
        (DOV, reviewer),
        (EVE, lead),
    ];
    for (i, (user, role)) in grants.iter().enumerate() {
        statements.push(format!("INSERT INTO \"user_role_grant\" (id, user_id, role_id) VALUES ('00000000-0000-4000-8000-0000000000b{i}', '{user}', '{role}')"));
    }
    statements.push(format!(
        "CREATE TABLE \"agent\" (id {uuid} PRIMARY KEY, name TEXT, role TEXT)"
    ));
    statements.push(format!(
        "INSERT INTO \"agent\" (id, name, role) VALUES ('{TRIAGE}', 'triage', 'reviewer'), ('{ROLELESS}', 'roleless', 'no-such-role')"
    ));
    for statement in statements {
        db.exec(&statement, &[]).await;
    }
}

/// The core's permissions read (D200) through the adapter, as Approvals'
/// recheckPermission makes it: a user holds the permissions of every role
/// a grant gives them, each once; a user with no grant, a disabled one and
/// a pending one hold none; a subject no user row holds, or that is no
/// UUID, is left out. A layout that names no identity tables answers no
/// subject.
async fn a_permissions_read_answers_from_the_identity_tables(mut db: Db) {
    for ddl in common::job_ddl(db.postgres()) {
        db.exec(&ddl, &[]).await;
    }
    identity_tables(&mut db).await;
    let core = common::core();
    let mut layout = Layout::new([common::job_table()]);
    layout.permissions = Some(identity_permissions());
    let none = ExecuteOptions::default();
    let ann = wire(ANN);
    let params = json!({"subjects": [ann, BEN, CAM, DOV, EVE, NOBODY, "no-uuid"]});
    let host = Host::new(&core, &layout).with_clock(|| 9_000_000);
    let held = db
        .operate_table(
            &host,
            "Job",
            "Finder",
            "permissions",
            params.clone(),
            alice(),
            &none,
        )
        .await
        .expect("read");
    let mut want = Map::new();
    want.insert(
        ann,
        json!(["changes.read", "changes.approve", "changes.lead"]),
    );
    for subject in [BEN, CAM, DOV] {
        want.insert(subject.to_owned(), json!([]));
    }
    want.insert(EVE.to_owned(), json!(["changes.approve", "changes.lead"]));
    assert_eq!(held, Value::Object(want));
    let bare = Layout::new([common::job_table()]);
    let host = Host::new(&core, &bare).with_clock(|| 9_000_000);
    let held = db
        .operate_table(
            &host,
            "Job",
            "Finder",
            "permissions",
            params,
            alice(),
            &none,
        )
        .await
        .expect("read");
    assert_eq!(
        held,
        json!({}),
        "a layout with no identity tables answers no subject"
    );
    // An Agent through its agent role, its definition's role naming a role
    // by its name (#625); one whose role no row names holds none, and one
    // no definition row holds is left out.
    let mut layout = Layout::new([common::job_table()]);
    layout.permissions = Some(agent_permissions());
    let host = Host::new(&core, &layout).with_clock(|| 9_000_000);
    let triage = wire(TRIAGE);
    let params = json!({"subjects": [BEN], "agents": [triage, ROLELESS, NOBODY, "no-uuid"]});
    let held = db
        .operate_table(
            &host,
            "Job",
            "Finder",
            "permissions",
            params,
            alice(),
            &none,
        )
        .await
        .expect("read");
    assert_eq!(
        held,
        json!({BEN: [], triage: ["changes.read", "changes.approve"], ROLELESS: []})
    );
}

/// Reads the page of its notes it is given, and answers what the host
/// answered, before the core makes a page of it.
struct Paged;

impl superschematic_rules::Behavior for Paged {
    type Config = ();

    fn declaration(&self) -> superschematic_rules::Declaration {
        superschematic_rules::Declaration::new("Paged")
            .sub_table(superschematic_rules::TableDecl::new(
                "notes",
                "name",
                ["body", "at", "tags"],
            ))
            .operation("asked", false)
    }

    fn parse_config(
        &self,
        _raw: &Value,
        _target: &superschematic_rules::ConfigTarget<'_>,
    ) -> Result<(), superschematic_rules::ConfigError> {
        Ok(())
    }

    fn operation(
        &self,
        cx: &superschematic_rules::Cx<'_, ()>,
        _name: &str,
        params: &Value,
    ) -> superschematic_rules::Hook<Value> {
        let mut request = json!({"kind": "subRows", "type": cx.type_name(),
            "key": cx.key(), "useId": cx.use_id(), "table": "notes"});
        for (member, value) in params.as_object().expect("a page") {
            request[member] = value.clone();
        }
        let request = serde_json::from_value(request).expect("a request");
        Ok(serde_json::to_value(cx.read(&request)?).expect("an answer")["subRows"].clone())
    }
}

/// A page of a sub-table (#1360) is ordered by the key's code points either
/// way, starts past a key, is cut at a limit, selects no column it leaves
/// out, and does each with a condition too; a test of a condition that no
/// column can apply leaves the limit out, so that no row that fails it
/// takes the place of one that meets it.
async fn a_page_of_a_sub_table_reads_the_rows_it_asks_for_and_no_more(mut db: Db) {
    let types = if db.postgres() {
        ("TIMESTAMPTZ", "JSONB")
    } else {
        ("TEXT", "TEXT")
    };
    db.exec(
        "CREATE TABLE paged (id TEXT PRIMARY KEY, _version INTEGER NOT NULL DEFAULT 1)",
        &[],
    )
    .await;
    db.exec(
        &format!(
            "CREATE TABLE paged_notes (id INTEGER, paged_id TEXT NOT NULL, name TEXT NOT NULL, body TEXT, at {}, tags {}, PRIMARY KEY (paged_id, name))",
            types.0, types.1
        ),
        &[],
    )
    .await;
    db.exec("INSERT INTO paged (id) VALUES ('p1'), ('p2')", &[])
        .await;
    db.exec(
        r#"INSERT INTO paged_notes (paged_id, name, body, at, tags) VALUES
            ('p1', 'a', 'one', '1970-01-01T00:00:01.000Z', '["x"]'),
            ('p1', 'B', NULL, '1970-01-01T00:00:02.000Z', '["y"]'),
            ('p1', 'c', 'three', '1970-01-01T00:00:03.000Z', '["x"]'),
            ('p1', 'Z', 'four', NULL, NULL),
            ('p1', 'é', 'five', '1970-01-01T00:00:05.000Z', '["x"]'),
            ('p2', 'b', 'another row', NULL, NULL)"#,
        &[],
    )
    .await;
    let layout = Layout::from_json(
        r#"{"types": {"Paged": {
            "type": "Paged", "table": "paged", "version": "_version",
            "key": {"field": "id", "column": "id", "type": "string"},
            "uses": [{
                "id": "Paged", "behavior": "Paged", "member": "paged", "fields": [],
                "operations": [{"name": "asked", "writes": false}],
                "tables": [{
                    "name": "notes", "table": "paged_notes", "row": "paged_id",
                    "key": {"name": "name", "field": "name", "column": "name", "type": "string"},
                    "fields": [
                        {"name": "body", "field": "body", "column": "body", "type": "string"},
                        {"name": "at", "field": "at", "column": "at", "type": "Temporal.DateTime", "convert": "epochMillis"},
                        {"name": "tags", "field": "tags", "column": "tags", "type": "Generic.JSON"}
                    ]
                }]
            }],
            "spec": {"name": "Paged", "uses": [{"behavior": "Paged", "config": {}}]}
        }}}"#,
    )
    .expect("the layout parses");
    let core = superschematic_rules::Core::new().with(Paged);
    let host = Host::new(&core, &layout);
    let mut keys = Vec::new();
    let one_x = json!({"tags": {"eq": ["x"]}});
    for page in [
        json!({}),
        json!({"descending": true, "limit": 2}),
        json!({"after": "Z", "limit": 2}),
        json!({"after": "Z", "descending": true}),
        json!({"after": "a", "descending": true, "limit": 1}),
        json!({"where": {"body": {"isNull": false}}, "limit": 2}),
        json!({"where": {"at": {"gte": 2000}}, "after": "B", "limit": 2}),
        json!({"where": {"name": {"eq": "c"}}, "limit": 1}),
        // A JSON column's equality maps nothing: every row is answered, for
        // the core to test.
        json!({"where": one_x, "limit": 1}),
        json!({"where": one_x, "after": "a", "limit": 1}),
    ] {
        let rows = db
            .operate(&host, "Paged", "p1", "Paged", "asked", page, alice())
            .await
            .expect("asked runs");
        keys.push(
            rows.as_array()
                .expect("rows")
                .iter()
                .map(|row| row["key"].as_str().expect("a key").to_owned())
                .collect::<Vec<_>>()
                .join(""),
        );
    }
    assert_eq!(
        keys,
        ["BZacé", "éc", "ac", "B", "Z", "Za", "cé", "c", "BZacé", "cé"]
    );
    let rows = db
        .operate(
            &host,
            "Paged",
            "p1",
            "Paged",
            "asked",
            json!({"limit": 3, "without": ["body", "tags"]}),
            alice(),
        )
        .await
        .expect("asked runs");
    assert_eq!(
        rows,
        json!([
            {"key": "B", "values": {"at": 2000}},
            {"key": "Z", "values": {}},
            {"key": "a", "values": {"at": 1000}},
        ])
    );
}
