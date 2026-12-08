//! A merge of two rows of a @tenantScoped table (#923, D147):
//! fixture-merge-sqlite-db's Label, each of the fixture's tables made a
//! Workspace's, over the repositories of both dialects. On a SQLite file
//! the repository's statements alone keep a row to its tenant. On
//! Postgres, with SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL set, the same
//! cases run as a role row-level security holds and as the database's
//! own, a superuser no policy holds. The SQLite repositories answer at
//! once and the Postgres ones are awaited, so the cases are written once
//! and run through `$run`.
//!
//! A merge folds one row of a tenant into another row of that tenant. A
//! merge that names another tenant's row, as the row merged away or as the
//! row that stays, is not found, in the words of a key no row holds, and
//! writes nothing. With no tenant it is `Error::NoTenant`, and the system
//! actor folds two rows of any one tenant. tsgen's tenancy_merge.test.ts
//! holds the TypeScript repositories to the same.

use db::orm::postgres::{deadpool_postgres, tokio_postgres};
use db::orm::sqlite::rusqlite;
use db::orm::*;
use serde_json::{json, Value};

const ALICE: &str = "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90";
const ALPHA: &str = "11111111-1111-4111-8111-111111111111";
const BETA: &str = "22222222-2222-4222-8222-222222222222";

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

/// A map of members.
fn values(value: Value) -> Values {
    match value {
        Value::Object(members) => members,
        other => panic!("{other} is no object"),
    }
}

/// A label's row to create.
fn label(name: &str) -> Values {
    values(json!({"name": name}))
}

/// The two tenants.
fn tenants() -> (TenantContext, TenantContext) {
    (
        TenantContext::for_test(ALPHA, Some("alpha.example.test".to_owned())),
        TenantContext::for_test(BETA, Some("beta.example.test".to_owned())),
    )
}

/// What a merge answered, with each of `keys` written as <key>.
fn said<T>(answered: &Result<T, Error>, keys: &[&Value]) -> String {
    let named = |text: String| {
        keys.iter()
            .fold(text, |text, key| text.replace(key.as_str().expect("a key"), "<key>"))
    };
    match answered {
        Ok(_) => "answered".to_owned(),
        Err(Error::NotFound(message)) => named(format!("not found ({message})")),
        Err(Error::NoTenant(_)) => "no tenant".to_owned(),
        Err(other) => named(format!("{other:?}")),
    }
}

/// A label's name, or what its read answered.
fn held(read: &Result<Values, Error>) -> String {
    match read {
        Ok(row) => row["name"].as_str().unwrap_or("?").to_owned(),
        Err(Error::NotFound(_)) => "not found".to_owned(),
        Err(other) => format!("{other:?}"),
    }
}

/// The cases each setup is held to. `$open!(alpha)` and `$open!(beta)`
/// open the repositories in a tenant, `$open!(none)` in none, and
/// `$open!(system)` as the system actor; `$run` runs a call. Each case
/// prints what it found, and the cases answer those the setup did not
/// meet.
macro_rules! cases {
    ($setup:expr, $open:ident, $run:ident) => {{
        let setup: &str = $setup;
        let none = WriteOptions::default();
        let mut unmet: Vec<String> = Vec::new();

        // A key no live row holds: a label of beta's, deleted.
        let gone = $run!($open!(beta).label().unwrap().untyped().create_one(&label("gone"))).expect("a label of beta's")["id"].clone();
        $run!($open!(beta).label().unwrap().untyped().delete_one(&gone, &none)).expect("delete it");

        // A merge that names another tenant's row, as the row that stays or
        // as the row merged away, finds it not there, as one that names a
        // key no row holds does, and every label stays as it was.
        for place in ["the row that stays", "the row merged away"] {
            let theirs = $run!($open!(alpha).label().unwrap().untyped().create_one(&label("bug"))).expect("a label of alpha's")["id"].clone();
            let mut answers = Vec::new();
            let mut own_after = Vec::new();
            for named in [&theirs, &gone] {
                let own = $run!($open!(beta).label().unwrap().untyped().create_one(&label("ours"))).expect("a label of beta's")["id"].clone();
                let answered = match place {
                    "the row that stays" => $run!($open!(beta).label().unwrap().untyped().merge_into(&own, named)),
                    _ => $run!($open!(beta).label().unwrap().untyped().merge_into(named, &own)),
                };
                answers.push(said(&answered, &[named, &own]));
                own_after.push(held(&$run!($open!(beta).label().unwrap().untyped().get_one(&own))));
            }
            let after = held(&$run!($open!(alpha).label().unwrap().untyped().get_one(&theirs)));
            println!(
                "{setup}: a merge with another tenant's row as {place}: {}; with a key no row holds: {}; that row after: {after}; the merging tenant's own after: {}",
                answers[0], answers[1], own_after[0]
            );
            if !answers[0].starts_with("not found") || answers[0] != answers[1] || after != "bug" || own_after != ["ours", "ours"] {
                unmet.push(format!(
                    "a merge with another tenant's row as {place}: {}; that row after: {after}; the merging tenant's own after: {}",
                    answers[0], own_after[0]
                ));
            }
        }

        // With no tenant a merge is NoTenant, and both labels stay.
        let bug = $run!($open!(alpha).label().unwrap().untyped().create_one(&label("bug"))).expect("a label of alpha's")["id"].clone();
        let defect = $run!($open!(alpha).label().unwrap().untyped().create_one(&label("defect"))).expect("a label of alpha's")["id"].clone();
        let answered = $run!($open!(none).label().unwrap().untyped().merge_into(&defect, &bug));
        let answer = said(&answered, &[&defect, &bug]);
        let after = held(&$run!($open!(alpha).label().unwrap().untyped().get_one(&defect)));
        println!("{setup}: a merge with no tenant: {answer}; the row merged away after: {after}");
        if answer != "no tenant" || after != "defect" {
            unmet.push(format!("a merge with no tenant: {answer}; the row merged away after: {after}"));
        }

        // Each tenant folds its own.
        let folded = $run!($open!(alpha).label().unwrap().untyped().merge_into(&defect, &bug));
        let after = held(&$run!($open!(alpha).label().unwrap().untyped().get_one(&defect)));
        let spare = $run!($open!(beta).label().unwrap().untyped().create_one(&label("spare"))).expect("a label of beta's")["id"].clone();
        let ours = $run!($open!(beta).label().unwrap().untyped().create_one(&label("ours"))).expect("a label of beta's")["id"].clone();
        let other = $run!($open!(beta).label().unwrap().untyped().merge_into(&spare, &ours));
        let own = format!(
            "{}; the row merged away after: {after}; the other tenant's own merge: {}",
            said(&folded, &[&defect, &bug]),
            said(&other, &[&spare, &ours])
        );
        println!("{setup}: a tenant's own merge: {own}");
        if folded.is_err() || after != "not found" || other.is_err() {
            unmet.push(format!("a tenant's own merge: {own}"));
        }

        // The system actor, which reads every tenant's rows, folds two rows
        // of a tenant. It runs last: on Postgres it sets the transaction to
        // read past every tenant.
        let first = $run!($open!(alpha).label().unwrap().untyped().create_one(&label("first"))).expect("a label of alpha's")["id"].clone();
        let second = $run!($open!(alpha).label().unwrap().untyped().create_one(&label("second"))).expect("a label of alpha's")["id"].clone();
        let folded = $run!($open!(system).label().unwrap().untyped().merge_into(&second, &first));
        let answer = said(&folded, &[&second, &first]);
        println!("{setup}: the system actor's merge: {answer}");
        if folded.is_err() {
            unmet.push(format!("the system actor's merge: {answer}"));
        }
        unmet
    }};
}

#[test]
fn a_merge_is_within_a_tenant_on_sqlite() {
    let mut connection = rusqlite::Connection::open_in_memory().expect("open");
    connection
        .execute_batch(include_str!("../create.sql"))
        .expect("the SQLite DDL");
    let transaction = connection
        .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
        .expect("begin");
    let (alpha, beta) = tenants();
    for (id, name) in [(ALPHA, "Alpha"), (BETA, "Beta")] {
        sqlite::Repositories::new(&transaction)
            .expect("the repositories")
            .workspace()
            .unwrap()
            .untyped()
            .create_one(&values(json!({"id": id, "name": name})))
            .expect("a workspace");
    }
    macro_rules! open {
        (alpha) => {
            open!(none).with_tenant(alpha.clone())
        };
        (beta) => {
            open!(none).with_tenant(beta.clone())
        };
        (none) => {
            sqlite::Repositories::new(&transaction)
                .expect("the repositories")
                .acting(Some(ALICE.to_owned()))
        };
        (system) => {
            sqlite::Repositories::new(&transaction)
                .expect("the repositories")
                .as_system()
        };
    }
    let unmet: Vec<String> = cases!("SQLite", open, at_once);
    assert!(unmet.is_empty(), "SQLite: {unmet:#?}");
    transaction.commit().expect("commit");
    println!("the repositories ran on SQLite");
}

#[tokio::test]
async fn a_merge_is_within_a_tenant_on_postgres() {
    let Ok(dsn) = std::env::var("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") else {
        return;
    };
    let schema = format!("orm_tenancy_merge_rules_rust_{}", std::process::id());
    let role = format!("{schema}_app");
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
    let pool = |config: tokio_postgres::Config| {
        deadpool_postgres::Pool::builder(deadpool_postgres::Manager::new(config, tokio_postgres::NoTls))
            .max_size(2)
            .build()
            .expect("the pool")
    };
    // A role that is no superuser and does not bypass row-level security,
    // as an application's is: the tables' policies hold it.
    let mut app = config.clone();
    app.user(&role).password("tenancy");
    let (owner, app) = (pool(config), pool(app));
    let ran = async {
        let mut client = owner.get().await?;
        client
            .batch_execute(include_str!("../postgres/create.sql"))
            .await?;
        client
            .batch_execute(&format!(
                "CREATE ROLE {role} LOGIN PASSWORD 'tenancy' NOSUPERUSER NOBYPASSRLS; \
                 GRANT USAGE ON SCHEMA {schema} TO {role}; \
                 GRANT ALL ON ALL TABLES IN SCHEMA {schema} TO {role}; \
                 GRANT ALL ON ALL SEQUENCES IN SCHEMA {schema} TO {role}"
            ))
            .await?;
        let transaction = client.transaction().await?;
        for (id, name) in [(ALPHA, "Alpha"), (BETA, "Beta")] {
            postgres::Repositories::new(&transaction)?
                .workspace()?
                .untyped()
                .create_one(&values(json!({"id": id, "name": name})))
                .await?;
        }
        transaction.commit().await?;
        drop(client);
        on_postgres("Postgres, as a role row-level security holds", &app).await?;
        // The test database's own role is a superuser, which no policy
        // holds: the repository's statements keep the rows to their tenant
        // by themselves.
        on_postgres("Postgres, as a role no policy holds", &owner).await?;
        Ok::<(), Box<dyn std::error::Error>>(())
    }
    .await;
    drop((owner, app));
    admin
        .batch_execute(&format!(
            "DROP SCHEMA {schema} CASCADE; DROP OWNED BY {role}; DROP ROLE {role}"
        ))
        .await
        .expect("drop the schema and the role");
    ran.expect("the cases on Postgres");
    println!("the repositories ran on Postgres");
}

async fn on_postgres(setup: &str, pool: &deadpool_postgres::Pool) -> Result<(), Box<dyn std::error::Error>> {
    let (alpha, beta) = tenants();
    let mut client = pool.get().await?;
    let transaction = client.transaction().await?;
    macro_rules! open {
        (alpha) => {
            open!(none).with_tenant(alpha.clone())
        };
        (beta) => {
            open!(none).with_tenant(beta.clone())
        };
        (none) => {
            postgres::Repositories::new(&transaction)
                .expect("the repositories")
                .acting(Some(ALICE.to_owned()))
        };
        (system) => {
            postgres::Repositories::new(&transaction)
                .expect("the repositories")
                .as_system()
        };
    }
    let unmet: Vec<String> = cases!(setup, open, awaited);
    transaction.commit().await?;
    if !unmet.is_empty() {
        return Err(format!("{setup}: {unmet:#?}").into());
    }
    Ok(())
}
