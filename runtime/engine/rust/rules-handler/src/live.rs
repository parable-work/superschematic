//! Resolved live versions for the in-process host loop. No caller, row,
//! policy decision or pending read is part of a prepared schema.

use std::sync::{Arc, Mutex};

use serde_json::Value;
use superschematic_rules::{Core, Refusal};

use crate::handler::Live;
use crate::{Declarations, Handler, Reading, Version};

/// An immutable answer to the handler's live read. Preserve a bad document
/// as a handler refusal, just as when the host gives it the versions.
#[derive(Clone, Debug)]
pub struct PreparedLive(pub(crate) Result<Arc<Live>, Refusal>);

/// One entry per host (development) or published snapshot (runtime).
/// A fresh snapshot discards its cache, including when only a borrowed
/// table, the model hash or the publication time changed.
#[derive(Default)]
pub struct LiveCache(Mutex<Option<Entry>>);

impl std::fmt::Debug for LiveCache {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("LiveCache").finish_non_exhaustive()
    }
}

struct Entry {
    core: Arc<Core>,
    declarations: Arc<Declarations>,
    reading: Reading,
    namespace: String,
    versions: Arc<[Version]>,
    prepared: PreparedLive,
}

impl LiveCache {
    /// Resolve `versions` once for the handler that reads them. Only the
    /// host that owns its core and declarations can reuse the result.
    pub fn prepare(
        &self,
        handler: &Handler<'_>,
        core: &Arc<Core>,
        declarations: &Arc<Declarations>,
        namespace: &str,
        versions: Arc<[Version]>,
    ) -> Option<PreparedLive> {
        if !std::ptr::eq(handler.core(), core.as_ref())
            || !std::ptr::eq(handler.declarations(), declarations.as_ref())
        {
            return None;
        }
        let mut last = self
            .0
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        if let Some(entry) = last.as_ref() {
            if Arc::ptr_eq(&entry.core, core)
                && Arc::ptr_eq(&entry.declarations, declarations)
                && entry.reading == handler.reading()
                && entry.namespace == namespace
                && (Arc::ptr_eq(&entry.versions, &versions)
                    || same_versions(&entry.versions, &versions))
            {
                return Some(entry.prepared.clone());
            }
        }
        let prepared = handler.prepare_live(&versions);
        *last = Some(Entry {
            core: core.clone(),
            declarations: declarations.clone(),
            reading: handler.reading(),
            namespace: namespace.to_owned(),
            versions,
            prepared: prepared.clone(),
        });
        Some(prepared)
    }
}

// A development store reads its current versions in each transaction.
// Compare the complete answer, even for a restored database that reused
// numbers. JSON object equality ignores order, which the reader preserves.
fn same_versions(a: &[Version], b: &[Version]) -> bool {
    a.len() == b.len()
        && a.iter().zip(b).all(|(a, b)| {
            a.type_name == b.type_name
                && a.version == b.version
                && a.borrowed == b.borrowed
                && a.audience == b.audience
                && (Arc::ptr_eq(&a.document, &b.document) || same_value(&a.document, &b.document))
        })
}

fn same_value(a: &Value, b: &Value) -> bool {
    match (a, b) {
        (Value::Object(a), Value::Object(b)) => {
            a.len() == b.len()
                && a.iter()
                    .zip(b)
                    .all(|((ka, va), (kb, vb))| ka == kb && same_value(va, vb))
        }
        (Value::Array(a), Value::Array(b)) => {
            a.len() == b.len() && a.iter().zip(b).all(|(a, b)| same_value(a, b))
        }
        _ => a == b,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::document::LIVE_READS;
    use crate::{
        serve, Context, HandlerStep, MemoryStore, Policy, Request, Store, StoreAnswer,
        StoreAnswers, StoreRead, StoreWrite, Unit,
    };
    use serde_json::json;
    use superschematic_rules::Caller;

    fn version(name: &str) -> Version {
        Version {
            type_name: name.to_owned(),
            version: 1,
            document: Arc::new(json!({"name":name,"fields":[
                {"name":"title","typeRef":{"name":"string"},"unique":true}
            ]})),
            borrowed: None,
            audience: None,
        }
    }

    #[test]
    fn only_an_identical_live_answer_can_reuse_the_models() {
        let core = Arc::new(superschematic_rules_behaviors::core());
        let declarations = Arc::new(Declarations::ported());
        let cache = LiveCache::default();
        let handler = Handler::cached(&core, &declarations, &cache);
        let resolve = |ns, version| {
            handler
                .prepare_versions(ns, vec![version])
                .0
                .expect("valid schema")
        };
        let mut current = version("Page");
        let first = resolve("one", current.clone());
        assert!(Arc::ptr_eq(
            &first.models["Page"].document,
            &current.document
        ));

        // Wire format is unchanged, including for hosts with a JSON boundary.
        let answer = StoreAnswer::Live(vec![current.clone()]);
        let json = serde_json::to_value(&answer).unwrap();
        assert_eq!(
            json["live"][0],
            json!({"type":"Page","version":1,"document":current.document})
        );
        let StoreAnswer::Live(versions) = serde_json::from_value(json).unwrap() else {
            panic!("live versions")
        };
        let again = handler.prepare_versions("one", versions).0.unwrap();
        assert!(Arc::ptr_eq(&first, &again));

        let other = resolve("two", current.clone());
        assert!(!Arc::ptr_eq(&first, &other));
        current.version += 1;
        let published = resolve("two", current.clone());
        assert_eq!(published.versions["Page"], 2);
        assert_eq!(first.versions["Page"], 1);
        Arc::make_mut(&mut current.document)["fields"][0]["name"] = json!("heading");
        let restored = resolve("two", current.clone());
        assert!(restored.models["Page"].field("heading").is_some());
        current.borrowed = Some("shared".into());
        let borrowed = resolve("two", current.clone());
        assert!(borrowed.published("Page").is_err());
        current.audience = Some(crate::audience::Moved {
            public: true,
            links: false,
            members: false,
            unwritten: Default::default(),
        });
        let moved = resolve("two", current.clone());
        assert!(!Arc::ptr_eq(&borrowed, &moved));
        let queries = handler
            .clone()
            .with_reading(Reading::Queries)
            .prepare_versions("two", vec![current.clone()])
            .0
            .unwrap();
        assert!(!Arc::ptr_eq(&moved, &queries));
        let changed = Arc::new(Declarations::ported());
        let changed = Handler::cached(&core, &changed, &cache)
            .with_reading(Reading::Queries)
            .prepare_versions("two", vec![current])
            .0
            .unwrap();
        assert!(!Arc::ptr_eq(&queries, &changed));
    }

    #[test]
    fn pure_runs_use_only_their_answers_and_resolve_uuid_keys_once() {
        let core = Arc::new(superschematic_rules_behaviors::core());
        let declarations = Arc::new(Declarations::ported());
        let cache = LiveCache::default();
        let handler = Handler::cached(&core, &declarations, &cache);
        let context = Context::new(Caller::new("owner", ["edit"]), 1, "get", 1);
        let id = "00000000-0000-4000-8000-000000000001";
        let update = Request::Update {
            type_name: "Page".into(),
            id: id.into(),
            patch: Default::default(),
            preconditions: Default::default(),
            expected_version: None,
        };
        let mut answers = StoreAnswers::new();
        let mut current = version("Page");
        for uuid in [true, false] {
            if !uuid {
                Arc::make_mut(&mut current.document)["fields"][0] =
                    json!({"name":"id","typeRef":{"name":"string"},"key":true});
            }
            answers.answer(StoreRead::Live, StoreAnswer::Live(vec![current.clone()]));
            LIVE_READS.set(0);
            let HandlerStep::Read(reads) = handler.run(&update, &context, &answers) else {
                panic!("expected the row read");
            };
            assert_eq!(LIVE_READS.get(), 1);
            let [StoreRead::Row { id: asked, .. }] = reads.as_slice() else {
                panic!("expected the row read, got {reads:?}");
            };
            assert_eq!(asked == id, !uuid);
        }
        assert!(cache.0.lock().unwrap().is_none());
    }

    #[test]
    fn batch_and_read_rounds_parse_each_document_once_and_reuse_only_schema() {
        let core = Arc::new(superschematic_rules_behaviors::core());
        let declarations = Arc::new(Declarations::ported());
        let cache = LiveCache::default();
        let handler = Handler::cached(&core, &declarations, &cache);
        let mut store = MemoryStore::new();
        let names = ["Page", "Note", "Chapter", "Book"];
        let writes = names
            .iter()
            .map(|name| StoreWrite::PutVersion {
                type_name: name.to_string(),
                document: (*version(name).document).clone(),
                version: 1,
            })
            .collect();
        store.begin().unwrap();
        assert!(store.apply(&Unit::of(writes)).unwrap());
        store.commit().unwrap();
        let context = Context::new(Caller::new("owner", ["edit"]), 1, "first", 1);
        let batch = Request::Batch {
            items: (0..8)
                .map(|n| Request::Create {
                    type_name: "Page".into(),
                    data: serde_json::from_value(json!({"title":format!("Title {n}")})).unwrap(),
                    params: Default::default(),
                })
                .collect(),
            offset: 0,
            total: None,
        };
        LIVE_READS.set(0);
        let made = serve(&handler, &mut store, &batch, &context).unwrap();
        assert_eq!(made["results"].as_array().unwrap().len(), 8);
        assert_eq!(LIVE_READS.get(), names.len());
        let id = made["results"][0]["id"].as_str().unwrap();
        let get = Request::Get {
            type_name: "Page".into(),
            id: id.into(),
        };
        assert_eq!(
            serve(&handler, &mut store, &get, &context).unwrap()["title"],
            "Title 0"
        );
        let denied =
            Policy::from_json(&json!({"rules":[{"action":"read","require":"other"}]})).unwrap();
        assert!(serve(
            &handler.clone().with_policy(&denied),
            &mut store,
            &get,
            &context
        )
        .is_err());
        assert_eq!(LIVE_READS.get(), names.len());
        let mut next = (*version("Page").document).clone();
        next["fields"][0]["description"] = json!("New title");
        serve(
            &handler,
            &mut store,
            &Request::Define { document: next },
            &context,
        )
        .unwrap();
        let publish = Request::Publish {
            type_name: "Page".into(),
            discard: false,
            renames: Vec::new(),
        };
        serve(&handler, &mut store, &publish, &context).unwrap();
        let describe = Request::Describe {
            type_name: "Page".into(),
        };
        let described = serve(&handler, &mut store, &describe, &context).unwrap();
        assert_eq!(described["version"], 2);
        assert_eq!(
            described["document"]["fields"][0]["description"],
            "New title"
        );
        assert_eq!(LIVE_READS.get(), 2 * names.len());
    }
}
