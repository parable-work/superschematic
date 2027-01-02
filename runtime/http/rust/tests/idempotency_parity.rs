//! Idempotency keys (D140) held to `runtime/http/testdata/idempotency_parity.json`,
//! as the Go runtime's `idempotency` package and the TypeScript runtime's
//! `idempotency.ts` are: `is_key`, `lookup` and `request_hash` answer each
//! vector, and each store each scenario: the memory store always, the
//! SQLite store with the `sqlite` feature, and the Postgres store with the
//! `postgres` feature on the database `SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL`
//! names, which it skips without.

use std::path::Path;
use std::sync::Arc;

use serde_json::Value;
use superschematic_http_runtime::idempotency::{
    is_key, lookup, request_hash, Attempt, Begin, Columns, MemoryStore, Store, Table,
};

const VECTORS: &str = "../testdata/idempotency_parity.json";

/// The reserved table as a DB schema's naming writes it.
#[cfg_attr(not(any(feature = "sqlite", feature = "postgres")), allow(dead_code))]
const NAMES: Table = Table {
    table: "idempotency_key",
    columns: Columns {
        lookup: "lookup",
        operation: "operation",
        principal: "principal",
        key: "key",
        request_hash: "request_hash",
        state: "state",
        status: "status",
        body: "body",
        started_at: "started_at",
        expires_at: "expires_at",
    },
    tenant: None,
};

fn vectors() -> Value {
    let path = Path::new(env!("CARGO_MANIFEST_DIR")).join(VECTORS);
    let text = std::fs::read_to_string(&path)
        .unwrap_or_else(|err| panic!("read {}: {err}", path.display()));
    serde_json::from_str(&text).unwrap()
}

/// The reserved table as the SQL generator writes it for a dialect: the
/// times and the status are numbers.
#[cfg_attr(not(any(feature = "sqlite", feature = "postgres")), allow(dead_code))]
fn ddl(table: &str, number: &str) -> String {
    format!(
        r#"CREATE TABLE "{table}" (
  "lookup" TEXT NOT NULL UNIQUE, "operation" TEXT NOT NULL, "principal" TEXT NOT NULL, "key" TEXT NOT NULL,
  "request_hash" TEXT NOT NULL, "state" TEXT NOT NULL, "status" {number}, "body" TEXT,
  "started_at" {number} NOT NULL, "expires_at" {number} NOT NULL)"#
    )
}

fn text(value: &Value, name: &str) -> String {
    value[name].as_str().unwrap_or_default().to_string()
}

fn int(value: &Value, name: &str) -> i64 {
    value[name].as_i64().unwrap_or_default()
}

/// Runs each scenario on a store `open` makes empty for it.
async fn scenarios<F, Fut>(dialect: &str, open: F)
where
    F: Fn() -> Fut,
    Fut: std::future::Future<Output = Arc<dyn Store>>,
{
    for scenario in vectors()["scenarios"].as_array().unwrap() {
        let name = format!("{dialect}/{}", text(scenario, "name"));
        let store = open().await;
        for (i, step) in scenario["steps"].as_array().unwrap().iter().enumerate() {
            let want = &step["want"];
            match step["call"].as_str().unwrap() {
                "begin" => {
                    let at = int(step, "at");
                    let got = store
                        .begin(&Attempt {
                            lookup: text(step, "lookup"),
                            operation: "orders.createOrder".into(),
                            principal: "user-1".into(),
                            key: "k".into(),
                            request_hash: text(step, "requestHash"),
                            now: at,
                            expires_at: at + int(step, "ttlMs"),
                            take_over_before: at - int(step, "inFlightMs"),
                        })
                        .await
                        .unwrap_or_else(|err| panic!("{name}: step {i}: begin: {err}"));
                    let wanted = match want["kind"].as_str().unwrap() {
                        "started" => Begin::Started,
                        "replay" => Begin::Replay {
                            status: u16::try_from(int(want, "status")).unwrap(),
                            body: text(want, "body"),
                        },
                        "mismatch" => Begin::Mismatch,
                        "running" => Begin::Running {
                            started_at: int(want, "startedAt"),
                        },
                        kind => panic!("{name}: step {i}: unknown kind {kind}"),
                    };
                    assert_eq!(got, wanted, "{name}: step {i}");
                }
                "finish" => store
                    .finish(
                        &text(step, "lookup"),
                        int(step, "startedAt"),
                        u16::try_from(int(step, "status")).unwrap(),
                        &text(step, "body"),
                    )
                    .await
                    .unwrap_or_else(|err| panic!("{name}: step {i}: finish: {err}")),
                "abandon" => store
                    .abandon(&text(step, "lookup"), int(step, "startedAt"))
                    .await
                    .unwrap_or_else(|err| panic!("{name}: step {i}: abandon: {err}")),
                "sweep" => {
                    let limit = usize::try_from(int(step, "limit")).unwrap();
                    let swept = store
                        .sweep(int(step, "at"), limit)
                        .await
                        .unwrap_or_else(|err| panic!("{name}: step {i}: sweep: {err}"));
                    assert_eq!(swept, want.as_u64().unwrap(), "{name}: step {i}");
                }
                call => panic!("{name}: step {i}: unknown call {call}"),
            }
        }
    }
}

#[test]
fn keys_lookups_and_hashes_answer_each_vector() {
    let vectors = vectors();
    for key in vectors["keys"]["valid"].as_array().unwrap() {
        assert!(is_key(key.as_str().unwrap()), "{key}");
    }
    for key in vectors["keys"]["invalid"].as_array().unwrap() {
        assert!(!is_key(key.as_str().unwrap()), "{key}");
    }
    for vector in vectors["lookups"].as_array().unwrap() {
        assert_eq!(
            lookup(
                &text(vector, "operation"),
                &text(vector, "principal"),
                &text(vector, "key")
            ),
            text(vector, "lookup"),
            "{}",
            text(vector, "name")
        );
    }
    for vector in vectors["hashes"].as_array().unwrap() {
        assert_eq!(
            request_hash(
                &text(vector, "method"),
                &text(vector, "path"),
                text(vector, "body").as_bytes()
            ),
            text(vector, "hash"),
            "{}",
            text(vector, "name")
        );
    }
}

#[tokio::test]
async fn the_memory_store_answers_each_scenario() {
    scenarios("memory", || async {
        Arc::new(MemoryStore::new()) as Arc<dyn Store>
    })
    .await;
}

#[cfg(feature = "sqlite")]
#[tokio::test(flavor = "multi_thread")]
async fn the_sqlite_store_answers_each_scenario() {
    use std::sync::atomic::{AtomicUsize, Ordering};
    use superschematic_http_runtime::idempotency::SqliteStore;
    use superschematic_http_runtime::orm::sqlite::{rusqlite, Database};

    let dir = std::env::temp_dir().join(format!("idempotency-{}", uuid::Uuid::new_v4().simple()));
    std::fs::create_dir_all(&dir).unwrap();
    let files = AtomicUsize::new(0);
    scenarios("sqlite", || {
        let path = dir.join(format!("keys-{}.db", files.fetch_add(1, Ordering::SeqCst)));
        async move {
            rusqlite::Connection::open(&path)
                .and_then(|connection| connection.execute_batch(&ddl(NAMES.table, "REAL")))
                .expect("create the file");
            let db = Arc::new(Database::open(&path).unwrap());
            Arc::new(SqliteStore::new(db, &NAMES)) as Arc<dyn Store>
        }
    })
    .await;
    let _ = std::fs::remove_dir_all(&dir);
}

#[cfg(feature = "postgres")]
#[tokio::test(flavor = "multi_thread")]
async fn the_postgres_store_answers_each_scenario() {
    use std::sync::atomic::{AtomicUsize, Ordering};
    use superschematic_http_runtime::idempotency::PostgresStore;
    use superschematic_http_runtime::postgres::connect;
    use superschematic_http_runtime::stackconfig::Database;

    const URL_ENV: &str = "SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL";
    let Some(url) = std::env::var(URL_ENV).ok().filter(|url| !url.is_empty()) else {
        eprintln!("skipped: {URL_ENV} is unset");
        return;
    };
    let pool = connect(&Database::Url(url)).unwrap();
    let prefix = format!("idempotency_key_rust_{}", uuid::Uuid::new_v4().simple());
    let tables = AtomicUsize::new(0);
    let made = std::sync::Mutex::new(Vec::new());
    scenarios("postgres", || {
        let table = format!("{prefix}_{}", tables.fetch_add(1, Ordering::SeqCst));
        made.lock().unwrap().push(table.clone());
        let pool = pool.clone();
        async move {
            pool.get()
                .await
                .unwrap()
                .batch_execute(&ddl(&table, "DOUBLE PRECISION"))
                .await
                .unwrap();
            let names = Table {
                table: Box::leak(table.into_boxed_str()),
                ..NAMES
            };
            Arc::new(PostgresStore::new(pool, &names)) as Arc<dyn Store>
        }
    })
    .await;
    let client = pool.get().await.unwrap();
    for table in made.into_inner().unwrap() {
        client
            .batch_execute(&format!("DROP TABLE \"{table}\""))
            .await
            .unwrap();
    }
}

/// A tenant's keys table (#1122): the store names the task's tenant in each
/// statement, so one caller's key at a second tenant is a row of its own;
/// a call with no tenant is refused, and the sweep deletes every tenant's
/// expired rows.
#[cfg(any(feature = "sqlite", feature = "postgres"))]
async fn a_tenants_keys(store: Arc<dyn Store>, rows: impl Fn() -> Vec<String>) {
    use superschematic_http_runtime::tenancy::{scope_tenant, TenantContext};

    const ALPHA: &str = "00000000-0000-4000-8000-0000000000a1";
    const BETA: &str = "00000000-0000-4000-8000-0000000000b2";
    let alpha = || TenantContext::for_test(ALPHA, Some("alpha.test".into()));
    let beta = || TenantContext::for_test(BETA, Some("beta.test".into()));
    let at: i64 = 1_800_000_000_000;
    let attempt = |now: i64| Attempt {
        lookup: "same-lookup".into(),
        operation: "orders.createOrder".into(),
        principal: "u1".into(),
        key: "k-1".into(),
        request_hash: "h-1".into(),
        now,
        expires_at: now + 1000,
        take_over_before: now - 1000,
    };
    assert_eq!(
        scope_tenant(alpha(), store.begin(&attempt(at)))
            .await
            .unwrap(),
        Begin::Started
    );
    scope_tenant(
        alpha(),
        store.finish("same-lookup", at, 201, r#"{"id":"a"}"#),
    )
    .await
    .unwrap();
    assert_eq!(
        scope_tenant(alpha(), store.begin(&attempt(at + 1)))
            .await
            .unwrap(),
        Begin::Replay {
            status: 201,
            body: r#"{"id":"a"}"#.into()
        }
    );
    assert_eq!(
        scope_tenant(beta(), store.begin(&attempt(at + 2)))
            .await
            .unwrap(),
        Begin::Started
    );
    assert_eq!(
        rows(),
        vec![format!("{ALPHA}:done"), format!("{BETA}:running")]
    );
    scope_tenant(alpha(), store.abandon("same-lookup", at + 2))
        .await
        .unwrap();
    assert_eq!(rows().len(), 2, "alpha's abandon left beta's row alone");
    scope_tenant(beta(), store.abandon("same-lookup", at + 2))
        .await
        .unwrap();
    assert_eq!(rows(), vec![format!("{ALPHA}:done")]);
    assert!(store.begin(&attempt(at)).await.is_err(), "no tenant");
    assert!(
        store.peek(&attempt(at)).await.is_err(),
        "peek without tenant"
    );
    assert!(
        store.finish("same-lookup", at, 500, "no").await.is_err(),
        "finish without tenant"
    );
    assert!(
        store.abandon("same-lookup", at).await.is_err(),
        "abandon without tenant"
    );
    scope_tenant(beta(), store.begin(&attempt(at + 3)))
        .await
        .unwrap();
    assert_eq!(store.sweep(at + 10_000, 100).await.unwrap(), 2);
    assert!(rows().is_empty());
}

#[cfg(any(feature = "sqlite", feature = "postgres"))]
fn tenant_ddl(table: &str, tenant: &str, number: &str) -> String {
    format!(
        r#"CREATE TABLE "{table}" (
  "tenant_id" {tenant} NOT NULL, "lookup" TEXT NOT NULL, "operation" TEXT NOT NULL, "principal" TEXT NOT NULL, "key" TEXT NOT NULL,
  "request_hash" TEXT NOT NULL, "state" TEXT NOT NULL, "status" {number}, "body" TEXT,
  "started_at" {number} NOT NULL, "expires_at" {number} NOT NULL, UNIQUE ("tenant_id", "lookup"))"#
    )
}

#[cfg(feature = "sqlite")]
#[tokio::test(flavor = "multi_thread")]
async fn the_sqlite_store_keeps_a_tenants_keys_apart() {
    use superschematic_http_runtime::idempotency::SqliteStore;
    use superschematic_http_runtime::orm::sqlite::{rusqlite, Database};

    let dir = std::env::temp_dir().join(format!(
        "idempotency-tenant-{}",
        uuid::Uuid::new_v4().simple()
    ));
    std::fs::create_dir_all(&dir).unwrap();
    let path = dir.join("keys.db");
    rusqlite::Connection::open(&path)
        .and_then(|connection| connection.execute_batch(&tenant_ddl(NAMES.table, "TEXT", "REAL")))
        .expect("create the file");
    let names = Table {
        tenant: Some("tenant_id"),
        ..NAMES
    };
    let store = Arc::new(SqliteStore::new(
        Arc::new(Database::open(&path).unwrap()),
        &names,
    ));
    let rows = || {
        let connection = rusqlite::Connection::open(&path).unwrap();
        let mut statement = connection
            .prepare(r#"SELECT "tenant_id", "state" FROM "idempotency_key" ORDER BY 1"#)
            .unwrap();
        statement
            .query_map([], |row| {
                Ok(format!(
                    "{}:{}",
                    row.get::<_, String>(0)?,
                    row.get::<_, String>(1)?
                ))
            })
            .unwrap()
            .map(Result::unwrap)
            .collect::<Vec<_>>()
    };
    a_tenants_keys(store, rows).await;
    let _ = std::fs::remove_dir_all(&dir);
}

#[cfg(feature = "postgres")]
#[tokio::test(flavor = "multi_thread")]
async fn the_postgres_store_keeps_a_tenants_keys_apart() {
    use superschematic_http_runtime::idempotency::PostgresStore;
    use superschematic_http_runtime::postgres::connect;
    use superschematic_http_runtime::stackconfig::Database;

    const URL_ENV: &str = "SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL";
    let Some(url) = std::env::var(URL_ENV).ok().filter(|url| !url.is_empty()) else {
        eprintln!("skipped: {URL_ENV} is unset");
        return;
    };
    let pool = connect(&Database::Url(url.clone())).unwrap();
    let table = format!(
        "tenant_idempotency_key_rust_{}",
        uuid::Uuid::new_v4().simple()
    );
    pool.get()
        .await
        .unwrap()
        .batch_execute(&tenant_ddl(&table, "UUID", "DOUBLE PRECISION"))
        .await
        .unwrap();
    let names = Table {
        table: Box::leak(table.clone().into_boxed_str()),
        tenant: Some("tenant_id"),
        ..NAMES
    };
    let store = Arc::new(PostgresStore::new(pool.clone(), &names));
    let select =
        format!(r#"SELECT CAST("tenant_id" AS TEXT) || ':' || "state" FROM "{table}" ORDER BY 1"#);
    let rows = || {
        let (select, url) = (select.clone(), url.clone());
        std::thread::spawn(move || {
            tokio::runtime::Runtime::new()
                .unwrap()
                .block_on(async move {
                    let pool = connect(&Database::Url(url)).unwrap();
                    let client = pool.get().await.unwrap();
                    client
                        .query(select.as_str(), &[])
                        .await
                        .unwrap()
                        .iter()
                        .map(|row| row.get::<_, String>(0))
                        .collect::<Vec<_>>()
                })
        })
        .join()
        .unwrap()
    };
    a_tenants_keys(store, rows).await;
    pool.get()
        .await
        .unwrap()
        .batch_execute(&format!("DROP TABLE \"{table}\""))
        .await
        .unwrap();
}

#[cfg(feature = "postgres")]
#[tokio::test]
async fn pooled_statements_are_reused_without_leaking_the_tenant_or_bypass() {
    use superschematic_http_runtime::idempotency::{Peek, PostgresStore};
    use superschematic_http_runtime::postgres::{connect_with, ConnectOptions};
    use superschematic_http_runtime::stackconfig::Database;
    use superschematic_http_runtime::tenancy::{scope_tenant, TenantContext};

    const URL_ENV: &str = "SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL";
    let Some(url) = std::env::var(URL_ENV).ok().filter(|s| !s.is_empty()) else {
        eprintln!("skipped: {URL_ENV} is unset");
        return;
    };
    let pool = connect_with(
        &Database::Url(url),
        ConnectOptions::default().with_max_size(1),
    )
    .unwrap();
    let ddl = tenant_ddl(NAMES.table, "UUID", "DOUBLE PRECISION").replacen(
        "CREATE TABLE",
        "CREATE TEMP TABLE",
        1,
    );
    let conn = pool.get().await.unwrap();
    conn.batch_execute(&ddl).await.unwrap();
    // Even superusers exempt from row-level security have to set the
    // tenant for writes. Only the sweep may bypass it.
    conn.batch_execute(
        r#"
        ALTER TABLE idempotency_key ADD CHECK
          (tenant_id::text = coalesce(current_setting('app.tenant_id', true), ''));
        CREATE FUNCTION pg_temp.check_sweep() RETURNS trigger LANGUAGE plpgsql AS $$
        BEGIN
          IF current_setting('app.tenant_bypass', true) IS DISTINCT FROM 'on' THEN
            RAISE EXCEPTION 'missing bypass';
          END IF;
          RETURN OLD;
        END $$;
        CREATE TRIGGER check_sweep BEFORE DELETE ON idempotency_key
          FOR EACH ROW EXECUTE FUNCTION pg_temp.check_sweep();
    "#,
    )
    .await
    .unwrap();
    drop(conn);
    let names = Table {
        tenant: Some("tenant_id"),
        ..NAMES
    };
    let store = PostgresStore::new(pool.clone(), &names);
    let attempt = Attempt {
        lookup: "lookup".into(),
        request_hash: "hash".into(),
        now: 42,
        expires_at: 100,
        ..Default::default()
    };
    let mut initial = None;
    for tenant in [
        "00000000-0000-4000-8000-0000000000a1",
        "00000000-0000-4000-8000-0000000000b2",
    ] {
        scope_tenant(TenantContext::for_test(tenant, None), async {
            assert_eq!(store.begin(&attempt).await.unwrap(), Begin::Started);
            store.finish("lookup", 42, 201, "response").await.unwrap();
            assert_eq!(
                store.peek(&attempt).await.unwrap(),
                Peek::Replay {
                    status: 201,
                    body: "response".into()
                }
            );
        })
        .await;
        assert_eq!(store.sweep(100, 10).await.unwrap(), 1);
        let conn = pool.get().await.unwrap();
        // Tenant, bypass, insert, finish, select and sweep. Repeating
        // with a different tenant must reuse exactly these statements.
        let prepared = conn.statement_cache.size();
        assert!(prepared >= 6);
        assert_eq!(*initial.get_or_insert(prepared), prepared);
        let settings = conn.query_one(
            "SELECT nullif(current_setting('app.tenant_id', true), ''), nullif(current_setting('app.tenant_bypass', true), '')", &[]
        ).await.unwrap();
        assert_eq!(settings.get::<_, Option<String>>(0), None);
        assert_eq!(settings.get::<_, Option<String>>(1), None);
    }
}

#[cfg(feature = "sqlite")]
#[tokio::test(flavor = "multi_thread")]
async fn sqlite_peek_does_not_take_the_writer() {
    use superschematic_http_runtime::idempotency::{Peek, SqliteStore};
    use superschematic_http_runtime::orm::sqlite::{rusqlite, Database};

    let dir = std::env::temp_dir().join(format!(
        "idempotency-peek-{}",
        uuid::Uuid::new_v4().simple()
    ));
    std::fs::create_dir(&dir).unwrap();
    let path = dir.join("keys.db");
    rusqlite::Connection::open(&path)
        .unwrap()
        .execute_batch(&ddl(NAMES.table, "REAL"))
        .unwrap();
    let db = Arc::new(Database::open(&path).unwrap());
    let store = SqliteStore::new(Arc::clone(&db), &NAMES);
    let attempt = Attempt {
        lookup: "lookup".into(),
        now: 42,
        expires_at: 100,
        ..Default::default()
    };
    assert_eq!(store.begin(&attempt).await.unwrap(), Begin::Started);
    let held = db.begin_async().await.unwrap();
    let peeked =
        tokio::time::timeout(std::time::Duration::from_secs(5), store.peek(&attempt)).await;
    held.commit().unwrap();
    assert_eq!(
        peeked.expect("peek waited for the writer").unwrap(),
        Peek::Running { started_at: 42 }
    );
    drop(store);
    drop(db);
    std::fs::remove_dir_all(dir).unwrap();
}
