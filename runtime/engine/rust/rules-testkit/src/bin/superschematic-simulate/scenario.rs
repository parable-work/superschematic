use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};
use superschematic_rules::{Action, Caller, ChangeSet, Command, Refusal, TypeSpec};
use superschematic_rules_behaviors::core_declaring;
use superschematic_rules_testkit::{Applied, MemoryHost, MAX_CHANGES};

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Scenario {
    #[serde(default)]
    declarations: Vec<Value>,
    types: Vec<TypeSpec>,
    callers: BTreeMap<String, Caller>,
    steps: Vec<Step>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Variant {
    declarations: Option<Vec<Value>>,
    types: Vec<TypeSpec>,
}

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Step {
    #[serde(rename = "type", skip_serializing_if = "Option::is_none")]
    target: Option<String>,
    caller: String,
    now: i64,
    action: Value,
    #[serde(default, skip_serializing_if = "Map::is_empty")]
    preconditions: Map<String, Value>,
    #[serde(default, skip_serializing)]
    expect: Map<String, Value>,
}

#[derive(Serialize)]
pub struct Report<'a> {
    pub passed: bool,
    steps: Vec<StepReport<'a>>,
    failures: Vec<Value>,
    differences: Vec<Value>,
}

#[derive(Serialize)]
struct StepReport<'a> {
    step: usize,
    #[serde(flatten)]
    input: &'a Step,
    outcome: Value,
    #[serde(skip_serializing_if = "Option::is_none")]
    explanation: Option<Value>,
}

fn host(types: &[TypeSpec], declarations: &[Value], now: i64) -> Result<MemoryHost, String> {
    if types.is_empty() {
        return Err("expected at least one type".into());
    }
    let mut host = MemoryHost::new(core_declaring(declarations)?);
    let admin = Caller::default();
    for spec in types {
        if spec.name.is_empty() || host.store().live(&spec.name).is_some() {
            return Err(format!("empty or duplicate type name {:?}", spec.name));
        }
        host.define(spec.clone(), &admin, now)
            .and_then(|()| host.publish(&spec.name, &admin, now))
            .map_err(|error| format!("{}: {}", spec.name, error.message))?;
    }
    Ok(host)
}

impl Scenario {
    pub fn simulate(&self, variant: Option<Variant>, explain: bool) -> Result<Report<'_>, String> {
        let now = self.steps.first().ok_or("expected at least one step")?.now;
        let mut base = host(&self.types, &self.declarations, now)?;
        let other_declarations = variant
            .as_ref()
            .and_then(|v| v.declarations.as_deref())
            .unwrap_or(&self.declarations);
        let mut against = variant
            .as_ref()
            .map(|other| {
                host(&other.types, other_declarations, now)
                    .map_err(|error| format!("--against: {error}"))
            })
            .transpose()?;
        let mut steps = Vec::new();
        let mut failures = Vec::new();
        let mut differences = Vec::new();
        let mut previous = now;
        for (index, input) in self.steps.iter().enumerate() {
            let step = index + 1;
            if input.now < previous {
                return Err(format!("step {step}: time moved backwards"));
            }
            previous = input.now;
            let caller = self
                .callers
                .get(&input.caller)
                .ok_or_else(|| format!("step {step}: unknown caller {:?}", input.caller))?;
            let before = input
                .run(
                    &mut base,
                    caller,
                    step,
                    explain.then_some(&self.declarations),
                )
                .map_err(|error| format!("step {step}: {error}"))?;
            if !matches_outcome(&input.expect, &before.outcome) {
                failures.push(json!({
                    "step": step,
                    "expected": input.expect,
                    "actual": before.outcome,
                }));
            }
            if let Some(other) = &mut against {
                let after = input
                    .run(other, caller, step, explain.then_some(other_declarations))
                    .map_err(|error| format!("--against step {step}: {error}"))?;
                if before.outcome != after.outcome {
                    let mut difference = json!({
                        "step": step,
                        "before": before.outcome,
                        "after": after.outcome,
                    });
                    if let Some(details) = after.explanation {
                        difference["explanation"] = details;
                    }
                    differences.push(difference);
                }
            }
            steps.push(before);
        }
        Ok(Report {
            passed: failures.is_empty() && differences.is_empty(),
            steps,
            failures,
            differences,
        })
    }
}

impl Step {
    fn run(
        &self,
        host: &mut MemoryHost,
        caller: &Caller,
        step: usize,
        explain: Option<&[Value]>,
    ) -> Result<StepReport<'_>, String> {
        let mut explanation = explain.map(|declarations| {
            let mut info = json!({"caller": caller});
            if let Some((path, rules)) = self.operation_rules(host, declarations) {
                info["rulePath"] = json!(path);
                info["rules"] = rules.clone();
            }
            info
        });
        let mut outcome = match self.action["kind"].as_str() {
            Some("runDue" | "runChanges") => self.worker(host, caller)?,
            _ => self.command(host, caller, step, explanation.as_mut())?,
        };
        outcome["pendingChanges"] = json!(host.store().changes().len());
        Ok(StepReport {
            step,
            input: self,
            outcome,
            explanation,
        })
    }

    // Point back to the exact rules in the supplied scenario or variant.
    // A built-in has no declaration file in the input.
    fn operation_rules<'a>(
        &self,
        host: &MemoryHost,
        declarations: &'a [Value],
    ) -> Option<(String, &'a Value)> {
        let spec = host.store().live(self.target.as_deref()?)?;
        let (_, used) = spec.use_of(self.action["useId"].as_str()?)?;
        let op = self.action["operation"].as_str()?;
        let (index, file) = declarations
            .iter()
            .enumerate()
            .find(|(_, d)| d["name"] == used.behavior)?;
        let rules = file["rules"]["operations"].get(op)?;
        let op = op.replace('~', "~0").replace('/', "~1");
        Some((
            format!("/declarations/{index}/rules/operations/{op}"),
            rules,
        ))
    }

    fn command(
        &self,
        host: &mut MemoryHost,
        caller: &Caller,
        step: usize,
        mut explanation: Option<&mut Value>,
    ) -> Result<Value, String> {
        let target = self.target.as_deref().ok_or("expected a type")?;
        let action: Action =
            serde_json::from_value(self.action.clone()).map_err(|e| e.to_string())?;
        if !matches!(
            action,
            Action::Create { .. }
                | Action::Update { .. }
                | Action::Delete { .. }
                | Action::Operation { .. }
                | Action::TableOperation { .. }
                | Action::Read { .. }
                | Action::Signal { .. }
        ) {
            return Err(format!("unsupported scenario action {}", action.kind()));
        }
        // Keep the same caller request id in both runs even when one runs
        // more worker commands. Behavior-generated keys depend on this id.
        let command = Command::new(caller.clone(), self.now, action)
            .with_preconditions(self.preconditions.clone())
            .with_request(format!("step-{step}"));
        let command = host.prepare(command);
        let spec = host
            .store()
            .live(target)
            .ok_or_else(|| format!("unknown type {target:?}"))?;
        let key = command.action.key().map(str::to_owned);
        let row = |host: &MemoryHost| {
            key.as_deref()
                .and_then(|key| host.store().row(target, key))
                .map(|row| row.as_row())
        };
        if let Some(details) = explanation.as_deref_mut() {
            details["uses"] = json!(spec.uses);
            details["before"] = json!(row(host));
        }
        let result = host.execute(target, command);
        if let (Some(details), Ok(applied)) = (explanation, &result) {
            details["locks"] = json!(applied.locks);
        }
        let mut observed = outcome(result);
        if key.is_some() {
            observed["row"] = json!(row(host));
        }
        Ok(observed)
    }

    // Only the host can supply the payload of a deadline or a queued change.
    fn worker(&self, host: &mut MemoryHost, caller: &Caller) -> Result<Value, String> {
        if self.target.is_some()
            || !self.preconditions.is_empty()
            || self
                .action
                .as_object()
                .is_none_or(|action| action.len() != 1)
        {
            return Err(
                "worker steps take only an action kind, caller, now and optional expect".into(),
            );
        }
        let commands: Vec<_> = if self.action["kind"] == "runDue" {
            host.run_due(self.now, caller)
                .into_iter()
                .map(|(at, result)| {
                    json!({
                        "type": at.type_name,
                        "key": at.key,
                        "useId": at.use_id,
                        "name": at.name,
                        "outcome": outcome(result),
                    })
                })
                .collect()
        } else {
            // The FIFO's tail grows only from the command we just ran.
            // Record the producing command's 1-based index for each
            // follow-up, so a long reaction chain can be traced backwards.
            let mut origins = vec![None; host.store().changes().len()];
            let mut ran = Vec::new();
            while ran.len() < MAX_CHANGES {
                let Some(change) = host.store_mut().take_change() else {
                    break;
                };
                let before = host.store().changes().len();
                let command = MemoryHost::change_command(&change, caller, self.now);
                let result = host.execute(&change.type_name, command);
                let added = host.store().changes().len() - before;
                origins.extend(std::iter::repeat_n(Some(ran.len() + 1), added));
                ran.push(json!({
                    "type": change.type_name,
                    "key": change.key,
                    "change": change.change,
                    "queuedBy": origins[ran.len()],
                    "outcome": outcome(result),
                }));
            }
            if !host.store().changes().is_empty() {
                return Ok(json!({"commands": ran, "limitReached": true}));
            }
            ran
        };
        Ok(json!({"commands": commands}))
    }
}

fn outcome(result: Result<Applied, Refusal>) -> Value {
    match result {
        Ok(applied) => {
            let mut value = json!(applied.changes);
            value["key"] = json!(applied.key);
            value["version"] = json!(applied.version);
            value
        }
        Err(refusal) => {
            // Only committed effects count. This lets a scenario assert
            // that a veto left no writes, events or armed deadlines.
            let mut value = json!(ChangeSet::default());
            value["refusal"] = json!(refusal);
            value
        }
    }
}

fn matches_outcome(expected: &Map<String, Value>, actual: &Value) -> bool {
    // A bounded worker must never silently pass with unprocessed work.
    if actual.get("limitReached").is_some() && !expected.contains_key("limitReached") {
        return false;
    }
    // A refusal must be expected explicitly, including in a worker batch.
    if expected.contains_key("refusal") != actual.get("refusal").is_some() {
        return false;
    }
    if let Some(commands) = actual["commands"].as_array() {
        for (i, item) in commands.iter().enumerate() {
            let refusal = item["outcome"].get("refusal").is_some();
            let expected_refusal = expected
                .get("commands")
                .is_some_and(|commands| commands[i]["outcome"].get("refusal").is_some());
            if refusal != expected_refusal {
                return false;
            }
        }
    }
    expected
        .iter()
        .all(|(key, value)| actual.get(key).is_some_and(|got| includes(got, value)))
}

fn includes(actual: &Value, expected: &Value) -> bool {
    match (actual, expected) {
        (Value::Object(got), Value::Object(want)) => want
            .iter()
            .all(|(key, value)| got.get(key).is_some_and(|item| includes(item, value))),
        (Value::Array(got), Value::Array(want)) => {
            got.len() == want.len()
                && got
                    .iter()
                    .zip(want)
                    .all(|(item, value)| includes(item, value))
        }
        _ => actual == expected,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn lease() -> Scenario {
        serde_json::from_str(include_str!("../../../examples/lease.json")).unwrap()
    }

    #[test]
    fn declarations_run_in_both_hosts_and_can_be_replaced() {
        let scenario: Scenario = serde_json::from_value(json!({
            "declarations": [{
                "name": "example.Sign",
                "fields": [{"name": "signer", "type": "string"}],
                "operations": [{"name": "sign", "writes": true, "paramsSchema": {"type": "object"}}],
                "rules": {"operations": {"sign": {
                    "effects": [{"set": {"signer": {"caller": true}}}],
                    "result": {"by": {"field": "signer"}}
                }}}
            }],
            "types": [{"name": "Note", "uses": [{"behavior": "example.Sign"}]}],
            "callers": {"writer": {"subject": "alice"}},
            "steps": [
                {"type": "Note", "caller": "writer", "now": 0, "action": {"kind": "create", "id": "n1"}},
                {"type": "Note", "caller": "writer", "now": 1,
                 "action": {"kind": "operation", "key": "n1", "useId": "example.Sign", "operation": "sign"},
                 "expect": {"result": {"by": "alice"}}}
            ]
        })).unwrap();
        let variant = |declarations| {
            Some(Variant {
                types: scenario.types.clone(),
                declarations,
            })
        };
        assert!(scenario.simulate(variant(None), true).unwrap().passed);
        let mut changed = scenario.declarations.clone();
        changed[0]["rules"]["operations"]["sign"]["result"]["by"] = json!("anonymous");
        let report = scenario.simulate(variant(Some(changed)), false).unwrap();
        assert_eq!(report.differences.len(), 1);
        assert_eq!(report.differences[0]["after"]["result"]["by"], "anonymous");
    }

    #[test]
    fn an_unexpected_veto_and_a_missing_field_fail_without_stopping_the_run() {
        let mut scenario = lease();
        scenario.steps[2].expect.clear();
        scenario.steps[3]
            .expect
            .insert("commands".into(), json!([]));
        scenario.steps[4]
            .expect
            .insert("missing".into(), Value::Null);
        let report = scenario.simulate(None, false).unwrap();
        assert!(!report.passed);
        assert_eq!(report.failures.len(), 3);
        assert_eq!(report.failures[0]["step"], 3);
        assert_eq!(report.failures[0]["actual"]["refusal"]["code"], "vetoed");
        assert_eq!(report.failures[2]["step"], 5);
    }

    #[test]
    fn reaction_batches_identify_the_command_that_queued_a_follow_up() {
        let scenario: Scenario = serde_json::from_value(json!({
            "types": [{"name":"Ticket","fields":[{"name":"flag","type":"boolean"}],"uses":[
                {"behavior":"Workflow", "anchor":{"field":"status"}, "config":{
                    "states":["open","done"], "transitions":[{"from":"open","to":"done"}]
                }},
                {"behavior":"Reactions","config":{"rules":[
                    {"when":{"changes":{"field":"flag","to":true}},"then":{"set":{"flag":false}}}
                ]}}
            ]}],
            "callers":{"user":{"subject":"alice"}},
            "steps":[
                {"caller":"user","now":1,"type":"Ticket","action":{"kind":"create","id":"t","own":{"flag":false}}},
                {"caller":"user","now":2,"type":"Ticket","action":{"kind":"update","key":"t","patch":{"flag":true}}},
                {"caller":"user","now":3,"action":{"kind":"runChanges"},
                 "expect":{"pendingChanges":0,"commands":[{"queuedBy":null},{"queuedBy":null},{"queuedBy":2}]}}
            ]
        })).unwrap();
        assert!(scenario.simulate(None, false).unwrap().passed);
    }

    #[test]
    fn a_full_worker_batch_requires_an_explicit_expectation() {
        let scenario: Scenario =
            serde_json::from_str(include_str!("../../../examples/timers.json")).unwrap();
        let mut base = host(&scenario.types, &[], 0).unwrap();
        for i in 0..=MAX_CHANGES {
            base.store_mut()
                .write_row("Ticket", &i.to_string(), Map::new(), 0);
        }
        let report = scenario.steps[2]
            .run(&mut base, &Caller::default(), 1, None)
            .unwrap();
        assert_eq!(report.outcome["limitReached"], true);
        assert_eq!(report.outcome["pendingChanges"], 1);
        assert!(!matches_outcome(&Map::new(), &report.outcome));
    }

    #[test]
    fn setup_errors_and_forged_worker_commands_are_invalid_input() {
        let mut scenario = lease();
        scenario.steps[0].action =
            json!({"kind": "deadline", "key": "j1", "useId": "Lease", "name": "expire", "at": 0});
        assert!(scenario.simulate(None, false).is_err());
        let mut scenario = lease();
        scenario.steps[0].caller = "missing".into();
        assert!(scenario.simulate(None, false).is_err());
        let mut scenario = lease();
        scenario.types[0].uses[0].config = Some(json!({"ttlMs": 1}));
        assert!(scenario.simulate(None, false).is_err());
    }
}
