//! The host loop over a [`Store`] that answers at once, which a host in one
//! process runs (the SQLite store, the in-memory one): each request in one
//! transaction, its reads answered, its unit applied whole, run again from
//! fresh state when a fence did not hold, up to [`MAX_ATTEMPTS`] times,
//! then refused as `busy`. The runner runs what the change queue holds and
//! the deadlines due, each a request of its own, as an API's behavior
//! worker runs a table's queues (D103). A host whose store answers later (an
//! asynchronous Postgres client) writes the same loop over its own calls.

use serde_json::Value;
use superschematic_rules::{Caller, Code, Refusal};

use crate::handler::{Context, Done, Handler, HandlerStep, Request};
use crate::store::{Fresh, Store, StoreAnswer, StoreAnswers, StoreRead};

/// How many times a request whose rows moved runs before it is refused as
/// busy (D103's bound).
pub const MAX_ATTEMPTS: usize = 8;

/// How many rounds of reads one run of a request makes before it is
/// refused as internal.
pub const MAX_READ_ROUNDS: usize = 256;

/// How many changes and deadlines one call of [`run_due`] runs, the ones
/// the runs queue among them.
pub const MAX_RUNS: usize = 1024;

/// How many changes [`run_due`] runs from one read of the queue. What a run
/// queues comes after everything the queue held, so the order is the one a
/// read before each would give; a delete of a thousand rows queues a
/// thousand changes (#1360), and reading them all before each is what a
/// drain of them would spend its time on.
const QUEUE_PAGE: usize = 64;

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
        match attempt_whole(handler, store, request, context) {
            Ok(Tried::Applied(response, signals, wrote)) => {
                store.commit()?;
                return Ok(Published {
                    response,
                    signals,
                    wrote,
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
                return Err(refusal);
            }
        }
    }
    Err(Refusal::new(
        Code::Busy,
        format!(
            "{}: the rows kept moving while the request ran; it ran {MAX_ATTEMPTS} times and nothing was written, so it may be tried again",
            kind_of(request)
        ),
    ))
}

// What one run of a request in the store's transaction came to.
enum Tried {
    /// Its unit applied: its response, the signals the unit sent and
    /// whether it wrote.
    Applied(
        Result<Value, Refusal>,
        Vec<crate::signals::HostSignal>,
        bool,
    ),
    /// A fence did not hold.
    Moved,
    /// A refusal that takes back what the transaction wrote so far.
    Undone(Refusal),
}

// attempt_whole runs a request once in the store's transaction. A batch
// (#1317) runs an item at a time, each a batch of one that says where it
// stands, its unit applied before the next item reads, so an item reads
// what the ones before it wrote; the first item refused undoes them all.
fn attempt_whole<S: Store>(
    handler: &Handler<'_>,
    store: &mut S,
    request: &Request,
    context: &Context,
) -> Result<Tried, Refusal> {
    let Request::Batch {
        items,
        offset: 0,
        total: None,
    } = request
    else {
        return attempt(handler, store, request, context);
    };
    if items.len() < 2 {
        return attempt(handler, store, request, context);
    }
    let mut results = Vec::with_capacity(items.len());
    let mut signals = Vec::new();
    let mut wrote = false;
    for (offset, item) in items.iter().enumerate() {
        let one = Request::Batch {
            items: vec![item.clone()],
            offset,
            total: Some(items.len()),
        };
        match attempt(handler, store, &one, context)? {
            Tried::Applied(Ok(mut response), sent, written) => {
                if let Some(Value::Array(result)) = response.get_mut("results").map(Value::take) {
                    results.extend(result);
                }
                signals.extend(sent);
                wrote |= written;
            }
            Tried::Applied(Err(refusal), ..) | Tried::Undone(refusal) => {
                return Ok(Tried::Undone(refusal))
            }
            Tried::Moved => return Ok(Tried::Moved),
        }
    }
    Ok(Tried::Applied(
        Ok(serde_json::json!({"results": results})),
        signals,
        wrote,
    ))
}

// attempt runs a request once in the store's transaction: applied when its
// unit applied, moved when a fence did not hold.
fn attempt<S: Store>(
    handler: &Handler<'_>,
    store: &mut S,
    request: &Request,
    context: &Context,
) -> Result<Tried, Refusal> {
    let mut answers = StoreAnswers::new();
    for _ in 0..MAX_READ_ROUNDS {
        match handler.run(request, context, &answers) {
            HandlerStep::Read(reads) => {
                for read in reads {
                    let answer = store.read(&read)?;
                    answers.answer(read, answer);
                }
            }
            HandlerStep::Done(Done { mut response, unit }) => {
                let wrote = !unit.is_empty();
                if !wrote || store.apply(&unit)? {
                    if let Ok(response) = &mut response {
                        refresh(store, &unit.fresh, response)?;
                    }
                    return Ok(Tried::Applied(response, unit.signals, wrote));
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

/// Runs what the change queue holds, first in first out, then the deadlines
/// due at `now`, earliest first, then the changes those queued, and on,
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
    loop {
        let mut progressed = false;
        loop {
            let queued = store.queued()?;
            if queued.is_empty() {
                break;
            }
            for first in queued.into_iter().take(QUEUE_PAGE) {
                if ran.len() >= MAX_RUNS {
                    return Ok(ran);
                }
                let request = Request::Change {
                    type_name: first.type_name,
                    id: first.id,
                    change: first.change,
                    seq: Some(first.seq),
                };
                let one = served(handler, store, request, &context(fresh));
                let refused = one.outcome.is_err();
                ran.push(one);
                progressed = true;
                // Another runner may have taken what is left of the page.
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
        if !progressed || store.queued()?.is_empty() {
            return Ok(ran);
        }
    }
}
