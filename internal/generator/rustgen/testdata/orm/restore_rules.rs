//! A restore of a deleted row, with and without a patch of its own fields,
//! and the list of deleted rows (#1360): fixture-pt-routes-db's tables,
//! each made a Workspace's, over the repositories of both dialects. On a
//! SQLite file the repository's statements alone keep a row to its tenant.
//! On Postgres, with SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL set, the same
//! cases run as a role row-level security holds and as the database's own,
//! a superuser no policy holds. tsgen's restore.test.ts holds the
//! TypeScript repositories to the same.

use db::orm::postgres::{deadpool_postgres, tokio_postgres};
use db::orm::sqlite::rusqlite;
use db::orm::*;
use db::*;
use serde_json::{json, Value};
use superschematic_http_runtime::{orm::AccessCaller, PrincipalKind};

const ALICE: &str = "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90";
const BOB: &str = "6a1d4b63-9b6f-4d2c-8e2f-3a7a2c8d9e02";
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

/// A user's access (D156).
fn user(subject: &str) -> AccessCaller {
    AccessCaller {
        subject: Some(subject.to_owned()),
        kind: PrincipalKind::User,
        ..AccessCaller::default()
    }
}

/// What a restore answered.
fn said(answered: &Result<Values, Error>) -> &'static str {
    match answered {
        Ok(_) => "restored",
        Err(Error::ParentNotFound { .. }) => "parent not found",
        Err(Error::NotFound(_)) => "not found",
        Err(Error::NoTenant(_)) => "no tenant",
        Err(Error::NoUser) => "no user",
        Err(Error::VersionConflict(_)) => "conflict",
        Err(Error::AccessRefused { .. }) => "refused",
        Err(Error::Invalid(_)) => "invalid",
        Err(_) => "failed",
    }
}

/// The names of rows, in their order.
fn names(rows: &[Values]) -> Vec<&str> {
    rows.iter().map(|row| row["name"].as_str().unwrap()).collect()
}

/// The cases each setup is held to. `$open!(alice)` and `$open!(bob)` open
/// the repositories for a caller of alpha's, `$open!(beta)` for alice in
/// beta, `$open!(none)` for her in none, and `$open!(nobody)` for no one in
/// alpha; `$run` runs a call and `$stamp` sets when a folder was deleted.
macro_rules! cases {
    ($setup:expr, $open:ident, $run:ident, $stamp:ident) => {{
        let setup: &str = $setup;
        let none = WriteOptions::default();
        let nothing = Values::new();
        let bin = FindOptions { deleted_only: true, ..FindOptions::default() };
        macro_rules! create {
            ($row:tt) => {
                $run!($open!(alice).folder().unwrap().untyped().create_one(&values(json!($row)))).expect("a folder")["id"].clone()
            };
        }
        macro_rules! delete {
            ($key:expr) => {
                $run!($open!(alice).folder().unwrap().untyped().delete_one($key, &none)).expect("delete a folder")
            };
        }
        macro_rules! restore {
            ($who:ident, $key:expr, $patch:tt) => {
                $run!($open!($who).folder().unwrap().untyped().restore($key, &values(json!($patch)), &none))
            };
        }

        // A live row is not found, and so is another tenant's deleted one;
        // with no tenant, and with no acting user, a restore is refused.
        let plans = create!({"name": "Plans", "position": 1});
        assert_eq!(said(&restore!(alice, &plans, {})), "not found", "{setup}: a live row");
        delete!(&plans);
        assert_eq!(said(&restore!(beta, &plans, {})), "not found", "{setup}: another tenant's row");
        assert_eq!(said(&restore!(none, &plans, {})), "no tenant", "{setup}");
        let memo = $run!($open!(alice).memo().unwrap().untyped().create_one(&values(json!({"owner": ALICE, "text": "a"})))).expect("a memo")["id"].clone();
        $run!($open!(alice).memo().unwrap().untyped().delete_one(&memo, &none)).expect("delete the memo");
        assert_eq!(said(&$run!($open!(nobody).memo().unwrap().untyped().restore(&memo, &nothing, &none))), "no user", "{setup}");
        assert!($run!($open!(beta).folder().unwrap().untyped().find_many(None, &bin)).unwrap().rows.is_empty());

        // A version it is not at is a conflict; at its version it is back,
        // as its delete found it.
        let filter = values(json!({"id": {"eq": plans}}));
        let deleted = $run!($open!(alice).folder().unwrap().untyped().find_one(Some(&filter), &bin)).unwrap().expect("the deleted row");
        assert!(!deleted["deletedBy"].is_null());
        let at = |version: i64| WriteOptions { expected_version: Some(version), ..WriteOptions::default() };
        let version = deleted["_version"].as_i64().unwrap();
        assert_eq!(said(&$run!($open!(alice).folder().unwrap().untyped().restore(&plans, &nothing, &at(version - 1)))), "conflict", "{setup}");
        let key: IdentityUUID = serde_json::from_value(plans.clone()).unwrap();
        let back: FolderRow = $run!($open!(alice).folder().unwrap().restore(&key, &FolderUpdate::default(), &at(version))).expect("restore it");
        assert!(back.deleted_at.is_none() && back.deleted_by.is_none(), "{setup}");
        let live = $run!($open!(alice).folder().unwrap().untyped().get_one(&plans)).unwrap();
        assert_eq!(live["_version"], json!(version + 1), "{setup}");
        assert_eq!(live["updatedAt"], deleted["updatedAt"], "{setup}: a restore that sets nothing stamps no update");
        assert_eq!(said(&$run!($open!(alice).folder().unwrap().untyped().restore(&plans, &nothing, &at(version + 1)))), "not found", "{setup}");

        // Its name was taken while it was deleted, so a restore gives
        // another in the same statement.
        delete!(&plans);
        create!({"name": "Plans"});
        if setup == "SQLite" {
            // A failed statement ends a transaction on Postgres.
            assert_eq!(said(&restore!(alice, &plans, {})), "failed", "{setup}: a name another row took");
        }
        for patch in [json!({"deletedAt": null}), json!({"name": null}), json!({"tags": {"add": ["a"]}}), json!({"nothing": 1})] {
            let refused = $run!($open!(alice).folder().unwrap().untyped().restore(&plans, &values(patch.clone()), &none));
            assert_eq!(said(&refused), "invalid", "{setup}: {patch}");
        }
        let renamed = restore!(alice, &plans, {"name": "Plans, 2", "tags": ["a", "b"]}).expect("restore it renamed");
        assert_eq!((&renamed["name"], &renamed["position"], &renamed["tags"]), (&json!("Plans, 2"), &json!(1), &json!(["a", "b"])), "{setup}");
        assert_eq!(renamed["updatedBy"], renamed["createdBy"], "{setup}");

        // The deleted rows alone, the last deleted first unless sorted.
        for (i, name) in ["a", "b", "c"].iter().enumerate() {
            let key = create!({"name": *name, "position": i});
            delete!(&key);
            $stamp!(name, format!("2026-01-0{}T00:00:00.000Z", i + 1));
        }
        let all = $run!($open!(alice).folder().unwrap().untyped().find_many(None, &bin)).unwrap();
        assert_eq!((names(&all.rows), all.total), (vec!["c", "b", "a"], Some(3)), "{setup}");
        let sorted = FindOptions { order_by: vec![OrderBy::asc("position")], ..bin.clone() };
        let later = values(json!({"position": {"gte": 1}}));
        let all = $run!($open!(alice).folder().unwrap().untyped().find_many(Some(&later), &sorted)).unwrap();
        assert_eq!(names(&all.rows), ["b", "c"], "{setup}");
        let page = |after: Option<Value>| PageOptions { deleted_only: true, limit: Some(2), after, ..PageOptions::default() };
        let first = $run!($open!(alice).folder().unwrap().untyped().find_page(None, &page(None))).unwrap();
        assert_eq!(names(&first.rows), ["c", "b"], "{setup}");
        let second = $run!($open!(alice).folder().unwrap().untyped().find_page(None, &page(first.next.clone()))).unwrap();
        assert_eq!((names(&second.rows), second.next), (vec!["a"], None), "{setup}");
        restore!(alice, first.next.as_ref().unwrap(), {}).expect("restore the page's last row");
        let lost = $run!($open!(alice).folder().unwrap().untyped().find_page(None, &page(first.next)));
        assert!(matches!(lost, Err(Error::PageKey(_))), "{setup}: {lost:?}");

        // A table that keeps no deleted rows lists and restores none.
        assert!(matches!($run!($open!(alice).label().unwrap().untyped().find_many(None, &bin)), Err(Error::Invalid(_))));
        assert_eq!(said(&$run!($open!(alice).label().unwrap().untyped().restore(&plans, &nothing, &none))), "invalid", "{setup}");

        // One that composes a behavior restores through its core, held to
        // the same: its tenant, a user, its version, a deleted row and the
        // members an update takes.
        macro_rules! restore_slip {
            ($who:ident, $key:expr, $patch:tt, $options:expr) => {
                $run!($open!($who).slip().unwrap().untyped().restore($key, &values(json!($patch)), $options))
            };
        }
        let slip = $run!($open!(alice).slip().unwrap().untyped().create_one(&values(json!({"title": "One"})))).expect("a slip");
        let key = slip["id"].clone();
        assert_eq!(said(&restore_slip!(alice, &key, {}, &none)), "not found", "{setup}: a live slip");
        $run!($open!(alice).slip().unwrap().untyped().delete_one(&key, &none)).expect("delete the slip");
        assert_eq!(said(&restore_slip!(beta, &key, {}, &none)), "not found", "{setup}: another tenant's slip");
        assert_eq!(said(&restore_slip!(nobody, &key, {}, &none)), "no user", "{setup}");
        let filter = values(json!({"id": {"eq": key}}));
        let deleted = $run!($open!(alice).slip().unwrap().untyped().find_one(Some(&filter), &bin)).unwrap().expect("the deleted slip");
        let version = deleted["_version"].as_i64().expect("its version");
        assert_eq!(said(&restore_slip!(alice, &key, {}, &at(version - 1))), "conflict", "{setup}");
        for patch in [json!({"title": null}), json!({"deletedAt": null}), json!({"nothing": 1})] {
            let refused = $run!($open!(alice).slip().unwrap().untyped().restore(&key, &values(patch.clone()), &none));
            assert_eq!(said(&refused), "invalid", "{setup}: {patch}");
        }
        let back = restore_slip!(alice, &key, {"title": "Two"}, &at(version)).expect("restore the slip");
        assert_eq!((&back["title"], &back["number"]), (&json!("Two"), &slip["number"]), "{setup}");
        assert!(back["deletedAt"].is_null() && back["deletedBy"].is_null(), "{setup}: {back:?}");
        assert_eq!(back["_version"], json!(version + 1), "{setup}");
        assert_eq!(said(&restore_slip!(alice, &key, {}, &none)), "not found", "{setup}: restored already");
        assert_eq!($run!($open!(alice).slip().unwrap().untyped().get_one(&key)).expect("the slip is live"), back, "{setup}");

        // Who reads a deleted row and may not write it is refused the
        // level, and who does not see it finds none.
        let read = create!({"name": "Read", "audience": "named", "audienceNamed": [BOB]});
        let kept = create!({"name": "Kept", "audience": "private"});
        let shared = create!({"name": "Shared", "audience": "named", "audienceNamed": [BOB], "audienceEdit": [BOB]});
        for key in [&read, &kept, &shared] {
            delete!(key);
        }
        assert_eq!(said(&restore!(bob, &read, {})), "refused", "{setup}");
        assert_eq!(said(&restore!(bob, &kept, {})), "not found", "{setup}");
        let seen = $run!($open!(bob).folder().unwrap().untyped().find_many(None, &bin)).unwrap();
        let mut found = names(&seen.rows);
        found.sort_unstable();
        assert_eq!((found, seen.total), (vec!["Read", "Shared"], Some(2)), "{setup}");

        // A patch that moves the row is held to the parent it names, and
        // one that shares it to its owner, as an update's are.
        let readable = create!({"name": "Readable parent", "audience": "named", "audienceNamed": [BOB]});
        let hidden = create!({"name": "Hidden parent", "audience": "private"});
        let edited = create!({"name": "Open parent", "audience": "named", "audienceNamed": [BOB], "audienceEdit": [BOB]});
        let gone = create!({"name": "Deleted parent", "audience": "named", "audienceNamed": [BOB], "audienceEdit": [BOB]});
        delete!(&gone);
        assert_eq!(said(&restore!(bob, &shared, {"parentId": readable})), "refused", "{setup}");
        assert_eq!(said(&restore!(bob, &shared, {"parentId": hidden})), "parent not found", "{setup}");
        assert_eq!(said(&restore!(bob, &shared, {"parentId": gone})), "parent not found", "{setup}");
        assert_eq!(said(&restore!(bob, &shared, {"audience": "everyone"})), "refused", "{setup}");
        let moved = restore!(bob, &shared, {"parentId": edited}).expect("restore it under a parent bob edits");
        assert_eq!(moved["parentId"], edited, "{setup}");
    }};
}

#[test]
fn a_restore_and_a_list_of_deleted_rows_on_sqlite() {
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
        (alice) => {
            open!(none).with_tenant(alpha.clone())
        };
        (bob) => {
            sqlite::Repositories::new(&transaction)
                .expect("the repositories")
                .acting(Some(BOB.to_owned()))
                .with_access(user(BOB))
                .with_tenant(alpha.clone())
        };
        (beta) => {
            open!(none).with_tenant(beta.clone())
        };
        (nobody) => {
            sqlite::Repositories::new(&transaction)
                .expect("the repositories")
                .with_tenant(alpha.clone())
        };
        (none) => {
            sqlite::Repositories::new(&transaction)
                .expect("the repositories")
                .acting(Some(ALICE.to_owned()))
                .with_access(user(ALICE))
        };
    }
    macro_rules! stamp {
        ($name:expr, $at:expr) => {
            transaction
                .execute("UPDATE folder SET deleted_at = ?1 WHERE name = ?2", rusqlite::params![$at, $name])
                .expect("stamp the delete")
        };
    }
    cases!("SQLite", open, at_once, stamp);
    transaction.commit().expect("commit");
    println!("the repositories ran on SQLite");
}

#[tokio::test]
async fn a_restore_and_a_list_of_deleted_rows_on_postgres() {
    let Ok(dsn) = std::env::var("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") else {
        return;
    };
    let schema = format!("orm_restore_rules_rust_{}", std::process::id());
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
        (alice) => {
            open!(none).with_tenant(alpha.clone())
        };
        (bob) => {
            postgres::Repositories::new(&transaction)
                .expect("the repositories")
                .acting(Some(BOB.to_owned()))
                .with_access(user(BOB))
                .with_tenant(alpha.clone())
        };
        (beta) => {
            open!(none).with_tenant(beta.clone())
        };
        (nobody) => {
            postgres::Repositories::new(&transaction)
                .expect("the repositories")
                .with_tenant(alpha.clone())
        };
        (none) => {
            postgres::Repositories::new(&transaction)
                .expect("the repositories")
                .acting(Some(ALICE.to_owned()))
                .with_access(user(ALICE))
        };
    }
    macro_rules! stamp {
        ($name:expr, $at:expr) => {
            transaction
                .batch_execute(&format!("UPDATE folder SET deleted_at = '{}' WHERE name = '{}'", $at, $name))
                .await
                .expect("stamp the delete")
        };
    }
    cases!(setup, open, awaited, stamp);
    // The next setup finds no folder of this one's.
    transaction.rollback().await?;
    Ok(())
}
