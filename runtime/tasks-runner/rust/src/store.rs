use std::future::Future;
use std::path::{Path, PathBuf};
use std::pin::Pin;
use std::sync::Arc;
use std::time::Duration;

use sha2::{Digest, Sha256};
use tokio::io::{AsyncReadExt, AsyncWriteExt};

use crate::error::Error;

const STREAM_CHUNK_BYTES: usize = 64 * 1024;
const HTTP_STORE_TIMEOUT: Duration = Duration::from_secs(300);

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
    let Some(raw) = store_url.map(str::trim).filter(|s| !s.is_empty()) else {
        return Ok(Arc::new(LocalFileStore::new(fallback_dir)));
    };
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
        return Ok(Arc::new(HttpObjectStore::new(raw)?));
    }
    if let Some(rest) = raw.strip_prefix("gs://") {
        let trimmed = rest.trim_matches('/');
        if trimmed.is_empty() {
            return Err(Error::Config(format!(
                "invalid gs:// output store URL {raw:?}: missing bucket name"
            )));
        }
        let endpoint = format!("https://storage.googleapis.com/{trimmed}");
        return Ok(Arc::new(HttpObjectStore::new(endpoint)?));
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
            let plans_dir = self.root.join("plans");
            tokio::fs::create_dir_all(&plans_dir).await?;
            tokio::fs::write(self.plan_path(sha), bytes).await?;
            Ok(())
        })
    }

    fn get_plan<'a>(&'a self, sha: &'a str) -> StoreFuture<'a, Option<Vec<u8>>> {
        Box::pin(async move {
            let path = self.plan_path(sha);
            if !tokio::fs::try_exists(&path).await? {
                return Ok(None);
            }
            let bytes = tokio::fs::read(&path).await?;
            Ok(Some(bytes))
        })
    }
}

/// HTTP/HTTPS object-store implementation of [`OutputStore`] that streams files
/// directly to and from remote object endpoints with incremental SHA-256 checks.
#[derive(Clone)]
pub struct HttpObjectStore {
    base_url: String,
    token: Option<String>,
    client: reqwest::Client,
}

impl HttpObjectStore {
    pub fn new(base_url: impl Into<String>) -> Result<Self, Error> {
        Self::with_token(base_url, None)
    }

    pub fn with_token(base_url: impl Into<String>, token: Option<String>) -> Result<Self, Error> {
        let base_url = base_url.into().trim_end_matches('/').to_string();
        let client = reqwest::Client::builder()
            .timeout(HTTP_STORE_TIMEOUT)
            .build()
            .map_err(|err| Error::Execution(format!("building HTTP object store client: {err}")))?;
        Ok(Self {
            base_url,
            token: token.filter(|t| !t.trim().is_empty()),
            client,
        })
    }

    fn blob_url(&self, digest: &str) -> String {
        format!("{}/blobs/{digest}.tar.gz", self.base_url)
    }

    fn plan_url(&self, sha: &str) -> String {
        format!("{}/plans/{sha}.json", self.base_url)
    }

    fn apply_auth(&self, req: reqwest::RequestBuilder) -> reqwest::RequestBuilder {
        if let Some(ref tok) = self.token {
            req.bearer_auth(tok)
        } else {
            req
        }
    }
}

impl OutputStore for HttpObjectStore {
    fn put_blob_from_file<'a>(
        &'a self,
        digest: &'a str,
        src_path: &'a Path,
    ) -> StoreFuture<'a, ()> {
        Box::pin(async move {
            let (actual, size) = sha256_file(src_path).await?;
            if actual != digest {
                return Err(Error::Execution(format!(
                    "blob digest mismatch before HTTP upload: expected {digest}, got {actual}"
                )));
            }
            let file = tokio::fs::File::open(src_path).await?;
            let url = self.blob_url(digest);
            let req = self
                .apply_auth(self.client.put(&url))
                .header(reqwest::header::CONTENT_TYPE, "application/gzip")
                .header(reqwest::header::CONTENT_LENGTH, size)
                .body(reqwest::Body::from(file));
            let resp = req
                .send()
                .await
                .map_err(|err| Error::Execution(format!("uploading blob to {url}: {err}")))?;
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

    fn get_blob_to_file<'a>(
        &'a self,
        digest: &'a str,
        dst_path: &'a Path,
    ) -> StoreFuture<'a, bool> {
        Box::pin(async move {
            let url = self.blob_url(digest);
            let mut resp = self
                .apply_auth(self.client.get(&url))
                .send()
                .await
                .map_err(|err| Error::Execution(format!("downloading blob from {url}: {err}")))?;
            if resp.status() == reqwest::StatusCode::NOT_FOUND {
                return Ok(false);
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
            if let Some(parent) = dst_path.parent() {
                tokio::fs::create_dir_all(parent).await?;
            }
            let mut out = tokio::fs::File::create(dst_path).await?;
            let mut hasher = Sha256::new();
            while let Some(chunk) = resp
                .chunk()
                .await
                .map_err(|err| Error::Execution(format!("reading blob stream from {url}: {err}")))?
            {
                hasher.update(&chunk);
                out.write_all(&chunk).await?;
            }
            out.flush().await?;
            let actual = hex_encode(&hasher.finalize());
            if actual != digest {
                let _ = tokio::fs::remove_file(dst_path).await;
                return Err(Error::Execution(format!(
                    "blob digest mismatch from {url}: expected {digest}, got {actual}"
                )));
            }
            Ok(true)
        })
    }

    fn put_plan<'a>(&'a self, sha: &'a str, bytes: &'a [u8]) -> StoreFuture<'a, ()> {
        Box::pin(async move {
            let url = self.plan_url(sha);
            let resp = self
                .apply_auth(self.client.put(&url))
                .header(reqwest::header::CONTENT_TYPE, "application/json")
                .body(bytes.to_vec())
                .send()
                .await
                .map_err(|err| Error::Execution(format!("uploading plan to {url}: {err}")))?;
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
            let url = self.plan_url(sha);
            let resp = self
                .apply_auth(self.client.get(&url))
                .send()
                .await
                .map_err(|err| Error::Execution(format!("downloading plan from {url}: {err}")))?;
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
