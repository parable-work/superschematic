use std::net::SocketAddr;
use std::sync::{Arc, RwLock};

use axum::extract::State;
use axum::http::StatusCode;
use axum::response::IntoResponse;
use axum::routing::get;
use axum::{Json, Router};
use serde_json::json;
use tokio::net::TcpListener;
use tokio::sync::oneshot;
use tokio::task::JoinHandle;

use crate::config::{ExecutorMode, RunnerConfig, RunnerServiceStatus};
use crate::error::Error;

/// Thread-safe handle to live runner health, readiness, and status metrics.
#[derive(Clone)]
pub struct RunnerStateHandle {
    inner: Arc<RwLock<RunnerServiceStatus>>,
}

impl RunnerStateHandle {
    /// Initializes unbootstrapped runner status from `config`.
    pub fn from_config(config: &RunnerConfig) -> Self {
        let default_profile = match config.executor {
            ExecutorMode::Sandbox => "default",
            ExecutorMode::Host => "host",
        };
        Self {
            inner: Arc::new(RwLock::new(RunnerServiceStatus {
                runner_id: None,
                name: config.name.clone(),
                trust_class: config.trust_class.clone(),
                platform: config.platform.clone(),
                executor: config.executor,
                git_mode: config.git_mode,
                sandbox_profile_id: Some(String::from(default_profile)),
                template_id: None,
                healthy: false,
                draining: false,
                in_flight_checks: 0,
                processed_checks: 0,
            })),
        }
    }

    /// Returns a cloned snapshot of current status.
    pub fn snapshot(&self) -> RunnerServiceStatus {
        self.inner
            .read()
            .expect("runner state lock poisoned")
            .clone()
    }

    /// Reports whether the runner is bootstrapped and accepting new work.
    pub fn is_ready(&self) -> bool {
        let guard = self.inner.read().expect("runner state lock poisoned");
        guard.healthy && !guard.draining
    }

    /// Records bootstrap completion (`runner_id`, optional `template_id`, `sandbox_profile`).
    pub fn set_bootstrapped(
        &self,
        runner_id: String,
        template_id: Option<String>,
        sandbox_profile: String,
    ) {
        let mut guard = self.inner.write().expect("runner state lock poisoned");
        guard.runner_id = Some(runner_id);
        guard.template_id = template_id;
        guard.sandbox_profile_id = Some(sandbox_profile);
        guard.healthy = true;
    }

    /// Marks the runner as draining (or clears draining).
    pub fn set_draining(&self, draining: bool) {
        let mut guard = self.inner.write().expect("runner state lock poisoned");
        guard.draining = draining;
    }

    /// Updates live check execution counters.
    pub fn set_counts(&self, in_flight: usize, processed: usize) {
        let mut guard = self.inner.write().expect("runner state lock poisoned");
        guard.in_flight_checks = i64::try_from(in_flight).unwrap_or(i64::MAX);
        guard.processed_checks = i64::try_from(processed).unwrap_or(i64::MAX);
    }
}

/// Builds the axum router serving `GET /healthz`, `GET /readyz`, and `GET /status`.
pub fn health_router(state: RunnerStateHandle) -> Router {
    Router::new()
        .route("/healthz", get(handle_healthz))
        .route("/readyz", get(handle_readyz))
        .route("/status", get(handle_status))
        .with_state(state)
}

async fn handle_healthz() -> impl IntoResponse {
    (StatusCode::OK, Json(json!({ "status": "ok" })))
}

async fn handle_readyz(State(state): State<RunnerStateHandle>) -> impl IntoResponse {
    let snap = state.snapshot();
    if snap.healthy && !snap.draining {
        (
            StatusCode::OK,
            Json(json!({ "ready": true, "draining": false })),
        )
    } else {
        (
            StatusCode::SERVICE_UNAVAILABLE,
            Json(json!({ "ready": false, "draining": snap.draining })),
        )
    }
}

async fn handle_status(State(state): State<RunnerStateHandle>) -> impl IntoResponse {
    (StatusCode::OK, Json(state.snapshot()))
}

/// Background HTTP server exposing liveness, readiness, and status endpoints.
pub struct HealthServer {
    local_addr: SocketAddr,
    shutdown_tx: Option<oneshot::Sender<()>>,
    handle: Option<JoinHandle<()>>,
}

impl HealthServer {
    /// Binds `addr` (e.g. `"0.0.0.0:8080"` or `"127.0.0.1:0"`) and spawns the
    /// health/status server.
    pub async fn bind(addr: &str, state: RunnerStateHandle) -> Result<Self, Error> {
        let listener = TcpListener::bind(addr)
            .await
            .map_err(|err| Error::Config(format!("binding health server on {addr:?}: {err}")))?;
        let local_addr = listener.local_addr()?;
        let (shutdown_tx, shutdown_rx) = oneshot::channel();
        let router = health_router(state);
        let handle = tokio::spawn(async move {
            let server = axum::serve(listener, router).with_graceful_shutdown(async move {
                let _ = shutdown_rx.await;
            });
            if let Err(err) = server.await {
                eprintln!("warning: health server exited with error: {err}");
            }
        });
        Ok(Self {
            local_addr,
            shutdown_tx: Some(shutdown_tx),
            handle: Some(handle),
        })
    }

    /// Returns the bound local socket address.
    pub fn local_addr(&self) -> SocketAddr {
        self.local_addr
    }

    /// Signals graceful shutdown and waits for the server task to finish.
    pub async fn shutdown(mut self) {
        if let Some(tx) = self.shutdown_tx.take() {
            let _ = tx.send(());
        }
        if let Some(handle) = self.handle.take() {
            let _ = handle.await;
        }
    }
}

impl Drop for HealthServer {
    fn drop(&mut self) {
        if let Some(tx) = self.shutdown_tx.take() {
            let _ = tx.send(());
        }
        if let Some(handle) = self.handle.take() {
            handle.abort();
        }
    }
}

/// Resolves when the process receives `SIGINT` or (on Unix) `SIGTERM`.
pub async fn shutdown_signal() {
    #[cfg(unix)]
    {
        use tokio::signal::unix::{signal, SignalKind};
        let mut term = match signal(SignalKind::terminate()) {
            Ok(sig) => Some(sig),
            Err(err) => {
                eprintln!("warning: failed to install SIGTERM handler: {err}");
                None
            }
        };
        tokio::select! {
            _ = tokio::signal::ctrl_c() => {}
            _ = async {
                if let Some(ref mut sig) = term {
                    sig.recv().await;
                } else {
                    std::future::pending::<()>().await;
                }
            } => {}
        }
    }
    #[cfg(not(unix))]
    {
        let _ = tokio::signal::ctrl_c().await;
    }
}
