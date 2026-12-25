//! The worker of a `@mentions` queue (#1348): it tells each person a write
//! added to those a row's documents mention, once, and nobody who may not
//! read the row. The TypeScript notifier's `mentioned`.

use std::time::Duration;

use async_trait::async_trait;
use serde_json::{json, Value};

use super::notifier::{failed, obj, refused, Notifier, RaiseInput, Result};
use super::same_id;
use crate::orm::store::{in_task_tenant, PartQueue};
use crate::queue::{Claim, QueueDefinition, QueueError, Slot};
use crate::share::{mentioned, person_reads, MentionsMessage};
use crate::worker::{Claimed, WorkerQueue};

/// The id of the event that tells `person` of the message `message`, the
/// same each time the message is handled, so a second time raises the event
/// the first did: a UUID of version 8 made of a hash of the two.
fn event_id(message: &str, person: &str) -> String {
    let text = format!("mentioned:{}:{}", same_id(message), same_id(person));
    let digest = aws_lc_rs::digest::digest(&aws_lc_rs::digest::SHA256, text.as_bytes());
    let mut bytes = [0u8; 16];
    bytes.copy_from_slice(&digest.as_ref()[..16]);
    uuid::Builder::from_custom_bytes(bytes)
        .into_uuid()
        .hyphenated()
        .to_string()
}

/// The kind of the event a mention in a row of `table` raises
/// (`ir.MentionEventKind`): `page.mentioned`.
fn event_kind(table: &str) -> String {
    let mut letters = table.chars();
    match letters.next() {
        Some(first) => format!("{}{}.mentioned", first.to_lowercase(), letters.as_str()),
        None => String::new(),
    }
}

impl Notifier {
    /// Handles a message of a `@mentions` queue: raises `page.mentioned` for
    /// each person it names, the writer its payload's `author` and the
    /// person its `subjects`. Somebody the documents mention no more, who is
    /// disabled or has left the tenant, or who may not read the row now is
    /// told nothing, then or later. A message handled twice tells each of
    /// them once.
    pub async fn mentioned(&self, claimed: Claimed<MentionsMessage>) -> Result<()> {
        let Claimed { id, message, .. } = claimed;
        let definition = self.inner.definition;
        let table = message.row_table.as_str();
        let tells = |share: &crate::share::ShareDefinition| share.mentions.contains_key(table);
        if !definition.share.as_ref().is_some_and(tells) {
            return Err(refused(format!("{table} is marked no @mentions")));
        }
        let key = message.row_key.as_str();
        let author = message.writer.as_deref().map(same_id);
        in_task_tenant!(self.store(), |db, tenant| {
            let still = mentioned(db, definition, tenant, table, key)
                .await
                .map_err(failed)?;
            let row = Value::String(key.to_owned());
            for person in &message.people {
                let named = same_id(person);
                if !still.iter().any(|one| same_id(one) == named) {
                    continue;
                }
                let reads = person_reads(db, definition, tenant, person, table, &row).await;
                if !reads.map_err(failed)? {
                    continue;
                }
                let input = RaiseInput {
                    id: Some(event_id(&id, person)),
                    payload: obj(json!({ "author": author, "subjects": [named] })),
                    ..RaiseInput::of(table, same_id(key), event_kind(table))
                };
                self.raise_in(db, input, true).await?;
            }
        });
        Ok(())
    }

    /// A `@mentions` queue as a worker claims it, over the notifier's
    /// database: what `run_worker` runs with [`Notifier::mentioned`].
    pub fn mentions_queue(
        &self,
        definition: QueueDefinition,
    ) -> std::result::Result<MentionsQueue, QueueError> {
        Ok(MentionsQueue {
            queue: PartQueue::of(self.store(), definition)?,
        })
    }
}

/// A `@mentions` queue whose messages say which they are ([`Claimed`]): the
/// id is what tells a message handled twice from two.
#[derive(Clone, Debug)]
pub struct MentionsQueue {
    queue: PartQueue<MentionsMessage>,
}

#[async_trait]
impl WorkerQueue for MentionsQueue {
    type Message = Claimed<MentionsMessage>;

    fn name(&self) -> &str {
        self.queue.name()
    }

    fn lease(&self) -> Duration {
        self.queue.lease()
    }

    async fn claim(
        &self,
        n: usize,
        lease: Duration,
    ) -> std::result::Result<Vec<Claim<Self::Message>>, QueueError> {
        let claims = self.queue.claim(n, lease).await?;
        Ok(claims
            .into_iter()
            .map(|claim| Claim {
                message: Claimed {
                    id: claim.id.clone(),
                    token: claim.token.clone(),
                    tenant_id: claim.tenant_id.clone(),
                    message: claim.message,
                },
                id: claim.id,
                token: claim.token,
                attempt: claim.attempt,
                traceparent: claim.traceparent,
                tenant_id: claim.tenant_id,
            })
            .collect())
    }

    async fn extend(
        &self,
        id: &str,
        token: &str,
        lease: Duration,
    ) -> std::result::Result<(), QueueError> {
        self.queue.extend(id, token, lease).await
    }

    async fn complete(&self, id: &str, token: &str) -> std::result::Result<(), QueueError> {
        self.queue.complete(id, token).await
    }

    async fn fail(
        &self,
        id: &str,
        token: &str,
        cause: &str,
    ) -> std::result::Result<bool, QueueError> {
        self.queue.fail(id, token, cause).await
    }

    async fn release(&self, id: &str, token: &str) -> std::result::Result<(), QueueError> {
        self.queue.release(id, token).await
    }

    async fn prune(&self, limit: usize) -> std::result::Result<u64, QueueError> {
        self.queue.prune(limit).await
    }

    async fn slot(&self, slots: usize) -> std::result::Result<Option<Slot>, QueueError> {
        self.queue.slot(slots).await
    }

    async fn next_due(&self) -> std::result::Result<Option<Duration>, QueueError> {
        self.queue.next_due().await
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    // The TypeScript notifier's id of the same event, so a message one
    // server handled and another handles again tells once.
    #[test]
    fn an_event_is_of_its_message_and_its_person() {
        const MESSAGE: &str = "00000000-0000-4000-8000-000000000001";
        const ANN: &str = "00000000-0000-4000-8000-000000000a01";
        let id = event_id(MESSAGE, ANN);
        assert_eq!(id, event_id(&same_id(MESSAGE), &same_id(ANN)));
        assert_ne!(id, event_id(ANN, MESSAGE));
        assert_eq!(id.as_bytes()[14], b'8');
        assert!(matches!(id.as_bytes()[19], b'8' | b'9' | b'a' | b'b'));
    }

    #[test]
    fn a_kind_starts_with_the_type_in_lower_case() {
        assert_eq!(event_kind("Page"), "page.mentioned");
        assert_eq!(event_kind("MeetingNote"), "meetingNote.mentioned");
    }
}
