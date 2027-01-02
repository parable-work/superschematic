//! The moderation service and its readers on SQLite, each case on a
//! database file of its own.

mod moderation_cases;

use std::future::Future;
use std::path::PathBuf;
use std::sync::{Arc, Mutex};

use rusqlite::types::Value;
use rusqlite::Connection;
use superschematic_http_runtime::moderation::sqlite::{
    SqliteModerationService, SqliteServiceOptions, SqliteTableRestrictions,
};
use superschematic_http_runtime::moderation::{ModerationHandler, RestrictionReader};
use superschematic_http_runtime::orm::sqlite::{Database, Tables};

use moderation_cases::{tenancy, Options, SCHEMA};

#[derive(Clone)]
pub struct Store {
    connection: Arc<Mutex<Connection>>,
    directory: PathBuf,
}

impl Store {
    /// A database with the tables of `schema`, whose every type SQLite
    /// holds as a text.
    fn open(schema: &str) -> Self {
        let directory = std::env::temp_dir().join(format!("moderation-{}", uuid::Uuid::new_v4()));
        std::fs::create_dir_all(&directory).unwrap();
        let connection = Connection::open(directory.join("moderation.db")).unwrap();
        let text = ["{uuid}", "{time}", "{json}"]
            .iter()
            .fold(schema.to_owned(), |sql, kind| sql.replace(kind, "TEXT"));
        connection.execute_batch(&text).unwrap();
        Self {
            connection: Arc::new(Mutex::new(connection)),
            directory,
        }
    }

    pub async fn execute(&self, sql: &str) {
        self.connection.lock().unwrap().execute_batch(sql).unwrap();
    }

    /// The rows `sql` reads, each column as its text.
    pub async fn rows(&self, sql: &str) -> Vec<Vec<Option<String>>> {
        let connection = self.connection.lock().unwrap();
        let mut statement = connection.prepare(sql).unwrap();
        let columns = statement.column_count();
        let rows = statement.query_map([], |row| {
            (0..columns)
                .map(|i| {
                    Ok(match row.get(i)? {
                        Value::Text(text) => Some(text),
                        Value::Integer(number) => Some(number.to_string()),
                        _ => None,
                    })
                })
                .collect()
        });
        rows.unwrap().collect::<Result<_, _>>().unwrap()
    }

    /// As `rows`: the service's own connection, whose lock the service must
    /// not hold while it calls its host.
    pub async fn served_rows(&self, sql: &str) -> Vec<Vec<Option<String>>> {
        self.rows(sql).await
    }

    /// The service `options` asks for, and each reader of its restrictions:
    /// its own, and the generated servers'.
    pub fn service(
        &self,
        options: Options,
    ) -> (Arc<dyn ModerationHandler>, [Arc<dyn RestrictionReader>; 2]) {
        let service = SqliteModerationService::new(SqliteServiceOptions {
            connection: Arc::clone(&self.connection),
            reports_table: "moderation_report".to_owned(),
            restrictions_table: "moderation_restriction".to_owned(),
            audit_table: "moderation_decision".to_owned(),
            escalations_table: options.escalations_table,
            targets: options.targets,
            read_target: options.read_target,
            permissions_of: options.permissions_of,
            memory_store: options.memory_store,
            notifier: options.notifier,
            clock: options.clock,
            on_best_effort_err: None,
        });
        let database = Database::open(self.directory.join("moderation.db")).unwrap();
        let tables = Tables::new(Arc::new(database), || {
            unreachable!("the reader names no table of the definition")
        });
        let generated = SqliteTableRestrictions::new(tables, "moderation_restriction");
        let reader = service.reader();
        (Arc::new(service), [reader, Arc::new(generated)])
    }
}

async fn on<F: Future<Output = ()>>(schema: &str, case: impl FnOnce(Store) -> F) {
    let store = Store::open(schema);
    let directory = store.directory.clone();
    case(store).await;
    let _ = std::fs::remove_dir_all(directory);
}

#[tokio::test]
async fn auth_seam_guardrails_mcp_and_tombstones() {
    on(
        SCHEMA,
        moderation_cases::auth_seam_guardrails_mcp_and_tombstones,
    )
    .await;
}

#[tokio::test]
async fn restrictions_hold_an_author_whose_field_is_a_uuid() {
    on(
        SCHEMA,
        moderation_cases::restrictions_hold_an_author_whose_field_is_a_uuid,
    )
    .await;
}

#[tokio::test]
async fn a_report_reads_as_its_caller_and_a_decision_does_not() {
    on(
        SCHEMA,
        moderation_cases::a_report_reads_as_its_caller_and_a_decision_does_not,
    )
    .await;
}

#[tokio::test]
async fn a_target_is_found_by_either_form_of_its_key() {
    on(
        SCHEMA,
        moderation_cases::a_target_is_found_by_either_form_of_its_key,
    )
    .await;
}

#[tokio::test]
async fn the_queue_is_paged() {
    on(SCHEMA, moderation_cases::the_queue_is_paged).await;
}

#[tokio::test]
async fn a_timeout_past_the_last_date_is_refused() {
    on(
        SCHEMA,
        moderation_cases::a_timeout_past_the_last_date_is_refused,
    )
    .await;
}

#[tokio::test]
async fn a_decision_reads_the_row_or_else_its_reports() {
    on(
        SCHEMA,
        moderation_cases::a_decision_reads_the_row_or_else_its_reports,
    )
    .await;
}

#[tokio::test]
async fn an_escalation_takes_both_permissions_and_a_queue() {
    on(
        SCHEMA,
        moderation_cases::an_escalation_takes_both_permissions_and_a_queue,
    )
    .await;
}

#[tokio::test]
async fn an_owner_is_restricted_by_the_owner_permission() {
    on(
        SCHEMA,
        moderation_cases::an_owner_is_restricted_by_the_owner_permission,
    )
    .await;
}

#[tokio::test]
async fn the_queue_is_the_tenants() {
    on(tenancy::SCHEMA, tenancy::the_queue_is_the_tenants).await;
}

#[tokio::test]
async fn a_report_and_a_decision_are_the_tenants() {
    on(
        tenancy::SCHEMA,
        tenancy::a_report_and_a_decision_are_the_tenants,
    )
    .await;
}

#[tokio::test]
async fn with_no_tenant_the_service_refuses() {
    on(tenancy::SCHEMA, tenancy::with_no_tenant_the_service_refuses).await;
}

#[tokio::test]
async fn a_target_and_its_authors_history_are_the_tenants() {
    on(
        tenancy::SCHEMA,
        tenancy::a_target_and_its_authors_history_are_the_tenants,
    )
    .await;
}

#[tokio::test]
async fn restriction_plans_never_cache_decisions() {
    on(
        tenancy::SCHEMA,
        tenancy::restriction_plans_never_cache_decisions,
    )
    .await;
}

#[tokio::test(flavor = "current_thread")]
async fn a_blocked_moderation_connection_leaves_the_executor_free() {
    use std::task::{Context, Waker};
    use std::time::{Duration, SystemTime};
    use superschematic_http_runtime::Principal;

    // A first poll while another thread holds the connection has to yield.
    // The timeout bounds even a regression that blocks that poll.
    async fn contended<T>(store: &Store, work: impl Future<Output = T>) -> T {
        let connection = Arc::clone(&store.connection);
        let (ready, locked) = std::sync::mpsc::channel();
        let (release, wait) = std::sync::mpsc::channel();
        let thread = std::thread::spawn(move || {
            let _guard = connection.lock().unwrap();
            ready.send(()).unwrap();
            wait.recv_timeout(Duration::from_secs(3)).is_ok()
        });
        locked.recv_timeout(Duration::from_secs(3)).unwrap();
        let mut work = std::pin::pin!(work);
        let first = work.as_mut().poll(&mut Context::from_waker(Waker::noop()));
        let _ = release.send(());
        assert!(
            thread.join().unwrap(),
            "the async executor waited on the SQLite mutex"
        );
        assert!(first.is_pending());
        work.await
    }

    on(SCHEMA, |store| async move {
        let (service, [reader, _]) = store.service(Options::default());
        let subjects = vec!["ada".to_owned()];
        let read = reader.active_restriction(&subjects, "", SystemTime::now());
        assert!(contended(&store, read).await.unwrap().is_none());
        let actor = Principal::new("mod", ["moderation.act"]);
        let queue = service.queue(&actor, Default::default());
        assert!(contended(&store, queue).await.unwrap().items.is_empty());
    })
    .await;
}

#[tokio::test]
async fn restriction_reads_see_held_writes_and_savepoint_rollbacks() {
    use std::time::SystemTime;
    use superschematic_http_runtime::orm::Error;

    on(SCHEMA, |store| async move {
        let db = Arc::new(Database::open(store.directory.join("moderation.db")).unwrap());
        let tables = Tables::new(Arc::clone(&db), || unreachable!());
        let reader = SqliteTableRestrictions::new(tables, "moderation_restriction");
        let subjects = vec!["ada".to_owned()];
        let restricted = async || {
            reader
                .active_restriction(&subjects, "", SystemTime::now())
                .await
                .unwrap()
                .is_some()
        };

        let outer = db.begin_async().await.unwrap();
        db.write_async(|conn| -> Result<(), Error> {
            conn.execute_batch(
                "INSERT INTO moderation_restriction \
                 (id, principal_id, kind, sanitized_reason, issued_by, starts_at) \
                 VALUES ('one', 'ada', 'ban', 'reason', 'mod', '2024-01-01T00:00:00.000Z')",
            )
            .unwrap();
            Ok(())
        })
        .await
        .unwrap();
        assert!(restricted().await);
        let failed = db
            .write_async(|conn| -> Result<(), Error> {
                conn.execute_batch("DELETE FROM moderation_restriction")
                    .unwrap();
                Err(Error::Invalid("roll back this savepoint".into()))
            })
            .await;
        assert!(matches!(failed, Err(Error::Invalid(_))));
        assert!(restricted().await);
        drop(outer);
        assert!(!restricted().await);
    })
    .await;
}
