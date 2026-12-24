//! A bucket in memory, whose signed URL takes one method of one object with
//! one media type, as a provider's does.

use std::collections::BTreeMap;
use std::pin::Pin;
use std::sync::{Arc, Mutex};
use std::task::{Context, Poll};
use std::time::Duration;

use async_trait::async_trait;
use serde_json::Value;
use superschematic_rules_runtime::bucket::{
    Body, Bucket, BucketError, Bytes, ListOptions, Object, Page, PutOptions, PutResult, Reader,
    SignedUrlOptions, Stream,
};

use super::audience::text;

/// A hash as an upload declares it.
pub fn sha256(bytes: &[u8]) -> String {
    aws_lc_rs::digest::digest(&aws_lc_rs::digest::SHA256, bytes)
        .as_ref()
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect()
}

#[derive(Default)]
struct Held {
    objects: BTreeMap<String, Vec<u8>>,
    /// Each URL signed: what it lets its holder do.
    signed: Vec<(String, SignedUrlOptions)>,
    /// How many times an object was read, and how many deletes to fail.
    reads: usize,
    failing: usize,
    /// Whether a read waits.
    closed: bool,
}

#[derive(Default)]
pub struct MemoryBucket {
    held: Mutex<Held>,
}

struct Once(Option<Bytes>);

impl Stream for Once {
    type Item = Result<Bytes, BucketError>;
    fn poll_next(mut self: Pin<&mut Self>, _: &mut Context<'_>) -> Poll<Option<Self::Item>> {
        Poll::Ready(self.0.take().map(Ok))
    }
}

impl MemoryBucket {
    pub fn shared() -> Arc<Self> {
        Arc::default()
    }

    fn held(&self) -> std::sync::MutexGuard<'_, Held> {
        self.held.lock().expect("the bucket")
    }

    /// What a URL is signed for.
    pub fn signed(&self, url: &str) -> (String, SignedUrlOptions) {
        let place: usize = url
            .strip_prefix("memory://files/")
            .and_then(|place| place.parse().ok())
            .unwrap_or_else(|| panic!("{url} is no URL of the bucket"));
        self.held().signed[place].clone()
    }

    /// A browser's PUT to an `upload` a begin answered.
    pub fn upload(&self, upload: &Value, bytes: &[u8]) {
        assert_eq!(upload["method"], "PUT", "{upload}");
        let (name, options) = self.signed(&text(&upload["url"]));
        assert_eq!(options.method.as_str(), "PUT");
        assert_eq!(
            options.content_type.as_deref(),
            upload["headers"]["content-type"].as_str()
        );
        assert!(options.expires <= Duration::from_secs(15 * 60));
        self.held().objects.insert(name, bytes.to_vec());
    }

    /// The bytes a URL downloads.
    pub fn download(&self, url: &str) -> Vec<u8> {
        let (name, options) = self.signed(url);
        assert_eq!(options.method.as_str(), "GET");
        assert!(options.expires <= Duration::from_secs(15 * 60));
        self.held().objects[&name].clone()
    }

    pub fn len(&self) -> usize {
        self.held().objects.len()
    }

    /// How many URLs it signed, and how many objects it was read.
    pub fn asked(&self) -> (usize, usize) {
        let held = self.held();
        (held.signed.len(), held.reads)
    }

    /// Has reads of an object wait until `open_reads`.
    pub fn hold_reads(&self) {
        self.held().closed = true;
    }

    pub fn open_reads(&self) {
        self.held().closed = false;
    }

    /// Has the next deletes fail.
    pub fn fail_deletes(&self, count: usize) {
        self.held().failing = count;
    }
}

#[async_trait]
impl Bucket for MemoryBucket {
    fn name(&self) -> &str {
        "files"
    }

    async fn put(
        &self,
        name: &str,
        body: Body,
        options: PutOptions,
    ) -> Result<PutResult, BucketError> {
        let bytes = body.as_bytes().cloned().unwrap_or_default().to_vec();
        let object = Object {
            name: name.to_owned(),
            size: bytes.len() as u64,
            content_type: options.content_type,
            updated: None,
        };
        self.held().objects.insert(name.to_owned(), bytes);
        Ok(PutResult {
            object,
            created: true,
        })
    }

    async fn head(&self, name: &str) -> Result<Option<Object>, BucketError> {
        Ok(self.held().objects.get(name).map(|bytes| Object {
            name: name.to_owned(),
            size: bytes.len() as u64,
            ..Object::default()
        }))
    }

    async fn get(&self, name: &str) -> Result<Reader, BucketError> {
        self.held().reads += 1;
        std::future::poll_fn(|cx| {
            if self.held().closed {
                cx.waker().wake_by_ref();
                Poll::Pending
            } else {
                Poll::Ready(())
            }
        })
        .await;
        let held = self.held();
        let Some(bytes) = held.objects.get(name).cloned() else {
            return Err(BucketError::NotFound {
                bucket: "files".into(),
                object: name.into(),
            });
        };
        let object = Object {
            name: name.to_owned(),
            size: bytes.len() as u64,
            ..Object::default()
        };
        Ok(Reader::new(object, Once(Some(Bytes::from(bytes)))))
    }

    async fn delete(&self, name: &str) -> Result<(), BucketError> {
        let mut held = self.held();
        if held.failing > 0 {
            held.failing -= 1;
            return Err(BucketError::Invalid("the bucket is away".into()));
        }
        match held.objects.remove(name) {
            Some(_) => Ok(()),
            None => Err(BucketError::NotFound {
                bucket: "files".into(),
                object: name.into(),
            }),
        }
    }

    async fn list(&self, _options: ListOptions) -> Result<Page, BucketError> {
        Ok(Page::default())
    }

    async fn signed_url(
        &self,
        name: &str,
        options: SignedUrlOptions,
    ) -> Result<String, BucketError> {
        let mut held = self.held();
        held.signed.push((name.to_owned(), options));
        Ok(format!("memory://files/{}", held.signed.len() - 1))
    }
}
