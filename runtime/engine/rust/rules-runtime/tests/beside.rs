//! Published types that point at a compiled service's tables (#1325), over
//! a real database of each dialect: each scenario of `common::beside` on a
//! SQLite file and in a Postgres database of its own, whose other service
//! was deployed by the binaries of a runtime environment. Postgres is
//! skipped, saying so, without `SUPERSCHEMATIC_RULES_TEST_DATABASE_URL`.

mod common;

use std::path::PathBuf;

use superschematic_rules_runtime::{HostTransaction, Runtime};

use common::beside::Site;
#[cfg(feature = "postgres")]
use common::database::Database;
use common::{binaries, skipped};

/// A SQLite file.
struct File(PathBuf);

impl File {
    fn new(name: &str) -> File {
        let dir = std::path::Path::new(env!("CARGO_TARGET_TMPDIR")).join("rules-runtime-beside");
        std::fs::create_dir_all(&dir).expect("the test's directory");
        let path = dir.join(format!("{name}-{}.db", std::process::id()));
        let _ = std::fs::remove_file(&path);
        File(path)
    }

    /// The compiled service's connection, which holds foreign keys as its
    /// server does.
    fn connect(&self) -> rusqlite::Connection {
        let conn = rusqlite::Connection::open(&self.0).expect("the file");
        conn.execute_batch("PRAGMA foreign_keys = ON; PRAGMA busy_timeout = 5000")
            .expect("the connection's settings");
        conn
    }
}

impl Site for File {
    fn postgres(&self) -> bool {
        false
    }

    fn open(&self) -> Runtime {
        Runtime::open(&self.0).expect("the file opens")
    }

    fn url(&self) -> String {
        self.0.display().to_string()
    }

    fn run(&self, statements: &str) -> Result<(), String> {
        self.connect()
            .execute_batch(statements)
            .map_err(|error| error.to_string())
    }

    fn read(&self, query: &str) -> Vec<String> {
        let conn = self.connect();
        let mut statement = conn.prepare(query).expect(query);
        let rows = statement.query_map([], |row| row.get(0)).expect(query);
        rows.map(|row| row.expect(query)).collect()
    }

    fn transact(&self, work: &mut dyn FnMut(HostTransaction<'_>) -> bool) {
        let mut conn = self.connect();
        let transaction = conn
            .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
            .expect("a transaction");
        if work(HostTransaction::Sqlite(&transaction)) {
            transaction.commit()
        } else {
            transaction.rollback()
        }
        .expect("the transaction's end");
    }
}

#[cfg(feature = "postgres")]
impl Site for Database {
    fn postgres(&self) -> bool {
        true
    }

    fn open(&self) -> Runtime {
        Runtime::postgres(&self.url).expect("the database opens")
    }

    fn url(&self) -> String {
        self.url.clone()
    }

    fn run(&self, statements: &str) -> Result<(), String> {
        self.client().batch_execute(statements).map_err(|error| {
            error
                .as_db_error()
                .map_or_else(|| error.to_string(), ToString::to_string)
        })
    }

    fn read(&self, query: &str) -> Vec<String> {
        let rows = self.client().query(query, &[]).expect(query);
        rows.iter().map(|row| row.get(0)).collect()
    }

    fn transact(&self, work: &mut dyn FnMut(HostTransaction<'_>) -> bool) {
        let workers = tokio::runtime::Builder::new_multi_thread()
            .worker_threads(1)
            .enable_all()
            .build()
            .expect("the server's async runtime");
        workers.block_on(async {
            let (url, tls) = superschematic_engine_pg::tls_for(&self.url).expect("the TLS");
            let (mut client, connection) = tokio_postgres::connect(&url, tls)
                .await
                .expect("the server's connection");
            tokio::spawn(connection);
            let transaction = client.transaction().await.expect("a transaction");
            let ended = if work(HostTransaction::Postgres(&transaction)) {
                transaction.commit().await
            } else {
                transaction.rollback().await
            };
            ended.expect("the transaction's end");
        });
    }
}

/// A scenario on each database, a test each.
macro_rules! beside {
    ($($from:ident::$scenario:ident),* $(,)?) => {
        mod sqlite {
            $(#[test]
            fn $scenario() {
                let Some(binaries) = super::binaries() else {
                    return super::skipped();
                };
                let file = super::File::new(stringify!($scenario));
                super::common::$from::$scenario(&file, &binaries);
            })*
        }

        #[cfg(feature = "postgres")]
        mod postgres {
            $(#[test]
            fn $scenario() {
                let Some(binaries) = super::binaries() else {
                    return super::skipped();
                };
                // Postgres cuts a name at 63 bytes, the test's process with it.
                let name: String = stringify!($scenario).chars().take(30).collect();
                let Some(database) = super::Database::new(&name) else {
                    return;
                };
                super::common::$from::$scenario(&database, &binaries);
            })*
        }
    };
}

beside!(
    beside::rows_answer_as_their_page_says,
    beside::a_public_page_is_there_for_a_guest_and_a_link,
    beside::a_deleted_page_leaves_what_each_relation_says,
    beside::a_page_is_referenced_and_has_backlinks,
    beside::a_search_finds_published_rows,
    beside::no_request_is_of_a_compiled_type,
    beside::a_deploy_goes_on_under_the_runtime,
    beside::a_deploy_in_progress_stops_no_request,
    beside::a_deploy_that_takes_what_is_pointed_at_is_refused,
    beside::a_publish_is_refused_once_the_compiled_service_moved,
    beside::a_host_writes_a_page_and_its_record_together_or_neither,
    beside::a_host_transaction_follows_the_compiled_service,
    beside::a_publish_is_made_where_the_documents_are,
    beside::a_database_without_the_compiled_service,
    beside_audience::public_goes_and_links_stay,
    beside_audience::public_goes_with_links,
    beside_audience::public_alone_goes,
    beside_audience::public_comes_to_a_page,
    beside_audience::levels_come_to_a_page,
    beside_audience::a_page_comes_to_keep_its_deleted,
    beside_samples::a_draft_is_tried_on_what_its_caller_reads,
);
