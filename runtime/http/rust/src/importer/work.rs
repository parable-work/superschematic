//! The worker of an API's import queue (#820): each message is a part of an
//! import, and its prune the queue's and the imports' past their retention.

use serde::Deserialize;

use super::Imports;
use crate::orm::store::PartQueue;
use crate::queue::{Claim, QueueError};
use crate::worker::{run_worker, Options, QueueAdapter};
use crate::Shutdown;

/// A message of an import's queue.
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct Part {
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

impl QueueAdapter for ImportQueue {
    type Inner = PartQueue<Part>;
    type Output = ClaimedPart;

    fn inner(&self) -> &Self::Inner {
        &self.queue
    }

    fn map_claim(&self, claim: Claim<Part>) -> Claim<Self::Output> {
        let retries = self.queue.definition().retries;
        Claim {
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
        }
    }

    async fn prune_extra(&self, limit: usize) -> Result<u64, QueueError> {
        self.imports
            .prune(limit)
            .await
            .map_err(|err| QueueError::Failed(err.to_string()))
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
