//! The `bucket-s3` and `bucket-azure` features: a [`Bucket`] on Amazon S3
//! or a store that speaks its API, such as R2 or MinIO, and on Azure Blob
//! Storage (#1088), which [`super::open`] opens for a connection whose
//! provider is `s3` or `azure`. Each calls its provider's REST API through
//! the `object_store` crate's client, over the `http-client` feature's
//! reqwest, as the identity its default credential chain finds: on AWS the
//! environment's keys (`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`,
//! `AWS_SESSION_TOKEN`), a web identity token (IRSA), or ECS's or the
//! instance's metadata; on Azure a workload or managed identity, a client
//! secret, an account key or a SAS from `AZURE_*` variables. The workload
//! holds no key the connection names.
//!
//! An object's name is its key, which `object_store` takes as
//! slash-separated segments: a name with an empty, `.` or `..` segment, or
//! a leading or trailing slash, is refused before any request.
//!
//! `put` reads its body whole and sends one request: a large object goes to
//! the bucket from the browser, through a signed URL, rather than through
//! the server. A put with `if_absent` sends `If-None-Match: *`, so the
//! provider writes only when the name is free; the put then reads the
//! object that is there and answers it with `created: false` (D142). A
//! put's answer has no `updated`: neither provider's put says when. A
//! list's objects carry no content type, which neither provider's list
//! answers as `object_store` reads it. `delete` on S3, which deletes a
//! missing object without a word, heads the object first, so a delete of
//! none fails with [`BucketError::NotFound`].
//!
//! **A signed URL** on S3 is a V4 presigned one, with the `Content-Type` a
//! `PUT` must send among its signed headers. On Azure it is a service SAS,
//! signed with the account key or a user delegation key; a SAS signs no
//! header, so a `PUT` URL that names a content type is refused rather than
//! made without one, and an upload through a `PUT` URL sends
//! `x-ms-blob-type: BlockBlob`, as Azure's Put Blob reads it.

use std::fmt;
use std::pin::Pin;
use std::task::{Context, Poll};
use std::time::SystemTime;

use async_trait::async_trait;
use bytes::Bytes;
use futures_core::Stream;
use object_store::path::Path as Key;
use object_store::signer::Signer;
use object_store::{
    Attribute, Attributes, GetOptions, GetResult, ObjectMeta, ObjectStore, ObjectStoreExt, PutMode,
    PutPayload,
};

use super::{
    check_name, Body, Bucket, BucketError, ListOptions, Object, Page, PutOptions, PutResult,
    Reader, SignedUrlMethod, SignedUrlOptions,
};
use crate::stackconfig;

/// A bucket on S3 or an S3-compatible store, or a container on Azure Blob
/// Storage.
pub struct CloudBucket {
    name: String,
    store: Store,
}

enum Store {
    #[cfg(feature = "bucket-s3")]
    S3(object_store::aws::AmazonS3),
    #[cfg(feature = "bucket-azure")]
    Azure(object_store::azure::MicrosoftAzure),
}

impl fmt::Debug for CloudBucket {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("CloudBucket")
            .field("name", &self.name)
            .field("provider", &self.provider())
            .finish_non_exhaustive()
    }
}

/// The `object_store` builder of an S3 connection: the environment's AWS
/// configuration, and the connection's bucket, region, endpoint and path
/// style over it, with puts only when absent sent as `If-None-Match: *`.
#[cfg(feature = "bucket-s3")]
pub(crate) fn s3_builder(connection: &stackconfig::Bucket) -> object_store::aws::AmazonS3Builder {
    use object_store::aws::{AmazonS3Builder, S3ConditionalPut};
    let mut builder = AmazonS3Builder::from_env()
        .with_bucket_name(&connection.name)
        .with_conditional_put(S3ConditionalPut::ETagMatch);
    if let Some(region) = &connection.region {
        builder = builder.with_region(region);
    }
    if let Some(endpoint) = &connection.endpoint {
        builder = builder
            .with_endpoint(endpoint)
            .with_allow_http(endpoint.starts_with("http://"));
    }
    if let Some(path_style) = connection.path_style {
        builder = builder.with_virtual_hosted_style_request(!path_style);
    }
    builder
}

/// The `object_store` builder of an Azure connection: the environment's
/// Azure configuration, and the connection's account, container and
/// endpoint over it.
#[cfg(feature = "bucket-azure")]
pub(crate) fn azure_builder(
    connection: &stackconfig::Bucket,
) -> object_store::azure::MicrosoftAzureBuilder {
    use object_store::azure::MicrosoftAzureBuilder;
    let mut builder = MicrosoftAzureBuilder::from_env().with_container_name(&connection.name);
    if let Some(account) = &connection.account {
        builder = builder.with_account(account);
    }
    if let Some(endpoint) = &connection.endpoint {
        builder = builder
            .with_endpoint(endpoint.clone())
            .with_allow_http(endpoint.starts_with("http://"));
    }
    builder
}

impl CloudBucket {
    /// Opens the bucket an S3 connection names. Opening makes no request;
    /// the first operation does.
    ///
    /// # Errors
    ///
    /// Why `object_store` could not build the client.
    #[cfg(feature = "bucket-s3")]
    pub fn open_s3(connection: &stackconfig::Bucket) -> Result<Self, BucketError> {
        Self::s3(&connection.name, s3_builder(connection))
    }

    /// The bucket `builder` builds, named `name`.
    #[cfg(feature = "bucket-s3")]
    pub(crate) fn s3(
        name: &str,
        builder: object_store::aws::AmazonS3Builder,
    ) -> Result<Self, BucketError> {
        let store = builder
            .build()
            .map_err(|err| BucketError::failed(name, "open on s3", err))?;
        Ok(Self {
            name: name.to_string(),
            store: Store::S3(store),
        })
    }

    /// Opens the container an Azure connection names. Opening makes no
    /// request; the first operation does.
    ///
    /// # Errors
    ///
    /// Why `object_store` could not build the client, such as no
    /// credential in the environment.
    #[cfg(feature = "bucket-azure")]
    pub fn open_azure(connection: &stackconfig::Bucket) -> Result<Self, BucketError> {
        let store = azure_builder(connection)
            .build()
            .map_err(|err| BucketError::failed(&connection.name, "open on azure", err))?;
        Ok(Self {
            name: connection.name.clone(),
            store: Store::Azure(store),
        })
    }

    /// The provider: `s3` or `azure`.
    pub fn provider(&self) -> &'static str {
        match &self.store {
            #[cfg(feature = "bucket-s3")]
            Store::S3(_) => "s3",
            #[cfg(feature = "bucket-azure")]
            Store::Azure(_) => "azure",
        }
    }

    fn store(&self) -> &dyn ObjectStore {
        match &self.store {
            #[cfg(feature = "bucket-s3")]
            Store::S3(store) => store,
            #[cfg(feature = "bucket-azure")]
            Store::Azure(store) => store,
        }
    }

    fn key(&self, name: &str) -> Result<Key, BucketError> {
        check_name(name)?;
        let parsed = (!name.starts_with('/') && !name.ends_with('/'))
            .then(|| Key::parse(name).ok())
            .flatten();
        parsed.ok_or_else(|| {
            BucketError::Invalid(format!(
                "object name {name:?} is no key a bucket on {} takes: want slash-separated \
                 segments with no empty, . or .. segment",
                self.provider()
            ))
        })
    }

    fn failure(&self, operation: &str, err: impl fmt::Display) -> BucketError {
        BucketError::failed(&self.name, operation, err)
    }

    fn not_found(&self, name: &str) -> BucketError {
        BucketError::NotFound {
            bucket: self.name.clone(),
            object: name.to_string(),
        }
    }

    /// What `result` says of the object `name`, without its bytes.
    fn object(name: &str, meta: &ObjectMeta, attributes: &Attributes) -> Object {
        Object {
            name: name.to_string(),
            size: meta.size,
            content_type: attributes
                .get(&Attribute::ContentType)
                .map(|value| value.as_ref().to_string()),
            updated: Some(SystemTime::from(meta.last_modified)),
        }
    }

    async fn read_body(&self, operation: &str, body: Body) -> Result<Bytes, BucketError> {
        if let Some(bytes) = body.as_bytes() {
            return Ok(bytes.clone());
        }
        let mut stream = std::pin::pin!(body.into_stream());
        let mut out = Vec::new();
        while let Some(chunk) = std::future::poll_fn(|cx| stream.as_mut().poll_next(cx)).await {
            let chunk = chunk.map_err(|err| self.failure(operation, err))?;
            out.extend_from_slice(&chunk);
        }
        Ok(Bytes::from(out))
    }
}

/// An object's bytes as `object_store` streams them.
struct Chunks {
    inner: futures_core::stream::BoxStream<'static, object_store::Result<Bytes>>,
    bucket: String,
    name: String,
}

impl Stream for Chunks {
    type Item = Result<Bytes, BucketError>;

    fn poll_next(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Option<Self::Item>> {
        let this = self.get_mut();
        this.inner.as_mut().poll_next(cx).map(|item| {
            item.map(|chunk| {
                chunk.map_err(|err| {
                    BucketError::failed(&this.bucket, &format!("get {}", this.name), err)
                })
            })
        })
    }
}

/// Where a list of names beginning with `prefix` starts in `object_store`'s
/// terms: the directory to list, the segments before the prefix's last
/// slash, and the key every name it selects follows, the prefix less its
/// last character when the prefix ends inside a segment. `None` when no
/// key begins with the prefix.
fn list_start(prefix: &str) -> Option<(Option<Key>, Option<Key>)> {
    if prefix.is_empty() {
        return Some((None, None));
    }
    if prefix.starts_with('/') {
        return None;
    }
    let (dir, partial) = match prefix.rfind('/') {
        Some(i) => (&prefix[..i], &prefix[i + 1..]),
        None => ("", prefix),
    };
    let dir = if dir.is_empty() {
        None
    } else {
        Some(Key::parse(dir).ok().filter(|key| key.as_ref() == dir)?)
    };
    let after = if partial.is_empty() {
        None
    } else {
        let mut before = prefix.to_string();
        before.pop();
        Key::parse(&before)
            .ok()
            .filter(|key| !before.is_empty() && key.as_ref() == before)
    };
    Some((dir, after))
}

#[async_trait]
impl Bucket for CloudBucket {
    fn name(&self) -> &str {
        &self.name
    }

    async fn put(
        &self,
        name: &str,
        body: Body,
        options: PutOptions,
    ) -> Result<PutResult, BucketError> {
        let key = self.key(name)?;
        let operation = format!("put {name}");
        let mut attributes = Attributes::new();
        if let Some(content_type) = &options.content_type {
            if content_type.chars().any(char::is_control) {
                return Err(BucketError::Invalid(format!(
                    "content type {content_type:?} holds a control character"
                )));
            }
            attributes.insert(Attribute::ContentType, content_type.clone().into());
        }
        let bytes = self.read_body(&operation, body).await?;
        let size = bytes.len() as u64;
        let put = object_store::PutOptions {
            mode: if options.if_absent {
                PutMode::Create
            } else {
                PutMode::Overwrite
            },
            attributes,
            ..Default::default()
        };
        match self
            .store()
            .put_opts(&key, PutPayload::from(bytes), put)
            .await
        {
            Ok(_) => Ok(PutResult {
                object: Object {
                    name: name.to_string(),
                    size,
                    content_type: options.content_type,
                    updated: None,
                },
                created: true,
            }),
            Err(object_store::Error::AlreadyExists { .. }) if options.if_absent => {
                // Another put wrote the name first: answer what is there.
                match self.head(name).await? {
                    Some(object) => Ok(PutResult {
                        object,
                        created: false,
                    }),
                    None => Err(self.failure(
                        &operation,
                        "the object was there when the put looked and gone when it read it; put it again",
                    )),
                }
            }
            Err(err) => Err(self.failure(&operation, err)),
        }
    }

    async fn head(&self, name: &str) -> Result<Option<Object>, BucketError> {
        let key = self.key(name)?;
        let options = GetOptions {
            head: true,
            ..Default::default()
        };
        match self.store().get_opts(&key, options).await {
            Ok(result) => Ok(Some(Self::object(name, &result.meta, &result.attributes))),
            Err(object_store::Error::NotFound { .. }) => Ok(None),
            Err(err) => Err(self.failure(&format!("head {name}"), err)),
        }
    }

    async fn get(&self, name: &str) -> Result<Reader, BucketError> {
        let key = self.key(name)?;
        let result: GetResult = match self.store().get_opts(&key, GetOptions::default()).await {
            Ok(result) => result,
            Err(object_store::Error::NotFound { .. }) => return Err(self.not_found(name)),
            Err(err) => return Err(self.failure(&format!("get {name}"), err)),
        };
        let object = Self::object(name, &result.meta, &result.attributes);
        Ok(Reader::new(
            object,
            Chunks {
                inner: result.into_stream(),
                bucket: self.name.clone(),
                name: name.to_string(),
            },
        ))
    }

    async fn delete(&self, name: &str) -> Result<(), BucketError> {
        let key = self.key(name)?;
        #[cfg(feature = "bucket-s3")]
        if matches!(self.store, Store::S3(_)) && self.head(name).await?.is_none() {
            // S3 deletes a missing object without a word.
            return Err(self.not_found(name));
        }
        match self.store().delete(&key).await {
            Ok(()) => Ok(()),
            Err(object_store::Error::NotFound { .. }) => Err(self.not_found(name)),
            Err(err) => Err(self.failure(&format!("delete {name}"), err)),
        }
    }

    async fn list(&self, options: ListOptions) -> Result<Page, BucketError> {
        let page_size = options.checked_page_size()? as usize;
        let prefix = options.prefix;
        let Some((dir, mut after)) = list_start(&prefix) else {
            return Ok(Page::default());
        };
        if let Some(token) = &options.page_token {
            let token = self.key(token)?;
            if after.as_ref().is_none_or(|after| token > *after) {
                after = Some(token);
            }
        }
        let mut stream = match &after {
            Some(after) => self.store().list_with_offset(dir.as_ref(), after),
            None => self.store().list(dir.as_ref()),
        };
        let mut objects = Vec::new();
        while objects.len() <= page_size {
            let Some(meta) = std::future::poll_fn(|cx| stream.as_mut().poll_next(cx)).await else {
                break;
            };
            let meta = meta.map_err(|err| self.failure("list", err))?;
            let name: &str = meta.location.as_ref();
            if after.as_ref().is_some_and(|after| meta.location <= *after) {
                continue;
            }
            if !name.starts_with(&prefix) {
                if name > prefix.as_str() {
                    // In name order, no later name begins with the prefix.
                    break;
                }
                continue;
            }
            objects.push(Self::object(name, &meta, &Attributes::new()));
        }
        let next_page_token = if objects.len() > page_size {
            objects.truncate(page_size);
            objects.last().map(|object| object.name.clone())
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
        let key = self.key(name)?;
        options.check()?;
        let operation = format!("sign a {} URL for {name}", options.method);
        let method = match options.method {
            SignedUrlMethod::Get => http::Method::GET,
            SignedUrlMethod::Put => http::Method::PUT,
        };
        let signed = match &self.store {
            #[cfg(feature = "bucket-s3")]
            Store::S3(store) => {
                let mut signing = object_store::signer::SignedUrlOptions::default();
                if let Some(content_type) = &options.content_type {
                    let value = http::HeaderValue::from_str(content_type).map_err(|_| {
                        BucketError::Invalid(format!(
                            "content type {content_type:?} is no header value"
                        ))
                    })?;
                    signing = signing.with_signed_header(http::header::CONTENT_TYPE, value);
                }
                store
                    .signed_url_opts(method, &key, options.expires, &signing)
                    .await
            }
            #[cfg(feature = "bucket-azure")]
            Store::Azure(store) => {
                if options.content_type.is_some() {
                    return Err(self.failure(
                        &operation,
                        "a shared access signature on Azure binds no Content-Type, so it cannot \
                         make an upload send one; sign the PUT URL without a content type",
                    ));
                }
                store.signed_url(method, &key, options.expires).await
            }
        };
        signed
            .map(String::from)
            .map_err(|err| self.failure(&operation, err))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_list_starts_at_the_prefixs_directory_before_its_partial_segment() {
        let key = |s: &str| Some(Key::parse(s).unwrap());
        assert_eq!(list_start(""), Some((None, None)));
        assert_eq!(list_start("a/b/"), Some((key("a/b"), None)));
        assert_eq!(list_start("a/bc"), Some((key("a"), key("a/b"))));
        assert_eq!(list_start("ab"), Some((None, key("a"))));
        assert_eq!(list_start("a"), Some((None, None)));
        assert_eq!(list_start("/a"), None);
        assert_eq!(list_start("a//b"), None);
    }

    #[cfg(feature = "bucket-s3")]
    #[tokio::test]
    async fn a_signed_put_url_on_s3_signs_its_content_type() {
        let connection = stackconfig::Bucket {
            name: "media".to_string(),
            provider: stackconfig::BucketProvider::S3,
            endpoint: Some("http://127.0.0.1:9000".to_string()),
            region: Some("us-east-1".to_string()),
            path_style: Some(true),
            ..stackconfig::Bucket::default()
        };
        let builder = s3_builder(&connection)
            .with_access_key_id("AKIDEXAMPLE")
            .with_secret_access_key("secret");
        let bucket = CloudBucket::s3("media", builder).unwrap();
        let url = bucket
            .signed_url(
                "products/a b.png",
                SignedUrlOptions::put(std::time::Duration::from_secs(600))
                    .with_content_type("image/png"),
            )
            .await
            .unwrap();
        assert!(
            url.starts_with("http://127.0.0.1:9000/media/products/a%20b.png?"),
            "{url}"
        );
        assert!(url.contains("X-Amz-Expires=600"), "{url}");
        assert!(
            url.contains("X-Amz-SignedHeaders=content-type%3Bhost"),
            "{url}"
        );
        assert!(!url.contains("secret"), "{url}");
        let get = bucket
            .signed_url(
                "a.png",
                SignedUrlOptions::get(std::time::Duration::from_secs(60)),
            )
            .await
            .unwrap();
        assert!(get.contains("X-Amz-SignedHeaders=host"), "{get}");
        for bad in ["/a", "a/", "a//b", "a/../b"] {
            assert!(
                matches!(bucket.head(bad).await, Err(BucketError::Invalid(_))),
                "{bad}"
            );
        }
    }
}
