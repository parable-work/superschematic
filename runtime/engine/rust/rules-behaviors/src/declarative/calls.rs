//! Same-row calls in an operation's ordered effects. A label is local to
//! this invocation, and only a preceding call can supply an argument.
//! Restricting targets to the core's built-ins keeps the declaration
//! graph acyclic even when several declared behaviors share a row.

use std::collections::BTreeMap;

use serde_json::{json, Map, Value};
use superschematic_rules::{ConfigTarget, Cx, Hook, Refusal};

use super::{unknown, DeclarativeConfig, Effect, Env, Operand};
use crate::{lease, NAMES};

const MAX_CALLS: usize = 16;

pub(super) type Results = BTreeMap<String, Value>;

#[derive(Clone, Debug)]
pub(super) struct Call {
    use_id: String,
    operation: String,
    params: Vec<(String, Argument)>,
    label: Option<String>,
    lease_from: Option<String>,
}

// A result is local to an operation. Its later calls, event effects and
// return value can read it. Guards and reactions never see intermediates.
#[derive(Clone, Debug)]
pub(super) enum Argument {
    Operand(Operand),
    Result { label: String, path: String },
}

fn name(value: &Value, at: &str) -> Result<String, String> {
    value
        .as_str()
        .filter(|s| !s.is_empty())
        .map(str::to_owned)
        .ok_or_else(|| format!("{at} is a nonempty string"))
}

fn earlier_calls(effects: &[Effect]) -> impl Iterator<Item = &Call> {
    effects.iter().filter_map(|effect| match effect {
        Effect::Call(call) => Some(call),
        _ => None,
    })
}

fn labeled<'a>(effects: &'a [Effect], label: &str) -> Option<&'a Call> {
    earlier_calls(effects).find(|call| call.label.as_deref() == Some(label))
}

impl Argument {
    pub(super) fn parse(raw: &Value, at: &str, earlier: &[Effect]) -> Result<Self, String> {
        let Some(fields) = raw.as_object().filter(|obj| obj.contains_key("result")) else {
            return Operand::parse(raw, at).map(Self::Operand);
        };
        unknown(at, fields, &["path", "result"])?;
        let label = name(&fields["result"], &format!("{at}.result"))?;
        if labeled(earlier, &label).is_none() {
            return Err(format!("{at}.result names no earlier call labeled {label}"));
        }
        let path = match raw.get("path") {
            None => String::new(),
            Some(Value::String(path)) if valid_pointer(path) => path.clone(),
            _ => return Err(format!("{at}.path is a JSON pointer")),
        };
        Ok(Self::Result { label, path })
    }

    pub(super) fn members(&self, add: &mut dyn FnMut(&str)) {
        if let Self::Operand(operand) = self {
            operand.members(add);
        }
    }

    pub(super) fn value(&self, env: &Env<'_>, results: &Results) -> Hook<Option<Value>> {
        match self {
            Self::Operand(operand) => Ok(env.value(operand)),
            Self::Result { label, path } => {
                let value = results
                    .get(label)
                    .and_then(|result| result.pointer(path))
                    .ok_or_else(|| {
                        Refusal::invalid_argument(format!(
                            "the result of call {label} has no value at {path}"
                        ))
                    })?;
                Ok(Some(value.clone()))
            }
        }
    }
}

// RFC 6901: the empty string names the whole document. Within a segment
// '~' escapes only '~' and '/', as '~0' and '~1'.
fn valid_pointer(path: &str) -> bool {
    path.is_empty()
        || (path.starts_with('/')
            && path
                .split('~')
                .skip(1)
                .all(|part| part.starts_with(['0', '1'])))
}

impl Call {
    pub(super) fn parse(raw: &Value, at: &str, earlier: &[Effect]) -> Result<Self, String> {
        let Some(fields) = raw.as_object() else {
            return Err(format!("{at} is an object naming a use and operation"));
        };
        unknown(
            at,
            fields,
            &["as", "leaseFrom", "operation", "params", "use"],
        )?;
        if earlier_calls(earlier).count() >= MAX_CALLS {
            return Err(format!(
                "{at} exceeds the limit of {MAX_CALLS} calls per operation"
            ));
        }
        let use_id = name(&raw["use"], &format!("{at}.use"))?;
        let operation = name(&raw["operation"], &format!("{at}.operation"))?;
        let label = fields
            .get("as")
            .map(|v| name(v, &format!("{at}.as")))
            .transpose()?;
        if let Some(label) = &label {
            if labeled(earlier, label).is_some() {
                return Err(format!("{at}.as repeats the label {label}"));
            }
        }
        let lease_from = fields
            .get("leaseFrom")
            .map(|v| name(v, &format!("{at}.leaseFrom")))
            .transpose()?;
        if let Some(label) = &lease_from {
            if !labeled(earlier, label)
                .is_some_and(|call| call.use_id == lease::NAME && call.operation == lease::ACQUIRE)
            {
                return Err(format!("{at}.leaseFrom must name an earlier Lease.acquire"));
            }
        }
        let mut params = Vec::new();
        if let Some(given) = fields.get("params") {
            let Some(members) = given.as_object() else {
                return Err(format!("{at}.params is an object of operands"));
            };
            for (key, raw) in members {
                params.push((
                    key.clone(),
                    Argument::parse(raw, &format!("{at}.params.{key}"), earlier)?,
                ));
            }
        }
        Ok(Self {
            use_id,
            operation,
            params,
            label,
            lease_from,
        })
    }

    pub(super) fn members(&self, add: &mut dyn FnMut(&str)) {
        for (_, arg) in &self.params {
            arg.members(add);
        }
    }

    pub(super) fn check(&self, target: &ConfigTarget<'_>, at: &str) -> Result<(), String> {
        let id = &self.use_id;
        let Some(entry) = target.uses().iter().find(|entry| entry.id() == id) else {
            return Err(format!(
                "{at}.use names no use {id} on {}",
                target.type_name()
            ));
        };
        if id == target.use_id() || !NAMES.contains(&entry.behavior.as_str()) {
            return Err(format!(
                "{at}.use must name another use of a built-in behavior"
            ));
        }
        let op = &self.operation;
        if !target
            .declaration(&entry.behavior)
            .and_then(|declared| declared.find_operation(op))
            .is_some_and(|operation| !operation.beside)
        {
            return Err(format!(
                "{at}.operation names no ordinary row operation {op} of {id}"
            ));
        }
        if self.lease_from.is_some()
            && !target
                .uses()
                .iter()
                .any(|entry| entry.id() == lease::NAME && entry.behavior == lease::NAME)
        {
            return Err(format!("{at}.leaseFrom requires the type's Lease use"));
        }
        Ok(())
    }

    pub(super) fn invoke(
        &self,
        cx: &Cx<'_, DeclarativeConfig>,
        env: &Env<'_>,
        results: &mut Results,
    ) -> Hook<()> {
        let mut params = Map::new();
        for (key, arg) in &self.params {
            if let Some(value) = arg.value(env, results)? {
                params.insert(key.clone(), value);
            }
        }
        let params = Value::Object(params);
        let result = if let Some(label) = &self.lease_from {
            let token = results
                .get(label)
                .and_then(|result| result.get("token"))
                .ok_or_else(|| cx.defect(format!("Lease.acquire call {label} gave no token")))?;
            cx.call_as_caller_with_precondition(
                &self.use_id,
                &self.operation,
                &params,
                lease::NAME,
                &json!({ "token": token }),
            )?
        } else {
            cx.call_as_caller(&self.use_id, &self.operation, &params)?
        };
        if let Some(label) = &self.label {
            results.insert(label.clone(), result);
        }
        Ok(())
    }
}
