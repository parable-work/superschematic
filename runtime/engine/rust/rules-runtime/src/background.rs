//! The background pass over the queues of a table's features (#1325): what
//! a build's generated workers do, in the server itself, after the change
//! queue and the deadlines (`Runtime::run_due`). It runs as the system, whom
//! no audience holds.
//!
//! A message whose work fails is recorded on the queue, due again after its
//! backoff and dead once its retries are spent, and the pass goes on: only
//! a database that does not answer ends it.

use serde_json::Value;
use superschematic_rules::{Code, Refusal};
use superschematic_rules_handler::Store;

use crate::db::Db;
use crate::features::Queue;
use crate::queues::Message;
use crate::store::RuntimeStore;
use crate::values::internal;

/// How many rows one statement of a queued audience resolves, as a build's
/// worker does (`orm::audience_resolve::AUDIENCE_RESOLVE_BATCH`).
const AUDIENCE_BATCH: i64 = 500;

/// One run of the background: how many rounds of its steps it takes at the
/// most, and what runs between two pieces of work, so that a long one holds
/// up neither a change nor a deadline.
pub(crate) struct Pass<'a> {
    pub rounds: Option<usize>,
    pub between: &'a mut dyn FnMut(&mut RuntimeStore) -> Result<(), Refusal>,
}

/// A step takes one bounded piece of its work, a claim's messages of each
/// of its queues, and answers whether it found any.
type Step = fn(&mut RuntimeStore, &mut Pass<'_>) -> Result<bool, Refusal>;

/// The background's steps, in the order a round runs them.
const STEPS: [Step; 4] = [
    RuntimeStore::audiences_step,
    RuntimeStore::searches_step,
    RuntimeStore::unindexed_step,
    RuntimeStore::released_step,
];

/// Why a message's work stopped.
pub(crate) enum Stop {
    /// Another worker holds the message now, and does its work.
    Taken,
    Failed(Refusal),
}

impl From<Refusal> for Stop {
    fn from(refusal: Refusal) -> Self {
        Stop::Failed(refusal)
    }
}

impl<C: Db> RuntimeStore<C> {
    /// Runs one step of the pass, or a request of a feature, in a
    /// transaction of its own, rolled back when it refuses.
    pub(crate) fn unit<T, E: From<Refusal>>(
        &mut self,
        step: impl FnOnce(&mut Self) -> Result<T, E>,
    ) -> Result<T, E> {
        self.begin()?;
        match step(self) {
            Ok(done) => {
                self.commit()?;
                Ok(done)
            }
            Err(error) => {
                self.rollback()?;
                Err(error)
            }
        }
    }
}

impl RuntimeStore {
    /// Runs the background's steps in turn until none has work left, or as
    /// many rounds as the pass takes. A database a publish migrates, or
    /// another writer holds, ends the pass: the next one takes what is
    /// left, a message this one claimed once its claim expires.
    pub(crate) fn run_features(&mut self, pass: &mut Pass<'_>) -> Result<(), Refusal> {
        match self.rounds(pass) {
            Err(refusal) if refusal.code == Code::Busy => Ok(()),
            ran => ran,
        }
    }

    fn rounds(&mut self, pass: &mut Pass<'_>) -> Result<(), Refusal> {
        // The pass starts on the snapshot followed by its caller. Every
        // claim and write still begins a transaction that follows again.
        let mut rounds = 0;
        loop {
            let mut worked = false;
            for step in STEPS {
                if step(self, pass)? {
                    worked = true;
                    (pass.between)(self)?;
                }
            }
            rounds += 1;
            if !worked || pass.rounds.is_some_and(|most| rounds >= most) {
                return Ok(());
            }
        }
    }

    /// Passes every audience down that waits on a queue: a publish's, before
    /// its plan.
    pub(crate) fn pass_audiences_down(&mut self) -> Result<(), Refusal> {
        let mut pass = Pass {
            rounds: None,
            between: &mut |_| Ok(()),
        };
        self.refresh()?;
        while self.audiences_step(&mut pass)? {}
        Ok(())
    }

    /// Passes audiences down, one claim's messages of each queue.
    fn audiences_step(&mut self, pass: &mut Pass<'_>) -> Result<bool, Refusal> {
        let types = self.types();
        let mut worked = false;
        for name in types.features.audience_queues() {
            if let Some(queue) = types.features.queues.get(name) {
                worked |= self.take(queue, |store, message| {
                    store.pass_audience_down(queue, message, pass)
                })?;
            }
        }
        Ok(worked)
    }

    /// Takes the messages one claim of a queue holds, each worked by
    /// `work`, which completes it in the transaction that ends its work.
    /// `false` when none was due.
    pub(crate) fn take(
        &mut self,
        queue: &Queue,
        mut work: impl FnMut(&mut Self, &Message) -> Result<(), Stop>,
    ) -> Result<bool, Refusal> {
        if !queue.due(&mut self.db)? {
            return Ok(false);
        }
        let messages = self.unit(|store| queue.claim(&mut store.db))?;
        for message in &messages {
            match work(self, message) {
                Ok(()) | Err(Stop::Taken) => {}
                Err(Stop::Failed(refusal)) => {
                    self.unit(|store| queue.fail(&mut store.db, message, &refusal.message))?;
                }
            }
        }
        self.unit(|store| queue.prune(&mut store.db))?;
        Ok(!messages.is_empty())
    }

    /// Resolves again the rows of a table that inherit their audience from
    /// a parent, a batch at a time in key order, each batch a transaction
    /// (`orm::audience_resolve::resolve_audience`): a row is updated with
    /// no change, and its own trigger reads its audience from the parent.
    /// A retry starts at the first row again, which changes nothing of a
    /// row already resolved.
    fn pass_audience_down(
        &mut self,
        queue: &Queue,
        message: &Message,
        pass: &mut Pass<'_>,
    ) -> Result<(), Stop> {
        let child = message.text("childTable")?;
        let parent = message.text("parentKey")?;
        let mut after = Value::Null;
        loop {
            let last = self.unit(|store| {
                let types = store.types();
                // A table a publish has since dropped, or whose audience no
                // longer inherits through the queue, has no row to resolve:
                // the publish resolved the ones it left.
                let last = match types.features.audiences.get(child) {
                    None => Value::Null,
                    Some(audience) => {
                        let rows = store.db.cells(
                            &audience.resolve,
                            &[
                                Value::from(parent),
                                after.clone(),
                                Value::from(AUDIENCE_BATCH),
                            ],
                        )?;
                        batch_end(rows.first().map(Vec::as_slice))?
                    }
                };
                let held = if last.is_null() {
                    queue.complete(&mut store.db, message)?
                } else {
                    queue.extend(&mut store.db, message)?
                };
                if held {
                    Ok(last)
                } else {
                    Err(Stop::Taken)
                }
            })?;
            if last.is_null() {
                return Ok(());
            }
            after = last;
            (pass.between)(self)?;
        }
    }
}

/// The last key a batch resolved, null once it resolved none: Postgres
/// answers one row, how many and the last key, and SQLite one for each row
/// it resolved, each the same.
fn batch_end(row: Option<&[Value]>) -> Result<Value, Refusal> {
    match row {
        None => Ok(Value::Null),
        Some([resolved, last]) => match resolved.as_i64() {
            Some(0) => Ok(Value::Null),
            Some(_) => Ok(last.clone()),
            None => Err(internal("a batch of a queued audience counted no rows")),
        },
        Some(_) => Err(internal(
            "a batch of a queued audience answered no count and last key",
        )),
    }
}
