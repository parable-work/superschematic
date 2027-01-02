//! Process-wide telemetry and signals run in an isolated copy of this
//! binary so their registration and exit status are observable.
#![cfg(all(feature = "server", feature = "otel"))]

use std::process::{Command, ExitCode, Output};
use std::sync::Arc;
use std::time::Duration;

use superschematic_http_runtime::entrypoint;
use superschematic_http_runtime::logging;
use superschematic_http_runtime::memorystore::{InProcessMemoryStore, MemoryStore};
use superschematic_http_runtime::telemetry::{self, Defaults};

#[tokio::test]
async fn cleanup_awaits_background_work_before_closing_stores_even_on_error() {
    for outcome in [Ok(()), Err("failed")] {
        let store: Arc<dyn MemoryStore> = Arc::new(InProcessMemoryStore::new("cache"));
        let (sent, mut received) = tokio::sync::oneshot::channel();
        let result = entrypoint::with_cleanup(async |cleanup| {
            cleanup.store(&store);
            let first = Arc::clone(&store);
            cleanup.after(async move {
                tokio::task::yield_now().await;
                assert!(first.available());
                sent.send(()).unwrap();
            });
            let store = Arc::clone(&store);
            cleanup.after(async move {
                received.try_recv().unwrap();
                assert!(store.available());
            });
            outcome
        })
        .await;
        assert_eq!(result, outcome);
        assert!(!store.available());
    }
}

const MODE: &str = "SUPERSCHEMATIC_TEST_ENTRYPOINT_MODE";

fn child(mode: &str, status: i32) -> Output {
    let output = Command::new(std::env::current_exe().unwrap())
        .args(["--exact", "entrypoint_child", "--nocapture"])
        .env(MODE, mode)
        .env("OTEL_SDK_DISABLED", "true")
        .env_remove("PORT")
        .output()
        .unwrap();
    assert_eq!(output.status.code(), Some(status), "{output:?}");
    output
}

#[test]
fn logs_the_job_duration_and_returns_the_process_status() {
    for (mode, status, message) in [
        ("done", 0, "job done"),
        ("error", 1, "job failed"),
        ("worker", 1, "worker failed"),
        ("app", 0, "stopped"),
    ] {
        let output = child(mode, status);
        let log = String::from_utf8(output.stdout).unwrap();
        assert!(log.contains(&format!(r#""msg":"{message}""#)), "{log}");
        assert_eq!(
            log.contains(r#""took":"#),
            matches!(mode, "done" | "error"),
            "{log}"
        );
        assert_eq!(log.contains(r#""error":"refused""#), status == 1, "{log}");
    }
    let failed = child("logger", 1);
    assert!(String::from_utf8(failed.stderr)
        .unwrap()
        .contains("demo: install the logger:"));
}

#[cfg(unix)]
#[test]
fn the_first_signal_drains_the_server_and_the_second_exits_immediately() {
    let log = String::from_utf8(child("serve", 0).stdout).unwrap();
    let listening = log.find(r#""msg":"listening""#).unwrap();
    let draining = log.find("subscriptions closed").unwrap();
    let stopping = log.find(r#""msg":"shutting down""#).unwrap();
    let stopped = log.find(r#""msg":"stopped""#).unwrap();
    assert!(listening < draining && draining < stopping && stopping < stopped);
    assert!(log.contains(r#""environment":"local""#));
    assert!(log.contains(r#""signal":"SIGTERM""#));
    child("-INT", 130);
    child("-TERM", 143);
}

#[cfg(unix)]
async fn serve(mode: &str) {
    fn signal(name: &str) {
        let result = Command::new("kill")
            .args([name, &std::process::id().to_string()])
            .status()
            .unwrap();
        assert!(result.success());
    }
    let serve = entrypoint::embedded::serve(
        "127.0.0.1:0".parse().unwrap(),
        axum::Router::new(),
        "test",
        "local",
        async {
            tracing::info!("subscriptions closed");
            if mode != "serve" {
                signal(mode);
                std::future::pending::<()>().await;
            }
        },
    );
    tokio::pin!(serve);
    // Poll through signal registration before signalling only this child.
    tokio::select! {
        biased;
        early = &mut serve => panic!("server stopped: {early:?}"),
        () = std::future::ready(()) => signal("-TERM"),
    }
    serve.await.unwrap();
}

#[tokio::test]
async fn entrypoint_child() {
    let Ok(mode) = std::env::var(MODE) else {
        return;
    };
    assert_eq!(entrypoint::listen_port().unwrap(), 8080);
    if mode == "logger" {
        logging::init_json("test", "other").unwrap();
    }
    let defaults = Defaults {
        stack: "test",
        name: "demo",
        kind: match mode.as_str() {
            "worker" => logging::WORKER,
            "app" => "app",
            "done" | "error" | "logger" => logging::JOB,
            _ => logging::SERVER,
        },
    };
    let code = tokio::time::timeout(
        Duration::from_secs(5),
        telemetry::main(defaults, async {
            match mode.as_str() {
                "logger" => panic!("ran after logger setup failed"),
                "error" | "worker" => return Err("refused"),
                "done" | "app" => {}
                #[cfg(unix)]
                "serve" | "-TERM" | "-INT" => serve(&mode).await,
                _ => panic!("unexpected mode {mode}"),
            }
            Ok(())
        }),
    )
    .await
    .unwrap();
    std::process::exit(if code == ExitCode::SUCCESS { 0 } else { 1 });
}
