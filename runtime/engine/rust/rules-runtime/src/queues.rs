//! A queue's messages, taken as a build's worker takes them: by the
//! statements the compiler writes for every language (`sqlutil`'s
//! `QueueStatements`), so a claim's lease, a failure's backoff, the retries
//! and the messages that are dead are a compiled worker's, and several
//! servers of one environment share a queue. The clock is the database's.
//!
//! Each step is a transaction of its own, which holds the database's one
//! writer, and none is held between two.

use serde_json::{Map, Value};
use superschematic_rules::Refusal;

use crate::db::{placeholder, Db};
use crate::features::Queue;
use crate::values::{internal, Dialect};

/// How many messages one claim takes.
const CLAIM: i64 = 20;

/// How many done messages one prune deletes.
const PRUNE: i64 = 1_000;

/// A message a claim took: its id, the claim's token, and its fields by
/// name.
#[derive(Clone, Debug)]
pub(crate) struct Message {
    id: String,
    token: String,
    pub fields: Map<String, Value>,
}

impl Message {
    /// A field that holds text.
    pub fn text(&self, name: &str) -> Result<&str, Refusal> {
        self.fields
            .get(name)
            .and_then(Value::as_str)
            .ok_or_else(|| internal(format!("a queue's message holds no text in {name}")))
    }
}

impl Queue {
    /// Whether a message is due, or a claim of one has expired: read with
    /// no transaction, so a queue with nothing to do costs one read.
    pub fn due(&self, db: &mut dyn Db) -> Result<bool, Refusal> {
        let now = match db.dialect() {
            Dialect::Sqlite => "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')",
            Dialect::Postgres => "now()",
        };
        let rows = db.cells(
            &format!(
                "SELECT 1 FROM {} WHERE (state = 'ready' AND due_at <= {now}) OR (state = 'claimed' AND claim_expires_at <= {now}) LIMIT 1",
                self.table
            ),
            &[],
        )?;
        Ok(!rows.is_empty())
    }

    /// Marks dead the messages whose last claim expired, and claims the
    /// first due ones, in the caller's transaction.
    pub fn claim(&self, db: &mut dyn Db) -> Result<Vec<Message>, Refusal> {
        db.execute(&self.statements.expire, &[Value::from(self.retries)])?;
        let rows = db.cells(
            &self.statements.claim,
            &[Value::from(CLAIM), Value::from(self.lease_seconds)],
        )?;
        rows.into_iter()
            .map(|row| {
                let mut row = row.into_iter();
                let mut text = |what: &str| match row.next() {
                    Some(Value::String(text)) => Ok(text),
                    _ => Err(internal(format!(
                        "a claim of the queue {} returned no {what}",
                        self.name
                    ))),
                };
                let (id, token) = (text("id")?, text("token")?);
                // The attempt, then the message's columns in field order.
                let fields = self
                    .fields
                    .iter()
                    .map(|field| field.name.clone())
                    .zip(row.skip(1))
                    .collect();
                Ok(Message { id, token, fields })
            })
            .collect()
    }

    /// A field's column, quoted.
    pub fn column(&self, field: &str) -> Result<&str, Refusal> {
        self.fields
            .iter()
            .find(|given| given.name == field)
            .map(|given| given.column.as_str())
            .ok_or_else(|| internal(format!("the queue {} holds no {field}", self.name)))
    }

    /// Enqueues a message of text fields, in the caller's transaction, as
    /// the queue's key keeps it.
    pub fn enqueue(&self, db: &mut dyn Db, message: &[(&str, &str)]) -> Result<(), Refusal> {
        let mut columns = Vec::new();
        let mut places = Vec::new();
        let mut params = Vec::new();
        for (field, value) in message {
            columns.push(self.column(field)?);
            params.push(Value::from(*value));
            places.push(placeholder(db.dialect(), params.len()));
        }
        db.execute(
            &format!(
                "{} ({}) VALUES ({}){}",
                self.statements.insert,
                columns.join(", "),
                places.join(", "),
                self.statements.conflict
            ),
            &params,
        )
        .map(|_| ())
    }

    /// Marks a message done, in the transaction of its work. `false` when
    /// another worker took the message once this claim expired, and the
    /// work is rolled back.
    pub fn complete(&self, db: &mut dyn Db, message: &Message) -> Result<bool, Refusal> {
        let changed = db.execute(&self.statements.complete, &self.claimed(message))?;
        Ok(changed > 0)
    }

    /// Records why a message's work failed: it is due again after its
    /// backoff, or dead once its retries are spent.
    pub fn fail(&self, db: &mut dyn Db, message: &Message, cause: &str) -> Result<(), Refusal> {
        let mut params = self.claimed(message).to_vec();
        params.extend([
            Value::from(self.retries),
            Value::from(self.backoff_seconds),
            Value::from(cause),
            Value::from(self.max_backoff_seconds),
        ]);
        db.cells(&self.statements.fail, &params).map(|_| ())
    }

    /// Holds a message for its lease from now. `false` when another worker
    /// took it.
    pub fn extend(&self, db: &mut dyn Db, message: &Message) -> Result<bool, Refusal> {
        let mut params = self.claimed(message).to_vec();
        params.push(Value::from(self.lease_seconds));
        Ok(db.execute(&self.statements.extend, &params)? > 0)
    }

    /// Deletes messages done longer ago than the queue keeps them.
    pub fn prune(&self, db: &mut dyn Db) -> Result<(), Refusal> {
        db.execute(
            &self.statements.prune,
            &[Value::from(self.retain_seconds), Value::from(PRUNE)],
        )
        .map(|_| ())
    }

    fn claimed(&self, message: &Message) -> [Value; 2] {
        [
            Value::String(message.id.clone()),
            Value::String(message.token.clone()),
        ]
    }
}
