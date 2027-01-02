//! The host loop (D103), written once over a store: the core's README's
//! "The host loop" and "The adapter", step for step as the HTTP runtime's
//! `src/rules.ts` runs them, so a refusal, a statement and a message are
//! the same in every language. The Postgres and SQLite modules each give
//! it a [`Store`] over the caller's transaction.
//!
//! The store's methods are `async`: Postgres's await the client, and
//! SQLite's do their work at once, which the SQLite module drives to its
//! end with one poll.

use std::collections::{BTreeMap, HashMap, HashSet};

use serde::Serialize;
use serde_json::{json, Map, Value};
use superschematic_rules::{
    Action, Answer, Answered, Answers, Caller, ChangeSet, Code, Command, Condition, Core,
    DeadlineChange, DeadlineRef, KeyedRow, LinkedRows, OutboxEvent, Outcome, ReadRequest, Refusal,
    Row, RowChange, RowImage, RowWrite, SharedRow, SharedRowChange, SharedRowWrite, Side, Step,
    SubRow, SubRowChange, SubRowWrite, SubRowsPage, TableRef, TypeSpec, ValidationIssue, WriteKind,
    DEFER_COMMIT_REASON,
};

use crate::condition::{and_clauses, count_clauses, page_clauses};
use crate::convert::{
    base62, from_cell, internal, key_value, to_column, uuid_value, Bind, Cell, UUID_TYPES,
};
use crate::formulas::{settle_stale, stale_rows, StaleRow};
use crate::host::Host;
use crate::layout::{
    Changes, Column, Deadlines, Events, Fence, Layout, SharedTable, SubTable, Table,
};
use crate::tenant::TenantStore;
use crate::{busy_refusal, CreateOptions, Error, ExecuteOptions, Executed, Owned};
use crate::{ChangeRun, Claim, Deadline, DeadlineRun, EventRun, QueuedEvent, TableChange};
use crate::{MAX_ATTEMPTS, MAX_ROUNDS, VETOED_RETRY_SECONDS};

pub(crate) use crate::sql::{placeholder, quote, Dialect};

/// One statement of a change set's apply, its placeholders the store's
/// dialect's.
#[derive(Clone, Debug, PartialEq)]
pub(crate) struct Statement {
    /// A write, or with `check` a condition: an SQL boolean expression,
    /// `EXISTS (...)` or `NOT EXISTS (...)`.
    pub text: String,
    pub values: Vec<Bind>,
    /// The rows the write must change: the unit is moved, and nothing of
    /// it applied, when it changes another number. `None` for any.
    pub expect: Option<u64>,
    /// `text` is a condition the unit holds to where it stands: the unit is
    /// moved, and nothing of it applied, when it is false.
    pub check: bool,
}

impl Statement {
    fn write(text: String, values: Vec<Bind>) -> Self {
        Statement {
            text,
            values,
            expect: Some(1),
            check: false,
        }
    }

    /// A write that may change any number of rows.
    fn any(text: String, values: Vec<Bind>) -> Self {
        Statement {
            text,
            values,
            expect: None,
            check: false,
        }
    }

    pub(crate) fn check(text: String, values: Vec<Bind>) -> Self {
        Statement {
            text,
            values,
            expect: None,
            check: true,
        }
    }
}

/// What the host loop reads and writes through: the caller's transaction.
pub(crate) trait Store {
    fn dialect(&self) -> Dialect;

    /// Whether the store's locks are fenced: it takes none, since its reads
    /// may come before the unit that writes, so the loop puts first in that
    /// unit a check of each read made under a lock (SQLite). Otherwise a
    /// lock is one the transaction holds until it ends (Postgres).
    fn fenced(&self) -> bool;

    /// Runs a read in the transaction: each row's cells in select order.
    async fn query(&self, text: &str, values: &[Bind]) -> Result<Vec<Vec<Cell>>, Error>;

    /// Runs statements as one unit, all of them or none: true when each
    /// changed the rows it expects and each check held; false, with none
    /// applied, when one did not; an error, with none applied, on a failure
    /// of the database. An empty unit applies with no statement at all.
    async fn apply(&self, statements: &[Statement]) -> Result<bool, Error>;

    /// Takes a lock the transaction holds until it ends, or none on a store
    /// whose locks are fenced.
    async fn lock(&self, key: &str) -> Result<(), Error>;

    /// Whether an error of the store's is another's lock keeping it from
    /// the database (SQLite's `SQLITE_BUSY`): the command is then refused
    /// as `busy`, nothing of it written, for the caller to roll back and
    /// try again.
    fn busy(&self, _error: &Error) -> bool {
        false
    }

    /// The database's own words when an error of the store's is a
    /// constraint's refusal of a statement, or a trigger's that raises one.
    fn constraint(&self, _error: &Error) -> Option<String> {
        None
    }
}

/// What follows a constraint's refusal of a unit, for a `Collaborative`
/// operation whose commit it was: the core judges a draft by the schema,
/// which does not say that a title is taken. A merge answers true, to run
/// again with its commit put off, so what a person typed stays in the draft
/// with the reason beside it; an explicit commit is refused as an invalid
/// draft (#697, #1348). Any other command answers false, and the error
/// stands.
pub(crate) fn held_in_draft(
    core: &Core,
    table: &Table,
    run: &mut Command,
    message: &str,
) -> Result<bool, Error> {
    let Action::Operation {
        use_id,
        operation,
        params,
        ..
    } = &mut run.action
    else {
        return Ok(false);
    };
    let Some(used) = table.uses.iter().find(|used| used.id == *use_id) else {
        return Ok(false);
    };
    let Some(declared) = core
        .declaration(&used.behavior)
        .and_then(|declaration| declaration.find_operation(operation))
    else {
        return Ok(false);
    };
    let reason = json!({"code": "db_constraint", "message": message});
    if used.behavior == "Collaborative" && operation == "commit" {
        let mut refusal = Refusal::new(
            Code::Vetoed,
            format!("merged draft failed database constraint: {message}"),
        );
        refusal.status = 422;
        refusal.class = "RuleError".to_owned();
        refusal.details = Some(Box::new(Map::from_iter([
            ("useId".to_owned(), json!(use_id)),
            ("behavior".to_owned(), json!("Collaborative")),
            ("vetoCode".to_owned(), json!("invalid_draft")),
            ("vetoDetails".to_owned(), json!({"reasons": [reason]})),
        ])));
        return Err(refusal.into());
    }
    match params {
        Value::Object(params)
            if declared.defers_commit && !params.contains_key(DEFER_COMMIT_REASON) =>
        {
            params.insert(DEFER_COMMIT_REASON.to_owned(), reason);
            Ok(true)
        }
        _ => Ok(false),
    }
}

/// A store's error as a command returns it: the `busy` refusal, after the
/// runs made so far, when another's lock kept the store from the database;
/// the error itself otherwise.
fn busy_or<S: Store>(
    store: &S,
    error: Error,
    type_name: &str,
    command: &Command,
    attempts: usize,
) -> Error {
    if store.busy(&error) {
        return busy_refusal(type_name, command, attempts).into();
    }
    error
}

/// Runs one command on a type of the layout to its outcome, in the store's
/// transaction: answers its reads, takes its locks, applies its change set
/// whole with each row fenced on its version, and runs it again from fresh
/// state when a row moved, up to [`MAX_ATTEMPTS`] times. A deadline command
/// runs only while its deadline is armed at its `at`, read before each run
/// and spent in the unit that applies its change set (D103).
pub(crate) async fn execute<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    command: Command,
    options: &ExecuteOptions,
) -> Result<Executed, Error> {
    let store = TenantStore::new(store, host);
    match attempts(host, &store, type_name, command, options, Spent::Nothing).await? {
        DeadlineRun::Ran(executed) => Ok(*executed),
        // A command with no claim that spends nothing on a refusal comes
        // to neither.
        DeadlineRun::ClaimLost | DeadlineRun::Gone(_) | DeadlineRun::Vetoed(_) => Err(internal(
            format!("a command on {type_name} ran nothing and was refused nothing"),
        )
        .into()),
    }
}

/// Runs a due deadline of a row (D103) at the later of the host's time and
/// the time it was armed to fall due at, so a host whose clock lags the
/// database's never runs it before it falls due in the core.
///
/// With a claim of its message, the unit that applies the command's change
/// set spends the claim (its message deleted by its id and token, right
/// after the command's own row write and before the change set's deadline
/// changes), so a deadline armed or cleared since the claim, which deleted
/// the claimed message, never runs on its old arming: the claim is read
/// when the unit does not apply, and one that is gone ran nothing
/// ([`DeadlineRun::ClaimLost`]). Without one, the deadline is read armed at
/// its `at` before each run, and its message spent in the unit by its row,
/// use, name and `at`.
///
/// A row or a use that is gone (the core's `not_found` while the table
/// holds no live row of the key, or the layout no such use) spends the
/// arming in a unit of its own: [`DeadlineRun::Gone`] with the refusal, or
/// [`DeadlineRun::ClaimLost`] when the claim was lost first. With a claim,
/// a fire a guard vetoes (the core's `vetoed`) releases the claimed
/// message in a unit of its own, due again in
/// [`crate::VETOED_RETRY_SECONDS`] and counting no attempt:
/// [`DeadlineRun::Vetoed`] with the veto, or [`DeadlineRun::ClaimLost`]
/// when the claim was lost first. Any other refusal comes back as
/// [`Error::Refused`], nothing applied, a `not_found` of something else a
/// rule reached among them, and so does a veto without a claim.
pub(crate) async fn run_deadline<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    deadline: &Deadline,
    caller: Caller,
    claim: Option<&Claim>,
) -> Result<DeadlineRun, Error> {
    run_deadline_with(
        host,
        store,
        type_name,
        deadline,
        caller,
        claim,
        &ExecuteOptions::default(),
    )
    .await
}

/// [`run_deadline`] with `options`' own and now columns stamped on the
/// row's write, as an operation's are: a worker's `updatedAt` (D103).
pub(crate) async fn run_deadline_with<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    deadline: &Deadline,
    caller: Caller,
    claim: Option<&Claim>,
    options: &ExecuteOptions,
) -> Result<DeadlineRun, Error> {
    let action = Action::Deadline {
        key: deadline.key.clone(),
        use_id: deadline.use_id.clone(),
        name: deadline.name.clone(),
        at: deadline.at,
        payload: deadline.payload.clone(),
    };
    let now = host.now().max(deadline.at);
    let command = Command::new(caller, now, action).with_request(host.request());
    let store = TenantStore::new(store, host);
    attempts(
        host,
        &store,
        type_name,
        command,
        options,
        Spent::Deadline(claim),
    )
    .await
}

/// Runs a write of a row of a type that the table's change trigger wrote
/// to its change queue (D103), as the core's change command, at the host's
/// time: the uses that hear the row's writes, on the row as it is now, and
/// the listeners of other types its relations reach.
///
/// With a claim of its message, the unit that applies the command's change
/// set spends the claim (its message deleted by its id and token, right
/// after the change set's row writes and before its sub-table rows and
/// deadlines), and one whose claim no longer holds its message runs nothing
/// ([`ChangeRun::ClaimLost`]); a row that moved runs it again from fresh
/// state. Without one, nothing is spent. A refusal comes back as
/// [`Error::Refused`], nothing applied.
///
/// A change that concerns more rows than one command judges (a row many
/// formulas look up, #1315) runs as several, each from where the one before
/// left off. With a claim, this runs one: its unit puts the message back,
/// ready and behind the ones that wait, with where it left off, and the
/// claim that takes it goes on. Without one, this runs them all, and
/// [`ChangeRun::Ran`] holds the last's outcome.
pub(crate) async fn run_change<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    change: &TableChange,
    caller: Caller,
    claim: Option<&Claim>,
) -> Result<ChangeRun, Error> {
    run_change_with(
        host,
        store,
        type_name,
        change,
        caller,
        claim,
        &ExecuteOptions::default(),
    )
    .await
}

/// [`run_change`] with `options`' own and now columns stamped on the
/// write of the changed row, as an operation's are: a worker's
/// `updatedAt` (D103), as the Go and TypeScript adapters stamp it.
pub(crate) async fn run_change_with<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    change: &TableChange,
    caller: Caller,
    claim: Option<&Claim>,
    options: &ExecuteOptions,
) -> Result<ChangeRun, Error> {
    let table = table_of(host.layout, type_name)?;
    let key = change_key(table, &change.key)?;
    let mut change = row_change(table, store.dialect(), &key, change)?;
    let spent = match claim {
        Some(claim) => Spent::Change(claim),
        None => Spent::Nothing,
    };
    let store = TenantStore::new(store, host);
    loop {
        let action = Action::Change {
            key: key.clone(),
            change: change.clone(),
        };
        let command = command_of(host, caller.clone(), action);
        match attempts(host, &store, type_name, command, options, spent).await? {
            DeadlineRun::Ran(executed) => match change.rest(&executed.result) {
                Some(rest) if claim.is_none() => change = rest,
                _ => return Ok(ChangeRun::Ran(executed)),
            },
            DeadlineRun::ClaimLost => return Ok(ChangeRun::ClaimLost),
            DeadlineRun::Gone(_) | DeadlineRun::Vetoed(_) => {
                return Err(internal(format!(
                    "a change of {type_name} ran nothing and was refused nothing"
                ))
                .into())
            }
        }
    }
}

/// The key of a change's row as the core takes it: the message's key as a
/// row read converts the key column (a UUID's base62 from either form).
fn change_key(table: &Table, key: &str) -> Result<String, Error> {
    match from_cell(Cell::Text(key.to_owned()), &table.key, table)? {
        Some(Value::String(key)) => Ok(key),
        Some(other) => Ok(other.to_string()),
        None => Err(internal(format!("{}'s change names no row's key", table.type_name)).into()),
    }
}

/// A change's message of the row `key` as the core's [`RowChange`]: its
/// write, its time, and its images before and after it, each mapped from
/// its columns to the core's names by the layout and converted as a row
/// read in `dialect` converts each column.
fn row_change(
    table: &Table,
    dialect: Dialect,
    key: &str,
    change: &TableChange,
) -> Result<RowChange, Error> {
    let write = match change.write.as_str() {
        "insert" => WriteKind::Insert,
        "update" => WriteKind::Update,
        "delete" => WriteKind::Delete,
        other => {
            return Err(internal(format!(
                "{}'s change of {key} is a write of {other}, which is no insert, update or delete",
                table.type_name
            ))
            .into())
        }
    };
    Ok(RowChange {
        write,
        at: change.at,
        before: row_image(table, dialect, &change.before)?,
        after: row_image(table, dialect, &change.after)?,
        resume: resume_of(&change.after)
            .or_else(|| resume_of(&change.before))
            .filter(|resume| !resume.is_null()),
    })
}

/// Where the command that ran a change message before left off, as
/// [`rest_of`] wrote it in an image: a JSON object, or SQLite's text of one.
/// `None` for a message none has run.
fn resume_of(image: &Value) -> Option<Value> {
    match image {
        Value::String(text) => serde_json::from_str::<Value>(text).ok()?.get(REST).cloned(),
        image => image.get(REST).cloned(),
    }
}

/// One image of a change, `None` for none (null, or JSON text of null): a
/// JSON object by column, or SQLite's text of one, each member a layout own
/// column mapped to its own field and each use's owned column to that use's
/// declared field, a member the layout does not map left out, and a value
/// with none absent.
fn row_image(table: &Table, dialect: Dialect, image: &Value) -> Result<Option<RowImage>, Error> {
    let parsed;
    let image = match image {
        Value::String(text) => {
            parsed = serde_json::from_str::<Value>(text).map_err(|error| {
                internal(format!(
                    "{}'s change holds an image that is no JSON: {error}",
                    table.type_name
                ))
            })?;
            &parsed
        }
        other => other,
    };
    let columns = match image {
        Value::Null => return Ok(None),
        Value::Object(columns) => columns,
        other => {
            return Err(internal(format!(
                "{}'s change holds an image that is no object: {other}",
                table.type_name
            ))
            .into())
        }
    };
    let value = |column: &Column| -> Result<Option<Value>, Error> {
        let Some(value) = columns.get(&column.column) else {
            return Ok(None);
        };
        Ok(from_cell(image_cell(dialect, value), column, table)?)
    };
    let mut row = RowImage::default();
    for column in &table.own {
        if let Some(value) = value(column)? {
            row.own.insert(column.field.clone(), value);
        }
    }
    for used in &table.uses {
        let mut values = Map::new();
        for field in &used.fields {
            if let Some(value) = value(&field.column)? {
                values.insert(field.name.clone(), value);
            }
        }
        if !values.is_empty() {
            row.owned.insert(used.id.clone(), values);
        }
    }
    Ok(Some(row))
}

/// A value of an image as the cell a row read in `dialect` reads of its
/// column: on Postgres the `to_jsonb` JSON `jsonb_build_object` wrote; on
/// SQLite the storage class `json_object` wrote it from, a string as TEXT,
/// an integer as INTEGER, any other number as REAL and a boolean as 1 or 0.
fn image_cell(dialect: Dialect, value: &Value) -> Cell {
    match (dialect, value) {
        (_, Value::Null) => Cell::Null,
        (Dialect::Postgres, value) => Cell::Json(value.clone()),
        (Dialect::Sqlite, Value::String(text)) => Cell::Text(text.clone()),
        (Dialect::Sqlite, Value::Bool(flag)) => Cell::Int(i64::from(*flag)),
        (Dialect::Sqlite, Value::Number(number)) => match number.as_i64() {
            Some(n) => Cell::Int(n),
            None => number.as_f64().map_or(Cell::Null, Cell::Real),
        },
        (Dialect::Sqlite, value) => Cell::Json(value.clone()),
    }
}

/// What the unit that applies a run's change set spends beside it.
#[derive(Clone, Copy)]
enum Spent<'a> {
    /// Nothing but what the command itself holds: a caller's command, or
    /// a deadline command run as a transcript runs it, which spends the
    /// arming it ran for by its `at`.
    Nothing,
    /// A due deadline's arming, by a worker's claim of its message or,
    /// without one, by its `at`: a row or a use the core finds gone spends
    /// it in a unit of its own, and a fire a guard vetoes with a claim
    /// releases its message.
    Deadline(Option<&'a Claim>),
    /// A change's message of the table's change queue, by a worker's claim
    /// of it (D103).
    Change(&'a Claim),
}

impl<'a> Spent<'a> {
    /// The worker's claim the unit spends, when it spends one.
    fn claim(self) -> Option<&'a Claim> {
        match self {
            Spent::Nothing => None,
            Spent::Deadline(claim) => claim,
            Spent::Change(claim) => Some(claim),
        }
    }
}

/// The runs of one command: each settles the core on fresh reads and
/// applies its change set as one unit, until a unit applies, a claim is
/// lost or the attempts run out. A deadline run ([`Spent::Deadline`])
/// spends a deadline whose row or use the core finds gone, and releases
/// one whose fire a guard vetoed with a claim, each in a unit of its own.
///
/// On a host with a formula evaluator, the rows a unit that applied left
/// with a stale formula are settled after it, in the same transaction
/// ([`crate::formulas`]).
async fn attempts<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    command: Command,
    options: &ExecuteOptions,
    spent: Spent<'_>,
) -> Result<DeadlineRun, Error> {
    let now = command.now;
    let mut stale = Vec::new();
    let ran = attempts_beside(host, store, type_name, command, options, spent, &mut stale).await?;
    if !stale.is_empty() {
        settle_stale(host, store, &stale, now).await?;
    }
    Ok(ran)
}

/// The runs of a command that spends nothing and settles no formula: a
/// settle's own.
pub(crate) async fn alone<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    command: Command,
    options: &ExecuteOptions,
) -> Result<DeadlineRun, Error> {
    let spent = Spent::Nothing;
    attempts_beside(
        host,
        store,
        type_name,
        command,
        options,
        spent,
        &mut Vec::new(),
    )
    .await
}

/// [`attempts`], with the rows left with a stale formula named in `stale`.
async fn attempts_beside<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    command: Command,
    options: &ExecuteOptions,
    spent: Spent<'_>,
    stale: &mut Vec<StaleRow>,
) -> Result<DeadlineRun, Error> {
    let table = table_of(host.layout, type_name)?;
    refuse_checked(host, type_name)?;
    let mut run = prepared(host, table, command, options)?;
    refuse_owned_writes(table, &run.action)?;
    loop {
        let error =
            match attempts_of(host, store, type_name, table, &run, options, spent, stale).await {
                Err(error) => error,
                ran => return ran,
            };
        // The unit the database refused is undone. The same merge again,
        // its commit put off, starts a run of its own.
        match store.constraint(&error) {
            Some(message) if held_in_draft(host.core, table, &mut run, &message)? => {}
            _ => return Err(error),
        }
    }
}

/// [`attempts_beside`] of a command that is ready to run.
#[allow(clippy::too_many_arguments)]
async fn attempts_of<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    table: &Table,
    run: &Command,
    options: &ExecuteOptions,
    spent: Spent<'_>,
    stale: &mut Vec<StaleRow>,
) -> Result<DeadlineRun, Error> {
    let claim = spent.claim();
    let deadline = matches!(spent, Spent::Deadline(_));
    let due = match &run.action {
        Action::Deadline {
            key,
            use_id,
            name,
            at,
            payload,
        } => Some(Due {
            table,
            queue: queue_of(table, use_id, name)?,
            key,
            use_id,
            name,
            at: *at,
            payload,
        }),
        _ => None,
    };
    // The queue whose claimed message the unit spends.
    let claimed = match (spent, &due) {
        (Spent::Change(_), _) => Some(changes_of(table)?.table.as_str()),
        (Spent::Deadline(Some(_)), Some(due)) => Some(due.queue.table.as_str()),
        _ => None,
    };
    for attempt in 1..=MAX_ATTEMPTS {
        let busy = |error| busy_or(store, error, type_name, run, attempt);
        let spend = match (&due, spent) {
            (_, Spent::Change(claim)) => Some(spend_claim(store.dialect(), table, claim)?),
            (Some(due), _) => Some(due.spend(store, run.now, claim).await.map_err(busy)?),
            (None, _) => None,
        };
        let (changes, answers, captures) =
            match settle(host, store, &table.spec, run, options.expected_version).await {
                Ok(settled) => settled,
                Err(Error::Refused(refusal)) if deadline && refusal.code == Code::NotFound => {
                    let (Some(due), Some(spend)) = (&due, spend) else {
                        return Err(Error::Refused(refusal));
                    };
                    if !due.gone(host, store).await.map_err(busy)? {
                        return Err(Error::Refused(refusal));
                    }
                    // The row or the use is gone, and so is the arming once
                    // this unit spends it.
                    if store.apply(&[spend]).await.map_err(busy)? {
                        return Ok(DeadlineRun::Gone(refusal));
                    }
                    if claim.is_some() {
                        return Ok(DeadlineRun::ClaimLost);
                    }
                    continue;
                }
                Err(Error::Refused(refusal)) if deadline && refusal.code == Code::Vetoed => {
                    let (Some(due), Some(claim)) = (&due, claim) else {
                        return Err(Error::Refused(refusal));
                    };
                    // A guard holds the fire: the message falls due again in a
                    // minute, as the engine's sweep tried it at every run, and
                    // its sub-table row stays pending (D103).
                    if store
                        .apply(&[due.release(store.dialect(), claim)])
                        .await
                        .map_err(busy)?
                    {
                        return Ok(DeadlineRun::Vetoed(refusal));
                    }
                    return Ok(DeadlineRun::ClaimLost);
                }
                Err(error) => return Err(busy(error)),
            };
        // A change another command goes on with keeps its message, which
        // goes back behind the ones that wait (#1315).
        let spend = match (&run.action, claim) {
            (Action::Change { change, .. }, Some(claim)) => match change.rest(&changes.result) {
                Some(rest) => Some(rest_of(store.dialect(), table, claim, &rest)?),
                None => spend,
            },
            _ => spend,
        };
        let mut statements = fences_of(host, store, &answers, &captures)?;
        statements.extend(
            statements_of(host.layout, store, type_name, run, &changes, options, spend)
                .await
                .map_err(busy)?,
        );
        if store.apply(&statements).await.map_err(busy)? {
            if let Some(created) = &options.created {
                let own = run.action.key();
                let made = changes.rows.iter().filter_map(|write| match write {
                    RowWrite::Create { key, .. } if write.type_name() == type_name => {
                        key.clone().filter(|key| Some(key.as_str()) != own)
                    }
                    _ => None,
                });
                let mut created = created.lock().unwrap_or_else(|held| held.into_inner());
                created.extend(made);
            }
            wake_queues(host, &changes, run.now);
            host.signal(&changes.signals);
            if host.formulas().is_some() {
                *stale = stale_rows(host.layout, run.action.key(), &changes, &answers);
            }
            let result = changes.result.clone();
            return Ok(DeadlineRun::Ran(Box::new(Executed {
                changes,
                result,
                key: run.action.key().map(str::to_owned),
                attempts: attempt,
            })));
        }
        // A row moved, a check failed, or the claim was spent before this
        // unit could spend it: a claim armed or cleared since, or claimed
        // again after its lease, runs nothing.
        if let (Some(queue), Some(claim)) = (claimed, claim) {
            if !claim_held(store, queue, claim).await.map_err(busy)? {
                return Ok(DeadlineRun::ClaimLost);
            }
        }
    }
    Err(busy_refusal(type_name, run, MAX_ATTEMPTS).into())
}

/// Tells the host's wake of what a unit that applied left a behavior worker
/// (D145, D151) or a `@searchable` indexing worker (D155, #604): each event,
/// on its row's table's event queue; each deadline it armed due within
/// [`crate::WAKE_HORIZON_MS`] of `now`, on its table's deadline queue; each
/// row it wrote, on its table's change queue and search queue; and each
/// sub-table row it wrote, on its sub-table's search queue. A queue is named
/// once, qualified with `layout.database` when set.
fn wake_queues(host: &Host<'_>, changes: &ChangeSet, now: i64) {
    let table = |type_name: &str| host.layout.types.get(type_name);
    let mut queues: Vec<&str> = Vec::new();
    for event in &changes.events {
        if let Some(events) = table(&event.row.type_name).and_then(|t| t.events.as_ref()) {
            queues.push(&events.queue);
        }
    }
    for change in &changes.deadlines {
        let DeadlineChange::Arm { row, at, .. } = change else {
            continue;
        };
        if at.saturating_sub(now) > crate::WAKE_HORIZON_MS {
            continue;
        }
        if let Some(deadlines) = table(&row.type_name).and_then(|t| t.deadlines.as_ref()) {
            queues.push(&deadlines.queue);
        }
    }
    for row in &changes.rows {
        if matches!(row, RowWrite::Gone { .. }) {
            continue;
        }
        if let Some(t) = table(row.type_name()) {
            // The change trigger writes nothing of a purge: the row was
            // gone to every reader before it (#1360).
            let heard = !matches!(row, RowWrite::Purge { .. });
            if let Some(written) = t.changes.as_ref().filter(|_| heard) {
                queues.push(&written.queue);
            }
            if let Some(search) = t.search_queue.as_deref().filter(|q| !q.is_empty()) {
                queues.push(search);
            }
        }
    }
    for write in &changes.sub_rows {
        if let Some(search) = table(&write.row.type_name)
            .and_then(|t| t.uses.iter().find(|u| u.id == write.use_id))
            .and_then(|u| u.table(&write.table))
            .and_then(|sub| sub.search_queue.as_deref())
            .filter(|q| !q.is_empty())
        {
            queues.push(search);
        }
    }
    let db = host.layout.database.as_deref().filter(|s| !s.is_empty());
    let mut woken: Vec<&str> = Vec::new();
    for queue in queues {
        if !woken.contains(&queue) {
            if let Some(db) = db {
                host.wake(&format!("{db}/{queue}"));
            } else {
                host.wake(queue);
            }
            woken.push(queue);
        }
    }
}

/// The change queue of a table a claimed change runs on, or an internal
/// refusal for a table the layout gives none.
fn changes_of(table: &Table) -> Result<&Changes, Error> {
    table.changes.as_ref().ok_or_else(|| {
        internal(format!(
            "a change of {type_name} ran with a claim of its message, and the behaviors' layout gives {type_name} no change queue",
            type_name = table.type_name
        ))
        .into()
    })
}

/// The statement that spends a claimed change, expecting one row: its
/// message of the table's change queue, by its id and its claim's token.
fn spend_claim(dialect: Dialect, table: &Table, claim: &Claim) -> Result<Statement, Error> {
    Ok(Statement::write(
        format!(
            "DELETE FROM {} WHERE {}",
            quote(&changes_of(table)?.table),
            claimed_where(dialect)
        ),
        vec![
            Bind::Text(claim.id.clone()),
            Bind::Text(claim.token.clone()),
        ],
    ))
}

/// The member of a change message's images that says where the command that
/// ran it before left off: no column has the name.
const REST: &str = "$resume";

/// The statement that puts back a claimed change message whose command left
/// some of the rows it concerns (#1315), expecting one row: ready again and
/// due now, behind the messages that wait, its attempts counted anew, its
/// claim gone, and where the command left off in its images.
fn rest_of(
    dialect: Dialect,
    table: &Table,
    claim: &Claim,
    rest: &RowChange,
) -> Result<Statement, Error> {
    let queue = changes_of(table)?;
    let (before, after) = (quote(&queue.before), quote(&queue.after));
    let now = match dialect {
        Dialect::Postgres => "now()",
        Dialect::Sqlite => "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')",
    };
    let set = |image: &str| match dialect {
        Dialect::Postgres => format!("jsonb_set({image}, '{{{REST}}}', $3::text::jsonb)"),
        Dialect::Sqlite => format!("json_set({image}, '$.\"{REST}\"', json(?3))"),
    };
    let resume = rest.resume.as_ref().unwrap_or(&Value::Null);
    Ok(Statement::write(
        format!(
            "UPDATE {} SET \"state\" = 'ready', \"attempts\" = 0, \"claim_token\" = NULL, \"claim_expires_at\" = NULL, \"due_at\" = {now}, \"updated_at\" = {now}, {before} = {}, {after} = {} WHERE {}",
            quote(&queue.table),
            set(&before),
            set(&after),
            claimed_where(dialect)
        ),
        vec![
            Bind::Text(claim.id.clone()),
            Bind::Text(claim.token.clone()),
            Bind::Text(resume.to_string()),
        ],
    ))
}

/// The deadline a deadline command runs: its row's table and its queue, the
/// row's key, the use, the name and the time it was armed to fall due at.
struct Due<'a> {
    table: &'a Table,
    queue: &'a Deadlines,
    key: &'a str,
    use_id: &'a str,
    name: &'a str,
    at: i64,
    payload: &'a Value,
}

impl Due<'_> {
    /// Whether the deadline's row or use is gone: the layout lists no such
    /// use of the table, or the table holds no live row of the key. A
    /// `not_found` the core gave while both are there is of something a
    /// rule reached, which the run refuses rather than spends.
    ///
    /// A deadline that purges ([`superschematic_rules::Declaration::purges`],
    /// #1360) runs on a row that is not live, and the core never says such a
    /// row is not found: what it found missing is something a rule reached.
    async fn gone<S: Store>(&self, host: &Host<'_>, store: &S) -> Result<bool, Error> {
        let Some(used) = self.table.uses.iter().find(|used| used.id == self.use_id) else {
            return Ok(true);
        };
        let declaration = host.core.declaration(&used.behavior);
        if declaration.is_some_and(|known| known.purges.iter().any(|name| name == self.name)) {
            return Ok(false);
        }
        Ok(read_row_of(store, self.table, self.key).await?.is_none())
    }

    /// A claim spends its message by id and token. Without one, read the
    /// live message before settling and bind its id to the spend so a
    /// replacement made while settling moves the entire unit.
    async fn spend<S: Store>(
        &self,
        store: &S,
        now: i64,
        claim: Option<&Claim>,
    ) -> Result<Statement, Error> {
        let dialect = store.dialect();
        let q = self.queue;
        if let Some(claim) = claim {
            return Ok(Statement::write(
                format!(
                    "DELETE FROM {} WHERE {}",
                    quote(&q.table),
                    claimed_where(dialect)
                ),
                vec![
                    Bind::Text(claim.id.clone()),
                    Bind::Text(claim.token.clone()),
                ],
            ));
        }
        let text = format!(
            "SELECT {}, {}, CAST(\"id\" AS TEXT) FROM {} WHERE {} = {} AND {} = {} AND {} = {} AND \"state\" IN ('ready', 'claimed')",
            quote(&q.at),
            quote(&q.payload),
            quote(&q.table),
            quote(&q.row_key),
            placeholder(dialect, 1),
            quote(&q.use_id),
            placeholder(dialect, 2),
            quote(&q.name),
            placeholder(dialect, 3)
        );
        let values = [
            key_value(self.table, self.key)?,
            Bind::Text(self.use_id.to_owned()),
            Bind::Text(self.name.to_owned()),
        ];
        let rows = store.query(&text, &values).await?;
        // An unclaimed deadline can be replaced at the very same time.
        // As well as the timestamp check the payload the worker read.
        let armed = rows.iter().find(|cells| {
            cells.first().and_then(integer_of) == Some(self.at)
                && match cells.get(1) {
                    Some(Cell::Null) => self.payload.is_null(),
                    Some(Cell::Json(value)) => value == self.payload,
                    Some(Cell::Text(text)) => serde_json::from_str::<Value>(text)
                        .is_ok_and(|value| value == *self.payload),
                    _ => false,
                }
        });
        let Some(Cell::Text(id)) = armed.and_then(|cells| cells.get(2)) else {
            return Err(Refusal::not_found(format!(
                "{} {} has no deadline {}.{} armed at {}",
                self.table.type_name, self.key, self.use_id, self.name, self.at
            ))
            .into());
        };
        if self.at > now {
            return Err(Refusal::invalid_argument(format!(
                "deadline {}.{} of {} {} falls due at {}, after {now}",
                self.use_id, self.name, self.table.type_name, self.key, self.at
            ))
            .into());
        }
        let bound = match dialect {
            Dialect::Postgres => "$1::uuid",
            Dialect::Sqlite => "?1",
        };
        Ok(Statement::write(
            format!(
                "DELETE FROM {} WHERE \"id\" = {bound} AND \"state\" IN ('ready', 'claimed')",
                quote(&q.table)
            ),
            vec![Bind::Text(id.clone())],
        ))
    }

    /// The statement that releases the claimed message of a vetoed fire,
    /// expecting one row: ready again, due in
    /// [`crate::VETOED_RETRY_SECONDS`], its claim's attempt given back, as
    /// D80's release counts none.
    fn release(&self, dialect: Dialect, claim: &Claim) -> Statement {
        let (attempts, due_at, now) = match dialect {
            Dialect::Postgres => (
                "GREATEST(\"attempts\" - 1, 0)",
                "now() + make_interval(secs => $3)",
                "now()",
            ),
            Dialect::Sqlite => (
                "MAX(\"attempts\" - 1, 0)",
                "strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '+' || (?3) || ' seconds')",
                "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')",
            ),
        };
        Statement::write(
            format!(
                "UPDATE {} SET \"state\" = 'ready', \"attempts\" = {attempts}, \"claim_token\" = NULL, \"claim_expires_at\" = NULL, \"due_at\" = {due_at}, \"updated_at\" = {now} WHERE {}",
                quote(&self.queue.table),
                claimed_where(dialect)
            ),
            vec![
                Bind::Text(claim.id.clone()),
                Bind::Text(claim.token.clone()),
                Bind::Int(VETOED_RETRY_SECONDS),
            ],
        )
    }
}

/// Whether a claim still holds its message of a queue's table: the
/// message's id and the claim's token, claimed.
async fn claim_held<S: Store>(store: &S, table: &str, claim: &Claim) -> Result<bool, Error> {
    let text = format!(
        "SELECT 1 FROM {} WHERE {}",
        quote(table),
        claimed_where(store.dialect())
    );
    let values = [
        Bind::Text(claim.id.clone()),
        Bind::Text(claim.token.clone()),
    ];
    Ok(!store.query(&text, &values).await?.is_empty())
}

/// The condition of a claimed message by its id and its claim's token.
fn claimed_where(dialect: Dialect) -> &'static str {
    match dialect {
        Dialect::Postgres => {
            "\"id\" = $1::uuid AND \"claim_token\" = $2::uuid AND \"state\" = 'claimed'"
        }
        Dialect::Sqlite => "\"id\" = ?1 AND \"claim_token\" = ?2 AND \"state\" = 'claimed'",
    }
}

/// A cell's integer: a deadline's `at` as a store reads it.
fn integer_of(cell: &Cell) -> Option<i64> {
    match cell {
        Cell::Int(n) => Some(*n),
        Cell::Real(x) if x.is_finite() && x.fract() == 0.0 => Some(*x as i64),
        Cell::Text(text) => text.trim().parse().ok(),
        Cell::Json(Value::Number(number)) => number.as_i64(),
        _ => None,
    }
}

/// The deadline queue of a table a deadline command runs on, or an internal
/// refusal for a table the layout gives none.
fn queue_of<'t>(table: &'t Table, use_id: &str, name: &str) -> Result<&'t Deadlines, Error> {
    table.deadlines.as_ref().ok_or_else(|| {
        internal(format!(
            "a deadline {use_id}.{name} of {type_name} ran, and the behaviors' layout gives {type_name} no deadline queue",
            type_name = table.type_name
        ))
        .into()
    })
}

/// Reads a row through the core as the caller (the core's read, D104's
/// step 4, #713) and returns each use's fields it computes through its
/// reads, by use id: a reader's own (Comments' unread). It runs no guard
/// and writes nothing.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub(crate) async fn run_read<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    key: &str,
    caller: Caller,
) -> Result<Map<String, Value>, Error> {
    let action = Action::Read {
        key: key.to_owned(),
    };
    let command = command_of(host, caller, action);
    let executed = execute(host, store, type_name, command, &ExecuteOptions::default()).await?;
    Ok(match executed.result {
        Value::Object(fields) => fields,
        _ => Map::new(),
    })
}

/// A read command loads its own live row before evaluating any view.
/// Fetch just those unfiltered row requests together through TenantStore.
/// Seed a separate answer set per command. In particular a subsequent
/// caller-scoped read of a different row on the page still runs its filter.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub(crate) async fn run_read_many<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    keys: &[String],
    caller: Caller,
) -> Result<Vec<Map<String, Value>>, Error> {
    let table = table_of(host.layout, type_name)?;
    refuse_checked(host, type_name)?;
    let store = TenantStore::new(store, host);
    let mut result = Vec::with_capacity(keys.len());
    // Stay under SQLite's legacy parameter limit with room for the tenant.
    for chunk in keys.chunks(512) {
        let rows = read_view_rows(&store, table, chunk)
            .await
            .map_err(|error| {
                let first = command_of(
                    host,
                    caller.clone(),
                    Action::Read {
                        key: chunk[0].clone(),
                    },
                );
                busy_or(&store, error, type_name, &first, 1)
            })?;
        let read = |key: &String| {
            let row = change_key(table, key).map(|wire| rows.get(&wire).cloned());
            let request = ReadRequest::row(type_name, key);
            let command = command_of(host, caller.clone(), Action::Read { key: key.clone() });
            let store = &store;
            async move {
                let mut answers = Answers::new();
                answers.answer(request, Answer::Row(row?));
                let (changes, _, _) =
                    settle_with_answers(host, store, &table.spec, &command, None, answers)
                        .await
                        .map_err(|error| busy_or(store, error, type_name, &command, 1))?;
                Ok::<_, Error>(match changes.result {
                    Value::Object(fields) => fields,
                    _ => Map::new(),
                })
            }
        };
        // Dependent reads still go through the normal host loop. Pipeline
        // independent rows in order on this same Postgres transaction.
        #[cfg(feature = "postgres")]
        if store.dialect() == Dialect::Postgres {
            use futures_util::stream::{self, StreamExt};
            let mut pending = stream::iter(chunk).map(read).buffered(32);
            while let Some(fields) = pending.next().await {
                result.push(fields?);
            }
            continue;
        }
        for key in chunk {
            result.push(read(key).await?);
        }
    }
    Ok(result)
}

#[cfg(any(feature = "postgres", feature = "sqlite"))]
async fn read_view_rows<S: Store>(
    store: &S,
    table: &Table,
    keys: &[String],
) -> Result<HashMap<String, Row>, Error> {
    let dialect = store.dialect();
    let mut binder = Binder::new(dialect);
    let mut places = Vec::with_capacity(keys.len());
    for key in keys {
        places.push(binder.bind(key_value(table, key)?));
    }
    let text = format!(
        "SELECT {} AS k, {} FROM {} WHERE {} IN ({}){}",
        selected(dialect, &table.key.column),
        row_list(dialect, table).join(", "),
        quote(&table.table),
        quote(&table.key.column),
        places.join(", "),
        live_and(table),
    );
    let mut rows = HashMap::with_capacity(keys.len());
    for cells in store.query(&text, &binder.values).await? {
        let mut cells = cells.into_iter();
        let key = match from_cell(cells.next().unwrap_or(Cell::Null), &table.key, table)? {
            Some(Value::String(key)) => key,
            Some(other) => other.to_string(),
            None => return Err(internal(format!("{} returned no row key", table.type_name)).into()),
        };
        let row = row_of(cells, table, &key)?;
        rows.insert(key, row);
    }
    Ok(rows)
}

/// Runs an operation of a use on a row with what the options give it
/// beside (its caller's preconditions) and returns its result.
#[allow(clippy::too_many_arguments)]
pub(crate) async fn run_operation<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    key: &str,
    use_id: &str,
    operation: &str,
    params: Value,
    caller: Caller,
    options: &ExecuteOptions,
) -> Result<Value, Error> {
    let params = if params.is_null() {
        Value::Object(Map::new())
    } else {
        params
    };
    let action = Action::Operation {
        key: key.to_owned(),
        use_id: use_id.to_owned(),
        operation: operation.to_owned(),
        params,
    };
    let command = command_of(host, caller, action);
    let executed = execute(host, store, type_name, command, options).await?;
    Ok(executed.result)
}

/// Runs an operation of a use on the table as a whole (D104), a command
/// without a row, with what the options give it beside, and returns its
/// result. The core runs it on no row: it reads the table's rows through
/// the read across a table and writes each row it reaches through a call
/// on that row, each fenced on its version as any row write is, so a run
/// that writes no row applies an empty unit. The core refuses the caller's
/// preconditions on it, since a precondition is a row's.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
#[allow(clippy::too_many_arguments)]
pub(crate) async fn run_table_operation<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    use_id: &str,
    operation: &str,
    params: Value,
    caller: Caller,
    options: &ExecuteOptions,
) -> Result<Value, Error> {
    let params = if params.is_null() {
        Value::Object(Map::new())
    } else {
        params
    };
    let action = Action::TableOperation {
        use_id: use_id.to_owned(),
        operation: operation.to_owned(),
        params,
    };
    let command = command_of(host, caller, action);
    let executed = execute(host, store, type_name, command, options).await?;
    Ok(executed.result)
}

/// Creates a row through the core and returns its key.
pub(crate) async fn run_create<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    own: Map<String, Value>,
    caller: Caller,
    options: &CreateOptions,
) -> Result<String, Error> {
    let action = Action::Create {
        id: options.id.clone(),
        own,
        params: options.params.clone(),
    };
    let command = command_of(host, caller, action);
    let executed = execute(host, store, type_name, command, &options.execute).await?;
    executed.key.ok_or_else(|| {
        internal(format!(
            "a create of {type_name} reached the adapter without a key"
        ))
        .into()
    })
}

/// Updates a row's own fields through the core with a merge patch.
pub(crate) async fn run_update<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    key: &str,
    patch: Map<String, Value>,
    caller: Caller,
    options: &ExecuteOptions,
) -> Result<(), Error> {
    let action = Action::Update {
        key: key.to_owned(),
        patch,
        list_ops: options.list_ops.clone(),
    };
    execute(
        host,
        store,
        type_name,
        command_of(host, caller, action),
        options,
    )
    .await?;
    Ok(())
}

/// Deletes a row through the core.
pub(crate) async fn run_delete<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    key: &str,
    caller: Caller,
    options: &ExecuteOptions,
) -> Result<(), Error> {
    let action = Action::Delete {
        key: key.to_owned(),
    };
    execute(
        host,
        store,
        type_name,
        command_of(host, caller, action),
        options,
    )
    .await?;
    Ok(())
}

/// Restores a soft-deleted row through the core (#1360) with a merge patch of
/// its own fields, and the rows its uses bring back with it.
pub(crate) async fn run_restore<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    key: &str,
    patch: Map<String, Value>,
    caller: Caller,
    options: &ExecuteOptions,
) -> Result<(), Error> {
    let action = Action::Restore {
        key: key.to_owned(),
        patch,
    };
    execute(
        host,
        store,
        type_name,
        command_of(host, caller, action),
        options,
    )
    .await?;
    Ok(())
}

/// Runs a create of a row through the core to its change set and applies
/// nothing, returning the owned fields the change set gives the row. A
/// change set that writes anything but the one row, or that reads under a
/// lock a fenced store could check only in a unit of its own, refuses the
/// create as internal.
pub(crate) async fn prepare_create<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    own: Map<String, Value>,
    caller: Caller,
    options: &CreateOptions,
) -> Result<Owned, Error> {
    let table = table_of(host.layout, type_name)?;
    refuse_checked(host, type_name)?;
    let action = Action::Create {
        id: options.id.clone().filter(|id| !id.is_empty()),
        own,
        params: options.params.clone(),
    };
    let mut command = command_of(host, caller, action);
    present(&mut command, &options.execute);
    refuse_owned_writes(table, &command.action)?;
    let store = TenantStore::new(store, host);
    let (changes, answers, captures) = settle(host, &store, &table.spec, &command, None)
        .await
        .map_err(|error| busy_or(&store, error, type_name, &command, 1))?;
    let alone = changes.sub_rows.is_empty()
        && changes.shared_rows.is_empty()
        && changes.events.is_empty()
        && changes.deadlines.is_empty();
    let owned = match changes.rows.as_slice() {
        [RowWrite::Create {
            type_name: created,
            owned,
            ..
        }] if alone && created == type_name => owned,
        _ => {
            return Err(internal(format!(
                "an upsert of {type_name} inserts the row a create of the core gives it, and that create writes more than the row; create the row with a create of its own"
            ))
            .into())
        }
    };
    if !fences_of(host, &store, &answers, &captures)?.is_empty() {
        return Err(internal(format!(
            "an upsert of {type_name} binds what a create of the core gives the row, and that create reads under a lock this store holds only in a unit of its own; create the row with a create of its own"
        ))
        .into());
    }
    Ok(owned.clone())
}

/// Reads a row of a type by its key as the core reads it; `None` when the
/// table holds no such row, or none that is live.
pub(crate) async fn read_row<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    key: &str,
) -> Result<Option<Row>, Error> {
    let store = TenantStore::new(store, host);
    read_row_of(&store, table_of(host.layout, type_name)?, key).await
}

/// Reads the rows of one sub-table of a use on a row of a type, as the core
/// reads them; none for a type the layout lacks.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub(crate) async fn read_sub_rows_of<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    key: &str,
    use_id: &str,
    table: &str,
) -> Result<Vec<SubRow>, Error> {
    let Some(of) = host.layout.table(type_name) else {
        return Ok(Vec::new());
    };
    let store = TenantStore::new(store, host);
    read_sub_rows(
        &store,
        of,
        sub_table_of(of, use_id, table)?,
        key,
        &SubRowsPage::new(),
    )
    .await
    .map(|(rows, _)| rows)
}

/// The command a wrapper builds: the caller, the host's time and a request
/// id of its own.
fn command_of(host: &Host<'_>, caller: Caller, action: Action) -> Command {
    Command::new(caller, host.now(), action).with_request(host.request())
}

/// The table of a type, or an internal refusal for a type the layout lacks.
fn table_of<'l>(layout: &'l Layout, type_name: &str) -> Result<&'l Table, Error> {
    layout.table(type_name).ok_or_else(|| {
        let known: Vec<&str> = layout.types.keys().map(String::as_str).collect();
        let held = if known.is_empty() {
            "none".to_owned()
        } else {
            known.join(", ")
        };
        internal(format!(
            "the behaviors' layout has no type {type_name}; it holds {held}"
        ))
        .into()
    })
}

/// Refuses a command on a type whose spec the layout's define check
/// refused, made once per layout and core.
fn refuse_checked(host: &Host<'_>, type_name: &str) -> Result<(), Error> {
    let refusals = host
        .layout
        .checked(host.core, |types| define_check(host.core, types));
    match refusals.get(type_name) {
        Some(refusal) => Err(refusal.clone().into()),
        None => Ok(()),
    }
}

/// The define check of each type's spec, as a binding's `check` runs it:
/// by a caller of no subject and no permissions, at time 0.
fn define_check(core: &Core, types: &BTreeMap<String, Table>) -> BTreeMap<String, Refusal> {
    let define = Command::new(Caller::default(), 0, Action::Define);
    types
        .iter()
        .filter_map(
            |(name, table)| match core.run(&table.spec, &define, &Answers::new()) {
                Step::Done(Outcome::Refused(refusal)) => Some((name.clone(), refusal)),
                _ => None,
            },
        )
        .collect()
}

/// The command as every run of it runs: a request id, the caller's
/// preconditions the options give, and a create's key.
fn prepared(
    host: &Host<'_>,
    table: &Table,
    mut command: Command,
    options: &ExecuteOptions,
) -> Result<Command, Error> {
    if command.request.is_empty() {
        command.request = host.request();
    }
    present(&mut command, options);
    if let Action::Create { id, .. } = &mut command.action {
        if id.as_deref().is_none_or(str::is_empty) {
            *id = Some(new_key(table, host.now())?);
        }
    }
    Ok(command)
}

/// Sets the caller's preconditions the options give on the command (D16,
/// D104), each over the command's own entry of the same use, and merges any
/// list deltas onto an update command (#814).
fn present(command: &mut Command, options: &ExecuteOptions) {
    for (use_id, entry) in &options.preconditions {
        command.preconditions.insert(use_id.clone(), entry.clone());
    }
    if let Action::Update { list_ops, .. } = &mut command.action {
        for (field, op) in &options.list_ops {
            list_ops.insert(field.clone(), op.clone());
        }
    }
}

/// A key for a create that names none at `now`: a UUID's wire form, of the
/// key's version, or a random UUID's text for a string key.
fn new_key(table: &Table, now: i64) -> Result<String, Refusal> {
    let key_type = table.key.type_name.as_str();
    if UUID_TYPES.contains(&key_type) {
        let key = match table.key.uuid_version {
            Some(7) => new_v7(now),
            _ => uuid::Uuid::new_v4(),
        };
        return Ok(base62(key.as_u128()));
    }
    if key_type == "string" {
        return Ok(uuid::Uuid::new_v4().to_string());
    }
    Err(Refusal::invalid_argument(format!(
        "a create of {} names no key, and the adapter makes none for a key of type {key_type}: pass the id",
        table.type_name
    )))
}

/// A version 7 UUID (RFC 9562): `now` in milliseconds, then random bits.
fn new_v7(now: i64) -> uuid::Uuid {
    let mut random = [0; 10];
    random.copy_from_slice(&uuid::Uuid::new_v4().as_bytes()[6..]);
    // A version 4 UUID's third group begins with its version, which the
    // builder writes over, and its fourth with its variant, which stays.
    uuid::Builder::from_unix_timestamp_millis(now.max(0).unsigned_abs(), &random).into_uuid()
}

/// Refuses a create or an update whose own fields name a field a behavior
/// owns under its field's IR name (`statusEnteredAt`), as the core refuses
/// one that names a field anchor's own field (rule `owned`): only the
/// behavior's operations change it. The anchor field itself is left to the
/// core, which refuses it in its own words.
fn refuse_owned_writes(table: &Table, action: &Action) -> Result<(), Error> {
    let (own, list_ops) = match action {
        Action::Create { own, .. } => (own, None),
        Action::Update {
            patch, list_ops, ..
        } => (patch, Some(list_ops)),
        Action::Restore { patch, .. } => (patch, None),
        _ => return Ok(()),
    };
    let own_fields: HashSet<&str> = table
        .own
        .iter()
        .map(|column| column.field.as_str())
        .collect();
    let issues: Vec<ValidationIssue> = table
        .uses
        .iter()
        .flat_map(|used| used.fields.iter().map(move |field| (used, field)))
        .filter(|(used, field)| {
            let name = field.column.field.as_str();
            !(field.value && used.anchor().is_some())
                && !own_fields.contains(name)
                && (own.contains_key(name) || list_ops.is_some_and(|ops| ops.contains_key(name)))
        })
        .map(|(used, field)| {
            let name = &field.column.field;
            ValidationIssue::new(
                name,
                "owned",
                format!(
                    "{name} is behavior {}'s field: only its operations change it",
                    used.behavior
                ),
            )
        })
        .collect();
    if issues.is_empty() {
        return Ok(());
    }
    Err(Refusal::invalid_instance(&table.type_name, issues).into())
}

/// Raw database cells of one sub-table row, kept for fenced checks on
/// SQLite and D1 (D103).
#[derive(Clone, Debug)]
struct RawSubRow {
    key: Cell,
    fields: Vec<Cell>,
}

/// Raw sub-table rows captured alongside an answer, for fenced checks on
/// beside-writing behaviors.
#[derive(Clone, Debug)]
enum RawSubRowsCapture {
    SubRows(Vec<RawSubRow>),
    Page(HashMap<(String, String, String), Vec<RawSubRow>>),
}

/// Runs the core until its outcome: answers each read through the store,
/// recording with it how many locks were held when it was made, and takes
/// each lock asked for. Returns the change set, the answers the core
/// decided on, and raw sub-table cell captures for fenced checks, or the
/// core's refusal.
async fn settle<S: Store>(
    host: &Host<'_>,
    store: &S,
    spec: &TypeSpec,
    command: &Command,
    expected: Option<i64>,
) -> Result<(ChangeSet, Answers, HashMap<ReadRequest, RawSubRowsCapture>), Error> {
    settle_with_answers(host, store, spec, command, expected, Answers::new()).await
}

async fn settle_with_answers<S: Store>(
    host: &Host<'_>,
    store: &S,
    spec: &TypeSpec,
    command: &Command,
    expected: Option<i64>,
    mut answers: Answers,
) -> Result<(ChangeSet, Answers, HashMap<ReadRequest, RawSubRowsCapture>), Error> {
    let bound = host.core.command(spec, command);
    let mut captures = HashMap::new();
    for _ in 0..MAX_ROUNDS {
        match bound.run(&answers) {
            Step::Done(Outcome::Refused(refusal)) => return Err(refusal.into()),
            Step::Done(Outcome::Changed(changes)) => return Ok((*changes, answers, captures)),
            Step::Read(requests) => {
                for request in requests {
                    let (answer, capture) = answer_of(host, store, &request).await?;
                    refuse_unexpected(spec, command, expected, &request, &answer)?;
                    if let Some(capture) = capture {
                        captures.insert(request.clone(), capture);
                    }
                    answers.answer(request, answer);
                }
            }
            Step::Lock(keys) => {
                for key in keys {
                    if !answers.holds(&key) {
                        store.lock(key.as_str()).await?;
                        answers.hold(key);
                    }
                }
            }
        }
    }
    Err(internal(format!(
        "{} of {}: the run still asked for reads or locks after {MAX_ROUNDS} rounds",
        command.action.name(),
        spec.name
    ))
    .into())
}

/// Refuses a command whose own row, as it reads it, is at another version
/// than the one its caller expects ([`ExecuteOptions::expected_version`]).
fn refuse_unexpected(
    spec: &TypeSpec,
    command: &Command,
    expected: Option<i64>,
    request: &ReadRequest,
    answer: &Answer,
) -> Result<(), Error> {
    let (Some(expected), ReadRequest::Row { type_name, key, .. }, Answer::Row(Some(row))) =
        (expected, request, answer)
    else {
        return Ok(());
    };
    if *type_name != spec.name || command.action.key() != Some(key) || row.version == expected {
        return Ok(());
    }
    let mut refusal = Refusal::new(
        Code::Conflict,
        format!(
            "{type_name} {key} is at version {}, not {expected}",
            row.version
        ),
    );
    refusal.class = crate::VERSION_CONFLICT.to_owned();
    Err(refusal.into())
}

/// The answer to one of the core's reads, through the store; a kind of
/// read the adapter does not take refuses the command as internal.
async fn answer_of<S: Store>(
    host: &Host<'_>,
    store: &S,
    request: &ReadRequest,
) -> Result<(Answer, Option<RawSubRowsCapture>), Error> {
    let layout = host.layout;
    match request {
        ReadRequest::Row {
            type_name,
            key,
            as_caller,
            write,
            deleted,
        } => {
            let whose = Whose::of(*as_caller, *write);
            Ok((
                Answer::Row(match layout.table(type_name) {
                    Some(table) => read_row_kept(host, store, table, key, whose, *deleted).await?,
                    None => None,
                }),
                None,
            ))
        }
        ReadRequest::Above { .. } | ReadRequest::Below { .. } => Ok((
            Answer::Linked(match walk_of(host, store.dialect(), request)? {
                Some(walk) => read_walk(store, walk).await?,
                None => LinkedRows::default(),
            }),
            None,
        )),
        ReadRequest::HasRows { type_name } => {
            let Some(table) = layout.table(type_name) else {
                return Ok((Answer::HasRows(false), None));
            };
            let text = format!(
                "SELECT 1 AS one FROM {}{} LIMIT 1",
                quote(&table.table),
                live_where(table)
            );
            Ok((
                Answer::HasRows(!store.query(&text, &[]).await?.is_empty()),
                None,
            ))
        }
        ReadRequest::Spec { type_name } => Ok((
            Answer::Spec(layout.table(type_name).map(|table| table.spec.clone())),
            None,
        )),
        ReadRequest::SubRows {
            type_name,
            key,
            use_id,
            table: name,
            ..
        } => {
            let Some(table) = layout.table(type_name) else {
                return Ok((Answer::SubRows(Vec::new()), None));
            };
            let sub = sub_table_of(table, use_id, name)?;
            let page = request.page().unwrap_or_default();
            let (rows, raw) = read_sub_rows(store, table, sub, key, &page).await?;
            Ok((Answer::SubRows(rows), Some(RawSubRowsCapture::SubRows(raw))))
        }
        // How many of a row's sub-table rows meet a condition (#587),
        // counted in SQL: every test of the condition maps, since the core
        // has no rows to apply one the adapter left out to.
        ReadRequest::Count {
            type_name,
            key,
            use_id,
            table: name,
            condition,
        } => {
            let Some(table) = layout.table(type_name) else {
                return Ok((Answer::Count(0), None));
            };
            let sub = sub_table_of(table, use_id, name)?;
            let count = count_sub_rows(store, table, sub, key, condition.as_ref()).await?;
            Ok((Answer::Count(count), None))
        }
        // Each write of a shared row is held to the version it was read at,
        // so the read needs no check of its own under a lock (D103's step 4).
        ReadRequest::SharedRow {
            type_name,
            use_id,
            table: name,
            key,
        } => {
            let table = table_of(layout, type_name)?;
            let shared = shared_table_of(table, use_id, name)?;
            Ok((
                Answer::SharedRow(read_shared_row(store, table, shared, key).await?),
                None,
            ))
        }
        ReadRequest::Linked {
            type_name,
            field,
            key,
            after,
            limit,
            as_caller,
        } => {
            let Some(table) = layout.table(type_name) else {
                return Ok((Answer::Linked(LinkedRows::default()), None));
            };
            Ok((
                Answer::Linked(
                    read_linked(
                        host,
                        store,
                        table,
                        field,
                        key,
                        after.as_deref(),
                        *limit,
                        *as_caller,
                    )
                    .await?,
                ),
                None,
            ))
        }
        ReadRequest::Holding {
            type_name,
            use_id,
            field,
            value,
            after,
            limit,
        } => {
            let Some(table) = layout.table(type_name) else {
                return Ok((Answer::Linked(LinkedRows::default()), None));
            };
            let column = owned_column_of(table, use_id, field)?;
            let value = to_column(value, column, table)?;
            Ok((
                Answer::Linked(
                    read_page(
                        host,
                        store,
                        table,
                        column,
                        value,
                        after.as_deref(),
                        *limit,
                        false,
                    )
                    .await?,
                ),
                None,
            ))
        }
        ReadRequest::Rows {
            type_name,
            equal,
            tables,
            after,
            limit,
        } => {
            let Some(table) = layout.table(type_name) else {
                return Ok((Answer::Linked(LinkedRows::default()), None));
            };
            let (page, raw_sub_rows) =
                read_rows(store, table, equal, tables, after.as_deref(), *limit).await?;
            let capture = if raw_sub_rows.is_empty() {
                None
            } else {
                Some(RawSubRowsCapture::Page(raw_sub_rows))
            };
            Ok((Answer::Linked(page), capture))
        }
        ReadRequest::Neighbor {
            type_name,
            use_id,
            field,
            equal,
            value,
            side,
            except,
        } => {
            let Some(table) = layout.table(type_name) else {
                return Ok((Answer::Linked(LinkedRows::default()), None));
            };
            let column = owned_column_of(table, use_id, field)?;
            Ok((
                Answer::Linked(
                    read_neighbor(
                        store,
                        table,
                        column,
                        &NeighborRead {
                            equal,
                            value,
                            side: *side,
                            except,
                        },
                    )
                    .await?,
                ),
                None,
            ))
        }
        // The layout's types that compose the behavior, in name order: an
        // operation of the namespace runs over them (D77's primitive 3).
        // The layout is one database's, and the table's API authorizes, so
        // the adapter leaves none out (D103).
        ReadRequest::Composing { behavior } => Ok((
            Answer::Specs(
                layout
                    .types
                    .values()
                    .filter(|table| {
                        table
                            .spec
                            .uses
                            .iter()
                            .any(|entry| entry.behavior == *behavior)
                    })
                    .map(|table| table.spec.clone())
                    .collect(),
            ),
            None,
        )),
        // The permissions each subject holds now (D200), from the layout's
        // identity tables.
        ReadRequest::Permissions { subjects, agents } => Ok((
            Answer::Permissions(
                crate::permissions::read_permissions(
                    store,
                    layout.permissions.as_ref(),
                    subjects,
                    agents,
                )
                .await?,
            ),
            None,
        )),
        other => Err(internal(format!(
            "the adapter answers no read of this kind: {}",
            json_of(other)
        ))
        .into()),
    }
}

/// A row by its key: its own columns and its audit columns as the core's
/// own fields and each use's owned columns as that use's owned fields, each
/// converted and a NULL column absent, a use with no value absent, and its
/// version.
async fn read_row_of<S: Store>(store: &S, table: &Table, key: &str) -> Result<Option<Row>, Error> {
    let dialect = store.dialect();
    let text = format!(
        "SELECT {} FROM {} WHERE {} = {}{}",
        row_list(dialect, table).join(", "),
        quote(&table.table),
        quote(&table.key.column),
        placeholder(dialect, 1),
        live_and(table)
    );
    let rows = store.query(&text, &[key_value(table, key)?]).await?;
    let Some(cells) = rows.into_iter().next() else {
        return Ok(None);
    };
    Ok(Some(row_of(cells.into_iter(), table, key)?))
}

/// Whose rows a read answers, as its request says (#1360).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Whose {
    /// Every row, a rule's own read.
    Anyones,
    /// The rows the command's caller may read.
    Readable,
    /// The rows the command's caller may write.
    Writable,
}

impl Whose {
    fn of(as_caller: bool, write: bool) -> Self {
        match (as_caller, write) {
            (true, true) => Whose::Writable,
            (true, false) => Whose::Readable,
            (false, _) => Whose::Anyones,
        }
    }
}

/// The conditions that keep a read of a table to the rows of `whose`, by
/// the host's read or write filter, their values bound after the ones the
/// binder holds. A host with neither keeps every row.
fn caller_conditions(
    host: &Host<'_>,
    table: &Table,
    whose: Whose,
    binder: &mut Binder,
) -> Result<Vec<String>, Error> {
    if whose == Whose::Anyones {
        return Ok(Vec::new());
    }
    let (conditions, values) = host
        .caller_filter(
            &table.type_name,
            binder.values.len(),
            whose == Whose::Writable,
        )
        .map_err(internal)?;
    binder.values.extend(values.iter().map(Bind::of_json));
    Ok(conditions
        .into_iter()
        .map(|condition| format!("({condition})"))
        .collect())
}

/// A row by its key as a read of one row asks for it: [`read_row_of`]'s
/// row, or with `deleted` the soft-deleted one in its place (#1360), when
/// the host's filter of `whose` rows keeps it, and none for one it does
/// not, as for a key the table holds no row of. A table with no soft delete
/// holds no deleted row.
async fn read_row_kept<S: Store>(
    host: &Host<'_>,
    store: &S,
    table: &Table,
    key: &str,
    whose: Whose,
    deleted: bool,
) -> Result<Option<Row>, Error> {
    if deleted && table.live.is_none() {
        return Ok(None);
    }
    let dialect = store.dialect();
    let mut binder = Binder::new(dialect);
    let at = binder.bind(key_value(table, key)?);
    let mut conditions = vec![format!("{} = {at}", quote(&table.key.column))];
    conditions.extend(state_of(table, deleted));
    conditions.extend(caller_conditions(host, table, whose, &mut binder)?);
    let text = format!(
        "SELECT {} FROM {} WHERE {}",
        row_list(dialect, table).join(", "),
        quote(&table.table),
        conditions.join(" AND ")
    );
    let rows = store.query(&text, &binder.values).await?;
    let Some(cells) = rows.into_iter().next() else {
        return Ok(None);
    };
    Ok(Some(row_of(cells.into_iter(), table, key)?))
}

/// The columns of a walk's own table, which no column of a schema's is named
/// as: the key of a row it reached, and how far that row is.
const WALK: &str = "\"_walk\"";
const WALK_KEY: &str = "\"_walk_key\"";
const WALK_DEPTH: &str = "\"_walk_depth\"";

/// A walk by an own field of a table that holds the key of another of its
/// rows ([`ReadRequest::Above`], [`ReadRequest::Below`], #1360), as the one
/// recursive statement that answers it and that a check of it runs again.
struct Walk<'t> {
    table: &'t Table,
    /// `WITH RECURSIVE ...`: each row reached by its key and its distance.
    with: String,
    /// The table's rows the walk reached that the read keeps, after its
    /// cursor: `FROM ... WHERE ...`.
    from: String,
    /// The rows' order: their distance and, below a row, their key.
    order: String,
    /// The most rows a page holds; `None` for a walk that has no pages.
    limit: Option<usize>,
    binder: Binder,
}

/// The walk a read asks for; `None` when no row answers it: a type the
/// layout lacks, and the deleted rows of a table with no soft delete. An own
/// field the table has no column for is internal.
///
/// Each step joins the table on its key (above) or on the field (below), so
/// the tenant rewrite holds every step to the tenant and not the answer
/// alone. The caller's filter is the answer's: a row the caller may read
/// under one it may not is answered. A row's field names one row at most, so
/// each row below is reached once, by one path, and a cycle comes back only
/// through the row the walk starts from: the walk leaves that row out, and so
/// ends. Above it, a cycle runs to the depth, which is the core's to find.
fn walk_of<'t>(
    host: &Host<'t>,
    dialect: Dialect,
    request: &ReadRequest,
) -> Result<Option<Walk<'t>>, Error> {
    let (type_name, field, key, depth, deleted) = match request {
        ReadRequest::Above {
            type_name,
            field,
            key,
            depth,
            ..
        } => (type_name, field, key, *depth, false),
        ReadRequest::Below {
            type_name,
            field,
            key,
            depth,
            deleted,
            ..
        } => (type_name, field, key, *depth, *deleted),
        other => {
            return Err(internal(format!(
                "no walk is a read of this kind: {}",
                json_of(other)
            ))
            .into())
        }
    };
    let layout: &'t Layout = host.layout;
    let Some(table) = layout.table(type_name) else {
        return Ok(None);
    };
    if deleted && table.live.is_none() {
        return Ok(None);
    }
    let column = own_column_of(table, field)?;
    let mut binder = Binder::new(dialect);
    let (rows, id, link) = (
        quote(&table.table),
        quote(&table.key.column),
        quote(&column.column),
    );
    let state = state_of(table, deleted)
        .map(|state| format!(" AND {state}"))
        .unwrap_or_default();
    let mut conditions = vec![format!("{WALK_DEPTH} <= {depth}")];
    let (with, whose, order, limit) = match request {
        ReadRequest::Below {
            after,
            limit,
            as_caller,
            write,
            ..
        } => {
            let of = binder.bind(to_column(&Value::String(key.clone()), column, table)?);
            let start = binder.bind(key_value(table, key)?);
            let with = format!(
                "WITH RECURSIVE {WALK} ({WALK_KEY}, {WALK_DEPTH}) AS (SELECT {id}, 1 FROM {rows} WHERE {link} = {of} AND {id} <> {start}{state} UNION ALL SELECT {id}, {WALK_DEPTH} + 1 FROM {WALK} JOIN {rows} ON {link} = {WALK_KEY} WHERE {WALK_DEPTH} < {depth} AND {id} <> {start}{state})"
            );
            if let Some(after) = after {
                let last = binder.bind(key_value(table, &after.key)?);
                conditions.push(format!(
                    "({WALK_DEPTH} > {at} OR ({WALK_DEPTH} = {at} AND {id} > {last}))",
                    at = after.depth
                ));
            }
            (
                with,
                Whose::of(*as_caller, *write),
                format!("{WALK_DEPTH}, {id}"),
                Some(*limit),
            )
        }
        ReadRequest::Above { as_caller, .. } => {
            // The row the walk starts from may be live or deleted, and every
            // row above it is live.
            let of = binder.bind(key_value(table, key)?);
            let with = format!(
                "WITH RECURSIVE {WALK} ({WALK_KEY}, {WALK_DEPTH}) AS (SELECT {link}, 1 FROM {rows} WHERE {id} = {of} UNION ALL SELECT {link}, {WALK_DEPTH} + 1 FROM {WALK} JOIN {rows} ON {id} = {WALK_KEY} WHERE {WALK_DEPTH} < {depth}{state})"
            );
            (
                with,
                Whose::of(*as_caller, false),
                WALK_DEPTH.to_owned(),
                None,
            )
        }
        _ => return Ok(None),
    };
    conditions.extend(state_of(table, deleted));
    conditions.extend(caller_conditions(host, table, whose, &mut binder)?);
    Ok(Some(Walk {
        table,
        with,
        from: format!(
            "FROM {WALK} JOIN {rows} ON {id} = {WALK_KEY} WHERE {}",
            conditions.join(" AND ")
        ),
        order,
        limit,
        binder,
    }))
}

/// The rows of a walk, nearest first, each with its distance and read as a
/// row read reads it, and whether more follow the page.
async fn read_walk<S: Store>(store: &S, walk: Walk<'_>) -> Result<LinkedRows, Error> {
    let table = walk.table;
    let dialect = store.dialect();
    let page = walk
        .limit
        .map(|limit| format!(" LIMIT {}", limit.saturating_add(1)))
        .unwrap_or_default();
    let text = format!(
        "{} SELECT {} AS k, {WALK_DEPTH} AS d, {} {} ORDER BY {}{page}",
        walk.with,
        selected(dialect, &table.key.column),
        row_list(dialect, table).join(", "),
        walk.from,
        walk.order,
    );
    let mut found = LinkedRows::default();
    for cells in store.query(&text, &walk.binder.values).await? {
        if walk.limit == Some(found.rows.len()) {
            found.more = true;
            break;
        }
        let mut cells = cells.into_iter();
        let at = match from_cell(cells.next().unwrap_or(Cell::Null), &table.key, table)? {
            Some(Value::String(at)) => at,
            Some(other) => other.to_string(),
            None => continue,
        };
        let depth = cells
            .next()
            .as_ref()
            .and_then(integer_of)
            .and_then(|depth| u32::try_from(depth).ok())
            .ok_or_else(|| {
                internal(format!(
                    "a walk of {} read no distance of {at}",
                    table.type_name
                ))
            })?;
        let row = row_of(cells, table, &at)?;
        found.rows.push(KeyedRow::new(at, row).at_depth(depth));
    }
    Ok(found)
}

/// The check of a walk read under a lock (#1360): the same walk still
/// reaches the same rows at the same distances and versions and, as far as
/// the page read, no others, with more after it when there were. It is one
/// condition however many rows the walk read, whose own statement walks once.
fn walk_fence(mut walk: Walk<'_>, page: &LinkedRows) -> Result<Statement, Error> {
    let table = walk.table;
    held_by_version(table, page)?;
    let count = page.rows.len();
    let mut held = vec![format!(
        "COUNT(*) {} {count}",
        if page.more { ">" } else { "=" }
    )];
    if let Some(last) = page.rows.last() {
        let mut rows = Vec::with_capacity(count);
        for keyed in &page.rows {
            let at = walk.binder.bind(key_value(table, &keyed.key)?);
            rows.push(format!(
                "({}, {at}, {})",
                keyed.depth.unwrap_or_default(),
                keyed.row.version
            ));
        }
        let id = quote(&table.key.column);
        held.push(format!(
            "SUM(CASE WHEN ({WALK_DEPTH}, {id}, {}) IN (VALUES {}) THEN 1 ELSE 0 END) = {count}",
            quote(&table.version),
            rows.join(", ")
        ));
        if page.more {
            let at = walk.binder.bind(key_value(table, &last.key)?);
            held.push(format!(
                "SUM(CASE WHEN {WALK_DEPTH} < {depth} OR ({WALK_DEPTH} = {depth} AND {id} <= {at}) THEN 1 ELSE 0 END) = {count}",
                depth = last.depth.unwrap_or_default()
            ));
        }
    }
    Ok(Statement::check(
        format!(
            "({} SELECT {} {})",
            walk.with,
            held.join(" AND "),
            walk.from
        ),
        walk.binder.values,
    ))
}

/// The select list of a row read: each own column, then each audit
/// column (D104), then each use's owned columns, each under an alias of its
/// place, so no two columns' names meet in the row, and the version last.
fn row_list(dialect: Dialect, table: &Table) -> Vec<String> {
    let owned = table
        .uses
        .iter()
        .flat_map(|used| used.fields.iter().map(|field| &field.column));
    let mut list: Vec<String> = table
        .own
        .iter()
        .chain(&table.audit)
        .chain(owned)
        .enumerate()
        .map(|(i, column)| format!("{} AS c{i}", selected(dialect, &column.column)))
        .collect();
    // A table the layout holds read-only, which composes no behavior and a
    // use reads (D152), has no version column; its rows read at 0.
    if table.version.is_empty() {
        list.push("0 AS v".to_owned());
    } else {
        list.push(format!("{} AS v", quote(&table.version)));
    }
    list
}

/// A row from the cells of [`row_list`], in its order: an audit column
/// among the own fields, by its field.
fn row_of(mut cells: impl Iterator<Item = Cell>, table: &Table, key: &str) -> Result<Row, Error> {
    let mut next = |column: &Column| from_cell(cells.next().unwrap_or(Cell::Null), column, table);
    let mut row = Row::default();
    for column in table.own.iter().chain(&table.audit) {
        if let Some(value) = next(column)? {
            row.own.insert(column.field.clone(), value);
        }
    }
    for used in &table.uses {
        let mut values = Map::new();
        for field in &used.fields {
            if let Some(value) = next(&field.column)? {
                values.insert(field.name.clone(), value);
            }
        }
        if !values.is_empty() {
            row.owned.insert(used.id.clone(), values);
        }
    }
    row.version = version_of(cells.next(), table, key)?;
    Ok(row)
}

/// One page of the rows of a table whose own field `field` holds `key`
/// (D103), as [`read_page`] reads it. A field the table has no own column
/// for is internal.
#[allow(clippy::too_many_arguments)]
async fn read_linked<S: Store>(
    host: &Host<'_>,
    store: &S,
    table: &Table,
    field: &str,
    key: &str,
    after: Option<&str>,
    limit: usize,
    as_caller: bool,
) -> Result<LinkedRows, Error> {
    let column = own_column_of(table, field)?;
    let value = to_column(&Value::String(key.to_owned()), column, table)?;
    read_page(host, store, table, column, value, after, limit, as_caller).await
}

/// The column of an own field, or an internal refusal for one the layout
/// lacks.
fn own_column_of<'t>(table: &'t Table, field: &str) -> Result<&'t Column, Error> {
    table
        .own
        .iter()
        .find(|column| column.field == field)
        .ok_or_else(|| {
            internal(format!(
                "{} has no own field {field} in the behaviors' layout",
                table.type_name
            ))
            .into()
        })
}

/// The column of a use's owned field by the use's id and the field's
/// declared name, or an internal refusal for one the layout lacks: what a
/// read of the rows whose use's field holds a value compares (D104).
fn owned_column_of<'t>(table: &'t Table, use_id: &str, field: &str) -> Result<&'t Column, Error> {
    let Some(used) = table.uses.iter().find(|used| used.id == use_id) else {
        return Err(internal(format!(
            "{} has no use {use_id} in the behaviors' layout",
            table.type_name
        ))
        .into());
    };
    match used.fields.iter().find(|owned| owned.name == field) {
        Some(owned) => Ok(&owned.column),
        None => Err(internal(format!(
            "{}'s use {use_id} ({}) has no field {field} in the behaviors' layout",
            table.type_name, used.behavior
        ))
        .into()),
    }
}

/// One page of the rows of a table whose column holds a value, bound as
/// the column binds it: live rows alone on a soft-deletable table, in the
/// key column's order, after the key `after` when given, at most `limit`,
/// each by its key as the key column reads (a UUID's base62) and read as a
/// row read reads it, and whether more follow. What a linked read (an own
/// field holding a row's key, D103) and a holding read (a use's owned
/// field holding a value, D104) each read.
#[allow(clippy::too_many_arguments)]
async fn read_page<S: Store>(
    host: &Host<'_>,
    store: &S,
    table: &Table,
    column: &Column,
    value: Bind,
    after: Option<&str>,
    limit: usize,
    as_caller: bool,
) -> Result<LinkedRows, Error> {
    let dialect = store.dialect();
    let mut values = vec![value];
    let mut text = format!(
        "SELECT {} AS k, {} FROM {} WHERE {} = {}{}",
        selected(dialect, &table.key.column),
        row_list(dialect, table).join(", "),
        quote(&table.table),
        quote(&column.column),
        placeholder(dialect, 1),
        live_and(table)
    );
    if let Some(after) = after {
        values.push(key_value(table, after)?);
        text.push_str(&format!(
            " AND {} > {}",
            quote(&table.key.column),
            placeholder(dialect, 2)
        ));
    }
    if as_caller {
        let (conditions, extra) = host
            .caller_filter(&table.type_name, values.len(), false)
            .map_err(internal)?;
        for condition in conditions {
            text.push_str(&format!(" AND ({condition})"));
        }
        for v in extra {
            values.push(Bind::of_json(&v));
        }
    }
    text.push_str(&format!(
        " ORDER BY {} LIMIT {}",
        quote(&table.key.column),
        limit.saturating_add(1)
    ));
    let mut page = LinkedRows::default();
    for cells in store.query(&text, &values).await? {
        if page.rows.len() == limit {
            page.more = true;
            break;
        }
        let mut cells = cells.into_iter();
        let at = match from_cell(cells.next().unwrap_or(Cell::Null), &table.key, table)? {
            Some(Value::String(at)) => at,
            Some(other) => other.to_string(),
            None => continue,
        };
        let row = row_of(cells, table, &at)?;
        page.rows.push(KeyedRow::new(at, row));
    }
    Ok(page)
}

/// One page of a table's live rows (D104), what a rule over a table's rows
/// reads (Pool's pick): each own field `equal` names held to its value,
/// bound as the field's column binds a command's value of it (a UUID in
/// either form as its column's), or to no value for a null; in the key
/// column's order, after the key `after` when given, at most `limit`, each
/// read as a row read reads it, and whether more follow; and with each row
/// the rows of each sub-table `tables` names, by use id and then the
/// table's declared name, an empty list for a row that has none. Equality
/// over own columns is the only rule the adapter learns: the core checks
/// it again and applies every other. A UUID field's value that is no UUID,
/// which no column of it can hold, matches no row. A field the table has
/// no own column for, and a use or a sub-table the layout lacks, are
/// internal.
type PageRawSubRows = HashMap<(String, String, String), Vec<RawSubRow>>;

/// The conditions that a row's own fields hold every value of `equal`, a
/// null as no value, each bound as its column binds it: what a read across
/// a table ([`read_rows`]) and a neighbor read ([`read_neighbor`]) keep.
/// `None` when a UUID field's value is no UUID, which no row holds. A
/// field the table has no own column for is internal.
fn equal_conditions(
    table: &Table,
    equal: &Map<String, Value>,
    binder: &mut Binder,
) -> Result<Option<Vec<String>>, Error> {
    let mut conditions = Vec::new();
    for (field, value) in equal {
        let Some(column) = table.own.iter().find(|column| column.field == *field) else {
            return Err(internal(format!(
                "{} has no own field {field} in the behaviors' layout",
                table.type_name
            ))
            .into());
        };
        if value.is_null() {
            conditions.push(format!("{} IS NULL", quote(&column.column)));
        } else if UUID_TYPES.contains(&column.type_name.as_str())
            && !value
                .as_str()
                .is_some_and(|text| uuid_value(text).is_some())
        {
            return Ok(None);
        } else {
            let at = binder.bind(to_column(value, column, table)?);
            conditions.push(format!("{} = {at}", quote(&column.column)));
        }
    }
    Ok(Some(conditions))
}

/// The row a neighbor read asks for (#1316): the one live row of a table
/// whose own fields hold `equal`'s values, whose key is none of `except`
/// and whose column holds the nearest value strictly on `side` of `value`,
/// the lowest key first among rows that hold one value; read as a row read
/// reads it. The column is compared and ordered by its bytes, as the keys
/// an Ordered position holds are made to sort, under the collation the
/// layout gives that column, so the index on it answers the read from the
/// value on and the table is not read for it. The adapter reads a neighbor
/// in the order of a string column alone, which is what asks for one, and
/// refuses any other as internal rather than order it some other way; a
/// value that is no string is beside no row.
async fn read_neighbor<S: Store>(
    store: &S,
    table: &Table,
    column: &Column,
    asked: &NeighborRead<'_>,
) -> Result<LinkedRows, Error> {
    let dialect = store.dialect();
    let Some(found) = neighbor_of(dialect, table, column, asked)? else {
        return Ok(LinkedRows::default());
    };
    let text = format!(
        "SELECT {} AS k, {} {}",
        selected(dialect, &table.key.column),
        row_list(dialect, table).join(", "),
        found.from,
    );
    let mut read = LinkedRows::default();
    for cells in store.query(&text, &found.binder.values).await? {
        let mut cells = cells.into_iter();
        let at = match from_cell(cells.next().unwrap_or(Cell::Null), &table.key, table)? {
            Some(Value::String(at)) => at,
            Some(other) => other.to_string(),
            None => continue,
        };
        let row = row_of(cells, table, &at)?;
        read.rows.push(KeyedRow::new(at, row));
        break;
    }
    Ok(read)
}

/// What a neighbor read asks of its table, as the request holds it.
struct NeighborRead<'a> {
    equal: &'a Map<String, Value>,
    value: &'a Value,
    side: Side,
    except: &'a [String],
}

/// The one row of a neighbor read: its statement from its FROM on, and what
/// that binds.
struct NeighborRow {
    from: String,
    binder: Binder,
}

/// The row a neighbor read asks for, or `None` where no row can be one.
fn neighbor_of(
    dialect: Dialect,
    table: &Table,
    column: &Column,
    asked: &NeighborRead<'_>,
) -> Result<Option<NeighborRow>, Error> {
    if column.type_name != "string" || column.convert.is_some() || column.list {
        return Err(internal(format!(
            "the adapter reads a neighbor in the order of a string field alone, and {}.{} is {}",
            table.type_name, column.field, column.type_name
        ))
        .into());
    }
    let Some(at) = asked.value.as_str() else {
        return Ok(None);
    };
    let mut binder = Binder::new(dialect);
    let Some(mut conditions) = equal_conditions(table, asked.equal, &mut binder)? else {
        return Ok(None);
    };
    if let Some(live) = &table.live {
        conditions.push(format!("{} IS NULL", quote(&live.column)));
    }
    let held = match dialect {
        Dialect::Postgres => format!("{} COLLATE \"C\"", quote(&column.column)),
        Dialect::Sqlite => format!("{} COLLATE BINARY", quote(&column.column)),
    };
    let (test, direction) = match asked.side {
        Side::Before => ("<", "DESC"),
        Side::After => (">", "ASC"),
    };
    let bound = binder.bind(Bind::Text(at.to_owned()));
    conditions.push(format!("{held} {test} {bound}"));
    for key in asked.except {
        let bound = binder.bind(key_value(table, key)?);
        conditions.push(format!("{} <> {bound}", quote(&table.key.column)));
    }
    let from = format!(
        "FROM {} WHERE {} ORDER BY {held} {direction}, {} LIMIT 1",
        quote(&table.table),
        conditions.join(" AND "),
        quote(&table.key.column),
    );
    Ok(Some(NeighborRow { from, binder }))
}

/// The check that a neighbor read under a lock still answers what it did
/// (#1360: Tree's moveTo places a row through Ordered under the tree's
/// locks): the same read finds the same row, at the version read, so none
/// came between it and the value, or still finds none.
fn neighbor_fence(
    table: &Table,
    mut found: NeighborRow,
    page: &LinkedRows,
) -> Result<Statement, Error> {
    held_by_version(table, page)?;
    let Some(keyed) = page.rows.first() else {
        return Ok(Statement::check(
            format!("NOT EXISTS (SELECT 1 {})", found.from),
            found.binder.values,
        ));
    };
    let key = found.binder.bind(key_value(table, &keyed.key)?);
    let version = found.binder.bind(Bind::Int(keyed.row.version));
    Ok(Statement::check(
        format!(
            "EXISTS (SELECT 1 FROM (SELECT {} AS k, {} AS v {}) AS n WHERE n.k = {key} AND n.v = {version})",
            quote(&table.key.column),
            quote(&table.version),
            found.from
        ),
        found.binder.values,
    ))
}

async fn read_rows<S: Store>(
    store: &S,
    table: &Table,
    equal: &Map<String, Value>,
    tables: &[TableRef],
    after: Option<&str>,
    limit: usize,
) -> Result<(LinkedRows, PageRawSubRows), Error> {
    let subs = tables
        .iter()
        .map(|named| Ok((named, sub_table_of(table, &named.use_id, &named.table)?)))
        .collect::<Result<Vec<_>, Error>>()?;
    let dialect = store.dialect();
    let mut binder = Binder::new(dialect);
    let Some(mut conditions) = equal_conditions(table, equal, &mut binder)? else {
        return Ok((LinkedRows::default(), HashMap::new()));
    };
    if let Some(live) = &table.live {
        conditions.push(format!("{} IS NULL", quote(&live.column)));
    }
    if let Some(after) = after {
        let at = binder.bind(key_value(table, after)?);
        conditions.push(format!("{} > {at}", quote(&table.key.column)));
    }
    let condition = if conditions.is_empty() {
        String::new()
    } else {
        format!(" WHERE {}", conditions.join(" AND "))
    };
    let text = format!(
        "SELECT {} AS k, {} FROM {}{condition} ORDER BY {} LIMIT {}",
        selected(dialect, &table.key.column),
        row_list(dialect, table).join(", "),
        quote(&table.table),
        quote(&table.key.column),
        limit.saturating_add(1)
    );
    let mut page = LinkedRows::default();
    for cells in store.query(&text, &binder.values).await? {
        if page.rows.len() == limit {
            page.more = true;
            break;
        }
        let mut cells = cells.into_iter();
        let at = match from_cell(cells.next().unwrap_or(Cell::Null), &table.key, table)? {
            Some(Value::String(at)) => at,
            Some(other) => other.to_string(),
            None => continue,
        };
        let row = row_of(cells, table, &at)?;
        page.rows.push(KeyedRow::new(at, row));
    }
    let mut raw_sub_rows = HashMap::new();
    for (named, sub) in subs {
        read_page_sub_rows(store, table, sub, named, &mut page, &mut raw_sub_rows).await?;
    }
    Ok((page, raw_sub_rows))
}

/// The rows of one use's sub-table for every row of a page of a read
/// across a table (D104), in one read: each row's in key order (by code
/// point, as [`read_sub_rows`] orders them), set on the row under the
/// use's id and the table's declared name, an empty list for a row that
/// has none, each converted as a sub-table row read converts it.
async fn read_page_sub_rows<S: Store>(
    store: &S,
    table: &Table,
    sub: &SubTable,
    named: &TableRef,
    page: &mut LinkedRows,
    raw_sub_rows: &mut PageRawSubRows,
) -> Result<(), Error> {
    for keyed in &mut page.rows {
        keyed
            .tables
            .entry(named.use_id.clone())
            .or_default()
            .insert(named.table.clone(), Vec::new());
        raw_sub_rows.insert(
            (keyed.key.clone(), named.use_id.clone(), named.table.clone()),
            Vec::new(),
        );
    }
    if page.rows.is_empty() {
        return Ok(());
    }
    let dialect = store.dialect();
    let mut binder = Binder::new(dialect);
    let mut keys = Vec::with_capacity(page.rows.len());
    for keyed in &page.rows {
        keys.push(binder.bind(key_value(table, &keyed.key)?));
    }
    let list: Vec<String> = std::iter::once(&sub.key)
        .chain(&sub.fields)
        .enumerate()
        .map(|(i, field)| format!("{} AS c{i}", selected(dialect, &field.column.column)))
        .collect();
    let order = match dialect {
        Dialect::Postgres => " COLLATE \"C\"",
        Dialect::Sqlite => "",
    };
    let text = format!(
        "SELECT {} AS r, {} FROM {} WHERE {} IN ({}) ORDER BY {}, {}{order}",
        selected(dialect, &sub.row),
        list.join(", "),
        quote(&sub.table),
        quote(&sub.row),
        keys.join(", "),
        quote(&sub.row),
        quote(&sub.key.column.column)
    );
    // Each row's place in the page, by its key as the core holds it.
    let places: HashMap<String, usize> = page
        .rows
        .iter()
        .enumerate()
        .map(|(place, keyed)| (keyed.key.clone(), place))
        .collect();
    for cells in store.query(&text, &binder.values).await? {
        let mut cells = cells.into_iter();
        let of = match from_cell(cells.next().unwrap_or(Cell::Null), &table.key, table)? {
            Some(Value::String(of)) => of,
            Some(other) => other.to_string(),
            None => continue,
        };
        let raw_key = cells.next().unwrap_or(Cell::Null);
        let at = match from_cell(raw_key.clone(), &sub.key.column, table)? {
            Some(Value::String(at)) => at,
            Some(other) => other.to_string(),
            None => continue,
        };
        let mut values = Map::new();
        let mut raw_fields = Vec::with_capacity(sub.fields.len());
        for field in &sub.fields {
            let cell = cells.next().unwrap_or(Cell::Null);
            raw_fields.push(cell.clone());
            if let Some(value) = from_cell(cell, &field.column, table)? {
                values.insert(field.name.clone(), value);
            }
        }
        let Some(&place) = places.get(&of) else {
            continue;
        };
        if let Some(rows) = page.rows[place]
            .tables
            .get_mut(&named.use_id)
            .and_then(|tables| tables.get_mut(&named.table))
        {
            rows.push(SubRow { key: at, values });
        }
        if let Some(raw_rows) =
            raw_sub_rows.get_mut(&(of, named.use_id.clone(), named.table.clone()))
        {
            raw_rows.push(RawSubRow {
                key: raw_key,
                fields: raw_fields,
            });
        }
    }
    Ok(())
}

/// The rows a page of a use's sub-table on one row selects (#1360), and
/// where it is cut.
struct SubRange {
    /// `FROM <table> WHERE ...`: the row, the condition's tests the adapter
    /// maps, and the key the page starts after.
    from: String,
    /// Its binds, the row's key first.
    binds: Vec<Bind>,
    /// The page's limit, unless a test of the condition was left out: the
    /// core applies that one to the rows it is answered, so they are not
    /// cut before.
    limit: Option<usize>,
}

/// The sub-table's key column in the order a page is read in: by code point,
/// as the core's reference host orders the rows.
fn sub_key_order(dialect: Dialect, sub: &SubTable) -> String {
    let key = quote(&sub.key.column.column);
    match dialect {
        Dialect::Postgres => format!("{key} COLLATE \"C\""),
        Dialect::Sqlite => key,
    }
}

/// The range a page of a use's sub-table selects on one row.
fn sub_range(
    dialect: Dialect,
    table: &Table,
    sub: &SubTable,
    key: &str,
    page: &SubRowsPage,
) -> Result<SubRange, Error> {
    let (clauses, mut binds, whole) = match &page.condition {
        Some(condition) => page_clauses(dialect, table, sub, condition, 2)?,
        None => (Vec::new(), Vec::new(), true),
    };
    binds.insert(0, key_value(table, key)?);
    let mut from = format!(
        "FROM {} WHERE {} = {}{}",
        quote(&sub.table),
        quote(&sub.row),
        placeholder(dialect, 1),
        and_clauses(&clauses)
    );
    if let Some(after) = &page.after {
        binds.push(to_column(
            &Value::String(after.clone()),
            &sub.key.column,
            table,
        )?);
        from.push_str(&format!(
            " AND {} {} {}",
            sub_key_order(dialect, sub),
            if page.descending { "<" } else { ">" },
            placeholder(dialect, binds.len())
        ));
    }
    Ok(SubRange {
        from,
        binds,
        limit: page.limit.filter(|_| whole),
    })
}

/// The rows of a use's sub-table on one row, in key order (by code point,
/// as the core's reference host orders them), or the page of them the core
/// asks for (#1360): each by its key, its values by the declared field's
/// name, converted as an owned field's are, a NULL column absent, and a
/// field the page leaves out not selected.
async fn read_sub_rows<S: Store>(
    store: &S,
    table: &Table,
    sub: &SubTable,
    key: &str,
    page: &SubRowsPage,
) -> Result<(Vec<SubRow>, Vec<RawSubRow>), Error> {
    let dialect = store.dialect();
    let range = sub_range(dialect, table, sub, key, page)?;
    let fields: Vec<_> = sub
        .fields
        .iter()
        .filter(|field| !page.without.contains(&field.name))
        .collect();
    let list: Vec<String> = std::iter::once(&sub.key)
        .chain(fields.iter().copied())
        .enumerate()
        .map(|(i, field)| format!("{} AS c{i}", selected(dialect, &field.column.column)))
        .collect();
    let text = format!(
        "SELECT {} {} ORDER BY {}{}{}",
        list.join(", "),
        range.from,
        sub_key_order(dialect, sub),
        if page.descending { " DESC" } else { "" },
        range
            .limit
            .map(|limit| format!(" LIMIT {limit}"))
            .unwrap_or_default()
    );
    let mut rows = Vec::new();
    let mut raw = Vec::new();
    for cells in store.query(&text, &range.binds).await? {
        let mut cells = cells.into_iter();
        let raw_key = cells.next().unwrap_or(Cell::Null);
        let at = match from_cell(raw_key.clone(), &sub.key.column, table)? {
            Some(Value::String(at)) => at,
            Some(other) => other.to_string(),
            None => continue,
        };
        let mut values = Map::new();
        let mut raw_fields = Vec::with_capacity(fields.len());
        for field in &fields {
            let cell = cells.next().unwrap_or(Cell::Null);
            raw_fields.push(cell.clone());
            if let Some(value) = from_cell(cell, &field.column, table)? {
                values.insert(field.name.clone(), value);
            }
        }
        rows.push(SubRow { key: at, values });
        raw.push(RawSubRow {
            key: raw_key,
            fields: raw_fields,
        });
    }
    Ok((rows, raw))
}

/// The count of a sub-table count read ([`ReadRequest::Count`], #587): the
/// statement that counts a use's sub-table rows of one row that meet a
/// condition, and its binds, the row's key first. A test of the condition
/// the adapter cannot map refuses the read as internal (count_clauses).
fn count_statement(
    dialect: Dialect,
    table: &Table,
    sub: &SubTable,
    key: &str,
    condition: Option<&Condition>,
) -> Result<(String, Vec<Bind>), Error> {
    let (clauses, mut binds) = match condition {
        Some(condition) => count_clauses(dialect, table, sub, condition, 2)?,
        None => (Vec::new(), Vec::new()),
    };
    binds.insert(0, key_value(table, key)?);
    let text = format!(
        "SELECT COUNT(*) FROM {} WHERE {} = {}{}",
        quote(&sub.table),
        quote(&sub.row),
        placeholder(dialect, 1),
        and_clauses(&clauses)
    );
    Ok((text, binds))
}

/// How many of a use's sub-table rows of one row meet a condition (#587).
async fn count_sub_rows<S: Store>(
    store: &S,
    table: &Table,
    sub: &SubTable,
    key: &str,
    condition: Option<&Condition>,
) -> Result<u64, Error> {
    let (text, binds) = count_statement(store.dialect(), table, sub, key, condition)?;
    let rows = store.query(&text, &binds).await?;
    let count = rows
        .first()
        .and_then(|cells| cells.first())
        .and_then(integer_of)
        .and_then(|n| u64::try_from(n).ok());
    count.ok_or_else(|| {
        internal(format!(
            "a count of {}'s sub-table {} read no count",
            table.type_name, sub.name
        ))
        .into()
    })
}

/// The row of a key of a use's shared table (D103's step 4): its values by
/// the declared field's name, converted as an owned field's are, a NULL
/// column absent, and its version; `None` when the table holds no row of the
/// key.
async fn read_shared_row<S: Store>(
    store: &S,
    table: &Table,
    shared: &SharedTable,
    key: &str,
) -> Result<Option<SharedRow>, Error> {
    let dialect = store.dialect();
    let list: Vec<String> = std::iter::once(selected(dialect, &shared.version))
        .chain(
            shared
                .fields
                .iter()
                .map(|field| selected(dialect, &field.column.column)),
        )
        .enumerate()
        .map(|(i, column)| format!("{column} AS c{i}"))
        .collect();
    let text = format!(
        "SELECT {} FROM {} WHERE {} = {}",
        list.join(", "),
        quote(&shared.table),
        quote(&shared.key.column.column),
        placeholder(dialect, 1)
    );
    let bound = to_column(&Value::String(key.to_owned()), &shared.key.column, table)?;
    let Some(cells) = store.query(&text, &[bound]).await?.into_iter().next() else {
        return Ok(None);
    };
    let mut cells = cells.into_iter();
    let version = version_of(cells.next(), table, key)?;
    let mut values = Map::new();
    for field in &shared.fields {
        if let Some(value) = from_cell(cells.next().unwrap_or(Cell::Null), &field.column, table)? {
            values.insert(field.name.clone(), value);
        }
    }
    Ok(Some(SharedRow::new(key, values, version)))
}

/// A row's version as its column holds it.
fn version_of(cell: Option<Cell>, table: &Table, key: &str) -> Result<i64, Error> {
    let version = match &cell {
        Some(Cell::Int(n)) => Some(*n),
        Some(Cell::Real(x)) if x.is_finite() => Some(*x as i64),
        Some(Cell::Text(text)) => text.trim().parse().ok(),
        Some(Cell::Json(Value::Number(number))) => number.as_i64(),
        _ => None,
    };
    version.ok_or_else(|| {
        internal(format!(
            "{} {key}'s version {} is no number",
            table.type_name,
            quote(&table.version)
        ))
        .into()
    })
}

/// The rows a run read under a lock, by type and key, which a check holds to
/// the version read: one read alone, and each a walk reached (#1360). Their
/// sub-table reads are held with them.
fn rows_held_of(answers: &Answers) -> HashSet<(&str, &str)> {
    let mut rows = HashSet::new();
    for read in answers.reads.iter().filter(|read| read.held > 0) {
        match (&read.request, &read.answer) {
            (ReadRequest::Row { type_name, key, .. }, _) => {
                rows.insert((type_name.as_str(), key.as_str()));
            }
            (
                ReadRequest::Above { type_name, .. } | ReadRequest::Below { type_name, .. },
                Answer::Linked(page),
            ) => rows.extend(
                page.rows
                    .iter()
                    .map(|row| (type_name.as_str(), row.key.as_str())),
            ),
            _ => {}
        }
    }
    rows
}

/// The check of a row read by its key: it is still there at the version read,
/// or there is still none, live or soft-deleted as it was asked.
fn row_fence(
    dialect: Dialect,
    table: &Table,
    key: &str,
    row: Option<&Row>,
    deleted: bool,
) -> Result<Statement, Error> {
    let mut values = vec![key_value(table, key)?];
    let at = match row {
        Some(row) if !table.version.is_empty() => {
            values.push(Bind::Int(row.version));
            format!(
                " AND {} = {}",
                quote(&table.version),
                placeholder(dialect, 2)
            )
        }
        _ => String::new(),
    };
    let found = format!(
        "SELECT 1 FROM {} WHERE {} = {}{at}{}",
        quote(&table.table),
        quote(&table.key.column),
        placeholder(dialect, 1),
        state_of(table, deleted)
            .map(|state| format!(" AND {state}"))
            .unwrap_or_default()
    );
    let not = if row.is_none() { "NOT " } else { "" };
    Ok(Statement::check(format!("{not}EXISTS ({found})"), values))
}

/// The checks that hold a store whose locks are fenced to the reads a
/// command made under a lock, each a condition the unit checks before its
/// writes: a row read is still at the version read, a row read absent is
/// still absent, a table read to have rows still has them or still none,
/// each multi-row page read (`linked`, `holding`, `rows`) still holds the
/// exact page read with each returned row at its version and no phantom
/// inserts before its end, a neighbor read still finds the same row at its
/// version, or none (#1360), and each sub-table read of a behavior that
/// writes beside its rows still holds the exact sub-rows and values read.
/// A read of a type the layout lacks, or of a spec, answers from the
/// layout and needs none.
fn fences_of<S: Store>(
    host: &Host<'_>,
    store: &S,
    answers: &Answers,
    captures: &HashMap<ReadRequest, RawSubRowsCapture>,
) -> Result<Vec<Statement>, Error> {
    if !store.fenced() {
        return Ok(Vec::new());
    }
    let layout = host.layout;
    let dialect = store.dialect();
    let mut fences = Vec::new();
    let rows_held = rows_held_of(answers);
    for Answered {
        request,
        answer,
        held,
    } in &answers.reads
    {
        if *held == 0 {
            continue;
        }
        match (request, answer) {
            (
                ReadRequest::Row {
                    type_name,
                    key,
                    as_caller,
                    deleted,
                    ..
                },
                Answer::Row(row),
            ) => {
                let Some(table) = layout.table(type_name) else {
                    continue;
                };
                // A table with no soft delete never holds a deleted row.
                if *deleted && table.live.is_none() {
                    continue;
                }
                // A row read as the caller that answered none says the
                // caller reads no such row, not that the table holds none,
                // and is held by no check: whether the caller reads it is
                // read once, as on a store that holds its locks.
                if *as_caller && row.is_none() {
                    continue;
                }
                fences.push(row_fence(dialect, table, key, row.as_ref(), *deleted)?);
            }
            (ReadRequest::HasRows { type_name }, Answer::HasRows(has)) => {
                let Some(table) = layout.table(type_name) else {
                    continue;
                };
                let not = if *has { "" } else { "NOT " };
                let any = format!("SELECT 1 FROM {}{}", quote(&table.table), live_where(table));
                fences.push(Statement::check(format!("{not}EXISTS ({any})"), Vec::new()));
            }
            (
                ReadRequest::SubRows {
                    type_name,
                    key,
                    use_id,
                    table: sub_name,
                    ..
                },
                Answer::SubRows(decoded),
            ) => {
                let Some(table) = layout.table(type_name) else {
                    continue;
                };
                if writes_beside(host, type_name, use_id) {
                    let sub = sub_table_of(table, use_id, sub_name)?;
                    let capture = match captures.get(request) {
                        Some(RawSubRowsCapture::SubRows(rows)) => Some(rows.as_slice()),
                        _ => None,
                    };
                    let page = request.page().unwrap_or_default();
                    if let Some(raw_rows) = capture {
                        fences.extend(sub_row_fences(dialect, table, sub, key, raw_rows, &page)?);
                    } else {
                        fences.extend(sub_row_fences_from_decoded(
                            dialect, table, sub, key, decoded, &page,
                        )?);
                    }
                    continue;
                }
                // A sub-table's rows change only with a write of their row,
                // which moves its version, so the check of the row's own read
                // under the lock holds them too (Stock's records, Calendar's
                // bookings, D103's step 4). A run that read them under the lock
                // and not their row has nothing to hold them to.
                if !rows_held.contains(&(type_name.as_str(), key.as_str())) {
                    return Err(internal(format!(
                        "a read under a lock of sub-table rows of {type_name} {key} is held to its row's version, and the run read no row of it under the lock (D103)"
                    ))
                    .into());
                }
            }
            // A count under a lock (#587) is held to the number it read:
            // the unit's check counts the rows again, so a sub-row another
            // writer added or took moves the command, whether or not the
            // write moved its row's version.
            (
                ReadRequest::Count {
                    type_name,
                    key,
                    use_id,
                    table: sub_name,
                    condition,
                },
                Answer::Count(count),
            ) => {
                let Some(table) = layout.table(type_name) else {
                    continue;
                };
                let sub = sub_table_of(table, use_id, sub_name)?;
                let (text, mut binds) =
                    count_statement(dialect, table, sub, key, condition.as_ref())?;
                let n = i64::try_from(*count).map_err(|_| {
                    internal(format!("a count of {count} rows is past a check's integer"))
                })?;
                binds.push(Bind::Int(n));
                fences.push(Statement::check(
                    format!("({text}) = {}", placeholder(dialect, binds.len())),
                    binds,
                ));
            }
            (
                ReadRequest::Linked {
                    type_name,
                    field,
                    key,
                    after,
                    ..
                },
                Answer::Linked(page),
            ) => {
                let Some(table) = layout.table(type_name) else {
                    continue;
                };
                let Some(column) = table.own.iter().find(|column| column.field == *field) else {
                    return Err(internal(format!(
                        "{} has no own field {field} in the behaviors' layout",
                        table.type_name
                    ))
                    .into());
                };
                let mut binder = Binder::new(dialect);
                let bound = binder.bind(to_column(&Value::String(key.clone()), column, table)?);
                let mut conditions = vec![format!("{} = {bound}", quote(&column.column))];
                if let Some(live) = &table.live {
                    conditions.push(format!("{} IS NULL", quote(&live.column)));
                }
                if let Some(after) = after {
                    let bound = binder.bind(key_value(table, after)?);
                    conditions.push(format!("{} > {bound}", quote(&table.key.column)));
                }
                fences.extend(page_fences(
                    dialect,
                    table,
                    &conditions,
                    &binder.values,
                    page,
                )?);
            }
            (
                ReadRequest::Holding {
                    type_name,
                    use_id,
                    field,
                    value,
                    after,
                    ..
                },
                Answer::Linked(page),
            ) => {
                let Some(table) = layout.table(type_name) else {
                    continue;
                };
                let column = owned_column_of(table, use_id, field)?;
                let mut binder = Binder::new(dialect);
                let bound = binder.bind(to_column(value, column, table)?);
                let mut conditions = vec![format!("{} = {bound}", quote(&column.column))];
                if let Some(live) = &table.live {
                    conditions.push(format!("{} IS NULL", quote(&live.column)));
                }
                if let Some(after) = after {
                    let bound = binder.bind(key_value(table, after)?);
                    conditions.push(format!("{} > {bound}", quote(&table.key.column)));
                }
                fences.extend(page_fences(
                    dialect,
                    table,
                    &conditions,
                    &binder.values,
                    page,
                )?);
            }
            (
                ReadRequest::Rows {
                    type_name,
                    equal,
                    tables,
                    after,
                    ..
                },
                Answer::Linked(page),
            ) => {
                let Some(table) = layout.table(type_name) else {
                    continue;
                };
                let mut binder = Binder::new(dialect);
                let mut conditions = Vec::new();
                let mut impossible = false;
                for (field, value) in equal {
                    let Some(column) = table.own.iter().find(|column| column.field == *field)
                    else {
                        return Err(internal(format!(
                            "{} has no own field {field} in the behaviors' layout",
                            table.type_name
                        ))
                        .into());
                    };
                    if value.is_null() {
                        conditions.push(format!("{} IS NULL", quote(&column.column)));
                    } else if UUID_TYPES.contains(&column.type_name.as_str())
                        && !value
                            .as_str()
                            .is_some_and(|text| uuid_value(text).is_some())
                    {
                        impossible = true;
                        break;
                    } else {
                        let at = binder.bind(to_column(value, column, table)?);
                        conditions.push(format!("{} = {at}", quote(&column.column)));
                    }
                }
                if impossible {
                    continue;
                }
                if let Some(live) = &table.live {
                    conditions.push(format!("{} IS NULL", quote(&live.column)));
                }
                if let Some(after) = after {
                    let at = binder.bind(key_value(table, after)?);
                    conditions.push(format!("{} > {at}", quote(&table.key.column)));
                }
                fences.extend(page_fences(
                    dialect,
                    table,
                    &conditions,
                    &binder.values,
                    page,
                )?);
                let capture = match captures.get(request) {
                    Some(RawSubRowsCapture::Page(map)) => Some(map),
                    _ => None,
                };
                for named in tables {
                    if !writes_beside(host, type_name, &named.use_id) && !table.version.is_empty() {
                        continue;
                    }
                    let sub = sub_table_of(table, &named.use_id, &named.table)?;
                    for keyed in &page.rows {
                        if let Some(raw_rows) = capture.and_then(|map| {
                            map.get(&(keyed.key.clone(), named.use_id.clone(), named.table.clone()))
                        }) {
                            fences.extend(sub_row_fences(
                                dialect,
                                table,
                                sub,
                                &keyed.key,
                                raw_rows,
                                &SubRowsPage::new(),
                            )?);
                        } else {
                            let decoded = keyed
                                .tables
                                .get(&named.use_id)
                                .and_then(|by_table| by_table.get(&named.table))
                                .map(Vec::as_slice)
                                .unwrap_or(&[]);
                            fences.extend(sub_row_fences_from_decoded(
                                dialect,
                                table,
                                sub,
                                &keyed.key,
                                decoded,
                                &SubRowsPage::new(),
                            )?);
                        }
                    }
                }
            }
            (ReadRequest::Above { .. } | ReadRequest::Below { .. }, Answer::Linked(page)) => {
                if let Some(walk) = walk_of(host, dialect, request)? {
                    fences.push(walk_fence(walk, page)?);
                }
            }
            (
                ReadRequest::Neighbor {
                    type_name,
                    use_id,
                    field,
                    equal,
                    value,
                    side,
                    except,
                },
                Answer::Linked(page),
            ) => {
                let Some(table) = layout.table(type_name) else {
                    continue;
                };
                let column = owned_column_of(table, use_id, field)?;
                let asked = NeighborRead {
                    equal,
                    value,
                    side: *side,
                    except,
                };
                if let Some(found) = neighbor_of(dialect, table, column, &asked)? {
                    fences.push(neighbor_fence(table, found, page)?);
                }
            }
            _ => {}
        }
    }
    Ok(fences)
}

/// Refuses the check of a page of a table whose rows nothing holds. A row is
/// held by its version, which every write of it moves. A table the layout
/// holds read-only (D152) has none, so nothing in a row says a write changed
/// what the core read of it: its rows are not held, and the read is refused
/// rather than checked by key and filter alone. A page of no rows is held
/// whole by the checks of what matches.
fn held_by_version(table: &Table, page: &LinkedRows) -> Result<(), Error> {
    if table.version.is_empty() && !page.rows.is_empty() {
        return Err(internal(format!(
            "a read under a lock of rows of {}, which has no version column, cannot be checked when the command writes: nothing in a row says it moved since (D103)",
            table.table
        ))
        .into());
    }
    Ok(())
}

/// Fence checks for one page of a `linked`, `holding` or `rows` read under
/// a lock (D103).
fn page_fences(
    dialect: Dialect,
    table: &Table,
    base_conditions: &[String],
    base_values: &[Bind],
    page: &LinkedRows,
) -> Result<Vec<Statement>, Error> {
    let where_clause = |extra: &[String]| -> String {
        let mut all: Vec<&str> = base_conditions.iter().map(String::as_str).collect();
        all.extend(extra.iter().map(String::as_str));
        if all.is_empty() {
            String::new()
        } else {
            format!(" WHERE {}", all.join(" AND "))
        }
    };
    held_by_version(table, page)?;
    let mut fences = Vec::new();
    for keyed in &page.rows {
        let mut values = base_values.to_vec();
        values.push(key_value(table, &keyed.key)?);
        let mut extra = vec![format!(
            "{} = {}",
            quote(&table.key.column),
            placeholder(dialect, values.len())
        )];
        values.push(Bind::Int(keyed.row.version));
        extra.push(format!(
            "{} = {}",
            quote(&table.version),
            placeholder(dialect, values.len())
        ));
        fences.push(Statement::check(
            format!(
                "EXISTS (SELECT 1 FROM {}{})",
                quote(&table.table),
                where_clause(&extra)
            ),
            values,
        ));
    }
    if page.rows.is_empty() {
        let not = if page.more { "" } else { "NOT " };
        fences.push(Statement::check(
            format!(
                "{not}EXISTS (SELECT 1 FROM {}{})",
                quote(&table.table),
                where_clause(&[])
            ),
            base_values.to_vec(),
        ));
        return Ok(fences);
    }
    let count =
        i64::try_from(page.rows.len()).map_err(|_| internal("page row count overflows i64"))?;
    if page.more {
        let last_key = key_value(table, &page.rows[page.rows.len() - 1].key)?;
        let mut count_values = base_values.to_vec();
        count_values.push(last_key.clone());
        let last_p = placeholder(dialect, count_values.len());
        count_values.push(Bind::Int(count));
        let count_p = placeholder(dialect, count_values.len());
        let le = [format!("{} <= {last_p}", quote(&table.key.column))];
        fences.push(Statement::check(
            format!(
                "(SELECT COUNT(*) FROM {}{}) = {count_p}",
                quote(&table.table),
                where_clause(&le)
            ),
            count_values,
        ));
        let mut more_values = base_values.to_vec();
        more_values.push(last_key);
        let gt_p = placeholder(dialect, more_values.len());
        let gt = [format!("{} > {gt_p}", quote(&table.key.column))];
        fences.push(Statement::check(
            format!(
                "EXISTS (SELECT 1 FROM {}{})",
                quote(&table.table),
                where_clause(&gt)
            ),
            more_values,
        ));
        return Ok(fences);
    }
    let mut count_values = base_values.to_vec();
    count_values.push(Bind::Int(count));
    let count_p = placeholder(dialect, count_values.len());
    fences.push(Statement::check(
        format!(
            "(SELECT COUNT(*) FROM {}{}) = {count_p}",
            quote(&table.table),
            where_clause(&[])
        ),
        count_values,
    ));
    Ok(fences)
}

/// The check that a page of one row's sub-table rows read under a lock
/// still holds as many rows (D103, #1360): of a page as long as its limit,
/// the rows up to its last alone, so one past the page that another writer
/// made, changed or took is no matter of the command's; of any other, every
/// row past the key it starts after, so none was added at its end.
fn sub_page_fence(
    dialect: Dialect,
    table: &Table,
    sub: &SubTable,
    row_key: &str,
    (rows, last): (usize, Option<Bind>),
    page: &SubRowsPage,
) -> Result<Statement, Error> {
    let SubRange {
        mut from,
        mut binds,
        limit,
    } = sub_range(dialect, table, sub, row_key, page)?;
    let Some(last) = last else {
        return Ok(Statement::check(
            format!("NOT EXISTS (SELECT 1 {from})"),
            binds,
        ));
    };
    if limit.is_some_and(|limit| rows >= limit) {
        binds.push(last);
        from.push_str(&format!(
            " AND {} {} {}",
            sub_key_order(dialect, sub),
            if page.descending { ">=" } else { "<=" },
            placeholder(dialect, binds.len())
        ));
    }
    let count = i64::try_from(rows).map_err(|_| internal("sub-row count overflows i64"))?;
    binds.push(Bind::Int(count));
    Ok(Statement::check(
        format!(
            "(SELECT COUNT(*) {from}) = {}",
            placeholder(dialect, binds.len())
        ),
        binds,
    ))
}

/// The check that one sub-table row read under a lock is there with the
/// values read, `None` for a NULL: a sub-table row has no version, so its
/// values are what says it moved. A page checks the fields it read.
fn sub_row_fence(
    dialect: Dialect,
    sub: &SubTable,
    (row, key): (Bind, Bind),
    held: impl IntoIterator<Item = (String, Option<Bind>)>,
) -> Statement {
    let mut values = vec![row, key];
    let mut conds = vec![
        format!("{} = {}", quote(&sub.row), placeholder(dialect, 1)),
        format!(
            "{} = {}",
            quote(&sub.key.column.column),
            placeholder(dialect, 2)
        ),
    ];
    for (column, value) in held {
        match value {
            None => conds.push(format!("{} IS NULL", quote(&column))),
            Some(value) => {
                values.push(value);
                conds.push(format!(
                    "{} = {}",
                    quote(&column),
                    placeholder(dialect, values.len())
                ));
            }
        }
    }
    Statement::check(
        format!(
            "EXISTS (SELECT 1 FROM {} WHERE {})",
            quote(&sub.table),
            conds.join(" AND ")
        ),
        values,
    )
}

/// Fence checks for one row's sub-table rows of a beside-writing behavior
/// under a lock (D103), of the page of them the read asked for (#1360).
fn sub_row_fences(
    dialect: Dialect,
    table: &Table,
    sub: &SubTable,
    row_key: &str,
    raw_rows: &[RawSubRow],
    page: &SubRowsPage,
) -> Result<Vec<Statement>, Error> {
    let bound_row = key_value(table, row_key)?;
    let last = raw_rows.last().map(|raw| Bind::of_cell(&raw.key));
    let mut fences = vec![sub_page_fence(
        dialect,
        table,
        sub,
        row_key,
        (raw_rows.len(), last),
        page,
    )?];
    for raw in raw_rows {
        let held = sub
            .fields
            .iter()
            .filter(|field| !page.without.contains(&field.name))
            .enumerate()
            .map(|(i, field)| {
                let cell = raw.fields.get(i).unwrap_or(&Cell::Null);
                let value = (!matches!(cell, Cell::Null)).then(|| Bind::of_cell(cell));
                (field.column.column.clone(), value)
            });
        fences.push(sub_row_fence(
            dialect,
            sub,
            (bound_row.clone(), Bind::of_cell(&raw.key)),
            held,
        ));
    }
    Ok(fences)
}

/// Fallback fence checks from decoded sub-rows when no raw capture was
/// recorded.
fn sub_row_fences_from_decoded(
    dialect: Dialect,
    table: &Table,
    sub: &SubTable,
    row_key: &str,
    rows: &[SubRow],
    page: &SubRowsPage,
) -> Result<Vec<Statement>, Error> {
    let bound_row = key_value(table, row_key)?;
    let last = rows.last().map(|row| Bind::Text(row.key.clone()));
    let mut fences = vec![sub_page_fence(
        dialect,
        table,
        sub,
        row_key,
        (rows.len(), last),
        page,
    )?];
    for row in rows {
        let mut held = Vec::with_capacity(sub.fields.len());
        for field in sub
            .fields
            .iter()
            .filter(|field| !page.without.contains(&field.name))
        {
            let value = match row.values.get(&field.name) {
                None | Some(Value::Null) => None,
                Some(value) => Some(to_column(value, &field.column, table)?),
            };
            held.push((field.column.column.clone(), value));
        }
        fences.push(sub_row_fence(
            dialect,
            sub,
            (bound_row.clone(), Bind::Text(row.key.clone())),
            held,
        ));
    }
    Ok(fences)
}

/// Whether a use's behavior writes beside its rows (D77's primitive 1),
/// or through an operation of the namespace that writes (D77's primitive
/// 3), which writes its use's sub-table rows beside the row as one beside
/// it does: its sub-tables then change with no write of the row, so a read
/// of them under a lock has no row's version to hold it to.
fn writes_beside(host: &Host<'_>, type_name: &str, use_id: &str) -> bool {
    host.layout
        .table(type_name)
        .and_then(|table| table.uses.iter().find(|used| used.id == use_id))
        .and_then(|used| host.core.declaration(&used.behavior))
        .is_some_and(|declaration| {
            declaration
                .operations
                .iter()
                .any(|operation| operation.beside || (operation.namespace && operation.writes))
        })
}

/// The statements of a change set, in the order of a unit (D103): every row
/// write, each fenced to change one row (a create of a key the table holds
/// is refused as conflict), and a row a change command found gone, its
/// deadlines and sub-table rows deleted unless a row of its key came back;
/// a deadline command's spend of its arming, or a change command's of its
/// message; the sub-table row writes; the events, each a message of its
/// row's table's event queue with the command's time, a deleted row's
/// among them (D104); for each row the change set deletes or purges
/// (#1360), its deadlines' messages and, deleted for good, its sub-table
/// rows, whose writes the unit skips, its events' messages kept for the app
/// to hear; then the deadlines armed and cleared, but for those of a row
/// that is no longer there. An event of a table the
/// layout gives no event queue, and a kind of write the adapter does not
/// know, refuse the command as internal.
async fn statements_of<S: Store>(
    layout: &Layout,
    store: &S,
    type_name: &str,
    command: &Command,
    changes: &ChangeSet,
    options: &ExecuteOptions,
    spend: Option<Statement>,
) -> Result<Vec<Statement>, Error> {
    let dialect = store.dialect();
    let command_key = command.action.key();
    let events = changes
        .events
        .iter()
        .map(|event| event_of(layout, dialect, type_name, command, event))
        .collect::<Result<Vec<_>, Error>>()?;
    // A shared table's rows first (D103's step 4): a concurrent writer that
    // moved one, or inserted it first, moves the unit here, before a row
    // write that a uniqueness over what the shared row counts (a label)
    // would refuse as an error; and every command takes their locks before
    // its rows'. A row's delete leaves them, and each write is held to one
    // row.
    let mut statements = changes
        .shared_rows
        .iter()
        .map(|write| shared_row_of(layout, dialect, write))
        .collect::<Result<Vec<_>, Error>>()?;
    // Each row the change set deletes: its table, its key and whether it
    // is deleted for good.
    let mut deleted: Vec<(&Table, &str, bool)> = Vec::new();
    for write in &changes.rows {
        let table = table_of(layout, write.type_name())?;
        // The command's own row binds the columns its caller encoded.
        let mine = write.type_name() == type_name && write.key() == command_key;
        let statement = match write {
            RowWrite::Create {
                key, own, owned, ..
            } => {
                let encoded = if mine {
                    options.own_columns.as_ref()
                } else {
                    (write.type_name() == type_name).then_some(&options.created_columns)
                };
                create_of(store, table, key.as_deref(), own, owned, encoded).await?
            }
            RowWrite::Update {
                key,
                expected_version,
                own,
                owned,
                ..
            } => {
                let encoded = options.own_columns.as_ref().filter(|_| mine);
                let mut binder = Binder::new(dialect);
                let mut assigned_cols: HashSet<String> = HashSet::new();
                let mut sets: Vec<String> = own_columns(table, own, encoded)?
                    .into_iter()
                    .chain(owned_columns(table, owned)?)
                    .map(|(column, value)| {
                        let clause = format!("{} = {}", quote(&column), binder.bind(value));
                        assigned_cols.insert(column);
                        clause
                    })
                    .collect();
                if mine {
                    for column in &options.now_columns {
                        sets.push(format!("{} = {}", quote(column), stamp_now(dialect)));
                        assigned_cols.insert(column.clone());
                    }
                } else if let Some(column) = table
                    .updated_at
                    .as_ref()
                    .filter(|column| !sets.is_empty() && !assigned_cols.contains(*column))
                {
                    // Another row a rule of the command writes (a Reactions
                    // set or move through a link or on each row, #818, or
                    // an operation a rule calls on it, #587) takes the
                    // clock a repository's update stamps.
                    sets.push(format!("{} = {}", quote(column), stamp_now(dialect)));
                    assigned_cols.insert(column.clone());
                }
                // The version moves on with every write, the core's own:
                // on Postgres @optimistic's trigger sets it to the same value.
                sets.extend(next_version(table));
                sets.extend(fence_bumps(&table.fences, &assigned_cols, !sets.is_empty()));
                held_write(
                    &mut binder,
                    table,
                    key,
                    *expected_version,
                    &format!("UPDATE {} SET {}", quote(&table.table), sets.join(", ")),
                )?
            }
            // One stamp for every row of the command's type the delete takes
            // (#1360), each with the owned fields a use marks it with; a
            // delete for good has nowhere to keep them.
            RowWrite::Delete {
                key,
                expected_version,
                owned,
                ..
            } => match options
                .soft_delete
                .as_ref()
                .filter(|_| write.type_name() == type_name)
            {
                Some(soft) => {
                    deleted.push((table, key, false));
                    let mut binder = Binder::new(dialect);
                    let mut assigned_cols: HashSet<String> = HashSet::new();
                    let mut sets: Vec<String> = soft
                        .iter()
                        .map(|(column, value)| (column.clone(), Bind::of_json(value)))
                        .chain(owned_columns(table, owned)?)
                        .map(|(column, value)| {
                            let set = format!("{} = {}", quote(&column), binder.bind(value));
                            assigned_cols.insert(column);
                            set
                        })
                        .collect();
                    sets.extend(next_version(table));
                    sets.extend(fence_bumps(&table.fences, &assigned_cols, !sets.is_empty()));
                    held_write(
                        &mut binder,
                        table,
                        key,
                        *expected_version,
                        &format!("UPDATE {} SET {}", quote(&table.table), sets.join(", ")),
                    )?
                }
                None => {
                    deleted.push((table, key, true));
                    let mut binder = Binder::new(dialect);
                    held_write(
                        &mut binder,
                        table,
                        key,
                        *expected_version,
                        &format!("DELETE FROM {}", quote(&table.table)),
                    )?
                }
            },
            RowWrite::Restore {
                key,
                expected_version,
                own,
                owned,
                ..
            } => {
                let encoded = options.own_columns.as_ref().filter(|_| mine);
                let encoded = encoded.map(|given| restored_columns(table, command, own, given));
                let mut sets = own_columns(table, own, encoded.as_ref())?;
                // A field a use sets by itself, as Tree does for a row whose
                // parent is gone, is no update of the caller's to stamp.
                let patched =
                    matches!(&command.action, Action::Restore { patch, .. } if !patch.is_empty());
                sets.extend(owned_columns(table, owned)?);
                let stamps = (mine && patched).then_some(options);
                let clears = &options.restore.clear;
                restore_of(
                    dialect,
                    table,
                    (key, *expected_version),
                    sets,
                    stamps,
                    clears,
                )?
            }
            RowWrite::Purge {
                key,
                expected_version,
                ..
            } => {
                deleted.push((table, key, true));
                let mut binder = Binder::new(dialect);
                held_deleted(
                    &mut binder,
                    table,
                    key,
                    *expected_version,
                    &format!("DELETE FROM {}", quote(&table.table)),
                )?
            }
            RowWrite::Gone { key, keeps, .. } => {
                statements.extend(gone_of(dialect, table, key, keeps)?);
                continue;
            }
            other => {
                return Err(internal(format!(
                    "the adapter takes no row write of this kind: {}",
                    json_of(other)
                ))
                .into())
            }
        };
        statements.push(statement);
    }
    // The arming a deadline command spends, or the message a change
    // command does, after the rows it holds to their versions, so its lock
    // comes after theirs as every command's does, and before the deadlines
    // the command arms again. A purge deletes its row's messages, the one
    // spent here among them, so the spend is checked before they go (#1360).
    statements.extend(spend);
    // Whether each row the change set deletes goes for good.
    let gone: HashMap<(&str, &str), bool> = deleted
        .iter()
        .map(|(table, key, hard)| ((table.type_name.as_str(), *key), *hard))
        .collect();
    let gone_of_row = |row: &superschematic_rules::RowRef| {
        let key = row.key.as_deref()?;
        gone.get(&(row.type_name.as_str(), key)).copied()
    };
    for write in &changes.sub_rows {
        if gone_of_row(&write.row).is_some() {
            continue;
        }
        statements.extend(sub_row_of(layout, dialect, write)?);
    }
    // The events after the sub-table rows, in the change set's order, a
    // deleted row's too: the app may still need to hear them (D104).
    statements.extend(events);
    statements.extend(cleared_of(dialect, &deleted)?);
    // The deadlines last, so one armed on a row a soft delete keeps, which
    // purges it, outlives the row's others (#1360). A row that is not there
    // takes none.
    for change in &changes.deadlines {
        if gone_of_row(change.row()) == Some(true) {
            continue;
        }
        statements.extend(deadline_of(layout, dialect, change)?);
    }
    Ok(statements)
}

/// How many rows one statement of [`cleared_of`] names, well under what a
/// statement of either database binds.
const CLEARED_ROWS: usize = 500;

/// The statements that take the deleted rows' messages and sub-table rows
/// with them: each row's deadlines, and of a row deleted for good its
/// sub-table rows. A soft-deleted row keeps those, its state for a restore;
/// SQLite deletes them with the row only when its connection enforces
/// foreign keys, so the unit deletes them. The rows of one table go
/// together, so a delete that takes a thousand rows along clears them in a
/// few statements (#1360).
fn cleared_of(dialect: Dialect, deleted: &[(&Table, &str, bool)]) -> Result<Vec<Statement>, Error> {
    let mut statements = Vec::new();
    let mut tables: Vec<&Table> = Vec::new();
    for (table, ..) in deleted {
        if !tables
            .iter()
            .any(|known| known.type_name == table.type_name)
        {
            tables.push(table);
        }
    }
    for table in tables {
        let keys = |hard_only: bool| -> Vec<&str> {
            deleted
                .iter()
                .filter(|(of, _, hard)| of.type_name == table.type_name && (*hard || !hard_only))
                .map(|(_, key, _)| *key)
                .collect()
        };
        let mut clear = |from: &str, column: &str, keys: &[&str]| -> Result<(), Error> {
            for some in keys.chunks(CLEARED_ROWS) {
                let mut binder = Binder::new(dialect);
                let mut bound = Vec::with_capacity(some.len());
                for key in some {
                    bound.push(binder.bind(key_value(table, key)?));
                }
                let at = match bound.as_slice() {
                    [one] => format!("= {one}"),
                    many => format!("IN ({})", many.join(", ")),
                };
                statements.push(Statement::any(
                    format!("DELETE FROM {} WHERE {} {at}", quote(from), quote(column)),
                    binder.values,
                ));
            }
            Ok(())
        };
        if let Some(queue) = &table.deadlines {
            clear(&queue.table, &queue.row_key, &keys(false))?;
        }
        let hard = keys(true);
        for sub in table.uses.iter().flat_map(|used| &used.tables) {
            clear(&sub.table, &sub.row, &hard)?;
        }
    }
    Ok(statements)
}

/// The columns a restore of the command's own row binds as its caller encoded
/// its patch (`given`), but for a field a use's own patch set to another
/// value (#1360), which the layout converts.
fn restored_columns(
    table: &Table,
    command: &Command,
    own: &Map<String, Value>,
    given: &Map<String, Value>,
) -> Map<String, Value> {
    let mut encoded = given.clone();
    if let Action::Restore { patch, .. } = &command.action {
        for column in &table.own {
            let set = own.get(&column.field);
            if set.is_some() && set != patch.get(&column.field) {
                encoded.shift_remove(&column.column);
            }
        }
    }
    encoded
}

/// The statement that makes a soft-deleted row live again (#1360): `sets`,
/// its own and owned columns; with `stamps`, the options of a restore that
/// changes the command's own row's own fields, their stamp of an update; its
/// delete's stamp cleared (the live column and `clears`); its version moved
/// on. It is held to the version expected and to the row being soft-deleted.
/// A table with no soft delete holds no such row, so its restore is
/// internal.
fn restore_of(
    dialect: Dialect,
    table: &Table,
    (key, expected): (&str, i64),
    sets: Vec<(String, Bind)>,
    stamps: Option<&ExecuteOptions>,
    clears: &[String],
) -> Result<Statement, Error> {
    let Some(live) = &table.live else {
        return Err(no_soft_delete(table).into());
    };
    let mut binder = Binder::new(dialect);
    let mut columns: Vec<(String, String)> = Vec::new();
    for (column, value) in sets {
        columns.push((column, binder.bind(value)));
    }
    if let Some(options) = stamps {
        for (column, value) in &options.restore.stamp {
            columns.push((column.clone(), binder.bind(Bind::of_json(value))));
        }
        for column in &options.now_columns {
            columns.push((column.clone(), stamp_now(dialect).to_owned()));
        }
    }
    for column in std::iter::once(&live.column).chain(clears) {
        columns.push((column.clone(), "NULL".to_owned()));
    }
    let mut sets: Vec<String> = columns
        .iter()
        .map(|(column, value)| format!("{} = {value}", quote(column)))
        .collect();
    sets.extend(next_version(table));
    let assigned: HashSet<String> = columns.into_iter().map(|(column, _)| column).collect();
    sets.extend(fence_bumps(&table.fences, &assigned, true));
    held_deleted(
        &mut binder,
        table,
        key,
        expected,
        &format!("UPDATE {} SET {}", quote(&table.table), sets.join(", ")),
    )
}

/// The refusal of a restore or a purge of a row of a table with no soft
/// delete, which holds no deleted row for either.
fn no_soft_delete(table: &Table) -> Refusal {
    internal(format!(
        "{} has no soft delete in the behaviors' layout, so no row of it is restored or purged (#1360)",
        table.type_name
    ))
}

/// The statements of a row a change command found gone (D103), neither
/// fenced nor held to a count, each harmless when the row came back: its
/// deadlines' messages, unless a live row of its key is there, and its
/// sub-table rows, unless any row of its key is there (a soft-deleted row
/// keeps them, as a soft delete through the core does). A soft-deleted row
/// keeps the deadlines `keeps` names too, which purge it (#1360).
fn gone_of(
    dialect: Dialect,
    table: &Table,
    key: &str,
    keeps: &[DeadlineRef],
) -> Result<Vec<Statement>, Error> {
    let p1 = placeholder(dialect, 1);
    let row = |live: &str| {
        format!(
            "NOT EXISTS (SELECT 1 FROM {} WHERE {} = {p1}{live})",
            quote(&table.table),
            quote(&table.key.column)
        )
    };
    let mut statements = Vec::new();
    if let Some(queue) = &table.deadlines {
        let mut binder = Binder::new(dialect);
        binder.bind(key_value(table, key)?);
        let mut kept = Vec::new();
        for keep in keeps.iter().filter(|_| table.live.is_some()) {
            kept.push(format!(
                "({} = {} AND {} = {})",
                quote(&queue.use_id),
                binder.bind(Bind::Text(keep.use_id.clone())),
                quote(&queue.name),
                binder.bind(Bind::Text(keep.name.clone()))
            ));
        }
        // With no live row of the key, any row of it is a deleted one.
        let kept = if kept.is_empty() {
            String::new()
        } else {
            format!(" AND (NOT ({}) OR {})", kept.join(" OR "), row(""))
        };
        statements.push(Statement::any(
            format!(
                "DELETE FROM {} WHERE {} = {p1} AND {}{kept}",
                quote(&queue.table),
                quote(&queue.row_key),
                row(&live_and(table))
            ),
            binder.values,
        ));
    }
    for sub in table.uses.iter().flat_map(|used| &used.tables) {
        statements.push(Statement::any(
            format!(
                "DELETE FROM {} WHERE {} = {p1} AND {}",
                quote(&sub.table),
                quote(&sub.row),
                row("")
            ),
            vec![key_value(table, key)?],
        ));
    }
    Ok(statements)
}

/// The statement of one event of a change set (D104): a message of its
/// row's table's event queue, the row's key bound as the table's key binds
/// (the command's own for the row a create without an id makes), the use,
/// the kind, the command's time and the payload's JSON text, NULL for a
/// null payload. On Postgres its `due_at` and `created_at` are
/// `clock_timestamp()`, statement by statement, so one transaction's
/// events of a row keep their order in the claim, as the change trigger's
/// do; on SQLite the table's defaults stamp them. An insert never
/// conflicts, so it is held to no count. A row of a table the layout gives
/// no event queue refuses the command as internal.
fn event_of(
    layout: &Layout,
    dialect: Dialect,
    type_name: &str,
    command: &Command,
    event: &OutboxEvent,
) -> Result<Statement, Error> {
    let table = table_of(layout, &event.row.type_name)?;
    let Some(key) = event.row.key.as_deref().or(command.action.key()) else {
        return Err(internal(format!(
            "{} of {type_name} emits {} of {} on {}, which names no row's key",
            command.action.name(),
            event.kind,
            event.use_id,
            table.type_name
        ))
        .into());
    };
    let Some(queue) = &table.events else {
        return Err(internal(format!(
            "{} of {type_name} emits {} of {} on {} {key}, and {}'s table {} keeps no event queue in the behaviors' layout: a behavior whose declaration lists its events gives its table one (D104)",
            command.action.name(),
            event.kind,
            event.use_id,
            table.type_name,
            table.type_name,
            table.table
        ))
        .into());
    };
    let payload = match &event.payload {
        Value::Null => Bind::Null,
        payload => Bind::Text(json_of(payload)),
    };
    let values = vec![
        key_value(table, key)?,
        Bind::Text(event.use_id.clone()),
        Bind::Text(event.kind.clone()),
        Bind::Int(command.now),
        payload,
    ];
    let columns = [
        &queue.row_key,
        &queue.use_id,
        &queue.kind,
        &queue.at,
        &queue.payload,
    ]
    .map(|column| quote(column))
    .join(", ");
    let text = match dialect {
        Dialect::Postgres => format!(
            "INSERT INTO {} ({columns}, \"due_at\", \"created_at\") VALUES ($1, $2, $3, $4, $5::jsonb, clock_timestamp(), clock_timestamp())",
            quote(&queue.table)
        ),
        Dialect::Sqlite => format!(
            "INSERT INTO {} ({columns}) VALUES (?1, ?2, ?3, ?4, ?5)",
            quote(&queue.table)
        ),
    };
    Ok(Statement::any(text, values))
}

/// The event queue of a type's table a worker's claim spends, or an
/// internal refusal for a table the layout gives none.
fn events_of<'t>(table: &'t Table, what: &str) -> Result<&'t Events, Error> {
    table.events.as_ref().ok_or_else(|| {
        internal(format!(
            "{what} of {type_name}'s event queue, and the behaviors' layout gives {type_name} no event queue (D104)",
            type_name = table.type_name
        ))
        .into()
    })
}

/// Spends a worker's claim of a message of a type's event queue in the
/// store's transaction (D104): the claimed message deleted by its id and
/// its claim's token, which must delete one row, or nothing spent when the
/// claim no longer holds it ([`EventRun::ClaimLost`]). Without a claim
/// nothing is spent, and the handler runs. A type the layout lacks, or
/// whose table keeps no event queue, is refused as internal.
pub(crate) async fn spend_event<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
    claim: Option<&Claim>,
) -> Result<EventRun, Error> {
    let table = table_of(host.layout, type_name)?;
    let queue = events_of(table, "a claim spends a message")?;
    let Some(claim) = claim else {
        return Ok(EventRun::Spent);
    };
    let store = TenantStore::new(store, host);
    let spend = Statement::write(
        format!(
            "DELETE FROM {} WHERE {}",
            quote(&queue.table),
            claimed_where(store.dialect())
        ),
        vec![
            Bind::Text(claim.id.clone()),
            Bind::Text(claim.token.clone()),
        ],
    );
    Ok(if store.apply(&[spend]).await? {
        EventRun::Spent
    } else {
        EventRun::ClaimLost
    })
}

/// Every message of a type's event queue in the order written (D104): its
/// `created_at`, then its `id` on Postgres and its rowid on SQLite; each
/// its row's key in the core's form, the use, the kind, the command's time
/// and the payload, parsed. None for a type the layout lacks or whose
/// table keeps no event queue.
pub(crate) async fn read_queued_events<S: Store>(
    host: &Host<'_>,
    store: &S,
    type_name: &str,
) -> Result<Vec<QueuedEvent>, Error> {
    let Some(table) = host.layout.table(type_name) else {
        return Ok(Vec::new());
    };
    let Some(queue) = &table.events else {
        return Ok(Vec::new());
    };
    let dialect = store.dialect();
    let list = [
        &queue.row_key,
        &queue.use_id,
        &queue.kind,
        &queue.at,
        &queue.payload,
    ]
    .map(|column| selected(dialect, column))
    .join(", ");
    // SQLite stamps one command's events with one millisecond, so its
    // rowid, the order they were inserted in, breaks the tie there.
    let tie = match dialect {
        Dialect::Postgres => "\"id\"",
        Dialect::Sqlite => "rowid",
    };
    let store = TenantStore::new(store, host);
    let text = format!(
        "SELECT {list} FROM {} ORDER BY \"created_at\", {tie}",
        quote(&queue.table)
    );
    let mut events = Vec::new();
    for row in store.query(&text, &[]).await? {
        let mut cells = row.into_iter();
        let mut next = || cells.next().unwrap_or(Cell::Null);
        let key = match from_cell(next(), &table.key, table)? {
            Some(Value::String(key)) => key,
            Some(other) => other.to_string(),
            None => {
                return Err(internal(format!(
                    "a message of {type_name}'s event queue names no row's key"
                ))
                .into())
            }
        };
        let text_of = |cell: Cell, what: &str| match cell {
            Cell::Text(text) => Ok(text),
            Cell::Json(Value::String(text)) => Ok(text),
            other => Err(internal(format!(
                "a message of {type_name}'s event queue holds a {what} that is no text: {other:?}"
            ))),
        };
        let use_id = text_of(next(), "use")?;
        let kind = text_of(next(), "kind")?;
        let at_cell = next();
        let at = integer_of(&at_cell).ok_or_else(|| {
            internal(format!(
                "a message of {type_name}'s event queue holds a time that is no integer: {at_cell:?}"
            ))
        })?;
        let payload = match next() {
            Cell::Null => Value::Null,
            Cell::Json(value) => value,
            Cell::Text(text) => serde_json::from_str(&text).map_err(|error| {
                internal(format!(
                    "a message of {type_name}'s event queue holds a payload that is no JSON: {error}"
                ))
            })?,
            other => {
                return Err(internal(format!(
                    "a message of {type_name}'s event queue holds a payload that is no JSON: {other:?}"
                ))
                .into())
            }
        };
        events.push(QueuedEvent {
            key,
            use_id,
            kind,
            at,
            payload,
        });
    }
    Ok(events)
}

/// The statement of one sub-table row write, each expecting one row: an
/// insert that a row of its key the table holds already leaves as it is,
/// an update of the values it sets, none for an update that sets none, or
/// a delete. The row and the key bind first, then each value the write
/// names, in the layout's field order.
fn sub_row_of(
    layout: &Layout,
    dialect: Dialect,
    write: &SubRowWrite,
) -> Result<Option<Statement>, Error> {
    let table = table_of(layout, &write.row.type_name)?;
    let Some(key) = write.row.key.as_deref() else {
        return Err(internal(format!(
            "a write of {}'s {}.{} reached the adapter without its row's key",
            table.type_name, write.use_id, write.table
        ))
        .into());
    };
    let sub = sub_table_of(table, &write.use_id, &write.table)?;
    let mut values = vec![
        key_value(table, key)?,
        to_column(&Value::String(write.key.clone()), &sub.key.column, table)?,
    ];
    let at_row = format!(
        "{} = {} AND {} = {}",
        quote(&sub.row),
        placeholder(dialect, 1),
        quote(&sub.key.column.column),
        placeholder(dialect, 2)
    );
    let statement = match &write.change {
        SubRowChange::Insert { values: set } => {
            let mut columns = vec![quote(&sub.row), quote(&sub.key.column.column)];
            for (column, value) in sub_values(table, sub, set)? {
                columns.push(quote(column));
                values.push(value);
            }
            let placeholders: Vec<String> = (1..=values.len())
                .map(|n| placeholder(dialect, n))
                .collect();
            Statement::write(
                format!(
                    "INSERT INTO {} ({}) VALUES ({}) ON CONFLICT ({}, {}) DO NOTHING",
                    quote(&sub.table),
                    columns.join(", "),
                    placeholders.join(", "),
                    quote(&sub.row),
                    quote(&sub.key.column.column)
                ),
                values,
            )
        }
        SubRowChange::Update { values: set } => {
            let mut sets = Vec::new();
            for (column, value) in sub_values(table, sub, set)? {
                values.push(value);
                sets.push(format!(
                    "{} = {}",
                    quote(column),
                    placeholder(dialect, values.len())
                ));
            }
            if sets.is_empty() {
                return Ok(None);
            }
            Statement::write(
                format!(
                    "UPDATE {} SET {} WHERE {at_row}",
                    quote(&sub.table),
                    sets.join(", ")
                ),
                values,
            )
        }
        SubRowChange::Delete => Statement::write(
            format!("DELETE FROM {} WHERE {at_row}", quote(&sub.table)),
            values,
        ),
        other => {
            return Err(internal(format!(
                "the adapter takes no sub-table row write of this kind: {}",
                json_of(other)
            ))
            .into())
        }
    };
    Ok(Some(statement))
}

/// The columns and values a sub-table row write sets, in the layout's
/// field order; a value of a field the table does not hold, the key's
/// among them, is internal.
fn sub_values<'s>(
    table: &Table,
    sub: &'s SubTable,
    set: &Map<String, Value>,
) -> Result<Vec<(&'s str, Bind)>, Error> {
    if let Some(name) = set.keys().find(|name| sub.field(name).is_none()) {
        return Err(internal(format!("sub-table {} has no field {name}", sub.table)).into());
    }
    sub.fields
        .iter()
        .filter_map(|field| set.get(&field.name).map(|value| (field, value)))
        .map(|(field, value)| {
            Ok((
                field.column.column.as_str(),
                to_column(value, &field.column, table)?,
            ))
        })
        .collect()
}

/// The statement of one write of a shared table's row (D103's step 4): an
/// insert of its key, version 1 and its values, a key the table holds left
/// as it is, or an update of the values it sets and the next version where
/// the row is at the version expected, each held to change one row, so a
/// concurrent writer that inserted the key first or moved the row on moves
/// the unit. A value of a field the table does not hold, the key's among
/// them, or a kind of change the adapter does not know, is internal.
fn shared_row_of(
    layout: &Layout,
    dialect: Dialect,
    write: &SharedRowWrite,
) -> Result<Statement, Error> {
    let table = table_of(layout, &write.type_name)?;
    let shared = shared_table_of(table, &write.use_id, &write.table)?;
    let bound_key = to_column(&Value::String(write.key.clone()), &shared.key.column, table)?;
    let set = |given: &Map<String, Value>| -> Result<Vec<(&str, Bind)>, Error> {
        if let Some(name) = given.keys().find(|name| shared.field(name).is_none()) {
            return Err(
                internal(format!("shared table {} has no field {name}", shared.table)).into(),
            );
        }
        shared
            .fields
            .iter()
            .filter_map(|field| given.get(&field.name).map(|value| (field, value)))
            .map(|(field, value)| {
                Ok((
                    field.column.column.as_str(),
                    to_column(value, &field.column, table)?,
                ))
            })
            .collect()
    };
    match &write.change {
        SharedRowChange::Insert { values: given } => {
            let mut columns = vec![quote(&shared.key.column.column), quote(&shared.version)];
            let mut values = vec![bound_key, Bind::Int(1)];
            for (column, value) in set(given)? {
                columns.push(quote(column));
                values.push(value);
            }
            let placeholders: Vec<String> = (1..=values.len())
                .map(|n| placeholder(dialect, n))
                .collect();
            Ok(Statement::write(
                format!(
                    "INSERT INTO {} ({}) VALUES ({}) ON CONFLICT ({}) DO NOTHING",
                    quote(&shared.table),
                    columns.join(", "),
                    placeholders.join(", "),
                    quote(&shared.key.column.column)
                ),
                values,
            ))
        }
        SharedRowChange::Update {
            expected_version,
            values: given,
        } => {
            let mut values = vec![bound_key, Bind::Int(*expected_version)];
            let mut sets = Vec::new();
            for (column, value) in set(given)? {
                values.push(value);
                sets.push(format!(
                    "{} = {}",
                    quote(column),
                    placeholder(dialect, values.len())
                ));
            }
            sets.push(format!(
                "{} = {} + 1",
                quote(&shared.version),
                quote(&shared.version)
            ));
            Ok(Statement::write(
                format!(
                    "UPDATE {} SET {} WHERE {} = {} AND {} = {}",
                    quote(&shared.table),
                    sets.join(", "),
                    quote(&shared.key.column.column),
                    placeholder(dialect, 1),
                    quote(&shared.version),
                    placeholder(dialect, 2)
                ),
                values,
            ))
        }
        // A delete held to its version (D147): one a writer moved or deleted
        // first deletes nothing, and the unit runs the command again.
        SharedRowChange::Delete { expected_version } => Ok(Statement::write(
            format!(
                "DELETE FROM {} WHERE {} = {} AND {} = {}",
                quote(&shared.table),
                quote(&shared.key.column.column),
                placeholder(dialect, 1),
                quote(&shared.version),
                placeholder(dialect, 2)
            ),
            vec![bound_key, Bind::Int(*expected_version)],
        )),
        other => Err(internal(format!(
            "the adapter takes no shared-table row change of this kind: {}",
            serde_json::to_string(other).unwrap_or_default()
        ))
        .into()),
    }
}

/// A use's shared table on a table by the use's id and the table's declared
/// name (D103's step 4), or an internal refusal for one the layout lacks.
fn shared_table_of<'t>(
    table: &'t Table,
    use_id: &str,
    name: &str,
) -> Result<&'t SharedTable, Error> {
    let Some(used) = table.uses.iter().find(|used| used.id == use_id) else {
        return Err(internal(format!(
            "{} has no use {use_id} in the behaviors' layout",
            table.type_name
        ))
        .into());
    };
    used.shared
        .iter()
        .find(|shared| shared.name == name)
        .ok_or_else(|| {
            internal(format!(
                "{}'s use {use_id} ({}) keeps no shared table {name} in the behaviors' layout",
                table.type_name, used.behavior
            ))
            .into()
        })
}

/// A use's sub-table on a table by the use's id and the table's declared
/// name, or an internal refusal for one the layout lacks.
fn sub_table_of<'t>(table: &'t Table, use_id: &str, name: &str) -> Result<&'t SubTable, Error> {
    let Some(used) = table.uses.iter().find(|used| used.id == use_id) else {
        return Err(internal(format!(
            "{} has no use {use_id} in the behaviors' layout",
            table.type_name
        ))
        .into());
    };
    used.table(name).ok_or_else(|| {
        internal(format!(
            "{}'s use {use_id} ({}) has no sub-table {name} in the behaviors' layout",
            table.type_name, used.behavior
        ))
        .into()
    })
}

/// The statements of a deadline armed or cleared (D103), neither held to a
/// count: a clear deletes the deadline's messages, ready, claimed or dead,
/// so a claim on its old arming finds its message gone and a dead arming
/// the new one supersedes goes, and an operator's retry of the queue's dead
/// messages never meets a live one of the same deadline; an arm deletes
/// them and inserts its message, due at the time it falls due, with its
/// payload's JSON.
fn deadline_of(
    layout: &Layout,
    dialect: Dialect,
    change: &DeadlineChange,
) -> Result<Vec<Statement>, Error> {
    let row = change.row();
    let table = table_of(layout, &row.type_name)?;
    let (use_id, name) = (change.use_id(), change.name());
    let Some(queue) = &table.deadlines else {
        return Err(internal(format!(
            "{type_name}'s use {use_id} arms the deadline {name}, and the behaviors' layout gives {type_name} no deadline queue",
            type_name = table.type_name
        ))
        .into());
    };
    let Some(key) = row.key.as_deref() else {
        return Err(internal(format!(
            "a deadline {use_id}.{name} of {} reached the adapter without its row's key",
            table.type_name
        ))
        .into());
    };
    let p = |n| placeholder(dialect, n);
    let mut values = vec![
        key_value(table, key)?,
        Bind::Text(use_id.to_owned()),
        Bind::Text(name.to_owned()),
    ];
    let clear = Statement::any(
        format!(
            "DELETE FROM {} WHERE {} = {} AND {} = {} AND {} = {}",
            quote(&queue.table),
            quote(&queue.row_key),
            p(1),
            quote(&queue.use_id),
            p(2),
            quote(&queue.name),
            p(3)
        ),
        values.clone(),
    );
    match change {
        DeadlineChange::Clear { .. } => Ok(vec![clear]),
        DeadlineChange::Arm { at, payload, .. } => {
            values.push(Bind::Int(*at));
            values.push(match payload {
                Value::Null => Bind::Null,
                payload => Bind::Text(payload.to_string()),
            });
            let (payload_at, due_at) = match dialect {
                Dialect::Postgres => (
                    format!("{}::jsonb", p(5)),
                    format!("to_timestamp({}::bigint / 1000.0)", p(4)),
                ),
                Dialect::Sqlite => (
                    p(5),
                    format!(
                        "strftime('%Y-%m-%dT%H:%M:%fZ', {} / 1000.0, 'unixepoch')",
                        p(4)
                    ),
                ),
            };
            let insert = Statement::any(
                format!(
                    "INSERT INTO {} ({}, {}, {}, {}, {}, \"due_at\") VALUES ({}, {}, {}, {}, {payload_at}, {due_at})",
                    quote(&queue.table),
                    quote(&queue.row_key),
                    quote(&queue.use_id),
                    quote(&queue.name),
                    quote(&queue.at),
                    quote(&queue.payload),
                    p(1),
                    p(2),
                    p(3),
                    p(4)
                ),
                values,
            );
            Ok(vec![clear, insert])
        }
        other => Err(internal(format!(
            "the adapter takes no deadline change of this kind: {}",
            json_of(other)
        ))
        .into()),
    }
}

/// A create's insert of its key, its own columns and its owned columns,
/// after a probe of the key: a row the table holds under it, live or not,
/// refuses the create as conflict, as the reference host refuses it.
async fn create_of<S: Store>(
    store: &S,
    table: &Table,
    key: Option<&str>,
    own: &Map<String, Value>,
    owned: &BTreeMap<String, Map<String, Value>>,
    encoded: Option<&Map<String, Value>>,
) -> Result<Statement, Error> {
    let Some(key) = key else {
        return Err(internal(format!(
            "a create of {} reached the adapter without a key",
            table.type_name
        ))
        .into());
    };
    let dialect = store.dialect();
    let key_bind = key_value(table, key)?;
    let probe = format!(
        "SELECT 1 AS one FROM {} WHERE {} = {}",
        quote(&table.table),
        quote(&table.key.column),
        placeholder(dialect, 1)
    );
    if !store
        .query(&probe, std::slice::from_ref(&key_bind))
        .await?
        .is_empty()
    {
        return Err(Refusal::new(
            Code::Conflict,
            format!("{} {key} already exists", table.type_name),
        )
        .into());
    }
    let mut assigned = vec![(table.key.column.clone(), key_bind)];
    assigned.extend(own_columns(table, own, encoded)?);
    assigned.extend(owned_columns(table, owned)?);
    let columns: Vec<String> = assigned.iter().map(|(column, _)| quote(column)).collect();
    let mut binder = Binder::new(dialect);
    let placeholders: Vec<String> = assigned
        .into_iter()
        .map(|(_, value)| binder.bind(value))
        .collect();
    Ok(Statement::write(
        format!(
            "INSERT INTO {} ({}) VALUES ({})",
            quote(&table.table),
            columns.join(", "),
            placeholders.join(", ")
        ),
        binder.values,
    ))
}

/// A write of one row held to the version expected, and live: `head` and
/// `WHERE key AND version[ AND live]`.
fn held_write(
    binder: &mut Binder,
    table: &Table,
    key: &str,
    expected: i64,
    head: &str,
) -> Result<Statement, Error> {
    held_in(binder, table, key, expected, head, &live_and(table))
}

/// [`held_write`] of a soft-deleted row (#1360): a restore's or a purge's.
fn held_deleted(
    binder: &mut Binder,
    table: &Table,
    key: &str,
    expected: i64,
    head: &str,
) -> Result<Statement, Error> {
    let Some(deleted) = state_of(table, true) else {
        return Err(no_soft_delete(table).into());
    };
    held_in(
        binder,
        table,
        key,
        expected,
        head,
        &format!(" AND {deleted}"),
    )
}

fn held_in(
    binder: &mut Binder,
    table: &Table,
    key: &str,
    expected: i64,
    head: &str,
    state: &str,
) -> Result<Statement, Error> {
    let at_key = binder.bind(key_value(table, key)?);
    // A table the layout holds read-only (D152) has no version column:
    // its row is held by its key alone.
    let at_version = if table.version.is_empty() {
        String::new()
    } else {
        format!(
            " AND {} = {}",
            quote(&table.version),
            binder.bind(Bind::Int(expected))
        )
    };
    let text = format!(
        "{head} WHERE {} = {at_key}{at_version}{state}",
        quote(&table.key.column)
    );
    Ok(Statement::write(text, std::mem::take(&mut binder.values)))
}

// next_version is the set that moves a row's version on with a write; none
// for a table the layout holds read-only (D152), which composes no behavior
// and has no version column, whose repository's write runs through the
// core all the same.
fn next_version(table: &Table) -> Option<String> {
    if table.version.is_empty() {
        return None;
    }
    let version = quote(&table.version);
    Some(format!("{version} = {version} + 1"))
}

// fence_bumps returns the SET assignments that advance @fenced counters on a
// row update or soft delete (D119): each fence covering an assigned column,
// or any update when covers is empty and has_sets is true, unless the write
// assigns the fence column itself.
fn fence_bumps(fences: &[Fence], assigned: &HashSet<String>, has_sets: bool) -> Vec<String> {
    if fences.is_empty() || !has_sets {
        return Vec::new();
    }
    let mut bumps = Vec::new();
    for fence in fences {
        if assigned.contains(&fence.column) {
            continue;
        }
        let covered =
            fence.covers.is_empty() || fence.covers.iter().any(|col| assigned.contains(col));
        if covered {
            let col = quote(&fence.column);
            bumps.push(format!("{col} = {col} + 1"));
        }
    }
    bumps
}

/// The own columns a write sets: the caller's encoded columns for the
/// command's own row, then each own field of the change set by the
/// layout's column that they do not name: an operation's write of the
/// row's own fields (Revisions' approve, D103's step 4) beside the audit
/// stamps its caller encoded. A null for a field the table has no column
/// for clears nothing, as a merge patch's null for a member the document
/// lacks; a value for one refuses the command as internal.
fn own_columns(
    table: &Table,
    own: &Map<String, Value>,
    encoded: Option<&Map<String, Value>>,
) -> Result<Vec<(String, Bind)>, Error> {
    let mut out: Vec<(String, Bind)> = encoded
        .into_iter()
        .flatten()
        .map(|(column, value)| (column.clone(), Bind::of_json(value)))
        .collect();
    for (field, value) in own {
        let Some(column) = table.own.iter().find(|column| column.field == *field) else {
            if value.is_null() {
                continue;
            }
            return Err(internal(format!(
                "{} has no own field {field} in the behaviors' layout",
                table.type_name
            ))
            .into());
        };
        if encoded.is_some_and(|encoded| encoded.contains_key(&column.column)) {
            continue;
        }
        out.push((column.column.clone(), to_column(value, column, table)?));
    }
    Ok(out)
}

/// The owned columns a write sets, each use's declared field by its layout
/// column; null clears one.
fn owned_columns(
    table: &Table,
    owned: &BTreeMap<String, Map<String, Value>>,
) -> Result<Vec<(String, Bind)>, Error> {
    let mut out = Vec::new();
    for (use_id, fields) in owned {
        let Some(used) = table.uses.iter().find(|used| used.id == *use_id) else {
            return Err(internal(format!(
                "{} has no use {use_id} in the behaviors' layout",
                table.type_name
            ))
            .into());
        };
        for (name, value) in fields {
            let Some(field) = used.fields.iter().find(|field| field.name == *name) else {
                return Err(internal(format!(
                    "{}'s use {use_id} ({}) has no field {name} in the behaviors' layout",
                    table.type_name, used.behavior
                ))
                .into());
            };
            out.push((
                field.column.column.clone(),
                to_column(value, &field.column, table)?,
            ));
        }
    }
    Ok(out)
}

/// The values of one statement, each bound at the next placeholder.
struct Binder {
    dialect: Dialect,
    values: Vec<Bind>,
}

impl Binder {
    fn new(dialect: Dialect) -> Self {
        Binder {
            dialect,
            values: Vec::new(),
        }
    }

    fn bind(&mut self, value: Bind) -> String {
        self.values.push(value);
        placeholder(self.dialect, self.values.len())
    }
}

/// The database's clock as an update stamps a row with it
/// ([`crate::ExecuteOptions::now_columns`]).
fn stamp_now(dialect: Dialect) -> &'static str {
    match dialect {
        Dialect::Postgres => "statement_timestamp()",
        Dialect::Sqlite => "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')",
    }
}

/// A column as a row read selects it: Postgres's `to_jsonb` of it, its
/// value as JSON, which keeps a number's text and reads every type alike;
/// SQLite's as it is stored.
fn selected(dialect: Dialect, column: &str) -> String {
    match dialect {
        Dialect::Postgres => format!("to_jsonb({})", quote(column)),
        Dialect::Sqlite => quote(column),
    }
}

/// The condition a soft-deletable table's live rows meet, or with `deleted`
/// its deleted ones (#1360); `None` for a table with no soft delete, every
/// row of which is live.
fn state_of(table: &Table, deleted: bool) -> Option<String> {
    let not = if deleted { "NOT " } else { "" };
    table
        .live
        .as_ref()
        .map(|live| format!("{} IS {not}NULL", quote(&live.column)))
}

/// The condition a statement adds for a soft-deletable table: the row is
/// live.
fn live_and(table: &Table) -> String {
    table
        .live
        .as_ref()
        .map(|live| format!(" AND {} IS NULL", quote(&live.column)))
        .unwrap_or_default()
}

/// A soft-deletable table's live rows, as a whole statement's condition.
fn live_where(table: &Table) -> String {
    table
        .live
        .as_ref()
        .map(|live| format!(" WHERE {} IS NULL", quote(&live.column)))
        .unwrap_or_default()
}

fn json_of(value: &impl Serialize) -> String {
    serde_json::to_string(value).unwrap_or_default()
}

#[cfg(all(test, feature = "sqlite"))]
#[path = "walk_tests.rs"]
mod walk_tests;
