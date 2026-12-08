//! The provider-neutral interface of a bucket an API lists in its config's
//! buckets (D54, section 8.9 of `docs/stack-model.md`), the twin of the Go
//! runtime's `bucket` package and of the TypeScript runtime's `Bucket`:
//! private object storage the API's implementation puts, gets, heads,
//! deletes and lists objects in, and signs URLs for, so that a browser
//! uploads or downloads an object directly. A put may write only when no
//! object has the name, and a Bucket service whose config says
//! `contentAddressed` gives `Deps` a [`ContentBucket`], which names each
//! object by the SHA-256 of its bytes (D142). The generated `Deps` holds an
//! `Arc<dyn Bucket>` per listed bucket, or that content bucket, and the
//! generated entrypoint opens it with [`open`], which picks the
//! implementation the bucket's provider needs (#1088): GCS's, the `gcs`
//! feature's [`crate::gcs`], which reaches the local target's emulator too;
//! S3's and Azure's, the `bucket-s3` and `bucket-azure` features'
//! `CloudBucket`; and a local directory's, the `bucket-local` feature's
//! `LocalBucket`; under the connection's prefix as a [`PrefixBucket`]. Nothing
//! else here is a provider's client, so a crate that names this module
//! needs no feature.
//!
//! Object names are slash-separated paths, such as
//! `products/7b0e/image.png`; a bucket has no directories, and a list's
//! prefix selects the names that begin with it. Each implementation refuses
//! what [`check_name`] and [`SignedUrlOptions::check`] refuse before it
//! asks its provider anything.

use std::collections::BTreeMap;
use std::error::Error;
use std::fmt;
use std::pin::Pin;
use std::sync::{Arc, Mutex, RwLock};
use std::task::{Context, Poll};
use std::time::{Duration, SystemTime};

use async_trait::async_trait;
/// The bytes of a chunk an object is read or written in.
pub use bytes::Bytes;
/// The trait an object's bytes stream through: [`Reader`] is one, and
/// [`Body::from_stream`] takes one.
pub use futures_core::Stream;

use crate::tenancy::{check_tenant_id, TenantContext};
use crate::BoxError;

#[cfg(any(feature = "bucket-s3", feature = "bucket-azure"))]
mod cloud;
mod content;
#[cfg(feature = "bucket-local")]
mod local;
mod prefix;

#[cfg(any(feature = "bucket-s3", feature = "bucket-azure"))]
pub use cloud::CloudBucket;
pub use content::{
    content_name, ContentBucket, ContentObject, ContentPutOptions, CONTENT_PREFIX,
    DEFAULT_CONTENT_MAX_BYTES,
};
#[cfg(feature = "bucket-local")]
pub use local::LocalBucket;
pub use prefix::PrefixBucket;

/// Opens the bucket `connection` names on its provider (#1088): GCS's
/// through the `gcs` feature's [`crate::gcs::open_bucket`], S3's and
/// Azure's through the `bucket-s3` and `bucket-azure` features'
/// [`CloudBucket`], and a local directory through the `bucket-local`
/// feature's [`LocalBucket`], under the connection's prefix, when it names
/// one, as a [`PrefixBucket`]. The generated entrypoint of a server, job or
/// worker opens each bucket its APIs list with it, from the connection its
/// bucket field derives ([`crate::stackconfig::load_bucket`]). Opening
/// makes no request; the first operation does.
///
/// # Errors
///
/// [`BucketError::Failed`] for a provider whose feature this build of the
/// runtime leaves out, naming the feature, and the provider's own refusal
/// to open, such as an emulator's endpoint that is no URL.
pub fn open(connection: &crate::stackconfig::Bucket) -> Result<Arc<dyn Bucket>, BucketError> {
    let bucket = open_provider(connection)?;
    match &connection.prefix {
        Some(prefix) => Ok(Arc::new(PrefixBucket::new(bucket, prefix.clone())?)),
        None => Ok(bucket),
    }
}

/// The bucket `connection` names on its provider, without its prefix.
fn open_provider(connection: &crate::stackconfig::Bucket) -> Result<Arc<dyn Bucket>, BucketError> {
    let provider = connection.provider;
    #[cfg(feature = "gcs")]
    if provider == crate::stackconfig::BucketProvider::Gcs {
        return Ok(Arc::new(crate::gcs::open_bucket(connection)?));
    }
    #[cfg(feature = "bucket-s3")]
    if provider == crate::stackconfig::BucketProvider::S3 {
        return Ok(Arc::new(CloudBucket::open_s3(connection)?));
    }
    #[cfg(feature = "bucket-azure")]
    if provider == crate::stackconfig::BucketProvider::Azure {
        return Ok(Arc::new(CloudBucket::open_azure(connection)?));
    }
    #[cfg(feature = "bucket-local")]
    if provider == crate::stackconfig::BucketProvider::Local {
        let root = connection.root.as_deref().ok_or_else(|| {
            BucketError::failed(
                &connection.name,
                "open on local",
                "the connection names no directory",
            )
        })?;
        return Ok(Arc::new(LocalBucket::new(connection.name.clone(), root)?));
    }
    Err(BucketError::failed(
        &connection.name,
        &format!("open on {provider}"),
        format!(
            "this build of the HTTP runtime leaves out the {} feature, which opens a bucket on \
             {provider}; turn it on, or bucket-all, in the crate's Cargo.toml",
            provider.feature()
        ),
    ))
}

/// One bucket.
#[async_trait]
pub trait Bucket: Send + Sync {
    /// The bucket's name with its provider.
    fn name(&self) -> &str;

    /// Writes the object `name` from `body`, replacing any object of that
    /// name, or with `options.if_absent` leaving one that is there, and
    /// returns what the bucket holds under the name. It streams `body`: the
    /// object is whole once `put` returns `Ok`, and absent if it fails.
    async fn put(
        &self,
        name: &str,
        body: Body,
        options: PutOptions,
    ) -> Result<PutResult, BucketError>;

    /// What the bucket holds of the object `name`, without its bytes, and
    /// `None` when there is no such object (D142).
    async fn head(&self, name: &str) -> Result<Option<Object>, BucketError>;

    /// Opens the object `name` for reading: what the bucket holds of it,
    /// and its bytes, which the caller reads or drops.
    /// [`BucketError::NotFound`] when there is no such object.
    async fn get(&self, name: &str) -> Result<Reader, BucketError>;

    /// Removes the object `name`. [`BucketError::NotFound`] when there is
    /// no such object.
    async fn delete(&self, name: &str) -> Result<(), BucketError>;

    /// A page of the objects whose names begin with `options.prefix`, in
    /// name order, and the token of the next page, `None` on the last.
    async fn list(&self, options: ListOptions) -> Result<Page, BucketError>;

    /// A URL that lets whoever holds it, with no other credential, `GET`
    /// the object `name` or `PUT` it, until `options.expires` passes. A
    /// `PUT` through the URL must send `options.content_type`, when it is
    /// set, as its `Content-Type`.
    async fn signed_url(
        &self,
        name: &str,
        options: SignedUrlOptions,
    ) -> Result<String, BucketError>;
}

/// What a bucket holds of an object beside its bytes.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Object {
    /// The object's name in the bucket.
    pub name: String,
    /// Its length in bytes.
    pub size: u64,
    /// Its media type, as `put` or the signed URL's `PUT` gave it; `None`
    /// when the provider holds none.
    pub content_type: Option<String>,
    /// When it was last written; `None` when the provider says not.
    pub updated: Option<SystemTime>,
}

/// What `put` writes beside the bytes.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct PutOptions {
    /// The object's media type; `None` lets the provider pick,
    /// `application/octet-stream` on GCS.
    pub content_type: Option<String>,
    /// Writes only when no object has the name (D142): the provider checks
    /// and writes in one step, so of two puts of one name one creates the
    /// object and the other finds it. The result's `created` says which.
    pub if_absent: bool,
}

impl PutOptions {
    /// Options that store the object as `content_type`.
    pub fn content_type(content_type: impl Into<String>) -> Self {
        Self {
            content_type: Some(content_type.into()),
            ..Self::default()
        }
    }

    /// These options, writing only when no object has the name (D142).
    #[must_use]
    pub fn if_absent(mut self) -> Self {
        self.if_absent = true;
        self
    }
}

/// What `put` answers: the object the bucket holds under the name, and
/// whether this put wrote it. `created` is false only for a put with
/// `if_absent` that found an object there, which it left as it was.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct PutResult {
    /// What the bucket holds under the name.
    pub object: Object,
    /// Whether this put wrote the object.
    pub created: bool,
}

/// What `list` selects.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ListOptions {
    /// Selects the objects whose names begin with it; empty selects every
    /// object.
    pub prefix: String,
    /// A page's `next_page_token`, to read the page after it; `None` reads
    /// the first.
    pub page_token: Option<String>,
    /// Bounds the objects a page holds: more than none; [`DEFAULT_PAGE_SIZE`]
    /// when `None`.
    pub page_size: Option<u32>,
}

impl ListOptions {
    /// The first page of the objects whose names begin with `prefix`.
    pub fn prefix(prefix: impl Into<String>) -> Self {
        Self {
            prefix: prefix.into(),
            ..Self::default()
        }
    }

    /// The page size these options ask for, refusing none: a page holds at
    /// least one object.
    ///
    /// # Errors
    ///
    /// [`BucketError::Invalid`] for a page size of 0.
    pub fn checked_page_size(&self) -> Result<u32, BucketError> {
        match self.page_size {
            None => Ok(DEFAULT_PAGE_SIZE),
            Some(0) => Err(BucketError::Invalid(
                "a page holds 0 objects; want a whole number above 0".to_string(),
            )),
            Some(size) => Ok(size),
        }
    }
}

/// The size of a page whose [`ListOptions`] set none.
pub const DEFAULT_PAGE_SIZE: u32 = 1000;

/// One page of a `list`.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Page {
    /// The page's objects, in name order.
    pub objects: Vec<Object>,
    /// Reads the next page; `None` on the last.
    pub next_page_token: Option<String>,
}

/// The methods a signed URL allows: `GET` downloads the object, `PUT`
/// uploads it.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum SignedUrlMethod {
    Get,
    Put,
}

impl SignedUrlMethod {
    /// The method's name in HTTP: `GET` or `PUT`.
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Get => "GET",
            Self::Put => "PUT",
        }
    }
}

impl fmt::Display for SignedUrlMethod {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

/// The longest a signed URL lives: seven days, GCS's limit for a V4
/// signature.
pub const MAX_SIGNED_URL_EXPIRY: Duration = Duration::from_secs(7 * 24 * 60 * 60);

/// What a signed URL allows.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct SignedUrlOptions {
    /// `GET`, to download the object, or `PUT`, to upload it.
    pub method: SignedUrlMethod,
    /// How long the URL lives, from now: a whole number of seconds, at
    /// least one and at most [`MAX_SIGNED_URL_EXPIRY`].
    pub expires: Duration,
    /// For a `PUT`, the `Content-Type` the upload must send, which the
    /// signature covers. `None` leaves it to the uploader.
    pub content_type: Option<String>,
}

impl SignedUrlOptions {
    /// A URL that downloads the object for `expires`.
    pub fn get(expires: Duration) -> Self {
        Self {
            method: SignedUrlMethod::Get,
            expires,
            content_type: None,
        }
    }

    /// A URL that uploads the object for `expires`.
    pub fn put(expires: Duration) -> Self {
        Self {
            method: SignedUrlMethod::Put,
            expires,
            content_type: None,
        }
    }

    /// These options, with the `Content-Type` an upload must send.
    #[must_use]
    pub fn with_content_type(mut self, content_type: impl Into<String>) -> Self {
        self.content_type = Some(content_type.into());
        self
    }

    /// Refuses options no provider signs: an expiry out of range or not of
    /// whole seconds, and a content type on a `GET`.
    ///
    /// # Errors
    ///
    /// [`BucketError::Invalid`], saying which.
    pub fn check(&self) -> Result<(), BucketError> {
        let expires = self.expires;
        if expires.is_zero() || expires > MAX_SIGNED_URL_EXPIRY || expires.subsec_nanos() != 0 {
            return Err(BucketError::Invalid(format!(
                "a signed URL expires after {expires:?}; want a whole number of seconds above 0 and at most {}",
                MAX_SIGNED_URL_EXPIRY.as_secs()
            )));
        }
        if self.method == SignedUrlMethod::Get && self.content_type.is_some() {
            return Err(BucketError::Invalid(
                "a signed URL for a GET names a content type, which only an upload sends"
                    .to_string(),
            ));
        }
        Ok(())
    }
}

/// The longest an object's name is, in bytes.
pub const MAX_NAME_BYTES: usize = 1024;

/// Refuses an object name no provider stores: an empty one, one longer
/// than 1024 bytes, or one with a carriage return, a line feed or a NUL.
///
/// # Errors
///
/// [`BucketError::Invalid`], saying which.
pub fn check_name(name: &str) -> Result<(), BucketError> {
    if name.is_empty() {
        return Err(BucketError::Invalid(
            "an object's name is empty".to_string(),
        ));
    }
    if name.len() > MAX_NAME_BYTES {
        return Err(BucketError::Invalid(format!(
            "an object's name is {} bytes; at most {MAX_NAME_BYTES}",
            name.len()
        )));
    }
    if name.contains(['\r', '\n', '\0']) {
        return Err(BucketError::Invalid(format!(
            "object name {name:?} holds a carriage return, a line feed or a NUL"
        )));
    }
    Ok(())
}

/// Why a bucket's operation failed.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum BucketError {
    /// `get` or `delete` found no such object.
    NotFound { bucket: String, object: String },
    /// The operation's arguments are ones no provider takes, refused before
    /// any request: [`check_name`]'s, [`SignedUrlOptions::check`]'s and a
    /// page size of 0.
    Invalid(String),
    /// A tenant-scoped object name or tenant identifier violated tenant key
    /// safety rules (empty, leading/trailing `/`, `..` segment, `\`, or
    /// control byte).
    InvalidName(String),
    /// The provider refused the operation or did not answer, or the
    /// provider's client could not be built: a message that names the
    /// bucket, what the operation was, and why, with its causes.
    Failed(String),
    /// A content bucket's `put` read more than its `max_bytes` (D142),
    /// and wrote nothing.
    TooLarge { bucket: String, max_bytes: u64 },
}

impl BucketError {
    /// Whether the error is [`BucketError::NotFound`].
    pub fn is_not_found(&self) -> bool {
        matches!(self, Self::NotFound { .. })
    }

    /// Whether the error is [`BucketError::TooLarge`].
    pub fn is_too_large(&self) -> bool {
        matches!(self, Self::TooLarge { .. })
    }

    /// A failure of `operation`, such as `get products/a.png`, on `bucket`,
    /// for `cause`: `bucket <bucket>: <operation>: <cause>`, as Go's
    /// errors read.
    pub fn failed(bucket: &str, operation: &str, cause: impl fmt::Display) -> Self {
        Self::Failed(format!("bucket {bucket}: {operation}: {cause}"))
    }
}

impl fmt::Display for BucketError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::NotFound { bucket, object } => {
                write!(f, "bucket {bucket} has no object {object:?}")
            }
            Self::TooLarge { bucket, max_bytes } => write!(
                f,
                "content bucket {bucket} puts at most {max_bytes} bytes, and the body is longer"
            ),
            Self::Invalid(message) | Self::InvalidName(message) | Self::Failed(message) => {
                f.write_str(message)
            }
        }
    }
}

impl Error for BucketError {}

/// A boxed stream of chunks.
type Chunks<E> = Pin<Box<dyn Stream<Item = Result<Bytes, E>> + Send>>;

/// What `put` writes: the bytes whole, or a stream, which `put` reads to
/// its end. A stream that fails fails the `put`, which leaves no object.
pub struct Body {
    inner: BodyInner,
}

enum BodyInner {
    Full(Bytes),
    Stream(SyncChunks),
}

impl Body {
    /// The bytes whole.
    pub fn full(bytes: impl Into<Bytes>) -> Self {
        Self {
            inner: BodyInner::Full(bytes.into()),
        }
    }

    /// A stream of chunks, such as an axum request's
    /// `into_body().into_data_stream()`.
    pub fn from_stream<S, B, E>(stream: S) -> Self
    where
        S: Stream<Item = Result<B, E>> + Send + 'static,
        B: Into<Bytes>,
        E: Into<BoxError>,
    {
        let chunks: Chunks<BoxError> = Box::pin(MapChunks {
            inner: Box::pin(stream),
        });
        Self {
            inner: BodyInner::Stream(SyncChunks(Mutex::new(chunks))),
        }
    }

    /// The bytes, when the body holds them whole.
    pub fn as_bytes(&self) -> Option<&Bytes> {
        match &self.inner {
            BodyInner::Full(bytes) => Some(bytes),
            BodyInner::Stream(_) => None,
        }
    }

    /// The body as a stream of chunks, which a provider's client sends: one
    /// chunk for bytes whole. It is `Sync`, as an HTTP client's body must
    /// be, whether or not the stream it was made from is.
    pub fn into_stream(self) -> impl Stream<Item = Result<Bytes, BoxError>> + Send + Sync {
        match self.inner {
            BodyInner::Full(bytes) => {
                let once: Chunks<BoxError> = Box::pin(Once(Some(bytes)));
                SyncChunks(Mutex::new(once))
            }
            BodyInner::Stream(chunks) => chunks,
        }
    }
}

impl fmt::Debug for Body {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match &self.inner {
            BodyInner::Full(bytes) => f.debug_tuple("Body::Full").field(&bytes.len()).finish(),
            BodyInner::Stream(_) => f.write_str("Body::Stream"),
        }
    }
}

impl From<Bytes> for Body {
    fn from(bytes: Bytes) -> Self {
        Self::full(bytes)
    }
}

impl From<Vec<u8>> for Body {
    fn from(bytes: Vec<u8>) -> Self {
        Self::full(bytes)
    }
}

impl From<String> for Body {
    fn from(text: String) -> Self {
        Self::full(text)
    }
}

impl From<&'static str> for Body {
    fn from(text: &'static str) -> Self {
        Self::full(text)
    }
}

impl From<&'static [u8]> for Body {
    fn from(bytes: &'static [u8]) -> Self {
        Self::full(bytes)
    }
}

/// A stream of one chunk.
struct Once(Option<Bytes>);

impl Stream for Once {
    type Item = Result<Bytes, BoxError>;

    fn poll_next(mut self: Pin<&mut Self>, _cx: &mut Context<'_>) -> Poll<Option<Self::Item>> {
        Poll::Ready(self.0.take().map(Ok))
    }
}

/// A stream whose chunks and errors become [`Bytes`] and [`BoxError`]. It
/// holds the stream boxed, so it is `Unpin` whatever the stream is.
struct MapChunks<S> {
    inner: Pin<Box<S>>,
}

impl<S, B, E> Stream for MapChunks<S>
where
    S: Stream<Item = Result<B, E>>,
    B: Into<Bytes>,
    E: Into<BoxError>,
{
    type Item = Result<Bytes, BoxError>;

    fn poll_next(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Option<Self::Item>> {
        self.get_mut()
            .inner
            .as_mut()
            .poll_next(cx)
            .map(|item| item.map(|chunk| chunk.map(Into::into).map_err(Into::into)))
    }
}

/// Chunks behind a mutex, which makes them `Sync`; each poll reaches them
/// through `&mut`, which takes no lock.
struct SyncChunks(Mutex<Chunks<BoxError>>);

impl Stream for SyncChunks {
    type Item = Result<Bytes, BoxError>;

    fn poll_next(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Option<Self::Item>> {
        let chunks = self
            .get_mut()
            .0
            .get_mut()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        chunks.as_mut().poll_next(cx)
    }
}

/// An object `get` opened: what the bucket holds of it, and its bytes as a
/// stream of chunks, which the caller reads or drops. It is a [`Stream`],
/// so an axum handler answers with it as
/// `axum::body::Body::from_stream(reader)`.
pub struct Reader {
    /// What the bucket holds of the object.
    pub object: Object,
    chunks: Chunks<BucketError>,
}

impl Reader {
    /// A reader of `object`'s bytes, which `chunks` streams, for a
    /// provider's implementation of [`Bucket::get`].
    pub fn new<S>(object: Object, chunks: S) -> Self
    where
        S: Stream<Item = Result<Bytes, BucketError>> + Send + 'static,
    {
        Self {
            object,
            chunks: Box::pin(chunks),
        }
    }

    /// The next chunk of the object's bytes, `None` after the last.
    ///
    /// # Errors
    ///
    /// Why the provider stopped sending the bytes.
    pub async fn chunk(&mut self) -> Result<Option<Bytes>, BucketError> {
        std::future::poll_fn(|cx| self.chunks.as_mut().poll_next(cx))
            .await
            .transpose()
    }

    /// The object's bytes whole.
    ///
    /// # Errors
    ///
    /// Why the provider stopped sending the bytes.
    pub async fn bytes(mut self) -> Result<Vec<u8>, BucketError> {
        let capacity = usize::try_from(self.object.size).unwrap_or(0).min(1 << 20);
        let mut out = Vec::with_capacity(capacity);
        while let Some(chunk) = self.chunk().await? {
            out.extend_from_slice(&chunk);
        }
        Ok(out)
    }
}

impl Stream for Reader {
    type Item = Result<Bytes, BucketError>;

    fn poll_next(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Option<Self::Item>> {
        self.get_mut().chunks.as_mut().poll_next(cx)
    }
}

impl fmt::Debug for Reader {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Reader")
            .field("object", &self.object)
            .finish_non_exhaustive()
    }
}

/// Validates a relative object name or list prefix for [`TenantBucket`].
fn check_tenant_key(
    name: &str,
    allow_empty: bool,
    allow_trailing_slash: bool,
) -> Result<(), BucketError> {
    if name.is_empty() {
        return if allow_empty {
            Ok(())
        } else {
            Err(BucketError::InvalidName(
                "object name must not be empty".to_string(),
            ))
        };
    }
    if name.starts_with('/') {
        return Err(BucketError::InvalidName(
            "object name must not start with '/'".to_string(),
        ));
    }
    if !allow_trailing_slash && name.ends_with('/') {
        return Err(BucketError::InvalidName(
            "object name must not end with '/'".to_string(),
        ));
    }
    if name.contains('\\') {
        return Err(BucketError::InvalidName(
            "object name must not contain '\\'".to_string(),
        ));
    }
    if name.bytes().any(|b| b < 0x20 || b == 0x7f) {
        return Err(BucketError::InvalidName(
            "object name must not contain control characters".to_string(),
        ));
    }
    if name.contains("//") {
        return Err(BucketError::InvalidName(
            "object name must not contain empty path segments".to_string(),
        ));
    }
    if name.split('/').any(|seg| seg == "..") {
        return Err(BucketError::InvalidName(
            "object name must not contain '..' path segments".to_string(),
        ));
    }
    Ok(())
}

/// A [`Bucket`] wrapper that isolates all operations under
/// `tenants/<tenant_id>/` and strips that prefix from returned object names.
pub struct TenantBucket<B: Bucket> {
    inner: B,
    tenant: TenantContext,
    prefix: String,
}

impl<B: Bucket> TenantBucket<B> {
    /// Creates a tenant-scoped bucket view backed by `bucket`.
    ///
    /// # Errors
    ///
    /// Returns [`BucketError::InvalidName`] if `tenant.tenant_id()` fails
    /// [`check_tenant_id`].
    pub fn new(bucket: B, tenant: TenantContext) -> Result<Self, BucketError> {
        check_tenant_id(tenant.tenant_id())
            .map_err(|err| BucketError::InvalidName(err.to_string()))?;
        let prefix = format!("tenants/{}/", tenant.tenant_id());
        Ok(Self {
            inner: bucket,
            tenant,
            prefix,
        })
    }

    /// Returns the tenant context this bucket is scoped to.
    pub fn tenant(&self) -> &TenantContext {
        &self.tenant
    }

    /// Returns a reference to the underlying bucket.
    pub fn inner(&self) -> &B {
        &self.inner
    }

    /// Returns the `tenants/<tenant_id>/` prefix applied to keys.
    pub fn prefix(&self) -> &str {
        &self.prefix
    }

    fn scoped_key(&self, name: &str) -> Result<String, BucketError> {
        check_tenant_key(name, false, false)?;
        let full = format!("{}{name}", self.prefix);
        if full.len() > MAX_NAME_BYTES {
            return Err(BucketError::InvalidName(format!(
                "scoped object name is {} bytes; at most {MAX_NAME_BYTES}",
                full.len()
            )));
        }
        Ok(full)
    }

    fn scoped_list_prefix(&self, prefix: &str) -> Result<String, BucketError> {
        check_tenant_key(prefix, true, true)?;
        let full = format!("{}{prefix}", self.prefix);
        if full.len() > MAX_NAME_BYTES {
            return Err(BucketError::InvalidName(format!(
                "scoped list prefix is {} bytes; at most {MAX_NAME_BYTES}",
                full.len()
            )));
        }
        Ok(full)
    }

    fn strip_object(&self, mut object: Object) -> Object {
        if let Some(stripped) = object.name.strip_prefix(&self.prefix) {
            object.name = stripped.to_string();
        }
        object
    }

    fn map_error(&self, err: BucketError) -> BucketError {
        match err {
            BucketError::NotFound { bucket, object } => {
                let stripped = object
                    .strip_prefix(&self.prefix)
                    .unwrap_or(&object)
                    .to_string();
                BucketError::NotFound {
                    bucket,
                    object: stripped,
                }
            }
            other => other,
        }
    }
}

impl<B: Bucket> fmt::Debug for TenantBucket<B> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("TenantBucket")
            .field("bucket", &self.inner.name())
            .field("tenant_id", &self.tenant.tenant_id())
            .field("prefix", &self.prefix)
            .finish_non_exhaustive()
    }
}

#[async_trait]
impl<B: Bucket> Bucket for TenantBucket<B> {
    fn name(&self) -> &str {
        self.inner.name()
    }

    async fn put(
        &self,
        name: &str,
        body: Body,
        options: PutOptions,
    ) -> Result<PutResult, BucketError> {
        let key = self.scoped_key(name)?;
        let mut res = self
            .inner
            .put(&key, body, options)
            .await
            .map_err(|err| self.map_error(err))?;
        res.object = self.strip_object(res.object);
        Ok(res)
    }

    async fn head(&self, name: &str) -> Result<Option<Object>, BucketError> {
        let key = self.scoped_key(name)?;
        let obj = self
            .inner
            .head(&key)
            .await
            .map_err(|err| self.map_error(err))?;
        Ok(obj.map(|o| self.strip_object(o)))
    }

    async fn get(&self, name: &str) -> Result<Reader, BucketError> {
        let key = self.scoped_key(name)?;
        let mut reader = self
            .inner
            .get(&key)
            .await
            .map_err(|err| self.map_error(err))?;
        reader.object = self.strip_object(reader.object);
        Ok(reader)
    }

    async fn delete(&self, name: &str) -> Result<(), BucketError> {
        let key = self.scoped_key(name)?;
        self.inner
            .delete(&key)
            .await
            .map_err(|err| self.map_error(err))
    }

    async fn list(&self, options: ListOptions) -> Result<Page, BucketError> {
        let prefix = self.scoped_list_prefix(&options.prefix)?;
        let scoped_options = ListOptions {
            prefix,
            page_token: options.page_token,
            page_size: options.page_size,
        };
        let page = self
            .inner
            .list(scoped_options)
            .await
            .map_err(|err| self.map_error(err))?;
        let objects = page
            .objects
            .into_iter()
            .filter(|o| o.name.starts_with(&self.prefix))
            .map(|o| self.strip_object(o))
            .collect();
        Ok(Page {
            objects,
            next_page_token: page.next_page_token,
        })
    }

    async fn signed_url(
        &self,
        name: &str,
        options: SignedUrlOptions,
    ) -> Result<String, BucketError> {
        let key = self.scoped_key(name)?;
        self.inner
            .signed_url(&key, options)
            .await
            .map_err(|err| self.map_error(err))
    }
}

#[derive(Clone, Debug)]
struct StoredObject {
    data: Bytes,
    content_type: Option<String>,
    updated: SystemTime,
}

struct SingleChunk(Option<Bytes>);

impl Stream for SingleChunk {
    type Item = Result<Bytes, BucketError>;

    fn poll_next(mut self: Pin<&mut Self>, _cx: &mut Context<'_>) -> Poll<Option<Self::Item>> {
        Poll::Ready(self.0.take().map(Ok))
    }
}

/// Thread-safe in-memory [`Bucket`] implementation for deterministic tests
/// and cross-tenant isolation verification.
#[derive(Clone, Debug)]
pub struct InMemoryBucket {
    name: String,
    objects: Arc<RwLock<BTreeMap<String, StoredObject>>>,
}

impl InMemoryBucket {
    /// Creates an empty in-memory bucket with the given `name`.
    pub fn new(name: impl Into<String>) -> Self {
        Self {
            name: name.into(),
            objects: Arc::new(RwLock::new(BTreeMap::new())),
        }
    }

    /// Returns all raw object names currently stored in sorted order.
    pub fn raw_names(&self) -> Vec<String> {
        let guard = self
            .objects
            .read()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        guard.keys().cloned().collect()
    }

    async fn collect_body(&self, body: Body) -> Result<Bytes, BucketError> {
        if let Some(bytes) = body.as_bytes() {
            return Ok(bytes.clone());
        }
        let mut stream = Box::pin(body.into_stream());
        let mut out = Vec::new();
        while let Some(chunk) = std::future::poll_fn(|cx| stream.as_mut().poll_next(cx)).await {
            let chunk = chunk.map_err(|err| BucketError::failed(&self.name, "put", err))?;
            out.extend_from_slice(&chunk);
        }
        Ok(Bytes::from(out))
    }
}

impl Default for InMemoryBucket {
    fn default() -> Self {
        Self::new("memory")
    }
}

#[async_trait]
impl Bucket for InMemoryBucket {
    fn name(&self) -> &str {
        &self.name
    }

    async fn put(
        &self,
        name: &str,
        body: Body,
        options: PutOptions,
    ) -> Result<PutResult, BucketError> {
        check_name(name)?;
        let data = self.collect_body(body).await?;
        let now = SystemTime::now();
        let mut guard = self
            .objects
            .write()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if options.if_absent {
            if let Some(existing) = guard.get(name) {
                return Ok(PutResult {
                    object: Object {
                        name: name.to_string(),
                        size: existing.data.len() as u64,
                        content_type: existing.content_type.clone(),
                        updated: Some(existing.updated),
                    },
                    created: false,
                });
            }
        }
        let stored = StoredObject {
            data,
            content_type: options.content_type,
            updated: now,
        };
        let object = Object {
            name: name.to_string(),
            size: stored.data.len() as u64,
            content_type: stored.content_type.clone(),
            updated: Some(stored.updated),
        };
        guard.insert(name.to_string(), stored);
        Ok(PutResult {
            object,
            created: true,
        })
    }

    async fn head(&self, name: &str) -> Result<Option<Object>, BucketError> {
        check_name(name)?;
        let guard = self
            .objects
            .read()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        Ok(guard.get(name).map(|entry| Object {
            name: name.to_string(),
            size: entry.data.len() as u64,
            content_type: entry.content_type.clone(),
            updated: Some(entry.updated),
        }))
    }

    async fn get(&self, name: &str) -> Result<Reader, BucketError> {
        check_name(name)?;
        let guard = self
            .objects
            .read()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        let entry = guard.get(name).ok_or_else(|| BucketError::NotFound {
            bucket: self.name.clone(),
            object: name.to_string(),
        })?;
        let object = Object {
            name: name.to_string(),
            size: entry.data.len() as u64,
            content_type: entry.content_type.clone(),
            updated: Some(entry.updated),
        };
        Ok(Reader::new(object, SingleChunk(Some(entry.data.clone()))))
    }

    async fn delete(&self, name: &str) -> Result<(), BucketError> {
        check_name(name)?;
        let mut guard = self
            .objects
            .write()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if guard.remove(name).is_none() {
            return Err(BucketError::NotFound {
                bucket: self.name.clone(),
                object: name.to_string(),
            });
        }
        Ok(())
    }

    async fn list(&self, options: ListOptions) -> Result<Page, BucketError> {
        let page_size = options.checked_page_size()? as usize;
        let guard = self
            .objects
            .read()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        let mut matches = guard
            .iter()
            .filter(|(k, _)| k.starts_with(&options.prefix))
            .filter(|(k, _)| match &options.page_token {
                Some(token) => k.as_str() > token.as_str(),
                None => true,
            });
        let mut objects = Vec::new();
        for (name, entry) in matches.by_ref().take(page_size) {
            objects.push(Object {
                name: name.clone(),
                size: entry.data.len() as u64,
                content_type: entry.content_type.clone(),
                updated: Some(entry.updated),
            });
        }
        let has_more = matches.next().is_some();
        let next_page_token = if has_more {
            objects.last().map(|o| o.name.clone())
        } else {
            None
        };
        Ok(Page {
            objects,
            next_page_token,
        })
    }

    async fn signed_url(
        &self,
        name: &str,
        options: SignedUrlOptions,
    ) -> Result<String, BucketError> {
        check_name(name)?;
        options.check()?;
        Ok(format!(
            "https://memory.local/{}/{name}?method={}&expires={}",
            self.name,
            options.method,
            options.expires.as_secs()
        ))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_name_no_provider_stores_is_refused() {
        for (name, ok) in [
            ("products/7b0e/image.png", true),
            ("", false),
            (&"a".repeat(1025) as &str, false),
            (&"é".repeat(512) as &str, true),
            (&"é".repeat(513) as &str, false),
            ("line\nbreak", false),
            ("carriage\rreturn", false),
            ("nul\0", false),
        ] {
            assert_eq!(check_name(name).is_ok(), ok, "{name:.20?}");
        }
        assert_eq!(
            check_name("").unwrap_err().to_string(),
            "an object's name is empty"
        );
        assert_eq!(
            check_name(&"a".repeat(1025)).unwrap_err().to_string(),
            "an object's name is 1025 bytes; at most 1024"
        );
        assert!(check_name("a\nb")
            .unwrap_err()
            .to_string()
            .contains("line feed"));
    }

    #[test]
    fn signed_url_options_no_provider_signs_are_refused() {
        let minute = Duration::from_secs(60);
        for (options, want) in [
            (SignedUrlOptions::get(minute), ""),
            (
                SignedUrlOptions::put(MAX_SIGNED_URL_EXPIRY).with_content_type("image/png"),
                "",
            ),
            (SignedUrlOptions::get(Duration::ZERO), "expires after 0ns"),
            (
                SignedUrlOptions::put(MAX_SIGNED_URL_EXPIRY + Duration::from_secs(1)),
                "at most 604800",
            ),
            (
                SignedUrlOptions::get(Duration::from_millis(1500)),
                "a whole number of seconds",
            ),
            (
                SignedUrlOptions::get(minute).with_content_type("image/png"),
                "names a content type",
            ),
        ] {
            match options.check() {
                Ok(()) => assert_eq!(want, "", "{options:?}"),
                Err(err) => {
                    assert!(matches!(err, BucketError::Invalid(_)));
                    assert!(
                        !want.is_empty() && err.to_string().contains(want),
                        "{options:?}: {err}"
                    );
                }
            }
        }
    }

    #[test]
    fn a_page_holds_at_least_one_object() {
        assert_eq!(ListOptions::default().checked_page_size(), Ok(1000));
        let two = ListOptions {
            page_size: Some(2),
            ..ListOptions::prefix("a/")
        };
        assert_eq!(two.checked_page_size(), Ok(2));
        let none = ListOptions {
            page_size: Some(0),
            ..ListOptions::default()
        };
        assert!(none
            .checked_page_size()
            .unwrap_err()
            .to_string()
            .contains("a page holds 0 objects"));
    }

    #[test]
    fn an_error_names_the_bucket_and_what_failed() {
        let missing = BucketError::NotFound {
            bucket: "shop-media".to_string(),
            object: "a b.png".to_string(),
        };
        assert!(missing.is_not_found());
        assert_eq!(
            missing.to_string(),
            r#"bucket shop-media has no object "a b.png""#
        );
        let failed = BucketError::failed("shop-media", "put a.png", "403 Forbidden");
        assert!(!failed.is_not_found());
        assert_eq!(
            failed.to_string(),
            "bucket shop-media: put a.png: 403 Forbidden"
        );
    }

    /// Reads a stream to its end.
    async fn collect<S, E>(stream: S) -> Result<Vec<u8>, E>
    where
        S: Stream<Item = Result<Bytes, E>>,
    {
        let mut stream = std::pin::pin!(stream);
        let mut out = Vec::new();
        while let Some(chunk) = std::future::poll_fn(|cx| stream.as_mut().poll_next(cx)).await {
            out.extend_from_slice(&chunk?);
        }
        Ok(out)
    }

    /// A stream of `chunks`, then `err` when it is set.
    struct Chunked {
        chunks: Vec<&'static str>,
        err: Option<&'static str>,
    }

    impl Stream for Chunked {
        type Item = Result<Vec<u8>, std::io::Error>;

        fn poll_next(mut self: Pin<&mut Self>, _cx: &mut Context<'_>) -> Poll<Option<Self::Item>> {
            if !self.chunks.is_empty() {
                let chunk = self.chunks.remove(0);
                return Poll::Ready(Some(Ok(chunk.as_bytes().to_vec())));
            }
            Poll::Ready(self.err.take().map(|err| Err(std::io::Error::other(err))))
        }
    }

    #[tokio::test]
    async fn a_body_streams_its_bytes_whole_or_chunk_by_chunk() {
        let whole = Body::from("whole bytes");
        assert_eq!(whole.as_bytes().map(|b| b.len()), Some(11));
        assert_eq!(collect(whole.into_stream()).await.unwrap(), b"whole bytes");

        let streamed = Body::from_stream(Chunked {
            chunks: vec!["streamed ", "bytes"],
            err: None,
        });
        assert!(streamed.as_bytes().is_none());
        assert_eq!(
            collect(streamed.into_stream()).await.unwrap(),
            b"streamed bytes"
        );

        let failing = Body::from_stream(Chunked {
            chunks: vec!["half"],
            err: Some("the upload stopped"),
        });
        let err = collect(failing.into_stream()).await.unwrap_err();
        assert_eq!(err.to_string(), "the upload stopped");
    }

    #[tokio::test]
    async fn a_reader_streams_its_object() {
        struct Two(Vec<Result<Bytes, BucketError>>);
        impl Stream for Two {
            type Item = Result<Bytes, BucketError>;
            fn poll_next(
                mut self: Pin<&mut Self>,
                _cx: &mut Context<'_>,
            ) -> Poll<Option<Self::Item>> {
                Poll::Ready((!self.0.is_empty()).then(|| self.0.remove(0)))
            }
        }
        let object = Object {
            name: "a.txt".to_string(),
            size: 9,
            ..Object::default()
        };
        let mut reader = Reader::new(
            object.clone(),
            Two(vec![Ok(Bytes::from("two ")), Ok(Bytes::from("parts"))]),
        );
        assert_eq!(reader.chunk().await.unwrap(), Some(Bytes::from("two ")));
        assert_eq!(reader.bytes().await.unwrap(), b"parts");

        let reader = Reader::new(object.clone(), Two(vec![Ok(Bytes::from("ab"))]));
        assert_eq!(collect(reader).await.unwrap(), b"ab");

        let failed = BucketError::failed("b", "get a.txt", "the connection closed");
        let reader = Reader::new(object, Two(vec![Err(failed.clone())]));
        assert_eq!(reader.bytes().await.unwrap_err(), failed);
    }
}
