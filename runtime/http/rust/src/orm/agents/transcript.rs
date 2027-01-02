//! Immutable transcript objects shared by agent runtimes. A head is either
//! a legacy array/archive, or a live segment pointing at its predecessor.
//! Read backwards without listing the bucket, then replay forwards.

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

pub(super) async fn read(
    store: &dyn TranscriptStore,
    id: &str,
    head: &str,
) -> Result<Value, AgentsError> {
    let directory = live_prefix(head, id);
    let mut key = head.to_owned();
    let mut seen = HashSet::new();
    let mut segments = Vec::new();
    loop {
        if !seen.insert(key.clone()) {
            return Err(invalid());
        }
        let text = store
            .get(&key)
            .await?
            .ok_or_else(|| AgentsError::failed("missing transcript object"))?;
        let mut object: Value = serde_json::from_str(&text).map_err(|_| invalid())?;
        if segments.is_empty() && object.is_array() {
            return Ok(object);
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
    Ok(Value::Array(fold(segments)))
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
        assert_eq!(read(&store, "a/b", "archive").await.unwrap(), complete);
        let mut entries = read(&store, "a/b", &key(4)).await.unwrap();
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
}
