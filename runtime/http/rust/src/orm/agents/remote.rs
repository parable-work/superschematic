//! Zero-backchannel remote agent execution lifecycle (#930).
//!
//! For `executionMode = "remote-body"`, the app's own API (`Presence` +
//! `Lease` + `POST /api/mcp`) is the sole tether between the dispatcher and
//! the remote agent body:
//! - Launch is a one-way idempotent handoff via [`RemoteAgentLauncher`].
//! - Availability flows via `Presence` heartbeats (abrupt kill expires within `ttlMs`).
//! - Graceful stop flows via `Lease` directives (`stop`) and immediate grant
//!   revocation on the server.
//! - An independent inactivity timer self-reaps idle bodies after
//!   `idleShutdownSeconds`, backed by a mandatory substrate `maxLifetimeSeconds` TTL.

use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::collections::BTreeMap;

/// Default D158 turn-loop execution mode.
pub const EXECUTION_MODE_TURN_LOOP: &str = "turn-loop";
/// ACP JSON-RPC stdio bridge execution mode (#930).
pub const EXECUTION_MODE_ACP_SESSION: &str = "acp-session";
/// Zero-backchannel remote-body execution mode (#930).
pub const EXECUTION_MODE_REMOTE_BODY: &str = "remote-body";

/// All valid `@agents` `executionMode` values (#930).
pub const AGENT_EXECUTION_MODES: [&str; 3] = [
    EXECUTION_MODE_TURN_LOOP,
    EXECUTION_MODE_ACP_SESSION,
    EXECUTION_MODE_REMOTE_BODY,
];

/// Validates an agent definition's `executionMode`, `idleShutdownSeconds`,
/// and mandatory `maxLifetimeSeconds` backstop (#930).
pub fn validate_execution_config(
    mode: Option<&str>,
    max_lifetime_seconds: Option<i64>,
    idle_shutdown_seconds: Option<i64>,
) -> Result<&'static str, String> {
    let resolved = match mode.map(str::trim).filter(|s| !s.is_empty()) {
        None | Some(EXECUTION_MODE_TURN_LOOP) => EXECUTION_MODE_TURN_LOOP,
        Some(EXECUTION_MODE_ACP_SESSION) => EXECUTION_MODE_ACP_SESSION,
        Some(EXECUTION_MODE_REMOTE_BODY) => EXECUTION_MODE_REMOTE_BODY,
        Some(other) => {
            return Err(format!(
                "executionMode {other:?} is none of turn-loop, acp-session, remote-body (#930)"
            ));
        }
    };
    if let Some(idle) = idle_shutdown_seconds {
        if idle <= 0 {
            return Err("idleShutdownSeconds must be positive (#930)".into());
        }
    }
    if resolved == EXECUTION_MODE_REMOTE_BODY {
        if max_lifetime_seconds.is_none_or(|v| v <= 0) {
            return Err(
                "executionMode \"remote-body\" requires a positive maxLifetimeSeconds as a mandatory substrate TTL backstop (#930)".into(),
            );
        }
    } else if let Some(max_life) = max_lifetime_seconds {
        if max_life <= 0 {
            return Err("maxLifetimeSeconds must be positive when set (#930)".into());
        }
    }
    Ok(resolved)
}

/// Directive delivered to a remote body on a `Lease` heartbeat (#930).
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct RemoteLeaseDirective {
    pub id: String,
    pub name: String,
    #[serde(default)]
    pub data: BTreeMap<String, Value>,
}

/// Result of running a zero-backchannel remote body tether (#930).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct RemoteBodyTetherResult {
    pub reason: String,
    pub detail: String,
    pub presence_beats: usize,
    pub lease_heartbeats: usize,
    pub farewell_posted: bool,
    pub lease_released: bool,
    pub presence_left: bool,
}

#[cfg(any(feature = "server", feature = "postgres", feature = "sqlite"))]
mod tether {
    use super::*;
    use crate::BoxError;
    use async_trait::async_trait;
    use std::sync::{Arc, Mutex};
    use std::time::{Duration, Instant};

    /// Minimal `Presence` client surface used by a remote body tether.
    #[async_trait]
    pub trait RemotePresenceClient: Send + Sync {
        async fn beat(&self) -> Result<(), BoxError>;
        async fn leave(&self) -> Result<(), BoxError>;
    }

    /// Minimal `Lease` client surface used by a remote body tether.
    #[async_trait]
    pub trait RemoteLeaseClient: Send + Sync {
        async fn heartbeat(
            &self,
            acknowledge: &[String],
        ) -> Result<Vec<RemoteLeaseDirective>, BoxError>;
        async fn release(&self) -> Result<(), BoxError>;
    }

    /// Shared handle passed to a remote body's work loop.
    #[derive(Clone)]
    pub struct RemoteBodyTetherContext {
        state: Arc<Mutex<TetherState>>,
        notify: Arc<tokio::sync::Notify>,
    }

    struct TetherState {
        last_activity: Instant,
        stop_reason: Option<(String, String)>,
    }

    impl RemoteBodyTetherContext {
        /// Resets the internal `idleShutdownSeconds` inactivity timer.
        pub fn touch_activity(&self) {
            let mut st = self
                .state
                .lock()
                .unwrap_or_else(std::sync::PoisonError::into_inner);
            st.last_activity = Instant::now();
        }

        /// Reports whether graceful stop has begun.
        pub fn is_stopping(&self) -> bool {
            self.state
                .lock()
                .unwrap_or_else(std::sync::PoisonError::into_inner)
                .stop_reason
                .is_some()
        }

        /// Waits until a `stop` directive or idle shutdown fires.
        pub async fn wait_stop(&self) {
            loop {
                if self.is_stopping() {
                    return;
                }
                self.notify.notified().await;
            }
        }

        fn request_stop(&self, reason: impl Into<String>, detail: impl Into<String>) {
            let mut st = self
                .state
                .lock()
                .unwrap_or_else(std::sync::PoisonError::into_inner);
            if st.stop_reason.is_some() {
                return;
            }
            st.stop_reason = Some((reason.into(), detail.into()));
            drop(st);
            self.notify.notify_waiters();
        }
    }

    /// Runs a zero-backchannel remote agent body over `Presence` + `Lease` +
    /// internal inactivity self-reaping (#930).
    pub async fn run_remote_body_tether<F, Fut, Fare>(
        presence: Arc<dyn RemotePresenceClient>,
        lease: Arc<dyn RemoteLeaseClient>,
        heartbeat_interval: Duration,
        idle_shutdown: Option<Duration>,
        mut on_farewell: Option<Fare>,
        work: F,
    ) -> Result<RemoteBodyTetherResult, BoxError>
    where
        F: FnOnce(RemoteBodyTetherContext) -> Fut,
        Fut: std::future::Future<Output = Result<(), BoxError>>,
        Fare: FnMut(&str, &str),
    {
        let hb = heartbeat_interval.max(Duration::from_millis(10));
        let state = Arc::new(Mutex::new(TetherState {
            last_activity: Instant::now(),
            stop_reason: None,
        }));
        let notify = Arc::new(tokio::sync::Notify::new());
        let ctx = RemoteBodyTetherContext {
            state: Arc::clone(&state),
            notify: Arc::clone(&notify),
        };

        let counters = Arc::new(Mutex::new((0usize, 0usize, Vec::<String>::new())));

        let beat_once =
            |presence: Arc<dyn RemotePresenceClient>,
             lease: Arc<dyn RemoteLeaseClient>,
             ctx: RemoteBodyTetherContext,
             counters: Arc<Mutex<(usize, usize, Vec<String>)>>| async move {
                presence.beat().await?;
                let ack = {
                    let mut g = counters
                        .lock()
                        .unwrap_or_else(std::sync::PoisonError::into_inner);
                    g.0 += 1;
                    std::mem::take(&mut g.2)
                };
                let directives = lease.heartbeat(&ack).await?;
                {
                    let mut g = counters
                        .lock()
                        .unwrap_or_else(std::sync::PoisonError::into_inner);
                    g.1 += 1;
                    for d in &directives {
                        g.2.push(d.id.clone());
                    }
                }
                for d in directives {
                    if d.name == "stop" {
                        let detail = d
                            .data
                            .get("detail")
                            .and_then(Value::as_str)
                            .filter(|s| !s.is_empty())
                            .unwrap_or("received Lease stop directive");
                        ctx.request_stop("stop_directive", detail);
                    } else {
                        ctx.touch_activity();
                    }
                }
                Ok::<(), BoxError>(())
            };

        beat_once(
            Arc::clone(&presence),
            Arc::clone(&lease),
            ctx.clone(),
            Arc::clone(&counters),
        )
        .await?;

        let stop_bg = Arc::new(std::sync::atomic::AtomicBool::new(false));
        let stop_bg_task = Arc::clone(&stop_bg);
        let bg_presence = Arc::clone(&presence);
        let bg_lease = Arc::clone(&lease);
        let bg_ctx = ctx.clone();
        let bg_counters = Arc::clone(&counters);
        let bg = tokio::spawn(async move {
            let mut ticker = tokio::time::interval(hb);
            ticker.tick().await;
            let idle_check = idle_shutdown
                .map(|d| (d / 4).max(Duration::from_millis(10)).min(hb))
                .unwrap_or(hb);
            let mut idle_ticker = tokio::time::interval(idle_check);
            idle_ticker.tick().await;

            while !stop_bg_task.load(std::sync::atomic::Ordering::SeqCst) {
                tokio::select! {
                    _ = ticker.tick() => {
                        let _ = beat_once(
                            Arc::clone(&bg_presence),
                            Arc::clone(&bg_lease),
                            bg_ctx.clone(),
                            Arc::clone(&bg_counters),
                        ).await;
                    }
                    _ = idle_ticker.tick(), if idle_shutdown.is_some() => {
                        if let Some(limit) = idle_shutdown {
                            let elapsed = bg_ctx
                                .state
                                .lock()
                                .unwrap_or_else(std::sync::PoisonError::into_inner)
                                .last_activity
                                .elapsed();
                            if elapsed >= limit {
                                bg_ctx.request_stop(
                                    "idle_shutdown",
                                    format!("remote body idle for {}ms", limit.as_millis()),
                                );
                            }
                        }
                    }
                }
            }
        });

        let work_res = work(ctx.clone()).await;
        stop_bg.store(true, std::sync::atomic::Ordering::SeqCst);
        let _ = bg.await;

        let ack = {
            let mut g = counters
                .lock()
                .unwrap_or_else(std::sync::PoisonError::into_inner);
            std::mem::take(&mut g.2)
        };
        if !ack.is_empty() {
            let _ = lease.heartbeat(&ack).await;
        }

        let (reason, detail) = state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .stop_reason
            .clone()
            .unwrap_or_else(|| ("completed".into(), "remote body finished".into()));

        let farewell_posted = if let Some(cb) = on_farewell.as_mut() {
            cb(&reason, &detail);
            true
        } else {
            false
        };
        let lease_released = lease.release().await.is_ok();
        let presence_left = presence.leave().await.is_ok();
        let (presence_beats, lease_heartbeats, _) = counters
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .clone();

        work_res?;
        Ok(RemoteBodyTetherResult {
            reason,
            detail,
            presence_beats,
            lease_heartbeats,
            farewell_posted,
            lease_released,
            presence_left,
        })
    }
}

#[cfg(any(feature = "server", feature = "postgres", feature = "sqlite"))]
pub use tether::{
    run_remote_body_tether, RemoteBodyTetherContext, RemoteLeaseClient, RemotePresenceClient,
};

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn refuses_remote_body_without_max_lifetime_seconds() {
        assert!(validate_execution_config(Some("remote-body"), None, None)
            .unwrap_err()
            .contains("maxLifetimeSeconds"));
        assert!(
            validate_execution_config(Some("remote-body"), Some(0), None)
                .unwrap_err()
                .contains("maxLifetimeSeconds")
        );
        assert!(validate_execution_config(Some("bogus"), Some(60), None)
            .unwrap_err()
            .contains("executionMode"));
        assert_eq!(
            validate_execution_config(Some("remote-body"), Some(3600), Some(300)).unwrap(),
            EXECUTION_MODE_REMOTE_BODY
        );
        assert_eq!(
            validate_execution_config(None, None, None).unwrap(),
            EXECUTION_MODE_TURN_LOOP
        );
    }

    #[cfg(any(feature = "server", feature = "postgres", feature = "sqlite"))]
    #[tokio::test]
    async fn remote_body_presence_lease_stop_idle_reap_and_5_way_convergence() {
        use crate::providers::{
            validate_remote_agent_launch_spec, RemoteAgentLaunchResult, RemoteAgentLaunchSpec,
            RemoteAgentLauncher, SecretValue, REMOTE_AGENT_PROTOCOL_VERSION,
        };
        use crate::BoxError;
        use async_trait::async_trait;
        use std::collections::{HashMap, HashSet};
        use std::sync::{Arc, Mutex};
        use std::time::{Duration, Instant};

        struct MemTether {
            ttl: Duration,
            inner: Mutex<MemTetherState>,
        }
        struct MemTetherState {
            last_beat: Option<Instant>,
            presence_left: bool,
            lease_held: bool,
            directives: Vec<RemoteLeaseDirective>,
            acked: HashSet<String>,
        }
        impl MemTether {
            fn new(ttl: Duration) -> Arc<Self> {
                Arc::new(Self {
                    ttl,
                    inner: Mutex::new(MemTetherState {
                        last_beat: None,
                        presence_left: false,
                        lease_held: true,
                        directives: Vec::new(),
                        acked: HashSet::new(),
                    }),
                })
            }
            fn online(&self) -> bool {
                let g = self.inner.lock().unwrap();
                !g.presence_left && g.last_beat.is_some_and(|t| t.elapsed() < self.ttl)
            }
            fn direct(&self, name: &str, detail: &str) {
                let mut g = self.inner.lock().unwrap();
                let id = format!("d-{}", g.directives.len() + 1);
                g.directives.push(RemoteLeaseDirective {
                    id,
                    name: name.into(),
                    data: BTreeMap::from([("detail".into(), Value::String(detail.into()))]),
                });
            }
        }
        #[async_trait]
        impl RemotePresenceClient for MemTether {
            async fn beat(&self) -> Result<(), BoxError> {
                let mut g = self.inner.lock().unwrap();
                g.last_beat = Some(Instant::now());
                g.presence_left = false;
                Ok(())
            }
            async fn leave(&self) -> Result<(), BoxError> {
                self.inner.lock().unwrap().presence_left = true;
                Ok(())
            }
        }
        #[async_trait]
        impl RemoteLeaseClient for MemTether {
            async fn heartbeat(
                &self,
                acknowledge: &[String],
            ) -> Result<Vec<RemoteLeaseDirective>, BoxError> {
                let mut g = self.inner.lock().unwrap();
                for id in acknowledge {
                    g.acked.insert(id.clone());
                }
                Ok(g.directives
                    .iter()
                    .filter(|d| !g.acked.contains(&d.id))
                    .cloned()
                    .collect())
            }
            async fn release(&self) -> Result<(), BoxError> {
                self.inner.lock().unwrap().lease_held = false;
                Ok(())
            }
        }

        // 1. Presence expiry on abrupt kill.
        let abrupt = MemTether::new(Duration::from_millis(50));
        abrupt.beat().await.unwrap();
        assert!(abrupt.online());
        tokio::time::sleep(Duration::from_millis(70)).await;
        assert!(!abrupt.online());

        // 2. Lease stop directive graceful stop.
        let stop_tether = MemTether::new(Duration::from_millis(500));
        let farewells = Arc::new(Mutex::new(Vec::<String>::new()));
        let fw_cb = Arc::clone(&farewells);
        let stop_handle = Arc::clone(&stop_tether);
        let res = run_remote_body_tether(
            Arc::clone(&stop_tether) as Arc<dyn RemotePresenceClient>,
            Arc::clone(&stop_tether) as Arc<dyn RemoteLeaseClient>,
            Duration::from_millis(15),
            Some(Duration::from_secs(10)),
            Some(move |r: &str, d: &str| {
                fw_cb.lock().unwrap().push(format!("{r}:{d}"));
            }),
            move |ctx| async move {
                stop_handle.direct("stop", "operator stop");
                ctx.wait_stop().await;
                Ok(())
            },
        )
        .await
        .unwrap();
        assert_eq!(res.reason, "stop_directive");
        assert!(res.farewell_posted && res.lease_released && res.presence_left);
        assert!(!stop_tether.online());
        assert!(!stop_tether.inner.lock().unwrap().lease_held);

        // 3. Idle self-reap.
        let idle_tether = MemTether::new(Duration::from_millis(500));
        let idle_res = run_remote_body_tether(
            Arc::clone(&idle_tether) as Arc<dyn RemotePresenceClient>,
            Arc::clone(&idle_tether) as Arc<dyn RemoteLeaseClient>,
            Duration::from_millis(15),
            Some(Duration::from_millis(60)),
            None::<fn(&str, &str)>,
            |ctx| async move {
                ctx.wait_stop().await;
                Ok(())
            },
        )
        .await
        .unwrap();
        assert_eq!(idle_res.reason, "idle_shutdown");
        assert!(idle_res.lease_released && idle_res.presence_left);

        // 4. 5-way parallel launch convergence + protocol fail-closed.
        struct ConvergingLauncher {
            active: Mutex<(HashMap<String, String>, usize)>,
        }
        #[async_trait]
        impl RemoteAgentLauncher for ConvergingLauncher {
            fn protocol_version(&self) -> u32 {
                REMOTE_AGENT_PROTOCOL_VERSION
            }
            async fn launch(
                &self,
                spec: &RemoteAgentLaunchSpec,
            ) -> Result<RemoteAgentLaunchResult, BoxError> {
                validate_remote_agent_launch_spec(spec, self.protocol_version(), false)?;
                let mut g = self.active.lock().unwrap();
                if spec.single_instance {
                    if let Some(existing) = g.0.get(&spec.agent_id) {
                        return Ok(RemoteAgentLaunchResult {
                            attempt_id: existing.clone(),
                            converged: true,
                        });
                    }
                }
                g.1 += 1;
                let attempt_id = format!("attempt-{}", g.1);
                if spec.single_instance {
                    g.0.insert(spec.agent_id.clone(), attempt_id.clone());
                }
                Ok(RemoteAgentLaunchResult {
                    attempt_id,
                    converged: false,
                })
            }
        }
        let launcher = Arc::new(ConvergingLauncher {
            active: Mutex::new((HashMap::new(), 0)),
        });
        let mut tasks = Vec::new();
        for i in 0..5 {
            let l = Arc::clone(&launcher);
            tasks.push(tokio::spawn(async move {
                l.launch(&RemoteAgentLaunchSpec {
                    protocol_version: REMOTE_AGENT_PROTOCOL_VERSION,
                    agent_id: "agent-rust-1".into(),
                    run_id: format!("run-{i}"),
                    max_lifetime_seconds: 3600,
                    single_instance: true,
                    secrets: BTreeMap::from([(
                        "AGENT_RUN_TOKEN".into(),
                        SecretValue::new("grant_rust_123456"),
                    )]),
                    ..RemoteAgentLaunchSpec::default()
                })
                .await
                .unwrap()
            }));
        }
        let mut converged = 0usize;
        let mut ids = HashSet::new();
        for t in tasks {
            let r = t.await.unwrap();
            ids.insert(r.attempt_id);
            if r.converged {
                converged += 1;
            }
        }
        assert_eq!(ids.len(), 1);
        assert_eq!(converged, 4);
        assert_eq!(launcher.active.lock().unwrap().1, 1);

        // Unknown protocol version fails closed without launching compute.
        assert!(launcher
            .launch(&RemoteAgentLaunchSpec {
                protocol_version: 999,
                agent_id: "agent-bad".into(),
                run_id: "run-bad".into(),
                max_lifetime_seconds: 3600,
                single_instance: true,
                ..RemoteAgentLaunchSpec::default()
            })
            .await
            .is_err());
        assert_eq!(launcher.active.lock().unwrap().1, 1);
    }
}
