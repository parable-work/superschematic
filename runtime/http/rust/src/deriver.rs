//! The loop of a stack's Rust deriver over tables (D146, section 8.6 of
//! docs/stack-model.md): the process that fills the Derived fields of
//! tables that implement Derived (D73, D103). The behaviors' core calls no
//! model. A deriver, holding the permission each Derived config names,
//! pulls the stale fields of its tables (`staleDerivations`), hands each to
//! the project's answer, which calls a model, and settles the answers
//! (`settleDerivations`) with the hash it pulled. It is the loop the
//! TypeScript runtime's `runDeriver` runs, and the engine's
//! `derive::run_deriver` runs over an engine's types (D74), over a table's
//! repository.
//!
//! The deriver's generated `main.rs` gives [`run_deriver`] its tables by
//! name and `call`, which runs one of a table's Derived operations through
//! the database's repositories, opened as the deriver in a transaction of
//! its pool. The module knows no table: the loop is the same for every
//! one.
//!
//! It pages each table until nothing is stale, answering a page's items
//! `concurrency` at a time, and settles each page in one call. An answer
//! that panics settles as a failure, so Derived counts the attempt, and so
//! does an answer of no shape a settle takes (a confidence outside 0 to 1):
//! the loop holds each answer to the settle's parameters before it sends
//! the page, so one bad answer costs its item an attempt and never refuses
//! the page. When a pass settles and fails nothing it waits `idle` and
//! pulls again: a table has no commit to wake it. An item a settle skips
//! (for instance, vetoed by another behavior's guard without counting an
//! attempt) backs off in memory per `(table, id, field)` from `retry_min`
//! doubling to `retry_max` while its `source_hash` is unchanged, skipping
//! `answer` until its wait passes, and clears when its `source_hash` moves,
//! it settles or fails, or it leaves `staleDerivations`.
//!
//! A pull or a settle that fails for a reason time cures (the database is
//! down, a table its migration has not made yet, a command the core refuses
//! as busy) is logged and its table waited out, a second, doubling to
//! thirty, so a deriver may start before its database does. The other
//! tables go on meanwhile. A failure time does not cure, a refusal of the
//! core's other than busy (a caller without the config's permission, among
//! them) or a result of no shape the loop reads, ends the loop with the
//! table's name ([`DeriverFailure`]). The loop returns once `shutdown`
//! resolves, dropping the answers it was waiting for, and settles nothing
//! after that.
//!
//! An environment's settings may map each model label to a provider's model
//! and cap what the answers cost in a UTC day (#651), which reach the
//! process as `DERIVER_MODELS` and `DERIVER_DAILY_COST_CAP_MICROS`
//! ([`from_env`]). The loop hands each item the provider's model of its
//! label, and once the day's answers, by the `costMicros` their usage
//! reports, have cost the cap, it calls no answer until the next UTC day.
//!
//! ```ignore
//! let call = move |table: String, operation: &'static str, params: Value| {
//!     let pool = pool.clone();
//!     async move { derived(&pool, &table, operation, &params).await }
//! };
//! deriver::run_deriver(vec!["Ticket".into()], call, move |_, item| answer(item),
//!     DeriverOptions::default(), shutdown).await?;
//! ```

use std::collections::{HashMap, HashSet};
use std::future::Future;
use std::pin::pin;
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use serde::Deserialize;
use serde_json::{json, Map, Value};
use tokio::sync::Semaphore;
use tokio::task::JoinSet;
use tokio::time::Instant;

use crate::orm;
use crate::stackconfig::StackConfigError;

/// The variables [`from_env`] reads, which a deriver platform sets (#651).
pub const MODELS_VARIABLE: &str = "DERIVER_MODELS";
pub const DAILY_COST_CAP_VARIABLE: &str = "DERIVER_DAILY_COST_CAP_MICROS";

/// The seconds of a day, by which the cost cap counts.
const DAY_SECONDS: u64 = 86_400;

/// The longest message a failure records, the longest class, and the
/// longest model id a usage names, as `settleDerivations` takes them.
const MAX_FAILURE: usize = 2000;
const MAX_FAILURE_CLASS: usize = 64;
const MAX_MODEL_ID: usize = 200;

/// The most stale fields a pull may ask for, and a settle take.
pub const MAX_BATCH_SIZE: usize = 100;

/// One stale derived field, as `staleDerivations` lists it.
#[derive(Clone, Debug, Deserialize, PartialEq)]
#[serde(rename_all = "camelCase")]
pub struct DerivationItem {
    /// The row's key.
    pub id: String,
    pub field: String,
    /// The hash a settle presents.
    pub source_hash: String,
    /// Which attempt this is, from 1.
    pub attempt: i64,
    pub instruction: String,
    /// The config's model label, which the project maps to a provider's
    /// model.
    pub model: String,
    /// The provider's model the environment maps `model` to
    /// ([`DeriverOptions::models`], #651), which [`run_deriver`] sets; none
    /// when it maps none.
    #[serde(skip)]
    pub provider_model: Option<String>,
    /// The inputs that hold a value, by field name.
    #[serde(default)]
    pub inputs: Map<String, Value>,
    /// The derived field's JSON Schema: what the value must be.
    #[serde(default)]
    pub output: Value,
}

/// What the project's answer gives for an item.
#[derive(Clone, Debug, PartialEq)]
pub enum DerivationAnswer {
    /// A value, with how sure the model is (0 to 1) and what the call
    /// cost, which the settle's event keeps.
    Value {
        value: Value,
        confidence: Option<f64>,
        usage: Option<Value>,
    },
    /// Why there is no value; Derived counts it as an attempt.
    Failure {
        class: Option<String>,
        message: String,
    },
}

impl DerivationAnswer {
    /// A value with no confidence or usage.
    pub fn value(value: impl Into<Value>) -> Self {
        DerivationAnswer::Value {
            value: value.into(),
            confidence: None,
            usage: None,
        }
    }

    /// A failure of a class.
    pub fn failure(class: impl Into<String>, message: impl Into<String>) -> Self {
        DerivationAnswer::Failure {
            class: Some(class.into()),
            message: message.into(),
        }
    }

    /// The settle's item for the answer to `of`, held to what
    /// `settleDerivations` takes: a failure keeps its message and class,
    /// cut to their lengths; a value keeps a confidence from 0 to 1 and
    /// what of its usage is well formed; and a confidence outside 0 to 1 is
    /// the item's failure.
    fn settlement(&self, of: &DerivationItem) -> Value {
        let mut out = Map::new();
        out.insert("id".into(), Value::from(of.id.as_str()));
        out.insert("field".into(), Value::from(of.field.as_str()));
        out.insert("sourceHash".into(), Value::from(of.source_hash.as_str()));
        let failure = |out: &mut Map<String, Value>, class: Option<&str>, message: &str| {
            let mut failure = Map::new();
            if let Some(class) = class {
                failure.insert("class".into(), Value::from(cut(class, MAX_FAILURE_CLASS)));
            }
            failure.insert("message".into(), Value::from(cut(message, MAX_FAILURE)));
            out.insert("failure".into(), Value::Object(failure));
        };
        match self {
            DerivationAnswer::Value {
                value,
                confidence,
                usage,
            } => {
                if let Some(confidence) = confidence {
                    if !(0.0..=1.0).contains(confidence) {
                        let message = format!(
                            "the answer's confidence, {confidence}, is no number from 0 to 1"
                        );
                        failure(&mut out, Some("invalid_answer"), &message);
                        return Value::Object(out);
                    }
                    out.insert("confidence".into(), json!(confidence));
                }
                out.insert("value".into(), value.clone());
                if let Some(usage) = usage.as_ref().and_then(kept_usage) {
                    out.insert("usage".into(), usage);
                }
            }
            DerivationAnswer::Failure { class, message } => {
                failure(&mut out, class.as_deref(), message);
            }
        }
        Value::Object(out)
    }
}

/// What of a usage is kept for reports: each count a whole number of zero
/// or more, and the model id, cut to its length; none when nothing is.
fn kept_usage(usage: &Value) -> Option<Value> {
    let usage = usage.as_object()?;
    let mut kept = Map::new();
    for member in ["inputTokens", "outputTokens", "costMicros"] {
        if let Some(count) = usage.get(member).and_then(Value::as_f64) {
            if count.is_finite() && count >= 0.0 {
                // A count is a whole number of tokens or micros: rounding
                // to an integer is the point.
                #[allow(clippy::cast_possible_truncation, clippy::cast_sign_loss)]
                let count = count.round() as u64;
                kept.insert(member.into(), Value::from(count));
            }
        }
    }
    if let Some(model) = usage.get("modelId").and_then(Value::as_str) {
        kept.insert("modelId".into(), Value::from(cut(model, MAX_MODEL_ID)));
    }
    (!kept.is_empty()).then_some(Value::Object(kept))
}

/// `text` at most `n` characters long.
fn cut(text: &str, n: usize) -> String {
    text.chars().take(n).collect()
}

/// How [`run_deriver`] runs. A zero in any of them is its default.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct DeriverOptions {
    /// How many items a pull asks for: at most 100, 50 by default.
    pub batch_size: usize,
    /// How many answers run at a time: 4 by default.
    pub concurrency: usize,
    /// How long a pass that settled and failed nothing waits before it
    /// pulls again: five seconds by default.
    pub idle: Duration,
    /// The first wait of a table whose pull or settle failed, which
    /// doubles to `retry_max`: a second, and thirty, by default.
    pub retry_min: Duration,
    pub retry_max: Duration,
    /// Each model label's provider's model in the environment (#651), which
    /// the answer gets as the item's `provider_model`. Empty, it gets the
    /// label alone. An item whose label a non-empty map lacks fails as
    /// `unmapped_model`, which counts an attempt, with no answer: the build
    /// refuses such an environment, so only a variable set by hand meets
    /// it.
    pub models: HashMap<String, String>,
    /// The most the answers may cost in a UTC day, the sum of the
    /// `costMicros` their usage reports, an answer that reports none
    /// costing nothing (#651). Once the day's sum reaches it, the loop
    /// calls no answer until the next UTC day: the items it does not answer
    /// stay stale, settled with nothing and counting no attempt, and it
    /// logs, as an error, once a day, that it stopped. The answers running
    /// when the sum reaches it finish, and their costs count. Zero is no
    /// cap. The sum is the process's: one that restarts counts the day from
    /// zero.
    pub daily_cost_cap_micros: u64,
}

/// Reads the deriver's models and its daily cost cap from the variables its
/// platform sets (#651): `DERIVER_MODELS`, a JSON object of each model label
/// to its provider's model, and `DERIVER_DAILY_COST_CAP_MICROS`, a whole
/// number of one or more. An unset variable is no models and no cap.
///
/// # Errors
///
/// A value of no shape, naming its variable.
pub fn from_env() -> Result<(HashMap<String, String>, u64), StackConfigError> {
    let read = |name: &str| match std::env::var(name) {
        Ok(value) if !value.is_empty() => Ok(Some(value)),
        Ok(_) | Err(std::env::VarError::NotPresent) => Ok(None),
        Err(std::env::VarError::NotUnicode(_)) => {
            Err(StackConfigError::one(format!("{name} is not UTF-8")))
        }
    };
    limits(read(MODELS_VARIABLE)?, read(DAILY_COST_CAP_VARIABLE)?)
}

/// The models and the cap of the variables' values, `None` when unset.
fn limits(
    models: Option<String>,
    cap: Option<String>,
) -> Result<(HashMap<String, String>, u64), StackConfigError> {
    let models = match models {
        None => HashMap::new(),
        Some(raw) => serde_json::from_str(&raw).map_err(|err| {
            StackConfigError::one(format!(
                "{MODELS_VARIABLE} is no JSON object of model labels to provider's models: {err}"
            ))
        })?,
    };
    let cap = match cap {
        None => 0,
        Some(raw) => match raw.parse::<u64>() {
            Ok(micros) if micros >= 1 => micros,
            _ => {
                return Err(StackConfigError::one(format!(
                "{DAILY_COST_CAP_VARIABLE} is {raw:?}; it is a whole number of micros, one or more"
            )))
            }
        },
    };
    Ok((models, cap))
}

/// What the answers cost in the current UTC day, against a cap (#651).
#[derive(Debug, Default)]
struct Budget {
    cap_micros: u64,
    day: u64,
    spent: u64,
}

impl Budget {
    /// Starts a new day's sum when `now`, in seconds since the Unix epoch,
    /// is past the day the budget counts.
    fn roll(&mut self, now: u64) {
        let day = now / DAY_SECONDS;
        if day != self.day {
            self.day = day;
            self.spent = 0;
        }
    }

    /// The day's sum at `now` when it has reached the cap: never with no
    /// cap.
    fn exhausted_at(&mut self, now: u64) -> Option<u64> {
        if self.cap_micros == 0 {
            return None;
        }
        self.roll(now);
        (self.spent >= self.cap_micros).then_some(self.spent)
    }

    /// Adds what `answer` cost, by its usage's `costMicros`, to the day's
    /// sum at `now`.
    fn charge_at(&mut self, now: u64, answer: &DerivationAnswer) {
        if self.cap_micros == 0 {
            return;
        }
        let DerivationAnswer::Value {
            usage: Some(usage), ..
        } = answer
        else {
            return;
        };
        let Some(cost) = usage.get("costMicros").and_then(Value::as_f64) else {
            return;
        };
        if cost.is_finite() && cost > 0.0 {
            self.roll(now);
            // A cost is a whole number of micros: rounding is the point.
            #[allow(clippy::cast_possible_truncation, clippy::cast_sign_loss)]
            let cost = cost.round() as u64;
            self.spent = self.spent.saturating_add(cost);
        }
    }
}

/// The budget the loop and its answers share.
type SharedBudget = Arc<Mutex<Budget>>;

/// Seconds since the Unix epoch, on the wall clock the cap's day is read
/// on.
fn unix_now() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |since| since.as_secs())
}

/// The day's sum when the answers have cost the cap.
fn exhausted(budget: &SharedBudget) -> Option<u64> {
    budget
        .lock()
        .map_or(None, |mut budget| budget.exhausted_at(unix_now()))
}

/// The answer of an item whose label a non-empty `models` lacks, which no
/// answer is called for.
fn unmapped(table: &str, item: &DerivationItem) -> DerivationAnswer {
    DerivationAnswer::failure(
        "unmapped_model",
        format!(
            "model label {} of {table}.{} has no provider's model in {MODELS_VARIABLE}, which maps the environment's labels; map it in the deriver's models setting and deploy again",
            item.model, item.field
        ),
    )
}

impl Default for DeriverOptions {
    fn default() -> Self {
        DeriverOptions {
            batch_size: 50,
            concurrency: 4,
            idle: Duration::from_secs(5),
            retry_min: Duration::from_secs(1),
            retry_max: Duration::from_secs(30),
            models: HashMap::new(),
            daily_cost_cap_micros: 0,
        }
    }
}

impl DeriverOptions {
    /// The options with each zero its default.
    fn normalized(self) -> Self {
        let defaults = DeriverOptions::default();
        let or = |value: Duration, default: Duration| {
            if value.is_zero() {
                default
            } else {
                value
            }
        };
        let retry_min = or(self.retry_min, defaults.retry_min);
        DeriverOptions {
            batch_size: match self.batch_size {
                0 => defaults.batch_size,
                size => size.min(MAX_BATCH_SIZE),
            },
            concurrency: match self.concurrency {
                0 => defaults.concurrency,
                count => count,
            },
            idle: or(self.idle, defaults.idle),
            retry_min,
            retry_max: or(self.retry_max, defaults.retry_max).max(retry_min),
            models: self.models,
            daily_cost_cap_micros: self.daily_cost_cap_micros,
        }
    }
}

/// A failure of a pull or a settle that time does not cure, which ended
/// [`run_deriver`], with the table it failed on.
#[derive(Debug)]
pub struct DeriverFailure {
    pub table: String,
    pub error: orm::Error,
}

impl std::fmt::Display for DeriverFailure {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "deriver: table {}: {}", self.table, self.error)
    }
}

impl std::error::Error for DeriverFailure {}

/// Whether a failure of a pull or a settle is one time cures: the
/// database's, a refusal of the core's as busy, a write fenced on a
/// version that moved, or a row the database refused while another write
/// holds what it needs. Any other refusal of the core's, and a result or
/// a parameter of no shape, is not.
fn retryable(error: &orm::Error) -> bool {
    match error {
        orm::Error::Refused(refusal) => refusal.code == "busy",
        orm::Error::Busy(_)
        | orm::Error::Database(_)
        | orm::Error::VersionConflict(_)
        | orm::Error::Constraint(_) => true,
        _ => false,
    }
}

/// Runs a deriver over `tables` until `shutdown` resolves. `call` runs one
/// of a table's Derived operations, `staleDerivations` or
/// `settleDerivations`, with its parameters, as the deriver, and `answer`
/// is the project's model call for one item of a table.
///
/// # Errors
///
/// A [`DeriverFailure`] for a failure of a pull or a settle that time does
/// not cure.
pub async fn run_deriver<C, CF, A, AF>(
    tables: Vec<String>,
    call: C,
    answer: A,
    options: DeriverOptions,
    shutdown: impl Future<Output = ()>,
) -> Result<(), DeriverFailure>
where
    C: Fn(String, &'static str, Value) -> CF + Send + Sync + 'static,
    CF: Future<Output = Result<Value, orm::Error>> + Send + 'static,
    A: Fn(String, DerivationItem) -> AF + Send + Sync + 'static,
    AF: Future<Output = DerivationAnswer> + Send + 'static,
{
    let options = options.normalized();
    let answer = Arc::new(answer);
    let budget: SharedBudget = Arc::new(Mutex::new(Budget {
        cap_micros: options.daily_cost_cap_micros,
        ..Budget::default()
    }));
    let models = Arc::new(options.models.clone());
    let shared = Shared {
        budget: &budget,
        models: &models,
    };
    // The UTC day the loop last logged reaching its cap on.
    let mut capped_day = None;
    let mut shutdown = pin!(shutdown);
    // Each table that failed, with its wait and when it is tried again.
    let mut waiting: HashMap<String, (Duration, Instant)> = HashMap::new();
    // Each skipped item per table, keyed by (id, field), backed off while its
    // source_hash is unchanged.
    let mut backed_off: HashMap<String, HashMap<(String, String), ItemBackoff>> = HashMap::new();
    loop {
        if let Some(spent) = exhausted(&budget) {
            // The day's answers cost the cap: call none until the next day,
            // looking again each idle wait, so a clock that moves on resumes.
            log_cap(spent, options.daily_cost_cap_micros, &mut capped_day);
            tokio::select! {
                () = tokio::time::sleep(options.idle) => {}
                () = &mut shutdown => return Ok(()),
            }
            continue;
        }
        let mut progressed = false;
        for table in &tables {
            let held = waiting.get(table).copied();
            if held.is_some_and(|(_, at)| at > Instant::now()) {
                continue;
            }
            let table_backoff = backed_off.entry(table.clone()).or_default();
            let pass = derive(table, &call, &answer, &options, &shared, table_backoff);
            let (did, failed) = tokio::select! {
                derived = pass => derived,
                () = &mut shutdown => return Ok(()),
            };
            progressed |= did;
            let Some(error) = failed else {
                waiting.remove(table);
                continue;
            };
            if !retryable(&error) {
                return Err(DeriverFailure {
                    table: table.clone(),
                    error,
                });
            }
            let backoff = held.map_or(options.retry_min, |(backoff, _)| {
                (backoff * 2).min(options.retry_max)
            });
            waiting.insert(table.clone(), (backoff, Instant::now() + backoff));
            let wait_ms = u64::try_from(backoff.as_millis()).unwrap_or(u64::MAX);
            tracing::warn!(table = %table, error = %error, wait_ms, "deriver waits");
        }
        if progressed {
            // Stop between passes when asked, without waiting.
            tokio::select! {
                biased;
                () = &mut shutdown => return Ok(()),
                () = std::future::ready(()) => {}
            }
            continue;
        }
        // Until the idle wait is over, or a table that failed is due again.
        let now = Instant::now();
        let wait = waiting
            .values()
            .map(|(_, at)| at.saturating_duration_since(now))
            .fold(options.idle, Duration::min);
        tokio::select! {
            () = tokio::time::sleep(wait) => {}
            () = &mut shutdown => return Ok(()),
        }
    }
}

/// Logs, as an error, that the answers reached the cost cap, once a UTC
/// day: `capped_day` is the day it last logged on.
fn log_cap(spent: u64, cap: u64, capped_day: &mut Option<u64>) {
    let day = unix_now() / DAY_SECONDS;
    if *capped_day != Some(day) {
        *capped_day = Some(day);
        tracing::error!(
            spent_micros = spent,
            daily_cost_cap_micros = cap,
            resumes_at_unix = (day + 1) * DAY_SECONDS,
            "deriver reached its daily cost cap and calls no method until the next UTC day; its stale fields wait"
        );
    }
}

/// What a table's pass shares with the loop: the cost cap's budget and the
/// models.
struct Shared<'a> {
    budget: &'a SharedBudget,
    models: &'a Arc<HashMap<String, String>>,
}

/// The skip backoff state of one `(id, field)` in a table.
struct ItemBackoff {
    source_hash: String,
    backoff: Duration,
    retry_at: Instant,
}

/// Filters a page's items to those not currently backed off, recording every
/// item seen on the page and clearing entries whose `source_hash` moved.
fn due_items(
    items: Vec<DerivationItem>,
    seen: &mut HashSet<(String, String)>,
    backed_off: &mut HashMap<(String, String), ItemBackoff>,
    now: Instant,
) -> Vec<DerivationItem> {
    let mut due = Vec::with_capacity(items.len());
    for item in items {
        let key = (item.id.clone(), item.field.clone());
        seen.insert(key.clone());
        if let Some(held) = backed_off.get(&key) {
            if held.source_hash != item.source_hash {
                backed_off.remove(&key);
            } else if now < held.retry_at {
                continue;
            }
        }
        due.push(item);
    }
    due
}

/// Updates skip backoff entries from a `settleDerivations` result: skipped
/// items double their wait up to `retry_max` while `source_hash` is unchanged;
/// settled or failed items clear their entries.
fn record_skip_backoff(
    due: &[DerivationItem],
    result: &Value,
    options: &DeriverOptions,
    backed_off: &mut HashMap<(String, String), ItemBackoff>,
    now: Instant,
) {
    let mut skipped_keys: HashSet<(&str, &str)> = HashSet::new();
    if let Some(entries) = result["skipped"].as_array() {
        for entry in entries {
            if let (Some(id), Some(field)) = (entry["id"].as_str(), entry["field"].as_str()) {
                skipped_keys.insert((id, field));
            }
        }
    }
    for item in due {
        let key = (item.id.clone(), item.field.clone());
        if skipped_keys.contains(&(item.id.as_str(), item.field.as_str())) {
            let backoff = match backed_off.get(&key) {
                Some(prev) if prev.source_hash == item.source_hash => {
                    (prev.backoff * 2).min(options.retry_max)
                }
                _ => options.retry_min,
            };
            backed_off.insert(
                key,
                ItemBackoff {
                    source_hash: item.source_hash.clone(),
                    backoff,
                    retry_at: now + backoff,
                },
            );
        } else {
            backed_off.remove(&key);
        }
    }
}

/// Pages one table's stale fields, answers and settles each page, and says
/// whether a settle wrote a value or counted an attempt, with the failure
/// that stopped it: a pass that only met items the core skips made no
/// progress. Items backed off after a prior skip with an unchanged
/// `source_hash` are held back until their wait passes.
async fn derive<C, CF, A, AF>(
    table: &str,
    call: &C,
    answer: &Arc<A>,
    options: &DeriverOptions,
    shared: &Shared<'_>,
    backed_off: &mut HashMap<(String, String), ItemBackoff>,
) -> (bool, Option<orm::Error>)
where
    C: Fn(String, &'static str, Value) -> CF + Send + Sync + 'static,
    CF: Future<Output = Result<Value, orm::Error>> + Send + 'static,
    A: Fn(String, DerivationItem) -> AF + Send + Sync + 'static,
    AF: Future<Output = DerivationAnswer> + Send + 'static,
{
    let mut cursor: Option<String> = None;
    let mut progressed = false;
    let mut seen: HashSet<(String, String)> = HashSet::new();
    loop {
        let mut params = json!({ "limit": options.batch_size });
        if let Some(cursor) = &cursor {
            params["cursor"] = Value::from(cursor.as_str());
        }
        let page = match call(table.to_owned(), "staleDerivations", params).await {
            Ok(page) => page,
            Err(error) => return (progressed, Some(error)),
        };
        let items: Vec<DerivationItem> = match serde_json::from_value(page["items"].clone()) {
            Ok(items) => items,
            Err(error) => {
                let error =
                    orm::Error::Definition(format!("the stale derivations of {table}: {error}"));
                return (progressed, Some(error));
            }
        };
        cursor = page["next"].as_str().map(str::to_owned);
        let due = due_items(items, &mut seen, backed_off, Instant::now());
        if !due.is_empty() {
            let answers = answer_all(table, &due, answer, options.concurrency, shared).await;
            // An item the cost cap kept from its answer settles nothing: it
            // stays stale, and counts no attempt.
            let (due, answers): (Vec<DerivationItem>, Vec<DerivationAnswer>) = due
                .into_iter()
                .zip(answers)
                .filter_map(|(item, answer)| answer.map(|answer| (item, answer)))
                .unzip();
            if due.is_empty() {
                return (progressed, None);
            }
            let settlements: Vec<Value> = due
                .iter()
                .zip(&answers)
                .map(|(item, answer)| answer.settlement(item))
                .collect();
            let params = json!({ "items": settlements });
            let result = match call(table.to_owned(), "settleDerivations", params).await {
                Ok(result) => result,
                Err(error) => return (progressed, Some(error)),
            };
            record_skip_backoff(&due, &result, options, backed_off, Instant::now());
            let settled = result["settled"].as_i64().unwrap_or(0);
            let failed = result["failed"].as_i64().unwrap_or(0);
            let skipped = result["skipped"].as_array().map_or(0, Vec::len);
            progressed = progressed || settled > 0 || failed > 0;
            if settled > 0 || failed > 0 || skipped > 0 {
                tracing::info!(table, settled, failed, skipped, "derivations settled");
            }
        }
        if exhausted(shared.budget).is_some() {
            return (progressed, None);
        }
        if cursor.is_none() {
            backed_off.retain(|key, _| seen.contains(key));
            return (progressed, None);
        }
    }
}

/// Answers items, `concurrency` at a time, in their order; a panic is the
/// item's failure. Once the day's answers have cost the cap it starts no
/// answer more, and the items it did not start hold none; each answer's
/// cost is charged as it returns. With models, an item gets the provider's
/// model of its label, and one whose label they lack fails with no answer.
async fn answer_all<A, AF>(
    table: &str,
    items: &[DerivationItem],
    answer: &Arc<A>,
    concurrency: usize,
    shared: &Shared<'_>,
) -> Vec<Option<DerivationAnswer>>
where
    A: Fn(String, DerivationItem) -> AF + Send + Sync + 'static,
    AF: Future<Output = DerivationAnswer> + Send + 'static,
{
    let slots = Arc::new(Semaphore::new(concurrency));
    let mut running = JoinSet::new();
    for (index, mut item) in items.iter().cloned().enumerate() {
        let (slots, answer, table) = (Arc::clone(&slots), Arc::clone(answer), table.to_owned());
        let (budget, models) = (Arc::clone(shared.budget), Arc::clone(shared.models));
        running.spawn(async move {
            let _slot = slots.acquire_owned().await;
            if exhausted(&budget).is_some() {
                return (index, None);
            }
            if !models.is_empty() {
                let Some(model) = models.get(&item.model) else {
                    return (index, Some(unmapped(&table, &item)));
                };
                item.provider_model = Some(model.clone());
            }
            let answered = answer(table, item).await;
            if let Ok(mut budget) = budget.lock() {
                budget.charge_at(unix_now(), &answered);
            }
            (index, Some(answered))
        });
    }
    let mut out: Vec<Option<Option<DerivationAnswer>>> = vec![None; items.len()];
    while let Some(joined) = running.join_next().await {
        if let Ok((index, answer)) = joined {
            out[index] = Some(answer);
        }
    }
    out.into_iter()
        .map(|answer| {
            answer.unwrap_or_else(|| {
                Some(DerivationAnswer::failure("panicked", "the answer panicked"))
            })
        })
        .collect()
}

#[cfg(test)]
mod tests;
