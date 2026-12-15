//! Share a verified archive only while sandbox checks are staging it.

use std::collections::HashMap;
use std::path::Path;
use std::sync::{Arc, Mutex, Weak};

use tempfile::TempPath;
use tokio::sync::OnceCell;

use crate::store::OutputStore;
use crate::Error;

/// One claim pool uses a single store and trust class. Keep repositories
/// separate even when they have identical content.
#[derive(Default)]
pub(crate) struct ArchiveDownloads {
    active: Mutex<HashMap<(String, String), Weak<Download>>>,
}

impl ArchiveDownloads {
    pub(crate) fn acquire(&self, repository: &str, digest: &str) -> Arc<Download> {
        let mut active = self.active.lock().expect("archive downloads lock poisoned");
        let key = (repository.to_owned(), digest.to_owned());
        if let Some(current) = active.get(&key).and_then(Weak::upgrade) {
            return current;
        }
        // Weak entries never pin files. Prune at admission so the table
        // scales with concurrent staging, independent of runner uptime.
        active.retain(|_, entry| entry.strong_count() > 0);
        let download = Arc::new(Download {
            digest: digest.to_owned(),
            result: OnceCell::new(),
        });
        active.insert(key, Arc::downgrade(&download));
        download
    }
}

pub(crate) struct Download {
    digest: String,
    result: OnceCell<Result<Option<Archive>, Error>>,
}

pub(crate) struct Archive {
    pub(crate) path: TempPath,
    pub(crate) bytes: u64,
}

impl Download {
    /// The borrowed result keeps the file alive through the last upload.
    /// Share failures with current waiters too. If the initializer is
    /// cancelled, OnceCell lets another waiter start with a fresh file.
    pub(crate) async fn fetch(
        &self,
        store: &dyn OutputStore,
        tmp: &Path,
    ) -> Result<Option<&Archive>, Error> {
        self.result
            .get_or_init(|| async {
                let path = tempfile::Builder::new()
                    .prefix("restore-")
                    .tempfile_in(tmp)?
                    .into_temp_path();
                // The store verifies the digest before making bytes available.
                if !store.get_blob_to_file(&self.digest, &path).await? {
                    return Ok(None);
                }
                let bytes = tokio::fs::metadata(&path).await?.len();
                Ok(Some(Archive { path, bytes }))
            })
            .await
            .as_ref()
            .map(Option::as_ref)
            .map_err(|err| Error::Execution(format!("restoring blob {}: {err}", self.digest)))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{sha256_file, HttpObjectStore, LocalFileStore};
    use std::fs;
    use tokio::net::TcpListener;

    #[tokio::test]
    async fn concurrent_readers_pin_one_verified_file_per_repository() {
        let work = tempfile::tempdir().unwrap();
        let tmp = tempfile::tempdir().unwrap();
        let input = work.path().join("input");
        fs::write(&input, "shared bytes").unwrap();
        let (digest, length) = sha256_file(&input).await.unwrap();
        let store = LocalFileStore::new(work.path());
        store.put_blob_from_file(&digest, &input).await.unwrap();
        let pool = ArchiveDownloads::default();
        let first = pool.acquire("acme/one", &digest);
        let second = pool.acquire("acme/one", &digest);
        let other = pool.acquire("acme/two", &digest);
        let (a, b, c) = tokio::join!(
            first.fetch(&store, tmp.path()),
            second.fetch(&store, tmp.path()),
            other.fetch(&store, tmp.path()),
        );
        let path = a.unwrap().unwrap().path.to_path_buf();
        let pinned = b.unwrap().unwrap();
        assert_eq!(pinned.path.as_os_str(), path.as_os_str());
        assert_ne!(c.unwrap().unwrap().path.as_os_str(), path.as_os_str());
        drop(first);
        assert_eq!(pinned.bytes, length);
        assert_eq!(fs::read(&pinned.path).unwrap(), b"shared bytes");
        drop(second);
        assert!(!path.exists());
        drop(other);
        assert_eq!(fs::read_dir(tmp.path()).unwrap().count(), 0);
    }

    #[tokio::test]
    async fn missing_or_corrupt_bytes_cannot_be_shared_as_success_or_poison_later_reads() {
        let work = tempfile::tempdir().unwrap();
        let tmp = tempfile::tempdir().unwrap();
        let input = work.path().join("input");
        fs::write(&input, "good").unwrap();
        let (digest, _) = sha256_file(&input).await.unwrap();
        let pool = ArchiveDownloads::default();
        let store = LocalFileStore::new(work.path());
        let get = || pool.acquire("acme/repo", &digest);
        assert!(get().fetch(&store, tmp.path()).await.unwrap().is_none());
        store.put_blob_from_file(&digest, &input).await.unwrap();
        fs::write(work.path().join(format!("blobs/{digest}.tar.gz")), "bad").unwrap();
        let a = get();
        let b = get();
        assert!(a.fetch(&store, tmp.path()).await.is_err());
        store.put_blob_from_file(&digest, &input).await.unwrap();
        // A waiter sees the same error even after the source recovers.
        assert!(b.fetch(&store, tmp.path()).await.is_err());
        drop((a, b));
        assert_eq!(fs::read_dir(tmp.path()).unwrap().count(), 0);
        let fresh = get();
        let blob = fresh.fetch(&store, tmp.path()).await.unwrap().unwrap();
        assert_eq!(fs::read(&blob.path).unwrap(), b"good");
    }

    #[tokio::test]
    async fn cancelling_a_download_releases_its_file_and_allows_a_waiter_to_take_over() {
        let tmp = tempfile::tempdir().unwrap();
        let work = tempfile::tempdir().unwrap();
        let input = work.path().join("input");
        fs::write(&input, "payload").unwrap();
        let (digest, _) = sha256_file(&input).await.unwrap();
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let store =
            HttpObjectStore::new(format!("http://{}", listener.local_addr().unwrap())).unwrap();
        let pool = ArchiveDownloads::default();
        let first = pool.acquire("acme/repo", &digest);
        let waiter = pool.acquire("acme/repo", &digest);
        let stalled = tokio::spawn({
            let tmp = tmp.path().to_owned();
            let store = store.clone();
            async move {
                first.fetch(&store, &tmp).await.unwrap();
            }
        });
        let (_connection, _) = listener.accept().await.unwrap();
        assert_eq!(fs::read_dir(tmp.path()).unwrap().count(), 1);
        stalled.abort();
        assert!(stalled.await.unwrap_err().is_cancelled());
        assert_eq!(fs::read_dir(tmp.path()).unwrap().count(), 0);
        let app = axum::Router::new().fallback(|| async { "payload" });
        let server = tokio::spawn(async move { axum::serve(listener, app).await.unwrap() });
        let blob = waiter.fetch(&store, tmp.path()).await.unwrap().unwrap();
        assert_eq!(fs::read(&blob.path).unwrap(), b"payload");
        server.abort();
    }
}
