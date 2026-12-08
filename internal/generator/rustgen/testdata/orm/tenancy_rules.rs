//! A @tenantScoped table that composes behaviors (#923, D103):
//! fixture-workflow-db's Order, made a Workspace's, over the repositories
//! of both dialects. On a SQLite file the repository's statements alone
//! keep a row to its tenant. On Postgres, with
//! SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL set, the same cases run as a
//! role row-level security holds and as the database's own, a superuser no
//! policy holds. The SQLite repositories answer at once and the Postgres
//! ones are awaited, so the cases are written once and run through `$run`.
//!
//! A row is its tenant's. A Workflow transition, an update, a delete and a
//! hard delete of it, each of which the behaviors' core runs on the row,
//! answer the tenant the row is in. For another tenant the row is not
//! found, in the words of a key no row holds, and it stays as it was. With
//! no tenant each is `Error::NoTenant`, as a read is, and the system actor
//! moves a row of any tenant. tsgen's tenancy_behaviors.test.ts holds the
//! TypeScript repositories to the same.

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

/// The two tenants.
fn tenants() -> (TenantContext, TenantContext) {
    (
        TenantContext::for_test(ALPHA, Some("alpha.example.test".to_owned())),
        TenantContext::for_test(BETA, Some("beta.example.test".to_owned())),
    )
}

/// What a call of the row whose key is `key` answered, with the key
/// written as <key>.
fn said<T>(answered: &Result<T, Error>, key: &Value) -> String {
    let key = key.as_str().expect("a key");
    match answered {
        Ok(_) => "answered".to_owned(),
        Err(Error::NotFound(message)) => format!("not found ({})", message.replace(key, "<key>")),
        Err(Error::NoTenant(_)) => "no tenant".to_owned(),
        Err(other) => format!("{other:?}").replace(key, "<key>"),
    }
}

/// A row's title and status, or what its read answered.
fn held(read: &Result<Values, Error>, key: &Value) -> String {
    match read {
        Ok(row) => format!(
            "{}, {}",
            row["title"].as_str().unwrap_or("?"),
            row["status"].as_str().unwrap_or("?")
        ),
        Err(_) => said(read, key),
    }
}

/// The cases each setup is held to. `$open!(alpha)` and `$open!(beta)`
/// open the repositories in a tenant, `$open!(none)` in none, and
/// `$open!(system)` as the system actor; `$make!(alpha)` and `$make!(beta)`
/// answer the key of a new order of the tenant's, a draft named Desk; and
/// `$run` runs a call. Each case prints what it found, and the cases
/// answer those the setup did not meet.
macro_rules! cases {
    ($setup:expr, $open:ident, $make:ident, $run:ident) => {{
        let setup: &str = $setup;
        let none = WriteOptions::default();
        let mut unmet: Vec<String> = Vec::new();
        let ours = values(json!({"title": "Ours now"}));
        let paid = json!({"to": "paid"});

        // A key no row holds: an order of beta's, deleted.
        let gone = $make!(beta);
        $run!($open!(beta).order().unwrap().untyped().delete_one(&gone, &none)).expect("delete it");

        // Another tenant's call of a row finds it not there, as a call of a
        // key no row holds does, and leaves the row as it was.
        for call in ["transition", "update_one", "delete_one", "hard_delete_one"] {
            let key = $make!(alpha);
            let mut answers = Vec::new();
            for named in [&key, &gone] {
                let answered = match call {
                    "transition" => $run!($open!(beta).order().unwrap().untyped().operation("status", "transition", named, &paid, &none)).map(|_| ()),
                    "update_one" => $run!($open!(beta).order().unwrap().untyped().update_one(named, &ours, &none)).map(|_| ()),
                    "delete_one" => $run!($open!(beta).order().unwrap().untyped().delete_one(named, &none)),
                    _ => $run!($open!(beta).order().unwrap().untyped().hard_delete_one(named)),
                };
                answers.push(said(&answered, named));
            }
            let after = held(&$run!($open!(alpha).order().unwrap().untyped().get_one(&key)), &key);
            println!("{setup}: another tenant's {call}: {}; of a key no row holds: {}; the row after: {after}", answers[0], answers[1]);
            if !answers[0].starts_with("not found") || answers[0] != answers[1] || after != "Desk, draft" {
                unmet.push(format!("another tenant's {call}: {}; the row after: {after}", answers[0]));
            }
        }

        // With no tenant each call is NoTenant, as a read is, and the row
        // stays as it was.
        for call in ["get_one", "transition", "update_one", "delete_one", "hard_delete_one"] {
            let key = $make!(alpha);
            let answered = match call {
                "get_one" => $run!($open!(none).order().unwrap().untyped().get_one(&key)).map(|_| ()),
                "transition" => $run!($open!(none).order().unwrap().untyped().operation("status", "transition", &key, &paid, &none)).map(|_| ()),
                "update_one" => $run!($open!(none).order().unwrap().untyped().update_one(&key, &ours, &none)).map(|_| ()),
                "delete_one" => $run!($open!(none).order().unwrap().untyped().delete_one(&key, &none)),
                _ => $run!($open!(none).order().unwrap().untyped().hard_delete_one(&key)),
            };
            let answer = said(&answered, &key);
            let after = held(&$run!($open!(alpha).order().unwrap().untyped().get_one(&key)), &key);
            println!("{setup}: {call} with no tenant: {answer}; the row after: {after}");
            if answer != "no tenant" || after != "Desk, draft" {
                unmet.push(format!("{call} with no tenant: {answer}; the row after: {after}"));
            }
        }

        // Each tenant moves, updates and deletes its own.
        let key = $make!(alpha);
        let moved = $run!($open!(alpha).order().unwrap().untyped().operation("status", "transition", &key, &paid, &none));
        let updated = $run!($open!(alpha).order().unwrap().untyped().update_one(&key, &ours, &none));
        let read = $run!($open!(alpha).order().unwrap().untyped().get_one(&key));
        let deleted = $run!($open!(alpha).order().unwrap().untyped().delete_one(&key, &none));
        let after = $run!($open!(alpha).order().unwrap().untyped().get_one(&key));
        let theirs = $make!(beta);
        let other = $run!($open!(beta).order().unwrap().untyped().operation("status", "transition", &theirs, &paid, &none));
        let own = format!(
            "transition {:?}; update {}; the row {}; delete {}; the row after {}; the other tenant's own transition {:?}",
            moved.as_ref().ok(),
            said(&updated, &key),
            held(&read, &key),
            said(&deleted, &key),
            said(&after, &key),
            other.as_ref().ok()
        );
        println!("{setup}: a tenant's own: {own}");
        let to_paid = json!({"from": "draft", "to": "paid"});
        let met = moved.as_ref().ok() == Some(&to_paid)
            && updated.is_ok()
            && held(&read, &key) == "Ours now, paid"
            && deleted.is_ok()
            && matches!(after, Err(Error::NotFound(_)))
            && other.as_ref().ok() == Some(&to_paid);
        if !met {
            unmet.push(format!("a tenant's own: {own}"));
        }

        // The system actor, which reads every tenant's rows, moves a row of
        // any. It runs last: on Postgres it sets the transaction to read
        // past every tenant.
        let key = $make!(alpha);
        let moved = $run!($open!(system).order().unwrap().untyped().operation("status", "transition", &key, &paid, &none));
        println!("{setup}: the system actor's transition: {moved:?}");
        if moved.as_ref().ok() != Some(&to_paid) {
            unmet.push(format!("the system actor's transition: {moved:?}"));
        }
        unmet
    }};
}

#[test]
fn a_row_is_its_tenants_on_sqlite() {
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
    macro_rules! make {
        ($tenant:ident) => {
            open!($tenant)
                .order()
                .unwrap()
                .untyped()
                .create_one(&values(json!({"title": "Desk"})))
                .expect("an order")["id"]
                .clone()
        };
    }
    let unmet: Vec<String> = cases!("SQLite", open, make, at_once);
    assert!(unmet.is_empty(), "SQLite: {unmet:#?}");
    transaction.commit().expect("commit");
    println!("the repositories ran on SQLite");
}

#[tokio::test]
async fn a_row_is_its_tenants_on_postgres() {
    let Ok(dsn) = std::env::var("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") else {
        return;
    };
    let schema = format!("orm_tenancy_rules_rust_{}", std::process::id());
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
        // holds: the repository's statements keep the row to its tenant by
        // themselves.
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

/// The key of a new order of the tenant whose id is `id`, a draft named
/// Desk, as the repositories read it. The row is written with SQL: the
/// Postgres repositories do not yet create a row of a @tenantScoped table
/// that composes behaviors.
async fn an_order(
    transaction: &deadpool_postgres::Transaction<'_>,
    id: &str,
    tenant: &TenantContext,
) -> Result<Value, Box<dyn std::error::Error>> {
    transaction
        .execute("SELECT set_config('app.tenant_id', $1, true)", &[&id])
        .await?;
    let row = transaction
        .query_one(
            "INSERT INTO \"order\" (title, status, status_entered_at, tenant_id) \
             VALUES ('Desk', 'draft', now(), $1::text::uuid) RETURNING id::text",
            &[&id],
        )
        .await?;
    let key: String = row.get(0);
    let read = postgres::Repositories::new(transaction)?
        .with_tenant(tenant.clone())
        .order()?
        .untyped()
        .get_one(&Value::from(key))
        .await?;
    Ok(read["id"].clone())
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
    macro_rules! make {
        (alpha) => {
            an_order(&transaction, ALPHA, &alpha).await.expect("an order of alpha's")
        };
        (beta) => {
            an_order(&transaction, BETA, &beta).await.expect("an order of beta's")
        };
    }
    let unmet: Vec<String> = cases!(setup, open, make, awaited);
    transaction.commit().await?;
    if !unmet.is_empty() {
        return Err(format!("{setup}: {unmet:#?}").into());
    }
    Ok(())
}
