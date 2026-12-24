//! The worker of an API's import queue (#820): each message is a part of an
//! import, and its prune the queue's and the imports' past their retention.

use std::time::Duration;

use async_trait::async_trait;
use serde::Deserialize;

use super::Imports;
use crate::orm::store::PartQueue;
use crate::queue::{Claim, QueueError, Slot};
use crate::worker::{run_worker, Options, WorkerQueue};
use crate::Shutdown;

/// A message of an import's queue.
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Part {
    import_id: String,
    part: f64,
}

/// A part of an import as its worker claims it.
#[derive(Clone, Debug)]
pub struct ClaimedPart {
    pub import_id: String,
    pub part: f64,
    /// Whether the queue tries the part no more once this attempt fails,
    /// which then ends the import.
    pub last: bool,
}

/// The queue of an API's imports, which [`Imports::run`] claims from.
pub struct ImportQueue {
    queue: PartQueue<Part>,
    imports: Imports,
}

#[async_trait]
impl WorkerQueue for ImportQueue {
    type Message = ClaimedPart;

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
    ) -> Result<Vec<Claim<Self::Message>>, QueueError> {
        let retries = self.queue.definition().retries;
        let claims = WorkerQueue::claim(&self.queue, n, lease).await?;
        Ok(claims
            .into_iter()
            .map(|claim| Claim {
                id: claim.id,
                token: claim.token,
                attempt: claim.attempt,
                traceparent: claim.traceparent,
                tenant_id: claim.tenant_id,
                message: ClaimedPart {
                    import_id: claim.message.import_id,
                    part: claim.message.part,
                    last: claim.attempt > retries,
                },
            })
            .collect())
    }

    async fn extend(&self, id: &str, token: &str, lease: Duration) -> Result<(), QueueError> {
        self.queue.extend(id, token, lease).await
    }

    async fn complete(&self, id: &str, token: &str) -> Result<(), QueueError> {
        WorkerQueue::complete(&self.queue, id, token).await
    }

    async fn fail(&self, id: &str, token: &str, cause: &str) -> Result<bool, QueueError> {
        WorkerQueue::fail(&self.queue, id, token, cause).await
    }

    async fn release(&self, id: &str, token: &str) -> Result<(), QueueError> {
        WorkerQueue::release(&self.queue, id, token).await
    }

    async fn prune(&self, limit: usize) -> Result<u64, QueueError> {
        let messages = self.queue.prune(limit).await?;
        let imports = self.imports.prune(limit).await;
        let imports = imports.map_err(|err| QueueError::Failed(err.to_string()))?;
        Ok(messages + imports)
    }

    async fn slot(&self, slots: usize) -> Result<Option<Slot>, QueueError> {
        self.queue.slot(slots).await
    }

    async fn next_due(&self) -> Result<Option<Duration>, QueueError> {
        self.queue.next_due().await
    }
}

impl Imports {
    /// The queue whose messages are the parts of the API's imports.
    pub fn queue(&self) -> Result<ImportQueue, QueueError> {
        Ok(ImportQueue {
            queue: PartQueue::of(&self.0.options.store, self.0.queue.clone())?,
            imports: self.clone(),
        })
    }

    /// Claims the parts of the API's imports and settles their lines, until
    /// `shutdown` ([`run_worker`]).
    pub async fn run(&self, options: Options, shutdown: Shutdown) -> Result<(), QueueError> {
        let imports = self.clone();
        let handle = move |part: ClaimedPart| {
            let imports = imports.clone();
            async move {
                imports
                    .handle(&part.import_id, part.part, part.last)
                    .await
                    .map_err(Into::into)
            }
        };
        run_worker(self.queue()?, handle, options, shutdown).await
    }
}
