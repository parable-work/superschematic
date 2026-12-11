use std::time::Duration;

use crate::forge::{AppendCheckLogInput, ForgeClient};
use crate::runner::tail_lines;

/// Default interval between periodic live check-log flushes to the forge.
pub const DEFAULT_LIVE_LOG_FLUSH_INTERVAL: Duration = Duration::from_secs(1);

/// Byte threshold at which buffered host command output flushes immediately
/// without waiting for the next timer tick.
pub const LIVE_LOG_FLUSH_THRESHOLD_BYTES: usize = 16 * 1024;

/// Maximum UTF-8 bytes sent in a single `POST /api/checks/{id}/log` request.
pub const MAX_LOG_CHUNK_BYTES: usize = 64 * 1024;

/// Maximum lines retained in a passing check summary.
pub const PASSING_SUMMARY_MAX_LINES: usize = 20;

/// Maximum lines retained in a failing or errored check summary.
pub const FAILURE_SUMMARY_MAX_LINES: usize = 60;

/// Maximum byte budget for the log tail of a failing or errored check summary.
pub const FAILURE_SUMMARY_MAX_BYTES: usize = 8192;

/// Incrementally flushes UTF-8 check logs to `POST /api/checks/{id}/log`.
///
/// Tracks monotonic byte offsets for idempotent retries, degrades silently if
/// the forge returns `404`/`405`/`501`, and logs warnings without failing the
/// check on transient network or server errors.
pub(crate) struct CheckLogStreamer {
    forge: ForgeClient,
    check_id: String,
    lease_token: String,
    offset: i64,
    pending: String,
    supported: bool,
}

impl CheckLogStreamer {
    pub(crate) fn new(forge: ForgeClient, check_id: String, lease_token: String) -> Self {
        Self {
            forge,
            check_id,
            lease_token,
            offset: 0,
            pending: String::new(),
            supported: true,
        }
    }

    pub(crate) fn push(&mut self, text: &str) {
        if !self.supported || text.is_empty() {
            return;
        }
        self.pending.push_str(text);
    }

    pub(crate) fn pending_len(&self) -> usize {
        self.pending.len()
    }

    pub(crate) fn is_supported(&self) -> bool {
        self.supported
    }

    /// Flushes all currently buffered bytes in chunks up to [`MAX_LOG_CHUNK_BYTES`]
    /// with `final: false`.
    pub(crate) async fn flush(&mut self) {
        if !self.supported || self.pending.is_empty() {
            return;
        }
        while self.supported && !self.pending.is_empty() {
            let split = floor_char_boundary(&self.pending, MAX_LOG_CHUNK_BYTES);
            if split == 0 {
                break;
            }
            if !self.send_prefix(split, false).await {
                break;
            }
        }
    }

    /// Flushes any remaining buffered bytes and sends a terminal `final: true`
    /// marker so the forge can close the check's log stream.
    pub(crate) async fn finish(&mut self) {
        if !self.supported {
            return;
        }
        while self.supported && self.pending.len() > MAX_LOG_CHUNK_BYTES {
            let split = floor_char_boundary(&self.pending, MAX_LOG_CHUNK_BYTES);
            if split == 0 {
                break;
            }
            if !self.send_prefix(split, false).await {
                return;
            }
        }
        if !self.supported {
            return;
        }
        let split = self.pending.len();
        let _ = self.send_prefix(split, true).await;
    }

    async fn send_prefix(&mut self, split: usize, is_final: bool) -> bool {
        let chunk = self.pending[..split].to_string();
        let input = AppendCheckLogInput {
            lease_token: self.lease_token.clone(),
            offset: self.offset,
            chunk,
            r#final: Some(is_final),
        };
        match self.forge.append_check_log(&self.check_id, input).await {
            Ok(Some(res)) => {
                let advanced = res.next_offset.saturating_sub(self.offset);
                let consumed = usize::try_from(advanced)
                    .unwrap_or(split)
                    .min(self.pending.len());
                let drain_len = if consumed == 0 && split > 0 && res.next_offset == self.offset {
                    0
                } else {
                    floor_char_boundary(&self.pending, consumed.max(split.min(self.pending.len())))
                };
                if drain_len == 0 && split > 0 {
                    return false;
                }
                if drain_len > 0 {
                    self.pending.drain(..drain_len);
                }
                self.offset = res.next_offset.max(
                    self.offset
                        .saturating_add(i64::try_from(drain_len).unwrap_or(0)),
                );
                true
            }
            Ok(None) => {
                self.supported = false;
                self.pending.clear();
                false
            }
            Err(err) => {
                eprintln!(
                    "warning: append_check_log failed for check {} at offset {}: {err}",
                    self.check_id, self.offset
                );
                false
            }
        }
    }
}

/// Incrementally decodes arbitrary byte chunks into valid UTF-8 strings without
/// corrupting multi-byte UTF-8 characters split across pipe `read()` calls.
#[derive(Default)]
pub(crate) struct Utf8StreamDecoder {
    pending: Vec<u8>,
}

impl Utf8StreamDecoder {
    pub(crate) fn push_bytes(&mut self, bytes: &[u8]) -> String {
        if bytes.is_empty() {
            return String::new();
        }
        self.pending.extend_from_slice(bytes);
        let mut out = String::new();
        loop {
            match std::str::from_utf8(&self.pending) {
                Ok(valid) => {
                    out.push_str(valid);
                    self.pending.clear();
                    break;
                }
                Err(err) => {
                    let valid_up_to = err.valid_up_to();
                    if valid_up_to > 0 {
                        if let Ok(valid) = std::str::from_utf8(&self.pending[..valid_up_to]) {
                            out.push_str(valid);
                        }
                    }
                    match err.error_len() {
                        Some(invalid_len) => {
                            out.push('\u{FFFD}');
                            self.pending.drain(..valid_up_to + invalid_len);
                        }
                        None => {
                            if valid_up_to > 0 {
                                self.pending.drain(..valid_up_to);
                            }
                            break;
                        }
                    }
                }
            }
        }
        out
    }

    pub(crate) fn finish(&mut self) -> String {
        if self.pending.is_empty() {
            return String::new();
        }
        let out = String::from_utf8_lossy(&self.pending).into_owned();
        self.pending.clear();
        out
    }
}

/// Formats the log tail for a check summary: concise 20-line tail on success,
/// and up to 60 lines capped at 8192 bytes with a truncation header on failure.
pub(crate) fn format_log_tail(succeeded: bool, logs: &str) -> String {
    if succeeded {
        tail_lines(logs, PASSING_SUMMARY_MAX_LINES)
    } else {
        tail_lines_capped(logs, FAILURE_SUMMARY_MAX_LINES, FAILURE_SUMMARY_MAX_BYTES)
    }
}

/// Returns up to `max_lines` trailing lines of `text`, capped at `max_bytes`
/// total bytes. When either lines or bytes are omitted, prepends
/// `... (truncated; full log: <N> bytes)\n`.
pub fn tail_lines_capped(text: &str, max_lines: usize, max_bytes: usize) -> String {
    if text.is_empty() || max_lines == 0 || max_bytes == 0 {
        return String::new();
    }
    let lines: Vec<&str> = text.lines().collect();
    if lines.is_empty() {
        return String::new();
    }
    let start_idx = lines.len().saturating_sub(max_lines);
    let slice = &lines[start_idx..];
    let joined = slice.join("\n");
    if start_idx == 0 && joined.len() <= max_bytes {
        return joined;
    }

    let header = format!("... (truncated; full log: {} bytes)\n", text.len());
    if header.len() >= max_bytes {
        let end = floor_char_boundary(&header, max_bytes);
        return header[..end].to_string();
    }
    let budget = max_bytes - header.len();

    let mut chosen_start = slice.len();
    let mut used = 0usize;
    for (idx, line) in slice.iter().enumerate().rev() {
        let extra = if chosen_start == slice.len() {
            line.len()
        } else {
            line.len() + 1
        };
        if used + extra <= budget {
            used += extra;
            chosen_start = idx;
        } else {
            break;
        }
    }

    let body = if chosen_start < slice.len() {
        slice[chosen_start..].join("\n")
    } else {
        let last = slice[slice.len() - 1];
        let mut byte_start = last.len().saturating_sub(budget);
        while byte_start < last.len() && !last.is_char_boundary(byte_start) {
            byte_start += 1;
        }
        last[byte_start..].to_string()
    };

    format!("{header}{body}")
}

fn floor_char_boundary(s: &str, max_bytes: usize) -> usize {
    let mut end = max_bytes.min(s.len());
    while end > 0 && !s.is_char_boundary(end) {
        end -= 1;
    }
    end
}
