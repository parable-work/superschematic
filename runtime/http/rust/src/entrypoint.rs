//! The process lifecycle shared by generated Rust hosts (D57, D65, D116).

use std::future::Future;
use std::net::SocketAddr;
use std::pin::Pin;
use std::sync::Arc;
use std::time::Duration;

use axum::Router;

use crate::memorystore::MemoryStore;
use crate::shutdown::Signals;

#[cfg(feature = "otel")]
pub mod embedded;

type Failure = Box<dyn std::error::Error + Send + Sync>;

const SHUTDOWN_TIMEOUT: Duration = Duration::from_secs(10);

/// Work that must finish on return from a generated entrypoint. Tasks,
/// subscription bridges and queue wakes can still use memory stores.
#[derive(Default)]
pub struct Cleanup {
    pending: Vec<Pin<Box<dyn Future<Output = ()> + Send>>>,
    stores: Vec<Arc<dyn MemoryStore>>,
}

impl Cleanup {
    /// Await this future after the entrypoint returns, in registration order.
    pub fn after(&mut self, work: impl Future<Output = ()> + Send + 'static) {
        self.pending.push(Box::pin(work));
    }

    /// Close an opened store once all other work has finished.
    pub fn store(&mut self, store: &Arc<dyn MemoryStore>) {
        self.stores.push(Arc::clone(store));
    }
}

/// Run an entrypoint with a cleanup list. Both startup errors after opening
/// resources and early returns (such as a worker finding no slot) drain it.
pub async fn with_cleanup<T>(run: impl AsyncFnOnce(&mut Cleanup) -> T) -> T {
    let mut cleanup = Cleanup::default();
    let result = run(&mut cleanup).await;
    for work in cleanup.pending {
        work.await;
    }
    for store in cleanup.stores {
        store.close().await;
    }
    result
}

/// The port a server or app listens on, 8080 when PORT is unset.
pub fn listen_port() -> Result<u16, Failure> {
    match std::env::var("PORT") {
        Ok(value) => parse_port(Some(&value), 8080).map_err(Into::into),
        Err(std::env::VarError::NotPresent) => Ok(8080),
        Err(err) => Err(format!("PORT: {err}").into()),
    }
}

fn parse_port(port: Option<&str>, default: u16) -> Result<u16, String> {
    match port {
        Some(value) if !value.is_empty() => value
            .parse()
            .map_err(|_| format!("PORT is {value:?}, which is no port")),
        _ => Ok(default),
    }
}

/// Serve the stack's HTTP router. On SIGTERM or SIGINT, first mark the
/// server as draining and stop its subscriptions through `on_signal`,
/// then give in-flight requests ten seconds. A second signal exits at once.
pub async fn serve(
    port: u16,
    app: Router,
    on_signal: impl Future<Output = ()>,
) -> Result<(), Failure> {
    serve_at(
        SocketAddr::from(([0, 0, 0, 0], port)),
        format!(":{port}"),
        app,
        |addr| tracing::info!(addr = %format_args!(":{}", addr.port()), "listening"),
        on_signal,
    )
    .await
}

async fn serve_at(
    address: SocketAddr,
    label: String,
    app: Router,
    listening: impl FnOnce(SocketAddr),
    on_signal: impl Future<Output = ()>,
) -> Result<(), Failure> {
    let mut signals = Signals::new()?;
    let listener = tokio::net::TcpListener::bind(address)
        .await
        .map_err(|err| format!("listen on {label}: {err}"))?;
    listening(listener.local_addr()?);
    let (stop, stopped) = tokio::sync::oneshot::channel::<()>();
    let mut server = tokio::spawn(async move {
        axum::serve(
            listener,
            app.into_make_service_with_connect_info::<SocketAddr>(),
        )
        .with_graceful_shutdown(async {
            let _ = stopped.await;
        })
        .await
    });
    let name = tokio::select! {
        served = &mut server => return Err(format!("serve on {label}: {}", stopped_early(served)).into()),
        (name, _) = signals.next() => name,
    };
    let drain = async {
        on_signal.await;
        tracing::info!(signal = name, "shutting down");
        let _ = stop.send(());
        let served = tokio::time::timeout(SHUTDOWN_TIMEOUT, server)
            .await
            .map_err(|_| {
                format!(
                    "requests were still in flight {} s after the signal",
                    SHUTDOWN_TIMEOUT.as_secs()
                )
            })?;
        served??;
        tracing::info!("stopped");
        Ok(())
    };
    tokio::select! {
        result = drain => result,
        (_, status) = signals.next() => std::process::exit(status),
    }
}

/// Why the server stopped serving before a signal asked it to.
fn stopped_early(served: Result<std::io::Result<()>, tokio::task::JoinError>) -> String {
    match served {
        Ok(Ok(())) => "the server stopped".to_string(),
        Ok(Err(err)) => err.to_string(),
        Err(err) => err.to_string(),
    }
}
