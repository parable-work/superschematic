//! Keep the current turn's multimodal input intact for its provider.
//! Only compact references and text enter the persistent replay history.

use std::sync::Arc;

use async_trait::async_trait;
use base64::engine::general_purpose::{STANDARD, STANDARD_NO_PAD};
use base64::Engine as _;
use serde_json::{json, Value};
use uuid::Uuid;

use super::{root, TranscriptStore};
use crate::bucket::{Body, Bucket, BucketError, PutOptions};
use crate::orm::Values;
use crate::BoxError;

pub(in crate::orm::agents) struct TranscriptBucket(pub Arc<dyn Bucket>);

#[async_trait]
impl TranscriptStore for TranscriptBucket {
    async fn put(&self, name: &str, body: String) -> Result<(), BoxError> {
        self.put_bytes(name, body.into_bytes(), "application/json")
            .await
    }

    async fn get(&self, name: &str) -> Result<Option<String>, BoxError> {
        match self.0.get(name).await {
            Ok(reader) => Ok(Some(String::from_utf8(reader.bytes().await?)?)),
            Err(BucketError::NotFound { .. }) => Ok(None),
            Err(e) => Err(e.into()),
        }
    }

    async fn delete(&self, name: &str) -> Result<(), BoxError> {
        match self.0.delete(name).await {
            Ok(()) | Err(BucketError::NotFound { .. }) => Ok(()),
            Err(e) => Err(e.into()),
        }
    }

    async fn put_bytes(&self, name: &str, body: Vec<u8>, media_type: &str) -> Result<(), BoxError> {
        self.0
            .put(name, Body::full(body), PutOptions::content_type(media_type))
            .await?;
        Ok(())
    }
}

fn extension(media_type: &str) -> &'static str {
    let mime = media_type.split(';').next().unwrap_or_default();
    match mime.trim().to_ascii_lowercase().as_str() {
        "image/jpeg" | "image/jpg" => "jpg",
        "image/png" => "png",
        "image/webp" => "webp",
        "image/gif" => "gif",
        "application/pdf" => "pdf",
        _ => "bin",
    }
}

/// Store the TypeScript wire form, accepting both its content arrays and
/// the Rust provider's separate blocks member. A text-only store or a bad
/// attachment still gets metadata, but never raw data or a dangling key.
pub(super) async fn compact(
    entry: &mut Values,
    store: Option<&dyn TranscriptStore>,
    run: &str,
    pending: &mut Vec<String>,
) {
    if let Some(Value::Array(mut blocks)) = entry.remove("blocks") {
        if !blocks.is_empty() {
            if let Some(text) = entry
                .get("content")
                .and_then(Value::as_str)
                .filter(|s| !s.is_empty())
            {
                blocks.insert(0, json!({"type":"text","text":text}));
            }
            entry.insert("content".into(), Value::Array(blocks));
        }
    }
    let Some(blocks) = entry.get_mut("content").and_then(Value::as_array_mut) else {
        return;
    };
    for block in blocks {
        let name = match block["type"].as_str() {
            Some("image") => "image",
            Some("document") => block["title"].as_str().unwrap_or("document.pdf"),
            _ => continue,
        };
        let media_type = block["mediaType"]
            .as_str()
            .unwrap_or("application/octet-stream");
        let data: String = block["dataBase64"]
            .as_str()
            .unwrap_or_default()
            .chars()
            .filter(|c| !c.is_whitespace())
            .collect();
        let padding = if data.ends_with("==") {
            2
        } else {
            usize::from(data.ends_with('='))
        };
        let bytes = (data.len().saturating_mul(3) / 4).saturating_sub(padding);
        let mut reference = json!({
            "type":"document_ref", "name":name, "mediaType":media_type, "bytes":bytes,
        });
        if let Some(store) = store.filter(|_| block["dataBase64"].is_string()) {
            let decoder = if data.ends_with('=') {
                &STANDARD
            } else {
                &STANDARD_NO_PAD
            };
            if let Ok(body) = decoder.decode(&data) {
                let object = format!(
                    "{}/media/{}.{}",
                    root(run),
                    Uuid::new_v4(),
                    extension(media_type)
                );
                if store.put_bytes(&object, body, media_type).await.is_ok() {
                    reference["objectKey"] = json!(object);
                    pending.push(object);
                }
            }
        }
        *block = reference;
    }
}

/// Only the dedicated run prefix and the canonical names minted by
/// compact are ours. A document_ref can also point at a caller's file.
pub(super) fn owned_keys<'a>(run: &str, entries: &'a [Value]) -> Vec<&'a str> {
    let prefix = format!("{}/media/", root(run));
    let mut seen = std::collections::HashSet::new();
    entries
        .iter()
        .filter_map(|entry| entry["content"].as_array())
        .flatten()
        .filter(|block| block["type"] == "document_ref")
        .filter_map(|block| {
            let key = block["objectKey"].as_str()?;
            let (id, ext) = key.strip_prefix(&prefix)?.split_once('.')?;
            let uuid = Uuid::try_parse(id).ok()?;
            (uuid.get_version_num() == 4
                && uuid.get_variant() == uuid::Variant::RFC4122
                && uuid.to_string() == id
                && extension(block["mediaType"].as_str()?) == ext
                && seen.insert(key))
            .then_some(key)
        })
        .collect()
}
