//! Pool's pick in fixture-pool-guests-db, a database that marks which of its
//! users are guests (#1260, #1360), through the generated repositories of
//! both dialects. A runner is never public and no link opens it, so its
//! everyone is every caller but a guest: a behavior caller of repositories
//! opened for no one, a behavior worker's among them, picks one, and one
//! that says it is a guest, or acts for one, does not. A desk may be public,
//! so its everyone is the members, whom nothing says a behavior caller is one
//! of: it picks the public desk. The Go and TypeScript repositories' tests
//! run the same cases. Postgres needs
//! SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL.

use db::orm::postgres::{deadpool_postgres, tokio_postgres};
use db::orm::sqlite::rusqlite;
use db::orm::*;
use serde_json::{json, Value};
use superschematic_http_runtime::orm::{AccessCaller, Caller};
use superschematic_http_runtime::PrincipalKind;

const ALICE: &str = "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90";
const BOB: &str = "6a1d4b63-9b6f-4d2c-8e2f-3a7a2c8d9e02";
const AGENT: &str = "9d407e96-ce92-4a5f-b152-6dad5fb0c135";

macro_rules! at_once {
    ($call:expr) => {
        $call
    };
}

macro_rules! awaited {
    ($call:expr) => {
        $call.await
    };
}

fn values(value: Value) -> Values {
    match value {
        Value::Object(members) => members,
        other => panic!("{other} is no object"),
    }
}

fn named(subject: &str) -> Caller {
    Caller { subject: subject.to_owned(), ..Caller::default() }
}

fn agent_for(kind: &str) -> Caller {
    Caller {
        kind: Some("agent".to_owned()),
        acting_for: Some(BOB.to_owned()),
        acting_for_kind: Some(kind.to_owned()),
        ..named(AGENT)
    }
}

/// The access of a user, a guest or not.
fn user(guest: bool) -> AccessCaller {
    AccessCaller { subject: Some(BOB.to_owned()), kind: PrincipalKind::User, guest, ..AccessCaller::default() }
}

/// `$open!()` opens the repositories for no one, and `$run` runs a call.
macro_rules! cases {
    ($open:ident, $run:ident) => {{
        // Each pool has its owner's own member, then one for everyone that
        // no agent run sees and one for everyone; a desk of rank 4 is public.
        let setup = $open!().acting(Some(ALICE.to_owned()));
        for (rank, audience, agents) in [
            (1, "private", "followRole"),
            (2, "everyone", "none"),
            (3, "everyone", "followRole"),
            (4, "public", "followRole"),
        ] {
            let row = values(json!({"owner": ALICE, "rank": rank, "audience": audience, "agentAccess": agents}));
            if audience != "public" {
                $run!(setup.runner().unwrap().untyped().create_one(&row)).expect("a runner");
            }
            $run!(setup.desk().unwrap().untyped().create_one(&row)).expect("a desk");
        }
        let guest = || Caller { kind: Some("guest".to_owned()), ..named(BOB) };
        let marked = || Caller { guest: true, ..named(BOB) };
        for (who, by, runner, desk) in [
            ("no caller", $open!(), json!(1), 1),
            ("the system actor", $open!().as_system(), json!(1), 1),
            ("a member", $open!().with_access(user(false)), json!(2), 2),
            ("a guest", $open!().with_access(user(true)), Value::Null, 4),
            ("a behavior caller", $open!().with_caller(named(BOB)), json!(2), 4),
            ("a behavior caller on the system actor's repositories", $open!().as_system().with_caller(named(BOB)), json!(2), 4),
            ("the acting user", $open!().acting(Some(BOB.to_owned())), json!(2), 4),
            ("the owner as the behavior caller", $open!().with_caller(named(ALICE)), json!(1), 1),
            ("a behavior worker", $open!().with_caller(named("desk-api/RunnerPool")), json!(2), 4),
            ("an agent run that acts for a user", $open!().with_caller(agent_for("user")), json!(3), 4),
            ("an agent run that acts for a guest", $open!().with_caller(agent_for("guest")), Value::Null, 4),
            ("a guest as the behavior caller", $open!().with_caller(guest()), Value::Null, 4),
            ("a behavior caller marked a guest", $open!().with_caller(marked()), Value::Null, 4),
            ("a guest and the owner as the behavior caller", $open!().with_access(user(true)).with_caller(named(ALICE)), Value::Null, 4),
        ] {
            let picked = $run!(by.runner().unwrap().untyped().table_operation("pool", "pick", &json!({}))).expect("pick a runner");
            assert_eq!(picked["member"]["order"], runner, "the runner picked as {who}: {picked}");
            let picked = $run!(by.desk().unwrap().untyped().table_operation("pool", "pick", &json!({}))).expect("pick a desk");
            assert_eq!(picked["member"]["order"], json!(desk), "the desk picked as {who}: {picked}");
        }
    }};
}

#[test]
fn a_pool_with_guests_on_sqlite() {
    let mut connection = rusqlite::Connection::open_in_memory().expect("open");
    connection.execute_batch(include_str!("../create.sql")).expect("the SQLite DDL");
    let transaction = connection
        .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
        .expect("begin");
    macro_rules! open {
        () => {
            sqlite::Repositories::new(&transaction).expect("the repositories")
        };
    }
    cases!(open, at_once);
    transaction.commit().expect("commit");
    println!("the repositories ran on SQLite");
}

#[tokio::test]
async fn a_pool_with_guests_on_postgres() {
    let Ok(dsn) = std::env::var("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") else {
        return;
    };
    let schema = format!("orm_pool_guests_rust_{}", std::process::id());
    let mut config: tokio_postgres::Config = dsn.parse().expect("the database's URL");
    let (admin, connection) = config.connect(tokio_postgres::NoTls).await.expect("connect");
    tokio::spawn(connection);
    admin.batch_execute(&format!("CREATE SCHEMA {schema}")).await.expect("create the schema");
    config.options(format!("-c search_path={schema},public"));
    let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
    let pool = deadpool_postgres::Pool::builder(manager).max_size(1).build().expect("the pool");
    // In a task of its own, so a case that fails still drops the schema.
    let ran = tokio::spawn(on_postgres(pool)).await;
    admin.batch_execute(&format!("DROP SCHEMA {schema} CASCADE")).await.expect("drop the schema");
    ran.expect("the cases on Postgres");
    println!("the repositories ran on Postgres");
}

async fn on_postgres(pool: deadpool_postgres::Pool) {
    let mut client = pool.get().await.expect("a client");
    client.batch_execute(include_str!("../postgres/create.sql")).await.expect("the Postgres DDL");
    let transaction = client.transaction().await.expect("begin");
    macro_rules! open {
        () => {
            postgres::Repositories::new(&transaction).expect("the repositories")
        };
    }
    cases!(open, awaited);
    transaction.commit().await.expect("commit");
}
