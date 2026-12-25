//! The generated wiring of fixture-audience-queue-api's Rust crate where
//! every table is a tenant's (#1360, #734): `Wired::run_audience_resolving`
//! resolves a folder's pages though its message names no tenant and
//! row-level security holds its role.

use std::sync::Arc;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use api::database_types::orm::postgres::{deadpool_postgres, tokio_postgres, Repositories};
use api::database_types::orm::{FindOptions, Values, WriteOptions};
use api::runtime::orm::AccessCaller;
use api::runtime::tenancy::TenantContext;
use api::runtime::worker::Options;
use api::runtime::{PrincipalKind, Shutdown};
use api::{Wire, Wired, WiringDeps};
use serde_json::{json, Value};

const ALICE: &str = "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90";
const BOB: &str = "6a1d4b63-9b6f-4d2c-8e2f-3a7a2c8d9e02";
const ALPHA: &str = "00000000-0000-4000-8000-0000000000a1";
const BETA: &str = "00000000-0000-4000-8000-0000000000b2";

/// How many pages a folder holds: more than one batch of resolve_audience's.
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

/// Runs `work` on the repositories of `who` in `tenant`, in a transaction.
async fn acting<T>(
    pool: &deadpool_postgres::Pool,
    tenant: &str,
    who: &str,
    work: impl AsyncFnOnce(&Repositories<'_, deadpool_postgres::Transaction<'_>>) -> T,
) -> T {
    let mut client = pool.get().await.unwrap();
    let tx = client.transaction().await.unwrap();
    let access = AccessCaller { subject: Some(who.to_owned()), kind: PrincipalKind::User, ..AccessCaller::default() };
    let repositories = Repositories::new(&tx)
        .unwrap()
        .acting(Some(who.to_owned()))
        .with_tenant(TenantContext::for_test(tenant, None))
        .with_access(access);
    let out = work(&repositories).await;
    drop(repositories);
    tx.commit().await.unwrap();
    out
}

/// How many pages `who` reads in `tenant`.
async fn reads(pool: &deadpool_postgres::Pool, tenant: &str, who: &str) -> i64 {
    acting(pool, tenant, who, async |r| {
        let one = FindOptions { limit: Some(1), ..FindOptions::default() };
        let page = r.page().unwrap().untyped().find_many(None, &one).await.unwrap();
        i64::try_from(page.total.unwrap()).unwrap()
    })
    .await
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn the_generated_worker_resolves_the_rows_of_every_tenant() {
    let url = std::env::var("AUDIENCE_TEST_DATABASE_URL").expect("AUDIENCE_TEST_DATABASE_URL names the database");
    let ddl = std::env::var("AUDIENCE_CREATE_SQL").expect("AUDIENCE_CREATE_SQL names the build's create.sql");
    let mut config: tokio_postgres::Config = url.parse().unwrap();
    let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
    let schema = format!("audience_tenants_rust_{nanos}");
    config.options(format!("-c search_path={schema},public"));
    let (owner, connection) = config.connect(tokio_postgres::NoTls).await.unwrap();
    tokio::spawn(connection);
    owner.batch_execute(&format!("CREATE SCHEMA {schema}")).await.unwrap();
    owner.batch_execute(&std::fs::read_to_string(ddl).unwrap()).await.unwrap();
    owner
        .batch_execute(&format!(
            "INSERT INTO workspace (id, name) VALUES ('{ALPHA}', 'Alpha'), ('{BETA}', 'Beta');
             CREATE ROLE {schema} LOGIN PASSWORD 'tenancy' NOSUPERUSER NOBYPASSRLS;
             GRANT USAGE ON SCHEMA {schema} TO {schema};
             GRANT ALL ON ALL TABLES IN SCHEMA {schema} TO {schema};
             GRANT ALL ON ALL SEQUENCES IN SCHEMA {schema} TO {schema}"
        ))
        .await
        .unwrap();
    config.user(&schema).password("tenancy");
    let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
    // One connection for the worker, so a setting it left behind would show.
    let pool = deadpool_postgres::Pool::builder(manager).max_size(3).build().unwrap();
    let held = tokio::spawn({
        let pool = pool.clone();
        async move { run(&pool).await }
    })
    .await;
    pool.close();
    owner
        .batch_execute(&format!("DROP SCHEMA {schema} CASCADE; DROP OWNED BY {schema}; DROP ROLE {schema}"))
        .await
        .unwrap();
    held.expect("the generated audience worker in tenants");
    println!("the generated audience worker ran in tenants");
}

async fn run(pool: &deadpool_postgres::Pool) {
    // A folder of alice's in each tenant, everyone's, and its pages.
    let mut folders = Vec::new();
    for tenant in [ALPHA, BETA] {
        let folder = acting(pool, tenant, ALICE, async |r| {
            let folder = values(json!({"name": "a large folder", "owner": ALICE, "audience": "everyone"}));
            r.folder().unwrap().untyped().create_one(&folder).await.unwrap()["id"].clone()
        })
        .await;
        let mut client = pool.get().await.unwrap();
        let tx = client.transaction().await.unwrap();
        tx.execute("SELECT set_config('app.tenant_id', $1, true)", &[&tenant]).await.unwrap();
        tx.execute(
            "INSERT INTO page (tenant_id, folder_id, title, audience, created_at, created_by) \
             SELECT $1::text::uuid, id, 'page ' || n, 'inherit', now(), $2::text::uuid FROM folder, generate_series(1, $3::bigint) AS n",
            &[&tenant, &ALICE, &PAGES],
        )
        .await
        .unwrap();
        tx.commit().await.unwrap();
        folders.push(folder);
    }
    assert_eq!(reads(pool, ALPHA, BOB).await, PAGES);

    let config = api::config::load_env_config().unwrap();
    let deps = WiringDeps { db: pool.clone(), config };
    let wired = Wired::new(&deps, Arc::new(Wiring)).unwrap();
    let shutdown = Shutdown::new();
    let worker = {
        let (wired, shutdown) = (wired.clone(), shutdown.clone());
        tokio::spawn(async move { wired.run_audience_resolving(Options::default(), shutdown).await.unwrap() })
    };
    for (audience, want) in [("private", 0), ("everyone", PAGES), ("private", 0)] {
        acting(pool, ALPHA, ALICE, async |r| {
            let change = values(json!({ "audience": audience }));
            r.folder().unwrap().untyped().update_one(&folders[0], &change, &WriteOptions::default()).await.unwrap()
        })
        .await;
        let deadline = Instant::now() + Duration::from_secs(20);
        loop {
            let seen = reads(pool, ALPHA, BOB).await;
            if seen == want {
                break;
            }
            assert!(Instant::now() < deadline, "bob reads {seen} pages of a folder made {audience}, want {want}");
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
        assert_eq!(reads(pool, ALPHA, ALICE).await, PAGES, "alice reads her own folder's pages");
        assert_eq!(reads(pool, BETA, BOB).await, PAGES, "the other tenant's folder is as it was");
    }
    shutdown.cancel();
    worker.await.unwrap();
    // What the worker told the policies ended with its transactions: no
    // connection of the pool reads a tenant's rows without naming one.
    let mut clients = Vec::new();
    for _ in 0..3 {
        let client = pool.get().await.unwrap();
        let pages: i64 = client.query_one("SELECT count(*) FROM page", &[]).await.unwrap().get(0);
        assert_eq!(pages, 0, "a connection still passes the policies");
        clients.push(client);
    }
}
