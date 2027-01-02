//! The core through its public API, with toy behaviors (D103): the read
//! exchange, vetoes and the order guards run in, a call between two
//! behaviors, two uses of one behavior on two fields and the own writes
//! their fields refuse, the config change that reads whether rows exist,
//! the define check, each command's change set, locks and the answers made
//! before them, deadlines, a call on another type's row and a create of
//! one, the keys a behavior makes, a use's sub-table rows as the run reads
//! them, an operation that writes nothing, an operation its use settles
//! before any guard, the fields a read of a row
//! computes, the defects the core holds a behavior to, and the change
//! command a write from the outbox runs: the uses that hear it, the
//! listeners a relation reaches, a row found gone and the linked read; a
//! command's preconditions and the guard that reads its use's entry, the
//! read of the rows whose owned field holds a value, the fields a read
//! computes at a time, another row's sub-table rows as the run has them,
//! and a call a behavior makes as the caller's own request, from a handler
//! and from a deadline's (D104); the events a behavior emits, each a
//! kind its declaration lists (D104); and an operation of the table as a
//! whole, a command without a row: its guards, the rows it reads across the
//! table and the calls it makes on them, the defects of a write of its own
//! state, and the contracts it asks of the uses that implement them (D104).

use std::collections::BTreeMap;

use serde_json::{json, Map, Value};

use superschematic_rules::{
    Action, Answer, Answers, Behavior, Caller, Change, Code, Command, Condition, ConfigCx,
    ConfigError, ConfigIssueKind, ConfigTarget, ContractQuery, Cx, DeadlineChange, Declaration,
    FieldSpec, GuardRequest, Heard, Hook, KeyedRow, LinkedRows, Listen, LockKey, NamespaceCx,
    OutboxEvent, Outcome, PermissionMatcher, ReadRequest, Refusal, Row, RowChange, RowImage,
    RowRef, RowWrite, SchemaIssue, SharedRow, SharedRowChange, SignalAccess, Source, StaleUse,
    Step, Stop, SubRow, SubRowChange, TableDecl, TableRef, TypeSpec, UseSpec, ValidationIssue,
    ValidationRequest, Veto, View, WriteKind, LINKED_PAGE,
};

const NOW: i64 = 1_000_000;

// ---- the toy behaviors ----

// Counter: a count that starts at the config's start (or the create's)
// and moves only through add, which may need a permission and never passes
// max.
struct Counter;

struct CounterConfig {
    start: i64,
    max: i64,
    permission: Option<String>,
}

fn count_of(view: &View<'_, CounterConfig>) -> i64 {
    view.get("count").and_then(|v| v.as_i64()).unwrap_or(0)
}

impl Behavior for Counter {
    type Config = CounterConfig;

    fn declaration(&self) -> Declaration {
        Declaration::new("Counter")
            .value("count")
            .field("changedAt")
            .table("history")
            .operation("add", true)
            .operation("peek", false)
            .operation("sneak", false)
            .event("added")
            .veto("over_max")
            .create_params()
    }

    fn parse_config(
        &self,
        raw: &Value,
        _target: &ConfigTarget<'_>,
    ) -> Result<CounterConfig, ConfigError> {
        // Its schema requires max, an integer.
        let max = match raw.get("max") {
            None => {
                return Err(ConfigError::Schema(vec![SchemaIssue::new(
                    "",
                    "must have required property 'max'",
                )]))
            }
            Some(max) => max.as_i64().ok_or_else(|| {
                ConfigError::Schema(vec![SchemaIssue::new("/max", "must be integer")])
            })?,
        };
        let start = raw.get("start").and_then(Value::as_i64).unwrap_or(0);
        if start > max {
            return Err(format!("start {start} is over max {max}").into());
        }
        Ok(CounterConfig {
            start,
            max,
            permission: raw
                .get("permission")
                .and_then(Value::as_str)
                .map(str::to_owned),
        })
    }

    fn config_change(
        &self,
        cx: &ConfigCx<'_>,
        before: Option<&CounterConfig>,
        after: Option<&CounterConfig>,
    ) -> Hook<Option<String>> {
        match (before, after) {
            (Some(before), Some(after)) => {
                if after.max >= before.max || !cx.has_rows()? {
                    return Ok(None);
                }
                Ok(Some(format!(
                    "a row may count up to {}, over the new max {}",
                    before.max, after.max
                )))
            }
            (None, _) => Ok(Some("the rows that exist have no count".to_owned())),
            (_, None) => Ok(None),
        }
    }

    // A count was held to the old max: under another, or under a first
    // one, each row's count is to be judged again.
    fn config_stale(&self, before: Option<&CounterConfig>, after: &CounterConfig) -> Vec<String> {
        match before {
            Some(before) if before.max == after.max => Vec::new(),
            _ => vec!["count".to_owned()],
        }
    }

    fn check_create_params(&self, _config: &CounterConfig, params: &Value) -> Vec<SchemaIssue> {
        match params.get("start") {
            Some(start) if !start.is_i64() => {
                vec![SchemaIssue::new("/start", "must be an integer")]
            }
            _ => Vec::new(),
        }
    }

    fn check_params(
        &self,
        _config: &CounterConfig,
        operation: &str,
        params: &Value,
    ) -> Vec<SchemaIssue> {
        if operation != "add" {
            return Vec::new();
        }
        match params.get("by").and_then(Value::as_i64) {
            Some(by) if by > 0 => Vec::new(),
            _ => vec![SchemaIssue::new("/by", "must be a positive integer")],
        }
    }

    fn initialize(&self, cx: &Cx<'_, CounterConfig>, params: &Value) -> Hook<()> {
        let start = params
            .get("start")
            .and_then(Value::as_i64)
            .unwrap_or(cx.config().start);
        cx.set("count", start)?;
        cx.set("changedAt", cx.now())
    }

    fn guard(
        &self,
        view: &View<'_, CounterConfig>,
        request: &GuardRequest<'_>,
    ) -> Hook<Option<Veto>> {
        let Some(params) = request.operation_of(view.use_id(), "add") else {
            return Ok(None);
        };
        if let Some(permission) = &view.config().permission {
            if !view.can(permission)? {
                return Err(view.forbidden(format!(
                    "{} may not add to {} {}: it needs permission {permission}",
                    view.caller().subject,
                    view.type_name(),
                    view.key().unwrap_or_default()
                )));
            }
        }
        let by = params.get("by").and_then(Value::as_i64).unwrap_or(0);
        let count = count_of(view);
        if count + by > view.config().max {
            let mut details = Map::new();
            details.insert("count".into(), Value::from(count));
            details.insert("by".into(), Value::from(by));
            return Ok(Some(
                Veto::new(format!("{count} and {by} pass max {}", view.config().max))
                    .with_code("over_max")
                    .with_details(details),
            ));
        }
        Ok(None)
    }

    fn operation(&self, cx: &Cx<'_, CounterConfig>, name: &str, params: &Value) -> Hook<Value> {
        match name {
            "add" => {
                let by = params.get("by").and_then(Value::as_i64).unwrap_or(0);
                let count = count_of(cx) + by;
                cx.set("count", count)?;
                cx.set("changedAt", cx.now())?;
                let mut values = Map::new();
                values.insert("by".into(), Value::from(by));
                cx.insert_row("history", &format!("{}", cx.now()), values)?;
                cx.emit("added", json!({ "by": by, "count": count }))?;
                Ok(json!({ "count": count }))
            }
            "peek" => Ok(json!({ "count": count_of(cx) })),
            // A read-only operation that tries to write.
            "sneak" => {
                cx.set("count", 99)?;
                Ok(Value::Null)
            }
            _ => Err(cx.defect(format!("no operation {name}"))),
        }
    }
}

// Relay: an operation that moves a Counter use's count only through that
// use's add, and one that goes on past add's refusal.
struct Relay;

impl Behavior for Relay {
    type Config = String;

    fn declaration(&self) -> Declaration {
        Declaration::new("Relay")
            .operation("bump", true)
            .operation("tryBump", true)
            .operation("peekBump", false)
            .event("tried")
    }

    // The config names the Counter use it relays to, which must be one of
    // the type's uses.
    fn parse_config(&self, raw: &Value, target: &ConfigTarget<'_>) -> Result<String, ConfigError> {
        let name = raw
            .get("target")
            .and_then(Value::as_str)
            .ok_or("target names a use")?;
        if !target.uses().iter().any(|entry| entry.id() == name) {
            return Err(format!("target {name} is not a use of {}", target.type_name()).into());
        }
        Ok(name.to_owned())
    }

    fn operation(&self, cx: &Cx<'_, String>, name: &str, params: &Value) -> Hook<Value> {
        let by = params.get("by").cloned().unwrap_or(Value::from(1));
        match name {
            "bump" => cx.call(cx.config(), "add", &json!({ "by": by })),
            "tryBump" => {
                cx.emit("tried", json!({}))?;
                match cx.call(cx.config(), "add", &json!({ "by": by })) {
                    Err(Stop::Refuse(refusal)) => Ok(json!({ "refused": refusal.code.as_str() })),
                    other => other,
                }
            }
            "peekBump" => cx.call(cx.config(), "add", &json!({ "by": by })),
            _ => Err(cx.defect(format!("no operation {name}"))),
        }
    }
}

// Freeze: vetoes every write while the row's own field frozen is true, and
// holds title to a non-empty string.
struct Freeze;

impl Behavior for Freeze {
    type Config = ();

    fn declaration(&self) -> Declaration {
        // It emits what changed, by the change's kind.
        [
            "create",
            "update",
            "delete",
            "operation",
            "deadline",
            "heard",
        ]
        .into_iter()
        .fold(Declaration::new("Freeze"), Declaration::event)
        .veto("frozen")
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn guard(&self, view: &View<'_, ()>, request: &GuardRequest<'_>) -> Hook<Option<Veto>> {
        if matches!(request, GuardRequest::Create { .. }) {
            return Ok(None);
        }
        if view.own_field("frozen") == Some(Value::Bool(true)) {
            return Ok(Some(Veto::new("it is frozen").with_code("frozen")));
        }
        Ok(None)
    }

    // Emits what changed, with the title as the row has it after.
    fn after_change(&self, cx: &Cx<'_, ()>, change: &Change<'_>) -> Hook<()> {
        cx.emit(
            change.kind(),
            json!({ "title": cx.own_field("title"), "version": cx.version() }),
        )
    }

    fn validate(
        &self,
        _view: &View<'_, ()>,
        request: &ValidationRequest<'_>,
    ) -> Hook<Vec<ValidationIssue>> {
        let own = match request {
            ValidationRequest::Create { own } => own,
            ValidationRequest::Update { after, .. } => after,
            _ => return Ok(Vec::new()),
        };
        Ok(match own.get("title") {
            Some(Value::String(title)) if !title.is_empty() => Vec::new(),
            _ => vec![ValidationIssue::new(
                "title",
                "required",
                "a title is required",
            )],
        })
    }
}

// Mirror: copies another row's count into its own field, by a read.
struct Mirror;

impl Behavior for Mirror {
    type Config = Value;

    fn declaration(&self) -> Declaration {
        Declaration::new("Mirror")
            .field("copied")
            .operation("copy", true)
    }

    fn parse_config(&self, raw: &Value, _target: &ConfigTarget<'_>) -> Result<Value, ConfigError> {
        Ok(raw.clone())
    }

    fn operation(&self, cx: &Cx<'_, Value>, _name: &str, params: &Value) -> Hook<Value> {
        let from = params
            .get("from")
            .and_then(Value::as_str)
            .unwrap_or_default();
        let Some(row) = cx.read_row(cx.type_name(), from)? else {
            return Err(cx.veto(format!("{from} does not exist")));
        };
        let copied = row
            .owned("Counter", "count")
            .cloned()
            .unwrap_or(Value::Null);
        cx.set("copied", copied.clone())?;
        Ok(copied)
    }
}

// Stock: a rule across rows, which takes its lock before it reads, and
// arms and handles a deadline.
struct Stock;

impl Behavior for Stock {
    type Config = Value;

    fn declaration(&self) -> Declaration {
        Declaration::new("Stock")
            .field("held")
            .arms_deadlines()
            .operation("reserve", true)
            .operation("release", true)
            .event("expired")
            .veto("sold_out")
    }

    fn parse_config(&self, raw: &Value, _target: &ConfigTarget<'_>) -> Result<Value, ConfigError> {
        Ok(raw.clone())
    }

    fn operation(&self, cx: &Cx<'_, Value>, name: &str, _params: &Value) -> Hook<Value> {
        match name {
            "reserve" => {
                cx.lock("Stock/shelf")?;
                if !cx.has_rows("Shelf")? {
                    return Err(cx.veto(Veto::new("nothing is stocked").with_code("sold_out")));
                }
                cx.set("held", true)?;
                cx.arm("expire", cx.now() + 60_000, json!({ "held": true }))?;
                Ok(Value::Bool(true))
            }
            _ => {
                cx.set("held", false)?;
                cx.clear("expire")?;
                Ok(Value::Bool(false))
            }
        }
    }

    fn deadline(&self, cx: &Cx<'_, Value>, name: &str, payload: &Value) -> Hook<()> {
        if name == "expire" && payload.get("held") == Some(&Value::Bool(true)) {
            cx.set("held", false)?;
            cx.emit("expired", json!({}))?;
        }
        Ok(())
    }
}

// Loop: an operation that calls itself, to the core's depth.
struct Loop;

impl Behavior for Loop {
    type Config = Value;

    fn declaration(&self) -> Declaration {
        Declaration::new("Loop")
            .operation("spin", true)
            .veto("undeclared_elsewhere")
    }

    fn parse_config(&self, raw: &Value, _target: &ConfigTarget<'_>) -> Result<Value, ConfigError> {
        Ok(raw.clone())
    }

    fn operation(&self, cx: &Cx<'_, Value>, name: &str, params: &Value) -> Hook<Value> {
        if params.get("veto").is_some() {
            return Err(cx.veto(Veto::new("no").with_code("not_listed")));
        }
        cx.call(cx.use_id(), name, params)
    }
}

// Ledger: entries kept in a sub-table keyed by name, each an amount and a
// note. put inserts or updates each entry it names by what the run reads
// of the sub-table, its own writes so far included, and arms a deadline
// per entry; drop deletes one. A create writes an opening entry from what
// its new row has, which is nothing. noop writes nothing, as an idempotent
// operation does, and the rest break that or the table's declaration. Its
// after-change hook emits, so a test sees whether it ran, and a read of a
// row shows the entries' total.
struct Ledger;

impl Behavior for Ledger {
    type Config = Value;

    fn declaration(&self) -> Declaration {
        Declaration::new("Ledger")
            .sub_table(TableDecl::new("entries", "name", ["amount", "note"]))
            .arms_deadlines()
            .operation("put", true)
            .operation("drop", true)
            .operation("rows", false)
            .operation("noop", true)
            .operation("writeThenNoop", true)
            .operation("noopThenWrite", true)
            .operation("callNoop", true)
            .operation("undeclared", true)
            .operation("keyed", true)
            .operation("peer", true)
            .event("changed")
            .event("deleted")
    }

    fn parse_config(&self, raw: &Value, _target: &ConfigTarget<'_>) -> Result<Value, ConfigError> {
        Ok(raw.clone())
    }

    fn operation(&self, cx: &Cx<'_, Value>, name: &str, params: &Value) -> Hook<Value> {
        let rows = |cx: &Cx<'_, Value>| -> Hook<Value> {
            Ok(serde_json::to_value(cx.sub_rows("entries")?).unwrap_or_default())
        };
        match name {
            "put" => {
                let amount = params.get("amount").cloned().unwrap_or(Value::Null);
                for entry in params["names"].as_array().into_iter().flatten() {
                    let entry = entry.as_str().unwrap_or_default();
                    let mut values = Map::new();
                    values.insert("amount".into(), amount.clone());
                    if cx.sub_rows("entries")?.iter().any(|row| row.key == entry) {
                        cx.update_row("entries", entry, values)?;
                    } else {
                        cx.insert_row("entries", entry, values)?;
                    }
                    cx.arm(entry, cx.now() + 1_000, Value::Null)?;
                }
                rows(cx)
            }
            "drop" => {
                let entry = params["name"].as_str().unwrap_or_default();
                cx.delete_row("entries", entry)?;
                cx.clear(entry)?;
                rows(cx)
            }
            "rows" => rows(cx),
            "noop" => {
                cx.unchanged()?;
                Ok(json!({ "changed": false }))
            }
            "writeThenNoop" => {
                cx.delete_row("entries", "a")?;
                cx.unchanged()?;
                Ok(Value::Null)
            }
            "noopThenWrite" => {
                cx.unchanged()?;
                cx.delete_row("entries", "a")?;
                Ok(Value::Null)
            }
            "callNoop" => cx.call(cx.use_id(), "noop", &json!({})),
            // peer puts an entry on another row through its operation and
            // reads that row's entries as the run has them.
            "peer" => {
                let key = params["key"].as_str().unwrap_or_default();
                cx.call_on(
                    "Order",
                    key,
                    "Ledger",
                    "put",
                    &json!({"names": ["z"], "amount": 2}),
                )?;
                let table = params
                    .get("table")
                    .and_then(Value::as_str)
                    .unwrap_or("entries");
                let use_id = params
                    .get("use")
                    .and_then(Value::as_str)
                    .unwrap_or("Ledger");
                Ok(
                    serde_json::to_value(cx.sub_rows_of("Order", key, use_id, table)?)
                        .unwrap_or_default(),
                )
            }
            "undeclared" => cx
                .insert_row("entries", "a", object(json!({"colour": "red"})))
                .map(|()| Value::Null),
            _ => cx
                .update_row("entries", "a", object(json!({"name": "b"})))
                .map(|()| Value::Null),
        }
    }

    fn after_change(&self, cx: &Cx<'_, Value>, change: &Change<'_>) -> Hook<()> {
        match change {
            Change::Create => {
                let held = cx.sub_rows("entries")?.len();
                cx.insert_row("entries", "opening", object(json!({"amount": held})))
            }
            Change::Operation { .. } => cx.emit("changed", Value::Null),
            // A deleted row's entries, as the run has them, are none.
            Change::Delete => {
                let key = cx.key().unwrap_or_default();
                let rows = cx.sub_rows_of(cx.type_name(), key, cx.use_id(), "entries")?;
                cx.emit("deleted", serde_json::to_value(rows).unwrap_or_default())
            }
            _ => Ok(()),
        }
    }

    fn read_fields(
        &self,
        _config: &Value,
        row: &Row,
        tables: &BTreeMap<String, Vec<SubRow>>,
    ) -> Map<String, Value> {
        let total: i64 = tables
            .get("entries")
            .into_iter()
            .flatten()
            .filter_map(|entry| entry.value("amount").and_then(Value::as_i64))
            .sum();
        object(json!({"total": total, "title": row.own.get("title")}))
    }
}

// Bell: arms and clears a deadline, which its declaration does not say it
// does.
struct Bell;

impl Behavior for Bell {
    type Config = Value;

    fn declaration(&self) -> Declaration {
        Declaration::new("Bell")
            .operation("ring", true)
            .operation("hush", true)
    }

    fn parse_config(&self, raw: &Value, _target: &ConfigTarget<'_>) -> Result<Value, ConfigError> {
        Ok(raw.clone())
    }

    fn operation(&self, cx: &Cx<'_, Value>, name: &str, _params: &Value) -> Hook<Value> {
        if name == "ring" {
            cx.arm("ring", cx.now(), Value::Null)?;
        } else {
            cx.clear("ring")?;
        }
        Ok(Value::Null)
    }
}

// Bin: the units an item has on hand, which only take moves and never
// below none. Each take is noted in its sub-table under a key it makes,
// and each writing operation on it emits. Its config may name a type whose
// calls it refuses.
struct Bin;

struct BinConfig {
    refuse_from: Option<String>,
}

fn units_of(view: &View<'_, BinConfig>) -> i64 {
    view.get("units").and_then(|v| v.as_i64()).unwrap_or(0)
}

impl Behavior for Bin {
    type Config = BinConfig;

    fn declaration(&self) -> Declaration {
        Declaration::new("Bin")
            .value("units")
            .table("takes")
            .operation("take", true)
            .operation("count", false)
            .event("changed")
            .veto("short")
            .veto("refused")
            .create_params()
    }

    fn parse_config(
        &self,
        raw: &Value,
        _target: &ConfigTarget<'_>,
    ) -> Result<BinConfig, ConfigError> {
        Ok(BinConfig {
            refuse_from: raw
                .get("refuseFrom")
                .and_then(Value::as_str)
                .map(str::to_owned),
        })
    }

    fn initialize(&self, cx: &Cx<'_, BinConfig>, params: &Value) -> Hook<()> {
        cx.set(
            "units",
            params.get("units").and_then(Value::as_i64).unwrap_or(0),
        )
    }

    fn guard(&self, view: &View<'_, BinConfig>, request: &GuardRequest<'_>) -> Hook<Option<Veto>> {
        let Some(params) = request.operation_of(view.use_id(), "take") else {
            return Ok(None);
        };
        if let (
            GuardRequest::Operation {
                caller: Some(caller),
                caller_type: Some(from),
                ..
            },
            Some(refused),
        ) = (request, &view.config().refuse_from)
        {
            if from == refused {
                return Ok(Some(
                    Veto::new(format!("{from}'s {caller} may not take")).with_code("refused"),
                ));
            }
        }
        let by = params.get("by").and_then(Value::as_i64).unwrap_or(0);
        let units = units_of(view);
        Ok((by > units)
            .then(|| Veto::new(format!("{units} on hand, {by} asked")).with_code("short")))
    }

    fn operation(&self, cx: &Cx<'_, BinConfig>, name: &str, params: &Value) -> Hook<Value> {
        let units = units_of(cx);
        if name == "count" {
            return Ok(json!({ "units": units }));
        }
        let by = params.get("by").and_then(Value::as_i64).unwrap_or(0);
        cx.set("units", units - by)?;
        let mut values = Map::new();
        values.insert("by".into(), Value::from(by));
        cx.insert_row("takes", &cx.new_key("take")?, values)?;
        Ok(json!({ "units": units - by }))
    }

    fn after_change(&self, cx: &Cx<'_, BinConfig>, change: &Change<'_>) -> Hook<()> {
        if let Change::Operation { operation, .. } = change {
            cx.emit(
                "changed",
                json!({ "operation": operation, "units": units_of(cx) }),
            )?;
        }
        Ok(())
    }
}

// Picker: an order's picks from items' bins, through Bin's take on the
// item's row, and the items it stocks, through a create of one.
struct Picker;

fn picked_of(view: &View<'_, Value>) -> i64 {
    view.get("picked").and_then(|v| v.as_i64()).unwrap_or(0)
}

impl Behavior for Picker {
    type Config = Value;

    fn declaration(&self) -> Declaration {
        Declaration::new("Picker")
            .field("picked")
            .table("notes")
            .operation("pick", true)
            .operation("pickTwice", true)
            .operation("tryPick", true)
            .operation("peek", false)
            .operation("peekTake", false)
            .operation("stock", true)
            .operation("stockAndPick", true)
            .operation("note", true)
            .operation("configOf", false)
            .event("tried")
    }

    fn parse_config(&self, raw: &Value, _target: &ConfigTarget<'_>) -> Result<Value, ConfigError> {
        Ok(raw.clone())
    }

    fn operation(&self, cx: &Cx<'_, Value>, name: &str, params: &Value) -> Hook<Value> {
        let text = |key: &str| params.get(key).and_then(Value::as_str).unwrap_or_default();
        let by = params.get("by").cloned().unwrap_or(Value::from(1));
        let item = params.get("type").and_then(Value::as_str).unwrap_or("Item");
        let take = |by: &Value| cx.call_on(item, text("bin"), "Bin", "take", &json!({ "by": by }));
        match name {
            "pick" => {
                let taken = take(&by)?;
                cx.set("picked", picked_of(cx) + by.as_i64().unwrap_or(0))?;
                Ok(taken)
            }
            "pickTwice" => {
                take(&by)?;
                take(&by)
            }
            "tryPick" => {
                cx.emit("tried", json!({}))?;
                match take(&by) {
                    Err(Stop::Refuse(refusal)) => Ok(json!({ "refused": refusal.code.as_str() })),
                    other => other,
                }
            }
            "peek" => cx.call_on(item, text("bin"), "Bin", "count", &json!({})),
            "peekTake" => take(&by),
            "stock" | "stockAndPick" => {
                let own = object(json!({ "title": format!("Bin {}", text("bin")) }));
                let units = params.get("units").cloned().unwrap_or(Value::from(0));
                let create = object(json!({ "Bin": { "units": units } }));
                cx.create_row(item, text("bin"), &own, &create)?;
                if params.get("again").is_some() {
                    cx.create_row(item, text("bin"), &own, &create)?;
                }
                if name == "stockAndPick" {
                    return take(&by);
                }
                Ok(Value::Null)
            }
            "note" => {
                let first = cx.new_key("note")?;
                let second = cx.new_key("note")?;
                cx.insert_row("notes", &first, Map::new())?;
                cx.insert_row("notes", &second, Map::new())?;
                Ok(json!([first, second]))
            }
            "configOf" => Ok(cx.config_of(item, text("use"))?.unwrap_or(Value::Null)),
            _ => Err(cx.defect(format!("no operation {name}"))),
        }
    }
}

// Latch: a state that moves only through set, whose use settles a set to
// the state it holds as no change before any guard is asked, and refuses a
// set whose read is not the state it holds before any guard too (D104). It
// emits an event after every change of its row.
struct Latch;

fn latched(view: &View<'_, ()>) -> Option<String> {
    view.get("state")
        .and_then(|state| state.as_str().map(str::to_owned))
}

impl Behavior for Latch {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Latch")
            .value("state")
            .operation("set", true)
            .event("latched")
            .veto("stale")
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn initialize(&self, cx: &Cx<'_, ()>, _params: &Value) -> Hook<()> {
        cx.set("state", "off")
    }

    fn settle(&self, view: &View<'_, ()>, operation: &str, params: &Value) -> Hook<Option<Value>> {
        if operation != "set" {
            return Ok(None);
        }
        let held = latched(view);
        if let Some(read) = params.get("read").and_then(Value::as_str) {
            if held.as_deref() != Some(read) {
                return Err(view.veto(
                    Veto::new(format!(
                        "it is {}, not {read}",
                        held.as_deref().unwrap_or("unset")
                    ))
                    .with_code("stale"),
                ));
            }
        }
        let to = params.get("to").and_then(Value::as_str);
        if to.is_some() && to == held.as_deref() {
            return Ok(Some(json!({ "state": to, "unchanged": true })));
        }
        Ok(None)
    }

    fn operation(&self, cx: &Cx<'_, ()>, _name: &str, params: &Value) -> Hook<Value> {
        let to = params.get("to").cloned().unwrap_or(Value::Null);
        cx.set("state", to.clone())?;
        Ok(json!({ "state": to }))
    }

    fn after_change(&self, cx: &Cx<'_, ()>, change: &Change<'_>) -> Hook<()> {
        cx.emit("latched", json!({ "change": change.kind() }))
    }
}

// Nudge: sets a Switch row's Latch through call_on and counts its nudges.
struct Nudge;

impl Behavior for Nudge {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Nudge")
            .field("nudges")
            .operation("nudge", true)
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn operation(&self, cx: &Cx<'_, ()>, _name: &str, params: &Value) -> Hook<Value> {
        let key = params
            .get("switch")
            .and_then(Value::as_str)
            .unwrap_or_default();
        let to = params.get("to").cloned().unwrap_or(Value::Null);
        let result = cx.call_on("Switch", key, "Latch", "set", &json!({ "to": to }))?;
        let nudges = cx.get("nudges").and_then(|n| n.as_i64()).unwrap_or(0);
        cx.set("nudges", nudges + 1)?;
        Ok(result)
    }
}

// Fence: a token a caller presents as its precondition (D104). Its entry
// is `{ token }`, a whole number; its guard vetoes a write that presents
// another token than the row's, and a bump that presents none, so a call
// of bump from its own relay, which presents nothing, is vetoed. holders
// reads the rows of a type whose token holds a value; a read at a time
// shows that time.
struct Fence;

fn token_of(view: &View<'_, ()>) -> i64 {
    view.get("token").and_then(|v| v.as_i64()).unwrap_or(0)
}

impl Behavior for Fence {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Fence")
            .field("token")
            .operation("bump", true)
            .operation("relay", true)
            .operation("holders", false)
            .veto("stale")
            .veto("missing")
            .preconditions()
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn check_precondition(&self, _config: &(), entry: &Value) -> Vec<SchemaIssue> {
        match entry.as_object() {
            None => vec![SchemaIssue::new("", "must be object")],
            Some(entry) => match entry.get("token") {
                None => vec![SchemaIssue::new("", "must have required property 'token'")],
                Some(token) if token.as_i64().is_none() => {
                    vec![SchemaIssue::new("/token", "must be integer")]
                }
                Some(_) => Vec::new(),
            },
        }
    }

    fn initialize(&self, cx: &Cx<'_, ()>, _params: &Value) -> Hook<()> {
        cx.set("token", 0)
    }

    fn guard(&self, view: &View<'_, ()>, request: &GuardRequest<'_>) -> Hook<Option<Veto>> {
        let presented = view
            .precondition()
            .and_then(|entry| entry.get("token"))
            .and_then(Value::as_i64);
        let writes = match request {
            GuardRequest::Create { .. } => return Ok(None),
            GuardRequest::Operation { writes, .. } => *writes,
            _ => true,
        };
        if let (true, Some(token)) = (writes, presented) {
            if token != token_of(view) {
                return Ok(Some(
                    Veto::new(format!("token {token} is stale"))
                        .with_code("stale")
                        .with_details(object(json!({"token": token, "current": token_of(view)}))),
                ));
            }
        }
        if request.operation_of("Fence", "bump").is_some() && presented.is_none() {
            return Ok(Some(
                Veto::new("bump presents the token").with_code("missing"),
            ));
        }
        Ok(None)
    }

    fn operation(&self, cx: &Cx<'_, ()>, name: &str, params: &Value) -> Hook<Value> {
        match name {
            "bump" => {
                let token = token_of(cx) + 1;
                cx.set("token", token)?;
                Ok(json!({ "token": token }))
            }
            "relay" => cx.call("Fence", "bump", &json!({})),
            _ => {
                let value = params.get("token").cloned().unwrap_or(Value::Null);
                let after = params.get("after").and_then(Value::as_str);
                let page = cx.read_holding("Order", "Fence", "token", &value, after)?;
                let keys: Vec<&str> = page.rows.iter().map(|row| row.key.as_str()).collect();
                Ok(json!({ "keys": keys, "more": page.more }))
            }
        }
    }

    fn read_fields_at(
        &self,
        _config: &(),
        _row: &Row,
        _tables: &BTreeMap<String, Vec<SubRow>>,
        now: i64,
    ) -> Map<String, Value> {
        object(json!({ "at": now }))
    }
}

// Witness: a probe its guard answers with what it was told of the request
// (D104): a veto whose details are `as_caller`, `fired`, the calling use and
// the use's entry of the command's preconditions, which the caller reads
// off the refusal.
struct Witness;

impl Behavior for Witness {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Witness")
            .operation("probe", true)
            .veto("seen")
            .preconditions()
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn guard(&self, view: &View<'_, ()>, request: &GuardRequest<'_>) -> Hook<Option<Veto>> {
        if request.operation_of("Witness", "probe").is_none() {
            return Ok(None);
        }
        let GuardRequest::Operation {
            caller,
            fired,
            as_caller,
            ..
        } = request
        else {
            return Ok(None);
        };
        Ok(Some(Veto::new("seen").with_code("seen").with_details(
            object(json!({
                "asCaller": as_caller,
                "fired": fired,
                "caller": caller,
                "precondition": view.precondition(),
            })),
        )))
    }
}

// Proxy: calls Witness's probe as the caller's own request (asCaller) or as
// its own (plain), from a handler and from its deadline `later`, and
// answers, or keeps in its field `seen`, what the probe's guard was told.
struct Proxy;

// told is what Witness's guard was told, off its veto.
fn told(outcome: Hook<Value>) -> Hook<Value> {
    match outcome {
        Err(stop) if stop.is_refusal() => Ok(stop
            .refusal()
            .and_then(|refusal| refusal.details.as_deref())
            .and_then(|details| details.get("vetoDetails"))
            .cloned()
            .unwrap_or(Value::Null)),
        other => other,
    }
}

impl Behavior for Proxy {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Proxy")
            .field("seen")
            .operation("asCaller", true)
            .operation("plain", true)
            .arms_deadlines()
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn operation(&self, cx: &Cx<'_, ()>, name: &str, _params: &Value) -> Hook<Value> {
        match name {
            "asCaller" => told(cx.call_as_caller("Witness", "probe", &json!({}))),
            _ => told(cx.call("Witness", "probe", &json!({}))),
        }
    }

    fn deadline(&self, cx: &Cx<'_, ()>, _name: &str, _payload: &Value) -> Hook<()> {
        let seen = told(cx.call_as_caller("Witness", "probe", &json!({})))?;
        cx.set("seen", seen)
    }
}

// Sweeper: operations of the table as a whole (D104). tally reads the
// type's rows across the table, page by page, each with the sub-tables its
// Gauge implementers keep, and asks each row's level of them; bump calls
// the add of the Counter use its config names on each row, passing over a
// row whose call is vetoed; scribble writes the frame's own state, which a
// table operation has none of; meddle, read-only, calls a writing
// operation on a row; poke is an operation of a row.
struct Sweeper;

impl Behavior for Sweeper {
    type Config = Value;

    fn declaration(&self) -> Declaration {
        Declaration::new("Sweeper")
            .field("swept")
            .table("notes")
            .arms_deadlines()
            .event("swept")
            .operation("poke", true)
            .table_operation("tally", false)
            .table_operation("bump", true)
            .table_operation("scribble", true)
            .table_operation("meddle", false)
            .table_operation("seed", true)
            .asking("Gauge")
    }

    fn parse_config(&self, raw: &Value, _target: &ConfigTarget<'_>) -> Result<Value, ConfigError> {
        Ok(raw.clone())
    }

    fn operation(&self, cx: &Cx<'_, Value>, name: &str, params: &Value) -> Hook<Value> {
        let counter = cx
            .config()
            .get("counter")
            .and_then(Value::as_str)
            .unwrap_or("Counter")
            .to_owned();
        let type_name = cx.type_name();
        match name {
            "poke" => Ok(json!({})),
            "tally" => {
                let equal = object(params.get("equal").cloned().unwrap_or(json!({})));
                let contract = params
                    .get("contract")
                    .and_then(Value::as_str)
                    .unwrap_or("Gauge");
                let query = params
                    .get("query")
                    .and_then(Value::as_str)
                    .unwrap_or("level");
                let tables = cx.contract_tables(type_name, contract)?;
                let mut rows = Vec::new();
                let mut pages = 0;
                let mut after: Option<String> = None;
                let as_caller = params.get("asCaller") == Some(&json!(true));
                loop {
                    let after_key = after.as_deref();
                    let page = if as_caller {
                        cx.read_rows_as_caller(type_name, &equal, &tables, after_key)?
                    } else {
                        cx.read_rows(type_name, &equal, &tables, after_key)?
                    };
                    pages += 1;
                    for row in &page.rows {
                        let none = json!({});
                        let answers =
                            cx.ask(type_name, row, &ContractQuery::new(contract, query, &none))?;
                        rows.push(json!({ "key": row.key, "answers": answers }));
                    }
                    match (page.more, page.rows.last()) {
                        (true, Some(last)) => after = Some(last.key.clone()),
                        _ => break,
                    }
                }
                Ok(json!({ "on": cx.on_table(), "key": cx.key(), "pages": pages, "rows": rows }))
            }
            "bump" => {
                let mut bumped = Vec::new();
                let page = cx.read_rows(type_name, &Map::new(), &[], None)?;
                for row in &page.rows {
                    match cx.call_on(type_name, &row.key, &counter, "add", &json!({ "by": 1 })) {
                        Ok(_) => bumped.push(row.key.clone()),
                        Err(Stop::Refuse(refusal)) if refusal.code == Code::Vetoed => {}
                        Err(stop) => return Err(stop),
                    }
                }
                Ok(json!({ "bumped": bumped }))
            }
            "scribble" => match params.get("what").and_then(Value::as_str) {
                Some("set") => cx.set("swept", 1).map(|()| Value::Null),
                Some("insert") => cx
                    .insert_row("notes", "n1", Map::new())
                    .map(|()| Value::Null),
                Some("emit") => cx.emit("swept", json!({})).map(|()| Value::Null),
                Some("arm") => cx.arm("later", NOW, Value::Null).map(|()| Value::Null),
                Some("clear") => cx.clear("later").map(|()| Value::Null),
                Some("call") => cx.call(&counter, "peek", &json!({})),
                Some("subRows") => cx.sub_rows("notes").map(|_| Value::Null),
                _ => Ok(Value::Null),
            },
            "meddle" => cx.call_on(type_name, "o1", &counter, "add", &json!({ "by": 1 })),
            "seed" => {
                let key = cx.new_key("seed")?;
                cx.create_row(
                    type_name,
                    &key,
                    &object(json!({"title": "Seeded"})),
                    &Map::new(),
                )?;
                Ok(json!({ "created": key }))
            }
            _ => Err(cx.defect(format!("no operation {name}"))),
        }
    }
}

// Gate: a guard of every action of the type, which vetoes an operation of
// the table as a whole while its config freezes the table, naming what it
// was asked (D104).
struct Gate;

impl Behavior for Gate {
    type Config = bool;

    fn declaration(&self) -> Declaration {
        Declaration::new("Gate").veto("frozen_table")
    }

    fn parse_config(&self, raw: &Value, _target: &ConfigTarget<'_>) -> Result<bool, ConfigError> {
        Ok(raw.get("frozen") == Some(&Value::Bool(true)))
    }

    fn guard(&self, view: &View<'_, bool>, request: &GuardRequest<'_>) -> Hook<Option<Veto>> {
        let GuardRequest::Table {
            use_id,
            operation,
            writes,
            ..
        } = request
        else {
            return Ok(None);
        };
        if !*view.config() {
            return Ok(None);
        }
        Ok(Some(
            Veto::new(format!(
                "the table is frozen ({use_id}.{operation}, writes {writes}, key {:?}, own {})",
                view.key(),
                view.own().len()
            ))
            .with_code("frozen_table"),
        ))
    }
}

// Gauge: implements the contract Gauge (D104), answering level about a row
// from its readings sub-table, and no other query.
struct Gauge;

impl Behavior for Gauge {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Gauge")
            .sub_table(TableDecl::new("readings", "at", ["n"]))
            .table("spare")
            .contract("Gauge")
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn answer(
        &self,
        _config: &(),
        query: &ContractQuery<'_>,
        row: &Row,
        tables: &BTreeMap<String, Vec<SubRow>>,
        now: i64,
    ) -> Option<Value> {
        if query.contract != "Gauge" || query.query != "level" {
            return None;
        }
        let level: i64 = tables
            .get("readings")
            .into_iter()
            .flatten()
            .filter_map(|reading| reading.value("n").and_then(Value::as_i64))
            .sum();
        Some(json!({ "level": level, "title": row.own.get("title"), "at": now }))
    }
}

// Dial: implements Gauge too, from an own field.
struct Dial;

impl Behavior for Dial {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Dial").contract("Gauge")
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn answer(
        &self,
        _config: &(),
        _query: &ContractQuery<'_>,
        row: &Row,
        _tables: &BTreeMap<String, Vec<SubRow>>,
        _now: i64,
    ) -> Option<Value> {
        Some(json!({ "dial": row.own.get("dial") }))
    }
}

// Count: a number each row takes at its create from a count the type's
// rows share, kept in the shared table counts by a scope, which a delete
// leaves where it was (D103's step 4). Its probe operation tries the reads
// and writes a shared table refuses.
struct Count;

impl Behavior for Count {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Count")
            .value("number")
            .sub_table(TableDecl::new("counts", "scope", ["last"]).shared())
            .sub_table(TableDecl::new("notes", "at", ["text"]))
            .operation("probe", true)
            .table_operation("peek", false)
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn initialize(&self, cx: &Cx<'_, ()>, _params: &Value) -> Hook<()> {
        let scope = cx
            .own_field("scope")
            .and_then(|scope| scope.as_str().map(str::to_owned))
            .unwrap_or_default();
        let held = cx.shared_row("counts", &scope)?;
        let last = held
            .as_ref()
            .and_then(|row| row.value("last"))
            .and_then(Value::as_i64)
            .unwrap_or(0);
        let values = object(json!({ "last": last + 1 }));
        match held {
            Some(row) => cx.update_shared("counts", &scope, row.version, values)?,
            None => cx.insert_shared("counts", &scope, values)?,
        }
        cx.set("number", last + 1)
    }

    fn operation(&self, cx: &Cx<'_, ()>, name: &str, params: &Value) -> Hook<Value> {
        let tried = params.get("try").and_then(Value::as_str).unwrap_or("");
        match (name, tried) {
            ("peek", _) => Ok(json!({ "counts": cx.shared_row("counts", "")? })),
            (_, "sub_rows") => cx.sub_rows("counts").map(|_| Value::Null),
            (_, "insert_row") => cx
                .insert_row("counts", "x", object(json!({"last": 1})))
                .map(|_| Value::Null),
            (_, "notes") => cx.shared_row("notes", "x").map(|_| Value::Null),
            (_, "field") => cx
                .insert_shared("counts", "x", object(json!({"first": 1})))
                .map(|_| Value::Null),
            (_, "key") => cx
                .insert_shared("counts", "", object(json!({"last": 1})))
                .map(|_| Value::Null),
            _ => Ok(Value::Null),
        }
    }
}

// Editor: an operation that writes its row's own fields (D103, step 4):
// retitle patches the title, and the body with `body`, and answers whether
// the patch changed them; its validation refuses the title `bad`, its guard
// vetoes an update to the title `held`, naming the precondition it was
// handed, and its after-change hook keeps the title the operation's change
// heard as before (`none` when it heard none), and where each field it
// changed came from (`from`, D73). peek, read-only, and a create's
// after-change hook try to write the fields too. score writes the title
// with update_attributed and the confidence its parameters give, or the
// attribution `as` gives whole.
struct Editor;

impl Behavior for Editor {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Editor")
            .field("heard")
            .field("from")
            .operation("retitle", true)
            .operation("score", true)
            .operation("peek", false)
            .veto("held")
            .preconditions()
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn validate(
        &self,
        _view: &View<'_, ()>,
        request: &ValidationRequest<'_>,
    ) -> Hook<Vec<ValidationIssue>> {
        let after = match request {
            ValidationRequest::Create { own } => own,
            ValidationRequest::Update { after, .. } => after,
            _ => return Ok(Vec::new()),
        };
        Ok(match after.get("title") {
            Some(Value::String(title)) if title == "bad" => {
                vec![ValidationIssue::new("title", "bad", "title may not be bad")]
            }
            _ => Vec::new(),
        })
    }

    fn guard(&self, view: &View<'_, ()>, request: &GuardRequest<'_>) -> Hook<Option<Veto>> {
        let GuardRequest::Update { after, .. } = request else {
            return Ok(None);
        };
        if after.get("title") != Some(&json!("held")) {
            return Ok(None);
        }
        Ok(Some(
            Veto::new(format!(
                "held (precondition {:?}, the command's {})",
                view.precondition(),
                view.command_precondition().unwrap_or(&Value::Null)
            ))
            .with_code("held"),
        ))
    }

    fn operation(&self, cx: &Cx<'_, ()>, name: &str, params: &Value) -> Hook<Value> {
        if name == "score" {
            let patch = json!({ "title": params["title"] });
            let attribution = match params.get("as") {
                Some(given) => given.clone(),
                None => json!({ "title": { "confidence": params["confidence"] } }),
            };
            return cx.update_attributed(&patch, &attribution).map(Value::Bool);
        }
        let mut patch = Map::new();
        if let Some(title) = params.get("title") {
            patch.insert("title".into(), title.clone());
        }
        let changed = cx.update(&Value::Object(patch))?;
        if let (true, Some(body)) = (name == "retitle", params.get("body")) {
            cx.update(&json!({ "body": body }))?;
        }
        Ok(Value::Bool(changed))
    }

    fn after_change(&self, cx: &Cx<'_, ()>, change: &Change<'_>) -> Hook<()> {
        match change {
            Change::Create if cx.own_field("title") == Some(json!("init")) => {
                cx.update(&json!({"title": "later"})).map(|_| ())
            }
            Change::Operation {
                before,
                attribution,
                ..
            } => {
                let heard = before
                    .and_then(|fields| fields.get("title").cloned())
                    .unwrap_or_else(|| json!("none"));
                cx.set("heard", heard)?;
                match attribution {
                    Some(attribution) => cx.set("from", Value::Object((*attribution).clone())),
                    None => Ok(()),
                }
            }
            _ => Ok(()),
        }
    }
}

// Thread: notes kept beside the row (D77's primitive 1): `jot` inserts a
// note and moves a shared count of the row's notes, `stamp` sets an owned
// field, `move` calls another row, and `peek` reads; its guard vetoes a note
// whose text is "no", and holds a note to its own use's precondition when
// one is presented.
struct Thread;

impl Behavior for Thread {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Thread")
            .field("stamped")
            .sub_table(TableDecl::new("notes", "note", ["text"]))
            .sub_table(TableDecl::new("counts", "row", ["notes"]).shared())
            .beside_operation("jot")
            .beside_operation("stamp")
            .beside_operation("move")
            .operation("peek", false)
            .veto("refused")
            .preconditions()
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn guard(&self, view: &View<'_, ()>, request: &GuardRequest<'_>) -> Hook<Option<Veto>> {
        let Some(params) = request.operation_of("Thread", "jot") else {
            return Ok(None);
        };
        if params.get("text") == Some(&json!("no")) {
            return Ok(Some(Veto::new("it says no").with_code("refused")));
        }
        if let Some(entry) = view.precondition() {
            return Ok(Some(
                Veto::new(format!("presented {entry}")).with_code("refused"),
            ));
        }
        Ok(None)
    }

    fn operation(&self, cx: &Cx<'_, ()>, name: &str, params: &Value) -> Hook<Value> {
        match name {
            "jot" => {
                let key = cx.key().unwrap_or_default().to_owned();
                let notes = cx.sub_rows("notes")?.len() + 1;
                let note = format!("{notes:03}");
                cx.insert_row(
                    "notes",
                    &note,
                    object(json!({ "text": params.get("text") })),
                )?;
                match cx.shared_row("counts", &key)? {
                    Some(found) => cx.update_shared(
                        "counts",
                        &key,
                        found.version,
                        object(json!({ "notes": notes })),
                    )?,
                    None => cx.insert_shared("counts", &key, object(json!({ "notes": notes })))?,
                }
                Ok(json!({ "note": note }))
            }
            "stamp" => {
                cx.set("stamped", true)?;
                Ok(Value::Null)
            }
            "move" => {
                cx.create_row(
                    "Order",
                    "o9",
                    &object(json!({"title": "Lamp"})),
                    &Map::new(),
                )?;
                Ok(Value::Null)
            }
            _ => Ok(json!(cx.sub_rows("notes")?.len())),
        }
    }
}

// Chat: lines kept beside the row, and signals (D77's primitives 1 to 3).
// Its one field is computed, and its every writing operation of a row is
// beside it, so it writes beside its row alone: `say` adds a line, sends the
// `chunk` signal and arms the deadline `quiet`, whose fire clears the
// line's draft mark beside the row too; `peek` reads and may send nothing.
// A caller sends `typing`, whose data names at most a line, and not
// `chunk`, which `say` alone sends. Its operations of the namespace: `mine`
// lists the caller's lines across every type that composes Chat and that
// the caller may read, and `wipe` deletes them, refused with `nothing` when
// there are none.
struct Chat;

impl Behavior for Chat {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Chat")
            .computed("lines")
            .sub_table(TableDecl::new("lines", "line", ["by", "text", "draft"]))
            .beside_operation("say")
            .beside_operation("shout")
            .operation("peek", false)
            .namespace_operation("mine", false)
            .namespace_operation("wipe", true)
            .namespace_operation("stray", true)
            .signal("typing", SignalAccess::Read)
            .signal("chunk", SignalAccess::Operation)
            .arms_deadlines()
            .veto("nothing")
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn check_signal(&self, _config: &(), name: &str, data: &Value) -> Vec<SchemaIssue> {
        match data.as_object() {
            Some(members) if name == "typing" => members
                .keys()
                .filter(|member| member.as_str() != "line")
                .map(|member| {
                    SchemaIssue::new("", format!("must NOT have additional property {member}"))
                })
                .collect(),
            _ => Vec::new(),
        }
    }

    fn check_namespace_params(&self, operation: &str, params: &Value) -> Vec<SchemaIssue> {
        if operation == "mine" && params.get("limit").is_some_and(|limit| !limit.is_u64()) {
            return vec![SchemaIssue::new("/limit", "must be integer")];
        }
        Vec::new()
    }

    fn operation(&self, cx: &Cx<'_, ()>, name: &str, params: &Value) -> Hook<Value> {
        match name {
            "say" | "shout" => {
                let line = format!("{:03}", cx.sub_rows("lines")?.len() + 1);
                let text = params.get("text").cloned().unwrap_or(Value::Null);
                cx.insert_row(
                    "lines",
                    &line,
                    object(json!({"by": cx.caller().subject, "text": text, "draft": true})),
                )?;
                cx.signal("chunk", json!({"line": line, "text": text}))?;
                if name == "shout" {
                    // Its data is past the most a signal holds.
                    cx.signal("chunk", json!({"text": "x".repeat(5000)}))?;
                }
                cx.arm("quiet", cx.now() + 60_000, json!({"line": line}))?;
                Ok(json!({"line": line}))
            }
            _ => {
                if params.get("signal") == Some(&json!(true)) {
                    cx.signal("chunk", json!({}))?;
                }
                Ok(json!(cx.sub_rows("lines")?.len()))
            }
        }
    }

    fn deadline(&self, cx: &Cx<'_, ()>, _name: &str, payload: &Value) -> Hook<()> {
        let line = payload
            .get("line")
            .and_then(Value::as_str)
            .unwrap_or_default();
        cx.update_row("lines", line, object(json!({"draft": false})))
    }

    fn namespace(&self, cx: &NamespaceCx<'_>, name: &str, _params: &Value) -> Hook<Value> {
        let subject = cx.caller().subject.clone();
        let mut mine = Vec::new();
        for (spec, entry) in cx.uses()? {
            let tables = [TableRef::new(entry.id(), "lines")];
            let page = cx.read_rows(&spec.name, &Map::new(), &tables, None)?;
            for row in &page.rows {
                for line in row.table(entry.id(), "lines") {
                    if line.value("by") == Some(&json!(subject)) {
                        mine.push((
                            spec.name.clone(),
                            row.key.clone(),
                            entry.id().to_owned(),
                            line.key.clone(),
                        ));
                    }
                }
            }
        }
        match name {
            "mine" => Ok(json!(mine
                .iter()
                .map(|(type_name, key, _, line)| format!("{type_name}/{key}/{line}"))
                .collect::<Vec<_>>())),
            "stray" => {
                // A row of a type that composes no Chat.
                cx.delete_row(("Ticket", "t1"), "Chat", "lines", "001")?;
                Ok(Value::Null)
            }
            _ => {
                if mine.is_empty() {
                    return Err(cx.veto(
                        Veto::new(format!("{subject} has said nothing")).with_code("nothing"),
                    ));
                }
                for (type_name, key, use_id, line) in &mine {
                    cx.delete_row((type_name, key), use_id, "lines", line)?;
                }
                Ok(json!(mine.len()))
            }
        }
    }
}

// ---- the harness ----

fn core() -> superschematic_rules::Core {
    superschematic_rules::Core::new()
        .with(Counter)
        .with(Relay)
        .with(Freeze)
        .with(Mirror)
        .with(Stock)
        .with(Loop)
        .with(Bin)
        .with(Picker)
        .with(Ledger)
        .with(Bell)
        .with(Latch)
        .with(Nudge)
        .with(Fence)
        .with(Witness)
        .with(Proxy)
        .with(Sweeper)
        .with(Gate)
        .with(Gauge)
        .with(Dial)
        .with(Count)
        .with(Editor)
        .with(Thread)
        .with(Chat)
}

fn alice() -> Caller {
    Caller::new("alice", Vec::<String>::new())
}

fn command(caller: Caller, action: Action) -> Command {
    Command::new(caller, NOW, action)
}

fn invoke(key: &str, use_id: &str, operation: &str, params: Value) -> Action {
    Action::Operation {
        key: key.into(),
        use_id: use_id.into(),
        operation: operation.into(),
        params,
    }
}

fn object(value: Value) -> Map<String, Value> {
    value.as_object().cloned().unwrap_or_default()
}

fn counter_spec(config: Value) -> TypeSpec {
    TypeSpec::new("Order").with(UseSpec::on_type("Counter", config))
}

fn row(own: Value, owned: Value, version: i64) -> Row {
    let owned: BTreeMap<String, Map<String, Value>> = object(owned)
        .into_iter()
        .map(|(id, fields)| (id, object(fields)))
        .collect();
    Row {
        own: object(own),
        owned,
        version,
    }
}

// Rows, their sub-table rows and types in memory, and every read and lock
// the core asked for, in order.
#[derive(Default)]
struct Memory {
    rows: BTreeMap<(String, String), Row>,
    sub_rows: BTreeMap<(String, String, String, String), Vec<SubRow>>,
    shared: BTreeMap<(String, String, String, String), SharedRow>,
    specs: BTreeMap<String, TypeSpec>,
    // The keys of the rows a read across a table as the caller leaves out.
    hidden: Vec<String>,
    log: Vec<String>,
}

impl Memory {
    fn with_sub_rows(mut self, at: [&str; 4], rows: Value) -> Self {
        let rows = serde_json::from_value(rows).expect("sub-table rows");
        let [type_name, key, use_id, table] = at.map(str::to_owned);
        self.sub_rows.insert((type_name, key, use_id, table), rows);
        self
    }

    fn with(mut self, type_name: &str, key: &str, row: Row) -> Self {
        self.rows.insert((type_name.into(), key.into()), row);
        self
    }

    fn with_spec(mut self, spec: TypeSpec) -> Self {
        self.specs.insert(spec.name.clone(), spec);
        self
    }
}

impl Source for Memory {
    fn answer(&mut self, request: &ReadRequest) -> Result<Answer, Refusal> {
        match request {
            ReadRequest::Row { type_name, key, .. } => {
                self.log.push(format!("row {type_name} {key}"));
                Ok(Answer::Row(
                    self.rows.get(&(type_name.clone(), key.clone())).cloned(),
                ))
            }
            ReadRequest::HasRows { type_name } => {
                self.log.push(format!("has {type_name}"));
                Ok(Answer::HasRows(
                    self.rows.keys().any(|(name, _)| name == type_name),
                ))
            }
            ReadRequest::Spec { type_name } => {
                self.log.push(format!("spec {type_name}"));
                Ok(Answer::Spec(self.specs.get(type_name).cloned()))
            }
            ReadRequest::SubRows {
                type_name,
                key,
                use_id,
                table,
                condition,
                ..
            } => {
                // The memory answers every row whatever the condition, as a
                // host may, so the core's own filter is what a test sees.
                match condition {
                    Some(condition) => self.log.push(format!(
                        "subRows {type_name} {key} {use_id} {table} where {}",
                        serde_json::to_string(condition).unwrap_or_default()
                    )),
                    None => self
                        .log
                        .push(format!("subRows {type_name} {key} {use_id} {table}")),
                }
                let at = (
                    type_name.clone(),
                    key.clone(),
                    use_id.clone(),
                    table.clone(),
                );
                Ok(Answer::SubRows(
                    self.sub_rows.get(&at).cloned().unwrap_or_default(),
                ))
            }
            ReadRequest::Count {
                type_name,
                key,
                use_id,
                table,
                condition,
            } => {
                self.log.push(match condition {
                    Some(condition) => format!(
                        "count {type_name} {key} {use_id} {table} where {}",
                        serde_json::to_string(condition).unwrap_or_default()
                    ),
                    None => format!("count {type_name} {key} {use_id} {table}"),
                });
                // Tries' attempts are the one table a count is asked of
                // here; its key field is number.
                let at = (
                    type_name.clone(),
                    key.clone(),
                    use_id.clone(),
                    table.clone(),
                );
                let rows = self.sub_rows.get(&at).cloned().unwrap_or_default();
                let count = rows
                    .iter()
                    .filter(|row| {
                        condition
                            .as_ref()
                            .is_none_or(|condition| condition.holds(Some("number"), row))
                    })
                    .count();
                Ok(Answer::Count(count as u64))
            }
            ReadRequest::Linked {
                type_name,
                field,
                key,
                after,
                limit,
                ..
            } => {
                self.log.push(format!(
                    "linked {type_name} {field} {key} after {}",
                    after.as_deref().unwrap_or("-")
                ));
                // In key order, after `after`, one page and whether more
                // follow it.
                let mut rows: Vec<KeyedRow> = self
                    .rows
                    .iter()
                    .filter(|((name, row_key), row)| {
                        name == type_name
                            && row.own.get(field).and_then(Value::as_str) == Some(key.as_str())
                            && after.as_ref().is_none_or(|after| row_key > after)
                    })
                    .map(|((_, row_key), row)| KeyedRow::new(row_key.clone(), row.clone()))
                    .collect();
                let more = rows.len() > *limit;
                rows.truncate(*limit);
                Ok(Answer::Linked(LinkedRows { rows, more }))
            }
            ReadRequest::Holding {
                type_name,
                use_id,
                field,
                value,
                after,
                limit,
            } => {
                self.log.push(format!(
                    "holding {type_name} {use_id}.{field} {value} after {}",
                    after.as_deref().unwrap_or("-")
                ));
                let mut rows: Vec<KeyedRow> = self
                    .rows
                    .iter()
                    .filter(|((name, row_key), row)| {
                        name == type_name
                            && row.owned(use_id, field) == Some(value)
                            && after.as_ref().is_none_or(|after| row_key > after)
                    })
                    .map(|((_, row_key), row)| KeyedRow::new(row_key.clone(), row.clone()))
                    .collect();
                let more = rows.len() > *limit;
                rows.truncate(*limit);
                Ok(Answer::Linked(LinkedRows { rows, more }))
            }
            ReadRequest::Rows {
                type_name,
                equal,
                tables,
                after,
                limit,
            }
            | ReadRequest::RowsAsCaller {
                type_name,
                equal,
                tables,
                after,
                limit,
            } => {
                let as_caller = matches!(request, ReadRequest::RowsAsCaller { .. });
                let asked = if as_caller { "rows as caller" } else { "rows" };
                self.log.push(format!(
                    "{asked} {type_name} {} {} after {}",
                    Value::Object(equal.clone()),
                    serde_json::to_value(tables).unwrap_or_default(),
                    after.as_deref().unwrap_or("-")
                ));
                // Each own field equal names holds its value, a null none.
                let holds = |row: &Row| {
                    equal.iter().all(|(field, value)| {
                        let held = row.own.get(field).filter(|held| !held.is_null());
                        match value {
                            Value::Null => held.is_none(),
                            value => held == Some(value),
                        }
                    })
                };
                let mut rows: Vec<KeyedRow> = self
                    .rows
                    .iter()
                    .filter(|((name, row_key), row)| {
                        name == type_name
                            && holds(row)
                            && !(as_caller && self.hidden.contains(row_key))
                            && after.as_ref().is_none_or(|after| row_key > after)
                    })
                    .map(|((_, row_key), row)| {
                        let mut keyed = KeyedRow::new(row_key.clone(), row.clone());
                        for table in tables {
                            let at = (
                                type_name.clone(),
                                row_key.clone(),
                                table.use_id.clone(),
                                table.table.clone(),
                            );
                            keyed
                                .tables
                                .entry(table.use_id.clone())
                                .or_default()
                                .insert(
                                    table.table.clone(),
                                    self.sub_rows.get(&at).cloned().unwrap_or_default(),
                                );
                        }
                        keyed
                    })
                    .collect();
                let more = rows.len() > *limit;
                rows.truncate(*limit);
                Ok(Answer::Linked(LinkedRows { rows, more }))
            }
            ReadRequest::SharedRow {
                type_name,
                use_id,
                table,
                key,
            } => {
                self.log
                    .push(format!("shared {type_name} {use_id} {table} {key}"));
                let at = (
                    type_name.clone(),
                    use_id.clone(),
                    table.clone(),
                    key.clone(),
                );
                Ok(Answer::SharedRow(self.shared.get(&at).cloned()))
            }
            ReadRequest::Composing { behavior } => {
                self.log.push(format!("composing {behavior}"));
                // Every type the memory holds that composes it, in name
                // order: this caller may read them all.
                Ok(Answer::Specs(
                    self.specs
                        .values()
                        .filter(|spec| spec.uses.iter().any(|entry| entry.behavior == *behavior))
                        .cloned()
                        .collect(),
                ))
            }
            other => Err(Refusal::internal(format!("an unexpected read: {other:?}"))),
        }
    }

    fn lock(&mut self, key: &LockKey) -> Result<(), Refusal> {
        self.log.push(format!("lock {}", key.as_str()));
        Ok(())
    }
}

fn changed(outcome: Outcome) -> superschematic_rules::ChangeSet {
    match outcome {
        Outcome::Changed(changes) => *changes,
        Outcome::Refused(refusal) => panic!("refused: {}", refusal.error_json()),
    }
}

fn refused(outcome: Outcome) -> Refusal {
    match outcome {
        Outcome::Refused(refusal) => refusal,
        Outcome::Changed(changes) => panic!("changed: {changes:?}"),
    }
}

fn order_at(count: i64, version: i64) -> Row {
    row(
        json!({"title": "Desk"}),
        json!({"Counter": {"count": count, "changedAt": 1}}),
        version,
    )
}

// ---- a core's id ----

/// A core's id is its own and changes when it adds a behavior, so a host
/// that keeps what it learns of a core by its id learns again of one made
/// where a dropped one was, or of one that changed.
#[test]
fn a_cores_id_is_its_own_and_changes_when_it_adds_a_behavior() {
    let mut one = superschematic_rules::Core::new().with(Counter);
    let other = superschematic_rules::Core::new().with(Counter);
    assert_ne!(one.id(), other.id());

    let before = one.id();
    one.push(Relay);
    assert_ne!(one.id(), before);
    assert_ne!(one.id(), other.id());

    let at = std::ptr::from_ref(&one) as usize;
    let dropped = one.id();
    one = superschematic_rules::Core::new().with(Counter);
    assert_eq!(std::ptr::from_ref(&one) as usize, at);
    assert_ne!(one.id(), dropped);
}

// ---- the read exchange ----

#[test]
fn one_binding_per_command_and_one_per_other_type_in_each_round() {
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::sync::Arc;

    struct Probe(Arc<AtomicUsize>, &'static str);
    impl Behavior for Probe {
        type Config = Value;

        fn declaration(&self) -> Declaration {
            Declaration::new("Probe")
                .operation("batch", false)
                .operation("read", false)
        }

        fn parse_config(&self, raw: &Value, _: &ConfigTarget<'_>) -> Result<Value, ConfigError> {
            self.0.fetch_add(1, Ordering::Relaxed);
            Ok(json!([self.1, raw["version"]]))
        }

        fn operation(&self, cx: &Cx<'_, Value>, name: &str, _: &Value) -> Hook<Value> {
            if name == "read" {
                return Ok(cx.config().clone());
            }
            let mut result = Value::Null;
            for i in 0..64 {
                result = cx.call_on("Item", &i.to_string(), "Probe", "read", &json!({}))?;
            }
            Ok(json!([cx.config(), result]))
        }
    }

    fn send_sync<T: Send + Sync>() {}
    send_sync::<superschematic_rules::BoundCommand<'_>>();
    send_sync::<Answers>();
    let parses = Arc::new(AtomicUsize::new(0));
    let mut core = superschematic_rules::Core::new().with(Probe(parses.clone(), "original"));
    let spec = |name, version| {
        TypeSpec::new(name).with(UseSpec::on_type("Probe", json!({"version": version})))
    };
    let order = spec("Order", 1);
    let command = command(alice(), invoke("o1", "Probe", "batch", json!({})));
    let mut answers = Answers::new();
    let bound = core.command(&order, &command);
    assert!(matches!(bound.run(&answers), Step::Read(_)));
    answers.answer(
        ReadRequest::row("Order", "o1"),
        Answer::Row(Some(Row::default())),
    );
    assert!(matches!(bound.run(&answers), Step::Read(_)));
    assert_eq!(parses.load(Ordering::Relaxed), 1);

    for i in 0..64 {
        answers.answer(
            ReadRequest::row("Item", i.to_string()),
            Answer::Row(Some(Row::default())),
        );
    }
    let result = |step| {
        let Step::Done(outcome) = step else {
            panic!("expected outcome")
        };
        changed(outcome).result
    };
    for version in [2, 3] {
        answers.answer(
            ReadRequest::spec("Item"),
            Answer::Spec(Some(spec("Item", version))),
        );
        assert_eq!(
            result(bound.run(&answers)),
            json!([["original", 1], ["original", version]])
        );
        assert_eq!(parses.load(Ordering::Relaxed), version);
    }

    // A fresh command under a republished schema and a replaced behavior.
    core.push(Probe(parses.clone(), "replacement"));
    let next = spec("Order", 4);
    assert_eq!(
        result(core.command(&next, &command).run(&answers)),
        json!([["replacement", 4], ["replacement", 3]])
    );
    assert_eq!(parses.load(Ordering::Relaxed), 5);
}

#[test]
fn a_run_that_needs_a_read_completes_once_answered() {
    let core = core();
    let spec = counter_spec(json!({"max": 10}));
    let add = command(alice(), invoke("o1", "Counter", "add", json!({"by": 2})));

    let mut answers = Answers::new();
    let first = core.run(&spec, &add, &answers);
    assert_eq!(first, Step::Read(vec![ReadRequest::row("Order", "o1")]));
    // The same inputs give the same step.
    assert_eq!(core.run(&spec, &add, &answers), first);

    answers.answer(
        ReadRequest::row("Order", "o1"),
        Answer::Row(Some(order_at(3, 7))),
    );
    let Step::Done(outcome) = core.run(&spec, &add, &answers) else {
        panic!("done");
    };
    let changes = changed(outcome);
    assert_eq!(changes.result, json!({"count": 5}));
    assert_eq!(
        changes.rows,
        [RowWrite::Update {
            whole: Vec::new(),
            type_name: "Order".into(),
            key: "o1".into(),
            expected_version: 7,
            own: Map::new(),
            owned: [(
                "Counter".to_owned(),
                object(json!({"count": 5, "changedAt": NOW}))
            )]
            .into_iter()
            .collect(),
        }]
    );
    assert_eq!(changes.sub_rows.len(), 1);
    assert_eq!(changes.sub_rows[0].row, RowRef::new("Order", Some("o1")));
    assert_eq!(changes.sub_rows[0].table, "history");
    assert_eq!(
        changes.sub_rows[0].change,
        SubRowChange::Insert {
            values: object(json!({"by": 2}))
        }
    );
    assert_eq!(changes.events.len(), 1);
    assert_eq!(changes.events[0].kind, "added");
    assert_eq!(changes.events[0].use_id, "Counter");
    assert_eq!(changes.events[0].row, RowRef::new("Order", Some("o1")));
}

#[test]
fn a_behaviors_own_read_follows_the_rows() {
    let core = core();
    let spec = TypeSpec::new("Order")
        .with(UseSpec::on_type("Counter", json!({"max": 10})))
        .with(UseSpec::on_type("Mirror", json!({})));
    let mut memory =
        Memory::default()
            .with("Order", "o1", order_at(1, 1))
            .with("Order", "o2", order_at(4, 1));
    let copy = command(
        alice(),
        invoke("o1", "Mirror", "copy", json!({"from": "o2"})),
    );
    let changes = changed(core.drive(&spec, &copy, &mut memory));
    assert_eq!(memory.log, ["row Order o1", "row Order o2"]);
    assert_eq!(changes.result, json!(4));
    assert_eq!(changes.owned("Mirror", "copied"), Some(&json!(4)));

    // A row the read finds none of is the behavior's to refuse.
    let missing = command(
        alice(),
        invoke("o1", "Mirror", "copy", json!({"from": "o9"})),
    );
    let refusal = refused(core.drive(&spec, &missing, &mut memory));
    assert_eq!(refusal.code, Code::Vetoed);
    assert_eq!(
        refusal.message,
        "behavior Mirror vetoes copy of Order o1: o9 does not exist"
    );
}

#[test]
fn a_lock_comes_before_the_reads_it_serializes() {
    let core = core();
    let spec = TypeSpec::new("Order").with(UseSpec::on_type("Stock", json!({})));
    let reserve = command(alice(), invoke("o1", "Stock", "reserve", json!({})));
    let base = Memory::default().with("Order", "o1", row(json!({}), json!({}), 1));

    // Step by step: the row, then the lock, then the read under it.
    let mut answers = Answers::new();
    assert_eq!(
        core.run(&spec, &reserve, &answers).reads(),
        [ReadRequest::row("Order", "o1")]
    );
    answers.answer(
        ReadRequest::row("Order", "o1"),
        Answer::Row(Some(row(json!({}), json!({}), 1))),
    );
    assert_eq!(
        core.run(&spec, &reserve, &answers).locks(),
        [LockKey::from("Stock/shelf")]
    );
    // The host takes the lock and forgets nothing; the core asks again
    // for the read it answered before the lock, then for the one under it.
    answers.hold(LockKey::from("Stock/shelf"));
    assert_eq!(
        core.run(&spec, &reserve, &answers).reads(),
        [ReadRequest::row("Order", "o1")]
    );
    answers.answer(
        ReadRequest::row("Order", "o1"),
        Answer::Row(Some(row(json!({}), json!({}), 1))),
    );
    assert_eq!(
        core.run(&spec, &reserve, &answers).reads(),
        [ReadRequest::has_rows("Shelf")]
    );

    // drive reads again under the lock.
    let mut memory = base;
    let refusal = refused(core.drive(&spec, &reserve, &mut memory));
    assert_eq!(
        memory.log,
        [
            "row Order o1",
            "lock Stock/shelf",
            "row Order o1",
            "has Shelf"
        ]
    );
    assert_eq!(
        refusal.details.as_deref().and_then(|d| d.get("vetoCode")),
        Some(&json!("sold_out"))
    );

    let mut stocked = Memory::default()
        .with("Order", "o1", row(json!({}), json!({}), 1))
        .with("Shelf", "s1", row(json!({}), json!({}), 1));
    let changes = changed(core.drive(&spec, &reserve, &mut stocked));
    assert_eq!(changes.owned("Stock", "held"), Some(&json!(true)));
    assert_eq!(
        changes.deadlines,
        [DeadlineChange::Arm {
            row: RowRef::new("Order", Some("o1")),
            use_id: "Stock".into(),
            name: "expire".into(),
            at: NOW + 60_000,
            payload: json!({"held": true}),
        }]
    );
}

// ---- vetoes ----

#[test]
fn a_guard_vetoes_and_the_first_veto_wins() {
    let core = core();
    let spec = counter_spec(json!({"max": 5}));
    let mut memory = Memory::default().with("Order", "o1", order_at(4, 2));
    let add = command(alice(), invoke("o1", "Counter", "add", json!({"by": 2})));
    let refusal = refused(core.drive(&spec, &add, &mut memory));
    assert_eq!(
        refusal.error_json(),
        json!({"class": "BehaviorVetoError", "code": "vetoed", "message": "behavior Counter vetoes add of Order o1: 4 and 2 pass max 5", "details": {"behavior": "Counter", "action": "add", "reason": "4 and 2 pass max 5", "vetoCode": "over_max", "vetoDetails": {"count": 4, "by": 2}}})
    );
    assert_eq!(refusal.status, 409);

    // Freeze listed first vetoes before Counter is asked.
    let frozen_spec = TypeSpec::new("Order")
        .with(UseSpec::on_type("Freeze", json!({})))
        .with(UseSpec::on_type("Counter", json!({"max": 5})));
    let mut frozen = Memory::default().with(
        "Order",
        "o1",
        row(
            json!({"title": "Desk", "frozen": true}),
            json!({"Counter": {"count": 4}}),
            2,
        ),
    );
    let refusal = refused(core.drive(&frozen_spec, &add, &mut frozen));
    assert_eq!(
        refusal.message,
        "behavior Freeze vetoes add of Order o1: it is frozen"
    );

    // An update and a delete ask the guards too.
    let delete = command(alice(), Action::Delete { key: "o1".into() });
    let refusal = refused(core.drive(&frozen_spec, &delete, &mut frozen));
    assert_eq!(
        refusal.message,
        "behavior Freeze vetoes delete of Order o1: it is frozen"
    );
}

#[test]
fn a_guard_refuses_a_caller_without_the_permission() {
    let core = core();
    let spec = counter_spec(json!({"max": 10, "permission": "orders.count"}));
    let add = |caller| command(caller, invoke("o1", "Counter", "add", json!({"by": 1})));
    let mut memory = Memory::default().with("Order", "o1", order_at(0, 1));

    let refusal = refused(core.drive(&spec, &add(alice()), &mut memory));
    assert_eq!(
        refusal.error_json(),
        json!({"class": "EngineError", "code": "forbidden", "message": "alice may not add to Order o1: it needs permission orders.count"})
    );
    // A permission covers the ones nested under it.
    assert!(core
        .drive(&spec, &add(Caller::new("olga", ["orders"])), &mut memory)
        .changes()
        .is_some());
    // A service standing in for an end user holds none.
    assert_eq!(
        core.drive(&spec, &add(Caller::standing_in("svc")), &mut memory)
            .refusal()
            .map(|r| r.code),
        Some(Code::Forbidden)
    );

    // A deployment's matcher: root holds everything, nothing else does.
    struct Root;
    impl PermissionMatcher for Root {
        fn matches(&self, held: &[String], _required: &[String]) -> bool {
            held.iter().any(|p| p == "root")
        }
    }
    let rooted = superschematic_rules::Core::new()
        .with(Counter)
        .with_matcher(Root);
    assert!(rooted
        .drive(
            &spec,
            &add(Caller::new("sam", ["orders.count"])),
            &mut memory
        )
        .refusal()
        .is_some());
    assert!(rooted
        .drive(&spec, &add(Caller::new("rita", ["root"])), &mut memory)
        .changes()
        .is_some());
}

#[test]
fn parameters_are_checked_before_any_guard() {
    let core = core();
    let spec = TypeSpec::new("Order")
        .with(UseSpec::on_type("Freeze", json!({})))
        .with(UseSpec::on_type("Counter", json!({"max": 5})));
    let mut memory = Memory::default().with(
        "Order",
        "o1",
        row(json!({"title": "Desk", "frozen": true}), json!({}), 1),
    );
    let add = command(alice(), invoke("o1", "Counter", "add", json!({"by": 0})));
    assert_eq!(
        refused(core.drive(&spec, &add, &mut memory)).error_json(),
        json!({"class": "OperationParamsError", "code": "invalid_argument", "message": "operation add of behavior Counter: /by: must be a positive integer", "details": {"issues": [{"path": "/by", "message": "must be a positive integer"}]}})
    );
}

// ---- calls ----

#[test]
fn a_call_runs_the_called_operations_guards_and_merges_its_effects() {
    let core = core();
    let spec = TypeSpec::new("Order")
        .with(UseSpec::on_type("Counter", json!({"max": 5})))
        .with(UseSpec::on_type("Relay", json!({"target": "Counter"})));
    let mut memory = Memory::default().with("Order", "o1", order_at(1, 3));

    let bump = command(alice(), invoke("o1", "Relay", "bump", json!({"by": 2})));
    let changes = changed(core.drive(&spec, &bump, &mut memory));
    assert_eq!(changes.result, json!({"count": 3}));
    assert_eq!(changes.owned("Counter", "count"), Some(&json!(3)));
    assert_eq!(changes.events.len(), 1);
    assert_eq!(changes.events[0].use_id, "Counter");

    // Counter's guard runs for the call: the call is refused as Counter's.
    let over = command(alice(), invoke("o1", "Relay", "bump", json!({"by": 9})));
    let refusal = refused(core.drive(&spec, &over, &mut memory));
    assert_eq!(
        refusal.message,
        "behavior Counter vetoes add of Order o1: 1 and 9 pass max 5"
    );

    // A refused call leaves none of its effects, and the caller's stay.
    let try_over = command(alice(), invoke("o1", "Relay", "tryBump", json!({"by": 9})));
    let changes = changed(core.drive(&spec, &try_over, &mut memory));
    assert_eq!(changes.result, json!({"refused": "vetoed"}));
    assert_eq!(changes.owned("Counter", "count"), None);
    assert!(changes.sub_rows.is_empty());
    let kinds: Vec<&str> = changes.events.iter().map(|e| e.kind.as_str()).collect();
    assert_eq!(kinds, ["tried"]);

    // A read-only operation calls no operation that writes.
    let peek = command(alice(), invoke("o1", "Relay", "peekBump", json!({})));
    assert_eq!(
        refused(core.drive(&spec, &peek, &mut memory)).message,
        "behavior Relay: a read-only operation cannot call Counter.add, which writes"
    );
}

#[test]
fn calls_nest_at_most_sixteen_deep() {
    let core = core();
    let spec = TypeSpec::new("Order").with(UseSpec::on_type("Loop", json!({})));
    let mut memory = Memory::default().with("Order", "o1", row(json!({}), json!({}), 1));
    let spin = command(alice(), invoke("o1", "Loop", "spin", json!({})));
    let refusal = refused(core.drive(&spec, &spin, &mut memory));
    assert_eq!(refusal.code, Code::BehaviorError);
    assert_eq!(refusal.status, 500);
    assert_eq!(
        refusal.message,
        "behavior Loop: operation spin: calls nest more than 16 deep"
    );
}

// ---- two uses of one behavior ----

#[test]
fn two_uses_of_one_behavior_on_two_fields_keep_apart() {
    let core = core();
    let spec = TypeSpec::new("Post")
        .with(UseSpec::on_field("likes", "Counter", json!({"max": 3})))
        .with(UseSpec::on_field(
            "views",
            "Counter",
            json!({"max": 100, "start": 10}),
        ));

    let create = command(
        alice(),
        Action::Create {
            id: Some("p1".into()),
            own: object(json!({"title": "Hello"})),
            params: object(json!({"likes": {"start": 1}})),
        },
    );
    let changes = changed(core.drive(&spec, &create, &mut Memory::default()));
    let [RowWrite::Create {
        key, own, owned, ..
    }] = changes.rows.as_slice()
    else {
        panic!("a create");
    };
    assert_eq!(key.as_deref(), Some("p1"));
    assert_eq!(own, &object(json!({"title": "Hello"})));
    assert_eq!(
        owned["likes"],
        object(json!({"count": 1, "changedAt": NOW}))
    );
    assert_eq!(
        owned["views"],
        object(json!({"count": 10, "changedAt": NOW}))
    );

    // An add on views moves views alone; likes' guard leaves it be, though
    // likes is at its max.
    let mut memory = Memory::default().with(
        "Post",
        "p1",
        row(
            json!({"title": "Hello"}),
            json!({"likes": {"count": 3}, "views": {"count": 10}}),
            1,
        ),
    );
    let view = command(alice(), invoke("p1", "views", "add", json!({"by": 5})));
    let changes = changed(core.drive(&spec, &view, &mut memory));
    assert_eq!(changes.owned("views", "count"), Some(&json!(15)));
    assert_eq!(changes.owned("likes", "count"), None);

    let like = command(alice(), invoke("p1", "likes", "add", json!({"by": 1})));
    let refusal = refused(core.drive(&spec, &like, &mut memory));
    assert_eq!(
        refusal.message,
        "behavior Counter vetoes add of Post p1: 3 and 1 pass max 3"
    );
    assert_eq!(
        refusal.details.as_deref().and_then(|d| d.get("use")),
        Some(&json!("likes"))
    );
}

#[test]
fn an_own_field_named_as_a_field_anchor_is_its_behaviors_and_no_write_sets_it() {
    let core = core();
    let spec = TypeSpec::new("Post")
        .with(UseSpec::on_type("Freeze", json!({})))
        .with(UseSpec::on_field("likes", "Counter", json!({"max": 3})))
        .with(UseSpec::on_field("views", "Counter", json!({"max": 100})));
    let issue = |field: &str| json!({"path": field, "rule": "owned", "message": format!("{field} is behavior Counter's field: only its operations change it")});
    // A create that names one is refused, with every use's issues.
    let create = command(
        alice(),
        Action::Create {
            id: Some("p1".into()),
            own: object(json!({"likes": 3, "views": 9})),
            params: Map::new(),
        },
    );
    let refusal = refused(core.drive(&spec, &create, &mut Memory::default()));
    assert_eq!(refusal.code, Code::InvalidInstance);
    assert_eq!(
        refusal.details.as_deref().map(|d| d["issues"].clone()),
        Some(json!([
            issue("likes"),
            issue("views"),
            {"path": "title", "rule": "required", "message": "a title is required"}
        ]))
    );
    // So is an update that sets one or clears it.
    let mut memory = Memory::default().with(
        "Post",
        "p1",
        row(
            json!({"title": "Hello"}),
            json!({"likes": {"count": 1}, "views": {"count": 10}}),
            2,
        ),
    );
    for patch in [json!({"views": 50}), json!({"views": null})] {
        let update = command(
            alice(),
            Action::Update {
                key: "p1".into(),
                patch: object(patch),
                list_ops: BTreeMap::new(),
            },
        );
        let refusal = refused(core.drive(&spec, &update, &mut memory));
        assert_eq!(
            refusal.message,
            "Post: views: views is behavior Counter's field: only its operations change it"
        );
    }
    // A type anchor's fields sit apart from the own fields, which may take
    // any name.
    let typed = TypeSpec::new("Order")
        .with(UseSpec::on_type("Freeze", json!({})))
        .with(UseSpec::on_type("Counter", json!({"max": 3})));
    let named = command(
        alice(),
        Action::Create {
            id: Some("o1".into()),
            own: object(json!({"title": "Desk", "count": 7, "Counter": true})),
            params: Map::new(),
        },
    );
    let changes = changed(core.drive(&typed, &named, &mut Memory::default()));
    assert_eq!(changes.owned("Counter", "count"), Some(&json!(0)));
}

#[test]
fn a_behavior_that_declares_no_value_field_is_not_anchored_on_a_field() {
    let spec = TypeSpec::new("Order")
        .with(UseSpec::on_type("Counter", json!({"max": 3})))
        .with(UseSpec::on_field(
            "relay",
            "Relay",
            json!({"target": "Counter"}),
        ));
    let refusal = refused(
        core()
            .run(&spec, &command(alice(), Action::Define), &Answers::new())
            .outcome()
            .cloned()
            .unwrap(),
    );
    assert_eq!(
        refusal.details.as_deref().map(|d| d["issues"].clone()),
        Some(json!([
            {"use": "relay", "index": 1, "behavior": "Relay", "kind": "use", "path": "", "message": "type Order: behavior Relay declares no value field, so it cannot be anchored on field relay"}
        ]))
    );
}

// ---- other rows ----

fn picking() -> (TypeSpec, Memory) {
    let order = TypeSpec::new("Order").with(UseSpec::on_type("Picker", json!({})));
    let memory = Memory::default()
        .with_spec(TypeSpec::new("Item").with(UseSpec::on_type("Bin", json!({}))))
        .with(
            "Order",
            "o1",
            row(
                json!({"title": "Desk"}),
                json!({"Picker": {"picked": 0}}),
                3,
            ),
        )
        .with(
            "Item",
            "i1",
            row(json!({}), json!({"Bin": {"units": 4}}), 5),
        );
    (order, memory)
}

fn pick(operation: &str, params: Value) -> Command {
    command(alice(), invoke("o1", "Picker", operation, params)).with_request("r1")
}

#[test]
fn a_call_on_another_types_row_runs_its_rules_and_writes_both_rows() {
    let core = core();
    let (order, mut memory) = picking();
    let changes = changed(core.drive(
        &order,
        &pick("pick", json!({"bin": "i1", "by": 3})),
        &mut memory,
    ));
    // The row is read after its type's version, each once.
    assert_eq!(memory.log, ["row Order o1", "spec Item", "row Item i1"]);
    assert_eq!(changes.result, json!({"units": 1}));
    // Each row the command writes is held to the version it was read at.
    assert_eq!(
        changes.rows,
        [
            RowWrite::Update {
                whole: Vec::new(),
                type_name: "Order".into(),
                key: "o1".into(),
                expected_version: 3,
                own: Map::new(),
                owned: [("Picker".to_owned(), object(json!({"picked": 3})))]
                    .into_iter()
                    .collect(),
            },
            RowWrite::Update {
                whole: Vec::new(),
                type_name: "Item".into(),
                key: "i1".into(),
                expected_version: 5,
                own: Map::new(),
                owned: [("Bin".to_owned(), object(json!({"units": 1})))]
                    .into_iter()
                    .collect(),
            },
        ]
    );
    // The sub-table row, its key and the event are the item's, its
    // after-change hook having run.
    assert_eq!(changes.sub_rows.len(), 1);
    assert_eq!(changes.sub_rows[0].row, RowRef::new("Item", Some("i1")));
    assert_eq!(changes.sub_rows[0].key, "r1:Bin:take:1");
    assert_eq!(changes.events.len(), 1);
    assert_eq!(changes.events[0].row, RowRef::new("Item", Some("i1")));
    assert_eq!(
        changes.events[0].payload,
        json!({"operation": "take", "units": 1})
    );

    // The item's guard runs for the call, and refuses it as the item's.
    let over = refused(core.drive(
        &order,
        &pick("pick", json!({"bin": "i1", "by": 9})),
        &mut memory,
    ));
    assert_eq!(
        over.message,
        "behavior Bin vetoes take of Item i1: 4 on hand, 9 asked"
    );

    // A refused call leaves none of its effects, and the caller's stay.
    let tried = changed(core.drive(
        &order,
        &pick("tryPick", json!({"bin": "i1", "by": 9})),
        &mut memory,
    ));
    assert_eq!(tried.result, json!({"refused": "vetoed"}));
    assert_eq!(tried.rows.len(), 1);
    assert_eq!(tried.rows[0].row(), RowRef::new("Order", Some("o1")));
    assert!(tried.sub_rows.is_empty());
    let kinds: Vec<&str> = tried.events.iter().map(|e| e.kind.as_str()).collect();
    assert_eq!(kinds, ["tried"]);

    // A second call on the row sees the first's writes; the row is written
    // once, held to the version it was read at.
    let twice = changed(core.drive(
        &order,
        &pick("pickTwice", json!({"bin": "i1", "by": 2})),
        &mut memory,
    ));
    assert_eq!(twice.result, json!({"units": 0}));
    assert_eq!(twice.rows.len(), 2);
    assert_eq!(twice.rows[1].expected_version(), Some(5));
    assert_eq!(twice.rows[1].owned("Bin", "units"), Some(&json!(0)));
    let keys: Vec<&str> = twice.sub_rows.iter().map(|sub| sub.key.as_str()).collect();
    assert_eq!(keys, ["r1:Bin:take:1", "r1:Bin:take:2"]);
}

#[test]
fn a_call_on_another_row_is_held_to_what_it_reads_and_writes() {
    let core = core();
    let (order, mut memory) = picking();
    // A read-only call reads and writes no row.
    let peeked = changed(core.drive(&order, &pick("peek", json!({"bin": "i1"})), &mut memory));
    assert_eq!(peeked.result, json!({"units": 4}));
    assert!(peeked.rows.is_empty());
    // A read-only operation calls no operation that writes, on any row.
    assert_eq!(
        refused(core.drive(&order, &pick("peekTake", json!({"bin": "i1"})), &mut memory)).message,
        "behavior Picker: a read-only operation cannot call Bin.take of Item i1, which writes"
    );
    // A row or a type that does not exist is not found.
    for (params, message) in [
        (json!({"bin": "i9"}), "Item i9 does not exist"),
        (
            json!({"bin": "i1", "type": "Ghost"}),
            "type Ghost does not exist",
        ),
    ] {
        let refusal = refused(core.drive(&order, &pick("pick", params), &mut memory));
        assert_eq!(
            (refusal.code, refusal.message.as_str()),
            (Code::NotFound, message)
        );
    }
    // The called type's guards are told the calling use and its type.
    let mut wary = Memory::default()
        .with_spec(
            TypeSpec::new("Item").with(UseSpec::on_type("Bin", json!({"refuseFrom": "Order"}))),
        )
        .with("Order", "o1", row(json!({}), json!({}), 1))
        .with(
            "Item",
            "i1",
            row(json!({}), json!({"Bin": {"units": 4}}), 1),
        );
    assert_eq!(
        refused(core.drive(&order, &pick("pick", json!({"bin": "i1"})), &mut wary)).message,
        "behavior Bin vetoes take of Item i1: Order's Picker may not take"
    );
    // A behavior reads another type's config through its version.
    let config = changed(core.drive(&order, &pick("configOf", json!({"use": "Bin"})), &mut wary));
    assert_eq!(config.result, json!({"refuseFrom": "Order"}));
}

#[test]
fn a_create_of_another_types_row_runs_its_rules_and_joins_the_change_set() {
    let core = core();
    let (order, mut memory) = picking();
    let changes = changed(core.drive(
        &order,
        &pick("stock", json!({"bin": "i2", "units": 6})),
        &mut memory,
    ));
    assert_eq!(
        changes.rows,
        [
            RowWrite::Update {
                whole: Vec::new(),
                type_name: "Order".into(),
                key: "o1".into(),
                expected_version: 3,
                own: Map::new(),
                owned: BTreeMap::new(),
            },
            RowWrite::Create {
                type_name: "Item".into(),
                key: Some("i2".into()),
                own: object(json!({"title": "Bin i2"})),
                owned: [("Bin".to_owned(), object(json!({"units": 6})))]
                    .into_iter()
                    .collect(),
            },
        ]
    );
    // A row the run creates is the run's to call on: it stays a create.
    let stocked = changed(core.drive(
        &order,
        &pick("stockAndPick", json!({"bin": "i3", "units": 5, "by": 2})),
        &mut memory,
    ));
    assert_eq!(stocked.result, json!({"units": 3}));
    assert!(matches!(
        &stocked.rows[1],
        RowWrite::Create { key: Some(key), owned, .. } if key == "i3" && owned["Bin"]["units"] == json!(3)
    ));
    // A key the run reached already is a conflict.
    let again = refused(core.drive(
        &order,
        &pick("stock", json!({"bin": "i2", "again": true})),
        &mut memory,
    ));
    assert_eq!(
        (again.code, again.message.as_str()),
        (Code::Conflict, "Item i2 already exists")
    );
}

#[test]
fn a_key_a_behavior_makes_is_derived_from_the_request() {
    let core = core();
    let (order, mut memory) = picking();
    let noted = changed(core.drive(&order, &pick("note", json!({})), &mut memory));
    assert_eq!(
        noted.result,
        json!(["r1:Picker:note:1", "r1:Picker:note:2"])
    );
    // A run again makes the same keys.
    let again = changed(core.drive(&order, &pick("note", json!({})), &mut memory));
    assert_eq!(again.result, noted.result);
    // A command with no request id has none to derive from.
    let bare = command(alice(), invoke("o1", "Picker", "note", json!({})));
    let refusal = refused(core.drive(&order, &bare, &mut memory));
    assert_eq!(refusal.code, Code::BehaviorError);
    assert!(refusal
        .message
        .starts_with("behavior Picker: new_key: the command carries no request id"));
}

// ---- config changes ----

#[test]
fn a_config_change_reads_whether_rows_exist() {
    let core = core();
    let v1 = counter_spec(json!({"max": 10}));
    let v2 = counter_spec(json!({"max": 5}));
    let publish = command(
        alice(),
        Action::Publish {
            from: Some(v1.clone()),
        },
    );

    let mut answers = Answers::new();
    assert_eq!(
        core.run(&v2, &publish, &answers),
        Step::Read(vec![ReadRequest::has_rows("Order")])
    );
    answers.answer(ReadRequest::has_rows("Order"), Answer::HasRows(true));
    let Step::Done(outcome) = core.run(&v2, &publish, &answers) else {
        panic!("done");
    };
    let refusal = refused(outcome);
    assert_eq!(refusal.code, Code::IncompatibleChange);
    assert_eq!(
        refusal.details.as_deref().map(|d| d["changes"].clone()),
        Some(json!([{
            "path": "Order.behaviors.Counter",
            "message": "behavior Counter on type Order cannot change its config from {\"max\":10} to {\"max\":5}: a row may count up to 10, over the new max 5"
        }]))
    );

    // With no row, the max may shrink.
    let empty = Answers::new().with(ReadRequest::has_rows("Order"), Answer::HasRows(false));
    assert!(core
        .run(&v2, &publish, &empty)
        .outcome()
        .and_then(Outcome::changes)
        .is_some());

    // An identical config reads nothing; a first version checks nothing.
    let same = command(
        alice(),
        Action::Publish {
            from: Some(v1.clone()),
        },
    );
    assert!(matches!(
        core.run(&v1, &same, &Answers::new()),
        Step::Done(Outcome::Changed(_))
    ));
    let first = command(alice(), Action::Publish { from: None });
    assert!(matches!(
        core.run(&v2, &first, &Answers::new()),
        Step::Done(Outcome::Changed(_))
    ));

    // A use added to a type with rows asks its behavior; one without a
    // config_change refuses by default.
    let with_freeze = v1.clone().with(UseSpec::on_type("Freeze", json!({})));
    let added = core.run(&with_freeze, &publish, &answers);
    assert_eq!(
        added.outcome().and_then(Outcome::refusal).map(|r| r.message.as_str()),
        Some("type Order: behavior Freeze cannot be added to type Order, which has instances: it cannot be added to a schema that has instances")
    );
    let remove_freeze = command(
        alice(),
        Action::Publish {
            from: Some(with_freeze),
        },
    );
    let removed = core.run(&v1, &remove_freeze, &answers);
    assert_eq!(
        removed.outcome().and_then(Outcome::refusal).map(|r| r.message.as_str()),
        Some("type Order: behavior Freeze cannot be removed from type Order, which has instances: it cannot be removed from a schema that has instances")
    );
    // Counter allows its own removal, and refuses to join rows with no count.
    let bare = TypeSpec::new("Order");
    assert!(matches!(
        core.run(&bare, &publish, &answers),
        Step::Done(Outcome::Changed(_))
    ));
    let join = command(alice(), Action::Publish { from: Some(bare) });
    assert_eq!(
        core.run(&v1, &join, &answers)
            .outcome()
            .and_then(Outcome::refusal)
            .map(|r| r.message.as_str()),
        Some("type Order: behavior Counter cannot be added to type Order, which has instances: the rows that exist have no count")
    );
}

#[test]
fn a_config_change_names_the_fields_it_makes_stale() {
    let core = core();
    let stale = |use_id: &str| StaleUse {
        use_id: use_id.to_owned(),
        behavior: "Counter".to_owned(),
        fields: vec!["count".to_owned()],
    };
    let v1 = counter_spec(json!({"max": 10}));

    // An identical config is not asked, and a change its behavior calls
    // nothing stale for is left out.
    assert_eq!(core.config_stale(&v1, &v1), Ok(vec![]));
    let started = counter_spec(json!({"start": 1, "max": 10}));
    assert_eq!(core.config_stale(&started, &v1), Ok(vec![]));

    // A changed config and an added use are asked, each by its id, in the
    // type's order; a behavior with no answer of its own names nothing.
    assert_eq!(
        core.config_stale(&counter_spec(json!({"max": 5})), &v1),
        Ok(vec![stale("Counter")])
    );
    let wider = TypeSpec::new("Order")
        .with(UseSpec::on_field("likes", "Counter", json!({"max": 3})))
        .with(UseSpec::on_type("Freeze", json!({})))
        .with(UseSpec::on_type("Counter", json!({"max": 5})));
    assert_eq!(
        core.config_stale(&wider, &v1),
        Ok(vec![stale("likes"), stale("Counter")])
    );
    assert_eq!(
        serde_json::to_value(stale("likes")).unwrap(),
        json!({
            "use": "likes", "behavior": "Counter", "fields": ["count"]
        })
    );

    // A use whose id another behavior held is an added use, and so is one
    // whose published config its behavior no longer reads.
    let held = TypeSpec::new("Order").with(UseSpec::on_field("likes", "Freeze", json!({})));
    let likes =
        TypeSpec::new("Order").with(UseSpec::on_field("likes", "Counter", json!({"max": 3})));
    assert_eq!(core.config_stale(&likes, &held), Ok(vec![stale("likes")]));
    let unread = TypeSpec::new("Order").with(UseSpec::on_field("likes", "Counter", json!({})));
    assert_eq!(core.config_stale(&likes, &unread), Ok(vec![stale("likes")]));

    // A new version the define check refuses is refused so.
    let refusal = core
        .config_stale(&unread, &likes)
        .expect_err("a config with no max");
    assert_eq!(refusal.code, Code::InvalidSchema);
}

#[test]
fn a_field_uses_config_change_is_named_by_its_field() {
    let core = core();
    let v1 = TypeSpec::new("Post").with(UseSpec::on_field("likes", "Counter", json!({"max": 3})));
    let v2 = TypeSpec::new("Post").with(UseSpec::on_field("likes", "Counter", json!({"max": 2})));
    let publish = command(alice(), Action::Publish { from: Some(v1) });
    let answers = Answers::new().with(ReadRequest::has_rows("Post"), Answer::HasRows(true));
    let refusal = refused(
        core.run(&v2, &publish, &answers)
            .outcome()
            .cloned()
            .unwrap(),
    );
    assert_eq!(
        refusal
            .details
            .as_deref()
            .map(|d| d["changes"][0]["path"].clone()),
        Some(json!("Post.behaviors.likes"))
    );
    assert!(refusal.message.starts_with(
        "type Post: behavior Counter on field likes of type Post cannot change its config"
    ));
}

#[test]
fn a_publish_refusal_prints_each_config_with_its_members_sorted() {
    let core = core();
    // The host gives the members in an order of its own; the refusal reads
    // the same whatever the order, and a config given as {} and one not
    // given are one config.
    let v1 = TypeSpec::new("Post").with(UseSpec::on_field(
        "likes",
        "Counter",
        json!({"permission": "posts.like", "max": 3}),
    ));
    let v2 = TypeSpec::new("Post").with(UseSpec::on_field(
        "likes",
        "Counter",
        json!({"start": 0, "max": 2}),
    ));
    let publish = command(alice(), Action::Publish { from: Some(v1) });
    let answers = Answers::new().with(ReadRequest::has_rows("Post"), Answer::HasRows(true));
    let refusal = refused(
        core.run(&v2, &publish, &answers)
            .outcome()
            .cloned()
            .unwrap(),
    );
    assert_eq!(
        refusal.message,
        "type Post: behavior Counter on field likes of type Post cannot change its config from {\"max\":3,\"permission\":\"posts.like\"} to {\"max\":2,\"start\":0}: a row may count up to 3, over the new max 2"
    );
    let given = TypeSpec::new("Order").with(UseSpec::on_type("Freeze", json!({})));
    let bare = TypeSpec::new("Order").with(UseSpec::on_type("Freeze", None));
    let republish = command(alice(), Action::Publish { from: Some(given) });
    assert!(matches!(
        core.run(&bare, &republish, &answers),
        Step::Done(Outcome::Changed(_))
    ));
}

#[test]
fn a_source_that_cannot_answer_refuses_the_command() {
    // A source that does not take a kind of read, or whose read failed,
    // refuses with a refusal of its own; the run does not go on.
    struct Down;
    impl Source for Down {
        fn answer(&mut self, request: &ReadRequest) -> Result<Answer, Refusal> {
            Err(Refusal::internal(format!(
                "the database is down: {}",
                serde_json::to_string(request).unwrap()
            )))
        }
    }
    let refusal = refused(core().drive(
        &counter_spec(json!({"max": 3})),
        &command(alice(), Action::Delete { key: "o1".into() }),
        &mut Down,
    ));
    assert_eq!(refusal.code, Code::Internal);
    assert_eq!(
        refusal.error_json(),
        json!({"class": "Error", "message": "the database is down: {\"kind\":\"row\",\"type\":\"Order\",\"key\":\"o1\"}"})
    );

    // A lock the source cannot take refuses as it says.
    struct Contended(Memory);
    impl Source for Contended {
        fn answer(&mut self, request: &ReadRequest) -> Result<Answer, Refusal> {
            self.0.answer(request)
        }
        fn lock(&mut self, key: &LockKey) -> Result<(), Refusal> {
            Err(Refusal::new(
                Code::Busy,
                format!("{} is held", key.as_str()),
            ))
        }
    }
    let spec = TypeSpec::new("Order").with(UseSpec::on_type("Stock", json!({})));
    let take = command(alice(), invoke("o1", "Stock", "reserve", json!({})));
    let memory = Memory::default().with("Order", "o1", row(json!({}), json!({}), 1));
    let refusal = refused(core().drive(&spec, &take, &mut Contended(memory)));
    assert_eq!(refusal.code, Code::Busy);
}

#[test]
fn a_run_that_keeps_asking_is_an_internal_failure() {
    // Walk follows each row's `next` to the row it names, and a source
    // whose rows never end keeps it asking one read more each round.
    struct Walk;
    impl Behavior for Walk {
        type Config = ();
        fn declaration(&self) -> Declaration {
            Declaration::new("Walk").operation("walk", false)
        }
        fn parse_config(
            &self,
            _raw: &Value,
            _target: &ConfigTarget<'_>,
        ) -> Result<(), ConfigError> {
            Ok(())
        }
        fn operation(&self, cx: &Cx<'_, ()>, _name: &str, _params: &Value) -> Hook<Value> {
            let mut key = cx.key().unwrap_or_default().to_owned();
            loop {
                let Some(row) = cx.read_row(cx.type_name(), &key)? else {
                    return Ok(Value::from(key));
                };
                key = row
                    .own
                    .get("next")
                    .and_then(Value::as_str)
                    .unwrap_or_default()
                    .to_owned();
            }
        }
    }
    struct Endless;
    impl Source for Endless {
        fn answer(&mut self, request: &ReadRequest) -> Result<Answer, Refusal> {
            let ReadRequest::Row { key, .. } = request else {
                return Err(Refusal::internal("only rows"));
            };
            Ok(Answer::Row(Some(row(
                json!({"next": format!("{key}+")}),
                json!({}),
                1,
            ))))
        }
    }
    let core = superschematic_rules::Core::new().with(Walk);
    let spec = TypeSpec::new("Trail").with(UseSpec::on_type("Walk", None));
    let refusal = refused(core.drive(
        &spec,
        &command(alice(), invoke("t", "Walk", "walk", json!({}))),
        &mut Endless,
    ));
    assert_eq!(refusal.code, Code::Internal);
    assert_eq!(refusal.status, 500);
    assert_eq!(
        refusal.message,
        "walk of Trail: the run still asked for reads or locks after 256 rounds"
    );
}

// ---- define ----

#[test]
fn define_refuses_an_unknown_behavior_a_repeated_id_and_a_config_it_cannot_parse() {
    let core = core();
    let define = command(alice(), Action::Define);
    let good = counter_spec(json!({"max": 3}));
    assert_eq!(
        core.run(&good, &define, &Answers::new()),
        Step::Done(Outcome::Changed(Box::default()))
    );

    // The uses and the configs' shapes come first: while any is refused,
    // no config's rules are reported.
    let bad = TypeSpec::new("Order")
        .with(UseSpec::on_type("Counter", json!({"max": 3, "start": 4})))
        .with(UseSpec::on_type("Counter", json!({"max": 3})))
        .with(UseSpec::on_field("likes", "Nope", json!({})))
        .with(UseSpec::on_field("views", "Counter", json!({"max": "x"})))
        .with(UseSpec::on_type("Relay", json!({"target": "shares"})));
    let run = |spec: &TypeSpec| {
        refused(
            core.run(spec, &define, &Answers::new())
                .outcome()
                .cloned()
                .unwrap(),
        )
    };
    let refusal = run(&bad);
    assert_eq!(refusal.code, Code::InvalidSchema);
    assert_eq!(refusal.status, 422);
    assert_eq!(refusal.class, "SchemaDocumentError");
    assert_eq!(
        refusal.details.as_deref().map(|d| d["issues"].clone()),
        Some(json!([
            {"use": "Counter", "index": 1, "behavior": "Counter", "kind": "use", "path": "", "message": "type Order: two uses have the id Counter; a behavior is anchored on the type once, and each field carries one"},
            {"use": "likes", "index": 2, "behavior": "Nope", "kind": "use", "path": "", "message": "type Order: behavior Nope is not one this core runs (Counter, Relay, Freeze, Mirror, Stock, Loop, Bin, Picker, Ledger, Bell, Latch, Nudge, Fence, Witness, Proxy, Sweeper, Gate, Gauge, Dial, Count, Editor, Thread, Chat)"},
            {"use": "views", "index": 3, "behavior": "Counter", "kind": "schema", "path": "/config/max", "message": "must be integer"}
        ]))
    );
    assert_eq!(
        refusal.message,
        "type Order: two uses have the id Counter; a behavior is anchored on the type once, and each field carries one; type Order: behavior Nope is not one this core runs (Counter, Relay, Freeze, Mirror, Stock, Loop, Bin, Picker, Ledger, Bell, Latch, Nudge, Fence, Witness, Proxy, Sweeper, Gate, Gauge, Dial, Count, Editor, Thread, Chat); type Order: field views: behavior Counter config: /max: must be integer"
    );
    // With every shape sound, the rules.
    let rules = TypeSpec::new("Order")
        .with(UseSpec::on_type("Counter", json!({"max": 3, "start": 4})))
        .with(UseSpec::on_type("Relay", json!({"target": "shares"})));
    assert_eq!(
        run(&rules).details.as_deref().map(|d| d["issues"].clone()),
        Some(json!([
            {"use": "Counter", "index": 0, "behavior": "Counter", "kind": "rule", "path": "/config", "message": "type Order: behavior Counter config: start 4 is over max 3"},
            {"use": "Relay", "index": 1, "behavior": "Relay", "kind": "rule", "path": "/config", "message": "type Order: behavior Relay config: target shares is not a use of Order"}
        ]))
    );
    // A use that gives no config is checked as {}: one that needs a config
    // is refused at its entry, one that takes {} is not.
    let bare = TypeSpec::new("Order")
        .with(UseSpec::on_type("Freeze", None))
        .with(UseSpec::on_field("views", "Counter", None));
    let missing = run(&bare);
    assert_eq!(
        missing.details.as_deref().map(|d| d["issues"].clone()),
        Some(json!([
            {"use": "views", "index": 1, "behavior": "Counter", "kind": "schema", "path": "", "message": "must have required property 'config'"}
        ]))
    );
    assert_eq!(
        missing.message,
        "type Order: field views: behavior Counter: must have required property 'config'"
    );
    assert_eq!(
        missing.details.as_deref().unwrap()["issues"][0]["kind"],
        json!(ConfigIssueKind::Schema)
    );
    // Every command on such a type is refused so.
    let delete = command(alice(), Action::Delete { key: "o1".into() });
    assert_eq!(
        core.run(&bad, &delete, &Answers::new())
            .outcome()
            .and_then(Outcome::refusal)
            .map(|r| r.code),
        Some(Code::InvalidSchema)
    );
}

// ---- create, update, delete ----

#[test]
fn a_create_checks_its_params_validates_guards_and_initializes() {
    let core = core();
    let spec = TypeSpec::new("Order")
        .with(UseSpec::on_type("Freeze", json!({})))
        .with(UseSpec::on_type("Counter", json!({"max": 9, "start": 2})));
    let create = |own: Value, params: Value| {
        command(
            alice(),
            Action::Create {
                id: None,
                own: object(own),
                params: object(params),
            },
        )
    };

    let changes = changed(core.drive(
        &spec,
        &create(json!({"title": "Desk"}), json!({})),
        &mut Memory::default(),
    ));
    assert_eq!(
        changes.rows,
        [RowWrite::Create {
            type_name: "Order".into(),
            key: None,
            own: object(json!({"title": "Desk"})),
            owned: [(
                "Counter".to_owned(),
                object(json!({"count": 2, "changedAt": NOW}))
            )]
            .into_iter()
            .collect(),
        }]
    );
    assert_eq!(changes.result, Value::Null);
    assert_eq!(changes.events[0].kind, "create");
    // The row a create without an id makes is named with no key.
    assert_eq!(changes.events[0].row, RowRef::new("Order", None));
    assert_eq!(
        changes.events[0].payload,
        json!({"title": "Desk", "version": null})
    );

    let refusal = refused(core.drive(
        &spec,
        &create(
            json!({"title": "Desk"}),
            json!({"Counter": {"start": "x"}, "Stock": {}, "Freeze": {}}),
        ),
        &mut Memory::default(),
    ));
    // An entry for a use whose behavior takes no create parameters is
    // refused, {} included.
    assert_eq!(
        refusal.error_json(),
        json!({"class": "CreateParamsError", "code": "invalid_argument", "message": "create of Order: /Stock: Order has no behavior use Stock (its uses that take create parameters: Counter); /Freeze: behavior Freeze takes no create parameters; /Counter/start: must be an integer", "details": {"issues": [
            {"path": "/Stock", "message": "Order has no behavior use Stock (its uses that take create parameters: Counter)"},
            {"path": "/Freeze", "message": "behavior Freeze takes no create parameters"},
            {"path": "/Counter/start", "message": "must be an integer"}
        ]}})
    );

    let refusal = refused(core.drive(&spec, &create(json!({}), json!({})), &mut Memory::default()));
    assert_eq!(refusal.code, Code::InvalidInstance);
    assert_eq!(refusal.class, "InstanceValidationError");
    assert_eq!(
        refusal.details.as_deref().map(|d| d["issues"].clone()),
        Some(json!([{"path": "title", "rule": "required", "message": "a title is required"}]))
    );
}

#[test]
fn an_update_merges_its_patch_and_a_delete_is_held_to_the_version() {
    let core = core();
    let spec = TypeSpec::new("Order")
        .with(UseSpec::on_type("Freeze", json!({})))
        .with(UseSpec::on_type("Counter", json!({"max": 9})));
    let mut memory = Memory::default().with("Order", "o1", order_at(1, 4));

    let update = command(
        alice(),
        Action::Update {
            key: "o1".into(),
            patch: object(json!({"note": "fragile", "title": "Oak desk"})),
            list_ops: BTreeMap::new(),
        },
    );
    let changes = changed(core.drive(&spec, &update, &mut memory));
    assert_eq!(
        changes.rows,
        [RowWrite::Update {
            whole: Vec::new(),
            type_name: "Order".into(),
            key: "o1".into(),
            expected_version: 4,
            own: object(json!({"note": "fragile", "title": "Oak desk"})),
            owned: BTreeMap::new(),
        }]
    );
    // After-change hooks see the row after the patch.
    assert_eq!(changes.events.len(), 1);
    assert_eq!(changes.events[0].kind, "update");
    assert_eq!(
        changes.events[0].payload,
        json!({"title": "Oak desk", "version": 4})
    );

    // Validation sees the own fields after the patch.
    let blank = command(
        alice(),
        Action::Update {
            key: "o1".into(),
            patch: object(json!({"title": null})),
            list_ops: BTreeMap::new(),
        },
    );
    assert_eq!(
        refused(core.drive(&spec, &blank, &mut memory)).message,
        "Order: title: a title is required"
    );

    let delete = command(alice(), Action::Delete { key: "o1".into() });
    assert_eq!(
        changed(core.drive(&spec, &delete, &mut memory)).rows,
        [RowWrite::Delete {
            type_name: "Order".into(),
            key: "o1".into(),
            expected_version: 4,
            owned: BTreeMap::new(),
        }]
    );
}

#[test]
fn a_missing_row_use_or_operation_is_not_found() {
    let core = core();
    let spec = counter_spec(json!({"max": 9}));
    let mut memory = Memory::default().with("Order", "o1", order_at(1, 1));
    let cases = [
        (
            invoke("o9", "Counter", "add", json!({"by": 1})),
            "Order o9 does not exist",
        ),
        (
            invoke("o1", "Stock", "reserve", json!({})),
            "Order has no behavior use Stock (its uses: Counter)",
        ),
        (
            invoke("o1", "Counter", "ship", json!({})),
            "Order has no operation ship of Counter (its operations: add, peek, sneak)",
        ),
    ];
    for (action, message) in cases {
        let refusal = refused(core.drive(&spec, &command(alice(), action), &mut memory));
        assert_eq!((refusal.code, refusal.status), (Code::NotFound, 404));
        assert_eq!(refusal.message, message);
    }
}

// ---- deadlines and operations that read ----

#[test]
fn a_deadline_falls_due_with_its_payload() {
    let core = core();
    let spec = TypeSpec::new("Order").with(UseSpec::on_type("Stock", json!({})));
    let mut memory = Memory::default().with(
        "Order",
        "o1",
        row(json!({}), json!({"Stock": {"held": true}}), 5),
    );
    let due = command(
        alice(),
        Action::Deadline {
            key: "o1".into(),
            use_id: "Stock".into(),
            name: "expire".into(),
            at: NOW,
            payload: json!({"held": true}),
        },
    );
    let changes = changed(core.drive(&spec, &due, &mut memory));
    assert_eq!(changes.owned("Stock", "held"), Some(&json!(false)));
    assert_eq!(changes.events[0].kind, "expired");
    assert!(matches!(
        changes.rows.as_slice(),
        [RowWrite::Update {
            expected_version: 5,
            ..
        }]
    ));

    let release = command(alice(), invoke("o1", "Stock", "release", json!({})));
    assert_eq!(
        changed(core.drive(&spec, &release, &mut memory)).deadlines,
        [DeadlineChange::Clear {
            row: RowRef::new("Order", Some("o1")),
            use_id: "Stock".into(),
            name: "expire".into(),
        }]
    );
}

#[test]
fn a_read_only_operation_writes_no_row() {
    let core = core();
    let spec = counter_spec(json!({"max": 9}));
    let mut memory = Memory::default().with("Order", "o1", order_at(6, 1));
    let peek = command(alice(), invoke("o1", "Counter", "peek", json!({})));
    let changes = changed(core.drive(&spec, &peek, &mut memory));
    assert!(changes.rows.is_empty());
    assert_eq!(changes.result, json!({"count": 6}));

    let sneak = command(alice(), invoke("o1", "Counter", "sneak", json!({})));
    assert_eq!(
        refused(core.drive(&spec, &sneak, &mut memory)).message,
        "behavior Counter: set(count): a read-only operation writes nothing"
    );
}

// ---- sub-tables, unchanged and computed fields ----

fn ledger() -> (TypeSpec, Memory) {
    let spec = TypeSpec::new("Order").with(UseSpec::on_type("Ledger", json!({})));
    let memory = Memory::default()
        .with("Order", "o1", row(json!({"title": "Desk"}), json!({}), 3))
        .with_sub_rows(
            ["Order", "o1", "Ledger", "entries"],
            json!([{"key": "a", "values": {"amount": 1, "note": "first"}}]),
        );
    (spec, memory)
}

/// A use reads its own sub-table's rows of its row as the host read them,
/// with the run's own writes so far applied in order and in key order; a
/// row the run creates has none and reads no host; and a read of any row's
/// rows answers as the host read them.
#[test]
fn a_use_reads_its_sub_tables_rows_with_the_runs_writes() {
    let core = core();
    let (spec, mut memory) = ledger();
    // a exists and is updated; b is inserted, then updated, since the run
    // reads its own insert.
    let put = command(
        alice(),
        invoke(
            "o1",
            "Ledger",
            "put",
            json!({"names": ["b", "a", "b"], "amount": 5}),
        ),
    );
    let changes = changed(core.drive(&spec, &put, &mut memory));
    assert_eq!(
        changes.result,
        json!([
            {"key": "a", "values": {"amount": 5, "note": "first"}},
            {"key": "b", "values": {"amount": 5}}
        ])
    );
    let kinds: Vec<(&str, &str)> = changes
        .sub_rows
        .iter()
        .map(|write| {
            let kind = match write.change {
                SubRowChange::Insert { .. } => "insert",
                SubRowChange::Update { .. } => "update",
                _ => "other",
            };
            (write.key.as_str(), kind)
        })
        .collect();
    assert_eq!(kinds, [("b", "insert"), ("a", "update"), ("b", "update")]);
    assert_eq!(changes.deadlines.len(), 3);
    assert!(memory
        .log
        .contains(&"subRows Order o1 Ledger entries".to_owned()));

    // A delete removes, and a null value is no value.
    let drop = command(
        alice(),
        invoke("o1", "Ledger", "drop", json!({"name": "a"})),
    );
    assert_eq!(
        changed(core.drive(&spec, &drop, &mut memory)).result,
        json!([])
    );

    // A create's after-change hook reads its new row's rows, which are
    // none, from no host.
    memory.log.clear();
    let create = command(
        alice(),
        Action::Create {
            id: Some("o2".into()),
            own: Map::new(),
            params: Map::new(),
        },
    );
    let changes = changed(core.drive(&spec, &create, &mut memory));
    assert_eq!(
        changes.sub_rows[0].change,
        SubRowChange::Insert {
            values: object(json!({"amount": 0}))
        }
    );
    assert!(memory.log.is_empty(), "{:?}", memory.log);

    // A read-only operation reads them too.
    let rows = command(alice(), invoke("o1", "Ledger", "rows", json!({})));
    let changes = changed(core.drive(&spec, &rows, &mut memory));
    assert!(changes.rows.is_empty());
    assert_eq!(
        changes.result,
        json!([{"key": "a", "values": {"amount": 1, "note": "first"}}])
    );
    assert_eq!(
        serde_json::to_value(ReadRequest::sub_rows("Order", "o1", "Ledger", "entries")).unwrap(),
        json!({"kind": "subRows", "type": "Order", "key": "o1", "useId": "Ledger", "table": "entries"})
    );
}

/// The command's operation that says it writes nothing writes no row and
/// runs no after-change hook; a write beside it, before or after, is a
/// defect; and in a call it does nothing, so the command writes its row.
#[test]
fn unchanged_writes_nothing_and_runs_no_after_change_hook() {
    let core = core();
    let (spec, mut memory) = ledger();
    let run = |memory: &mut Memory, operation: &str| {
        let noop = command(alice(), invoke("o1", "Ledger", operation, json!({})));
        core.drive(&spec, &noop, memory)
    };
    let changes = changed(run(&mut memory, "noop"));
    assert!(changes.rows.is_empty());
    assert!(changes.events.is_empty() && changes.sub_rows.is_empty());
    assert_eq!(changes.result, json!({"changed": false}));
    assert_eq!(
        refused(run(&mut memory, "writeThenNoop")).message,
        "behavior Ledger: unchanged() and a write in one run: a write of sub-table entries"
    );
    assert_eq!(
        refused(run(&mut memory, "noopThenWrite")).message,
        "behavior Ledger: unchanged() and a write in one run: a write of sub-table entries"
    );
    // In a call it does nothing: the command writes its row, and its
    // after-change hook runs.
    let changes = changed(run(&mut memory, "callNoop"));
    assert!(matches!(
        changes.rows.as_slice(),
        [RowWrite::Update {
            expected_version: 3,
            ..
        }]
    ));
    assert_eq!(changes.events[0].kind, "changed");
}

// switch is a Switch type, Freeze's gate before Latch, and a row of it:
// frozen, so Freeze vetoes every write of it, its latch on.
fn switch() -> (TypeSpec, Memory) {
    let spec = TypeSpec::new("Switch")
        .with(UseSpec::on_type("Freeze", json!({})))
        .with(UseSpec::on_type("Latch", json!({})));
    let memory = Memory::default().with_spec(spec.clone()).with(
        "Switch",
        "s1",
        row(
            json!({"title": "Hall", "frozen": true}),
            json!({"Latch": {"state": "on"}}),
            4,
        ),
    );
    (spec, memory)
}

/// An operation its use settles answers before any guard is asked, Freeze's
/// before it in list order among them: the result is the settle's, the
/// change set writes no row, so the row's version does not move, and no
/// handler and no after-change hook runs. One it does not settle goes on to
/// the guards, which refuse it.
#[test]
fn settle_answers_an_operation_before_any_guard_and_writes_nothing() {
    let core = core();
    let (spec, mut memory) = switch();
    let set = |to: &str| command(alice(), invoke("s1", "Latch", "set", json!({ "to": to })));
    let changes = changed(core.drive(&spec, &set("on"), &mut memory));
    assert_eq!(changes.result, json!({"state": "on", "unchanged": true}));
    assert!(changes.rows.is_empty());
    assert!(changes.events.is_empty() && changes.sub_rows.is_empty());
    assert!(changes.deadlines.is_empty());
    assert_eq!(
        refused(core.drive(&spec, &set("off"), &mut memory)).message,
        "behavior Freeze vetoes set of Switch s1: it is frozen"
    );
    // On a row Freeze lets through, the set runs its handler and the row's
    // after-change hooks, Freeze's and Latch's.
    let mut thawed = Memory::default().with(
        "Switch",
        "s1",
        row(
            json!({"title": "Hall"}),
            json!({"Latch": {"state": "on"}}),
            4,
        ),
    );
    let moved = changed(core.drive(&spec, &set("off"), &mut thawed));
    assert_eq!(moved.result, json!({"state": "off"}));
    assert_eq!(moved.rows[0].expected_version(), Some(4));
    let kinds: Vec<&str> = moved.events.iter().map(|e| e.kind.as_str()).collect();
    assert_eq!(kinds, ["operation", "latched"]);
}

/// A use's settle may refuse its operation before any guard is asked: a
/// veto with its own code, which comes before the gate Freeze would put
/// first.
#[test]
fn settle_may_refuse_before_any_guard() {
    let core = core();
    let (spec, mut memory) = switch();
    let stale = command(
        alice(),
        invoke("s1", "Latch", "set", json!({"to": "off", "read": "off"})),
    );
    let refusal = refused(core.drive(&spec, &stale, &mut memory));
    assert_eq!(refusal.code, Code::Vetoed);
    assert_eq!(
        refusal.message,
        "behavior Latch vetoes set of Switch s1: it is on, not off"
    );
    assert_eq!(
        refusal.details.as_deref().and_then(|d| d.get("vetoCode")),
        Some(&json!("stale"))
    );
}

/// A call on another row that the called use settles writes nothing of
/// that row and runs none of its after-change hooks; the calling row's own
/// writes stay.
#[test]
fn a_settled_call_on_another_row_writes_nothing() {
    let core = core();
    let (_, memory) = switch();
    let spec = TypeSpec::new("Order").with(UseSpec::on_type("Nudge", json!({})));
    let mut memory = memory.with(
        "Order",
        "o1",
        row(json!({"title": "Desk"}), json!({"Nudge": {"nudges": 0}}), 2),
    );
    let nudge = |to: &str| {
        command(
            alice(),
            invoke("o1", "Nudge", "nudge", json!({"switch": "s1", "to": to})),
        )
    };
    let changes = changed(core.drive(&spec, &nudge("on"), &mut memory));
    assert_eq!(changes.result, json!({"state": "on", "unchanged": true}));
    assert_eq!(
        changes.rows,
        [RowWrite::Update {
            whole: Vec::new(),
            type_name: "Order".into(),
            key: "o1".into(),
            expected_version: 2,
            own: Map::new(),
            owned: [("Nudge".to_owned(), object(json!({"nudges": 1})))]
                .into_iter()
                .collect(),
        }]
    );
    assert!(changes.events.is_empty());
    // A call it does not settle meets the row's guards.
    assert_eq!(
        refused(core.drive(&spec, &nudge("off"), &mut memory)).message,
        "behavior Freeze vetoes set of Switch s1: it is frozen"
    );
}

/// A behavior whose declaration arms no deadlines arms and clears none.
#[test]
fn a_behavior_that_declares_no_deadlines_arms_none() {
    let core = core();
    let spec = TypeSpec::new("Order").with(UseSpec::on_type("Bell", json!({})));
    let mut memory = Memory::default().with("Order", "o1", row(json!({}), json!({}), 1));
    for (operation, call) in [("ring", "arm(ring)"), ("hush", "clear(ring)")] {
        let ring = command(alice(), invoke("o1", "Bell", operation, json!({})));
        assert_eq!(
            refused(core.drive(&spec, &ring, &mut memory)).error_json(),
            json!({"class": "BehaviorError", "message": format!("behavior Bell: {call}: it declares no deadlines (armsDeadlines)"), "details": {"behavior": "Bell"}})
        );
    }
}

/// A write of a row of a sub-table declared with fields names only its
/// fields, and not its key's, which the write names.
#[test]
fn a_sub_row_value_or_key_the_table_does_not_declare_is_a_defect() {
    let core = core();
    let (spec, mut memory) = ledger();
    let undeclared = command(alice(), invoke("o1", "Ledger", "undeclared", json!({})));
    assert_eq!(
        refused(core.drive(&spec, &undeclared, &mut memory)).message,
        "behavior Ledger: insert_row: entries has no field colour (its fields: amount, note)"
    );
    let keyed = command(alice(), invoke("o1", "Ledger", "keyed", json!({})));
    assert_eq!(
        refused(core.drive(&spec, &keyed, &mut memory)).message,
        "behavior Ledger: update_row: name is the row's key, which the write names"
    );
}

/// The fields a read of a row computes for a use come from its row and its
/// sub-tables' rows; a use the type does not have is not found, and a type
/// whose configs the core refuses is refused so.
#[test]
fn read_fields_computes_from_the_row_and_its_sub_tables() {
    let core = core();
    let (spec, _) = ledger();
    let mut tables = BTreeMap::new();
    tables.insert(
        "entries".to_owned(),
        serde_json::from_value::<Vec<SubRow>>(json!([
            {"key": "a", "values": {"amount": 1}},
            {"key": "b", "values": {"amount": 4}}
        ]))
        .unwrap(),
    );
    let desk = row(json!({"title": "Desk"}), json!({}), 1);
    assert_eq!(
        core.read_fields(&spec, "Ledger", &desk, &tables),
        Ok(object(json!({"total": 5, "title": "Desk"})))
    );
    // A behavior that computes nothing gives nothing.
    let counted = counter_spec(json!({"max": 9}));
    assert_eq!(
        core.read_fields(&counted, "Counter", &desk, &BTreeMap::new()),
        Ok(Map::new())
    );
    assert_eq!(
        core.read_fields(&spec, "Counter", &desk, &tables)
            .map_err(|refusal| refusal.message),
        Err("Order has no behavior use Counter (its uses: Ledger)".to_owned())
    );
    assert_eq!(
        core.read_fields(&counter_spec(json!({})), "Counter", &desk, &tables)
            .map_err(|refusal| refusal.code),
        Err(Code::InvalidSchema)
    );
}

// ---- defects ----

#[test]
fn a_veto_code_the_declaration_does_not_list_is_a_defect() {
    let core = core();
    let spec = TypeSpec::new("Order").with(UseSpec::on_type("Loop", json!({})));
    let mut memory = Memory::default().with("Order", "o1", row(json!({}), json!({}), 1));
    let veto = command(alice(), invoke("o1", "Loop", "spin", json!({"veto": true})));
    assert_eq!(
        refused(core.drive(&spec, &veto, &mut memory)).error_json(),
        json!({"class": "BehaviorError", "message": "behavior Loop: a veto's code \"not_listed\" is not one its declaration lists (undeclared_elsewhere)", "details": {"behavior": "Loop"}})
    );
}

#[test]
fn an_emit_of_a_declared_kind_lands_in_the_change_set_with_its_row_use_and_payload() {
    let core = core();
    let spec = counter_spec(json!({"max": 9}));
    let mut memory = Memory::default().with("Order", "o1", order_at(2, 3));
    let add = command(alice(), invoke("o1", "Counter", "add", json!({"by": 1})));
    let changes = changed(core.drive(&spec, &add, &mut memory));
    assert_eq!(
        changes.events,
        vec![OutboxEvent {
            row: RowRef::new("Order", Some("o1")),
            kind: "added".to_owned(),
            use_id: "Counter".to_owned(),
            payload: json!({"by": 1, "count": 3}),
        }]
    );
    assert_eq!(
        core.declaration("Counter")
            .map(|declared| declared.events.clone()),
        Some(vec!["added".to_owned()])
    );
}

// Blurt: emits whatever kind its operation names, and declares one.
struct Blurt;

impl Behavior for Blurt {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Blurt")
            .operation("say", true)
            .event("said")
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn operation(&self, cx: &Cx<'_, ()>, _name: &str, params: &Value) -> Hook<Value> {
        let kind = params
            .get("kind")
            .and_then(Value::as_str)
            .unwrap_or_default();
        cx.emit(kind, json!({}))?;
        Ok(Value::Null)
    }
}

#[test]
fn an_emit_of_a_kind_the_declaration_does_not_list_is_a_defect() {
    let core = superschematic_rules::Core::new().with(Blurt);
    let spec = TypeSpec::new("Order").with(UseSpec::on_type("Blurt", json!({})));
    let mut memory = Memory::default().with("Order", "o1", row(json!({}), json!({}), 1));
    let said = command(
        alice(),
        invoke("o1", "Blurt", "say", json!({"kind": "said"})),
    );
    assert_eq!(
        changed(core.drive(&spec, &said, &mut memory)).events[0].kind,
        "said"
    );
    let shouted = command(
        alice(),
        invoke("o1", "Blurt", "say", json!({"kind": "shouted"})),
    );
    assert_eq!(
        refused(core.drive(&spec, &shouted, &mut memory)).error_json(),
        json!({"class": "BehaviorError", "message": "behavior Blurt: emit(shouted): it declares no event shouted (its events: said)", "details": {"behavior": "Blurt"}})
    );
}

// Hush: declares no events, and its operation emits one.
struct Hush;

impl Behavior for Hush {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Hush").operation("note", true)
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn operation(&self, cx: &Cx<'_, ()>, _name: &str, _params: &Value) -> Hook<Value> {
        cx.emit("noted", json!({}))?;
        Ok(Value::Null)
    }
}

#[test]
fn a_declaration_without_events_emits_none() {
    let core = superschematic_rules::Core::new().with(Hush);
    let declared = core.declaration("Hush").expect("Hush");
    assert!(declared.events.is_empty());
    assert!(serde_json::to_value(declared)
        .expect("it writes")
        .get("events")
        .is_none());
    // An emit of any kind is the defect an undeclared one is.
    let spec = TypeSpec::new("Order").with(UseSpec::on_type("Hush", json!({})));
    let mut memory = Memory::default().with("Order", "o1", row(json!({}), json!({}), 1));
    let noting = command(alice(), invoke("o1", "Hush", "note", json!({})));
    assert_eq!(
        refused(core.drive(&spec, &noting, &mut memory)).error_json(),
        json!({"class": "BehaviorError", "message": "behavior Hush: emit(noted): it declares no event noted (its events: none)", "details": {"behavior": "Hush"}})
    );
}

#[test]
fn a_host_answer_of_another_kind_is_refused() {
    let core = core();
    let spec = counter_spec(json!({"max": 9}));
    let add = command(alice(), invoke("o1", "Counter", "add", json!({"by": 1})));
    let answers = Answers::new().with(ReadRequest::row("Order", "o1"), Answer::HasRows(true));
    let refusal = core
        .run(&spec, &add, &answers)
        .outcome()
        .and_then(Outcome::refusal)
        .cloned();
    assert_eq!(refusal.map(|r| r.code), Some(Code::InvalidArgument));
}

#[test]
fn steps_and_outcomes_read_as_json() {
    let core = core();
    let spec = counter_spec(json!({"max": 9}));
    let add = command(alice(), invoke("o1", "Counter", "add", json!({"by": 1})));
    assert_eq!(
        serde_json::to_value(core.run(&spec, &add, &Answers::new())).unwrap(),
        json!({"read": [{"kind": "row", "type": "Order", "key": "o1"}]})
    );
    let step: Step = serde_json::from_value(json!({"done": {"refused": {
        "code": "not_found", "status": 404, "class": "EngineError", "message": "Order o9 does not exist"
    }}}))
    .unwrap();
    assert_eq!(
        step.outcome().and_then(Outcome::refusal).map(|r| r.code),
        Some(Code::NotFound)
    );
}

#[test]
fn a_core_is_shared_across_threads() {
    fn shared<T: Send + Sync>() {}
    shared::<superschematic_rules::Core>();
    shared::<superschematic_rules::TypeSpec>();
    shared::<superschematic_rules::Step>();
}

// ---- the change command ----

// Echo hears its row's writes: it keeps the last write it heard and how
// many it has, and keeps nothing when its config says quiet. Its
// after-change hook keeps the kind of the last change it ran on.
struct Echo;

impl Behavior for Echo {
    type Config = bool;

    fn declaration(&self) -> Declaration {
        Declaration::new("Echo")
            .field("seen")
            .field("heard")
            .field("after")
            .hears_changes()
    }

    fn parse_config(&self, raw: &Value, _target: &ConfigTarget<'_>) -> Result<bool, ConfigError> {
        Ok(raw.get("quiet") == Some(&Value::Bool(true)))
    }

    fn heard(&self, cx: &Cx<'_, bool>, heard: &Heard<'_>) -> Hook<()> {
        let Heard::Own { change } = heard else {
            return Err(cx.defect("it listens to no other type"));
        };
        if *cx.config() {
            return Ok(());
        }
        let count = cx.get("heard").and_then(|v| v.as_i64()).unwrap_or(0);
        cx.set("seen", change.write.as_str())?;
        cx.set("heard", count + 1)
    }

    fn after_change(&self, cx: &Cx<'_, bool>, change: &Change<'_>) -> Hook<()> {
        if matches!(change, Change::Heard) {
            cx.set("after", change.kind())?;
        }
        Ok(())
    }
}

// Tally, on a parent, listens to its config's child type through the
// child's relation to it: a write of a child it hears counts the children
// that link to the parent now, a page at a time, and keeps the count and
// the key of the child heard.
struct Tally;

impl Behavior for Tally {
    type Config = (String, String, String);

    fn declaration(&self) -> Declaration {
        Declaration::new("Tally").field("children").field("last")
    }

    fn parse_config(
        &self,
        raw: &Value,
        _target: &ConfigTarget<'_>,
    ) -> Result<(String, String, String), ConfigError> {
        let text = |key: &str| raw.get(key).and_then(Value::as_str).unwrap_or_default();
        Ok((
            text("child").into(),
            text("link").into(),
            text("field").into(),
        ))
    }

    fn listens(&self, config: &(String, String, String)) -> Vec<Listen> {
        // Listed twice, heard once.
        vec![
            Listen::new(&config.0, &config.1),
            Listen::new(&config.0, &config.1),
        ]
    }

    fn heard(&self, cx: &Cx<'_, (String, String, String)>, heard: &Heard<'_>) -> Hook<()> {
        let Heard::Linked { key, .. } = heard else {
            return Ok(());
        };
        let (child, _, field) = cx.config();
        let parent = cx.key().unwrap_or_default().to_owned();
        let mut count = 0;
        let mut after: Option<String> = None;
        loop {
            let page = cx.read_linked(child, field, &parent, after.as_deref())?;
            count += page.rows.len();
            if !page.more {
                break;
            }
            after = page.rows.last().map(|row| row.key.clone());
        }
        cx.set("children", count)?;
        cx.set("last", *key)
    }
}

fn hearing_core() -> superschematic_rules::Core {
    superschematic_rules::Core::new().with(Echo).with(Tally)
}

// A child with Echo whose parentId holds a Parent's key; a Parent with
// Tally over the child's parent relation.
fn child_spec(echo: Value) -> TypeSpec {
    TypeSpec::new("Child")
        .with(UseSpec::on_type("Echo", echo))
        .with_field(FieldSpec::new("title", "string"))
        .with_field(FieldSpec::relation(
            "parentId", "string", "parent", "Parent",
        ))
}

fn parent_spec() -> TypeSpec {
    TypeSpec::new("Parent").with(UseSpec::on_type(
        "Tally",
        json!({"child": "Child", "link": "parent", "field": "parentId"}),
    ))
}

fn image(own: Value, owned: Value) -> RowImage {
    serde_json::from_value(json!({"own": own, "owned": owned})).expect("an image")
}

fn change(key: &str, change: RowChange) -> Command {
    command(
        Caller::new("worker", Vec::<String>::new()),
        Action::Change {
            key: key.into(),
            change,
        },
    )
}

fn update_of(before: Value, after: Value) -> RowChange {
    RowChange {
        write: WriteKind::Update,
        at: NOW,
        before: Some(image(before, json!({}))),
        after: Some(image(after, json!({}))),
        resume: None,
    }
}

/// A change command runs the row's uses that hear its writes, on the row as
/// it is now, and holds what they wrote to the version it read, with the
/// row's after-change hooks run for the change.
#[test]
fn a_change_runs_the_hearing_uses_on_the_row_as_it_is() {
    let mut memory = Memory::default().with(
        "Child",
        "c1",
        row(json!({"title": "c1"}), json!({"Echo": {"heard": 2}}), 7),
    );
    let outcome = hearing_core().drive(
        &child_spec(json!({})),
        &change(
            "c1",
            update_of(json!({"title": "c0"}), json!({"title": "c1"})),
        ),
        &mut memory,
    );
    let changes = changed(outcome);
    assert_eq!(
        changes.rows,
        vec![RowWrite::Update {
            whole: Vec::new(),
            type_name: "Child".into(),
            key: "c1".into(),
            expected_version: 7,
            own: Map::new(),
            owned: [(
                "Echo".to_owned(),
                object(json!({"seen": "update", "heard": 3, "after": "heard"}))
            )]
            .into_iter()
            .collect(),
        }]
    );
    assert_eq!(changes.result, Value::Null);
    // The row has no parent, so no listener is reached.
    assert_eq!(memory.log, ["row Child c1"]);
}

/// A change command whose hooks write nothing writes no row, so applying it
/// moves no version.
#[test]
fn a_change_that_writes_nothing_writes_no_row() {
    let mut memory =
        Memory::default().with("Child", "c1", row(json!({"title": "c1"}), json!({}), 1));
    let changes = changed(hearing_core().drive(
        &child_spec(json!({"quiet": true})),
        &change(
            "c1",
            update_of(json!({"title": "c0"}), json!({"title": "c1"})),
        ),
        &mut memory,
    ));
    assert!(changes.rows.is_empty());
    assert!(changes.sub_rows.is_empty() && changes.deadlines.is_empty());
}

/// A change of a row the host does not have runs no use of it and writes
/// Gone, which a host applies by taking the row's deadlines and, when no
/// row of the key is left, its sub-table rows.
#[test]
fn a_gone_row_writes_gone_and_runs_no_use_of_it() {
    let mut memory = Memory::default();
    let delete = RowChange {
        write: WriteKind::Delete,
        at: NOW,
        before: Some(image(json!({"title": "c1"}), json!({}))),
        after: None,
        resume: None,
    };
    let changes =
        changed(hearing_core().drive(&child_spec(json!({})), &change("c1", delete), &mut memory));
    assert_eq!(
        changes.rows,
        vec![RowWrite::Gone {
            type_name: "Child".into(),
            key: "c1".into(),
            keeps: Vec::new(),
        }]
    );
    assert_eq!(
        serde_json::to_value(&changes.rows[0]).unwrap(),
        json!({"kind": "gone", "type": "Child", "key": "c1"})
    );
}

/// A listener of another type is reached through the row's relation: on
/// the row the relation holds now, then the one it held after the write and
/// the one before it, each once; a target the host does not have is passed
/// over, and so is a type no spec names.
#[test]
fn a_listener_is_reached_by_the_row_now_after_and_before() {
    let parent = |key: &str| row(json!({"name": key}), json!({}), 1);
    let mut memory = Memory::default()
        .with_spec(parent_spec())
        .with(
            "Child",
            "c1",
            row(json!({"title": "c1", "parentId": "p3"}), json!({}), 4),
        )
        .with("Child", "c2", row(json!({"parentId": "p1"}), json!({}), 1))
        .with("Parent", "p1", parent("p1"))
        .with("Parent", "p3", parent("p3"));
    let changes = changed(hearing_core().drive(
        &child_spec(json!({"quiet": true})),
        &change(
            "c1",
            update_of(json!({"parentId": "p1"}), json!({"parentId": "p2"})),
        ),
        &mut memory,
    ));
    // p3 (now), p2 (after: gone, passed over), p1 (before), in that order.
    let written: Vec<(String, Value)> = changes
        .rows
        .iter()
        .map(|write| {
            (
                write.key().unwrap_or_default().to_owned(),
                write
                    .owned("Tally", "children")
                    .cloned()
                    .unwrap_or(Value::Null),
            )
        })
        .collect();
    assert_eq!(
        written,
        [("p3".to_owned(), json!(1)), ("p1".to_owned(), json!(1))]
    );
    for write in &changes.rows {
        assert_eq!(write.expected_version(), Some(1));
        assert_eq!(write.owned("Tally", "last"), Some(&json!("c1")));
    }
    assert!(memory.log.contains(&"row Parent p2".to_owned()));
    assert!(memory
        .log
        .contains(&"linked Child parentId p3 after -".to_owned()));

    // A parent type the host does not have is passed over.
    let mut memory =
        Memory::default().with("Child", "c1", row(json!({"parentId": "p1"}), json!({}), 1));
    let changes = changed(hearing_core().drive(
        &child_spec(json!({"quiet": true})),
        &change(
            "c1",
            update_of(json!({"parentId": "p1"}), json!({"parentId": "p1"})),
        ),
        &mut memory,
    ));
    assert!(changes.rows.is_empty());
    assert_eq!(memory.log, ["row Child c1", "spec Parent"]);
}

/// A listener reached from a row found gone hears it through the key its
/// relation held before the write.
#[test]
fn a_listener_hears_a_gone_row_through_the_key_it_held() {
    let mut memory = Memory::default()
        .with_spec(parent_spec())
        .with("Parent", "p1", row(json!({}), json!({}), 2))
        .with("Child", "c2", row(json!({"parentId": "p1"}), json!({}), 1));
    let delete = RowChange {
        write: WriteKind::Delete,
        at: NOW,
        before: Some(image(json!({"parentId": "p1"}), json!({}))),
        after: None,
        resume: None,
    };
    let changes =
        changed(hearing_core().drive(&child_spec(json!({})), &change("c1", delete), &mut memory));
    assert_eq!(changes.rows.len(), 2);
    assert!(matches!(&changes.rows[0], RowWrite::Gone { key, .. } if key == "c1"));
    assert_eq!(changes.rows[1].owned("Tally", "children"), Some(&json!(1)));
}

/// A linked read pages by key: a listener that reads every row linking to
/// its row asks for the page after the last key it got until no more
/// follow.
#[test]
fn a_linked_read_pages_by_key() {
    let mut memory = Memory::default().with_spec(parent_spec()).with(
        "Parent",
        "p1",
        row(json!({}), json!({}), 1),
    );
    for n in 0..=LINKED_PAGE {
        memory = memory.with(
            "Child",
            &format!("c{n:04}"),
            row(json!({"parentId": "p1"}), json!({}), 1),
        );
    }
    let changes = changed(hearing_core().drive(
        &child_spec(json!({"quiet": true})),
        &change(
            "c0000",
            update_of(json!({"parentId": "p1"}), json!({"parentId": "p1"})),
        ),
        &mut memory,
    ));
    assert_eq!(
        changes.rows[0].owned("Tally", "children"),
        Some(&json!(LINKED_PAGE + 1))
    );
    let linked: Vec<&String> = memory
        .log
        .iter()
        .filter(|line| line.starts_with("linked"))
        .collect();
    assert_eq!(
        linked,
        [
            "linked Child parentId p1 after -",
            &format!("linked Child parentId p1 after c{:04}", LINKED_PAGE - 1)
        ]
    );
}

/// What a type's uses listen to, each once, and a type whose configs the
/// define check refuses is refused so.
#[test]
fn listeners_are_each_uses_listens_once() {
    let core = hearing_core();
    assert_eq!(
        core.listeners(&parent_spec()).expect("its listeners"),
        [Listen::new("Child", "parent")]
    );
    assert!(core
        .listeners(&child_spec(json!({})))
        .expect("none")
        .is_empty());
    let refused = core
        .listeners(&TypeSpec::new("Parent").with(UseSpec::on_type("Nope", None)))
        .expect_err("refused");
    assert_eq!(refused.code, Code::InvalidSchema);
}

/// The change command, the linked read and Gone read and write as the JSON
/// every binding takes.
#[test]
fn the_change_command_reads_as_json() {
    let core = hearing_core();
    let command: Command = serde_json::from_value(json!({
        "caller": {"subject": "worker"}, "now": NOW,
        "action": {"kind": "change", "key": "c1", "change": {"write": "insert", "at": NOW, "after": {"own": {"parentId": "p1"}}}}
    }))
    .unwrap();
    assert_eq!(
        serde_json::to_value(core.run(&child_spec(json!({})), &command, &Answers::new())).unwrap(),
        json!({"read": [{"kind": "row", "type": "Child", "key": "c1"}]})
    );
    let answers = Answers::new()
        .with(ReadRequest::row("Child", "c1"), Answer::Row(None))
        .with(
            ReadRequest::spec("Parent"),
            Answer::Spec(Some(parent_spec())),
        )
        .with(
            ReadRequest::row("Parent", "p1"),
            Answer::Row(Some(Row::default())),
        );
    assert_eq!(
        serde_json::to_value(core.run(&child_spec(json!({})), &command, &answers)).unwrap(),
        json!({"read": [{"kind": "linked", "type": "Child", "field": "parentId", "key": "p1", "limit": 500}]})
    );
}

// ---- preconditions, holding reads, reads at a time and others' sub-rows ----

fn fenced() -> (TypeSpec, Memory) {
    let spec = TypeSpec::new("Order")
        .with(UseSpec::on_type("Fence", None))
        .with(UseSpec::on_type("Counter", json!({"max": 9})));
    let memory = Memory::default().with(
        "Order",
        "o1",
        row(
            json!({"title": "Desk"}),
            json!({"Fence": {"token": 2}, "Counter": {"count": 1}}),
            4,
        ),
    );
    (spec, memory)
}

fn presenting(action: Action, preconditions: Value) -> Command {
    command(alice(), action).with_preconditions(object(preconditions))
}

/// A command's preconditions are held to the type's uses before the row is
/// read (D104): an entry for a use the type lacks, for a use whose behavior
/// takes none, and one its behavior's check refuses are invalid_argument,
/// each issue under its entry, in the command's order.
#[test]
fn preconditions_are_checked_before_the_row_is_read() {
    let core = core();
    let (spec, mut memory) = fenced();
    let update = |key: &str| Action::Update {
        key: key.into(),
        patch: object(json!({"title": "Chair"})),
        list_ops: BTreeMap::new(),
    };
    let refusal = refused(core.drive(
        &spec,
        &presenting(
            update("o9"),
            json!({"Ghost": {"token": 1}, "Counter": {}, "Fence": {"token": "two"}}),
        ),
        &mut memory,
    ));
    assert_eq!(
        refusal.error_json(),
        json!({"class": "PreconditionsError", "code": "invalid_argument",
        "message": "preconditions of Order: /Ghost: Order has no behavior use Ghost (its uses that take preconditions: Fence); /Counter: behavior Counter takes no precondition; /Fence/token: must be integer",
        "details": {"issues": [
            {"path": "/Ghost", "message": "Order has no behavior use Ghost (its uses that take preconditions: Fence)"},
            {"path": "/Counter", "message": "behavior Counter takes no precondition"},
            {"path": "/Fence/token", "message": "must be integer"}
        ]}})
    );
    assert_eq!(refusal.status, 400);
    // The row was not read: o9 does not exist, and the refusal is the
    // preconditions'.
    assert!(memory.log.is_empty(), "{:?}", memory.log);
    // A delete and an operation are checked so too.
    for action in [
        Action::Delete { key: "o1".into() },
        invoke("o1", "Fence", "bump", json!({})),
    ] {
        let refusal = refused(core.drive(
            &spec,
            &presenting(action, json!({"Fence": []})),
            &mut memory,
        ));
        assert_eq!(
            refusal.message,
            "preconditions of Order: /Fence: must be object"
        );
    }
    // A type none of whose uses takes one names none.
    let plain = counter_spec(json!({"max": 9}));
    assert_eq!(
        refused(core.drive(
            &plain,
            &presenting(update("o1"), json!({"Fence": {"token": 1}})),
            &mut memory
        ))
        .message,
        "preconditions of Order: /Fence: Order has no behavior use Fence (its uses that take preconditions: none)"
    );
}

/// Only an update, a delete, a restore and an operation of a row present
/// preconditions: any other action that carries them is refused.
#[test]
fn only_a_rows_update_delete_or_operation_presents_preconditions() {
    let core = core();
    let (spec, mut memory) = fenced();
    for (action, kind) in [
        (
            Action::Create {
                id: Some("o2".into()),
                own: Map::new(),
                params: Map::new(),
            },
            "create",
        ),
        (
            Action::Deadline {
                key: "o1".into(),
                use_id: "Fence".into(),
                name: "x".into(),
                at: NOW,
                payload: Value::Null,
            },
            "deadline",
        ),
        (Action::Define, "define"),
        (Action::Publish { from: None }, "publish"),
    ] {
        let refusal = refused(core.drive(
            &spec,
            &presenting(action, json!({"Fence": {"token": 2}})),
            &mut memory,
        ));
        assert_eq!(refusal.class, "PreconditionsError");
        assert_eq!(
            refusal.message,
            format!("preconditions of Order: a {kind} takes no preconditions: an update, a delete, a restore or an operation of a row presents them")
        );
    }
}

/// A guard reads its use's entry of the command's preconditions when it is
/// asked about the command's own update, delete or operation, and none when
/// it is asked about a call its code makes.
#[test]
fn a_guard_reads_its_uses_precondition_of_the_commands_own_write() {
    let core = core();
    let (spec, mut memory) = fenced();
    // The current token goes through, and the bump moves it.
    let bump = invoke("o1", "Fence", "bump", json!({}));
    let changes = changed(core.drive(
        &spec,
        &presenting(bump.clone(), json!({"Fence": {"token": 2}})),
        &mut memory,
    ));
    assert_eq!(changes.result, json!({"token": 3}));
    // Another is stale, on an update, a delete and an operation alike.
    for action in [
        Action::Update {
            key: "o1".into(),
            patch: object(json!({"title": "Chair"})),
            list_ops: BTreeMap::new(),
        },
        Action::Delete { key: "o1".into() },
        bump.clone(),
    ] {
        let refusal = refused(core.drive(
            &spec,
            &presenting(action, json!({"Fence": {"token": 1}})),
            &mut memory,
        ));
        assert_eq!(
            refusal.details.as_deref().and_then(|d| d.get("vetoCode")),
            Some(&json!("stale"))
        );
        assert_eq!(
            refusal
                .details
                .as_deref()
                .and_then(|d| d.get("vetoDetails")),
            Some(&json!({"token": 1, "current": 2}))
        );
    }
    // A bump that presents nothing is vetoed by its own guard.
    assert_eq!(
        refused(core.drive(&spec, &command(alice(), bump), &mut memory)).message,
        "behavior Fence vetoes bump of Order o1: bump presents the token"
    );
    // relay's own guard reads the token, and the bump it calls presents
    // none: a request a behavior's code makes presents nothing.
    let relay = presenting(
        invoke("o1", "Fence", "relay", json!({})),
        json!({"Fence": {"token": 2}}),
    );
    assert_eq!(
        refused(core.drive(&spec, &relay, &mut memory)).message,
        "behavior Fence vetoes bump of Order o1: bump presents the token"
    );
    // The command's preconditions read as JSON.
    let read: Command = serde_json::from_value(json!({
        "caller": {"subject": "alice"}, "now": NOW,
        "action": {"kind": "operation", "key": "o1", "useId": "Fence", "operation": "bump", "params": {}},
        "preconditions": {"Fence": {"token": 2}}
    }))
    .unwrap();
    assert_eq!(
        changed(core.drive(&spec, &read, &mut memory)).result,
        json!({"token": 3})
    );
}

/// A read of the rows of a type whose use's owned field holds a value
/// answers them in key order, a page at a time, as a linked read does.
#[test]
fn a_holding_read_finds_the_rows_whose_owned_field_holds_a_value() {
    let core = core();
    let (spec, memory) = fenced();
    let mut memory = memory
        .with(
            "Order",
            "o2",
            row(json!({}), json!({"Fence": {"token": 7}}), 1),
        )
        .with(
            "Order",
            "o3",
            row(json!({}), json!({"Fence": {"token": 2}}), 1),
        );
    let holders = |params: Value| command(alice(), invoke("o1", "Fence", "holders", params));
    assert_eq!(
        changed(core.drive(&spec, &holders(json!({"token": 2})), &mut memory)).result,
        json!({"keys": ["o1", "o3"], "more": false})
    );
    assert_eq!(
        changed(core.drive(
            &spec,
            &holders(json!({"token": 2, "after": "o1"})),
            &mut memory
        ))
        .result,
        json!({"keys": ["o3"], "more": false})
    );
    assert!(memory
        .log
        .contains(&"holding Order Fence.token 2 after o1".to_owned()));
    assert_eq!(
        serde_json::to_value(core.run(&spec, &holders(json!({"token": 7})), &{
            let mut answers = Answers::new();
            answers.answer(
                ReadRequest::row("Order", "o1"),
                Answer::Row(Some(order_at(1, 1))),
            );
            answers
        }))
        .unwrap(),
        json!({"read": [{"kind": "holding", "type": "Order", "useId": "Fence", "field": "token", "value": 7, "limit": 500}]})
    );
}

/// A read at a time hands the behavior the time; one that computes nothing
/// at a time gives what read_fields gives.
#[test]
fn read_fields_at_reads_at_a_time() {
    let core = core();
    let (spec, _) = fenced();
    let desk = row(json!({"title": "Desk"}), json!({}), 1);
    assert_eq!(
        core.read_fields_at(&spec, "Fence", &desk, &BTreeMap::new(), 5_000),
        Ok(object(json!({"at": 5_000})))
    );
    assert_eq!(
        core.read_fields(&spec, "Fence", &desk, &BTreeMap::new()),
        Ok(Map::new())
    );
    let (ledger_spec, _) = ledger();
    assert_eq!(
        core.read_fields_at(&ledger_spec, "Ledger", &desk, &BTreeMap::new(), 5_000),
        Ok(object(json!({"total": 0, "title": "Desk"})))
    );
}

/// Another row's sub-table rows read as the run has them: the host's, with
/// a call_on's writes of them in the same run applied, and none for a row
/// the run deleted; a use or a table the type does not have is a defect.
#[test]
fn another_rows_sub_table_rows_read_as_the_run_has_them() {
    let core = core();
    let (spec, memory) = ledger();
    let mut memory = memory
        .with("Order", "o2", row(json!({}), json!({}), 1))
        .with_sub_rows(
            ["Order", "o2", "Ledger", "entries"],
            json!([{"key": "a", "values": {"amount": 9}}]),
        );
    let peer = |params: Value| command(alice(), invoke("o1", "Ledger", "peer", params));
    assert_eq!(
        changed(core.drive(&spec, &peer(json!({"key": "o2"})), &mut memory)).result,
        json!([
            {"key": "a", "values": {"amount": 9}},
            {"key": "z", "values": {"amount": 2}}
        ])
    );
    assert_eq!(
        refused(core.drive(
            &spec,
            &peer(json!({"key": "o2", "use": "Ghost"})),
            &mut memory
        ))
        .message,
        "behavior Ledger: sub_rows_of: Order has no behavior use Ghost (its uses: Ledger)"
    );
    assert_eq!(
        refused(core.drive(
            &spec,
            &peer(json!({"key": "o2", "table": "notes"})),
            &mut memory
        ))
        .message,
        "behavior Ledger: sub_rows_of: notes is not a sub-table Ledger declares (entries)"
    );
    // A row the run deleted has none.
    let delete = command(alice(), Action::Delete { key: "o1".into() });
    let changes = changed(core.drive(&spec, &delete, &mut memory));
    assert_eq!(changes.events[0].kind, "deleted");
    assert_eq!(changes.events[0].payload, json!([]));
}

fn witnessed() -> (TypeSpec, Memory) {
    let spec = TypeSpec::new("Order")
        .with(UseSpec::on_type("Proxy", None))
        .with(UseSpec::on_type("Witness", None));
    let memory = Memory::default().with("Order", "o1", row(json!({"title": "Desk"}), json!({}), 3));
    (spec, memory)
}

/// A call a behavior makes as the caller's own request (D104,
/// `Cx::call_as_caller`) is one each guard is told is so, and is presented
/// the use's entry of the command's preconditions, as the command's own
/// operation is; a plain call of the same operation is told neither and
/// presented nothing.
#[test]
fn a_call_as_the_caller_is_told_so_and_presented_the_commands_preconditions() {
    let core = core();
    let (spec, mut memory) = witnessed();
    let entry = json!({"Witness": {"token": 7}});
    let as_caller = presenting(invoke("o1", "Proxy", "asCaller", json!({})), entry.clone());
    assert_eq!(
        changed(core.drive(&spec, &as_caller, &mut memory)).result,
        json!({"asCaller": true, "fired": false, "caller": "Proxy", "precondition": {"token": 7}})
    );
    let plain = presenting(invoke("o1", "Proxy", "plain", json!({})), entry);
    assert_eq!(
        changed(core.drive(&spec, &plain, &mut memory)).result,
        json!({"asCaller": false, "fired": false, "caller": "Proxy", "precondition": null})
    );
    // A caller's own probe is a caller's request, presented its entry.
    let probe = presenting(
        invoke("o1", "Witness", "probe", json!({})),
        json!({"Witness": {"token": 7}}),
    );
    let refusal = refused(core.drive(&spec, &probe, &mut memory));
    assert_eq!(
        refusal
            .details
            .as_deref()
            .and_then(|d| d.get("vetoDetails")),
        Some(
            &json!({"asCaller": false, "fired": false, "caller": null, "precondition": {"token": 7}})
        )
    );
}

/// A deadline's handler's call as the caller's own request is the
/// worker's (`fired`) as every call a deadline's handler makes, and is told
/// it is the caller's too; a deadline presents no preconditions.
#[test]
fn a_deadlines_call_as_the_caller_is_fired_too() {
    let core = core();
    let (spec, mut memory) = witnessed();
    let due = command(
        alice(),
        Action::Deadline {
            key: "o1".into(),
            use_id: "Proxy".into(),
            name: "later".into(),
            at: NOW,
            payload: Value::Null,
        },
    );
    let changes = changed(core.drive(&spec, &due, &mut memory));
    assert_eq!(
        changes.owned("Proxy", "seen"),
        Some(&json!({"asCaller": true, "fired": true, "caller": "Proxy", "precondition": null}))
    );
}

// ---- an operation of the table as a whole (D104) ----

fn table_op(use_id: &str, operation: &str, params: Value) -> Action {
    Action::TableOperation {
        use_id: use_id.into(),
        operation: operation.into(),
        params,
    }
}

// swept is a type of three rows with a Counter, the table's Sweeper and the
// uses given before it.
fn swept(before: Vec<UseSpec>) -> (TypeSpec, Memory) {
    let mut spec = TypeSpec::new("Order");
    for entry in before {
        spec = spec.with(entry);
    }
    let spec = spec
        .with(UseSpec::on_type("Counter", json!({"max": 3})))
        .with(UseSpec::on_type("Sweeper", json!({})));
    let memory = Memory::default()
        .with("Order", "o1", order_at(0, 4))
        .with("Order", "o2", order_at(3, 7))
        .with("Order", "o3", order_at(1, 2))
        .with(
            "Other",
            "x1",
            row(json!({"title": "Elsewhere"}), json!({}), 1),
        );
    (spec, memory)
}

/// An operation of the table as a whole runs on no row: it reads no row by
/// its key, its handler sees no key and no fields, it reads the type's rows
/// across the table page by page, and a read-only one writes nothing.
#[test]
fn a_table_operation_runs_on_no_row_and_answers_its_result() {
    let core = core();
    let (spec, mut memory) = swept(Vec::new());
    for at in 0..LINKED_PAGE {
        memory = memory.with("Order", &format!("p{at:04}"), order_at(0, 1));
    }
    let changes = changed(core.drive(
        &spec,
        &command(alice(), table_op("Sweeper", "tally", json!({}))),
        &mut memory,
    ));
    assert!(changes.rows.is_empty());
    assert!(changes.events.is_empty());
    assert_eq!(changes.result["on"], json!(true));
    assert_eq!(changes.result["key"], Value::Null);
    // Its rows come a page at a time, the second after the first's last.
    assert_eq!(changes.result["pages"], json!(2));
    assert_eq!(
        changes.result["rows"].as_array().map(Vec::len),
        Some(LINKED_PAGE + 3)
    );
    assert_eq!(
        memory.log,
        [
            "rows Order {} [] after -",
            // o1, o2 and o3 come first by key.
            &format!("rows Order {{}} [] after p{:04}", LINKED_PAGE - 4)
        ]
    );
    // Equality over own fields is what the host is asked; a null asks for
    // no value.
    let (spec, mut memory) = swept(Vec::new());
    let memory = &mut memory;
    memory.rows.insert(
        ("Order".into(), "o4".into()),
        row(json!({"title": null}), json!({}), 1),
    );
    let titled = changed(core.drive(
        &spec,
        &command(
            alice(),
            table_op("Sweeper", "tally", json!({"equal": {"title": null}})),
        ),
        memory,
    ));
    assert_eq!(titled.result["rows"], json!([{"key": "o4", "answers": []}]));
    assert_eq!(memory.log, [r#"rows Order {"title":null} [] after -"#]);
}

/// A read across the table as the command's caller (#1260) is a request of
/// its own kind, which the host answers with the rows its caller may read,
/// page by page; the core applies no rule of its own to them. A host that
/// does not know the kind refuses the command.
#[test]
fn a_read_across_a_table_as_the_caller_answers_the_rows_the_host_keeps() {
    let core = core();
    let (spec, mut memory) = swept(Vec::new());
    for at in 0..LINKED_PAGE {
        memory = memory.with("Order", &format!("p{at:04}"), order_at(0, 1));
    }
    memory.hidden = vec!["o2".into(), "p0000".into()];
    let tally = |params: Value| command(alice(), table_op("Sweeper", "tally", params));
    let changes = changed(core.drive(&spec, &tally(json!({"asCaller": true})), &mut memory));
    let keys: Vec<&str> = changes.result["rows"]
        .as_array()
        .into_iter()
        .flatten()
        .filter_map(|row| row["key"].as_str())
        .collect();
    assert_eq!(keys.len(), LINKED_PAGE + 1);
    assert_eq!(keys[..3], ["o1", "o3", "p0001"]);
    // The first page is full without the rows the host left out.
    assert_eq!(
        memory.log,
        [
            "rows as caller Order {} [] after -",
            &format!("rows as caller Order {{}} [] after p{:04}", LINKED_PAGE - 2)
        ]
    );
    // The plain read of the same rows leaves none out.
    let changes = changed(core.drive(&spec, &tally(json!({})), &mut memory));
    assert_eq!(
        changes.result["rows"].as_array().map(Vec::len),
        Some(LINKED_PAGE + 3)
    );

    // A host written before the kind answers none of it.
    struct Before(Memory);
    impl Source for Before {
        fn answer(&mut self, request: &ReadRequest) -> Result<Answer, Refusal> {
            match request {
                ReadRequest::RowsAsCaller { .. } => {
                    Err(Refusal::internal("this host answers no read of this kind"))
                }
                known => self.0.answer(known),
            }
        }
    }
    let (spec, memory) = swept(Vec::new());
    let refusal = refused(core.drive(
        &spec,
        &tally(json!({"asCaller": true})),
        &mut Before(memory),
    ));
    assert_eq!(refusal.code, Code::Internal);
}

/// Every use's guard is asked about an operation of the table, in list
/// order, with no row; the first veto refuses it, naming the type alone,
/// and nothing runs.
#[test]
fn a_table_operations_guards_are_asked_in_list_order_with_no_row() {
    let core = core();
    let (spec, mut memory) = swept(vec![
        UseSpec::on_type("Freeze", None),
        UseSpec::on_type("Gate", json!({"frozen": true})),
    ]);
    let refusal = refused(core.drive(
        &spec,
        &command(alice(), table_op("Sweeper", "bump", json!({}))),
        &mut memory,
    ));
    assert_eq!(refusal.code, Code::Vetoed);
    assert_eq!(
        refusal.message,
        "behavior Gate vetoes bump of Order: the table is frozen (Sweeper.bump, writes true, key None, own 0)"
    );
    assert_eq!(
        refusal.details.as_deref().and_then(|d| d.get("action")),
        Some(&json!("bump"))
    );
    // The guards are asked before any row is read.
    assert!(memory.log.is_empty());
    // An open gate lets it through.
    let (spec, mut memory) = swept(vec![UseSpec::on_type("Gate", json!({}))]);
    changed(core.drive(
        &spec,
        &command(alice(), table_op("Sweeper", "tally", json!({}))),
        &mut memory,
    ));
}

/// An operation of the table writes rows only through their uses'
/// operations: each call's row is held to the version it was read at, its
/// hooks run, and a vetoed call is undone and passed over.
#[test]
fn a_table_operations_calls_on_rows_are_held_to_their_versions_and_run_their_hooks() {
    let core = core();
    let (spec, mut memory) = swept(vec![UseSpec::on_type("Freeze", None)]);
    let changes = changed(core.drive(
        &spec,
        &command(alice(), table_op("Sweeper", "bump", json!({}))).with_request("r1"),
        &mut memory,
    ));
    // o2 is at its max, so its add is vetoed and passed over.
    assert_eq!(changes.result, json!({"bumped": ["o1", "o3"]}));
    let written: Vec<(Option<&str>, Option<i64>)> = changes
        .rows
        .iter()
        .map(|write| (write.key(), write.expected_version()))
        .collect();
    assert_eq!(written, [(Some("o1"), Some(4)), (Some("o3"), Some(2))]);
    assert_eq!(changes.rows[1].owned("Counter", "count"), Some(&json!(2)));
    // Each row's own events, Counter's and the after-change hook's of
    // Freeze, which ran on the row and not on the table.
    let events: Vec<(String, &str)> = changes
        .events
        .iter()
        .map(|event| {
            (
                event.row.key.clone().unwrap_or_default(),
                event.kind.as_str(),
            )
        })
        .collect();
    assert_eq!(
        events,
        [
            ("o1".to_owned(), "added"),
            ("o1".to_owned(), "operation"),
            ("o3".to_owned(), "added"),
            ("o3".to_owned(), "operation"),
        ]
    );
    // A run whose calls write nothing writes no row.
    let mut empty = Memory::default();
    let nothing = changed(core.drive(
        &spec,
        &command(alice(), table_op("Sweeper", "bump", json!({}))),
        &mut empty,
    ));
    assert_eq!(nothing.result, json!({"bumped": []}));
    assert!(nothing.rows.is_empty() && nothing.sub_rows.is_empty() && nothing.events.is_empty());
}

/// A table operation has no row of its own: a write of its own state, and
/// a call on its row, is its defect; a read-only one calls no writing
/// operation on a row.
#[test]
fn a_table_operation_that_writes_its_own_state_is_a_defect() {
    let core = core();
    let (spec, mut memory) = swept(Vec::new());
    for (what, named) in [
        ("set", "set(swept)"),
        ("insert", "insert_row(notes)"),
        ("emit", "emit(swept)"),
        ("arm", "arm(later)"),
        ("clear", "clear(later)"),
        ("call", "call(Counter.peek)"),
    ] {
        let refusal = refused(core.drive(
            &spec,
            &command(
                alice(),
                table_op("Sweeper", "scribble", json!({ "what": what })),
            ),
            &mut memory,
        ));
        assert_eq!(refusal.code, Code::BehaviorError, "{what}");
        assert_eq!(
            refusal.message,
            format!("behavior Sweeper: {named}: a table operation runs on no row: it reaches rows through call_on and create_row")
        );
    }
    let refusal = refused(core.drive(
        &spec,
        &command(
            alice(),
            table_op("Sweeper", "scribble", json!({"what": "subRows"})),
        ),
        &mut memory,
    ));
    assert_eq!(
        refusal.message,
        "behavior Sweeper: sub_rows(notes): a table operation runs on no row"
    );
    let refusal = refused(core.drive(
        &spec,
        &command(alice(), table_op("Sweeper", "meddle", json!({}))),
        &mut memory,
    ));
    assert_eq!(
        refusal.message,
        "behavior Sweeper: a read-only operation cannot call Counter.add of Order o1, which writes"
    );
}

/// An operation of a row and one of the table are found apart, each
/// refusal listing the operations of its kind; a table operation takes no
/// preconditions.
#[test]
fn an_operation_and_a_table_operation_are_each_found_apart() {
    let core = core();
    let (spec, mut memory) = swept(Vec::new());
    let refusal = refused(core.drive(
        &spec,
        &command(alice(), invoke("o1", "Sweeper", "tally", json!({}))),
        &mut memory,
    ));
    assert_eq!(refusal.code, Code::NotFound);
    assert_eq!(
        refusal.message,
        "Order has no operation tally of Sweeper (its operations: poke)"
    );
    let refusal = refused(core.drive(
        &spec,
        &command(alice(), table_op("Sweeper", "poke", json!({}))),
        &mut memory,
    ));
    assert_eq!(
        refusal.message,
        "Order has no operation poke of Sweeper on the table as a whole (its operations on the table: tally, bump, scribble, meddle, seed)"
    );
    let refusal = refused(core.drive(
        &spec,
        &command(alice(), table_op("Counter", "add", json!({}))),
        &mut memory,
    ));
    assert_eq!(
        refusal.message,
        "Order has no operation add of Counter on the table as a whole (its operations on the table: none)"
    );
    let refusal = refused(core.drive(
        &spec,
        &command(alice(), table_op("Swept", "tally", json!({}))),
        &mut memory,
    ));
    assert_eq!(
        refusal.message,
        "Order has no behavior use Swept (its uses: Counter, Sweeper)"
    );
    let fenced = command(alice(), table_op("Sweeper", "tally", json!({})))
        .with_preconditions(object(json!({"Counter": {"token": 1}})));
    let refusal = refused(core.drive(&spec, &fenced, &mut memory));
    assert_eq!(refusal.class, "PreconditionsError");
    assert_eq!(
        refusal.message,
        "preconditions of Order: a tableOperation takes no preconditions: an update, a delete, a restore or an operation of a row presents them"
    );
}

/// A contract is asked of every use of the row's type that implements it,
/// in list order, each over the sub-tables the read across the table took
/// for it; a type with none answers none; an undeclared ask is the
/// asker's defect and an unanswered query the implementer's.
#[test]
fn a_contract_is_asked_of_each_implementer_in_list_order() {
    let core = core();
    let spec = TypeSpec::new("Tank")
        .with(UseSpec::on_type("Gauge", None))
        .with(UseSpec::on_type("Dial", None))
        .with(UseSpec::on_type("Sweeper", json!({})));
    let mut memory = Memory::default()
        .with(
            "Tank",
            "t1",
            row(json!({"title": "Big", "dial": 7}), json!({}), 1),
        )
        .with("Tank", "t2", row(json!({"title": "Small"}), json!({}), 1))
        .with_sub_rows(
            ["Tank", "t1", "Gauge", "readings"],
            json!([{"key": "a", "values": {"n": 2}}, {"key": "b", "values": {"n": 3}}]),
        );
    let changes = changed(core.drive(
        &spec,
        &command(alice(), table_op("Sweeper", "tally", json!({}))),
        &mut memory,
    ));
    assert_eq!(
        changes.result["rows"],
        json!([
            {"key": "t1", "answers": [["Gauge", {"level": 5, "title": "Big", "at": NOW}], ["Dial", {"dial": 7}]]},
            {"key": "t2", "answers": [["Gauge", {"level": 0, "title": "Small", "at": NOW}], ["Dial", {"dial": null}]]}
        ])
    );
    // The read took every sub-table each implementer declares, in order.
    assert_eq!(
        memory.log,
        [
            r#"rows Tank {} [{"useId":"Gauge","table":"readings"},{"useId":"Gauge","table":"spare"}] after -"#
        ]
    );
    // An undeclared contract is the asker's defect; a query an implementer
    // answers none to, the implementer's.
    let refusal = refused(core.drive(
        &spec,
        &command(
            alice(),
            table_op("Sweeper", "tally", json!({"contract": "Supply"})),
        ),
        &mut memory,
    ));
    assert_eq!(
        refusal.message,
        "behavior Sweeper: ask(Supply): it declares no contract Supply it asks (its contracts asked: Gauge)"
    );
    let refusal = refused(core.drive(
        &spec,
        &command(
            alice(),
            table_op("Sweeper", "tally", json!({"query": "depth"})),
        ),
        &mut memory,
    ));
    assert_eq!(
        refusal.message,
        "behavior Gauge: it implements contract Gauge and answers no query depth"
    );
    // A type with no implementer is asked nothing and answers none.
    let (spec, mut memory) = swept(Vec::new());
    let changes = changed(core.drive(
        &spec,
        &command(alice(), table_op("Sweeper", "tally", json!({}))),
        &mut memory,
    ));
    assert_eq!(
        changes.result["rows"][0],
        json!({"key": "o1", "answers": []})
    );
}

/// The uses of a type that implement a contract, and the sub-tables a read
/// across it takes for them, are found by their declarations; another
/// type's are read by its spec.
#[test]
fn a_types_implementers_are_found_by_their_declarations() {
    struct Finder;
    impl Behavior for Finder {
        type Config = ();
        fn declaration(&self) -> Declaration {
            Declaration::new("Finder").table_operation("find", false)
        }
        fn parse_config(
            &self,
            _raw: &Value,
            _target: &ConfigTarget<'_>,
        ) -> Result<(), ConfigError> {
            Ok(())
        }
        fn operation(&self, cx: &Cx<'_, ()>, _name: &str, params: &Value) -> Hook<Value> {
            let type_name = params["type"].as_str().unwrap_or_default();
            Ok(json!({
                "implementers": cx.implementers(type_name, "Gauge")?,
                "tables": cx.contract_tables(type_name, "Gauge")?,
            }))
        }
    }
    let core = core().with(Finder);
    let spec = TypeSpec::new("Order").with(UseSpec::on_type("Finder", None));
    let mut memory = Memory::default().with_spec(
        TypeSpec::new("Tank")
            .with(UseSpec::on_type("Dial", None))
            .with(UseSpec::on_type("Counter", json!({"max": 1})))
            .with(UseSpec::on_type("Gauge", None)),
    );
    let found = changed(core.drive(
        &spec,
        &command(alice(), table_op("Finder", "find", json!({"type": "Tank"}))),
        &mut memory,
    ));
    assert_eq!(
        found.result,
        json!({
            "implementers": ["Dial", "Gauge"],
            "tables": [{"useId": "Gauge", "table": "readings"}, {"useId": "Gauge", "table": "spare"}]
        })
    );
    let own = changed(core.drive(
        &spec,
        &command(
            alice(),
            table_op("Finder", "find", json!({"type": "Order"})),
        ),
        &mut memory,
    ));
    assert_eq!(own.result, json!({"implementers": [], "tables": []}));
    let _ = TableRef::new("Gauge", "readings");
}

/// An operation of the table creates a row through create_row, which runs
/// the new row's create as a caller's: its initializers and after-change
/// hooks, by a key derived from the request.
#[test]
fn a_table_operation_creates_a_row_as_a_caller_creates_one() {
    let core = core();
    let (spec, mut memory) = swept(vec![UseSpec::on_type("Freeze", None)]);
    let changes = changed(core.drive(
        &spec,
        &command(alice(), table_op("Sweeper", "seed", json!({}))).with_request("r7"),
        &mut memory,
    ));
    assert_eq!(changes.result, json!({"created": "r7:Sweeper:seed:1"}));
    assert_eq!(changes.rows.len(), 1);
    assert!(matches!(
        &changes.rows[0],
        RowWrite::Create { key: Some(key), .. } if key == "r7:Sweeper:seed:1"
    ));
    assert_eq!(changes.rows[0].owned("Counter", "count"), Some(&json!(0)));
    let kinds: Vec<&str> = changes.events.iter().map(|e| e.kind.as_str()).collect();
    assert_eq!(kinds, ["create"]);
}

// ---- a read of the fields a use computes through reads ----

// Tallier: counts the Items whose orderId holds the row's key at a read
// (D104's step 4).
struct Tallier;

fn items_of(view: &View<'_, ()>) -> Hook<usize> {
    let key = view.key().unwrap_or_default().to_owned();
    let mut after: Option<String> = None;
    let mut count = 0;
    loop {
        let page = view.read_linked("Item", "orderId", &key, after.as_deref())?;
        count += page.rows.len();
        if !page.more {
            return Ok(count);
        }
        after = page.rows.last().map(|row| row.key.clone());
    }
}

impl Behavior for Tallier {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Tallier").computed("items")
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn read_view(&self, view: &View<'_, ()>) -> Hook<Map<String, Value>> {
        let mut fields = Map::new();
        fields.insert("items".into(), json!(items_of(view)?));
        Ok(fields)
    }
}

/// A read runs each use's read_view on the row through the reads it asks,
/// by use id, a use that computes nothing left out, and writes nothing; a
/// key no row holds is not found, and a read takes no preconditions.
#[test]
fn a_read_computes_each_uses_fields_through_its_reads_and_writes_nothing() {
    let core = core().with(Tallier);
    let spec = TypeSpec::new("Order")
        .with(UseSpec::on_type("Counter", json!({"max": 10})))
        .with(UseSpec::on_type("Tallier", None));
    let item = |order: &str| row(json!({"orderId": order}), json!({}), 1);
    let mut memory = Memory::default()
        .with("Order", "o1", order_at(1, 3))
        .with("Item", "i1", item("o1"))
        .with("Item", "i2", item("o1"))
        .with("Item", "i3", item("o2"));
    let read = command(alice(), Action::Read { key: "o1".into() });
    let changes = changed(core.drive(&spec, &read, &mut memory));
    assert_eq!(changes.result, json!({"Tallier": {"items": 2}}));
    assert!(changes.rows.is_empty() && changes.sub_rows.is_empty());
    assert!(changes.events.is_empty() && changes.deadlines.is_empty());
    assert_eq!(
        memory.log,
        ["row Order o1", "linked Item orderId o1 after -"]
    );

    let missing = command(alice(), Action::Read { key: "o9".into() });
    assert_eq!(
        refused(core.drive(&spec, &missing, &mut memory)).code,
        Code::NotFound
    );
    let fenced = read.with_preconditions(object(json!({"Counter": {}})));
    assert_eq!(
        refused(core.drive(&spec, &fenced, &mut memory)).code,
        Code::InvalidArgument
    );
}

// Meter: computes at a read, from its row and its entries, a total and the
// read's time (read_fields_at), and through its reads a field that, with
// the config's override, replaces the total (#587).
struct Meter;

impl Behavior for Meter {
    type Config = Value;

    fn declaration(&self) -> Declaration {
        Declaration::new("Meter")
            .sub_table(TableDecl::new("entries", "name", ["amount"]))
            .computed("total")
            .computed("at")
    }

    fn parse_config(&self, raw: &Value, _target: &ConfigTarget<'_>) -> Result<Value, ConfigError> {
        Ok(raw.clone())
    }

    fn read_fields_at(
        &self,
        _config: &Value,
        row: &Row,
        tables: &BTreeMap<String, Vec<SubRow>>,
        now: i64,
    ) -> Map<String, Value> {
        let total: i64 = tables
            .get("entries")
            .into_iter()
            .flatten()
            .filter_map(|entry| entry.value("amount").and_then(Value::as_i64))
            .sum();
        object(json!({"total": total, "at": now, "title": row.own.get("title")}))
    }

    fn read_view(&self, view: &View<'_, Value>) -> Hook<Map<String, Value>> {
        if view.config().get("override") == Some(&Value::Bool(true)) {
            return Ok(object(json!({"total": -1})));
        }
        Ok(Map::new())
    }
}

#[test]
fn a_page_binding_is_only_for_reads_and_rechecks_the_next_spec() {
    let core = core();
    let spec = counter_spec(json!({"max": 10}));
    let bound = core.bind_reads(&spec).unwrap();
    let answers = Answers::new();
    let read = command(alice(), Action::Read { key: "o1".into() });
    assert_eq!(bound.run(&read, &answers), core.run(&spec, &read, &answers));
    let write = command(alice(), invoke("o1", "Counter", "add", json!({"by": 1})));
    let Step::Done(Outcome::Refused(refusal)) = bound.run(&write, &answers) else {
        panic!("a read binding ran a write");
    };
    assert_eq!(refusal.code, Code::InvalidArgument);
    let invalid = counter_spec(json!({"max": "bad"}));
    assert!(core.bind_reads(&invalid).is_err());
}

/// A read gives each use's fields computed from its row and its sub-tables
/// at the command's time (read_fields_at), reading its sub-tables through
/// the read exchange, beside the ones it computes through reads, which win
/// a field both give; a use whose declaration computes nothing reads no
/// sub-table (#587).
#[test]
fn a_read_gives_the_fields_a_use_computes_from_its_row_and_sub_tables() {
    let core = core().with(Meter);
    let spec = TypeSpec::new("Order")
        .with(UseSpec::on_type("Ledger", json!({})))
        .with(UseSpec::on_type("Meter", json!({})));
    let mut memory = Memory::default()
        .with("Order", "o1", row(json!({"title": "Desk"}), json!({}), 3))
        .with_sub_rows(
            ["Order", "o1", "Meter", "entries"],
            json!([
                {"key": "a", "values": {"amount": 2}},
                {"key": "b", "values": {"amount": 5}}
            ]),
        );
    let read = command(alice(), Action::Read { key: "o1".into() });
    let changes = changed(core.drive(&spec, &read, &mut memory));
    assert_eq!(
        changes.result,
        json!({"Meter": {"total": 7, "at": NOW, "title": "Desk"}})
    );
    assert!(changes.rows.is_empty() && changes.sub_rows.is_empty());
    assert_eq!(
        memory.log,
        ["row Order o1", "subRows Order o1 Meter entries"]
    );

    let overridden =
        TypeSpec::new("Order").with(UseSpec::on_type("Meter", json!({"override": true})));
    let changes = changed(core.drive(&overridden, &read, &mut memory));
    assert_eq!(
        changes.result,
        json!({"Meter": {"total": -1, "at": NOW, "title": "Desk"}})
    );
}

// Tries: keeps attempts in a sub-table, each at a time and of a kind, and
// reads the ones a condition names (#588): `since` those after a time,
// `record` one more and then those of its kind, `bad` a condition the
// table does not fit.
struct Tries;

impl Behavior for Tries {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Tries")
            .sub_table(TableDecl::new("attempts", "number", ["at", "kind"]))
            .operation("since", false)
            .operation("record", true)
            .operation("bad", false)
            .operation("count", false)
            .operation("recordCount", true)
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn operation(&self, cx: &Cx<'_, ()>, name: &str, params: &Value) -> Hook<Value> {
        let keys =
            |rows: Vec<SubRow>| json!(rows.into_iter().map(|row| row.key).collect::<Vec<_>>());
        match name {
            "since" => {
                let at = params.get("at").cloned().unwrap_or(Value::Null);
                let condition = Condition::new().test("at", "gt", at);
                Ok(keys(cx.sub_rows_where("attempts", &condition)?))
            }
            "count" => {
                let at = params.get("at").cloned().unwrap_or(Value::Null);
                let condition = Condition::new().test("at", "gt", at);
                Ok(json!([
                    cx.count_sub_rows("attempts")?,
                    cx.count_sub_rows_where("attempts", &condition)?
                ]))
            }
            "recordCount" => {
                cx.insert_row("attempts", "3", object(json!({"at": 30, "kind": "late"})))?;
                let condition = Condition::new().test("kind", "in", json!(["late"]));
                Ok(json!(cx.count_sub_rows_where("attempts", &condition)?))
            }
            "record" => {
                cx.insert_row("attempts", "3", object(json!({"at": 30, "kind": "late"})))?;
                let condition = Condition::new().test("kind", "in", json!(["late"]));
                Ok(keys(cx.sub_rows_where("attempts", &condition)?))
            }
            _ => {
                let condition = Condition::new().test("size", "eq", json!(1));
                Ok(keys(cx.sub_rows_where("attempts", &condition)?))
            }
        }
    }
}

/// A read of a sub-table's rows by a condition (#588) asks the host for the
/// rows that meet it, and the core keeps those alone whatever the host
/// answers; once the run has written the table's rows it asks for every
/// row and keeps the ones that meet it with its writes applied; and a
/// condition on a field the table does not declare is the behavior's
/// defect.
#[test]
fn a_sub_rows_read_by_a_condition_keeps_the_rows_that_meet_it() {
    let core = core().with(Tries);
    let spec = TypeSpec::new("Order").with(UseSpec::on_type("Tries", None));
    let memory = || {
        Memory::default()
            .with("Order", "o1", row(json!({}), json!({}), 1))
            .with_sub_rows(
                ["Order", "o1", "Tries", "attempts"],
                json!([
                    {"key": "1", "values": {"at": 10, "kind": "early"}},
                    {"key": "2", "values": {"at": 20}}
                ]),
            )
    };
    let invoke = |operation: &str, params: Value| {
        command(
            alice(),
            Action::Operation {
                key: "o1".into(),
                use_id: "Tries".into(),
                operation: operation.into(),
                params,
            },
        )
    };

    let mut held = memory();
    let changes = changed(core.drive(&spec, &invoke("since", json!({"at": 15})), &mut held));
    assert_eq!(changes.result, json!(["2"]));
    assert_eq!(
        held.log,
        [
            "row Order o1",
            r#"subRows Order o1 Tries attempts where {"at":{"gt":15}}"#
        ]
    );

    let mut held = memory();
    let changes = changed(core.drive(&spec, &invoke("record", json!({})), &mut held));
    assert_eq!(changes.result, json!(["3"]));
    assert_eq!(
        held.log,
        ["row Order o1", "subRows Order o1 Tries attempts"]
    );

    let mut held = memory();
    let refusal = refused(core.drive(&spec, &invoke("bad", json!({})), &mut held));
    assert_eq!(refusal.code, Code::BehaviorError);
    assert!(
        refusal
            .message
            .contains("sub_rows_where(attempts): size is not a field of the table"),
        "{}",
        refusal.message
    );
}

/// A count of a sub-table's rows (#587) asks the host for the number alone,
/// with the condition when given; once the run has written the table's rows
/// it reads them all and counts those that meet it with its writes applied,
/// as a sub_rows_where read does.
#[test]
fn a_count_of_sub_rows_asks_the_host_for_the_number_unless_the_run_wrote_the_table() {
    let core = core().with(Tries);
    let spec = TypeSpec::new("Order").with(UseSpec::on_type("Tries", None));
    let memory = || {
        Memory::default()
            .with("Order", "o1", row(json!({}), json!({}), 1))
            .with_sub_rows(
                ["Order", "o1", "Tries", "attempts"],
                json!([
                    {"key": "1", "values": {"at": 10, "kind": "early"}},
                    {"key": "2", "values": {"at": 20}}
                ]),
            )
    };
    let invoke = |operation: &str, params: Value| {
        command(
            alice(),
            Action::Operation {
                key: "o1".into(),
                use_id: "Tries".into(),
                operation: operation.into(),
                params,
            },
        )
    };

    let mut held = memory();
    let changes = changed(core.drive(&spec, &invoke("count", json!({"at": 15})), &mut held));
    assert_eq!(changes.result, json!([2, 1]));
    assert_eq!(
        held.log,
        [
            "row Order o1",
            "count Order o1 Tries attempts",
            r#"count Order o1 Tries attempts where {"at":{"gt":15}}"#
        ]
    );

    let mut held = memory();
    let changes = changed(core.drive(&spec, &invoke("recordCount", json!({})), &mut held));
    assert_eq!(changes.result, json!(1));
    assert_eq!(
        held.log,
        ["row Order o1", "subRows Order o1 Tries attempts"]
    );
}

/// A use's shared table (D103's step 4) is the type's table's as a whole: a
/// create reads its row of a key and inserts it when the table holds none,
/// or updates it held to the version it read. An operation of the table
/// reads it too. A shared table is no row's sub-table: reading or writing it
/// as one, a value it does not declare and an empty key are the behavior's
/// defects.
#[test]
fn a_shared_table_is_read_by_key_and_written_held_to_its_version() {
    let core = core();
    let spec = TypeSpec::new("Invoice")
        .with(UseSpec::on_type("Count", None))
        .with_field(FieldSpec::new("scope", "string"));
    let create = |key: &str, scope: &str| {
        command(
            alice(),
            Action::Create {
                id: Some(key.into()),
                own: object(json!({"scope": scope})),
                params: Map::new(),
            },
        )
    };
    let mut memory = Memory::default();
    let first = changed(core.drive(&spec, &create("i1", "c1"), &mut memory));
    assert_eq!(first.owned("Count", "number"), Some(&json!(1)));
    assert_eq!(
        serde_json::to_value(&first.shared_rows).unwrap(),
        json!([{"type": "Invoice", "useId": "Count", "table": "counts", "key": "c1",
                "change": {"kind": "insert", "values": {"last": 1}}}])
    );
    assert_eq!(memory.log, ["shared Invoice Count counts c1"]);
    // The table holds the scope's count at version 3: the next create takes
    // the number after it and updates it held to 3.
    let at = (
        "Invoice".to_owned(),
        "Count".to_owned(),
        "counts".to_owned(),
        "c1".to_owned(),
    );
    memory
        .shared
        .insert(at, SharedRow::new("c1", object(json!({"last": 7})), 3));
    let next = changed(core.drive(&spec, &create("i2", "c1"), &mut memory));
    assert_eq!(next.owned("Count", "number"), Some(&json!(8)));
    assert_eq!(
        next.shared_rows[0].change,
        SharedRowChange::Update {
            expected_version: 3,
            values: object(json!({"last": 8}))
        }
    );
    // A change set with no shared write writes no member of it.
    let plain = superschematic_rules::ChangeSet::default();
    assert!(serde_json::to_value(&plain)
        .unwrap()
        .get("sharedRows")
        .is_none());
    // An operation of the table as a whole reads the table too.
    let peeked = changed(core.drive(
        &spec,
        &command(alice(), table_op("Count", "peek", json!({}))),
        &mut memory,
    ));
    assert_eq!(peeked.result, json!({"counts": null}));
    // The defects.
    let mut memory = Memory::default().with(
        "Invoice",
        "i1",
        row(json!({"scope": "c1"}), json!({"Count": {"number": 1}}), 1),
    );
    for (tried, message) in [
        (
            "sub_rows",
            "sub_rows: counts is a shared table, read by key with shared_row",
        ),
        (
            "insert_row",
            "insert_row: counts is a shared table, written by insert_shared and update_shared",
        ),
        (
            "notes",
            "shared_row: notes is a sub-table of each row, not a shared table",
        ),
        (
            "field",
            "insert_shared: counts has no field first (its fields: last)",
        ),
        (
            "key",
            "insert_shared: a row of counts takes a key: a non-empty string",
        ),
    ] {
        let refusal = refused(core.drive(
            &spec,
            &command(
                alice(),
                invoke("i1", "Count", "probe", json!({"try": tried})),
            ),
            &mut memory,
        ));
        assert_eq!(refusal.code, Code::BehaviorError, "{tried}");
        assert!(
            refusal.message.ends_with(message),
            "{tried}: {}",
            refusal.message
        );
    }
    let declared = core.declaration("Count").expect("registered");
    assert_eq!(
        serde_json::to_value(&declared.tables).unwrap(),
        json!([
            {"name": "counts", "key": "scope", "fields": ["scope", "last"], "shared": true},
            {"name": "notes", "key": "at", "fields": ["at", "text"]}
        ])
    );
}

/// An operation's write of its row's own fields says where each changed
/// field came from (D73): the writing behavior, with the confidence an
/// attributed update gives, which its after-change hooks hear; a field it
/// leaves as it was is not among them, and an attribution of another shape
/// is a defect.
#[test]
fn an_operations_write_of_own_fields_is_attributed_to_its_behavior() {
    let core = core();
    let spec = TypeSpec::new("Page")
        .with(UseSpec::on_type("Editor", None))
        .with_field(FieldSpec::new("title", "string"))
        .with_field(FieldSpec::new("body", "string"));
    let page = || {
        Memory::default().with(
            "Page",
            "p1",
            row(json!({"title": "Old", "body": "b"}), json!({}), 4),
        )
    };
    let score = |params: Value| command(alice(), invoke("p1", "Editor", "score", params));
    let written = changed(core.drive(
        &spec,
        &score(json!({"title": "New", "confidence": 0.5})),
        &mut page(),
    ));
    assert_eq!(
        serde_json::to_value(&written.rows).unwrap()[0]["owned"]["Editor"]["from"],
        json!({"title": {"behavior": "Editor", "confidence": 0.5}})
    );
    // A plain update names the behavior alone.
    let retitled = changed(core.drive(
        &spec,
        &command(
            alice(),
            invoke("p1", "Editor", "retitle", json!({"title": "New"})),
        ),
        &mut page(),
    ));
    assert_eq!(
        serde_json::to_value(&retitled.rows).unwrap()[0]["owned"]["Editor"]["from"],
        json!({"title": {"behavior": "Editor"}})
    );
    // A patch that changes nothing attributes nothing.
    let unchanged = changed(core.drive(
        &spec,
        &score(json!({"title": "Old", "confidence": 0.5})),
        &mut page(),
    ));
    assert!(
        serde_json::to_value(&unchanged.rows).unwrap()[0]["owned"]["Editor"]
            .get("from")
            .is_none()
    );
    for (attribution, ends) in [
        (
            json!({"body": {}}),
            "update_attributed() attributes body, which its patch does not write",
        ),
        (
            json!({"title": {"confidence": 2}}),
            "update_attributed()'s confidence for title is a number from 0 to 1",
        ),
        (
            json!({"title": {"source": "x"}}),
            "update_attributed()'s attribution of title has source; it takes confidence",
        ),
        (
            json!([]),
            "update_attributed()'s attribution is an object of entries by own field",
        ),
    ] {
        let defect = refused(core.drive(
            &spec,
            &score(json!({"title": "New", "as": attribution})),
            &mut page(),
        ));
        assert_eq!(defect.code, Code::BehaviorError);
        assert!(defect.message.ends_with(ends), "{}", defect.message);
    }
}

#[test]
fn an_operation_writes_its_rows_own_fields_through_an_updates_rules() {
    let core = core();
    let spec = TypeSpec::new("Page")
        .with(UseSpec::on_type("Editor", None))
        .with_field(FieldSpec::new("title", "string"))
        .with_field(FieldSpec::new("body", "string"));
    let page = || {
        Memory::default().with(
            "Page",
            "p1",
            row(json!({"title": "Old", "body": "b"}), json!({}), 4),
        )
    };
    let retitle = |params: Value| {
        command(alice(), invoke("p1", "Editor", "retitle", params))
            .with_preconditions(object(json!({"Editor": {"at": 4}})))
    };
    // The patch is the row's write, each field it names at its value after
    // it, and the after-change hook hears the fields as they were.
    let written = changed(core.drive(
        &spec,
        &retitle(json!({"title": "New", "body": null})),
        &mut page(),
    ));
    assert_eq!(written.result, json!(true));
    assert_eq!(
        serde_json::to_value(&written.rows).unwrap(),
        json!([{"kind": "update", "type": "Page", "key": "p1", "expectedVersion": 4,
                "own": {"title": "New", "body": null}, "owned": {"Editor": {"heard": "Old",
                "from": {"title": {"behavior": "Editor"}, "body": {"behavior": "Editor"}}}}}])
    );
    // A patch that changes nothing writes no own field and asks no guard,
    // and the operation's change hears no fields before it.
    let unchanged = changed(core.drive(&spec, &retitle(json!({"title": "Old"})), &mut page()));
    assert_eq!(unchanged.result, json!(false));
    assert_eq!(
        serde_json::to_value(&unchanged.rows).unwrap(),
        json!([{"kind": "update", "type": "Page", "key": "p1", "expectedVersion": 4,
                "own": {}, "owned": {"Editor": {"heard": "none"}}}])
    );
    // The patch meets the update's validation, and every guard, which is
    // handed no precondition, since the command's are the operation's, and
    // reads the command's own beside it.
    let invalid = refused(core.drive(&spec, &retitle(json!({"title": "bad"})), &mut page()));
    assert_eq!(invalid.code, Code::InvalidInstance);
    assert_eq!(
        invalid.details.map(|details| Value::Object(*details)),
        Some(
            json!({"issues": [{"path": "title", "rule": "bad", "message": "title may not be bad"}]})
        )
    );
    let vetoed = refused(core.drive(&spec, &retitle(json!({"title": "held"})), &mut page()));
    assert_eq!(vetoed.code, Code::Vetoed);
    assert_eq!(
        vetoed.message,
        "behavior Editor vetoes update of Page p1: held (precondition None, the command's {\"at\":4})"
    );
    // A read-only operation, and a hook that is no operation's handler,
    // write no own field.
    let read_only = refused(core.drive(
        &spec,
        &command(
            alice(),
            invoke("p1", "Editor", "peek", json!({"title": "New"})),
        ),
        &mut page(),
    ));
    assert_eq!(read_only.code, Code::BehaviorError);
    assert!(
        read_only
            .message
            .ends_with("update(): a read-only operation writes nothing"),
        "{}",
        read_only.message
    );
    let hook = refused(core.drive(
        &spec,
        &command(
            alice(),
            Action::Create {
                id: Some("p2".into()),
                own: object(json!({"title": "init"})),
                params: Map::new(),
            },
        ),
        &mut page(),
    ));
    assert_eq!(hook.code, Code::BehaviorError);
    assert!(
        hook.message.ends_with(
            "update() is an operation's: an initializer, a deadline and an after-change hook write the use's own state alone"
        ),
        "{}",
        hook.message
    );
}

// ---- an operation beside its row ----

/// An operation beside its row (D77's primitive 1) asks its own use's
/// guard alone, writes no row and runs no after-change hook, so a guard
/// that vetoes every write of the row (Freeze's) neither refuses it nor
/// hears it; its change set holds its sub-table and shared-table rows. It
/// takes its own use's precondition and no other's, and a write of an owned
/// field or of another row from it is a defect.
#[test]
fn an_operation_beside_its_row_writes_its_own_tables_alone() {
    let core = core();
    let spec = TypeSpec::new("Order")
        .with(UseSpec::on_type("Freeze", json!({})))
        .with(UseSpec::on_type("Fence", json!({})))
        .with(UseSpec::on_type("Thread", json!({})));
    let frozen = row(
        json!({"title": "Desk", "frozen": true}),
        json!({"Fence": {"token": 3}}),
        7,
    );
    let mut memory = Memory::default().with("Order", "o1", frozen);
    let jot = |text: &str| {
        command(
            alice(),
            invoke("o1", "Thread", "jot", json!({ "text": text })),
        )
    };
    let changes = changed(core.drive(&spec, &jot("hi"), &mut memory));
    assert!(changes.rows.is_empty(), "no row write: {:?}", changes.rows);
    assert!(changes.events.is_empty(), "no after-change hook ran");
    assert_eq!(changes.result, json!({"note": "001"}));
    assert_eq!(
        serde_json::to_value(&changes.sub_rows).unwrap(),
        json!([{"row": {"type": "Order", "key": "o1"}, "useId": "Thread", "table": "notes", "key": "001", "change": {"kind": "insert", "values": {"text": "hi"}}}])
    );
    assert_eq!(
        serde_json::to_value(&changes.shared_rows).unwrap(),
        json!([{"type": "Order", "useId": "Thread", "table": "counts", "key": "o1", "change": {"kind": "insert", "values": {"notes": 1}}}])
    );

    // Its own use's guard is asked.
    let refusal = refused(core.drive(&spec, &jot("no"), &mut memory));
    assert_eq!(
        refusal.message,
        "behavior Thread vetoes jot of Order o1: it says no"
    );

    // Another use's precondition is refused before the row is read; its
    // own use's reaches its guard.
    let fenced = jot("hi").with_preconditions(object(json!({"Fence": {"token": 3}})));
    let refusal = refused(core.drive(&spec, &fenced, &mut memory));
    assert_eq!(
        refusal.error_json(),
        json!({"class": "PreconditionsError", "code": "invalid_argument", "message": "preconditions of Order: /Fence: operation jot of behavior Thread is beside the instance (D77) and asks only its own behavior's guard, so it takes no precondition for behavior Fence", "details": {"issues": [{"path": "/Fence", "message": "operation jot of behavior Thread is beside the instance (D77) and asks only its own behavior's guard, so it takes no precondition for behavior Fence"}]}})
    );
    let own = jot("hi").with_preconditions(object(json!({"Thread": {"x": 1}})));
    let refusal = refused(core.drive(&spec, &own, &mut memory));
    assert_eq!(
        refusal.message,
        "behavior Thread vetoes jot of Order o1: presented {\"x\":1}"
    );

    // A write of an owned field, or of another row, is a defect.
    for (operation, made) in [("stamp", "set(stamped)"), ("move", "set(token)")] {
        let call = command(alice(), invoke("o1", "Thread", operation, json!({})));
        let refusal = refused(core.drive(&spec, &call, &mut memory));
        assert_eq!(refusal.code, Code::BehaviorError, "{operation}");
        assert_eq!(
            refusal.message,
            format!("behavior Thread: operation {operation} writes beside its row, its use's own tables alone, and made {made}"),
            "{operation}"
        );
    }

    // A read-only operation is asked of every guard, as any read is.
    let peek = command(alice(), invoke("o1", "Thread", "peek", json!({})));
    let refusal = refused(core.drive(&spec, &peek, &mut memory));
    assert_eq!(
        refusal.message,
        "behavior Freeze vetoes peek of Order o1: it is frozen"
    );
}

// Press: prints of the row (#1360), each a new row its `print` makes and then
// counts up through the row's Counter; the other operations each ask, beside
// the print, for a write no operation that creates rows makes.
struct Press;

impl Behavior for Press {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Press")
            .field("printed")
            .creating_operation("print")
            .creating_operation("stamp")
            .creating_operation("patch")
            .creating_operation("patchOther")
            .creating_operation("count")
            .creating_operation("countOther")
            .beside_operation("quiet")
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn operation(&self, cx: &Cx<'_, ()>, name: &str, _params: &Value) -> Hook<Value> {
        cx.create_row("Order", "p1", &cx.own(), &Map::new())?;
        let one = json!({"by": 1});
        match name {
            "print" => {
                cx.call_on("Order", "p1", "Counter", "add", &one)?;
                cx.update_on("Order", "p1", &json!({"title": "Print"}))?;
            }
            "stamp" => cx.set("printed", true)?,
            "patch" => {
                cx.update(&json!({"title": "Pressed"}))?;
            }
            "patchOther" => {
                cx.update_on("Order", "o2", &json!({"title": "Pressed"}))?;
            }
            "count" => {
                cx.call("Counter", "add", &one)?;
            }
            "countOther" => {
                cx.call_on("Order", "o2", "Counter", "add", &one)?;
            }
            _ => {}
        }
        Ok(Value::Null)
    }
}

/// An operation beside its row whose declaration says it creates rows
/// (#1360) writes the rows it makes, each through its own create and calls,
/// and not the row it runs on, nor another that was there; and one that does
/// not say so creates none.
#[test]
fn an_operation_that_creates_rows_writes_no_row_that_was_there() {
    let core = core().with(Press);
    let spec = TypeSpec::new("Order")
        .with(UseSpec::on_type("Counter", json!({"max": 9})))
        .with(UseSpec::on_type("Freeze", json!({})))
        .with(UseSpec::on_type("Press", json!({})));
    let order = |title: &str, frozen: bool| {
        row(
            json!({"title": title, "frozen": frozen}),
            json!({"Counter": {"count": 4}}),
            7,
        )
    };
    let mut memory = Memory::default()
        .with("Order", "o1", order("Desk", false))
        .with("Order", "o2", order("Lamp", false));
    let mut run = |operation: &str| {
        let call = command(alice(), invoke("o1", "Press", operation, json!({})));
        core.drive(&spec, &call, &mut memory)
    };
    let changes = changed(run("print"));
    assert_eq!(
        serde_json::to_value(&changes.rows).unwrap(),
        json!([{"kind": "create", "type": "Order", "key": "p1", "own": {"title": "Print", "frozen": false}, "owned": {"Counter": {"count": 1, "changedAt": NOW}}}])
    );
    for (operation, made) in [
        ("patch", "update()"),
        ("patchOther", "update_on(Order o2)"),
        ("count", "call(Counter.add)"),
        ("countOther", "Counter.add of Order o2"),
    ] {
        let refusal = refused(run(operation));
        assert_eq!(refusal.code, Code::BehaviorError, "{operation}");
        assert_eq!(
            refusal.message,
            format!("behavior Press: an operation beside its row that creates rows writes no other: {made}"),
        );
    }
    for (operation, made) in [("stamp", "set(printed)"), ("quiet", "set(count)")] {
        assert_eq!(
            refused(run(operation)).message,
            format!("behavior Press: operation {operation} writes beside its row, its use's own tables alone, and made {made}"),
        );
    }
}

// ---- signals ----

/// A signal an operation sends (D77's primitive 2) joins the change set,
/// which stores nothing of it: a write beside the row sends one and arms its
/// own use's deadline on its row, whose fire is beside the row too, since
/// the behavior writes beside its row alone. A signal past the size a
/// signal holds is a defect, and a read-only operation sends none.
#[test]
fn an_operation_sends_a_signal_and_a_beside_deadline_moves_no_version() {
    let core = core();
    let spec = TypeSpec::new("Order")
        .with(UseSpec::on_type("Freeze", json!({})))
        .with(UseSpec::on_type("Chat", json!({})));
    let frozen = row(json!({"title": "Desk", "frozen": true}), json!({}), 7);
    let mut memory = Memory::default().with("Order", "o1", frozen);
    let say = command(alice(), invoke("o1", "Chat", "say", json!({"text": "hi"})));
    let changes = changed(core.drive(&spec, &say, &mut memory));
    assert!(changes.rows.is_empty(), "no row write: {:?}", changes.rows);
    assert_eq!(
        serde_json::to_value(&changes.signals).unwrap(),
        json!([{"row": {"type": "Order", "key": "o1"}, "useId": "Chat", "name": "chunk", "data": {"line": "001", "text": "hi"}}])
    );
    assert_eq!(
        serde_json::to_value(&changes.deadlines).unwrap(),
        json!([{"kind": "arm", "row": {"type": "Order", "key": "o1"}, "useId": "Chat", "name": "quiet", "at": NOW + 60_000, "payload": {"line": "001"}}])
    );
    // A change set with no signal writes none.
    let plain = serde_json::to_value(superschematic_rules::ChangeSet::default()).unwrap();
    assert!(plain.get("signals").is_none());

    // The deadline fires beside the row: no version moves, and no other
    // use's after-change hook hears it.
    let quiet = command(
        alice(),
        Action::Deadline {
            key: "o1".into(),
            use_id: "Chat".into(),
            name: "quiet".into(),
            at: NOW + 60_000,
            payload: json!({"line": "001"}),
        },
    );
    let fired = changed(core.drive(&spec, &quiet, &mut memory));
    assert!(fired.rows.is_empty(), "no row write: {:?}", fired.rows);
    assert_eq!(
        serde_json::to_value(&fired.sub_rows).unwrap(),
        json!([{"row": {"type": "Order", "key": "o1"}, "useId": "Chat", "table": "lines", "key": "001", "change": {"kind": "update", "values": {"draft": false}}}])
    );

    // Past the size, or from a read-only operation: a defect.
    let shout = command(
        alice(),
        invoke("o1", "Chat", "shout", json!({"text": "hi"})),
    );
    let refusal = refused(core.drive(&spec, &shout, &mut memory));
    assert_eq!(refusal.code, Code::BehaviorError);
    assert_eq!(
        refusal.message,
        "behavior Chat: signal(chunk): its data is 5011 bytes of JSON, more than 4096"
    );
    let peek = command(
        alice(),
        invoke("o1", "Chat", "peek", json!({"signal": true})),
    );
    let open = TypeSpec::new("Order").with(UseSpec::on_type("Chat", json!({})));
    let refusal = refused(core.drive(&open, &peek, &mut memory));
    assert_eq!(
        refusal.message,
        "behavior Chat: signal(chunk): a read-only operation sends nothing"
    );
}

/// A caller's signal (D77's primitive 2) is held to its declaration, to the
/// size a signal holds and to the behavior's check of its data, on a row
/// the host has; it writes nothing, and its change set holds the one sent.
#[test]
fn a_callers_signal_is_held_to_its_declaration_and_writes_nothing() {
    let core = core();
    let spec = TypeSpec::new("Order").with(UseSpec::on_type("Chat", json!({})));
    let mut memory = Memory::default().with("Order", "o1", row(json!({}), json!({}), 2));
    let send = |key: &str, name: &str, data: Value| {
        command(
            alice(),
            Action::Signal {
                key: key.into(),
                use_id: "Chat".into(),
                name: name.into(),
                data,
            },
        )
    };
    let action = serde_json::to_value(&send("o1", "typing", json!({})).action).unwrap();
    assert_eq!(
        action,
        json!({"kind": "signal", "key": "o1", "useId": "Chat", "name": "typing", "data": {}})
    );
    let typing = send("o1", "typing", json!({"line": "001"}));
    let changes = changed(core.drive(&spec, &typing, &mut memory));
    assert!(changes.rows.is_empty() && changes.sub_rows.is_empty());
    assert_eq!(
        serde_json::to_value(&changes.signals).unwrap(),
        json!([{"row": {"type": "Order", "key": "o1"}, "useId": "Chat", "name": "typing", "data": {"line": "001"}}])
    );
    let cases = [
        (
            send("o1", "chunk", json!({})),
            Code::Forbidden,
            "signal chunk of Chat is sent by Chat's operations alone".to_owned(),
        ),
        (
            send("o1", "waving", json!({})),
            Code::NotFound,
            "behavior Chat declares no signal waving".to_owned(),
        ),
        (
            send("o1", "typing", json!({"mood": 1})),
            Code::InvalidArgument,
            "signal typing of Chat: its data does not match its paramsSchema: must NOT have additional property mood".to_owned(),
        ),
        (
            send("o1", "typing", json!({"line": "x".repeat(4100)})),
            Code::InvalidArgument,
            "signal typing of Chat: its data is 4111 bytes of JSON, more than 4096".to_owned(),
        ),
    ];
    for (call, code, message) in cases {
        let refusal = refused(core.drive(&spec, &call, &mut memory));
        assert_eq!((refusal.code, refusal.message), (code, message));
    }
    let missing = refused(core.drive(&spec, &send("o2", "typing", json!({})), &mut memory));
    assert_eq!(missing.code, Code::NotFound);
}

// ---- an operation of the namespace ----

/// An operation of the namespace as a whole (D77's primitive 3) runs on no
/// type: it reads the types that compose its behavior and that the caller
/// may read, which the host answers, and their rows across each table, and
/// writes its behavior's sub-table rows of them alone. Its veto names the
/// namespace; a write of a type that composes none of it is a defect.
#[test]
fn an_operation_of_the_namespace_reads_and_writes_across_the_types_that_compose_it() {
    let core = core();
    let order = TypeSpec::new("Order").with(UseSpec::on_type("Chat", json!({})));
    let memo = TypeSpec::new("Memo").with(UseSpec::on_field("talk", "Chat", json!({})));
    let ticket = TypeSpec::new("Ticket").with(UseSpec::on_type("Counter", json!({})));
    let mut memory = Memory::default()
        .with_spec(order.clone())
        .with_spec(memo)
        .with_spec(ticket)
        .with("Order", "o1", row(json!({}), json!({}), 1))
        .with("Memo", "m1", row(json!({}), json!({}), 4))
        .with_sub_rows(
            ["Order", "o1", "Chat", "lines"],
            json!([
                {"key": "001", "values": {"by": "alice", "text": "hi"}},
                {"key": "002", "values": {"by": "bob", "text": "yo"}}
            ]),
        )
        .with_sub_rows(
            ["Memo", "m1", "talk", "lines"],
            json!([{"key": "001", "values": {"by": "alice", "text": "memo"}}]),
        );
    let call = |caller: Caller, operation: &str, params: Value| {
        command(
            caller,
            Action::NamespaceOperation {
                behavior: "Chat".into(),
                operation: operation.into(),
                params,
            },
        )
        .with_request("r1")
    };
    let placeholder = TypeSpec::new("");
    let listed = changed(core.drive(&placeholder, &call(alice(), "mine", json!({})), &mut memory));
    assert_eq!(listed.result, json!(["Memo/m1/001", "Order/o1/001"]));
    assert!(memory.log.contains(&"composing Chat".to_owned()));

    let wiped = changed(core.drive(&placeholder, &call(alice(), "wipe", json!({})), &mut memory));
    assert_eq!(wiped.result, json!(2));
    assert!(wiped.rows.is_empty());
    assert_eq!(
        serde_json::to_value(&wiped.sub_rows).unwrap(),
        json!([
            {"row": {"type": "Memo", "key": "m1"}, "useId": "talk", "table": "lines", "key": "001", "change": {"kind": "delete"}},
            {"row": {"type": "Order", "key": "o1"}, "useId": "Chat", "table": "lines", "key": "001", "change": {"kind": "delete"}}
        ])
    );

    let carol = Caller::new("carol", Vec::<String>::new());
    let refusal = refused(core.drive(
        &placeholder,
        &call(carol.clone(), "wipe", json!({})),
        &mut memory,
    ));
    assert_eq!(
        refusal.error_json(),
        json!({"class": "BehaviorVetoError", "code": "vetoed", "message": "behavior Chat vetoes wipe of namespace default: carol has said nothing",
            "details": {"behavior": "Chat", "action": "wipe", "reason": "carol has said nothing", "vetoCode": "nothing"}})
    );
    let tenant_refusal = refused(core.drive(
        &placeholder,
        &call(carol, "wipe", json!({})).with_namespace("tenant-a"),
        &mut memory,
    ));
    assert_eq!(
        tenant_refusal.error_json(),
        json!({"class": "BehaviorVetoError", "code": "vetoed", "message": "behavior Chat vetoes wipe of namespace tenant-a: carol has said nothing",
            "details": {"behavior": "Chat", "action": "wipe", "reason": "carol has said nothing", "vetoCode": "nothing"}})
    );
    let stray = call(alice(), "stray", json!({}));
    let refusal = refused(core.drive(&placeholder, &stray, &mut memory));
    assert_eq!(
        refusal.message,
        "behavior Chat: a sub-row write: Ticket is no type that composes Chat and the caller may read"
    );
    let bad = call(alice(), "mine", json!({"limit": "x"}));
    let refusal = refused(core.drive(&placeholder, &bad, &mut memory));
    assert_eq!(
        refusal.message,
        "operation mine of behavior Chat: /limit: must be integer"
    );
    let gone = call(alice(), "gone", json!({}));
    let refusal = refused(core.drive(&placeholder, &gone, &mut memory));
    assert_eq!(
        refusal.message,
        "behavior Chat has no operation gone of the namespace (its operations of the namespace: mine, wipe, stray)"
    );
    // An operation of the namespace is no operation of a row.
    let on_row = command(alice(), invoke("o1", "Chat", "mine", json!({})));
    let refusal = refused(core.drive(&order, &on_row, &mut memory));
    assert_eq!(refusal.code, Code::NotFound);
}

// ---- delete after_change writes and declaration requires ----

#[test]
fn delete_refuses_writes_recorded_on_the_deleted_row_during_after_change() {
    #[derive(Clone, Debug)]
    enum Mode {
        Set,
        SubRow,
        UpdateRow,
        DeleteRow,
        Deadline,
        Clear,
        EmitOnly,
    }
    struct DeleteWriter;
    impl Behavior for DeleteWriter {
        type Config = Mode;
        fn declaration(&self) -> Declaration {
            Declaration::new("DeleteWriter")
                .field("flag")
                .sub_table(TableDecl::new("items", "k", ["k", "v"]))
                .arms_deadlines()
                .event("removed")
        }
        fn parse_config(
            &self,
            raw: &Value,
            _target: &ConfigTarget<'_>,
        ) -> Result<Mode, ConfigError> {
            match raw.get("mode").and_then(Value::as_str) {
                Some("set") => Ok(Mode::Set),
                Some("subRow") => Ok(Mode::SubRow),
                Some("updateRow") => Ok(Mode::UpdateRow),
                Some("deleteRow") => Ok(Mode::DeleteRow),
                Some("deadline") => Ok(Mode::Deadline),
                Some("clear") => Ok(Mode::Clear),
                Some("emit") => Ok(Mode::EmitOnly),
                _ => Err(
                    "mode must be set, subRow, updateRow, deleteRow, deadline, clear or emit"
                        .into(),
                ),
            }
        }
        fn after_change(&self, cx: &Cx<'_, Mode>, change: &Change<'_>) -> Hook<()> {
            if !matches!(change, Change::Delete) {
                return Ok(());
            }
            match cx.config() {
                Mode::Set => cx.set("flag", true),
                Mode::SubRow => cx.insert_row("items", "k1", object(json!({"v": "x"}))),
                Mode::UpdateRow => cx.update_row("items", "k1", object(json!({"v": "y"}))),
                Mode::DeleteRow => cx.delete_row("items", "k1"),
                Mode::Deadline => cx.arm("cleanup", NOW + 1000, json!({})),
                Mode::Clear => cx.clear("cleanup"),
                Mode::EmitOnly => cx.emit("removed", json!({"id": cx.key()})),
            }
        }
    }

    let core = superschematic_rules::Core::new().with(DeleteWriter);
    let delete = command(alice(), Action::Delete { key: "o1".into() });
    let memory = || Memory::default().with("Order", "o1", row(json!({}), json!({}), 2));

    for (mode, want) in [
        ("set", "behavior DeleteWriter: after_change of delete cannot write to the deleted row (set(flag))"),
        ("subRow", "behavior DeleteWriter: after_change of delete cannot write to the deleted row (a write of sub-table items)"),
        ("deadline", "behavior DeleteWriter: after_change of delete cannot write to the deleted row (arm(cleanup))"),
        // An update and a delete of a sub-table row, and a deadline
        // cleared, are writes on the row as an insert and an arming are.
        ("updateRow", "behavior DeleteWriter: after_change of delete cannot write to the deleted row (a write of sub-table items)"),
        ("deleteRow", "behavior DeleteWriter: after_change of delete cannot write to the deleted row (a write of sub-table items)"),
        ("clear", "behavior DeleteWriter: after_change of delete cannot write to the deleted row (clear(cleanup))"),
    ] {
        let spec = TypeSpec::new("Order")
            .with(UseSpec::on_type("DeleteWriter", json!({"mode": mode})));
        let refusal = refused(core.drive(&spec, &delete, &mut memory()));
        assert_eq!(refusal.code, Code::BehaviorError);
        assert_eq!(refusal.status, 500);
        assert_eq!(refusal.message, want);
    }

    // Emitting an event on the deleted row during after_change remains allowed.
    let spec =
        TypeSpec::new("Order").with(UseSpec::on_type("DeleteWriter", json!({"mode": "emit"})));
    let changes = changed(core.drive(&spec, &delete, &mut memory()));
    assert_eq!(changes.rows.len(), 1);
    assert_eq!(changes.events.len(), 1);
    assert_eq!(changes.events[0].kind, "removed");
}

#[test]
fn requires_enforces_companion_behaviors_when_binding_a_type() {
    struct Companion;
    impl Behavior for Companion {
        type Config = ();
        fn declaration(&self) -> Declaration {
            Declaration::new("Companion")
                .require("Counter")
                .require("Freeze")
                .require("Counter")
        }
        fn parse_config(
            &self,
            _raw: &Value,
            _target: &ConfigTarget<'_>,
        ) -> Result<(), ConfigError> {
            Ok(())
        }
    }

    // Deduplicated in Declaration and serialized when non-empty.
    let decl = Companion.declaration();
    assert_eq!(decl.requires, ["Counter", "Freeze"]);
    assert_eq!(
        serde_json::to_value(&decl).unwrap()["requires"],
        json!(["Counter", "Freeze"])
    );

    let core = core().with(Companion);
    let define = command(alice(), Action::Define);

    // Missing both required companion behaviors is refused as invalid_schema.
    let missing_both = TypeSpec::new("Order").with(UseSpec::on_type("Companion", json!({})));
    let refusal = refused(
        core.run(&missing_both, &define, &Answers::new())
            .outcome()
            .cloned()
            .unwrap(),
    );
    assert_eq!(refusal.code, Code::InvalidSchema);
    assert_eq!(
        refusal.details.as_deref().map(|d| d["issues"].clone()),
        Some(json!([
            {"use": "Companion", "index": 0, "behavior": "Companion", "kind": "use", "path": "", "message": "type Order: behavior Companion requires behavior Counter, which the type does not list"},
            {"use": "Companion", "index": 0, "behavior": "Companion", "kind": "use", "path": "", "message": "type Order: behavior Companion requires behavior Freeze, which the type does not list"}
        ]))
    );

    // Field-anchored companion satisfies requires by behavior name.
    let satisfied = TypeSpec::new("Order")
        .with(UseSpec::on_field("likes", "Counter", json!({"max": 5})))
        .with(UseSpec::on_type("Freeze", json!({})))
        .with(UseSpec::on_type("Companion", json!({})));
    assert_eq!(
        core.run(&satisfied, &define, &Answers::new()),
        Step::Done(Outcome::Changed(Box::default()))
    );
}
