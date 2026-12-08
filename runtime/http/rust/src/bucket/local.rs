//! The `bucket-local` feature: a [`Bucket`] on a directory of the host
//! (#1088), which [`super::open`] opens for a connection whose provider is
//! `local`, for a server, job or worker on one host that keeps its objects
//! without an emulator.
//!
//! An object is the file at its name under the root, `products/a.png` at
//! `<root>/products/a.png`, and its content type, when a put gives one, a
//! file of the same name under `<root>/.superschematic/types/`; a put
//! writes the bytes to a file under `<root>/.superschematic/tmp/` first,
//! then moves it into place, so a reader sees an object whole or not at
//! all. A put with `if_absent` links the written file at the name, which
//! the file system does only when no file has it (D142). A name is the
//! path of a file: it has no empty, `.` or `..` segment, no leading or
//! trailing slash and no backslash, it does not begin with
//! `.superschematic/`, and no object's name is a directory of another's.
//! A list walks the directory and sorts the names.
//!
//! A bucket on a directory signs no URL: no HTTP endpoint serves it, so
//! [`Bucket::signed_url`] fails, naming why.

use std::io;
use std::path::{Path, PathBuf};
use std::pin::Pin;
use std::task::{Context, Poll};

use async_trait::async_trait;
use bytes::Bytes;
use futures_core::Stream;
use tokio::io::AsyncWriteExt;

use super::{
    check_name, Body, Bucket, BucketError, ListOptions, Object, Page, PutOptions, PutResult,
    Reader, SignedUrlOptions,
};

/// The directory under the root the bucket keeps its own files in.
const RESERVED: &str = ".superschematic";

/// A bucket on a directory of the host.
#[derive(Clone, Debug)]
pub struct LocalBucket {
    name: String,
    root: PathBuf,
}

impl LocalBucket {
    /// The bucket named `name` whose objects are under `root`, an absolute
    /// path. Opening touches nothing; the first put makes the directories
    /// it needs.
    ///
    /// # Errors
    ///
    /// [`BucketError::Invalid`] for a root that is no absolute path.
    pub fn new(name: impl Into<String>, root: impl Into<PathBuf>) -> Result<Self, BucketError> {
        let root = root.into();
        if !root.is_absolute() {
            return Err(BucketError::Invalid(format!(
                "a bucket's directory is {}; want an absolute path",
                root.display()
            )));
        }
        Ok(Self {
            name: name.into(),
            root,
        })
    }

    /// The directory that holds the objects.
    pub fn root(&self) -> &Path {
        &self.root
    }

    fn path(&self, name: &str) -> Result<PathBuf, BucketError> {
        check_name(name)?;
        let reserved = name == RESERVED || name.starts_with(&format!("{RESERVED}/"));
        let invalid = name.starts_with('/')
            || name.ends_with('/')
            || name.contains('\\')
            || name
                .split('/')
                .any(|segment| matches!(segment, "" | "." | ".."));
        if invalid || reserved {
            return Err(BucketError::Invalid(format!(
                "object name {name:?} is no file's path under a bucket's directory: want \
                 slash-separated segments with no empty, . or .. segment and no backslash, \
                 outside {RESERVED}/"
            )));
        }
        Ok(self.root.join(name))
    }

    fn type_path(&self, name: &str) -> PathBuf {
        self.root.join(RESERVED).join("types").join(name)
    }

    fn failure(&self, operation: &str, err: impl std::fmt::Display) -> BucketError {
        BucketError::failed(&self.name, operation, err)
    }

    fn not_found(&self, name: &str) -> BucketError {
        BucketError::NotFound {
            bucket: self.name.clone(),
            object: name.to_string(),
        }
    }

    /// What the bucket holds of `name` at `path`, `None` when no file is
    /// there.
    async fn object(&self, name: &str, path: &Path) -> io::Result<Option<Object>> {
        let metadata = match tokio::fs::metadata(path).await {
            Ok(metadata) if metadata.is_file() => metadata,
            Ok(_) => return Ok(None),
            Err(err) if is_absent(&err) => return Ok(None),
            Err(err) => return Err(err),
        };
        let content_type = match tokio::fs::read_to_string(self.type_path(name)).await {
            Ok(content_type) => Some(content_type),
            Err(err) if is_absent(&err) => None,
            Err(err) => return Err(err),
        };
        Ok(Some(Object {
            name: name.to_string(),
            size: metadata.len(),
            content_type,
            updated: metadata.modified().ok(),
        }))
    }

    /// Writes `body` to a new file under the bucket's own directory and
    /// returns its path and length.
    async fn write_temporary(&self, body: Body) -> Result<(PathBuf, u64), String> {
        let dir = self.root.join(RESERVED).join("tmp");
        tokio::fs::create_dir_all(&dir)
            .await
            .map_err(|err| format!("make {}: {err}", dir.display()))?;
        let path = dir.join(uuid::Uuid::new_v4().simple().to_string());
        let written = async {
            let mut file = tokio::fs::OpenOptions::new()
                .write(true)
                .create_new(true)
                .open(&path)
                .await
                .map_err(|err| err.to_string())?;
            let mut size = 0u64;
            let mut stream = std::pin::pin!(body.into_stream());
            while let Some(chunk) = std::future::poll_fn(|cx| stream.as_mut().poll_next(cx)).await {
                let chunk = chunk.map_err(|err| format!("read the body: {err}"))?;
                file.write_all(&chunk)
                    .await
                    .map_err(|err| err.to_string())?;
                size += chunk.len() as u64;
            }
            file.sync_all().await.map_err(|err| err.to_string())?;
            Ok::<u64, String>(size)
        }
        .await;
        match written {
            Ok(size) => Ok((path, size)),
            Err(err) => {
                let _ = tokio::fs::remove_file(&path).await;
                Err(err)
            }
        }
    }

    /// Records `content_type` as `name`'s, or removes the one recorded.
    async fn write_type(&self, name: &str, content_type: Option<&str>) -> io::Result<()> {
        let path = self.type_path(name);
        match content_type {
            Some(content_type) => {
                if let Some(parent) = path.parent() {
                    tokio::fs::create_dir_all(parent).await?;
                }
                let tmp = self
                    .root
                    .join(RESERVED)
                    .join("tmp")
                    .join(uuid::Uuid::new_v4().simple().to_string());
                tokio::fs::write(&tmp, content_type).await?;
                tokio::fs::rename(&tmp, &path).await
            }
            None => match tokio::fs::remove_file(&path).await {
                Err(err) if !is_absent(&err) => Err(err),
                _ => Ok(()),
            },
        }
    }

    /// Removes the directories `path` leaves empty, up to `top`.
    async fn prune(path: &Path, top: &Path) {
        let mut dir = path.parent();
        while let Some(d) = dir {
            if d == top || !d.starts_with(top) || tokio::fs::remove_dir(d).await.is_err() {
                break;
            }
            dir = d.parent();
        }
    }
}

/// Whether `err` says the file is not there: not found, or a file where a
/// directory of the path should be.
fn is_absent(err: &io::Error) -> bool {
    matches!(
        err.kind(),
        io::ErrorKind::NotFound | io::ErrorKind::NotADirectory
    )
}

/// The names of the files under `dir`, whose names begin with `base`,
/// which begin with `prefix`, appended to `names`.
fn walk(dir: &Path, base: &str, prefix: &str, names: &mut Vec<String>) -> io::Result<()> {
    let entries = match std::fs::read_dir(dir) {
        Ok(entries) => entries,
        Err(err) if is_absent(&err) => return Ok(()),
        Err(err) => return Err(err),
    };
    for entry in entries {
        let entry = entry?;
        let Ok(file_name) = entry.file_name().into_string() else {
            continue;
        };
        let name = format!("{base}{file_name}");
        if base.is_empty() && file_name == RESERVED {
            continue;
        }
        let kind = entry.file_type()?;
        if kind.is_dir() {
            let below = format!("{name}/");
            // Only a directory whose names could begin with the prefix.
            if below.starts_with(prefix) || prefix.starts_with(&below) {
                walk(&entry.path(), &below, prefix, names)?;
            }
        } else if kind.is_file() && name.starts_with(prefix) {
            names.push(name);
        }
    }
    Ok(())
}

/// The chunks of a file.
struct FileChunks {
    inner: tokio_util::io::ReaderStream<tokio::fs::File>,
    bucket: String,
    name: String,
}

impl Stream for FileChunks {
    type Item = Result<Bytes, BucketError>;

    fn poll_next(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Option<Self::Item>> {
        let this = self.get_mut();
        Pin::new(&mut this.inner).poll_next(cx).map(|item| {
            item.map(|chunk| {
                chunk.map_err(|err| {
                    BucketError::failed(&this.bucket, &format!("get {}", this.name), err)
                })
            })
        })
    }
}

#[async_trait]
impl Bucket for LocalBucket {
    fn name(&self) -> &str {
        &self.name
    }

    async fn put(
        &self,
        name: &str,
        body: Body,
        options: PutOptions,
    ) -> Result<PutResult, BucketError> {
        let path = self.path(name)?;
        let operation = format!("put {name}");
        if let Some(content_type) = &options.content_type {
            if content_type.chars().any(char::is_control) {
                return Err(BucketError::Invalid(format!(
                    "content type {content_type:?} holds a control character"
                )));
            }
        }
        let (tmp, size) = self
            .write_temporary(body)
            .await
            .map_err(|err| self.failure(&operation, err))?;
        let placed = async {
            if let Some(parent) = path.parent() {
                tokio::fs::create_dir_all(parent).await?;
            }
            if options.if_absent {
                // A link fails when a file has the name: the check and the
                // write are one step (D142).
                let linked = tokio::fs::hard_link(&tmp, &path).await;
                let _ = tokio::fs::remove_file(&tmp).await;
                match linked {
                    Ok(()) => Ok(true),
                    Err(err) if err.kind() == io::ErrorKind::AlreadyExists => Ok(false),
                    Err(err) => Err(err),
                }
            } else {
                if let Err(err) = tokio::fs::rename(&tmp, &path).await {
                    let _ = tokio::fs::remove_file(&tmp).await;
                    return Err(err);
                }
                Ok(true)
            }
        }
        .await
        .map_err(|err| self.failure(&operation, err))?;
        if !placed {
            // Another put wrote the name first: answer what is there.
            return match self
                .object(name, &path)
                .await
                .map_err(|err| self.failure(&operation, err))?
            {
                Some(object) => Ok(PutResult {
                    object,
                    created: false,
                }),
                None => Err(self.failure(
                    &operation,
                    "the object was there when the put looked and gone when it read it; put it again",
                )),
            };
        }
        self.write_type(name, options.content_type.as_deref())
            .await
            .map_err(|err| self.failure(&operation, err))?;
        let updated = tokio::fs::metadata(&path)
            .await
            .ok()
            .and_then(|metadata| metadata.modified().ok());
        Ok(PutResult {
            object: Object {
                name: name.to_string(),
                size,
                content_type: options.content_type,
                updated,
            },
            created: true,
        })
    }

    async fn head(&self, name: &str) -> Result<Option<Object>, BucketError> {
        let path = self.path(name)?;
        self.object(name, &path)
            .await
            .map_err(|err| self.failure(&format!("head {name}"), err))
    }

    async fn get(&self, name: &str) -> Result<Reader, BucketError> {
        let path = self.path(name)?;
        let operation = format!("get {name}");
        let file = match tokio::fs::File::open(&path).await {
            Ok(file) => file,
            Err(err) if is_absent(&err) => return Err(self.not_found(name)),
            Err(err) => return Err(self.failure(&operation, err)),
        };
        let metadata = file
            .metadata()
            .await
            .map_err(|err| self.failure(&operation, err))?;
        if !metadata.is_file() {
            return Err(self.not_found(name));
        }
        let content_type = match tokio::fs::read_to_string(self.type_path(name)).await {
            Ok(content_type) => Some(content_type),
            Err(err) if is_absent(&err) => None,
            Err(err) => return Err(self.failure(&operation, err)),
        };
        let object = Object {
            name: name.to_string(),
            size: metadata.len(),
            content_type,
            updated: metadata.modified().ok(),
        };
        Ok(Reader::new(
            object,
            FileChunks {
                inner: tokio_util::io::ReaderStream::new(file),
                bucket: self.name.clone(),
                name: name.to_string(),
            },
        ))
    }

    async fn delete(&self, name: &str) -> Result<(), BucketError> {
        let path = self.path(name)?;
        let operation = format!("delete {name}");
        match tokio::fs::metadata(&path).await {
            Ok(metadata) if metadata.is_file() => {}
            Ok(_) => return Err(self.not_found(name)),
            Err(err) if is_absent(&err) => return Err(self.not_found(name)),
            Err(err) => return Err(self.failure(&operation, err)),
        }
        match tokio::fs::remove_file(&path).await {
            Ok(()) => {}
            Err(err) if is_absent(&err) => return Err(self.not_found(name)),
            Err(err) => return Err(self.failure(&operation, err)),
        }
        let types = self.root.join(RESERVED).join("types");
        let type_path = self.type_path(name);
        if tokio::fs::remove_file(&type_path).await.is_ok() {
            Self::prune(&type_path, &types).await;
        }
        Self::prune(&path, &self.root).await;
        Ok(())
    }

    async fn list(&self, options: ListOptions) -> Result<Page, BucketError> {
        let page_size = options.checked_page_size()? as usize;
        let root = self.root.clone();
        let prefix = options.prefix.clone();
        let mut names = tokio::task::spawn_blocking(move || {
            let mut names = Vec::new();
            walk(&root, "", &prefix, &mut names).map(|()| names)
        })
        .await
        .map_err(|err| self.failure("list", err))?
        .map_err(|err| self.failure("list", err))?;
        names.sort_unstable();
        let after = options.page_token.unwrap_or_default();
        let mut selected: Vec<String> = names
            .into_iter()
            .filter(|name| name.as_str() > after.as_str())
            .take(page_size + 1)
            .collect();
        let more = selected.len() > page_size;
        selected.truncate(page_size);
        let mut objects = Vec::with_capacity(selected.len());
        for name in &selected {
            let path = self.root.join(name);
            // A file removed since the walk is left out.
            if let Some(object) = self
                .object(name, &path)
                .await
                .map_err(|err| self.failure("list", err))?
            {
                objects.push(object);
            }
        }
        Ok(Page {
            objects,
            next_page_token: if more { selected.pop() } else { None },
        })
    }

    async fn signed_url(
        &self,
        name: &str,
        options: SignedUrlOptions,
    ) -> Result<String, BucketError> {
        self.path(name)?;
        options.check()?;
        Err(self.failure(
            &format!("sign a {} URL for {name}", options.method),
            "a bucket on a local directory signs no URL, since no HTTP endpoint serves it; \
             read and write its objects through the API",
        ))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn a_name_is_a_files_path_under_the_root() {
        let bucket = LocalBucket::new("media", "/nonexistent").unwrap();
        for bad in [
            "/a",
            "a/",
            "a//b",
            "./a",
            "a/../b",
            "..",
            "a\\b",
            ".superschematic/x",
        ] {
            assert!(
                matches!(bucket.path(bad), Err(BucketError::Invalid(_))),
                "{bad}"
            );
        }
        assert_eq!(
            bucket.path("a/b.png").unwrap(),
            PathBuf::from("/nonexistent/a/b.png")
        );
        assert!(LocalBucket::new("media", "relative").is_err());
    }
}
