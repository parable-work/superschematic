//! A writer stages immutable objects without holding a connection. Its
//! transaction checks the snapshot while holding the run lock, calculates
//! counters and input from the locked row and publishes one patch.

use serde_json::{json, Value};
use uuid::Uuid;

use super::{fold, live, media, read, root, Change, History, TranscriptStore};
use crate::orm::agents::dispatcher::{ended, eq, key, obj, opt, string, Agents, AgentsError};
use crate::orm::{rfc3339_millis, Values, WriteOptions};

type Result<T> = std::result::Result<T, AgentsError>;
const MAX_ATTEMPTS: usize = 16;

#[derive(Clone, Copy)]
pub(in crate::orm::agents) enum Edit<'a> {
    Initial,
    Append,
    #[cfg(feature = "server")]
    Post,
    Finish(&'a str),
}

impl Edit<'_> {
    fn applies(self, row: &Values) -> bool {
        !ended(&string(row, "status"))
            && opt(row, "transcriptPrunedAt").is_none()
            && (!matches!(self, Self::Initial)
                || (opt(row, "transcriptObject").is_none() && inline(row).is_empty()))
    }
}

/// Media can be reused across attempts. Each proposed head belongs to
/// exactly one attempt. Neither can be discarded after a COMMIT was sent.
#[derive(Default)]
struct Pending {
    media: Vec<String>,
    head: Option<String>,
}

impl Pending {
    async fn discard_head(&mut self, store: &dyn TranscriptStore) {
        if let Some(object) = self.head.take() {
            let _ = store.delete(&object).await;
        }
    }

    async fn discard(self, store: &dyn TranscriptStore) {
        for object in self.head.into_iter().chain(self.media) {
            let _ = store.delete(&object).await;
        }
    }
}

struct Plan {
    inline: Value,
    retired: Vec<String>,
}

fn unchanged(snapshot: &Values, row: &Values) -> bool {
    [
        "transcript",
        "transcriptObject",
        "transcriptPrunedAt",
        "status",
    ]
    .iter()
    .all(|field| snapshot.get(*field) == row.get(*field))
}

fn inline(row: &Values) -> &[Value] {
    row.get("transcript")
        .and_then(Value::as_array)
        .map_or(&[], Vec::as_slice)
}

fn apply(mut entries: Vec<Value>, change: &Change) -> Vec<Value> {
    if !change.post
        && change
            .entries
            .iter()
            .all(|e| e["outcome"] != "approval_required")
    {
        entries.extend_from_slice(&change.entries);
        return entries;
    }
    fold(vec![
        change.clone(),
        Change {
            entries,
            post: false,
        },
    ])
}

impl Agents {
    /// A reader which already has a pointer can race a successful archive,
    /// prune or legacy migration. Retry the whole snapshot only if that
    /// pointer moved. A broken, still-current chain must not become empty.
    async fn snapshot(&self, id: &str, row: &Values) -> Result<Option<History>> {
        let object = opt(row, "transcriptObject");
        let mut history =
            if let Some(key) = object.filter(|_| opt(row, "transcriptPrunedAt").is_none()) {
                let store = self
                    .inner
                    .transcripts
                    .as_deref()
                    .ok_or_else(|| AgentsError::failed("missing transcript store"))?;
                match read(store, id, &key).await {
                    Ok(history) => history,
                    Err(err) => {
                        if self.run_head(id).await?.is_some_and(|latest| {
                            opt(&latest, "transcriptPrunedAt").is_none()
                                && opt(&latest, "transcriptObject").as_deref() == Some(&key)
                        }) {
                            return Err(err);
                        }
                        return Ok(None);
                    }
                }
            } else {
                History {
                    entries: Vec::new(),
                    keys: Vec::new(),
                }
            };
        // Older stores can leave an inline tail alongside a bucket prefix.
        history.entries.extend_from_slice(inline(row));
        Ok(Some(history))
    }

    pub(in crate::orm::agents) async fn load_transcript(&self, id: &str) -> Result<Vec<Value>> {
        for _ in 0..MAX_ATTEMPTS {
            let Some(row) = self.run_row(id).await? else {
                return Ok(Vec::new());
            };
            if opt(&row, "transcriptPrunedAt").is_some() {
                return Ok(Vec::new());
            }
            if let Some(history) = self.snapshot(id, &row).await? {
                return Ok(history.entries);
            }
        }
        Err(AgentsError::failed(
            "too many concurrent transcript updates",
        ))
    }

    async fn prepare_change(&self, id: &str, entries: Vec<Value>, pending: &mut Pending) -> Change {
        let at = rfc3339_millis(self.now());
        let mut prepared = Vec::with_capacity(entries.len());
        for entry in entries {
            let mut entry = obj(entry);
            media::compact(
                &mut entry,
                self.inner.transcripts.as_deref(),
                id,
                &mut pending.media,
            )
            .await;
            // Only completion state is opaque while live. Redact it along
            // with everything else before export or archival.
            let state = if entry.get("kind").and_then(Value::as_str) == Some("completion") {
                entry.remove("providerState")
            } else {
                None
            };
            entry.entry("at").or_insert_with(|| json!(at));
            let mut written = obj(self.redact(&Value::Object(entry)));
            if let Some(state) = state.filter(|s| !s.is_null()) {
                written.insert("providerState".to_owned(), state);
            }
            prepared.push(Value::Object(written));
        }
        Change {
            entries: prepared,
            post: false,
        }
    }

    fn archive(&self, entries: Vec<Value>) -> Value {
        let redacted = self.redact(&Value::Array(entries));
        if redacted.is_array() {
            redacted
        } else {
            json!([])
        }
    }

    async fn stage(
        &self,
        id: &str,
        row: &Values,
        store: &dyn TranscriptStore,
        edit: Edit<'_>,
        change: &Change,
        pending: &mut Pending,
    ) -> Result<Option<Plan>> {
        let archive = matches!(edit, Edit::Finish(_));
        let previous = opt(row, "transcriptObject");
        let (body, retired) = if !archive
            && inline(row).is_empty()
            && previous
                .as_ref()
                .is_some_and(|key| live(id, key) && key.starts_with(&format!("{}/live/", root(id))))
        {
            // Once spilled, appending never fetches an earlier segment.
            let mut body = json!({"version":1, "previous":previous, "entries":change.entries});
            if change.post {
                body["post"] = json!(true);
            }
            (body, Vec::new())
        } else {
            let Some(history) = self.snapshot(id, row).await? else {
                return Ok(None);
            };
            let body = if archive {
                self.archive(history.entries)
            } else {
                let entries = apply(history.entries, change);
                if previous.is_none() && entries.len() < self.inner.live_transcript_threshold {
                    return Ok(Some(Plan {
                        inline: Value::Array(entries),
                        retired: Vec::new(),
                    }));
                }
                json!({"version":1,"previous":null,"entries":entries})
            };
            (body, history.keys)
        };
        let directory = if archive { "archive" } else { "live" };
        let object = format!("{}/{directory}/{}.json", root(id), Uuid::new_v4());
        pending.head = Some(object.clone());
        store.put(&object, body.to_string()).await?;
        Ok(Some(Plan {
            inline: Value::Null,
            retired,
        }))
    }

    pub(in crate::orm::agents) async fn append(&self, id: &str, entries: Vec<Value>) -> Result<()> {
        if !entries.is_empty() {
            self.write_transcript(id, Edit::Append, entries, |_, _| ())
                .await?;
        }
        Ok(())
    }

    pub(in crate::orm::agents) async fn write_transcript<T>(
        &self,
        id: &str,
        edit: Edit<'_>,
        entries: Vec<Value>,
        update: impl FnOnce(&Values, &mut Values) -> T,
    ) -> Result<Option<T>> {
        let mut pending = Pending::default();
        let change = self.prepare_change(id, entries, &mut pending).await;
        #[cfg(feature = "server")]
        let change = Change {
            post: matches!(edit, Edit::Post),
            ..change
        };
        let result = self.publish(id, edit, change, update, &mut pending).await;
        if let Some(store) = self.inner.transcripts.as_deref() {
            pending.discard(store).await;
        }
        result
    }

    async fn publish<T>(
        &self,
        id: &str,
        edit: Edit<'_>,
        change: Change,
        update: impl FnOnce(&Values, &mut Values) -> T,
        pending: &mut Pending,
    ) -> Result<Option<T>> {
        let store = self.inner.transcripts.as_deref();
        let table = &self.inner.parts.runs;
        for _ in 0..MAX_ATTEMPTS {
            let staged = if let Some(store) = store {
                pending.discard_head(store).await;
                let Some(snapshot) = self.run_row(id).await?.filter(|r| edit.applies(r)) else {
                    return Ok(None);
                };
                let Some(plan) = self
                    .stage(id, &snapshot, store, edit, &change, pending)
                    .await?
                else {
                    continue;
                };
                Some((snapshot, plan))
            } else {
                None
            };

            let mut client = self.store().client().await?;
            let tx = client.transaction().await?;
            let repos = self.sys_tx(tx.db(), None)?;
            let runs = repos.table(table)?;
            let by_id = obj(json!({"id":eq(id)}));
            let Some(row) = runs
                .find_one_for_update(&by_id)
                .await?
                .filter(|r| edit.applies(r))
            else {
                return Ok(None);
            };
            let plan = if let Some((snapshot, plan)) = staged {
                if !unchanged(&snapshot, &row) {
                    continue;
                }
                plan
            } else {
                // Inline-only installations still use just one locked read.
                if opt(&row, "transcriptObject").is_some() {
                    return Err(AgentsError::failed("missing transcript store"));
                }
                let entries = inline(&row).to_vec();
                let inline = if matches!(edit, Edit::Finish(_)) {
                    self.archive(entries)
                } else {
                    Value::Array(apply(entries, &change))
                };
                Plan {
                    inline,
                    retired: Vec::new(),
                }
            };
            let mut patch = Values::new();
            let result = update(&row, &mut patch);
            patch.insert("transcript".into(), plan.inline);
            if pending.head.is_some() || row.contains_key("transcriptObject") {
                patch.insert("transcriptObject".into(), json!(pending.head));
            }
            // Publish the archive and terminal status together. A workflow
            // owns status on composed runs and may need to leave waiting first.
            let options = WriteOptions::default();
            let id = key(id);
            let mut transition = None;
            if let Edit::Finish(status) = edit {
                if self.owns(table, "status") {
                    if string(&row, "status") == "waiting" && status != "cancelled" {
                        runs.operation(
                            "status",
                            "transition",
                            &id,
                            &json!({"to":"running"}),
                            &options,
                        )
                        .await?;
                    }
                    transition = Some(status);
                } else {
                    patch.insert("status".into(), json!(status));
                }
            }
            runs.update_one(&id, &patch, &options).await?;
            if let Some(status) = transition {
                runs.operation("status", "transition", &id, &json!({"to":status}), &options)
                    .await?;
            }
            // An error from commit can mean a lost acknowledgement. Keep
            // both histories then. Only a confirmed commit retires the old one.
            pending.head.take();
            pending.media.clear();
            tx.commit().await?;
            drop(client);
            if let Some(store) = store {
                for old in plan.retired {
                    let _ = store.delete(&old).await;
                }
            }
            return Ok(Some(result));
        }
        Err(AgentsError::failed(
            "too many concurrent transcript updates",
        ))
    }
}
