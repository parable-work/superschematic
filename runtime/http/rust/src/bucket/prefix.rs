//! A bucket under a prefix (#1088): the view of a bucket whose connection
//! sets `<field>_PREFIX`, which adds the prefix to every name it is given
//! and strips it from every name it answers, so an implementation reads
//! and writes `products/a.png` while the provider holds
//! `<prefix>products/a.png`. A name that would leave the prefix, with a
//! `..` segment, an empty segment or a leading slash, is refused before
//! the provider is asked anything.

use std::fmt;
use std::sync::Arc;

use async_trait::async_trait;

use super::{
    check_tenant_key, Body, Bucket, BucketError, ListOptions, Object, Page, PutOptions, PutResult,
    Reader, SignedUrlOptions, MAX_NAME_BYTES,
};

/// A bucket's objects under one prefix.
pub struct PrefixBucket {
    inner: Arc<dyn Bucket>,
    prefix: String,
}

impl PrefixBucket {
    /// The objects of `inner` whose names begin with `prefix`, which ends
    /// with a slash, as a connection's prefix does.
    ///
    /// # Errors
    ///
    /// [`BucketError::InvalidName`] for a prefix that is not slash-separated
    /// segments ending with a slash.
    pub fn new(inner: Arc<dyn Bucket>, prefix: impl Into<String>) -> Result<Self, BucketError> {
        let prefix = prefix.into();
        if !prefix.ends_with('/') || prefix.len() < 2 {
            return Err(BucketError::InvalidName(format!(
                "a bucket's prefix is {prefix:?}; want segments ending with a slash"
            )));
        }
        check_tenant_key(&prefix, false, true)?;
        if prefix.split('/').any(|segment| segment == ".") {
            return Err(BucketError::InvalidName(
                "a bucket's prefix must not contain '.' path segments".to_string(),
            ));
        }
        Ok(Self { inner, prefix })
    }

    /// The prefix every name of the provider's begins with.
    pub fn prefix(&self) -> &str {
        &self.prefix
    }

    /// The bucket under the prefix.
    pub fn inner(&self) -> &Arc<dyn Bucket> {
        &self.inner
    }

    fn key(&self, name: &str) -> Result<String, BucketError> {
        check_tenant_key(name, false, false)?;
        if name.split('/').any(|segment| segment == ".") {
            return Err(BucketError::InvalidName(
                "object name must not contain '.' path segments".to_string(),
            ));
        }
        self.within(name)
    }

    fn within(&self, name: &str) -> Result<String, BucketError> {
        let full = format!("{}{name}", self.prefix);
        if full.len() > MAX_NAME_BYTES {
            return Err(BucketError::InvalidName(format!(
                "object name {name:?} is {} bytes under the bucket's prefix; at most \
                 {MAX_NAME_BYTES}",
                full.len()
            )));
        }
        Ok(full)
    }

    fn strip(&self, mut object: Object) -> Object {
        if let Some(stripped) = object.name.strip_prefix(&self.prefix) {
            object.name = stripped.to_string();
        }
        object
    }

    fn map_error(&self, err: BucketError) -> BucketError {
        match err {
            BucketError::NotFound { bucket, object } => BucketError::NotFound {
                bucket,
                object: object
                    .strip_prefix(&self.prefix)
                    .unwrap_or(&object)
                    .to_string(),
            },
            other => other,
        }
    }
}

impl fmt::Debug for PrefixBucket {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("PrefixBucket")
            .field("bucket", &self.inner.name())
            .field("prefix", &self.prefix)
            .finish()
    }
}

#[async_trait]
impl Bucket for PrefixBucket {
    fn name(&self) -> &str {
        self.inner.name()
    }

    async fn put(
        &self,
        name: &str,
        body: Body,
        options: PutOptions,
    ) -> Result<PutResult, BucketError> {
        let key = self.key(name)?;
        let mut put = self
            .inner
            .put(&key, body, options)
            .await
            .map_err(|err| self.map_error(err))?;
        put.object = self.strip(put.object);
        Ok(put)
    }

    async fn head(&self, name: &str) -> Result<Option<Object>, BucketError> {
        let key = self.key(name)?;
        let object = self
            .inner
            .head(&key)
            .await
            .map_err(|err| self.map_error(err))?;
        Ok(object.map(|object| self.strip(object)))
    }

    async fn get(&self, name: &str) -> Result<Reader, BucketError> {
        let key = self.key(name)?;
        let mut reader = self
            .inner
            .get(&key)
            .await
            .map_err(|err| self.map_error(err))?;
        reader.object = self.strip(reader.object);
        Ok(reader)
    }

    async fn delete(&self, name: &str) -> Result<(), BucketError> {
        let key = self.key(name)?;
        self.inner
            .delete(&key)
            .await
            .map_err(|err| self.map_error(err))
    }

    async fn list(&self, options: ListOptions) -> Result<Page, BucketError> {
        check_tenant_key(&options.prefix, true, true)?;
        let prefix = self.within(&options.prefix)?;
        // A page token is a name the provider answered, which the prefix
        // begins: it goes back as the provider gave it.
        let page = self
            .inner
            .list(ListOptions {
                prefix,
                page_token: options.page_token,
                page_size: options.page_size,
            })
            .await
            .map_err(|err| self.map_error(err))?;
        Ok(Page {
            objects: page
                .objects
                .into_iter()
                .filter(|object| object.name.starts_with(&self.prefix))
                .map(|object| self.strip(object))
                .collect(),
            next_page_token: page.next_page_token,
        })
    }

    async fn signed_url(
        &self,
        name: &str,
        options: SignedUrlOptions,
    ) -> Result<String, BucketError> {
        let key = self.key(name)?;
        self.inner
            .signed_url(&key, options)
            .await
            .map_err(|err| self.map_error(err))
    }
}

#[cfg(test)]
mod tests {
    use std::time::Duration;

    use super::super::InMemoryBucket;
    use super::*;

    #[tokio::test]
    async fn a_prefix_scopes_every_operation_and_strips_itself_from_names() {
        let raw = InMemoryBucket::new("media");
        raw.put("other/x", Body::from("x"), PutOptions::default())
            .await
            .unwrap();
        let bucket = PrefixBucket::new(Arc::new(raw.clone()), "shop/a/").unwrap();
        let put = bucket
            .put(
                "products/1.png",
                Body::from("png"),
                PutOptions::content_type("image/png"),
            )
            .await
            .unwrap();
        assert_eq!(put.object.name, "products/1.png");
        assert!(put.created);
        bucket
            .put("products/2.png", Body::from("2"), PutOptions::default())
            .await
            .unwrap();
        assert_eq!(
            raw.raw_names(),
            ["other/x", "shop/a/products/1.png", "shop/a/products/2.png"]
        );
        assert_eq!(
            bucket.head("products/1.png").await.unwrap().unwrap().name,
            "products/1.png"
        );
        let reader = bucket.get("products/1.png").await.unwrap();
        assert_eq!(reader.object.name, "products/1.png");
        assert_eq!(reader.bytes().await.unwrap(), b"png");

        let first = bucket
            .list(ListOptions {
                page_size: Some(1),
                ..ListOptions::prefix("products/")
            })
            .await
            .unwrap();
        assert_eq!(first.objects.len(), 1);
        assert_eq!(first.objects[0].name, "products/1.png");
        let second = bucket
            .list(ListOptions {
                page_token: first.next_page_token,
                page_size: Some(1),
                ..ListOptions::prefix("products/")
            })
            .await
            .unwrap();
        assert_eq!(second.objects[0].name, "products/2.png");
        assert_eq!(second.next_page_token, None);
        let all = bucket.list(ListOptions::default()).await.unwrap();
        assert_eq!(all.objects.len(), 2);

        let missing = bucket.delete("products/3.png").await.unwrap_err();
        assert_eq!(
            missing,
            BucketError::NotFound {
                bucket: "media".to_string(),
                object: "products/3.png".to_string(),
            }
        );
        bucket.delete("products/2.png").await.unwrap();
        let url = bucket
            .signed_url(
                "products/1.png",
                SignedUrlOptions::get(Duration::from_secs(60)),
            )
            .await
            .unwrap();
        assert!(url.contains("/media/shop/a/products/1.png?"), "{url}");
    }

    #[tokio::test]
    async fn a_name_that_would_leave_the_prefix_is_refused() {
        let raw = InMemoryBucket::new("media");
        let bucket = PrefixBucket::new(Arc::new(raw.clone()), "shop/").unwrap();
        for bad in ["../x", "a/../../x", "/x", "a//b", "./x", "a\\b", "a/"] {
            let err = bucket
                .put(bad, Body::from("x"), PutOptions::default())
                .await
                .unwrap_err();
            assert!(matches!(err, BucketError::InvalidName(_)), "{bad}: {err}");
            assert!(bucket.head(bad).await.is_err(), "{bad}");
            assert!(bucket
                .signed_url(bad, SignedUrlOptions::get(Duration::from_secs(1)))
                .await
                .is_err());
        }
        assert!(bucket.list(ListOptions::prefix("../")).await.is_err());
        assert!(raw.raw_names().is_empty());
        for bad in ["shop", "/shop/", "a/../", "", "./"] {
            assert!(
                PrefixBucket::new(Arc::new(raw.clone()), bad).is_err(),
                "{bad:?}"
            );
        }
    }
}
