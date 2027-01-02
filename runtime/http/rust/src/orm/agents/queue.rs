//! The request queue as its worker claims it (D158, #622): the queue's
//! claims, whose prune deletes the transcripts past their retention too,
//! as the TypeScript worker's prune calls `agents.prune`, and as the
//! notifier's queue prunes its deliveries. It claims on Postgres or on a
//! SQLite file, as [`Agents::worker_queue`] does (#618).

use super::dispatcher::{AgentRunRequest, Agents};
use crate::orm::store::PartQueue;
use crate::queue::{Claim, QueueError};
use crate::worker::QueueAdapter;

/// The request queue as a worker claims it ([`Agents::dispatch_queue`]).
pub struct AgentsQueue {
    queue: PartQueue<AgentRunRequest>,
    agents: Agents,
}

impl AgentsQueue {
    /// The queue's claims.
    pub fn queue(&self) -> &PartQueue<AgentRunRequest> {
        &self.queue
    }
}

impl Agents {
    /// The request queue as its worker claims it: [`Agents::worker_queue`],
    /// whose prune deletes the transcripts past their retention too
    /// ([`Agents::prune`]).
    pub fn dispatch_queue(&self) -> AgentsQueue {
        AgentsQueue {
            queue: self.worker_queue(),
            agents: self.clone(),
        }
    }
}

impl QueueAdapter for AgentsQueue {
    type Inner = PartQueue<AgentRunRequest>;
    type Output = AgentRunRequest;

    fn inner(&self) -> &Self::Inner {
        &self.queue
    }

    fn map_claim(&self, claim: Claim<AgentRunRequest>) -> Claim<Self::Output> {
        claim
    }

    async fn prune_extra(&self, limit: usize) -> Result<u64, QueueError> {
        self.agents
            .prune(u32::try_from(limit).unwrap_or(u32::MAX))
            .await
            .map_err(|err| QueueError::Failed(err.to_string()))
    }
}
