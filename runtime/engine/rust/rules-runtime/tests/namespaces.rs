//! A job must leave the other namespaces, and the blocking pool, free.
#![cfg(feature = "server")]

mod common;

use std::cell::Cell;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use axum::body::Body;
use serde_json::{json, Value};
use superschematic_rules::Refusal;
use superschematic_rules_runtime::server::{dev_callers, router, Options, SUBJECT_HEADER};
use superschematic_rules_runtime::{
    Applied, Applying, Execution, PlanRunner, Publish, Runtime, Started,
};
use tokio::sync::mpsc;
use tokio::time::timeout;
use tower::ServiceExt;

async fn request(app: axum::Router, path: &str, body: Option<Value>) -> (u16, Value) {
    let request = http::Request::builder()
        .method(if body.is_some() { "POST" } else { "GET" })
        .uri(path)
        .header(SUBJECT_HEADER, "alice")
        .header("x-request-id", "request-1")
        .header("content-type", "application/json")
        .body(body.map_or_else(Body::empty, |body| Body::from(body.to_string())))
        .expect("a request");
    let response = app.oneshot(request).await.expect("an answer");
    let status = response.status().as_u16();
    if status == 503 {
        assert_eq!(response.headers()["retry-after"], "1");
    }
    let bytes = axum::body::to_bytes(response.into_body(), usize::MAX)
        .await
        .expect("the body");
    (
        status,
        serde_json::from_slice(&bytes).expect("a JSON answer"),
    )
}

// Signal only when wait_on is already polling. Each job has its own
// release, so one can finish while the other is still running.
struct Jobs(mpsc::UnboundedSender<Arc<AtomicBool>>);

impl PlanRunner for Jobs {
    fn apply(&mut self, _: &Applying<'_>) -> Result<Applied, Refusal> {
        Ok(Applied::Started(Started {
            execution: Box::new(Job {
                started: Some(self.0.clone()),
                release: Arc::new(AtomicBool::new(false)),
            }),
            poll: Duration::from_millis(10),
            timeout: Duration::from_secs(15),
        }))
    }
}

struct Job {
    started: Option<mpsc::UnboundedSender<Arc<AtomicBool>>>,
    release: Arc<AtomicBool>,
}

impl Execution for Job {
    fn failure(&mut self) -> Result<Option<String>, Refusal> {
        if let Some(started) = self.started.take() {
            let _ = started.send(Arc::clone(&self.release));
        }
        Ok(self
            .release
            .load(Ordering::SeqCst)
            .then(|| "test job stopped".into()))
    }

    fn name(&self) -> String {
        "test job".into()
    }
}

#[test]
fn a_publish_waits_for_its_job_without_holding_up_the_other_namespaces() {
    let Some(binaries) = common::binaries() else {
        return common::skipped();
    };
    let dir = std::path::Path::new(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("namespace-jobs-{}", uuid::Uuid::new_v4()));
    let mut runtime = Runtime::open_dir(&dir)
        .expect("open")
        .with_binaries(binaries);
    for namespace in ["default", "blue"] {
        runtime
            .publish_in(namespace, &Publish::of(vec![common::v1()]))
            .expect("first publish");
    }
    let (launch, mut jobs) = mpsc::unbounded_channel();
    let shared = Arc::new(Mutex::new(runtime.with_plan_runner(Jobs(launch))));
    let app = router(Arc::clone(&shared), Options::new(dev_callers(None)));
    let publish = |path: &'static str| {
        tokio::spawn(request(
            app.clone(),
            path,
            Some(json!({"documents": [common::v2()]})),
        ))
    };
    tokio::runtime::Builder::new_multi_thread()
        .worker_threads(2)
        .max_blocking_threads(1)
        .enable_all()
        .build()
        .expect("runtime")
        .block_on(async {
            let first = publish("/namespaces/default/publish");
            let release_first = timeout(Duration::from_secs(5), jobs.recv())
                .await
                .expect("polling first job")
                .expect("first job");
            let prompt = Duration::from_secs(2);
            let (status, busy) = timeout(
                prompt,
                request(app.clone(), "/namespaces/d%65fault/schemas", None),
            )
            .await
            .expect("busy without waiting on the job");
            assert_eq!(status, 503, "{busy}");
            assert_eq!(busy["code"], "busy");
            assert_eq!(busy["requestId"], "request-1");

            let (status, created) = timeout(
                prompt,
                request(
                    app.clone(),
                    "/namespaces/blue/schemas/Project/instances",
                    Some(json!({"data":{"name":"only-blue"}})),
                ),
            )
            .await
            .expect("the other namespace can still write");
            assert!(status < 300, "{status}: {created}");
            let second = publish("/namespaces/blue/publish");
            let release_second = timeout(Duration::from_secs(5), jobs.recv())
                .await
                .expect("job runner free for second launch")
                .expect("second job");
            let (status, busy) = timeout(
                prompt,
                request(app.clone(), "/namespaces/blue/schemas", None),
            )
            .await
            .expect("busy on the secondary too");
            assert_eq!(status, 503, "{busy}");
            assert_eq!(busy["code"], "busy");
            let (status, empty) = timeout(
                prompt,
                request(app.clone(), "/namespaces/new/schemas", None),
            )
            .await
            .expect("an unmounted namespace can answer");
            assert_eq!(status, 200, "{empty}");
            assert!(!dir.join("new.db").exists());

            // A direct caller can hold the shared host while waiting for
            // its primary store. This must neither lose the connection
            // nor prevent the publisher from returning it.
            let host = Arc::clone(&shared);
            let (locked, waiting) = tokio::sync::oneshot::channel();
            let direct = tokio::task::spawn_blocking(move || {
                let mut host = host.lock().expect("host");
                assert!(host.run_due().expect("skip busy stores").is_empty());
                locked.send(()).expect("listener");
                assert!(host.sqlite().is_some());
                let _ = host.store();
            });
            timeout(prompt, waiting)
                .await
                .expect("host lock is free")
                .expect("waiting");
            let (status, busy) = timeout(
                prompt,
                request(app.clone(), "/namespaces/default/schemas", None),
            )
            .await
            .expect("busy also bypasses the host lock");
            assert_eq!(status, 503, "{busy}");
            release_first.store(true, Ordering::SeqCst);
            timeout(prompt, direct)
                .await
                .expect("store returned")
                .expect("direct caller");
            assert!(
                timeout(prompt, first)
                    .await
                    .expect("first job ended")
                    .expect("response")
                    .0
                    >= 400
            );
            let (status, rows) = timeout(
                prompt,
                request(
                    app.clone(),
                    "/namespaces/default/schemas/Project/instances",
                    None,
                ),
            )
            .await
            .expect("primary back in service");
            assert_eq!(status, 200, "{rows}");
            assert!(!rows.to_string().contains("only-blue"), "{rows}");
            release_second.store(true, Ordering::SeqCst);
            assert!(
                timeout(prompt, second)
                    .await
                    .expect("second job ended")
                    .expect("response")
                    .0
                    >= 400
            );
            let (status, rows) = request(
                app.clone(),
                "/namespaces/blue/schemas/Project/instances",
                None,
            )
            .await;
            assert_eq!(status, 200, "{rows}");
            assert!(rows.to_string().contains("only-blue"), "{rows}");
        });
    drop(app);
    drop(shared);
    std::fs::remove_dir_all(dir).expect("test files");
}

#[tokio::test]
async fn a_panicking_request_returns_its_in_memory_store() {
    // A Send-only clock remains usable, even after its first call panics.
    let once = Cell::new(true);
    let runtime = Runtime::open(":memory:")
        .expect("open")
        .with_clock(move || {
            assert!(!once.replace(false), "simulated panic");
            42
        });
    runtime
        .sqlite()
        .expect("sqlite")
        .execute_batch("CREATE TABLE keep (n INTEGER); INSERT INTO keep VALUES (7);")
        .expect("marker");
    let shared = Arc::new(Mutex::new(runtime));
    let app = router(Arc::clone(&shared), Options::new(dev_callers(None)));
    let failure = tokio::spawn(request(app.clone(), "/namespaces/default/schemas", None))
        .await
        .expect_err("first call panics");
    assert!(failure.is_panic());
    let (status, answer) = request(app, "/namespaces/default/schemas", None).await;
    assert_eq!(status, 200, "{answer}");
    let marker: i64 = shared
        .lock()
        .expect("host")
        .sqlite()
        .expect("sqlite")
        .query_row("SELECT n FROM keep", [], |row| row.get(0))
        .expect("same store");
    assert_eq!(marker, 7);
}
