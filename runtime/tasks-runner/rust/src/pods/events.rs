//! A cursor is committed only once the complete HTTP response has arrived.
//! Buffer one small poll in memory. Spill large pages to an anonymous file
//! so a retry cannot duplicate live output and the runner can still send the
//! entire log to the forge without retaining it in the check summary.

use super::extract_event_text;
use crate::log_stream::Utf8StreamDecoder;
use crate::runner::MAX_CAPTURED_LOG_BYTES;
use serde_json::Value;
use superschematic_tasks_sandbox_api_sdk::SDKError;
use tokio::io::{AsyncReadExt, AsyncSeekExt, AsyncWriteExt};

// Limit a single unterminated data line independently of the page size.
const MAX_LINE_BYTES: usize = 4 * 1024 * 1024;

#[derive(Default)]
pub(crate) struct EventPage {
    pub(crate) cursor: i64,
    pending: String,
    file: Option<tokio::fs::File>,
    decoder: Utf8StreamDecoder,
}

impl EventPage {
    async fn spill(&mut self) -> std::io::Result<()> {
        if self.file.is_none() {
            self.file = Some(tokio::fs::File::from_std(tempfile::tempfile()?));
        }
        if let Some(file) = &mut self.file {
            file.write_all(self.pending.as_bytes()).await?;
            self.pending = String::new();
        }
        Ok(())
    }

    pub(crate) async fn next_text(&mut self) -> std::io::Result<Option<String>> {
        let Some(file) = &mut self.file else {
            return Ok((!self.pending.is_empty()).then(|| std::mem::take(&mut self.pending)));
        };
        let mut bytes = vec![0; 64 * 1024];
        loop {
            let n = file.read(&mut bytes).await?;
            if n == 0 {
                self.file = None;
                return Ok(None);
            }
            let text = self.decoder.push_bytes(&bytes[..n]);
            if !text.is_empty() {
                return Ok(Some(text));
            }
        }
    }
}

#[derive(Default)]
struct Parser {
    initial: i64,
    id: Option<i64>,
    sse: bool,
    partial: Vec<u8>,
    skipping: bool,
    page: EventPage,
}

impl Parser {
    fn new(initial: i64, header: Option<i64>) -> Self {
        let mut parser = Self {
            initial,
            ..Self::default()
        };
        parser.page.cursor = initial.max(header.unwrap_or(initial));
        parser
    }

    fn line(&mut self) {
        let raw = String::from_utf8_lossy(&self.partial);
        let line = raw.trim_end_matches(['\n', '\r']);
        let field = line.split_once(':').map(|(name, _)| name);
        if !self.sse && matches!(field, Some("" | "event" | "retry" | "id" | "data")) {
            self.sse = true;
            // Discard a non-SSE preamble. A plain text response is
            // returned as-is only for a poll from cursor zero.
            self.page.pending.clear();
            self.page.file = None;
        }
        if !self.sse {
            if self.initial == 0 {
                self.page.pending.push_str(&raw);
            }
        } else if line.is_empty() {
            self.id = None;
        } else if let Some(id) = line.strip_prefix("id:") {
            if let Ok(id) = id.trim().parse() {
                self.id = Some(id);
                self.page.cursor = self.page.cursor.max(id);
            }
        } else if let Some(data) = line.strip_prefix("data:") {
            let data = data.trim();
            let repeated = self.initial > 0 && self.id.is_some_and(|id| id <= self.initial);
            if !repeated && !data.is_empty() {
                let text = match serde_json::from_str::<Value>(data) {
                    Ok(value) => extract_event_text(&value),
                    Err(_) => Some(data.to_string()),
                };
                if let Some(text) = text {
                    self.page.pending.push_str(&text);
                    if !text.ends_with('\n') {
                        self.page.pending.push('\n');
                    }
                }
            }
        }
        self.partial.clear();
    }

    async fn feed(&mut self, chunk: &[u8]) -> Result<(), SDKError> {
        for part in chunk.split_inclusive(|b| *b == b'\n') {
            if self.skipping {
                self.skipping = !part.ends_with(b"\n");
                continue;
            }
            if self.partial.len().saturating_add(part.len()) > MAX_LINE_BYTES {
                // Preserve the cursor, earlier evidence and later events. Dropping
                // the whole poll would also make us request the same line again.
                self.partial.extend_from_slice(&part[..part.len().min(5)]);
                let data = self.partial.starts_with(b"data:");
                self.partial.clear();
                if data {
                    self.partial.extend_from_slice(b"data: ");
                }
                self.partial
                    .extend_from_slice(b"[execution log line over 4 MiB omitted]\n");
                self.skipping = !part.ends_with(b"\n");
            } else {
                self.partial.extend_from_slice(part);
            }
            if self.skipping || part.ends_with(b"\n") {
                self.line();
                if self.page.pending.len() >= MAX_CAPTURED_LOG_BYTES {
                    self.page.spill().await.map_err(io_error)?;
                }
            }
        }
        Ok(())
    }

    async fn finish(mut self) -> Result<EventPage, SDKError> {
        if !self.partial.is_empty() {
            self.line();
        }
        if self.page.file.is_some() || self.page.pending.len() > MAX_CAPTURED_LOG_BYTES {
            self.page.spill().await.map_err(io_error)?;
            if let Some(file) = &mut self.page.file {
                file.rewind().await.map_err(io_error)?;
            }
        }
        Ok(self.page)
    }
}

fn io_error(e: std::io::Error) -> SDKError {
    SDKError::Request(format!("buffering execution log page: {e}"))
}

pub(super) async fn read(
    mut response: reqwest::Response,
    cursor: i64,
    header: Option<i64>,
) -> Result<EventPage, SDKError> {
    let mut parser = Parser::new(cursor, header);
    while let Some(chunk) = response.chunk().await? {
        parser.feed(&chunk).await?;
    }
    parser.finish().await
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn large_pages_preserve_utf8_and_cursor_across_chunk_boundaries() {
        let mut parser = Parser::new(2, Some(5));
        let data = "日".repeat(23_001);
        let payload = format!("comment\r\nid: 2\ndata: duplicate\n\nid: 3\ndata: {data}\n\ndata: {data}\n\nid: 6\ndata: {data}\n\ndata: {data}\n\ndata: tail");
        for part in payload.as_bytes().chunks(83) {
            parser.feed(part).await.unwrap();
        }
        let mut page = parser.finish().await.unwrap();
        assert!(page.file.is_some());
        assert_eq!(page.cursor, 6);
        let mut all = String::new();
        while let Some(chunk) = page.next_text().await.unwrap() {
            assert!(chunk.len() <= MAX_CAPTURED_LOG_BYTES);
            all.push_str(&chunk);
        }
        assert_eq!(all, format!("{}tail\n", format!("{data}\n").repeat(4)));
    }

    #[tokio::test]
    async fn oversized_line_does_not_discard_the_rest_of_the_poll() {
        let mut parser = Parser::new(0, None);
        parser
            .feed(b"id: 1\ndata: prior\n\nid: 2\ndata: ")
            .await
            .unwrap();
        parser.feed(&vec![b'x'; MAX_LINE_BYTES]).await.unwrap();
        parser
            .feed(b"ignored\n\nid: 3\ndata: later\n")
            .await
            .unwrap();
        let mut page = parser.finish().await.unwrap();
        assert_eq!(page.cursor, 3);
        assert_eq!(
            page.next_text().await.unwrap().unwrap(),
            "prior\n[execution log line over 4 MiB omitted]\nlater\n"
        );
    }

    #[tokio::test]
    async fn raw_logs_only_return_on_initial_poll() {
        for (cursor, expected) in [(0, Some("a\r\nb")), (1, None)] {
            let mut parser = Parser::new(cursor, Some(7));
            parser.feed(b"a\r\nb").await.unwrap();
            let mut page = parser.finish().await.unwrap();
            assert_eq!(page.cursor, 7);
            assert_eq!(page.next_text().await.unwrap().as_deref(), expected);
            assert!(page.next_text().await.unwrap().is_none());
        }
    }
}
