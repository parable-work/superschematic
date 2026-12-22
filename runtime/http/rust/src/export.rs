//! An export (#820): the route the loader adds beside a list that declares
//! `export`, which streams every row the list holds for its caller, one
//! JSON value a line (`application/x-ndjson`).
//!
//! It reads the list a page at a time, by the list's own handler, so an
//! export holds what the list holds: its filter, its search and its order,
//! its row rule, its table's `@audience` and its tenant. A page is read
//! once the one before it is taken, and none is kept, so a slow client
//! holds neither the rows nor a transaction. Each page is a transaction of
//! its own, after the last row of the one before: an export is no
//! snapshot, and a row written behind the cursor while it runs is not in
//! it.
//!
//! An export may outlast what let its caller begin it, so the route's
//! `read` establishes the caller anew before each page after the first, as
//! a subscription's does before each run. One who may no longer read gets
//! no more rows, and the refusal as the last line.
//!
//! A page that fails before the first byte is answered as the list answers
//! it. After it the status is sent, so the stream says how it ended in its
//! last line, which no row can be, since no view has a member whose name
//! begins with `$`:
//!
//! ```text
//! {"$end":{"rows":1204}}      every row was sent
//! {"$error":{"status":500,…}} the rows stop short, for this problem
//! ```
//!
//! A stream that ends with neither was cut.

use std::convert::Infallible;
use std::future::{poll_fn, Future};
use std::pin::Pin;
use std::task::{Context, Poll};

use bytes::Bytes;
use futures_core::Stream;
use http::header::{CACHE_CONTROL, CONTENT_TYPE, X_CONTENT_TYPE_OPTIONS};
use http::HeaderValue;
use serde::Serialize;
use serde_json::{json, Value};

use crate::operation::log_internal_error;
use crate::page::{Page, PageRequest, CURSOR_PARAM, LIMIT_PARAM};
use crate::params::QueryValues;
use crate::response::{error_bytes_response, problem_body};
use crate::ApiError;

/// The media type of an export.
pub const EXPORT_CONTENT_TYPE: &str = "application/x-ndjson";

type Read = Pin<Box<dyn Future<Output = Result<Page<Value>, ApiError>> + Send>>;

/// An export's body: its lines, a page of them a chunk, or a refusal's
/// problem whole.
pub struct Lines {
    /// The chunk to send next.
    ready: Option<Bytes>,
    rest: Option<Rest>,
}

/// The pages an export has still to read.
struct Rest {
    read: Box<dyn FnMut(PageRequest) -> Read + Send>,
    /// The page to read once the client has taken the one before.
    next: PageRequest,
    reading: Option<Read>,
    rows: usize,
    request_id: Option<String>,
}

impl Rest {
    /// The lines of `page`, and whether another is to be read.
    fn lines(&mut self, page: Result<Page<Value>, ApiError>) -> (Bytes, bool) {
        let mut out = Vec::new();
        let page = page.and_then(|page| {
            for item in &page.items {
                write_line(&mut out, item)?;
                self.rows += 1;
            }
            Ok(page.next)
        });
        let last = match page {
            Ok(Some(next)) => {
                self.next.cursor = Some(next);
                return (Bytes::from(out), true);
            }
            Ok(None) => json!({"$end": {"rows": self.rows}}),
            Err(err) => {
                log_internal_error(&err, self.request_id.as_deref());
                json!({"$error": problem_body(&err, self.request_id.as_deref())})
            }
        };
        out.extend_from_slice(last.to_string().as_bytes());
        out.push(b'\n');
        (Bytes::from(out), false)
    }
}

fn write_line(out: &mut Vec<u8>, item: &impl Serialize) -> Result<(), ApiError> {
    let kept = out.len();
    if let Err(err) = serde_json::to_writer(&mut *out, item) {
        out.truncate(kept);
        return Err(ApiError::internal(format!(
            "The response could not be serialized: {err}"
        )));
    }
    out.push(b'\n');
    Ok(())
}

impl Stream for Lines {
    type Item = Result<Bytes, Infallible>;

    // Polled as the client takes, and dropped with the read it waits for,
    // whose transaction rolls back, when the client goes.
    fn poll_next(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Option<Self::Item>> {
        let lines = self.get_mut();
        loop {
            if let Some(chunk) = lines.ready.take() {
                return Poll::Ready(Some(Ok(chunk)));
            }
            let Some(rest) = lines.rest.as_mut() else {
                return Poll::Ready(None);
            };
            let next = &rest.next;
            let read = &mut rest.read;
            let reading = rest.reading.get_or_insert_with(|| read(next.clone()));
            let page = match reading.as_mut().poll(cx) {
                Poll::Pending => return Poll::Pending,
                Poll::Ready(page) => page,
            };
            rest.reading = None;
            let (chunk, more) = rest.lines(page);
            if !more {
                lines.rest = None;
            }
            // An empty chunk is no chunk of an HTTP/1.1 body.
            lines.ready = Some(chunk).filter(|chunk| !chunk.is_empty());
        }
    }
}

/// `query` without a list's `cursor` and `limit`, which an export takes
/// neither of: it reads the pages itself, from the first.
pub fn unpaged(query: &QueryValues) -> QueryValues {
    QueryValues::new(
        query
            .pairs()
            .iter()
            .filter(|(name, _)| name != CURSOR_PARAM && name != LIMIT_PARAM)
            .cloned()
            .collect(),
    )
}

/// The response of an export: `first` is the first page's request, whose
/// limit is how many rows each page reads, and `read` the page it is asked
/// for, by the list's own handler. The first page is read before it
/// answers, so the list's refusals are the export's.
pub async fn export_response<F, R>(
    first: PageRequest,
    request_id: Option<&str>,
    mut read: F,
) -> http::Response<Lines>
where
    F: FnMut(PageRequest) -> R + Send + 'static,
    R: Future<Output = Result<Page<Value>, ApiError>> + Send + 'static,
{
    let page = match read(first.clone()).await {
        Ok(page) => page,
        Err(err) => {
            log_internal_error(&err, request_id);
            return error_bytes_response(err).map(|problem| Lines {
                ready: Some(problem),
                rest: None,
            });
        }
    };
    let mut rest = Rest {
        read: Box::new(move |page| Box::pin(read(page))),
        next: first,
        reading: None,
        rows: 0,
        request_id: request_id.map(str::to_owned),
    };
    let (chunk, more) = rest.lines(Ok(page));
    let mut response = http::Response::new(Lines {
        ready: Some(chunk).filter(|chunk| !chunk.is_empty()),
        rest: more.then_some(rest),
    });
    let headers = response.headers_mut();
    headers.insert(CONTENT_TYPE, HeaderValue::from_static(EXPORT_CONTENT_TYPE));
    headers.insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
    headers.insert(X_CONTENT_TYPE_OPTIONS, HeaderValue::from_static("nosniff"));
    response
}

/// An export's response whole, for a host that answers a request with its
/// response's bytes (`Api::handle`, D116), which holds every row at once.
pub async fn whole(response: http::Response<Lines>) -> http::Response<Bytes> {
    let (parts, mut lines) = response.into_parts();
    let mut body = Vec::new();
    while let Some(Ok(chunk)) = poll_fn(|cx| Pin::new(&mut lines).poll_next(cx)).await {
        body.extend_from_slice(&chunk);
    }
    http::Response::from_parts(parts, Bytes::from(body))
}

#[cfg(test)]
mod tests {
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::sync::Arc;

    use super::*;
    use crate::page::Cursor;

    /// A list of `rows` rows, which fails with `failure` at the page that
    /// begins at the row `at`, and how many pages it read.
    fn list(
        rows: usize,
        failure: Option<(usize, ApiError)>,
    ) -> (
        impl FnMut(PageRequest) -> Read + Send + 'static,
        Arc<AtomicUsize>,
    ) {
        let read = Arc::new(AtomicUsize::new(0));
        let counted = Arc::clone(&read);
        let list = move |page: PageRequest| -> Read {
            counted.fetch_add(1, Ordering::SeqCst);
            let from: usize = page.cursor.map_or(0, |cursor| cursor.decode().unwrap());
            let failure = failure.clone().filter(|(at, _)| *at == from);
            Box::pin(async move {
                if let Some((_, err)) = failure {
                    return Err(err);
                }
                let to = rows.min(from + usize::try_from(page.limit).unwrap());
                let items = (from..to).map(Value::from).collect();
                Ok(if to < rows {
                    Page::more(items, Cursor::encode(&to)?)
                } else {
                    Page::last(items)
                })
            })
        };
        (list, read)
    }

    async fn text(response: http::Response<Lines>) -> (u16, String, String) {
        let response = whole(response).await;
        (
            response.status().as_u16(),
            response.headers()[CONTENT_TYPE]
                .to_str()
                .unwrap()
                .to_owned(),
            String::from_utf8(response.into_body().to_vec()).unwrap(),
        )
    }

    #[tokio::test]
    async fn an_export_sends_every_row_and_says_it_is_whole() {
        for (rows, want) in [
            (0, "{\"$end\":{\"rows\":0}}\n"),
            (5, "0\n1\n2\n3\n4\n{\"$end\":{\"rows\":5}}\n"),
        ] {
            let answer = export_response(PageRequest::first(2), None, list(rows, None).0).await;
            assert_eq!(
                text(answer).await,
                (200, EXPORT_CONTENT_TYPE.to_owned(), want.to_owned())
            );
        }
    }

    #[tokio::test]
    async fn a_page_that_fails_is_the_answer_first_and_the_last_line_later() {
        let refused = |at| Some((at, ApiError::forbidden("no")));
        let (status, _, body) =
            text(export_response(PageRequest::first(2), None, list(5, refused(0)).0).await).await;
        assert_eq!(status, 403);
        assert!(body.contains("\"detail\":\"no\""), "{body}");
        let failed = Some((4, ApiError::internal("the disk is full")));
        for (failure, code) in [(refused(4), "forbidden"), (failed, "internal_error")] {
            let (status, _, body) =
                text(export_response(PageRequest::first(2), Some("r1"), list(5, failure).0).await)
                    .await;
            let last: Value = serde_json::from_str(body.lines().last().unwrap()).unwrap();
            assert_eq!(status, 200);
            assert!(body.starts_with("0\n1\n2\n3\n{\"$error\""), "{body}");
            assert_eq!(last["$error"]["code"], code);
            assert_eq!(last["$error"]["requestId"], "r1");
            assert!(!body.contains("disk"), "{body}");
        }
    }

    #[tokio::test]
    async fn a_page_is_read_once_the_one_before_it_is_taken() {
        let (list, read) = list(100, None);
        let mut lines = export_response(PageRequest::first(2), None, list)
            .await
            .into_body();
        assert_eq!(read.load(Ordering::SeqCst), 1);
        for pages in 1..4 {
            let chunk = poll_fn(|cx| Pin::new(&mut lines).poll_next(cx)).await;
            assert!(chunk.is_some());
            assert_eq!(read.load(Ordering::SeqCst), pages);
        }
    }
}
