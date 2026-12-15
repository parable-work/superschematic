//! Evidence-backed completion requirements on a Workflow. A check is
//! keyed by requirement, not signer. Approvals handles independent votes.
use std::collections::BTreeMap;
use std::sync::OnceLock;

use serde::Deserialize;
use serde_json::{json, Map, Value};
use sha2::{Digest, Sha256};
use superschematic_rules::{
    Behavior, Change, ConfigError, ConfigTarget, Cx, Declaration, GuardRequest, Hook, Refusal,
    SchemaIssue, SubRow, Veto, View,
};

use crate::{ajv, declared, flow::flow_of, workflow};

pub const NAME: &str = "Checklist";
pub const DECLARATION: &str = include_str!("../declarations/Checklist.behavior.json");
const CHECKS: &str = "checks";
const RECORD: &str = "recordCheck";

fn file() -> &'static Value {
    static FILE: OnceLock<Value> = OnceLock::new();
    FILE.get_or_init(|| ajv::file(DECLARATION))
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Item {
    permission: Option<String>,
    #[serde(default)]
    reset_on: Vec<String>,
}

// A database round trip can turn 1.00 into 1. Trim only insignificant
// zeros, never round a precise decimal or Int64 through an f64.
fn normalize(value: &mut Value) {
    match value {
        Value::Array(items) => items.iter_mut().for_each(normalize),
        Value::Object(fields) => fields.values_mut().for_each(normalize),
        Value::Number(number) => {
            let text = number.as_str();
            if text.contains('.') && !text.contains(['e', 'E']) {
                let digits = text.trim_end_matches('0').trim_end_matches('.');
                if let Ok(normal) = digits.parse() {
                    *number = normal;
                }
            }
        }
        _ => {}
    }
}

impl Item {
    // The transition guard must see changes made by an earlier effect of
    // the same command, before after_change has invalidated the record.
    fn digest(&self, own: &Map<String, Value>) -> String {
        let mut inputs = Value::Object(
            self.reset_on
                .iter()
                .map(|k| (k.clone(), own.get(k).cloned().unwrap_or(Value::Null)))
                .collect(),
        );
        inputs.sort_all_objects();
        normalize(&mut inputs);
        let digest = Sha256::digest(inputs.to_string().as_bytes());
        digest.iter().map(|b| format!("{b:02x}")).collect()
    }

    fn current(&self, row: &SubRow, own: &Map<String, Value>) -> bool {
        row.value("complete") == Some(&Value::Bool(true))
            && row.value("invalidatedAt").is_none()
            && row.value("inputs").and_then(Value::as_str) == Some(self.digest(own).as_str())
    }
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ChecklistConfig {
    #[serde(default)]
    status: String,
    items: BTreeMap<String, Item>,
    gates: BTreeMap<String, Vec<String>>,
    #[serde(default)]
    frozen_in: Vec<String>,
}

impl ChecklistConfig {
    fn frozen(&self, view: &View<'_, Self>) -> bool {
        view.get_of(&self.status, workflow::STATUS)
            .is_some_and(|state| self.frozen_in.iter().any(|s| *s == state))
    }

    fn missing<'a>(
        &self,
        required: &'a [String],
        rows: &[SubRow],
        own: &Map<String, Value>,
    ) -> Vec<&'a str> {
        required
            .iter()
            .filter(|name| {
                !rows
                    .iter()
                    .any(|row| row.key == **name && self.items[*name].current(row, own))
            })
            .map(String::as_str)
            .collect()
    }

    fn summary(&self, cx: &Cx<'_, Self>) -> Hook<Value> {
        let rows = cx.sub_rows(CHECKS)?;
        let own = cx.own();
        let missing: BTreeMap<_, _> = self
            .gates
            .iter()
            .map(|(state, items)| (state, self.missing(items, &rows, &own)))
            .collect();
        let checks: Vec<_> = rows
            .into_iter()
            .filter_map(|row| {
                let item = self.items.get(&row.key)?;
                let complete = item.current(&row, &own);
                let mut record = row.values;
                record.remove("inputs");
                record.insert("item".into(), json!(row.key));
                record.insert("complete".into(), json!(complete));
                Some(record)
            })
            .collect();
        Ok(json!({"checks": checks, "missing": missing}))
    }
}

#[derive(Clone, Copy, Debug, Default)]
pub struct Checklist;

impl Behavior for Checklist {
    type Config = ChecklistConfig;

    fn declaration(&self) -> Declaration {
        declared::declaration(DECLARATION)
    }

    fn parse_config(
        &self,
        raw: &Value,
        target: &ConfigTarget<'_>,
    ) -> Result<ChecklistConfig, ConfigError> {
        let issues = ajv::config_issues(file(), raw);
        if !issues.is_empty() {
            return Err(ConfigError::Schema(issues));
        }
        let mut config: ChecklistConfig =
            serde_json::from_value(raw.clone()).map_err(|e| e.to_string())?;
        let flow = flow_of(target, raw.get("status").and_then(Value::as_str))?;
        for state in config.gates.keys().chain(&config.frozen_in) {
            if flow.lacks(state) {
                return Err(format!("unknown Workflow state {state:?}").into());
            }
        }
        if config.gates.contains_key(&flow.initial) {
            return Err("a checklist cannot gate the initial state".into());
        }
        for (name, item) in &config.items {
            for field in &item.reset_on {
                if !target.fields().iter().any(|f| f.name == *field) {
                    return Err(format!("item {name:?} names unknown field {field:?}").into());
                }
            }
        }
        for (state, items) in &config.gates {
            for name in items {
                if !config.items.contains_key(name) {
                    return Err(format!("gate {state:?} names unknown item {name:?}").into());
                }
            }
        }
        config.status = flow.use_id;
        Ok(config)
    }

    fn check_params(&self, _: &ChecklistConfig, op: &str, params: &Value) -> Vec<SchemaIssue> {
        ajv::params_issues(file(), op, params)
    }

    fn guard(
        &self,
        view: &View<'_, ChecklistConfig>,
        request: &GuardRequest<'_>,
    ) -> Hook<Option<Veto>> {
        let c = view.config();
        if c.frozen(view) {
            let changes_inputs = match request {
                GuardRequest::Update { after, .. } => {
                    let own = view.own();
                    c.items
                        .values()
                        .any(|item| item.digest(&own) != item.digest(after))
                }
                _ => false,
            };
            if changes_inputs || request.operation_of(view.use_id(), RECORD).is_some() {
                return Ok(Some(
                    Veto::new("this state freezes the checklist and its inputs")
                        .with_code("checks_closed"),
                ));
            }
        }
        let Some(params) = request.operation_of(&c.status, workflow::TRANSITION) else {
            return Ok(None);
        };
        let to = workflow::transition_target(view, &c.status, params)?;
        let Some(items) = c.gates.get(&to) else {
            return Ok(None);
        };
        let missing = c.missing(items, &view.sub_rows(CHECKS)?, &view.own());
        Ok((!missing.is_empty()).then(|| {
            Veto::new(format!("complete the required checks before entering {to}"))
                .with_code("checks_missing")
                .with_details(Map::from_iter([
                    ("state".into(), json!(to)),
                    ("missing".into(), json!(missing)),
                ]))
        }))
    }

    fn operation(&self, cx: &Cx<'_, ChecklistConfig>, op: &str, params: &Value) -> Hook<Value> {
        if op == RECORD {
            let name = params["item"].as_str().unwrap_or_default();
            let item = cx
                .config()
                .items
                .get(name)
                .ok_or_else(|| Refusal::invalid_argument("unknown checklist item"))?;
            if cx.caller().subject.is_empty() {
                return Err(cx.forbidden("recordCheck requires a caller"));
            }
            if let Some(permission) = &item.permission {
                if !cx.can(permission)? {
                    return Err(cx.forbidden("caller cannot record this item"));
                }
            }
            if params["evidence"]
                .as_str()
                .is_none_or(|s| s.trim().is_empty())
            {
                return Err(Refusal::invalid_argument("recordCheck requires evidence").into());
            }
            let mut values = Map::from_iter([
                ("complete".into(), params["complete"].clone()),
                ("evidence".into(), params["evidence"].clone()),
                ("actor".into(), json!(cx.caller().subject)),
                ("changedAt".into(), json!(cx.now())),
                ("inputs".into(), json!(item.digest(&cx.own()))),
            ]);
            if cx.sub_rows(CHECKS)?.iter().any(|r| r.key == name) {
                values.insert("invalidatedAt".into(), Value::Null);
                cx.update_row(CHECKS, name, values)?;
            } else {
                cx.insert_row(CHECKS, name, values)?;
            }
        }
        cx.config().summary(cx)
    }

    fn after_change(&self, cx: &Cx<'_, ChecklistConfig>, change: &Change<'_>) -> Hook<()> {
        if !matches!(
            change,
            Change::Update { .. }
                | Change::Deadline { .. }
                | Change::Heard
                | Change::Operation {
                    before: Some(_),
                    ..
                }
        ) {
            return Ok(());
        }
        let own = cx.own();
        for row in cx.sub_rows(CHECKS)? {
            if row.value("complete") == Some(&Value::Bool(true))
                && cx
                    .config()
                    .items
                    .get(&row.key)
                    .is_some_and(|item| !item.current(&row, &own))
            {
                cx.update_row(
                    CHECKS,
                    &row.key,
                    Map::from_iter([
                        ("complete".into(), json!(false)),
                        ("invalidatedAt".into(), json!(cx.now())),
                    ]),
                )?;
            }
        }
        Ok(())
    }
}
