//! The host loop over a [`Store`] that answers at once, which a host in one
//! process runs (the SQLite store, the in-memory one): each request in one
//! transaction, its reads answered, its unit applied whole, run again from
//! fresh state when a fence did not hold, up to [`MAX_ATTEMPTS`] times,
//! then refused as `busy`. The runner runs what the change queue holds and
//! the deadlines due, each a request of its own, as an API's behavior
//! worker runs a table's queues (D103). A host whose store answers later (an
//! asynchronous Postgres client) writes the same loop over its own calls.

use serde_json::Value;
pub use superschematic_rules::MAX_ATTEMPTS;
use superschematic_rules::{busy_request, Caller, Refusal};

use crate::handler::{Context, Done, Handler, HandlerStep, Request};
use crate::settle::{answered, settled};
use crate::store::{Fresh, Store, StoreAnswer, StoreAnswers, StoreRead, Unit};

/// How many rounds of reads one run of a request makes before it is
/// refused as internal.
pub const MAX_READ_ROUNDS: usize = 256;

/// How many changes and deadlines one call of [`run_due`] runs, the ones
/// the runs queue among them.
pub const MAX_RUNS: usize = 1024;

/// How many changes one call of [`run_due`] runs before it looks at the
/// deadlines due, so a change that queues the next one, a running total
/// that settles down its rows (#1315), holds up no deadline.
pub const CHANGES_IN_TURN: usize = 100;

/// Runs one request to its response over a store, in a transaction of its
/// own: committed when its unit applies (a refused request's unit, a
/// deadline's spend, among them), rolled back otherwise.
pub fn serve<S: Store>(
    handler: &Handler<'_>,
    store: &mut S,
    request: &Request,
    context: &Context,
) -> Result<Value, Refusal> {
    serve_publishing(handler, store, request, context)?.response
}

/// What a request served to its response came to: the response, the
/// signals its committed unit sent (D77's primitive 2), which the host
/// publishes to its streams, none when it rolled back, and whether its
/// committed unit wrote, so the host wakes the event streams it serves,
/// which may find what the unit appended to the event queue (D117).
#[derive(Clone, Debug, PartialEq)]
pub struct Published {
    pub response: Result<Value, Refusal>,
    pub signals: Vec<crate::signals::HostSignal>,
    pub wrote: bool,
}

/// Runs one request as [`serve`] does, and answers the signals its unit
/// sent once the transaction committed: what the host publishes after the
/// commit, the store having kept none of them. A failure of the store
/// itself is the error.
pub fn serve_publishing<S: Store>(
    handler: &Handler<'_>,
    store: &mut S,
    request: &Request,
    context: &Context,
) -> Result<Published, Refusal> {
    store.set_namespace(context.namespace());
    for _ in 0..MAX_ATTEMPTS {
        store.begin()?;
        let tried = attempt_whole(handler, store, request, context).and_then(|tried| {
            let moved = matches!(tried, Tried::Applied(_)) && !store.stands()?;
            Ok(if moved { Tried::Moved } else { tried })
        });
        match tried {
            Ok(Tried::Applied(Applied { response, unit })) => {
                store.commit()?;
                return Ok(Published {
                    response,
                    wrote: !unit.is_empty(),
                    signals: unit.signals,
                });
            }
            Ok(Tried::Moved) => store.rollback()?,
            // A batch an item refused: what the items before it wrote goes
            // with the rollback.
            Ok(Tried::Undone(refusal)) => {
                store.rollback()?;
                return Ok(Published {
                    response: Err(refusal),
                    signals: Vec::new(),
                    wrote: false,
                });
            }
            Err(refusal) => {
                store.rollback()?;
                // A statement over what a table no longer holds failed for
                // that alone.
                if store.stands().unwrap_or(true) {
                    return Err(refusal);
                }
            }
        }
    }
    Err(busy_request(&kind_of(request), MAX_ATTEMPTS))
}

// What a request whose unit applied came to: its response and the unit.
pub(crate) struct Applied {
    pub response: Result<Value, Refusal>,
    pub unit: Unit,
}

// What one run of a request in the store's transaction came to.
pub(crate) enum Tried {
    /// Its unit applied.
    Applied(Applied),
    /// A fence did not hold.
    Moved,
    /// A refusal that takes back what the transaction wrote so far.
    Undone(Refusal),
}

// attempt_whole runs a request once in the store's transaction. A batch
// (#1317) runs an item at a time, each a batch of one that says where it
// stands, its unit applied before the next item reads, so an item reads
// what the ones before it wrote; the first item refused undoes them all.
// The formulas the request left stale settle after it, a batch's once and
// after its last item (#1314), and a create or an update of a row that had
// one answers with the row as the settle left it.
fn attempt_whole<S: Store>(
    handler: &Handler<'_>,
    store: &mut S,
    request: &Request,
    context: &Context,
) -> Result<Tried, Refusal> {
    // Each attempt (including a retry) starts with no live answer. A
    // batch can only write rows, so all of its items see the same schema.
    let mut handler = handler.clone();
    let settling = handler.settling();
    let items = match request {
        Request::Batch {
            items,
            offset: 0,
            total: None,
        } if items.len() > 1 || (items.len() == 1 && settling.is_some()) => items,
        _ => {
            let mut applied = match attempt(&mut handler, store, request, context)? {
                Tried::Applied(applied) => applied,
                other => return Ok(other),
            };
            if let (Some(settling), Ok(response)) = (settling, &mut applied.response) {
                let row = answered(request, &applied.unit);
                let answers = vec![(row, response)];
                if !settled(
                    &handler,
                    settling,
                    store,
                    &mut applied.unit,
                    answers,
                    context,
                )? {
                    return Ok(Tried::Moved);
                }
            }
            return Ok(Tried::Applied(applied));
        }
    };
    let mut results = Vec::with_capacity(items.len());
    let mut rows = Vec::with_capacity(items.len());
    let mut unit = Unit::default();
    for (offset, item) in items.iter().enumerate() {
        let one = Request::Batch {
            items: vec![item.clone()],
            offset,
            total: Some(items.len()),
        };
        let applied = match attempt(&mut handler, store, &one, context)? {
            Tried::Applied(applied) => applied,
            other => return Ok(other),
        };
        match applied.response {
            Ok(mut response) => {
                if let Some(Value::Array(result)) = response.get_mut("results").map(Value::take) {
                    results.extend(result);
                }
            }
            Err(refusal) => return Ok(Tried::Undone(refusal)),
        }
        rows.push(answered(item, &applied.unit));
        unit.writes.extend(applied.unit.writes);
        unit.signals.extend(applied.unit.signals);
    }
    if let Some(settling) = settling {
        let answers = rows.into_iter().zip(&mut results).collect();
        if !settled(&handler, settling, store, &mut unit, answers, context)? {
            return Ok(Tried::Moved);
        }
    }
    Ok(Tried::Applied(Applied {
        response: Ok(serde_json::json!({"results": results})),
        unit,
    }))
}

// attempt runs a request once in the store's transaction: applied when its
// unit applied, moved when a fence did not hold.
pub(crate) fn attempt<S: Store>(
    handler: &mut Handler<'_>,
    store: &mut S,
    request: &Request,
    context: &Context,
) -> Result<Tried, Refusal> {
    let mut answers = StoreAnswers::new();
    for _ in 0..MAX_READ_ROUNDS {
        match handler.resume(request, context, &answers) {
            HandlerStep::Read(reads) => {
                if matches!(request, Request::List { .. })
                    && reads.len() > 1
                    && !reads.contains(&StoreRead::Live)
                {
                    store.read_page(reads, &mut answers)?;
                    continue;
                }
                for read in reads {
                    if read == StoreRead::Live {
                        if let Some(prepared) = store.prepared_live(handler) {
                            handler.prepared = Some(prepared);
                            continue;
                        }
                    }
                    let answer = store.read(&read)?;
                    match (read, answer) {
                        (StoreRead::Live, StoreAnswer::Live(versions)) => {
                            handler.prepared =
                                Some(handler.prepare_versions(store.namespace(), versions));
                        }
                        (read, answer) => answers.answer(read, answer),
                    }
                }
            }
            HandlerStep::Done(Done { mut response, unit }) => {
                if unit.is_empty() || store.apply(&unit)? {
                    // A publish may settle formulas in the same transaction.
                    if matches!(request, Request::Publish { .. }) {
                        handler.prepared = None;
                    }
                    if let Ok(response) = &mut response {
                        refresh(store, &unit.fresh, response)?;
                    }
                    return Ok(Tried::Applied(Applied { response, unit }));
                }
                return Ok(Tried::Moved);
            }
        }
    }
    Err(Refusal::internal(format!(
        "{}: the request still asked for reads after {MAX_READ_ROUNDS} rounds",
        kind_of(request)
    )))
}

// refresh puts what the store resolved as it wrote a unit's rows in the
// response that shows them, read in the same transaction.
fn refresh<S: Store>(store: &mut S, rows: &[Fresh], response: &mut Value) -> Result<(), Refusal> {
    for fresh in rows {
        let read = StoreRead::Row {
            type_name: fresh.type_name.clone(),
            id: fresh.id.clone(),
        };
        if let StoreAnswer::Row(row) = store.read(&read)? {
            fresh.put(response, row.as_ref());
        }
    }
    Ok(())
}

fn kind_of(request: &Request) -> String {
    serde_json::to_value(request)
        .ok()
        .and_then(|value| value.get("kind").and_then(Value::as_str).map(str::to_owned))
        .unwrap_or_default()
}

/// One change or deadline the runner ran, what it came to, the signals it
/// sent, which the host publishes, and whether its unit wrote, as
/// [`Published`] has it.
#[derive(Clone, Debug, PartialEq)]
pub struct Ran {
    pub request: Request,
    pub outcome: Result<Value, Refusal>,
    pub signals: Vec<crate::signals::HostSignal>,
    pub wrote: bool,
}

// served is a runner's request served, its signals beside its outcome.
fn served<S: Store>(
    handler: &Handler<'_>,
    store: &mut S,
    request: Request,
    context: &Context,
) -> Ran {
    let (outcome, signals, wrote) = match serve_publishing(handler, store, &request, context) {
        Ok(Published {
            response,
            signals,
            wrote,
        }) => (response, signals, wrote),
        Err(refusal) => (Err(refusal), Vec::new(), false),
    };
    Ran {
        request,
        outcome,
        signals,
        wrote,
    }
}

/// Runs what the change queue holds, first in first out and at most
/// [`CHANGES_IN_TURN`] at a time, then the deadlines due at `now`, earliest
/// first, then the changes still there and the ones those queued, and on,
/// until neither holds any or [`MAX_RUNS`] have run: each a request of its
/// own as `caller`, at `now`, with a request id and a UUID from `fresh`.
pub fn run_due<S: Store>(
    handler: &Handler<'_>,
    store: &mut S,
    now: i64,
    caller: &Caller,
    fresh: &mut dyn FnMut() -> (String, u128),
) -> Result<Vec<Ran>, Refusal> {
    let mut ran: Vec<Ran> = Vec::new();
    let namespace = store.namespace().to_owned();
    let context = |fresh: &mut dyn FnMut() -> (String, u128)| {
        let (request, id) = fresh();
        Context {
            caller: caller.clone(),
            now,
            request,
            id,
            namespace: namespace.clone(),
        }
    };
    let mut next = None;
    loop {
        let mut progressed = false;
        // The queue as it is now, in turn: a change it does not hold yet is
        // behind the ones it holds, and is read once they have run.
        let mut turn = CHANGES_IN_TURN;
        while turn > 0 && ran.len() < MAX_RUNS {
            let queued = match next.take() {
                Some(changes) => changes,
                None => store.queued_batch(turn.min(MAX_RUNS - ran.len()))?,
            };
            if queued.is_empty() {
                break;
            }
            for change in queued.into_iter().take(turn) {
                if ran.len() >= MAX_RUNS {
                    return Ok(ran);
                }
                turn -= 1;
                let request = Request::Change {
                    type_name: change.type_name,
                    id: change.id,
                    change: change.change,
                    seq: Some(change.seq),
                };
                let one = served(handler, store, request, &context(fresh));
                let refused = one.outcome.is_err();
                ran.push(one);
                progressed = true;
                // Another runner may have taken the rest of what was read.
                if refused {
                    break;
                }
            }
        }
        for due in store.due(now)? {
            if ran.len() >= MAX_RUNS {
                return Ok(ran);
            }
            let request = Request::Deadline {
                type_name: due.type_name,
                id: due.id,
                use_id: due.use_id,
                name: due.name,
                at: due.at,
                payload: due.payload,
            };
            ran.push(served(handler, store, request, &context(fresh)));
            progressed = true;
        }
        if !progressed || ran.len() == MAX_RUNS {
            return Ok(ran);
        }
        // Deadlines can queue more changes. Use this page on the next
        // turn instead of reading it a second time.
        let changes = store.queued_batch(CHANGES_IN_TURN.min(MAX_RUNS - ran.len()))?;
        if changes.is_empty() {
            return Ok(ran);
        }
        next = Some(changes);
    }
}
