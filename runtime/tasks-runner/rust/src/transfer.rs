//! Streaming data plane shared by sandbox transfers and the object store.
//! Only idempotent file PUTs and GETs use these retries. The caller builds
//! a fresh authenticated request on each attempt.

use std::future::Future;
use std::path::Path;
use std::time::Duration;

use reqwest::{Client, RequestBuilder, Response};
use sha2::{Digest, Sha256};
use superschematic_tasks_sandbox_api_sdk::client::MAX_RATE_LIMIT_WAIT;
use tokio::io::AsyncWriteExt;

use crate::error::{format_reqwest_error, Error};
use crate::store::hex_encode;

pub(crate) const READ_TIMEOUT: Duration = Duration::from_secs(120);
pub(crate) const RETRY_MS: [u64; 3] = [500, 1_500, 3_000];

#[derive(Clone, Copy)]
pub(crate) enum Transfer {
    Pod,
    Blob,
}

pub(crate) type Attempt<T> = Result<T, (Error, Option<Duration>)>;

impl Transfer {
    fn error(self, message: String) -> Error {
        match self {
            Self::Pod => Error::Pods(message),
            Self::Blob => Error::Execution(message),
        }
    }

    pub(crate) fn client(self, read_timeout: Option<Duration>) -> Result<Client, Error> {
        let mut builder = Client::builder()
            .connect_timeout(Duration::from_secs(30))
            .tcp_keepalive(Some(Duration::from_secs(60)))
            .timeout(Duration::from_secs(1800));
        // An upload can legitimately take longer than the download idle
        // timeout before the first byte of the response arrives.
        if let Some(timeout) = read_timeout {
            builder = builder.read_timeout(timeout);
        }
        builder
            .build()
            .map_err(|e| self.error(format!("building transfer HTTP client: {e}")))
    }

    async fn send(self, req: RequestBuilder, url: &str, operation: &str) -> Attempt<Response> {
        let response = req.send().await.map_err(|err| {
            (
                self.error(format!("{operation} {url}: {}", format_reqwest_error(&err))),
                Some(Duration::ZERO),
            )
        })?;
        let status = response.status().as_u16();
        if response.status().is_success() {
            return Ok(response);
        }
        let wait = matches!(status, 408 | 429 | 500..=599)
            .then(|| retry_after(response.headers()).unwrap_or_default());
        let message = response.text().await.unwrap_or_default();
        Err((
            Error::Http {
                status,
                url: url.to_owned(),
                message,
            },
            wait,
        ))
    }

    pub(crate) async fn put(
        self,
        req: RequestBuilder,
        url: &str,
        src: &Path,
        size: u64,
    ) -> Attempt<()> {
        let file = tokio::fs::File::open(src).await.map_err(io_error)?;
        let (content, operation) = match self {
            Self::Pod => ("application/octet-stream", "uploading transfer content to"),
            Self::Blob => ("application/gzip", "uploading blob to"),
        };
        let req = req
            .header(reqwest::header::CONTENT_TYPE, content)
            .header(reqwest::header::CONTENT_LENGTH, size)
            .body(reqwest::Body::from(file));
        self.send(req, url, operation).await?;
        Ok(())
    }

    pub(crate) async fn get(
        self,
        req: RequestBuilder,
        url: &str,
        dest: &Path,
    ) -> Attempt<(String, u64)> {
        let operation = match self {
            Self::Pod => "downloading transfer content from",
            Self::Blob => "downloading blob from",
        };
        let mut response = self.send(req, url, operation).await?;
        if let Some(parent) = dest.parent() {
            tokio::fs::create_dir_all(parent).await.map_err(io_error)?;
        }
        let out = tokio::fs::File::create(dest).await.map_err(io_error)?;
        let result = self.save(&mut response, out, url).await;
        if result.is_err() {
            let _ = tokio::fs::remove_file(dest).await;
        }
        result
    }

    async fn save(
        self,
        response: &mut Response,
        mut out: tokio::fs::File,
        url: &str,
    ) -> Attempt<(String, u64)> {
        let mut hasher = Sha256::new();
        let mut total = 0_u64;
        while let Some(chunk) = response.chunk().await.map_err(|err| {
            let detail = format_reqwest_error(&err);
            let message = match self {
                Self::Pod => format!("reading transfer download stream: {detail}"),
                Self::Blob => format!("reading blob stream from {url}: {detail}"),
            };
            (self.error(message), Some(Duration::ZERO))
        })? {
            hasher.update(&chunk);
            out.write_all(&chunk).await.map_err(io_error)?;
            total = total.saturating_add(u64::try_from(chunk.len()).unwrap_or(u64::MAX));
        }
        out.flush().await.map_err(io_error)?;
        Ok((hex_encode(&hasher.finalize()), total))
    }
}

fn io_error(err: std::io::Error) -> (Error, Option<Duration>) {
    (Error::Io(err), None)
}

pub(crate) async fn retry<T, Fut: Future<Output = Attempt<T>>>(
    operation: &str,
    delays: &[Duration],
    mut op: impl FnMut() -> Fut,
) -> Result<T, Error> {
    for (attempt, delay) in delays.iter().enumerate() {
        match op().await {
            Ok(value) => return Ok(value),
            Err((err, None)) => return Err(err),
            Err((err, Some(wait))) => {
                eprintln!(
                    "warning: transient {operation} failure (attempt {}/{}): {err}; retrying",
                    attempt + 1,
                    delays.len() + 1
                );
                tokio::time::sleep((*delay).max(wait)).await;
            }
        }
    }
    op().await.map_err(|(err, _)| err)
}

// Match the SDK's wait limit for both forms of Retry-After.
pub(crate) fn retry_after(headers: &reqwest::header::HeaderMap) -> Option<Duration> {
    let value = headers
        .get(reqwest::header::RETRY_AFTER)?
        .to_str()
        .ok()?
        .trim();
    let wait = match value.parse::<u64>() {
        Ok(seconds) => Duration::from_secs(seconds),
        Err(_) => httpdate::parse_http_date(value)
            .ok()?
            .duration_since(std::time::SystemTime::now())
            .ok()?,
    };
    (!wait.is_zero()).then_some(wait.min(MAX_RATE_LIMIT_WAIT))
}
