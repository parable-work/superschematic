//! A reviewed source is identified by its type, key, creation and version.
//! Writers of a source and commands relying on it take the same lock. A
//! transition checks all the latest reviews itself, even if a client just
//! called listStale. Nothing depends on an asynchronous change notification.

use std::collections::{BTreeMap, BTreeSet};
use std::sync::OnceLock;

use serde_json::{json, Map, Value};
use superschematic_rules::{
    Answer, Behavior, Change, ConfigError, ConfigTarget, Cx, Declaration, GuardRequest, Hook,
    ReadRequest, SchemaIssue, SubRow, Veto, View,
};

use crate::{
    ajv, declared,
    derived::strings,
    flow,
    subjects::{uuid_value, uuid_wire},
    supply::integer,
    workflow,
};

pub const NAME: &str = "Evidence";
pub const DECLARATION: &str = include_str!("../declarations/Evidence.behavior.json");
const REVIEWS: &str = "reviews";

fn file() -> &'static Value {
    static FILE: OnceLock<Value> = OnceLock::new();
    FILE.get_or_init(|| ajv::file(DECLARATION))
}

/// An empty configuration marks a source. A reviewing type names its
/// permitted source types and the transitions that depend on their reviews.
#[derive(Clone, Debug)]
pub struct EvidenceConfig {
    schemas: Vec<String>,
    status: String,
    gated: Vec<String>,
    permission: String,
}

type Config = Option<EvidenceConfig>;

fn required() -> Veto {
    Veto::new("current evidence review required").with_code("review_required")
}

// Adapters accept hyphenated UUIDs and padded base62. Coordinate every
// spelling on one lock. Text keys can safely share that lock but remain
// distinct in the reads and the review log.
fn lock_key(schema: &str, key: &str) -> String {
    let lock = uuid_value(key)
        .map(uuid_wire)
        .unwrap_or_else(|| key.to_owned());
    format!("Evidence/{schema}/{lock}")
}

fn lock_source(view: &View<'_, Config>) -> Hook<()> {
    if let Some(key) = view.key() {
        view.lock(lock_key(view.type_name(), key))?;
    }
    Ok(())
}

#[derive(Clone, Copy, Debug, Default)]
pub struct Evidence;

impl Behavior for Evidence {
    type Config = Config;

    fn declaration(&self) -> Declaration {
        declared::declaration(DECLARATION)
    }

    fn parse_config(&self, raw: &Value, target: &ConfigTarget<'_>) -> Result<Config, ConfigError> {
        let issues = ajv::config_issues(file(), raw);
        if !issues.is_empty() {
            return Err(ConfigError::Schema(issues));
        }
        if target.field().is_some() {
            return Err("Evidence is anchored on the type".into());
        }
        if raw.as_object().is_some_and(Map::is_empty) {
            return Ok(None);
        }
        let schemas = strings(raw.get("schemas"));
        let gated = strings(raw.get("gatedStates"));
        let permission = raw["reviewPermission"].as_str().unwrap_or_default();
        if schemas.is_empty() || gated.is_empty() || permission.is_empty() {
            return Err("a review needs schemas, gatedStates and reviewPermission together".into());
        }
        if schemas.iter().any(|schema| schema == target.type_name()) {
            return Err("a review needs a separate source type".into());
        }
        let flow = flow::flow_of(target, raw["status"].as_str())?;
        for state in &gated {
            if flow.lacks(state) || *state == flow.initial {
                return Err(
                    format!("gated state {state:?} must be a non-initial Workflow state").into(),
                );
            }
        }
        Ok(Some(EvidenceConfig {
            schemas,
            status: flow.use_id,
            gated,
            permission: permission.to_owned(),
        }))
    }

    fn check_params(&self, _: &Config, operation: &str, params: &Value) -> Vec<SchemaIssue> {
        ajv::params_issues(file(), operation, params)
    }

    fn initialize(&self, cx: &Cx<'_, Config>, _: &Value) -> Hook<()> {
        // An id may be reused and its version may start at one again.
        cx.set("origin", cx.new_key("origin")?)
    }

    fn guard(&self, view: &View<'_, Config>, request: &GuardRequest<'_>) -> Hook<Option<Veto>> {
        let Some(config) = view.config() else {
            if !matches!(request, GuardRequest::Operation { writes: false, .. }) {
                lock_source(view)?;
            }
            return Ok(None);
        };
        let Some(params) = request.operation_of(&config.status, workflow::TRANSITION) else {
            return Ok(None);
        };
        let to = workflow::transition_target(view, &config.status, params)?;
        if config.gated.contains(&to) && inspect(view, config)?.needs_review {
            return Ok(Some(required()));
        }
        Ok(None)
    }

    fn after_change(&self, cx: &Cx<'_, Config>, _: &Change<'_>) -> Hook<()> {
        // Deadline and change handlers can write without a guarded operation.
        if cx.config().is_none() {
            lock_source(cx)?;
        }
        Ok(())
    }

    fn operation(&self, cx: &Cx<'_, Config>, operation: &str, params: &Value) -> Hook<Value> {
        let Some(config) = cx.config() else {
            return Err(cx.forbidden("this type supplies evidence and does not review it"));
        };
        if cx.caller().subject.is_empty() || !cx.can(&config.permission)? {
            return Err(cx.forbidden("reviewing evidence requires the review permission"));
        }
        match operation {
            "cite" | "revalidate" => record(cx, config, operation, params),
            "listStale" => {
                let stale = inspect(cx, config)?;
                Ok(json!({"needsReview": stale.needs_review, "items": stale.items}))
            }
            _ => Err(cx.defect(format!("unknown operation {operation}"))),
        }
    }
}

fn current(view: &View<'_, Config>, schema: &str, id: &str) -> Hook<Option<(String, i64)>> {
    // Ask explicitly as the caller even if another hook already touched
    // this row. A hidden, missing or unmarked source is unavailable.
    let Answer::Row(Some(row)) = view.read(&ReadRequest::row_as_caller(schema, id))? else {
        return Ok(None);
    };
    let Some((_, source)) = view.read_spec(schema)?.and_then(|spec| spec.use_of(NAME)) else {
        return Ok(None);
    };
    if source.behavior != NAME
        || !source
            .config_or_empty()
            .as_object()
            .is_some_and(Map::is_empty)
        || view.row_of_as_caller(schema, id)?.as_ref() != Some(row)
    {
        return Ok(None);
    }
    Ok(row
        .owned(NAME, "origin")
        .and_then(Value::as_str)
        .map(|origin| (origin.to_owned(), row.version)))
}

fn record(
    cx: &Cx<'_, Config>,
    config: &EvidenceConfig,
    operation: &str,
    params: &Value,
) -> Hook<Value> {
    let schema = params["schema"].as_str().unwrap_or_default();
    let id = params["id"].as_str().unwrap_or_default();
    if !config.schemas.iter().any(|allowed| allowed == schema) {
        return Err(cx.veto(required()));
    }
    cx.lock(lock_key(schema, id))?;
    let Some((origin, version)) = current(cx, schema, id)? else {
        return Err(cx.veto(required()));
    };
    if integer(&params["version"]) != Some(version) || params["origin"] != origin {
        return Err(cx.veto(required()));
    }
    let history = cx.sub_rows(REVIEWS)?;
    let cited = history.iter().any(|row| source(row) == Some((schema, id)));
    if cited != (operation == "revalidate") {
        return Err(cx.veto(required()));
    }
    let number = history.len() + 1;
    let fields = Map::from_iter([
        ("sourceType".to_owned(), json!(schema)),
        ("sourceKey".to_owned(), json!(id)),
        ("sourceOrigin".to_owned(), json!(origin)),
        ("sourceVersion".to_owned(), json!(version)),
        ("reviewedBy".to_owned(), json!(cx.caller().subject)),
        ("reviewedAt".to_owned(), json!(cx.now())),
    ]);
    cx.insert_row(REVIEWS, &format!("{number:020}"), fields)?;
    Ok(json!({"review": number}))
}

fn source(row: &SubRow) -> Option<(&str, &str)> {
    Some((
        row.value("sourceType")?.as_str()?,
        row.value("sourceKey")?.as_str()?,
    ))
}

struct Stale {
    needs_review: bool,
    items: Vec<Value>,
}

fn inspect(view: &View<'_, Config>, config: &EvidenceConfig) -> Hook<Stale> {
    // The history is in review order. Preserve every review but check
    // only the latest one for each source.
    let history = view.sub_rows(REVIEWS)?;
    let mut latest = BTreeMap::new();
    let mut stale = Stale {
        needs_review: history.is_empty(),
        items: Vec::new(),
    };
    for review in &history {
        match source(review) {
            Some((schema, id)) if config.schemas.iter().any(|allowed| allowed == schema) => {
                latest.insert((schema, id), review);
            }
            _ => stale.needs_review = true,
        }
    }

    // Request all locks in the same order across decisions. The core
    // gathers each missing lock before it stops to ask the host for them.
    let locks: BTreeSet<_> = latest
        .keys()
        .map(|(schema, id)| lock_key(schema, id))
        .collect();
    let mut wait = None;
    for key in locks {
        match view.lock(key) {
            Err(stop) if stop.is_waiting() => wait = Some(stop),
            Err(stop) => return Err(stop),
            Ok(()) => {}
        }
    }
    if let Some(stop) = wait {
        return Err(stop);
    }
    let reads: Vec<_> = latest
        .keys()
        .flat_map(|&(schema, id)| {
            [
                ReadRequest::spec(schema),
                ReadRequest::row_as_caller(schema, id),
            ]
        })
        .collect();
    view.read_many(&reads)?;
    for ((schema, id), review) in latest {
        let Some((origin, version)) = current(view, schema, id)? else {
            stale.needs_review = true;
            continue;
        };
        if review.value("sourceOrigin").and_then(Value::as_str) != Some(&origin)
            || review.value("sourceVersion").and_then(Value::as_i64) != Some(version)
        {
            stale.needs_review = true;
            stale
                .items
                .push(json!({"schema": schema, "id": id, "version": version, "origin": origin}));
        }
    }
    Ok(stale)
}

#[cfg(test)]
mod tests {
    use super::lock_key;

    #[test]
    fn uuids_share_a_lock_across_wire_and_column_spellings() {
        let plain = lock_key("Source", "7");
        assert_eq!(plain, lock_key("Source", "07"));
        assert_eq!(
            plain,
            lock_key("Source", "00000000-0000-0000-0000-000000000007")
        );
        assert_ne!(plain, lock_key("Other", "7"));
    }
}
