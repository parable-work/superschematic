//! Claim and drain the worker pool while renewing runner presence.
use super::{Error, Runner, WorkerContext};
use crate::forge::ClaimCheckInput;
use crate::health::HealthServer;
use std::future::Future;
use std::sync::Arc;
use std::time::Duration;
use tokio::task::JoinSet;
use tokio::time::MissedTickBehavior;

impl Runner {
    /// Runs the concurrent claim-and-execute pool. In `--once` mode, drains all
    /// available checks until `claim` returns `null` and all in-flight checks
    /// finish, returning the count of executed checks.
    pub async fn run(&mut self) -> Result<usize, Error> {
        self.run_until_shutdown(std::future::pending()).await
    }

    /// Runs the concurrent claim-and-execute pool until `--once` completes or
    /// `shutdown` resolves. When `shutdown` resolves, the runner stops claiming
    /// new checks, flips `/readyz` to `503 Service Unavailable`, waits for all
    /// in-flight checks to finish and clean up pods, and exits cleanly.
    pub async fn run_until_shutdown<F>(&mut self, shutdown: F) -> Result<usize, Error>
    where
        F: Future<Output = ()> + Send,
    {
        let health_server = match self.config.listen_addr.as_deref() {
            Some(addr) => Some(HealthServer::bind(addr, self.state.clone()).await?),
            None => None,
        };
        let result = self.run_pool(shutdown).await;
        if let Some(server) = health_server {
            server.shutdown().await;
        }
        self.telemetry.shutdown().await;
        result
    }

    async fn run_pool<F>(&mut self, shutdown: F) -> Result<usize, Error>
    where
        F: Future<Output = ()> + Send,
    {
        if self.runner_id.is_none() {
            self.bootstrap().await?;
        }
        let runner_id = self.runner_id.as_deref().expect("bootstrapped runner_id");
        let ctx = self.worker_context()?;
        self.state.set_draining(false);
        // Drive presence alongside the entire pool, including slow claim calls
        // and shutdown. Dropping this select also cancels any in-flight renewal.
        tokio::select! {
            biased;
            never = self.renew_presence(runner_id) => match never {},
            result = self.claim_and_drain(runner_id, ctx, shutdown) => result,
        }
    }

    async fn renew_presence(&self, runner_id: &str) -> std::convert::Infallible {
        let interval = self.runner_heartbeat_interval;
        let timeout = interval.min(Duration::from_secs(5));
        let mut ticker = tokio::time::interval(interval);
        ticker.set_missed_tick_behavior(MissedTickBehavior::Skip);
        ticker.tick().await; // Registration already renewed presence.
        let mut failures = 0u64;
        loop {
            ticker.tick().await;
            let beat = self.forge.heartbeat_runner(runner_id);
            let reason = match tokio::time::timeout(timeout, beat).await {
                Ok(Ok(())) => {
                    if failures > 0 {
                        eprintln!("runner heartbeat recovered (previous failures: {failures})");
                        failures = 0;
                    }
                    continue;
                }
                Err(_) => "timeout",
                Ok(Err(_)) => "request failed",
            };
            // SDK errors can carry URLs and remote response bodies.
            failures = failures.saturating_add(1);
            eprintln!("warning: runner heartbeat {reason} (consecutive failures: {failures})");
        }
    }

    async fn claim_and_drain(
        &self,
        runner_id: &str,
        ctx: Arc<WorkerContext>,
        shutdown: impl Future<Output = ()> + Send,
    ) -> Result<usize, Error> {
        let mut join_set: JoinSet<JoinedCheck> = JoinSet::new();
        let mut in_flight_cores: u32 = 0;
        let mut in_flight_memory_gb: u32 = 0;
        let mut processed = 0usize;
        let mut first_error: Option<Error> = None;
        let mut draining = false;

        let poll_interval = Duration::from_millis(self.config.poll_interval_ms.max(1));
        let mut backoff = Duration::from_millis(250);
        let mut retry_at = None;

        tokio::pin!(shutdown);

        loop {
            let now = tokio::time::Instant::now();
            if !draining && first_error.is_none() && retry_at.is_none_or(|at| now >= at) {
                let before = join_set.len();
                let result = {
                    let claims = self.claim_available(
                        runner_id,
                        &ctx,
                        &mut join_set,
                        processed,
                        &mut in_flight_cores,
                        &mut in_flight_memory_gb,
                    );
                    tokio::pin!(claims);
                    tokio::select! {
                        biased;
                        _ = &mut shutdown => {
                            // The forge may already have granted a lease. Finish
                            // the pending request but do not start another one.
                            draining = true;
                            self.state.set_draining(true);
                            claims.await
                        }
                        result = &mut claims => result,
                    }
                };
                if result.is_ok() || join_set.len() > before {
                    backoff = Duration::from_millis(250);
                    retry_at = None;
                }
                match result {
                    Ok(()) => {}
                    Err(failure) if failure.transient && !self.config.once => {
                        // The server may have acquired a lease before the response was lost.
                        // A later poll requests new work. Only the forge can recover a lost lease.
                        let suggested =
                            Duration::from_secs(failure.retry_after.unwrap_or(0).min(300));
                        let delay = backoff
                            .max(suggested)
                            .max(poll_interval.min(Duration::from_secs(30)));
                        eprintln!("warning: transient claim failure, polling again in {delay:?}");
                        retry_at = Some(tokio::time::Instant::now() + delay);
                        backoff = (backoff * 2).min(Duration::from_secs(30));
                    }
                    Err(failure) => first_error = Some(failure.error),
                }
            }
            // Joins and heartbeats still run during backoff. Neither shortens the deadline.
            let next_poll = retry_at.unwrap_or_else(|| tokio::time::Instant::now() + poll_interval);

            if join_set.is_empty() {
                if let Some(err) = first_error {
                    return Err(err);
                }
                if self.config.once || draining {
                    return Ok(processed);
                }
                tokio::select! {
                    biased;
                    _ = &mut shutdown => {
                        draining = true;
                        self.state.set_draining(true);
                    }
                    _ = tokio::time::sleep_until(next_poll) => {}
                }
                continue;
            }

            let can_poll_more = !draining
                && first_error.is_none()
                && join_set.len() < self.config.max_concurrency
                && self.config.cores.saturating_sub(in_flight_cores) > 0
                && self.config.memory_gb.saturating_sub(in_flight_memory_gb) > 0;

            tokio::select! {
                biased;
                _ = &mut shutdown, if !draining => {
                    draining = true;
                    self.state.set_draining(true);
                }
                Some(joined) = join_set.join_next() => {
                    record_joined_check(
                        joined,
                        &mut in_flight_cores,
                        &mut in_flight_memory_gb,
                        &mut processed,
                        &mut first_error,
                    );
                    self.state.set_counts(join_set.len(), processed);
                }
                _ = tokio::time::sleep_until(next_poll), if can_poll_more => {}
            }
        }
    }

    async fn claim_available(
        &self,
        runner_id: &str,
        ctx: &Arc<WorkerContext>,
        join_set: &mut JoinSet<JoinedCheck>,
        processed: usize,
        in_flight_cores: &mut u32,
        in_flight_memory_gb: &mut u32,
    ) -> Result<(), crate::forge::ClaimFailure> {
        while join_set.len() < self.config.max_concurrency && self.state.is_ready() {
            let free_cores = self.config.cores.saturating_sub(*in_flight_cores);
            let free_memory_gb = self.config.memory_gb.saturating_sub(*in_flight_memory_gb);
            if free_cores == 0 || free_memory_gb == 0 {
                break;
            }
            let claimed = self
                .forge
                .poll_claim(ClaimCheckInput {
                    runner_id: runner_id.to_string(),
                    labels: self.config.labels.clone(),
                    free_cores: i64::from(free_cores),
                    free_memory_gb: i64::from(free_memory_gb),
                })
                .await?;
            let Some(claim) = claimed else {
                break;
            };
            let req_cores = claim_resource(claim.cores, free_cores);
            let req_mem = claim_resource(claim.memory_gb, free_memory_gb);
            *in_flight_cores = in_flight_cores.saturating_add(req_cores);
            *in_flight_memory_gb = in_flight_memory_gb.saturating_add(req_mem);
            let worker_ctx = Arc::clone(ctx);
            join_set.spawn(async move {
                let check_id = claim.check.id.clone();
                let task_name = claim.check.name.clone();
                let result = worker_ctx.execute_claimed_check(&claim).await;
                JoinedCheck {
                    req_cores,
                    req_mem,
                    check_id,
                    task_name,
                    result,
                }
            });
            // Publish each acquisition before the next poll can block or retry.
            self.state.set_counts(join_set.len(), processed);
        }
        Ok(())
    }
}

struct JoinedCheck {
    req_cores: u32,
    req_mem: u32,
    check_id: String,
    task_name: String,
    result: Result<(), Error>,
}

fn record_joined_check(
    joined: Result<JoinedCheck, tokio::task::JoinError>,
    in_flight_cores: &mut u32,
    in_flight_memory_gb: &mut u32,
    processed: &mut usize,
    first_error: &mut Option<Error>,
) {
    match joined {
        Ok(done) => {
            *in_flight_cores = in_flight_cores.saturating_sub(done.req_cores);
            *in_flight_memory_gb = in_flight_memory_gb.saturating_sub(done.req_mem);
            *processed += 1;
            if let Err(err) = done.result {
                eprintln!(
                    "warning: check {} ({}) errored: {err}",
                    done.check_id, done.task_name
                );
            }
        }
        Err(join_err) => {
            if first_error.is_none() {
                *first_error = Some(Error::Execution(format!(
                    "worker task panicked: {join_err}"
                )));
            }
        }
    }
}

fn claim_resource(requested: Option<i64>, available: u32) -> u32 {
    let raw = requested.unwrap_or(1).max(1);
    u32::try_from(raw).unwrap_or(available).min(available)
}
