use std::future::Future;
use std::path::{Path, PathBuf};
use std::pin::Pin;
use std::sync::Arc;
use std::time::{Duration, Instant};

use serde::Deserialize;
use sha2::{Digest, Sha256};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::sync::Mutex;

use crate::error::{format_reqwest_error, Error};

const STREAM_CHUNK_BYTES: usize = 64 * 1024;
const HTTP_STORE_CONNECT_TIMEOUT: Duration = Duration::from_secs(30);
const HTTP_STORE_TCP_KEEPALIVE: Duration = Duration::from_secs(60);
const HTTP_STORE_READ_TIMEOUT: Duration = Duration::from_secs(120);
const HTTP_STORE_TIMEOUT: Duration = Duration::from_secs(1800);
const DEFAULT_STORE_RETRY_DELAYS_MS: [u64; 3] = [500, 1_500, 3_000];
const METADATA_TIMEOUT: Duration = Duration::from_secs(10);
const TOKEN_REFRESH_LEAD: Duration = Duration::from_secs(60);

/// Default GCE/GKE Metadata Server endpoint for Workload Identity / default
/// service-account OAuth2 access tokens.
pub const DEFAULT_GCS_METADATA_URL: &str =
    "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token";

/// Boxed async result used by [`OutputStore`] trait methods.
pub type StoreFuture<'a, T> = Pin<Box<dyn Future<Output = Result<T, Error>> + Send + 'a>>;

/// Streaming blob and cached-plan store for task runner outputs.
pub trait OutputStore: Send + Sync {
    /// Streams a local file into the store under content digest `digest`.
    fn put_blob_from_file<'a>(&'a self, digest: &'a str, src_path: &'a Path)
        -> StoreFuture<'a, ()>;

    /// Streams blob `digest` to `dst_path`, verifying its SHA-256 digest.
    /// Returns `Ok(true)` if found and written, or `Ok(false)` if absent.
    fn get_blob_to_file<'a>(&'a self, digest: &'a str, dst_path: &'a Path)
        -> StoreFuture<'a, bool>;

    /// Stores raw decoded plan JSON for commit `sha`.
    fn put_plan<'a>(&'a self, sha: &'a str, bytes: &'a [u8]) -> StoreFuture<'a, ()>;

    /// Loads cached raw plan JSON for commit `sha`, or `None` if absent.
    fn get_plan<'a>(&'a self, sha: &'a str) -> StoreFuture<'a, Option<Vec<u8>>>;
}

/// Computes the lowercase hex SHA-256 digest and byte length of `path` by
/// streaming it in fixed-size chunks without loading the entire file into RAM.
pub async fn sha256_file(path: &Path) -> Result<(String, u64), Error> {
    let mut file = tokio::fs::File::open(path).await?;
    let mut hasher = Sha256::new();
    let mut buf = vec![0u8; STREAM_CHUNK_BYTES];
    let mut total: u64 = 0;
    loop {
        let n = file.read(&mut buf).await?;
        if n == 0 {
            break;
        }
        hasher.update(&buf[..n]);
        total = total.saturating_add(u64::try_from(n).unwrap_or(u64::MAX));
    }
    Ok((hex_encode(&hasher.finalize()), total))
}

/// Formats raw digest bytes as lowercase hexadecimal.
pub fn hex_encode(bytes: &[u8]) -> String {
    let mut out = String::with_capacity(bytes.len() * 2);
    for b in bytes {
        out.push_str(&format!("{b:02x}"));
    }
    out
}

/// Opens an [`OutputStore`] from an optional URL (`file://...`, `http(s)://...`,
/// or `gs://bucket[/prefix]`), defaulting to [`LocalFileStore`] at `fallback_dir`.
pub fn open_output_store(
    store_url: Option<&str>,
    fallback_dir: &Path,
) -> Result<Arc<dyn OutputStore>, Error> {
    open_output_store_with_auth(store_url, fallback_dir, None, None)
}

/// Opens an [`OutputStore`] with optional static Bearer token authentication or
/// GCE/GKE Metadata Server OAuth2 token fetching (used automatically for
/// `gs://` URLs when `token` is absent).
pub fn open_output_store_with_auth(
    store_url: Option<&str>,
    fallback_dir: &Path,
    token: Option<&str>,
    gcs_metadata_url: Option<&str>,
) -> Result<Arc<dyn OutputStore>, Error> {
    let Some(raw) = store_url.map(str::trim).filter(|s| !s.is_empty()) else {
        return Ok(Arc::new(LocalFileStore::new(fallback_dir)));
    };
    let clean_token = token
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_string);
    if let Some(rest) = raw.strip_prefix("file://") {
        let path = PathBuf::from(rest);
        if path.as_os_str().is_empty() {
            return Err(Error::Config(format!(
                "invalid file:// output store URL {raw:?}: empty path"
            )));
        }
        return Ok(Arc::new(LocalFileStore::new(path)));
    }
    if raw.starts_with("http://") || raw.starts_with("https://") {
        return Ok(Arc::new(HttpObjectStore::with_token(raw, clean_token)?));
    }
    if let Some(rest) = raw.strip_prefix("gs://") {
        let trimmed = rest.trim_matches('/');
        if trimmed.is_empty() {
            return Err(Error::Config(format!(
                "invalid gs:// output store URL {raw:?}: missing bucket name"
            )));
        }
        let endpoint = format!("https://storage.googleapis.com/{trimmed}");
        if clean_token.is_some() {
            return Ok(Arc::new(HttpObjectStore::with_token(
                endpoint,
                clean_token,
            )?));
        }
        let metadata_url = gcs_metadata_url
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or(DEFAULT_GCS_METADATA_URL);
        return Ok(Arc::new(HttpObjectStore::with_gce_metadata(
            endpoint,
            metadata_url,
        )?));
    }
    Err(Error::Config(format!(
        "unsupported output store URL {raw:?}; expected file://, http://, https://, or gs://"
    )))
}

/// Local filesystem implementation of [`OutputStore`].
#[derive(Debug, Clone)]
pub struct LocalFileStore {
    root: PathBuf,
}

fn validate_blob_digest(digest: &str) -> Result<(), Error> {
    if digest.len() == 64
        && digest
            .bytes()
            .all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
    {
        Ok(())
    } else {
        Err(Error::Execution(format!(
            "invalid blob digest {digest:?}: expected 64 lowercase hex characters"
        )))
    }
}

fn validate_plan_sha(sha: &str) -> Result<(), Error> {
    if matches!(sha.len(), 40 | 64) && sha.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f')) {
        Ok(())
    } else {
        Err(Error::Execution(format!(
            "invalid commit sha {sha:?}: expected 40 or 64 lowercase hex characters"
        )))
    }
}

impl LocalFileStore {
    pub fn new(root: impl Into<PathBuf>) -> Self {
        Self { root: root.into() }
    }

    pub fn root(&self) -> &Path {
        &self.root
    }

    fn blob_path(&self, digest: &str) -> PathBuf {
        self.root.join("blobs").join(format!("{digest}.tar.gz"))
    }

    fn plan_path(&self, sha: &str) -> PathBuf {
        self.root.join("plans").join(format!("{sha}.json"))
    }
}

impl OutputStore for LocalFileStore {
    fn put_blob_from_file<'a>(
        &'a self,
        digest: &'a str,
        src_path: &'a Path,
    ) -> StoreFuture<'a, ()> {
        Box::pin(async move {
            validate_blob_digest(digest)?;
            let blobs_dir = self.root.join("blobs");
            tokio::fs::create_dir_all(&blobs_dir).await?;
            let dest = self.blob_path(digest);
            let tmp = blobs_dir.join(format!(".tmp-{digest}-{}", std::process::id()));
            let actual = stream_copy_and_hash(src_path, &tmp).await?;
            if actual != digest {
                let _ = tokio::fs::remove_file(&tmp).await;
                return Err(Error::Execution(format!(
                    "blob digest mismatch on store write: expected {digest}, got {actual}"
                )));
            }
            tokio::fs::rename(&tmp, &dest).await?;
            Ok(())
        })
    }

    fn get_blob_to_file<'a>(
        &'a self,
        digest: &'a str,
        dst_path: &'a Path,
    ) -> StoreFuture<'a, bool> {
        Box::pin(async move {
            validate_blob_digest(digest)?;
            let src = self.blob_path(digest);
            if !tokio::fs::try_exists(&src).await? {
                return Ok(false);
            }
            if let Some(parent) = dst_path.parent() {
                tokio::fs::create_dir_all(parent).await?;
            }
            let actual = stream_copy_and_hash(&src, dst_path).await?;
            if actual != digest {
                let _ = tokio::fs::remove_file(dst_path).await;
                return Err(Error::Execution(format!(
                    "blob digest mismatch on store read for {digest}: got {actual}"
                )));
            }
            Ok(true)
        })
    }

    fn put_plan<'a>(&'a self, sha: &'a str, bytes: &'a [u8]) -> StoreFuture<'a, ()> {
        Box::pin(async move {
            validate_plan_sha(sha)?;
            let plans_dir = self.root.join("plans");
            tokio::fs::create_dir_all(&plans_dir).await?;
            tokio::fs::write(self.plan_path(sha), bytes).await?;
            Ok(())
        })
    }

    fn get_plan<'a>(&'a self, sha: &'a str) -> StoreFuture<'a, Option<Vec<u8>>> {
        Box::pin(async move {
            validate_plan_sha(sha)?;
            let path = self.plan_path(sha);
            if !tokio::fs::try_exists(&path).await? {
                return Ok(None);
            }
            let bytes = tokio::fs::read(&path).await?;
            Ok(Some(bytes))
        })
    }
}

#[derive(Clone)]
struct CachedToken {
    access_token: String,
    refresh_at: Instant,
}

#[derive(Clone)]
enum AuthProvider {
    None,
    Static(String),
    GceMetadata {
        metadata_url: String,
        metadata_client: reqwest::Client,
        cache: Arc<Mutex<Option<CachedToken>>>,
    },
}

#[derive(Deserialize)]
struct MetadataTokenResponse {
    access_token: String,
    #[serde(default)]
    expires_in: u64,
}

/// HTTP/HTTPS object-store implementation of [`OutputStore`] that streams files
/// directly to and from remote object endpoints with incremental SHA-256 checks.
#[derive(Clone)]
pub struct HttpObjectStore {
    base_url: String,
    auth: AuthProvider,
    /// Streaming upload client: no `read_timeout` so long streaming `PUT`
    /// uploads do not abort while waiting for final response headers.
    http_upload: reqwest::Client,
    /// Streaming download client: arms an idle `read_timeout` to detect
    /// stalled downloads promptly.
    http_download: reqwest::Client,
    retry_delays: Vec<Duration>,
}

impl HttpObjectStore {
    pub fn new(base_url: impl Into<String>) -> Result<Self, Error> {
        Self::with_token(base_url, None)
    }

    pub fn with_token(base_url: impl Into<String>, token: Option<String>) -> Result<Self, Error> {
        let auth = match token.filter(|t| !t.trim().is_empty()) {
            Some(tok) => AuthProvider::Static(tok),
            None => AuthProvider::None,
        };
        Self::with_auth(base_url, auth)
    }

    /// Creates an object store that automatically fetches and caches OAuth2
    /// Bearer tokens from a GCE/GKE Metadata Server endpoint (sending
    /// `Metadata-Flavor: Google` and refreshing 60 seconds before expiry).
    pub fn with_gce_metadata(
        base_url: impl Into<String>,
        metadata_url: impl Into<String>,
    ) -> Result<Self, Error> {
        let metadata_client = reqwest::Client::builder()
            .timeout(METADATA_TIMEOUT)
            .build()
            .map_err(|err| Error::Execution(format!("building metadata HTTP client: {err}")))?;
        Self::with_auth(
            base_url,
            AuthProvider::GceMetadata {
                metadata_url: metadata_url.into(),
                metadata_client,
                cache: Arc::new(Mutex::new(None)),
            },
        )
    }

    fn with_auth(base_url: impl Into<String>, auth: AuthProvider) -> Result<Self, Error> {
        let base_url = base_url.into().trim_end_matches('/').to_string();
        let http_upload = reqwest::Client::builder()
            .connect_timeout(HTTP_STORE_CONNECT_TIMEOUT)
            .tcp_keepalive(Some(HTTP_STORE_TCP_KEEPALIVE))
            .timeout(HTTP_STORE_TIMEOUT)
            .build()
            .map_err(|err| {
                Error::Execution(format!("building HTTP object store upload client: {err}"))
            })?;
        let http_download = reqwest::Client::builder()
            .connect_timeout(HTTP_STORE_CONNECT_TIMEOUT)
            .tcp_keepalive(Some(HTTP_STORE_TCP_KEEPALIVE))
            .read_timeout(HTTP_STORE_READ_TIMEOUT)
            .timeout(HTTP_STORE_TIMEOUT)
            .build()
            .map_err(|err| {
                Error::Execution(format!("building HTTP object store download client: {err}"))
            })?;
        Ok(Self {
            base_url,
            auth,
            http_upload,
            http_download,
            retry_delays: DEFAULT_STORE_RETRY_DELAYS_MS
                .iter()
                .map(|&ms| Duration::from_millis(ms))
                .collect(),
        })
    }

    /// Overrides transient retry backoff delays for object store transfers (useful in tests).
    pub fn with_retry_delays(mut self, delays: Vec<Duration>) -> Self {
        self.retry_delays = delays;
        self
    }

    fn blob_url(&self, digest: &str) -> String {
        format!("{}/blobs/{digest}.tar.gz", self.base_url)
    }

    fn plan_url(&self, sha: &str) -> String {
        format!("{}/plans/{sha}.json", self.base_url)
    }

    async fn resolve_bearer_token(&self) -> Result<Option<String>, Error> {
        match &self.auth {
            AuthProvider::None => Ok(None),
            AuthProvider::Static(tok) => Ok(Some(tok.clone())),
            AuthProvider::GceMetadata {
                metadata_url,
                metadata_client,
                cache,
            } => {
                let mut guard = cache.lock().await;
                let now = Instant::now();
                if let Some(ref cached) = *guard {
                    if now < cached.refresh_at {
                        return Ok(Some(cached.access_token.clone()));
                    }
                }
                let resp = metadata_client
                    .get(metadata_url)
                    .header("Metadata-Flavor", "Google")
                    .send()
                    .await
                    .map_err(|err| {
                        Error::Execution(format!(
                            "fetching OAuth2 token from metadata server {metadata_url}: {err}"
                        ))
                    })?;
                if !resp.status().is_success() {
                    let status = resp.status().as_u16();
                    let body = resp.text().await.unwrap_or_default();
                    return Err(Error::Http {
                        status,
                        url: metadata_url.clone(),
                        message: body,
                    });
                }
                let raw = resp.text().await.map_err(|err| {
                    Error::Execution(format!("reading metadata server token response: {err}"))
                })?;
                let parsed: MetadataTokenResponse = serde_json::from_str(&raw).map_err(|err| {
                    Error::Execution(format!("decoding metadata server token JSON: {err}"))
                })?;
                if parsed.access_token.trim().is_empty() {
                    return Err(Error::Execution(
                        "metadata server returned empty access_token".into(),
                    ));
                }
                let expires_in = Duration::from_secs(parsed.expires_in);
                let ttl = if expires_in > TOKEN_REFRESH_LEAD {
                    expires_in - TOKEN_REFRESH_LEAD
                } else {
                    expires_in / 2
                };
                let token = parsed.access_token;
                *guard = Some(CachedToken {
                    access_token: token.clone(),
                    refresh_at: Instant::now() + ttl,
                });
                Ok(Some(token))
            }
        }
    }

    async fn apply_auth(
        &self,
        req: reqwest::RequestBuilder,
    ) -> Result<reqwest::RequestBuilder, Error> {
        if let Some(tok) = self.resolve_bearer_token().await? {
            Ok(req.bearer_auth(tok))
        } else {
            Ok(req)
        }
    }
    async fn put_blob_once(
        &self,
        url: &str,
        src_path: &Path,
        size: u64,
    ) -> Result<(), (Error, bool)> {
        let file = tokio::fs::File::open(src_path)
            .await
            .map_err(|err| (Error::Io(err), false))?;
        let req = self
            .apply_auth(self.http_upload.put(url))
            .await
            .map_err(|err| (err, false))?
            .header(reqwest::header::CONTENT_TYPE, "application/gzip")
            .header(reqwest::header::CONTENT_LENGTH, size)
            .body(reqwest::Body::from(file));
        let resp = req.send().await.map_err(|err| {
            (
                Error::Execution(format!(
                    "uploading blob to {url}: {}",
                    format_reqwest_error(&err)
                )),
                true,
            )
        })?;
        if !resp.status().is_success() {
            let status = resp.status().as_u16();
            let body = resp.text().await.unwrap_or_default();
            return Err((
                Error::Http {
                    status,
                    url: url.to_string(),
                    message: body,
                },
                is_transient_store_status(status),
            ));
        }
        Ok(())
    }

    async fn get_blob_once(
        &self,
        url: &str,
        digest: &str,
        dst_path: &Path,
    ) -> Result<bool, (Error, bool)> {
        let mut resp = self
            .apply_auth(self.http_download.get(url))
            .await
            .map_err(|err| (err, false))?
            .send()
            .await
            .map_err(|err| {
                (
                    Error::Execution(format!(
                        "downloading blob from {url}: {}",
                        format_reqwest_error(&err)
                    )),
                    true,
                )
            })?;
        if resp.status() == reqwest::StatusCode::NOT_FOUND {
            return Ok(false);
        }
        if !resp.status().is_success() {
            let status = resp.status().as_u16();
            let body = resp.text().await.unwrap_or_default();
            return Err((
                Error::Http {
                    status,
                    url: url.to_string(),
                    message: body,
                },
                is_transient_store_status(status),
            ));
        }
        if let Some(parent) = dst_path.parent() {
            tokio::fs::create_dir_all(parent)
                .await
                .map_err(|err| (Error::Io(err), false))?;
        }
        let mut out = tokio::fs::File::create(dst_path)
            .await
            .map_err(|err| (Error::Io(err), false))?;
        let mut hasher = Sha256::new();
        loop {
            match resp.chunk().await {
                Ok(Some(chunk)) => {
                    hasher.update(&chunk);
                    out.write_all(&chunk)
                        .await
                        .map_err(|err| (Error::Io(err), false))?;
                }
                Ok(None) => break,
                Err(err) => {
                    drop(out);
                    let _ = tokio::fs::remove_file(dst_path).await;
                    return Err((
                        Error::Execution(format!(
                            "reading blob stream from {url}: {}",
                            format_reqwest_error(&err)
                        )),
                        true,
                    ));
                }
            }
        }
        out.flush().await.map_err(|err| (Error::Io(err), false))?;
        let actual = hex_encode(&hasher.finalize());
        if actual != digest {
            let _ = tokio::fs::remove_file(dst_path).await;
            return Err((
                Error::Execution(format!(
                    "blob digest mismatch from {url}: expected {digest}, got {actual}"
                )),
                false,
            ));
        }
        Ok(true)
    }
}

fn is_transient_store_status(status: u16) -> bool {
    matches!(status, 408 | 429 | 500..=599)
}

impl OutputStore for HttpObjectStore {
    fn put_blob_from_file<'a>(
        &'a self,
        digest: &'a str,
        src_path: &'a Path,
    ) -> StoreFuture<'a, ()> {
        Box::pin(async move {
            validate_blob_digest(digest)?;
            let (actual, size) = sha256_file(src_path).await?;
            if actual != digest {
                return Err(Error::Execution(format!(
                    "blob digest mismatch before HTTP upload: expected {digest}, got {actual}"
                )));
            }
            let url = self.blob_url(digest);
            let mut attempt = 0usize;
            loop {
                match self.put_blob_once(&url, src_path, size).await {
                    Ok(()) => return Ok(()),
                    Err((err, true)) if attempt < self.retry_delays.len() => {
                        eprintln!(
                            "warning: transient output store upload failure (attempt {}/{}): {err}; retrying",
                            attempt + 1,
                            self.retry_delays.len() + 1
                        );
                        tokio::time::sleep(self.retry_delays[attempt]).await;
                        attempt += 1;
                    }
                    Err((err, _)) => return Err(err),
                }
            }
        })
    }

    fn get_blob_to_file<'a>(
        &'a self,
        digest: &'a str,
        dst_path: &'a Path,
    ) -> StoreFuture<'a, bool> {
        Box::pin(async move {
            validate_blob_digest(digest)?;
            let url = self.blob_url(digest);
            let mut attempt = 0usize;
            loop {
                match self.get_blob_once(&url, digest, dst_path).await {
                    Ok(found) => return Ok(found),
                    Err((err, true)) if attempt < self.retry_delays.len() => {
                        eprintln!(
                            "warning: transient output store download failure (attempt {}/{}): {err}; retrying",
                            attempt + 1,
                            self.retry_delays.len() + 1
                        );
                        tokio::time::sleep(self.retry_delays[attempt]).await;
                        attempt += 1;
                    }
                    Err((err, _)) => return Err(err),
                }
            }
        })
    }

    fn put_plan<'a>(&'a self, sha: &'a str, bytes: &'a [u8]) -> StoreFuture<'a, ()> {
        Box::pin(async move {
            validate_plan_sha(sha)?;
            let url = self.plan_url(sha);
            let resp = self
                .apply_auth(self.http_upload.put(&url))
                .await?
                .header(reqwest::header::CONTENT_TYPE, "application/json")
                .body(bytes.to_vec())
                .send()
                .await
                .map_err(|err| {
                    Error::Execution(format!(
                        "uploading plan to {url}: {}",
                        format_reqwest_error(&err)
                    ))
                })?;
            if !resp.status().is_success() {
                let status = resp.status().as_u16();
                let body = resp.text().await.unwrap_or_default();
                return Err(Error::Http {
                    status,
                    url,
                    message: body,
                });
            }
            Ok(())
        })
    }

    fn get_plan<'a>(&'a self, sha: &'a str) -> StoreFuture<'a, Option<Vec<u8>>> {
        Box::pin(async move {
            validate_plan_sha(sha)?;
            let url = self.plan_url(sha);
            let resp = self
                .apply_auth(self.http_download.get(&url))
                .await?
                .send()
                .await
                .map_err(|err| {
                    Error::Execution(format!(
                        "downloading plan from {url}: {}",
                        format_reqwest_error(&err)
                    ))
                })?;
            if resp.status() == reqwest::StatusCode::NOT_FOUND {
                return Ok(None);
            }
            if !resp.status().is_success() {
                let status = resp.status().as_u16();
                let body = resp.text().await.unwrap_or_default();
                return Err(Error::Http {
                    status,
                    url,
                    message: body,
                });
            }
            let bytes = resp
                .bytes()
                .await
                .map_err(|err| Error::Execution(format!("reading plan from {url}: {err}")))?;
            Ok(Some(bytes.to_vec()))
        })
    }
}

async fn stream_copy_and_hash(src: &Path, dst: &Path) -> Result<String, Error> {
    let mut reader = tokio::fs::File::open(src).await?;
    let mut writer = tokio::fs::File::create(dst).await?;
    let mut hasher = Sha256::new();
    let mut buf = vec![0u8; STREAM_CHUNK_BYTES];
    loop {
        let n = reader.read(&mut buf).await?;
        if n == 0 {
            break;
        }
        hasher.update(&buf[..n]);
        writer.write_all(&buf[..n]).await?;
    }
    writer.flush().await?;
    Ok(hex_encode(&hasher.finalize()))
}
