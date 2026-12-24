//! The erasure executor's Postgres store (#926), in a schema of its own of
//! the database `SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL` names (the test
//! skips without it).

use std::sync::Arc;
use std::time::Duration;

use superschematic_http_runtime::erasure::postgres::{ErasureTables, PostgresErasureStore};
use superschematic_http_runtime::erasure::{
    acquire_serving_write, DeletionStore, ErasureApproval, ErasureError, ErasureExecutor,
    ErasureStage, GuardOptions, LeaseStore, RootConfig, RootRef, TableHop, TablePlan,
};
use superschematic_http_runtime::postgres::{deadpool_postgres, tokio_postgres, Pool};

const URL_ENV: &str = "SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL";
const TABLES: &str = include_str!("testdata/erasure_postgres.sql");

fn id() -> String {
    uuid::Uuid::new_v4().to_string()
}

fn hop(column: &str, parent: &str, key: &str) -> TableHop {
    TableHop {
        column: column.to_owned(),
        parent_table: parent.to_owned(),
        parent_pk_column: key.to_owned(),
    }
}

fn plan(type_name: &str, key: &str, path: Vec<TableHop>) -> TablePlan {
    TablePlan {
        type_name: type_name.to_owned(),
        table_name: type_name.to_lowercase(),
        pk_column: key.to_owned(),
        path,
        ..TablePlan::default()
    }
}

/// A workspace whose lead is a task of its own, so its rows make a cycle.
fn workspace() -> RootConfig {
    let owner = || hop("workspace_id", "workspace", "id");
    RootConfig {
        root_type: "Workspace".to_owned(),
        approval: ErasureApproval::Required,
        settle_delay_seconds: 0,
        tenant: false,
        tables: vec![
            TablePlan {
                retain: true,
                anonymize_cols: vec!["payer".to_owned()],
                ..plan("Receipt", "id", vec![owner()])
            },
            TablePlan {
                versioned: true,
                history_table: Some("step_history".to_owned()),
                ..plan(
                    "Step",
                    "id",
                    vec![hop("task_id", "task", "task_id"), owner()],
                )
            },
            plan("Task", "task_id", vec![owner()]),
            plan("Workspace", "", Vec::new()),
        ],
        reference_tables: vec!["link".to_owned()],
        max_chunk_size: 1,
    }
}

async fn count(pool: &Pool, from: &str) -> i64 {
    let client = pool.get().await.unwrap();
    let sql = format!("SELECT count(*) FROM {from}");
    client.query_one(&sql, &[]).await.unwrap().get(0)
}

#[tokio::test]
async fn the_postgres_store_leases_fences_and_purges() {
    let Some(url) = std::env::var(URL_ENV).ok().filter(|url| !url.is_empty()) else {
        eprintln!("skipped: {URL_ENV} is unset");
        return;
    };
    let schema = format!("erasure_{}", uuid::Uuid::new_v4().simple());
    let mut config: tokio_postgres::Config = url.parse().unwrap();
    config.options(format!("-c search_path={schema}"));
    let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
    let pool = Pool::builder(manager).max_size(4).build().unwrap();
    let execute = |sql: String| {
        let pool = pool.clone();
        async move { pool.get().await.unwrap().batch_execute(&sql).await }
    };
    execute(format!("CREATE SCHEMA {schema}; {TABLES}"))
        .await
        .unwrap();

    let (erased, kept) = (id(), id());
    for root in [&erased, &kept] {
        execute(format!(
            "INSERT INTO workspace VALUES ('{root}', 'w');
             INSERT INTO task VALUES ('{root}', '{root}');
             UPDATE workspace SET lead_id = '{root}' WHERE id = '{root}';
             INSERT INTO step VALUES ('{root}', '{root}');
             INSERT INTO step_history (id) VALUES ('{root}');
             INSERT INTO receipt VALUES ('{root}', '{root}', 'Ada');
             INSERT INTO link VALUES ('Task', '{root}'), ('Other', '{root}');"
        ))
        .await
        .unwrap();
    }

    let tables = ErasureTables {
        requests: "erasure_request".to_owned(),
        manifests: "erasure_manifest_chunk".to_owned(),
        serving_leases: "serving_write_lease".to_owned(),
    };
    let store = Arc::new(PostgresErasureStore::new(pool.clone(), &tables));
    let mut config = workspace();
    // The workspace lets go of its lead before the task goes: the cycle's
    // detach, which the graph puts on a table before the one it refers to.
    config.tables.insert(
        0,
        TablePlan {
            retain: true,
            clear_column: Some("lead_id".to_owned()),
            ..plan("Workspace", "id", Vec::new())
        },
    );
    let executor = ErasureExecutor::new(store.clone(), vec![config]);
    let root = RootRef {
        root_type: "Workspace".to_owned(),
        root_id: erased.clone(),
    };

    // One request holds a root; the same one again is the one it made.
    let request = id();
    assert!(
        executor
            .submit(&request, &root, None, None)
            .await
            .unwrap()
            .1
    );
    assert!(
        !executor
            .submit(&request, &root, None, None)
            .await
            .unwrap()
            .1
    );
    let taken = executor.submit(&id(), &root, None, None).await;
    assert!(matches!(taken, Err(ErasureError::Conflict(_))), "{taken:?}");
    let missing = executor.status(&id()).await;
    assert!(matches!(missing, Err(ErasureError::NotFound(_))));

    // Another holder's work lease keeps the executor off the request until
    // it runs out, after which its generation is over.
    let ttl = Duration::from_millis(300);
    let stale = store.claim_work_lease(&request, "other", ttl).await;
    let refused = executor.advance_all(&request).await;
    assert!(matches!(refused, Err(ErasureError::WorkLeaseLost(_))));
    tokio::time::sleep(ttl).await;
    let inventoried = executor.advance_all(&request).await.unwrap().request;
    assert_eq!(inventoried.stage, ErasureStage::Inventoried);
    let (from, to) = (ErasureStage::Inventoried, ErasureStage::Approved);
    let lost = store
        .transition_stage(&stale.unwrap(), from, to, None, None)
        .await;
    assert!(matches!(lost, Err(ErasureError::WorkLeaseLost(_))));
    let digest = inventoried.inventory_digest.unwrap();
    executor.approve(&request, &digest, None).await.unwrap();

    // A serving write under way holds the fenced root back, and no other
    // starts.
    let leases: Arc<dyn LeaseStore> = store.clone();
    let write =
        |leases| acquire_serving_write(leases, root.clone(), "put", GuardOptions::default());
    let mut under_way = write(leases.clone()).await.unwrap();
    let options = Duration::from_secs(30);
    let lease = store
        .acquire_serving_lease(&root, "put", "replica", options)
        .await
        .unwrap();
    assert!(
        store
            .renew_serving_lease(&lease.id, &root, options)
            .await
            .unwrap()
            > lease.created_at_ms
    );
    assert!(store
        .is_serving_lease_alive(&lease.id, &root)
        .await
        .unwrap());
    store.release_serving_lease(&lease.id).await.unwrap();
    assert!(!store
        .is_serving_lease_alive(&lease.id, &root)
        .await
        .unwrap());
    let released = store.renew_serving_lease(&lease.id, &root, options).await;
    assert!(matches!(released, Err(ErasureError::LeaseLost(_))));

    let waiting = executor.advance_all(&request).await.unwrap();
    assert_eq!(waiting.request.stage, ErasureStage::Fenced);
    assert_eq!((waiting.waiting_drain, waiting.active_leases), (true, 1));
    assert!(waiting.request.diagnostic.is_some());
    assert!(store.is_root_fenced(&root).await.unwrap());
    let fenced = write(leases).await.err();
    assert!(matches!(fenced, Some(ErasureError::RootFenced(_))));
    let update = execute(format!("UPDATE step SET id = id WHERE id = '{erased}'")).await;
    assert_eq!(update.unwrap_err().code().unwrap().code(), "SSE01");
    under_way.release().await.unwrap();

    let deleted = executor.advance_all(&request).await.unwrap().request;
    assert_eq!(deleted.stage, ErasureStage::Deleted, "{deleted:?}");
    assert!(deleted.completed_at_ms.is_some());
    let aborted = executor.abort(&request).await;
    assert!(matches!(aborted, Err(ErasureError::Irreversible(_))));

    for from in ["workspace", "task", "step", "step_history"] {
        assert_eq!(count(&pool, from).await, 1, "the rows left of {from}");
    }
    let links = format!("link WHERE target_key = '{erased}' AND target_table = 'Other'");
    assert_eq!(count(&pool, &links).await, 1);
    assert_eq!(count(&pool, "link").await, 3);
    let anonymized = "receipt WHERE workspace_id IS NULL AND payer IS NULL";
    assert_eq!(count(&pool, anonymized).await, 1);
    assert_eq!(count(&pool, "receipt").await, 2);

    execute(format!("DROP SCHEMA {schema} CASCADE"))
        .await
        .unwrap();
}
