//! The pure core of the behaviors (D103). A behavior adds fields,
//! sub-tables, operations and rules to a table that stays a table; its
//! rules run here, written once in Rust and embedded by every language
//! through its binding. The core does no I/O: it opens no connection and no
//! file, reads no clock and makes no id. It takes a type described as data
//! ([`TypeSpec`]), a command with its caller, its time and the host's id
//! for the request ([`Command`]), and the answers the host has read for it
//! so far ([`Answers`]), and returns one [`Step`]: the reads it needs, the
//! lock keys it needs before the reads a rule across rows decides on, or
//! its outcome, a [`Refusal`] or a [`ChangeSet`] the host applies in the
//! caller's transaction.
//!
//! A run is a pure function of its inputs, so the host resumes it by
//! running it again with more answers:
//!
//! ```
//! use superschematic_rules::{
//!     Action, Answer, Answers, Caller, Command, Core, Outcome, Step, TypeSpec,
//! };
//!
//! let core = Core::new(); // .with(Workflow), ... the project's behaviors
//! let spec = TypeSpec::new("Order");
//! let command = Command::new(
//!     Caller::new("alice", ["orders"]),
//!     1_000_000,
//!     Action::Delete { key: "o1".into() },
//! );
//! let bound = core.command(&spec, &command);
//! let mut answers = Answers::new();
//! let outcome = loop {
//!     match bound.run(&answers) {
//!         Step::Read(requests) => {
//!             for request in requests {
//!                 // The host reads through the caller's transaction.
//!                 answers.answer(request, Answer::Row(None));
//!             }
//!         }
//!         Step::Lock(keys) => {
//!             for key in keys {
//!                 // The host takes the lock; the core asks again for the
//!                 // reads answered before it.
//!                 answers.hold(key);
//!             }
//!         }
//!         Step::Done(outcome) => break outcome,
//!     }
//! };
//! // A row the host does not have is not found.
//! assert_eq!(outcome.refusal().map(|r| r.status), Some(404));
//! ```
//!
//! Names are logical: a type by its name, a row by its type and key, a
//! behavior's owned fields by use id and field name, its sub-table rows by
//! their row, use id, sub-table name and key. Physical tables and columns
//! are the host's layout and never reach the core; [`Declaration`] states
//! the rule a layout maps owned fields to columns by.
//!
//! A behavior implements [`Behavior`]: a [`Declaration`], a config parsed
//! into a Rust type, and the hooks it needs, which read through a
//! [`View`] or a [`Cx`] and stop the run with a [`Stop`] when they need a
//! read, a lock, or refuse.
//!
//! An operation of the table as a whole ([`Action::TableOperation`], D104),
//! a declaration's scope `schema`, is a command without a row: it runs on
//! the table's placeholder, reads the type's rows through a read across the
//! table ([`ReadRequest::Rows`], or [`ReadRequest::RowsAsCaller`] for those
//! its caller may read), which a host answers from its layout with
//! equality over own fields the one rule it learns, and writes rows only
//! through the operations of their uses ([`Cx::call_on`]) and the creates it
//! makes. A behavior may ask the uses of a row's type that implement a
//! contract a question about the row ([`View::ask`], [`ContractQuery`]): the
//! core resolves them by their declarations ([`Declaration::contracts`]),
//! never by a behavior's name, and each answers through its pure
//! [`Behavior::answer`], over the row as the read across the table gave it.
//!
//! A row of a table that keeps its deleted rows comes back with
//! [`Action::Restore`] and goes for good when a deadline that purges it
//! falls due ([`Declaration::purges`]). A delete, a restore and a purge may
//! take rows of the same type along ([`Behavior::along`], #1360): a page's
//! subpages, which a use finds with one walk of the host's
//! ([`ReadRequest::Below`]). Each is written in the same change set, held to
//! its own version, under its own guards and after-change hooks.
//!
//! A write of a row, whoever made it, comes back to the core from the
//! table's outbox as a change command ([`Action::Change`]): the uses whose
//! declaration hears changes run [`Behavior::heard`] on the row as it is
//! now, and so do the uses of another type that listen to the row's type
//! through one of its to-one relations ([`Behavior::listens`]), on the row
//! the relation points at.

mod behavior;
mod changes;
pub mod civil;
mod command;
mod context;
mod core;
mod erased;
pub mod formulas;
pub mod ids;
mod indexed;
mod namespace;
mod patch;
mod permissions;
mod reads;
mod refusal;
mod retry;
mod run;
mod spec;

pub use behavior::{
    Along, AlongOf, AlongRow, Behavior, Change, Concerned, ConfigError, ConfigTarget,
    ContractQuery, Declaration, GuardRequest, Heard, Hook, Listen, OperationCall, OperationDecl,
    SignalAccess, SignalDecl, Stop, TableDecl, ValidationRequest, Written, CONCERNED_PAGE,
};
pub use changes::{
    ChangeSet, DeadlineChange, DeadlineRef, DecisionReceiptRecord, OutboxEvent, RowChange,
    RowImage, RowRef, RowWrite, SharedRowChange, SharedRowWrite, Signal, SubRowChange, SubRowWrite,
    WriteKind, MAX_SIGNAL_DATA_BYTES,
};
pub use command::{Action, Assurance, Caller, Command, ListOp};
pub use context::{ConfigCx, Cx, View};
pub use core::{BoundCommand, BoundReads, Core, Outcome, Source, StaleUse, Step, MAX_ROUNDS};
pub use indexed::IndexedReads;
pub use namespace::{
    is_valid_namespace, NamespaceCx, DEFAULT_NAMESPACE, MAX_NAMESPACE_LEN, NAMESPACE,
};
pub use patch::{diff_patch, merge_patch};
pub use permissions::{covers, has_any_permission, DottedPermissions, PermissionMatcher};
pub use reads::{
    key_of, nearest, Answer, Answered, Answers, Condition, Cursor, KeyedRow, LinkedRows, LockKey,
    ReadRequest, Row, SharedRow, Side, SubRow, SubRowsPage, TableRef, Walk, LINKED_PAGE,
};
pub use refusal::{
    Code, ConfigIssue, ConfigIssueKind, Refusal, SchemaChange, SchemaIssue, ValidationIssue, Veto,
};
pub use retry::{busy_refusal, busy_request, DEFER_COMMIT_REASON, MAX_ATTEMPTS};
pub use run::MAX_CALL_DEPTH;
pub use spec::{Anchor, FieldSpec, RelationSpec, TypeSpec, UseSpec};

use serde_json::{Number, Value};

/// A double as the core's JSON holds it, as JavaScript writes one: its
/// shortest digits, and a whole number below 1e21 with no fraction, so
/// SQLite's `REAL` 2.0 reads back as the 2 an update gave it, as Postgres's
/// `to_jsonb` of a `DOUBLE PRECISION` writes it, and a message shows it so
/// (D104); zero as 0; null for one JSON cannot hold.
pub fn real(x: f64) -> Value {
    if x == 0.0 {
        return Value::from(0);
    }
    // Display writes a double's shortest digits in full, with no exponent
    // and no fraction for a whole number.
    if x.fract() == 0.0 && x.abs() < 1e21 {
        if let Ok(whole) = format!("{x}").parse::<Number>() {
            return Value::Number(whole);
        }
    }
    Number::from_f64(x).map_or(Value::Null, Value::Number)
}
