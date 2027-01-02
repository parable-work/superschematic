//! The erasure executor's Postgres store (#926), in a schema of its own of
//! the database `SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL` names (the test
//! skips without it).

use std::collections::BTreeSet;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use async_trait::async_trait;
use superschematic_http_runtime::erasure::postgres::{ErasureTables, PostgresErasureStore};
use superschematic_http_runtime::erasure::{
    acquire_serving_write, DeletionStore, ErasureApproval, ErasureError, ErasureExecutor,
    ErasureStage, GuardOptions, LeaseStore, ObjectPurger, RootConfig, RootRef, TableHop, TablePlan,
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

/// A schema of its own, with two workspaces that each have a row in every
/// table.
struct Fixture {
    schema: String,
    pool: Pool,
    store: Arc<PostgresErasureStore>,
    /// The workspace a test erases; the other stays.
    erased: String,
}

impl Fixture {
    /// None, for a test to skip, when no variable names a database.
    async fn new() -> Option<Self> {
        let Some(url) = std::env::var(URL_ENV).ok().filter(|url| !url.is_empty()) else {
            eprintln!("skipped: {URL_ENV} is unset");
            return None;
        };
        let schema = format!("erasure_{}", uuid::Uuid::new_v4().simple());
        let mut config: tokio_postgres::Config = url.parse().unwrap();
        config.options(format!("-c search_path={schema}"));
        let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
        let pool = Pool::builder(manager).max_size(4).build().unwrap();
        let tables = ErasureTables {
            requests: "erasure_request".to_owned(),
            manifests: "erasure_manifest_chunk".to_owned(),
            serving_leases: "serving_write_lease".to_owned(),
        };
        let store = Arc::new(PostgresErasureStore::new(pool.clone(), &tables));
        let erased = id();
        let fixture = Self {
            schema,
            pool,
            store,
            erased,
        };
        let schema = &fixture.schema;
        fixture
            .execute(format!("CREATE SCHEMA {schema}; {TABLES}"))
            .await
            .unwrap();
        for root in [&fixture.erased, &id()] {
            fixture
                .execute(format!(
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
        Some(fixture)
    }

    async fn execute(&self, sql: String) -> Result<(), tokio_postgres::Error> {
        self.pool.get().await.unwrap().batch_execute(&sql).await
    }

    fn root(&self) -> RootRef {
        RootRef {
            root_type: "Workspace".to_owned(),
            root_id: self.erased.clone(),
        }
    }

    async fn close(self) {
        let schema = &self.schema;
        self.execute(format!("DROP SCHEMA {schema} CASCADE"))
            .await
            .unwrap();
    }
}

/// The workspace lets go of its lead before the task goes: the cycle's
/// detach, which the graph puts on a table before the one it refers to.
fn detached_workspace() -> RootConfig {
    let mut config = workspace();
    config.tables.insert(
        0,
        TablePlan {
            retain: true,
            clear_column: Some("lead_id".to_owned()),
            ..plan("Workspace", "id", Vec::new())
        },
    );
    config
}

#[tokio::test]
async fn fence_reads_reuse_statements_across_roots() {
    let Some(fixture) = Fixture::new().await else {
        return;
    };
    let mut root = fixture.root();
    let before = fixture.pool.get().await.unwrap().statement_cache.size();
    assert!(!fixture.store.is_root_fenced(&root).await.unwrap());
    let prepared = fixture.pool.get().await.unwrap().statement_cache.size();
    // One transaction-local setting and one fence lookup. A new root is
    // another bind on the same physical connection, with fresh results.
    assert_eq!(prepared, before + 2);
    root.root_id = id();
    assert!(!fixture.store.is_root_fenced(&root).await.unwrap());
    assert_eq!(
        fixture.pool.get().await.unwrap().statement_cache.size(),
        prepared
    );
    fixture.close().await;
}

#[tokio::test]
async fn the_postgres_store_leases_fences_and_purges() {
    let Some(fixture) = Fixture::new().await else {
        return;
    };
    let (pool, store) = (fixture.pool.clone(), fixture.store.clone());
    let (erased, root) = (fixture.erased.clone(), fixture.root());
    let executor = ErasureExecutor::new(store.clone(), vec![detached_workspace()]);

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
    let update = fixture
        .execute(format!("UPDATE step SET id = id WHERE id = '{erased}'"))
        .await;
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

    fixture.close().await;
}

/// A drain answers in verifying while the settle delay runs, and another in
/// between, which claims the work lease, does not start the wait again.
#[tokio::test]
async fn a_drain_answers_while_the_settle_delay_runs() {
    let Some(fixture) = Fixture::new().await else {
        return;
    };
    let mut config = detached_workspace();
    config.approval = ErasureApproval::OwnerAutomatic;
    config.settle_delay_seconds = 3;
    let executor = ErasureExecutor::new(fixture.store.clone(), vec![config]);
    let request = id();
    executor
        .submit(&request, &fixture.root(), None, None)
        .await
        .unwrap();
    let pause = |ms| tokio::time::sleep(Duration::from_millis(ms));

    let first = executor.advance_all(&request).await.unwrap();
    assert_eq!(first.request.stage, ErasureStage::Verifying);
    assert!(first.waiting_settle);
    pause(1_500).await;
    let again = executor.advance_all(&request).await.unwrap();
    assert_eq!(again.request.updated_at_ms, first.request.updated_at_ms);
    pause(1_600).await;
    let deleted = executor.advance_all(&request).await.unwrap();
    assert_eq!(deleted.request.stage, ErasureStage::Deleted);
    fixture.close().await;
}

/// A root's files, as a set of their keys.
#[derive(Default)]
struct Objects(Mutex<BTreeSet<String>>);

impl Objects {
    fn put(&self, key: &str) {
        self.0.lock().unwrap().insert(key.to_owned());
    }

    fn keys(&self) -> Vec<String> {
        self.0.lock().unwrap().iter().cloned().collect()
    }
}

#[async_trait]
impl ObjectPurger for Objects {
    async fn list_objects(&self, _: &RootRef, prefix: &str) -> Result<Vec<String>, ErasureError> {
        let mut keys = self.keys();
        keys.retain(|key| key.starts_with(prefix));
        Ok(keys)
    }

    async fn delete_objects(&self, _: &RootRef, keys: &[String]) -> Result<(), ErasureError> {
        self.0.lock().unwrap().retain(|key| !keys.contains(key));
        Ok(())
    }
}

/// An erasure of the fixture's workspace, with its inventory frozen.
struct Late {
    executor: ErasureExecutor<PostgresErasureStore>,
    objects: Arc<Objects>,
    request: String,
    first: String,
}

impl Late {
    async fn new(fixture: &Fixture, approval: ErasureApproval) -> Self {
        let mut config = detached_workspace();
        config.approval = approval;
        let objects = Arc::new(Objects::default());
        objects.put(&format!("workspace/{}/listed", fixture.erased));
        let executor = ErasureExecutor::new(fixture.store.clone(), vec![config])
            .with_object_purger(objects.clone());
        let request = id();
        let root = fixture.root();
        executor.submit(&request, &root, None, None).await.unwrap();
        let inventoried = executor.step(&request).await.unwrap().request;
        Self {
            executor,
            objects,
            request,
            first: inventoried.inventory_digest.unwrap(),
        }
    }

    async fn approve(&self) {
        let approved = self.executor.approve(&self.request, &self.first, None);
        approved.await.unwrap();
    }

    async fn steps(&self, stages: &[ErasureStage]) {
        for stage in stages {
            let stepped = self.executor.step(&self.request).await.unwrap();
            assert_eq!(stepped.request.stage, *stage);
        }
    }

    /// Drains and expects a stop in `stage` for the approval of a new
    /// inventory, which lists `key`; approves it.
    async fn reapproves(&self, stage: ErasureStage, key: &str) {
        let stopped = self.executor.advance_all(&self.request).await.unwrap();
        assert_eq!(stopped.request.stage, stage, "{stopped:?}");
        assert!(stopped.waiting_approval);
        assert!(stopped.request.approved_at_ms.is_none());
        let old = self.executor.approve(&self.request, &self.first, None);
        assert!(matches!(old.await, Err(ErasureError::DigestMismatch(_))));
        let inventory = self.executor.inventory(&self.request).await.unwrap();
        assert!(serde_json::to_string(&inventory.chunks)
            .unwrap()
            .contains(key));
        let again = self.executor.advance_all(&self.request).await.unwrap();
        assert_eq!(again.request.inventory_digest, inventory.inventory_digest);
        let digest = inventory.inventory_digest.unwrap();
        let approved = self.executor.approve(&self.request, &digest, None);
        let approved = approved.await.unwrap();
        assert_eq!(approved.stage, stage);
        assert!(approved.approved_at_ms.is_some());
    }

    async fn deletes(&self) {
        let last = self.executor.advance_all(&self.request).await.unwrap();
        assert_eq!(last.request.stage, ErasureStage::Deleted, "{last:?}");
        assert_eq!(self.objects.keys(), Vec::<String>::new());
    }
}

/// Rows and objects written between the inventory and the fence need an
/// approval of their own.
#[tokio::test]
async fn late_rows_and_objects_need_an_approval_of_their_own() {
    let Some(fixture) = Fixture::new().await else {
        return;
    };
    let late = Late::new(&fixture, ErasureApproval::Required).await;
    let (erased, task, receipt) = (&fixture.erased, id(), id());
    fixture
        .execute(format!(
            "INSERT INTO task VALUES ('{task}', '{erased}');
             INSERT INTO receipt VALUES ('{receipt}', '{erased}', 'Late');"
        ))
        .await
        .unwrap();
    late.objects.put(&format!("workspace/{erased}/late"));
    late.approve().await;
    late.reapproves(ErasureStage::Fenced, &task).await;
    let left = format!("task WHERE workspace_id = '{erased}'");
    assert_eq!(count(&fixture.pool, &left).await, 2);
    assert_eq!(late.objects.keys().len(), 2);
    late.deletes().await;
    let kept = format!("receipt WHERE id = '{receipt}' AND workspace_id IS NULL AND payer IS NULL");
    assert_eq!(count(&fixture.pool, &kept).await, 1);
    assert_eq!(count(&fixture.pool, "task").await, 1);
    fixture.close().await;
}

/// A root its owner approves takes late rows under a new digest.
#[tokio::test]
async fn an_owner_automatic_root_approves_late_rows_itself() {
    let Some(fixture) = Fixture::new().await else {
        return;
    };
    let late = Late::new(&fixture, ErasureApproval::OwnerAutomatic).await;
    let (erased, task) = (&fixture.erased, id());
    fixture
        .execute(format!("INSERT INTO task VALUES ('{task}', '{erased}')"))
        .await
        .unwrap();
    late.deletes().await;
    let request = late.executor.status(&late.request).await.unwrap();
    assert_ne!(request.inventory_digest, Some(late.first));
    fixture.close().await;
}

/// A drain waits for a transaction that wrote before the fence and is still
/// open, at either isolation level.
#[tokio::test]
async fn a_drain_waits_for_open_writers() {
    for level in ["READ COMMITTED", "REPEATABLE READ"] {
        let Some(fixture) = Fixture::new().await else {
            return;
        };
        let late = Late::new(&fixture, ErasureApproval::Required).await;
        let (erased, task) = (&fixture.erased, id());
        let writer = fixture.pool.get().await.unwrap();
        writer
            .batch_execute(&format!(
                "BEGIN ISOLATION LEVEL {level}; INSERT INTO task VALUES ('{task}', '{erased}')"
            ))
            .await
            .unwrap();
        late.approve().await;
        for _ in 0..2 {
            let waiting = late.executor.advance_all(&late.request).await.unwrap();
            assert_eq!(waiting.request.stage, ErasureStage::Fenced);
            assert_eq!((waiting.waiting_drain, waiting.open_writers), (true, 1));
        }
        writer.batch_execute("COMMIT").await.unwrap();
        late.reapproves(ErasureStage::Fenced, &task).await;
        late.deletes().await;
        drop(writer);
        fixture.close().await;
    }
}

/// A purge does not cascade to a row nobody approved.
#[tokio::test]
async fn a_purge_keeps_a_row_nobody_approved() {
    let Some(fixture) = Fixture::new().await else {
        return;
    };
    fixture
        .execute(
            "ALTER TABLE task DROP CONSTRAINT task_workspace_id_fkey, \
             ADD FOREIGN KEY (workspace_id) REFERENCES workspace(id) ON DELETE CASCADE"
                .to_owned(),
        )
        .await
        .unwrap();
    let late = Late::new(&fixture, ErasureApproval::Required).await;
    late.approve().await;
    late.steps(&[ErasureStage::Fenced, ErasureStage::Drained])
        .await;
    let (erased, task) = (&fixture.erased, id());
    fixture
        .execute(format!("INSERT INTO task VALUES ('{task}', '{erased}')"))
        .await
        .unwrap();
    late.reapproves(ErasureStage::Purging, &task).await;
    let left = format!("task WHERE task_id = '{task}'");
    assert_eq!(count(&fixture.pool, &left).await, 1);
    late.deletes().await;
    assert_eq!(count(&fixture.pool, "task").await, 1);
    fixture.close().await;
}

/// Verifying asks for an approval of an object uploaded late, and deletes
/// again one the approved inventory lists.
#[tokio::test]
async fn verifying_asks_for_an_object_uploaded_late() {
    let Some(fixture) = Fixture::new().await else {
        return;
    };
    let late = Late::new(&fixture, ErasureApproval::Required).await;
    late.approve().await;
    late.steps(&[
        ErasureStage::Fenced,
        ErasureStage::Drained,
        ErasureStage::Verifying,
    ])
    .await;
    let key = format!("workspace/{}/late", fixture.erased);
    late.objects.put(&key);
    late.objects
        .put(&format!("workspace/{}/listed", fixture.erased));
    late.reapproves(ErasureStage::Verifying, &key).await;
    assert_eq!(late.objects.keys(), [key]);
    late.deletes().await;
    fixture.close().await;
}
