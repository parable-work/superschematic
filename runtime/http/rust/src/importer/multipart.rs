//! A `multipart/form-data` body read as it arrives (#820): its parts in
//! order, the bytes of each a chunk at a time, no more than a part's
//! headers or a chunk held at once. [`crate::upload`] reads the same bodies
//! whole, for the routes that take a file as an argument, and holds a body
//! to the same counts.

use std::future::poll_fn;
use std::pin::Pin;
use std::task::{Context, Poll};

use futures_core::Stream;

use crate::bucket::Bytes;
use crate::upload::{
    clean_part_filename, media_type_of, multipart_boundary, parse_header_params,
    BODY_NOT_MULTIPART, MAX_MULTIPART_HEADER_BYTES, MAX_MULTIPART_HEADER_LINES,
    MAX_MULTIPART_PARTS,
};
use crate::{ApiError, BoxError};

/// A body as it arrives.
pub type BodyStream = Pin<Box<dyn Stream<Item = Result<Bytes, BoxError>> + Send>>;

/// A body a host read whole.
pub fn whole_body(body: Bytes) -> BodyStream {
    struct Whole(Option<Bytes>);
    impl Stream for Whole {
        type Item = Result<Bytes, BoxError>;

        fn poll_next(mut self: Pin<&mut Self>, _: &mut Context<'_>) -> Poll<Option<Self::Item>> {
            Poll::Ready(self.0.take().map(Ok))
        }
    }
    Box::pin(Whole(Some(body)))
}

/// A server's request body.
#[cfg(feature = "server")]
pub fn body_stream(body: axum::body::Body) -> BodyStream {
    struct Sent(axum::body::BodyDataStream);
    impl Stream for Sent {
        type Item = Result<Bytes, BoxError>;

        fn poll_next(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Option<Self::Item>> {
            let chunk = Pin::new(&mut self.0).poll_next(cx);
            chunk.map(|chunk| chunk.map(|chunk| chunk.map_err(Into::into)))
        }
    }
    Box::pin(Sent(body.into_data_stream()))
}

/// What a part's headers say of it.
pub(super) struct Part {
    pub name: String,
    /// The file it is, or none for a field.
    pub filename: Option<String>,
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum At {
    /// Before a delimiter: the body's preamble, or a part's bytes.
    Bytes,
    /// Past a delimiter.
    Delimiter,
    /// Past the one that closes the body.
    End,
}

pub(super) struct Multipart {
    body: BodyStream,
    /// The bytes that may still come, of the ones the body may hold.
    left: u64,
    held: Vec<u8>,
    /// The line end a delimiter follows, and the delimiter.
    delimiter: Vec<u8>,
    at: At,
    parts: usize,
    header_lines: usize,
    header_bytes: usize,
}

fn malformed() -> ApiError {
    ApiError::bad_request(BODY_NOT_MULTIPART)
}

fn too_large() -> ApiError {
    ApiError::payload_too_large("Request body exceeds the accepted size")
}

fn find(held: &[u8], sought: &[u8]) -> Option<usize> {
    held.windows(sought.len()).position(|at| at == sought)
}

impl Multipart {
    /// The parts of `body`, whose `Content-Type` is `content_type` and
    /// which holds at most `limit` bytes.
    pub fn new(content_type: &str, body: BodyStream, limit: u64) -> Result<Self, ApiError> {
        if media_type_of(content_type) != "multipart/form-data" {
            return Err(malformed());
        }
        let boundary = multipart_boundary(content_type).ok_or_else(malformed)?;
        Ok(Self {
            body,
            left: limit,
            // The first delimiter follows no line end.
            held: b"\r\n".to_vec(),
            delimiter: format!("\r\n--{boundary}").into_bytes(),
            at: At::Bytes,
            parts: 0,
            header_lines: MAX_MULTIPART_HEADER_LINES,
            header_bytes: MAX_MULTIPART_HEADER_BYTES,
        })
    }

    /// Reads more of the body, which is cut short when there is none.
    async fn fill(&mut self) -> Result<(), ApiError> {
        loop {
            let body = &mut self.body;
            match poll_fn(|cx| body.as_mut().poll_next(cx)).await {
                Some(Ok(chunk)) if chunk.is_empty() => {}
                Some(Ok(chunk)) => {
                    self.left = self
                        .left
                        .checked_sub(chunk.len() as u64)
                        .ok_or_else(too_large)?;
                    self.held.extend_from_slice(&chunk);
                    return Ok(());
                }
                Some(Err(err)) if is_length_limit(err.as_ref()) => return Err(too_large()),
                Some(Err(_)) | None => return Err(malformed()),
            }
        }
    }

    /// The next part, past what is left of the one before it.
    pub async fn part(&mut self) -> Result<Option<Part>, ApiError> {
        loop {
            while self.chunk().await?.is_some() {}
            if self.at == At::End {
                return Ok(None);
            }
            if let Some(part) = self.headers().await? {
                return Ok(Some(part));
            }
        }
    }

    /// The part's next bytes, or none at its end.
    pub async fn chunk(&mut self) -> Result<Option<Vec<u8>>, ApiError> {
        while self.at == At::Bytes {
            if let Some(end) = find(&self.held, &self.delimiter) {
                let rest = self.held.split_off(end + self.delimiter.len());
                self.held.truncate(end);
                self.at = At::Delimiter;
                let last = std::mem::replace(&mut self.held, rest);
                if last.is_empty() {
                    break;
                }
                return Ok(Some(last));
            }
            // The end of what is held may begin a delimiter.
            let whole = (self.held.len() + 1).saturating_sub(self.delimiter.len());
            if whole > 0 {
                let rest = self.held.split_off(whole);
                return Ok(Some(std::mem::replace(&mut self.held, rest)));
            }
            self.fill().await?;
        }
        Ok(None)
    }

    async fn hold(&mut self, count: usize) -> Result<(), ApiError> {
        while self.held.len() < count {
            self.fill().await?;
        }
        Ok(())
    }

    /// The part a delimiter begins; none for one that is no form field, and
    /// for the delimiter that closes the body.
    async fn headers(&mut self) -> Result<Option<Part>, ApiError> {
        self.hold(2).await?;
        if self.held.starts_with(b"--") {
            self.at = At::End;
            return Ok(None);
        }
        let mut padding = 0;
        loop {
            self.hold(padding + 2).await?;
            match self.held[padding] {
                b' ' | b'\t' if padding < MAX_MULTIPART_HEADER_LINES => padding += 1,
                b'\r' if self.held[padding + 1] == b'\n' => break,
                _ => return Err(malformed()),
            }
        }
        self.parts += 1;
        if self.parts > MAX_MULTIPART_PARTS {
            return Err(malformed());
        }
        // The line end after the delimiter is kept, so a part of no headers
        // ends them where any other does.
        self.held.drain(..padding);
        let end = loop {
            if let Some(end) = find(&self.held, b"\r\n\r\n") {
                break end;
            }
            if self.held.len() > self.header_bytes {
                return Err(malformed());
            }
            self.fill().await?;
        };
        self.header_bytes = self.header_bytes.checked_sub(end).ok_or_else(malformed)?;
        let rest = self.held.split_off(end + 4);
        let head = std::mem::replace(&mut self.held, rest);
        self.at = At::Bytes;
        let head = String::from_utf8_lossy(&head[..end]);
        let mut disposition = None;
        for line in head.split("\r\n").filter(|line| !line.is_empty()) {
            self.header_lines = self.header_lines.checked_sub(1).ok_or_else(malformed)?;
            if let Some((name, value)) = line.split_once(':') {
                if name.trim().eq_ignore_ascii_case("content-disposition") {
                    disposition = Some(value.trim().to_owned());
                }
            }
        }
        let disposition = disposition.unwrap_or_default();
        let (form, params) = disposition.split_once(';').unwrap_or((&disposition, ""));
        if !form.trim().eq_ignore_ascii_case("form-data") {
            return Ok(None);
        }
        let mut params = parse_header_params(params);
        let filename = params
            .remove("filename*")
            .or_else(|| params.remove("filename"))
            .and_then(|name| clean_part_filename(&name));
        Ok(params.remove("name").map(|name| Part { name, filename }))
    }
}

#[cfg(feature = "server")]
fn is_length_limit(err: &(dyn std::error::Error + Send + Sync + 'static)) -> bool {
    let mut source: Option<&(dyn std::error::Error + 'static)> = Some(err);
    while let Some(current) = source {
        if current.is::<http_body_util::LengthLimitError>() {
            return true;
        }
        source = current.source();
    }
    false
}

#[cfg(not(feature = "server"))]
fn is_length_limit(_: &(dyn std::error::Error + Send + Sync + 'static)) -> bool {
    false
}
