//! The row of fixture-seats-db's Sandbox, whose observed field is a
//! Reconcile (D104), typed as TypeScript's repositories type it: observed is
//! one of the states of the Workflow its config names, or None before the
//! first observation, on the row and on its filter, on a SQLite file and,
//! with SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL set, on Postgres, through
//! `$run`.

use db::orm::postgres::{deadpool_postgres, tokio_postgres};
use db::orm::sqlite::rusqlite;
use db::orm::*;
use db::*;

const POLLER: &str = "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90";

/// A call of a SQLite repository, which answers at once.
macro_rules! at_once {
    ($call:expr) => {
        $call
    };
}

/// A call of a Postgres repository, which is awaited.
macro_rules! awaited {
    ($call:expr) => {
        $call.await
    };
}

/// Now, in epoch milliseconds.
fn now() -> i64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .expect("the clock")
        .as_millis() as i64
}

/// The cases every dialect's repositories are held to, over `$orm`.
macro_rules! cases {
    ($orm:expr, $run:ident) => {{
        let orm = $orm.acting(Some(POLLER.to_owned())).with_caller(Caller {
            subject: POLLER.to_owned(),
            permissions: vec!["sandboxes.observe".to_owned()],
            stands_in: false,
            ..Default::default()
        });
        let sandboxes = orm.sandbox().unwrap();

        // Before the first observation the row's observed is None, and its
        // status the Workflow's initial state.
        let created = $run!(sandboxes.create_one(&SandboxCreate {
            id: None,
            name: "box".to_owned(),
        }))
        .expect("create the sandbox");
        let observed: Option<SandboxObservedState> = created.observed;
        assert_eq!(observed, None);
        assert_eq!(created.status, SandboxStatusState::Pending);

        // An observation moves the status there, and the row's observed is
        // the state reported, as the Reconcile's state.
        let result = $run!(orm.sandbox_observed().unwrap().observe(
            &created.id,
            &SandboxObservedObserveParams {
                at: now(),
                state: SandboxObservedState::Running,
            },
            &WriteOptions::default(),
        ))
        .expect("observe the sandbox running");
        assert_eq!(result.observed, SandboxObservedState::Running);

        // The filter of observed takes its states.
        let running = $run!(sandboxes.find_many(
            Some(&SandboxFilter {
                observed: Some(Text::eq(SandboxObservedState::Running)),
                ..Default::default()
            }),
            &FindOptions::default(),
        ))
        .expect("filter sandboxes by their observed state");
        assert_eq!(running.rows.len(), 1);
        assert_eq!(running.rows[0].observed, Some(SandboxObservedState::Running));
        assert_eq!(running.rows[0].status, SandboxStatusState::Running);
        let unreachable = $run!(sandboxes.find_many(
            Some(&SandboxFilter {
                observed: Some(Text::eq(SandboxObservedState::Unreachable)),
                ..Default::default()
            }),
            &FindOptions::default(),
        ))
        .expect("filter sandboxes by another observed state");
        assert!(unreachable.rows.is_empty(), "{:?}", unreachable.rows);
    }};
}

#[test]
fn a_reconciles_observed_state_is_typed_on_sqlite() {
    let mut connection = rusqlite::Connection::open_in_memory().expect("open");
    connection
        .execute_batch(include_str!("../create.sql"))
        .expect("create the tables");
    let transaction = connection
        .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
        .expect("begin");
    cases!(sqlite::Repositories::new(&transaction).unwrap(), at_once);
    transaction.commit().expect("commit");
}

#[tokio::test]
async fn a_reconciles_observed_state_is_typed_on_postgres() {
    let Ok(dsn) = std::env::var("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") else {
        return;
    };
    let schema = format!("orm_seats_rules_rust_{}", std::process::id());
    let mut config: tokio_postgres::Config = dsn.parse().expect("the database's URL");
    let (admin, connection) = config
        .connect(tokio_postgres::NoTls)
        .await
        .expect("connect");
    tokio::spawn(connection);
    admin
        .batch_execute(&format!("CREATE SCHEMA {schema}"))
        .await
        .expect("create the schema");
    config.options(format!("-c search_path={schema},public"));
    let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
    let pool = deadpool_postgres::Pool::builder(manager)
        .max_size(2)
        .build()
        .expect("the pool");
    let ran = on_postgres(&pool).await;
    drop(pool);
    admin
        .batch_execute(&format!("DROP SCHEMA {schema} CASCADE"))
        .await
        .expect("drop the schema");
    ran.expect("the cases on Postgres");
    println!("the repositories ran on Postgres");
}

async fn on_postgres(pool: &deadpool_postgres::Pool) -> Result<(), Box<dyn std::error::Error>> {
    let mut client = pool.get().await?;
    client
        .batch_execute(include_str!("../postgres/create.sql"))
        .await?;
    let transaction = client.transaction().await?;
    cases!(postgres::Repositories::new(&transaction).unwrap(), awaited);
    transaction.commit().await?;
    Ok(())
}
