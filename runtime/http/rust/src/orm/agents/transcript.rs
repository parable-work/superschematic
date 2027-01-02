//! Immutable transcript objects shared by agent runtimes. A head is either
//! a legacy array/archive, or a live segment pointing at its predecessor.
//! Read backwards without listing the bucket, then replay forwards.

mod media;
mod storage;

pub(super) use media::TranscriptBucket;
pub(super) use storage::Edit;

use super::{AgentsError, TranscriptStore};
use crate::mcp::canonical_json;
use crate::path::percent_decode;
use serde_json::Value;
use std::collections::{HashMap, HashSet};

// Verify the encoded run component once, then require the same literal
// directory on every link. Never decode object keys when fetching them.
fn live_prefix<'a>(head: &'a str, id: &str) -> Option<&'a str> {
    let prefix = head.get(..=head.rfind('/')?)?;
    let component = prefix.strip_prefix("agent-runs/")?.strip_suffix("/live/")?;
    if !component
        .bytes()
        .all(|b| b.is_ascii_alphanumeric() || b"-_.!~*'()%".contains(&b))
    {
        return None;
    }
    (percent_decode(component)?.as_str() == id).then_some(prefix)
}

fn live_key(key: &str, prefix: &str) -> bool {
    key.strip_prefix(prefix)
        .and_then(|name| name.strip_suffix(".json"))
        .is_some_and(|id| {
            id.len() == 36
                && id
                    .bytes()
                    .all(|c| c.is_ascii_digit() || (b'a'..=b'f').contains(&c) || c == b'-')
        })
}

// encodeURIComponent, as used by TypeScript's transcript writer.
fn root(id: &str) -> String {
    use std::fmt::Write as _;
    let mut key = "agent-runs/".to_owned();
    for byte in id.bytes() {
        if byte.is_ascii_alphanumeric() || b"-_.!~*'()".contains(&byte) {
            key.push(char::from(byte));
        } else {
            let _ = write!(key, "%{byte:02X}");
        }
    }
    key
}

fn live(id: &str, key: &str) -> bool {
    live_prefix(key, id).is_some_and(|prefix| live_key(key, prefix))
}

struct History {
    entries: Vec<Value>,
    keys: Vec<String>,
}

#[derive(Clone)]
struct Change {
    entries: Vec<Value>,
    post: bool,
}

/// Match a post to the last running call, optionally narrowed by ref.
/// Keep both indexes so a long series of interleaved calls needs no rescans.
fn fold(segments: Vec<Change>) -> Vec<Value> {
    let mut entries: Vec<Value> = Vec::new();
    let mut running: HashMap<(String, Option<String>), Vec<usize>> = HashMap::new();
    let mut approvals = HashSet::new();
    for change in segments.into_iter().rev() {
        'entry: for entry in change.entries {
            if entry["kind"] == "call" {
                let tool = entry["tool"].as_str().unwrap_or_default().to_owned();
                let reference = entry["ref"]
                    .as_str()
                    .filter(|s| !s.is_empty())
                    .map(str::to_owned);
                let key = (tool.clone(), reference);
                if change.post {
                    if let Some(stack) = running.get_mut(&key) {
                        while let Some(index) = stack.pop() {
                            if entries[index]["outcome"] == "running" {
                                entries[index]["outcome"] = entry["outcome"].clone();
                                continue 'entry;
                            }
                        }
                    }
                }
                if entry["outcome"] == "running" {
                    if key.1.is_some() {
                        running.entry((tool, None)).or_default().push(entries.len());
                    }
                    running.entry(key).or_default().push(entries.len());
                } else if entry["outcome"] == "approval_required" {
                    let args = key.1.is_none().then(|| canonical_json(&entry["args"]));
                    if !approvals.insert((key, args)) {
                        continue;
                    }
                }
            }
            entries.push(entry);
        }
    }
    entries
}

fn invalid() -> AgentsError {
    AgentsError::failed("invalid transcript segment")
}

enum Purpose {
    Load,
    Prune,
}

async fn read(store: &dyn TranscriptStore, id: &str, head: &str) -> Result<History, AgentsError> {
    traverse(store, id, head, Purpose::Load).await
}

async fn traverse(
    store: &dyn TranscriptStore,
    id: &str,
    head: &str,
    purpose: Purpose,
) -> Result<History, AgentsError> {
    let directory = live_prefix(head, id);
    let mut key = head.to_owned();
    let mut seen = HashSet::new();
    let mut segments = Vec::new();
    let mut keys = Vec::new();
    loop {
        if !seen.insert(key.clone()) {
            return Err(invalid());
        }
        let Some(text) = store.get(&key).await? else {
            // Pruning starts with the oldest segment. A retry can reach an
            // already deleted predecessor, or a head deleted before the DB
            // stamp succeeded. Never return this partial history to readers.
            if matches!(purpose, Purpose::Prune) {
                break;
            }
            return Err(AgentsError::failed("missing transcript object"));
        };
        let mut object: Value = serde_json::from_str(&text).map_err(|_| invalid())?;
        keys.push(key.clone());
        if let Value::Array(entries) = object {
            if !segments.is_empty() {
                return Err(invalid());
            }
            return Ok(History { entries, keys });
        }
        let prefix = directory.ok_or_else(invalid)?;
        if !live_key(&key, prefix) || object["version"] != 1 {
            return Err(invalid());
        }
        let Value::Array(entries) = object["entries"].take() else {
            return Err(invalid());
        };
        let post = match object.get("post") {
            None => false,
            Some(Value::Bool(true)) if entries.len() == 1 && entries[0]["kind"] == "call" => true,
            _ => return Err(invalid()),
        };
        segments.push(Change { entries, post });
        match object.get("previous") {
            Some(Value::String(previous)) if live_key(previous, prefix) => key = previous.clone(),
            Some(Value::Null) => break,
            _ => return Err(invalid()),
        }
    }
    Ok(History {
        entries: fold(segments),
        keys,
    })
}

pub(super) async fn prune(
    store: &dyn TranscriptStore,
    id: &str,
    object: &str,
) -> Result<(), AgentsError> {
    let history = traverse(store, id, object, Purpose::Prune).await?;
    // Retain the references until their media is gone, and the newest
    // segment until all its predecessors are gone. Both steps can retry.
    for key in media::owned_keys(id, &history.entries) {
        store.delete(key).await?;
    }
    for key in history.keys.into_iter().rev() {
        store.delete(&key).await?;
    }
    Ok(())
}

/// The Go and Rust public entries have a text content field. Keep the
/// structured TypeScript blocks available as JSON in that field.
pub(super) fn text_blocks(entries: &mut Value) {
    if let Some(list) = entries.as_array_mut() {
        for entry in list {
            if entry["content"].is_array() {
                entry["content"] = Value::String(entry["content"].to_string());
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::BoxError;
    use async_trait::async_trait;
    use serde_json::json;

    struct Bucket(HashMap<String, Value>);

    #[async_trait]
    impl TranscriptStore for Bucket {
        async fn get(&self, key: &str) -> Result<Option<String>, BoxError> {
            Ok(self.0.get(key).map(Value::to_string))
        }

        async fn put(&self, _: &str, _: String) -> Result<(), BoxError> {
            panic!("unexpected put")
        }

        async fn delete(&self, _: &str) -> Result<(), BoxError> {
            panic!("unexpected delete")
        }
    }

    fn key(i: u32) -> String {
        format!("agent-runs/a%2Fb/live/00000000-0000-4000-a000-{i:012}.json")
    }

    #[tokio::test]
    async fn reads_legacy_arrays_and_folds_interleaved_typescript_segments() {
        let complete = json!([{"kind":"task","content":"test"}]);
        let store = Bucket(HashMap::from([
            ("archive".to_owned(), complete.clone()),
            (
                key(1),
                json!({"version":1,"previous":null,"entries":[
                    {"kind":"call","tool":"a","ref":"one","outcome":"running","args":{"x":1}},
                    {"kind":"call","tool":"a","ref":"two","outcome":"running"},
                    {"kind":"call","tool":"b","outcome":"approval_required","args":{"x":1,"y":2}},
                    {"kind":"message","content":[{"type":"text","text":"mixed"}]}
                ]}),
            ),
            (
                key(2),
                json!({"version":1,"previous":key(1),"post":true,
                "entries":[{"kind":"call","tool":"a","ref":"two","outcome":"ok"}]}),
            ),
            (
                key(3),
                json!({"version":1,"previous":key(2),"post":true,
                "entries":[{"kind":"call","tool":"a","outcome":"failed"}]}),
            ),
            (
                key(4),
                json!({"version":1,"previous":key(3),"entries":[
                    {"kind":"call","tool":"b","outcome":"approval_required","args":{"y":2,"x":1}},
                    {"kind":"call","tool":"b","ref":"r","outcome":"approval_required"}
                ]}),
            ),
        ]));
        assert_eq!(
            Value::Array(read(&store, "a/b", "archive").await.unwrap().entries),
            complete
        );
        let mut entries = Value::Array(read(&store, "a/b", &key(4)).await.unwrap().entries);
        text_blocks(&mut entries);
        let rows: Vec<super::super::TranscriptEntry> = serde_json::from_value(entries).unwrap();
        assert_eq!(rows.len(), 5);
        assert_eq!(rows[0].outcome.as_deref(), Some("failed"));
        assert_eq!(rows[0].args, Some(json!({"x":1})));
        assert_eq!(rows[1].outcome.as_deref(), Some("ok"));
        assert!(rows[3].content.as_ref().unwrap().contains("mixed"));
        assert_eq!(rows[4].r#ref.as_deref(), Some("r"));
    }

    #[tokio::test]
    async fn rejects_cross_run_missing_malformed_and_cyclic_segments() {
        let mut store = Bucket(HashMap::new());
        for previous in [
            key(1),
            key(2),
            key(2).replace("a%2Fb", "a/b"),
            "archive".into(),
        ] {
            store.0.insert(
                key(1),
                json!({"version":1,"previous":previous,"entries":[]}),
            );
            assert!(read(&store, "a/b", &key(1)).await.is_err());
        }
        store.0.insert(
            key(1),
            json!({"version":1,"previous":null,"post":true,"entries":[]}),
        );
        assert!(read(&store, "a/b", &key(1)).await.is_err());
    }

    #[tokio::test]
    async fn prune_retries_an_interrupted_chain_without_allowing_partial_reads() {
        use std::sync::{
            atomic::{AtomicBool, Ordering},
            Mutex,
        };

        struct Interrupted {
            objects: Mutex<HashMap<String, Value>>,
            fail_once: AtomicBool,
        }

        #[async_trait]
        impl TranscriptStore for Interrupted {
            async fn get(&self, key: &str) -> Result<Option<String>, BoxError> {
                Ok(self.objects.lock().unwrap().get(key).map(Value::to_string))
            }

            async fn put(&self, _: &str, _: String) -> Result<(), BoxError> {
                panic!("unexpected put")
            }

            async fn delete(&self, name: &str) -> Result<(), BoxError> {
                if name == key(2) && self.fail_once.swap(false, Ordering::SeqCst) {
                    return Err("interrupted".into());
                }
                self.objects.lock().unwrap().remove(name);
                Ok(())
            }
        }

        let image = "agent-runs/a%2Fb/media/00000000-0000-4000-a000-000000000001.png";
        let store = Interrupted {
            objects: Mutex::new(HashMap::from([
                (image.into(), Value::Null),
                (
                    key(1),
                    json!({"version":1,"previous":null,"entries":[
                        {"kind":"message","content":[{"type":"document_ref","objectKey":image,"mediaType":"image/png"}]}
                    ]}),
                ),
                (key(2), json!({"version":1,"previous":key(1),"entries":[]})),
                (key(3), json!({"version":1,"previous":key(2),"entries":[]})),
            ])),
            fail_once: AtomicBool::new(true),
        };
        assert!(prune(&store, "a/b", &key(3)).await.is_err());
        assert!(!store.objects.lock().unwrap().contains_key(image));
        assert!(!store.objects.lock().unwrap().contains_key(&key(1)));
        assert!(store.objects.lock().unwrap().contains_key(&key(2)));
        assert!(read(&store, "a/b", &key(3)).await.is_err());
        prune(&store, "a/b", &key(3)).await.unwrap();
        assert!(store.objects.lock().unwrap().is_empty());
        // A crash after the final delete and before the row stamp also retries.
        prune(&store, "a/b", &key(3)).await.unwrap();
        assert!(read(&store, "a/b", &key(3)).await.is_err());
    }

    #[test]
    fn prune_only_recognizes_our_canonical_media_names_in_content_blocks() {
        let own = "agent-runs/a%2Fb/media/00000000-0000-4000-a000-000000000001.png";
        let reference =
            |key: &str| json!({"type":"document_ref","objectKey":key,"mediaType":"image/png"});
        let entries = [json!({"kind":"message","content":[
            reference(own),
            reference(own),
            reference(&own.replace("a%2Fb","other")),
            reference(&own.replace("a%2Fb","a/b")),
            reference(&own.replace("/media/","/media/../")),
            reference(&own.replace(".png",".json")),
            reference(&own.replace("-4000-","-1000-")),
            reference("agent-runs/a%2Fb/media/account.png"),
            {"type":"text","objectKey":own.replace("1.png","2.png"),"mediaType":"image/png"},
        ]})];
        assert_eq!(media::owned_keys("a/b", &entries), [own]);
    }
}
