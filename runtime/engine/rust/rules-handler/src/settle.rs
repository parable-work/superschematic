//! What the host loop of a host with a formula evaluator does for a request
//! that leaves rows with a stale formula (#1314): it settles their sources
//! in the request's own transaction. A row's `pending`, read as the caller
//! that settles, lists its stale fields with their inputs; the evaluator
//! computes them ([`Pending::compute`]); and `settle` takes the values and
//! the errors. A pending or a settle the handler refuses leaves the row
//! stale, as a host with no evaluator would: the write stands, and a later
//! settle computes it.

use std::collections::BTreeMap;

use serde_json::{Map, Value};
use superschematic_rules::formulas::{settling_caller, FormulaRunner, Pending, FORMULAS};
use superschematic_rules::{Caller, Refusal};

use crate::handler::{Context, Handler, Request};
use crate::serve::{attempt, serve_publishing, Applied, Tried};
use crate::signals::HostSignal;
use crate::store::{Store, StoreWrite, Unit};

/// What a handler settles formulas with ([`Handler::with_formulas`]): the
/// evaluator, and who reads what is pending and settles, which a settle
/// gives the permission the type's config names.
#[derive(Clone, Copy)]
pub(crate) struct Settling<'a> {
    pub runner: &'a dyn FormulaRunner,
    pub caller: &'a Caller,
}

// stale_rows is the rows a unit wrote that hold a stale formula field, each
// once and in the order they were written last: an insert, an update, a
// rewrite or a restore whose Formulas use owns `hasStale` true.
fn stale_rows(unit: &Unit) -> Vec<(&str, &str)> {
    let mut rows: Vec<(&str, &str)> = Vec::new();
    for write in &unit.writes {
        let (StoreWrite::Insert {
            type_name,
            id,
            owned,
            ..
        }
        | StoreWrite::Update {
            type_name,
            id,
            owned,
            ..
        }
        | StoreWrite::Rewrite {
            type_name,
            id,
            owned,
            ..
        }
        | StoreWrite::Restore {
            type_name,
            id,
            owned,
            ..
        }) = write
        else {
            continue;
        };
        let row = (type_name.as_str(), id.as_str());
        rows.retain(|held| *held != row);
        let stale = owned.get(FORMULAS).and_then(|owned| owned.get("hasStale"));
        if stale == Some(&Value::Bool(true)) {
            rows.push(row);
        }
    }
    rows
}

/// What reads again the row a create, an update, an upsert or a restore
/// answers with:
/// the row of the request's type its unit created, the row it names, or
/// the one that holds its key. `None` for any other request.
pub(crate) fn answered(request: &Request, unit: &Unit) -> Option<Request> {
    match request {
        Request::Update { type_name, id, .. } | Request::Restore { type_name, id, .. } => {
            Some(Request::Get {
                type_name: type_name.clone(),
                id: id.clone(),
            })
        }
        Request::Upsert { type_name, key, .. } => Some(Request::Lookup {
            type_name: type_name.clone(),
            key: key.clone(),
        }),
        Request::Create { type_name, .. } => unit.writes.iter().find_map(|write| match write {
            StoreWrite::Insert {
                type_name: written,
                id,
                ..
            } if written == type_name => Some(Request::Get {
                type_name: written.clone(),
                id: id.clone(),
            }),
            _ => None,
        }),
        _ => None,
    }
}

/// Settles each row a request's unit left with a stale formula, in the
/// store's transaction, and gives each answer that shows a row, when any
/// was settled, as the settle left it, read as the request's caller. The
/// signals the settles send join the request's. False when a fence did not
/// hold, which runs the request again.
pub(crate) fn settled<S: Store>(
    handler: &Handler<'_>,
    settling: Settling<'_>,
    store: &mut S,
    unit: &mut Unit,
    answers: Vec<(Option<Request>, &mut Value)>,
    context: &Context,
) -> Result<bool, Refusal> {
    // Who settles each type's rows, read from its describe once a request.
    let mut callers: BTreeMap<&str, Option<Caller>> = BTreeMap::new();
    let mut any = false;
    let mut signals = Vec::new();
    for (at, (type_name, id)) in stale_rows(unit).into_iter().enumerate() {
        if !callers.contains_key(type_name) {
            let describe = Request::Describe {
                type_name: type_name.to_owned(),
            };
            let as_host = as_caller(context, settling.caller.clone(), at, "describe");
            let Some(described) = ask(handler, store, &describe, &as_host)? else {
                return Ok(false);
            };
            let caller = settles(settling, described.response.ok().as_ref());
            callers.insert(type_name, caller);
        }
        let Some(Some(caller)) = callers.get(type_name) else {
            continue;
        };
        let pending = as_caller(context, caller.clone(), at, "pending");
        let settle = as_caller(context, caller.clone(), at, "settle");
        match settle_row(
            handler,
            settling.runner,
            store,
            (type_name, id),
            [&pending, &settle],
        )? {
            RowSettled::Moved => return Ok(false),
            RowSettled::Left => {}
            RowSettled::Settled { sent, .. } => {
                any = true;
                signals.extend(sent);
            }
        }
    }
    unit.signals.extend(signals);
    if !any {
        return Ok(true);
    }
    for (row, answer) in answers {
        let Some(again) = row else {
            continue;
        };
        match ask(handler, store, &again, context)? {
            None => return Ok(false),
            Some(got) => {
                if let Ok(row) = got.response {
                    *answer = row;
                }
            }
        }
    }
    Ok(true)
}

/// What settling one row's sources came to.
pub(crate) enum RowSettled {
    /// A fence did not hold.
    Moved,
    /// Nothing of it is a source the evaluator computes now, or the handler
    /// refused its pending or its settle: the row is as it was.
    Left,
    /// It was settled: what its settle answered, and the signals it sent.
    Settled {
        answer: Value,
        sent: Vec<HostSignal>,
    },
}

/// Settles one row's sources.
pub(crate) fn settle_row<S: Store>(
    handler: &Handler<'_>,
    runner: &dyn FormulaRunner,
    store: &mut S,
    (type_name, id): (&str, &str),
    [pending, settle]: [&Context; 2],
) -> Result<RowSettled, Refusal> {
    let operation = |operation: &str, params: Value| Request::Operation {
        type_name: type_name.to_owned(),
        id: id.to_owned(),
        use_id: FORMULAS.to_owned(),
        operation: operation.to_owned(),
        params,
        preconditions: Map::new(),
        expected_version: None,
    };
    let listing = operation("pending", Value::Object(Map::new()));
    let Some(listed) = ask(handler, store, &listing, pending)? else {
        return Ok(RowSettled::Moved);
    };
    let Some(listed) = listed.response.ok().as_ref().and_then(Pending::of) else {
        return Ok(RowSettled::Left);
    };
    let Some(computed) = listed.compute(runner) else {
        return Ok(RowSettled::Left);
    };
    let settling = operation("settle", listed.settle(computed));
    Ok(match ask(handler, store, &settling, settle)? {
        None => RowSettled::Moved,
        Some(Applied {
            response: Ok(answer),
            unit,
        }) => RowSettled::Settled {
            answer,
            sent: unit.signals,
        },
        Some(_) => RowSettled::Left,
    })
}

/// Settles one row's sources once, over what the store reads, as the host
/// loop settles a row a request left stale ([`Handler::with_formulas`]):
/// what its settle answered. The store's `apply` takes the unit, and no
/// transaction is begun or committed, so a host that keeps the unit to
/// itself computes a row and writes nothing (#1320). `None` when the row is
/// left as it is: nothing of it is a source the evaluator computes now, its
/// pending or its settle was refused, or the store's rows moved.
pub fn settle_sources<S: Store>(
    handler: &Handler<'_>,
    store: &mut S,
    row: (&str, &str),
    context: &Context,
) -> Result<Option<Value>, Refusal> {
    let Some(settling) = handler.settling() else {
        return Ok(None);
    };
    let describe = Request::Describe {
        type_name: row.0.to_owned(),
    };
    let as_host = as_caller(context, settling.caller.clone(), 0, "describe");
    let described = ask(handler, store, &describe, &as_host)?.map(|described| described.response);
    let Some(caller) = settles(settling, described.and_then(Result::ok).as_ref()) else {
        return Ok(None);
    };
    let pending = as_caller(context, caller.clone(), 0, "pending");
    let settle = as_caller(context, caller, 0, "settle");
    Ok(
        match settle_row(handler, settling.runner, store, row, [&pending, &settle])? {
            RowSettled::Settled { answer, .. } => Some(answer),
            RowSettled::Moved | RowSettled::Left => None,
        },
    )
}

/// Runs one request of the host's own in the store's transaction: what it
/// came to, or `None` when a fence did not hold.
pub(crate) fn ask<S: Store>(
    handler: &Handler<'_>,
    store: &mut S,
    request: &Request,
    context: &Context,
) -> Result<Option<Applied>, Refusal> {
    match attempt(&mut handler.clone(), store, request, context)? {
        Tried::Applied(applied) => Ok(Some(applied)),
        Tried::Moved => Ok(None),
        Tried::Undone(refusal) => Err(refusal),
    }
}

/// How many rows a page of a recalculation reads and settles
/// ([`recalculate_page`]).
pub const RECALCULATE_PAGE: usize = 100;

/// What a page of a recalculation came to.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Recalculated {
    /// The rows a settle wrote.
    pub rows: usize,
    /// The formula fields computed, and the ones whose source failed.
    pub settled: usize,
    pub failed: usize,
    /// Where the next page starts; `None` after the last.
    pub next: Option<String>,
    /// The signals the settles sent, which the host publishes, and whether
    /// any wrote, as [`crate::Published`] has them.
    pub signals: Vec<HostSignal>,
    pub wrote: bool,
}

/// Computes again a page of a type's rows that hold a stale formula, in the
/// order of their keys from `cursor` (#1314): what a host that settles
/// ([`Handler::with_formulas`]) runs over a type once a publish changed a
/// source of it, page after page until `next` is `None`. The page is read
/// in one transaction, and each row is settled in one of its own, by the
/// type as it is live then: a row written between, or a type published
/// again, refuses the settle and stays as it is for the pass or the write
/// that sees it. `None` on a host that settles nothing and for a type that
/// composes no Formulas; the refusal of its describe or of its list
/// otherwise.
pub fn recalculate_page<S: Store>(
    handler: &Handler<'_>,
    store: &mut S,
    now: i64,
    type_name: &str,
    cursor: Option<&str>,
    fresh: &mut dyn FnMut() -> (String, u128),
) -> Result<Option<Recalculated>, Refusal> {
    let Some(settling) = handler.settling() else {
        return Ok(None);
    };
    let namespace = store.namespace().to_owned();
    let mut context = |caller: &Caller| {
        let (request, id) = fresh();
        Context::new(caller.clone(), now, request, id).with_namespace(namespace.clone())
    };
    let describe = Request::Describe {
        type_name: type_name.to_owned(),
    };
    let as_host = context(settling.caller);
    let described = serve_publishing(handler, store, &describe, &as_host)?.response?;
    let Some(caller) = settles(settling, Some(&described)) else {
        return Ok(None);
    };
    let mut params = Map::new();
    params.insert("all".into(), Value::Bool(true));
    params.insert("limit".into(), Value::from(RECALCULATE_PAGE));
    if let Some(cursor) = cursor {
        params.insert("cursor".into(), Value::from(cursor));
    }
    let stale = Request::TableOperation {
        type_name: type_name.to_owned(),
        use_id: FORMULAS.to_owned(),
        operation: "staleFormulas".to_owned(),
        params: Value::Object(params),
    };
    let listed = serve_publishing(handler, store, &stale, &context(&caller))?.response?;
    let mut page = Recalculated {
        next: listed
            .get("next")
            .and_then(Value::as_str)
            .map(str::to_owned),
        ..Recalculated::default()
    };
    let items = listed.get("items").and_then(Value::as_array);
    for item in items.into_iter().flatten() {
        let (Some(id), Some(pending)) = (item.get("id").and_then(Value::as_str), Pending::of(item))
        else {
            continue;
        };
        let Some(computed) = pending.compute(settling.runner) else {
            continue;
        };
        let settle = Request::Operation {
            type_name: type_name.to_owned(),
            id: id.to_owned(),
            use_id: FORMULAS.to_owned(),
            operation: "settle".to_owned(),
            params: pending.settle(computed),
            preconditions: Map::new(),
            expected_version: None,
        };
        let settled = serve_publishing(handler, store, &settle, &context(&caller))?;
        page.signals.extend(settled.signals);
        page.wrote |= settled.wrote;
        if let Ok(answer) = settled.response {
            let count = |member: &str| {
                answer
                    .get(member)
                    .and_then(Value::as_array)
                    .map_or(0, Vec::len)
            };
            page.rows += 1;
            page.settled += count("settled");
            page.failed += count("failed");
        }
    }
    Ok(Some(page))
}

// as_caller is the context of a request the host makes for a request's
// stale row: the time and the namespace are the request's, and its id names
// the row's place among the ones it left stale.
fn as_caller(context: &Context, caller: Caller, at: usize, what: &str) -> Context {
    Context {
        caller,
        request: format!("{}#{what}{at}", context.request),
        ..context.clone()
    }
}

// settles is who settles a type's rows, by its describe: the handler's
// caller for it, holding the permission the type's config names. None for a
// type that composes no Formulas, or whose describe was refused.
fn settles(settling: Settling<'_>, described: Option<&Value>) -> Option<Caller> {
    settling_caller(settling.caller, formulas_config(described?)?)
}

// formulas_config is the config of the Formulas use a describe names.
fn formulas_config(described: &Value) -> Option<&Value> {
    described
        .get("uses")?
        .as_array()?
        .iter()
        .find(|used| used.get("id").is_some_and(|id| id == FORMULAS))?
        .get("config")
}
