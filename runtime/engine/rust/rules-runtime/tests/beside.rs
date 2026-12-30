//! Published types that point at a compiled service's tables (#1325), over
//! a real database of each dialect: each scenario of `common::beside` on a
//! SQLite file and in a Postgres database of its own, whose other service
//! was deployed by the binaries of a runtime environment. Postgres is
//! skipped, saying so, without `SUPERSCHEMATIC_RULES_TEST_DATABASE_URL`.

mod common;

use std::path::PathBuf;

use superschematic_rules_runtime::Runtime;

use common::beside::Site;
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
}

#[cfg(feature = "postgres")]
mod server {
    use postgres::{Client, NoTls};
    use superschematic_rules_runtime::Runtime;

    use super::common::beside::Site;

    /// A Postgres database of its own, dropped with it.
    pub struct Database {
        admin: String,
        name: String,
        url: String,
    }

    fn connect(url: &str) -> Client {
        Client::connect(url, NoTls).expect("the test server")
    }

    impl Database {
        pub fn new(test: &str) -> Option<Database> {
            let Ok(admin) = std::env::var("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL") else {
                println!("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run {test} on Postgres");
                return None;
            };
            let name = format!("rules_beside_{test}_{}", std::process::id());
            let mut client = connect(&admin);
            for statement in [
                format!("DROP DATABASE IF EXISTS {name} WITH (FORCE)"),
                format!("CREATE DATABASE {name}"),
            ] {
                client.batch_execute(&statement).expect("a database");
            }
            let (base, query) = admin.split_once('?').unwrap_or((&admin, ""));
            let at = base.rfind('/').expect("the URL names a database");
            let url = format!("{}/{name}?{query}", &base[..at]);
            Some(Database { admin, name, url })
        }
    }

    impl Drop for Database {
        fn drop(&mut self) {
            if let Ok(mut client) = Client::connect(&self.admin, NoTls) {
                let _ = client.batch_execute(&format!(
                    "DROP DATABASE IF EXISTS {} WITH (FORCE)",
                    self.name
                ));
            }
        }
    }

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
            connect(&self.url)
                .batch_execute(statements)
                .map_err(|error| {
                    error
                        .as_db_error()
                        .map_or_else(|| error.to_string(), ToString::to_string)
                })
        }

        fn read(&self, query: &str) -> Vec<String> {
            let rows = connect(&self.url).query(query, &[]).expect(query);
            rows.iter().map(|row| row.get(0)).collect()
        }
    }
}

/// A scenario on each database, a test each.
macro_rules! beside {
    ($($scenario:ident),* $(,)?) => {
        mod sqlite {
            $(#[test]
            fn $scenario() {
                let Some(binaries) = super::binaries() else {
                    return super::skipped();
                };
                let file = super::File::new(stringify!($scenario));
                super::common::beside::$scenario(&file, &binaries);
            })*
        }

        #[cfg(feature = "postgres")]
        mod postgres {
            $(#[test]
            fn $scenario() {
                let Some(binaries) = super::binaries() else {
                    return super::skipped();
                };
                let Some(database) = super::server::Database::new(stringify!($scenario)) else {
                    return;
                };
                super::common::beside::$scenario(&database, &binaries);
            })*
        }
    };
}

beside!(
    rows_answer_as_their_page_says,
    a_deleted_page_leaves_what_each_relation_says,
    a_page_is_referenced_and_has_backlinks,
    a_search_finds_published_rows,
    no_request_is_of_a_compiled_type,
    a_deploy_goes_on_under_the_runtime,
    a_deploy_in_progress_stops_no_request,
    a_publish_is_made_where_the_documents_are,
    a_database_without_the_compiled_service,
);
