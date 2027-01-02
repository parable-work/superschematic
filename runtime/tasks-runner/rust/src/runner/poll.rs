//! One bounded status loop for both live tasks and auxiliary pod commands.
use std::future::Future;
use std::time::Duration;

use tokio::time::Instant;

use super::check::command_timeout;
use super::{Error, ExecutionView, WorkerContext, MAX_CAPTURED_LOG_BYTES};
use crate::log_stream::CheckLogStreamer;
use crate::pods::{execution_is_terminal, PodsClient, StartExecutionInput};

const MAX_POLL_INTERVAL: Duration = Duration::from_secs(2);
// Give Pods time to publish its own timed_out status and evidence. Neither
// retries nor log reads reset the deadline for a running command.
const STATUS_GRACE: Duration = Duration::from_secs(5);
const LOG_DRAIN_GRACE: Duration = Duration::from_secs(5);
const PREEMPTIONS: [&str; 2] = ["termination=Preempted", "termination=Evicted"];
const MARKER_BYTES: usize = PREEMPTIONS[0].len();

/// A lost workload is replayable only on a confirmed eviction or preemption.
pub(super) fn is_spot_preemption_or_eviction(status: &ExecutionView, logs: &str) -> bool {
    status.state == "lost"
        && status.oom_killed != Some(true)
        && PREEMPTIONS.iter().any(|marker| logs.contains(marker))
}

#[derive(Default)]
struct LogTail {
    text: String,
    preemption: Option<&'static str>,
}

impl LogTail {
    fn push(&mut self, chunk: &str) {
        // A marker may straddle two event pages or roll out of the byte tail.
        if self.preemption.is_none() {
            let overlap = &self.text[self
                .text
                .ceil_char_boundary(self.text.len().saturating_sub(MARKER_BYTES))..];
            let seam = format!(
                "{overlap}{}",
                &chunk[..chunk.floor_char_boundary(MARKER_BYTES)]
            );
            self.preemption = PREEMPTIONS
                .into_iter()
                .find(|marker| chunk.contains(marker) || seam.contains(marker));
        }
        if chunk.len() >= MAX_CAPTURED_LOG_BYTES {
            self.text.clear();
            self.text
                .push_str(&chunk[chunk.ceil_char_boundary(chunk.len() - MAX_CAPTURED_LOG_BYTES)..]);
        } else {
            let excess = (self.text.len() + chunk.len()).saturating_sub(MAX_CAPTURED_LOG_BYTES);
            self.text.drain(..self.text.ceil_char_boundary(excess));
            self.text.push_str(chunk);
        }
    }
}

struct Events {
    streamer: Option<CheckLogStreamer>,
    cursor: i64,
    tail: LogTail,
}

impl Events {
    async fn append(&mut self, chunk: &str) {
        // The streamer retries a failed append at its original offset.
        // Stop sending if a gap would otherwise build up in memory.
        let Some(streamer) = &mut self.streamer else {
            return;
        };
        if !streamer.is_supported() {
            return;
        }
        if chunk.len() + streamer.pending_len() > MAX_CAPTURED_LOG_BYTES {
            streamer.flush().await;
            if chunk.len() + streamer.pending_len() > MAX_CAPTURED_LOG_BYTES {
                self.streamer = None;
                return;
            }
        }
        streamer.push(chunk);
    }

    async fn read(&mut self, pods: &PodsClient, pod_id: &str, id: &str, last: bool) -> bool {
        let mut progress = false;
        if let Ok(mut page) = pods.execution_event_page(pod_id, id, self.cursor).await {
            progress = page.cursor > self.cursor;
            self.cursor = page.cursor;
            loop {
                match page.next_text().await {
                    Ok(Some(chunk)) => {
                        self.tail.push(&chunk);
                        self.append(&chunk).await;
                    }
                    Ok(None) => break,
                    Err(err) => {
                        eprintln!("warning: reading buffered execution logs: {err}");
                        self.streamer = None;
                        break;
                    }
                }
            }
        }
        if let Some(streamer) = &mut self.streamer {
            if last {
                streamer.finish().await;
            } else {
                streamer.flush().await;
            }
        }
        progress
    }
}

struct PollDelay {
    initial: Duration,
    next: Duration,
    limit: Duration,
}

impl PollDelay {
    fn new(interval: Duration, flush: Option<Duration>) -> Self {
        let initial = interval.clamp(Duration::from_millis(1), MAX_POLL_INTERVAL);
        let limit = flush
            .unwrap_or(MAX_POLL_INTERVAL)
            .clamp(initial, MAX_POLL_INTERVAL);
        Self {
            initial,
            next: initial,
            limit,
        }
    }

    fn after(&mut self, progress: bool) -> Duration {
        if progress {
            self.next = self.initial;
        }
        let delay = self.next;
        self.next = self.limit.min(delay.saturating_mul(2));
        delay
    }
}

// Use one absolute deadline from dispatch through every read and retry.
async fn await_status<T>(
    started: Instant,
    timeout: i64,
    work: impl Future<Output = Result<T, Error>>,
) -> Result<T, Error> {
    let budget = Duration::from_secs(timeout as u64) + STATUS_GRACE;
    let deadline = started.checked_add(budget).ok_or_else(|| {
        Error::Execution("execution timeout exceeds the monotonic clock range".into())
    })?;
    tokio::time::timeout_at(deadline, work).await.map_err(|_| {
        Error::Execution(format!(
            "timed out waiting for pod execution (timeout_seconds={timeout} outcome=unknown replay_suppressed=true)"
        ))
    })?
}

impl WorkerContext {
    pub(super) async fn exec_and_wait(
        &self,
        pod_id: &str,
        shell: &str,
        cwd: &str,
        timeout_seconds: i64,
        expected_runtime_epoch: Option<i64>,
        traceparent: Option<&str>,
    ) -> Result<(ExecutionView, String), Error> {
        let (status, logs, _) = self
            .exec_in_pod(
                pod_id,
                StartExecutionInput {
                    argv: None,
                    shell: Some(shell.to_string()),
                    cwd: Some(cwd.to_string()),
                    environment: None,
                    timeout_seconds: Some(timeout_seconds),
                    expected_runtime_epoch,
                },
                traceparent,
                None,
            )
            .await?;
        Ok((status, logs))
    }

    pub(super) async fn exec_in_pod(
        &self,
        pod_id: &str,
        input: StartExecutionInput,
        traceparent: Option<&str>,
        streamer: Option<CheckLogStreamer>,
    ) -> Result<(ExecutionView, String, bool), Error> {
        let pods = self.pods()?;
        let timeout = command_timeout(input.timeout_seconds);
        let mut delay = PollDelay::new(
            pods.poll_interval(),
            streamer.as_ref().map(|_| self.log_flush_interval),
        );
        let mut events = Events {
            streamer,
            cursor: 0,
            tail: LogTail::default(),
        };

        let (id, status) = await_status(Instant::now(), timeout, async {
            let id = pods
                .start_execution_with_trace(pod_id, input, traceparent)
                .await?;
            let mut previous = None;
            let mut last_read: Option<Instant> = None;
            loop {
                let status = pods.get_execution(pod_id, &id).await?;
                if execution_is_terminal(&status) {
                    return Ok((id, status));
                }
                let mut progress = previous.as_ref().is_some_and(|old| *old != status.state);
                previous = Some(status.state);
                if events
                    .streamer
                    .as_ref()
                    .is_some_and(CheckLogStreamer::is_supported)
                    && last_read.is_none_or(|last| last.elapsed() >= self.log_flush_interval)
                {
                    progress |= events.read(pods, pod_id, &id, false).await;
                    last_read = Some(Instant::now());
                }
                tokio::time::sleep(delay.after(progress)).await;
            }
        })
        .await?;

        // Once a terminal status is known, a stalled log endpoint cannot
        // change the result of a command that already finished.
        let _ = tokio::time::timeout(LOG_DRAIN_GRACE, events.read(pods, pod_id, &id, true)).await;
        let preempted =
            is_spot_preemption_or_eviction(&status, events.tail.preemption.unwrap_or_default());
        Ok((status, events.tail.text, preempted))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn a_stalled_status_read_cannot_extend_the_execution_deadline() {
        let started = Instant::now() - Duration::from_secs(1) - STATUS_GRACE;
        let err = await_status::<()>(started, 1, std::future::pending())
            .await
            .unwrap_err();
        let message = err.to_string();
        assert!(message.contains("timeout_seconds=1"));
        assert!(message.contains("replay_suppressed=true"));
    }

    #[test]
    fn polls_back_off_but_progress_and_live_logs_remain_responsive() {
        let mut delay = PollDelay::new(Duration::from_millis(150), None);
        let got: Vec<_> = (0..7).map(|_| delay.after(false).as_millis()).collect();
        assert_eq!(got, [150, 300, 600, 1200, 2000, 2000, 2000]);
        assert_eq!(delay.after(true), Duration::from_millis(150));
        let mut live = PollDelay::new(Duration::from_millis(100), Some(Duration::from_millis(150)));
        assert_eq!(live.after(false), Duration::from_millis(100));
        assert_eq!(live.after(false), Duration::from_millis(150));
    }

    #[test]
    fn logs_keep_a_bounded_utf8_tail_and_split_termination_marker() {
        let mut logs = LogTail::default();
        logs.push("worker termination=Pre");
        logs.push("empted\n");
        logs.push(&"x".repeat(MAX_CAPTURED_LOG_BYTES + 42));
        logs.push("last \u{1f980}");
        assert_eq!(logs.text.len(), MAX_CAPTURED_LOG_BYTES);
        assert!(logs.text.ends_with("last \u{1f980}"));
        assert_eq!(logs.preemption, Some("termination=Preempted"));
        logs.push(&"\u{65e5}".repeat(MAX_CAPTURED_LOG_BYTES));
        assert!(logs.text.len() <= MAX_CAPTURED_LOG_BYTES);
        assert!(logs.text.ends_with("\u{65e5}"));
    }
}
