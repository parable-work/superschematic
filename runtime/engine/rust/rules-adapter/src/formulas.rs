//! What a host with a formula evaluator does for Formulas (#1314), as the
//! TypeScript adapter's `src/rules-formulas.ts` does: the rows a command's
//! change set left with a stale formula are settled in the transaction of
//! its write, each row's pending read as the host's settling caller and its
//! sources computed by the evaluator. The computing itself is
//! [`superschematic_rules::formulas`]'s, which the request handler's hosts
//! share.

use serde_json::{Map, Value};
use superschematic_rules::formulas::{settling_caller, sources_of, Pending, FORMULAS};
use superschematic_rules::{
    Action, Answer, Answers, Caller, ChangeSet, Command, ReadRequest, RowWrite,
};

use crate::host::Host;
use crate::layout::{Layout, Table};
use crate::run::{alone, Store};
use crate::{DeadlineRun, Error, ExecuteOptions};

/// A row a command left with a stale formula: its type and its key.
pub(crate) type StaleRow = (String, String);

// config is a type's Formulas config, when it composes one and a formula of
// it gives its source. A type whose formulas all name their functions is
// its implementation's to settle.
fn config(table: &Table) -> Option<&Value> {
    let used = table
        .spec
        .uses
        .iter()
        .find(|used| used.behavior == FORMULAS)?;
    let config = used.config.as_ref()?;
    sources_of(config).next()?;
    Some(config)
}

/// The rows a command's change set wrote that hold a stale formula, each
/// once, of a type one of whose formulas gives its source. An update names
/// the owned fields it sets alone, so a row that was stale before and is
/// stale still is known by the read the core made of it.
pub(crate) fn stale_rows(
    layout: &Layout,
    key: Option<&str>,
    changes: &ChangeSet,
    answers: &Answers,
) -> Vec<StaleRow> {
    let mut rows: Vec<StaleRow> = Vec::new();
    for write in &changes.rows {
        let (type_name, written, owned) = match write {
            RowWrite::Create {
                type_name,
                key: made,
                owned,
                ..
            } => (type_name, made.as_deref().or(key), owned),
            RowWrite::Update {
                type_name,
                key,
                owned,
                ..
            }
            | RowWrite::Restore {
                type_name,
                key,
                owned,
                ..
            } => (type_name, Some(key.as_str()), owned),
            _ => continue,
        };
        let (Some(written), Some(_)) = (written, layout.table(type_name).and_then(config)) else {
            continue;
        };
        let row = (type_name.clone(), written.to_owned());
        rows.retain(|held| *held != row);
        let set = owned.get(FORMULAS).and_then(|owned| owned.get("hasStale"));
        let stale = match set {
            Some(set) => set == &Value::Bool(true),
            None => !matches!(write, RowWrite::Create { .. }) && was_stale(answers, &row),
        };
        if stale {
            rows.push(row);
        }
    }
    rows
}

// was_stale is whether the row the core read held a stale formula: read by
// its key, live or deleted, or by the walk that found a row a restore brings
// back beside the command's own (#1360).
fn was_stale(answers: &Answers, (type_name, key): &StaleRow) -> bool {
    answers.reads.iter().any(|read| {
        let row = match (&read.request, &read.answer) {
            (
                ReadRequest::Row {
                    type_name: of,
                    key: at,
                    ..
                },
                Answer::Row(Some(row)),
            ) if of == type_name && at == key => Some(row),
            (ReadRequest::Below { type_name: of, .. }, Answer::Linked(found))
                if of == type_name =>
            {
                found
                    .rows
                    .iter()
                    .find(|found| found.key == *key)
                    .map(|found| &found.row)
            }
            _ => None,
        };
        row.and_then(|row| row.owned.get(FORMULAS))
            .and_then(|owned| owned.get("hasStale"))
            == Some(&Value::Bool(true))
    })
}

/// Settles the sources of each row a command left stale, in the store's
/// transaction and at the command's time, as the host's settling caller.
/// The settle's write of the row stamps the table's `updatedAt`, as any
/// write of it does, and leaves who updated it as the command wrote it. A
/// pending or a settle the core refuses leaves the row stale, as a host
/// with no evaluator would: the write stands, and a later write of the row
/// settles it. A settle settles nothing more of its own.
pub(crate) async fn settle_stale<S: Store>(
    host: &Host<'_>,
    store: &S,
    rows: &[StaleRow],
    now: i64,
) -> Result<(), Error> {
    let Some((runner, given)) = host.formulas() else {
        return Ok(());
    };
    for (type_name, key) in rows {
        let Some(table) = host.layout.table(type_name) else {
            continue;
        };
        let Some(caller) = config(table).and_then(|config| settling_caller(given, config)) else {
            continue;
        };
        let listed = operation(
            host,
            store,
            (type_name, key),
            (&caller, now),
            ("pending", Value::Object(Map::new())),
            &ExecuteOptions::default(),
        )
        .await?;
        let Some(listed) = listed.as_ref().and_then(Pending::of) else {
            continue;
        };
        let Some(computed) = listed.compute(runner) else {
            continue;
        };
        let stamped = ExecuteOptions {
            now_columns: table.updated_at.iter().cloned().collect(),
            ..ExecuteOptions::default()
        };
        operation(
            host,
            store,
            (type_name, key),
            (&caller, now),
            ("settle", listed.settle(computed)),
            &stamped,
        )
        .await?;
    }
    Ok(())
}

// operation runs an operation of a row's Formulas: its result, or None when
// the core refused it.
async fn operation<S: Store>(
    host: &Host<'_>,
    store: &S,
    (type_name, key): (&str, &str),
    (caller, now): (&Caller, i64),
    (name, params): (&str, Value),
    options: &ExecuteOptions,
) -> Result<Option<Value>, Error> {
    let action = Action::Operation {
        key: key.to_owned(),
        use_id: FORMULAS.to_owned(),
        operation: name.to_owned(),
        params,
    };
    let command = Command::new(caller.clone(), now, action).with_request(host.request());
    match alone(host, store, type_name, command, options).await {
        Ok(DeadlineRun::Ran(ran)) => Ok(Some(ran.result)),
        Ok(_) | Err(Error::Refused(_)) => Ok(None),
        Err(error) => Err(error),
    }
}
