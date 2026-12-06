//! The generated wiring of fixture-audience-queue-api's Rust crate over
//! fixture-audience-queue-db listing sqlite first (D156, #734):
//! `Wired::run_audience_resolving`, the worker a generated Rust worker runs
//! for the pages' @audience queue, claims the queue on the database's
//! SQLite file and resolves a folder's pages after its change of audience
//! commits, a batch a write of the file. Until it runs, a page keeps the
//! audience it had; once it has, a page read shows the folder's new one.

use std::sync::Arc;
use std::time::{Duration, Instant};

use api::database_types::orm::sqlite::{rusqlite, Repositories};
use api::database_types::orm::{FindOptions, Values, WriteOptions};
use api::runtime::orm::sqlite::Database;
use api::runtime::orm::{AccessCaller, Error};
use api::runtime::worker::Options;
use api::runtime::{PrincipalKind, Shutdown};
use api::{Wire, Wired, WiringDeps};
use serde_json::{json, Value};

const ALICE: &str = "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90";
const BOB: &str = "6a1d4b63-9b6f-4d2c-8e2f-3a7a2c8d9e02";

/// How many pages the folder holds: more than one batch of
/// resolve_audience's.
const PAGES: i64 = 1234;

/// The implementation's Wire, which keeps every part as built.
struct Wiring;

impl Wire for Wiring {}

fn values(value: Value) -> Values {
    match value {
        Value::Object(members) => members,
        other => panic!("{other} is no object"),
    }
}

fn user(subject: &str) -> AccessCaller {
    AccessCaller {
        subject: Some(subject.to_owned()),
        kind: PrincipalKind::User,
        ..AccessCaller::default()
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn the_generated_worker_resolves_a_folders_pages_through_its_queue_on_sqlite() {
    let create_sql = std::env::var("AUDIENCE_CREATE_SQL").expect("AUDIENCE_CREATE_SQL names the build's sqlite/create.sql");
    // The file the API's config names (its database's URL, sqlite:<file>).
    let path = std::env::var("AUDIENCE_SQLITE_FILE").expect("AUDIENCE_SQLITE_FILE names the file");
    let _ = std::fs::remove_file(&path);
    rusqlite::Connection::open(&path)
        .and_then(|connection| connection.execute_batch(&std::fs::read_to_string(create_sql).expect("the build's sqlite/create.sql")))
        .expect("the file");
    let database = Arc::new(Database::open(&path).expect("open the file"));
    let ran = run(&database).await;
    drop(database);
    let _ = std::fs::remove_file(&path);
    ran.expect("the generated audience worker on SQLite");
    println!("the generated audience worker ran on SQLite");
}

async fn run(database: &Arc<Database>) -> Result<(), Box<dyn std::error::Error>> {
    // A folder of alice's, everyone's, holding PAGES pages that inherit its
    // audience, written in one statement.
    let (folder, key) = database.write(|connection| {
        let folder = Repositories::new(connection)?
            .acting(Some(ALICE.to_owned()))
            .with_access(user(ALICE))
            .untyped()
            .table("Folder")?
            .create_one(&values(json!({"name": "a large folder", "owner": ALICE, "audience": "everyone"})))?;
        let key: String = connection
            .query_row("SELECT id FROM folder WHERE name = 'a large folder'", [], |row| row.get(0))
            .map_err(|err| Error::Invalid(err.to_string()))?;
        connection
            .execute(
                "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?3) \
                 INSERT INTO page (folder_id, title, audience, created_by) SELECT ?1, 'page ' || i, 'inherit', ?2 FROM n",
                rusqlite::params![key, ALICE, PAGES],
            )
            .map_err(|err| Error::Invalid(err.to_string()))?;
        Ok::<_, Error>((folder["id"].clone(), key))
    })?;
    let visible = |who: &str| -> Result<u64, Box<dyn std::error::Error>> {
        let filter = values(json!({"folderId": {"eq": folder}}));
        let found = database.read(|connection| {
            Repositories::new(connection)?
                .acting(Some(ALICE.to_owned()))
                .with_access(user(who))
                .untyped()
                .table("Page")?
                .find_many(Some(&filter), &FindOptions { limit: Some(1), ..FindOptions::default() })
        })?;
        Ok(found.total.unwrap_or(u64::MAX))
    };
    let set_audience = |audience: &str| -> Result<(), Box<dyn std::error::Error>> {
        database.write(|connection| {
            Repositories::new(connection)?
                .acting(Some(ALICE.to_owned()))
                .with_access(user(ALICE))
                .untyped()
                .table("Folder")?
                .update_one(&folder, &values(json!({"audience": audience})), &WriteOptions::default())
        })?;
        Ok(())
    };
    let until = async |what: &str, want: u64, who: &str| -> Result<(), Box<dyn std::error::Error>> {
        let deadline = Instant::now() + Duration::from_secs(30);
        loop {
            let seen = visible(who)?;
            if seen == want {
                return Ok(());
            }
            if Instant::now() > deadline {
                return Err(format!("{what}: {who} sees {seen} pages, want {want}").into());
            }
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
    };

    println!("case: a folder's change of audience commits without its pages, which keep theirs until the worker runs");
    assert_eq!(visible(BOB)?, PAGES as u64);
    set_audience("private")?;
    assert_eq!(visible(BOB)?, PAGES as u64, "before the worker runs bob sees the pages he saw");
    let queued: i64 = database.read(|connection| {
        connection
            .query_row(
                "SELECT count(*) FROM audience_resolving_queue WHERE child_table = 'Page' AND parent_key = ?1",
                [&key],
                |row| row.get(0),
            )
            .map_err(|err| Error::Invalid(err.to_string()))
    })?;
    assert_eq!(queued, 1, "the folder's change enqueued it once");

    println!("case: the generated worker claims the folder's message and resolves its pages");
    let config = api::config::load_env_config().map_err(|err| err.to_string())?;
    let deps = WiringDeps { db: Arc::clone(database), config };
    let wired = Wired::new(&deps, Arc::new(Wiring)).map_err(|err| err.to_string())?;
    let shutdown = Shutdown::new();
    let worker = {
        let (wired, shutdown) = (wired.clone(), shutdown.clone());
        tokio::spawn(async move { wired.run_audience_resolving(Options::default(), shutdown).await })
    };
    until("the worker resolving the folder made private", 0, BOB).await?;
    assert_eq!(visible(ALICE)?, PAGES as u64);

    println!("case: a folder made everyone's again reaches its pages through the queue");
    set_audience("everyone")?;
    until("the worker resolving the folder made everyone's", PAGES as u64, BOB).await?;
    shutdown.cancel();
    worker.await?.map_err(|err| err.to_string())?;
    let left: i64 = database.read(|connection| {
        connection
            .query_row("SELECT count(*) FROM audience_resolving_queue WHERE state = 'ready'", [], |row| row.get(0))
            .map_err(|err| Error::Invalid(err.to_string()))
    })?;
    assert_eq!(left, 0, "no message is left ready");
    Ok(())
}
