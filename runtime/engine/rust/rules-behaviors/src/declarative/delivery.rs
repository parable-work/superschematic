//! An event can be queued immediately or scheduled once per row, use
//! and kind. The payload is a typed snapshot taken in the operation.
//! No rule is evaluated as the worker when the deadline falls due.

use std::collections::BTreeSet;

use serde_json::{Map, Value};
use superschematic_rules::{Cx, Hook, Refusal};

use super::{
    listed, unknown, Argument, DeclarativeConfig, Declared, Effect, Env, Operand, Results,
};
use crate::ajv;

const MAX_EFFECTS: usize = 16;
const MAX_BYTES: usize = 64 * 1024;
const MAX_DELAY_MS: i64 = 365 * 24 * 60 * 60 * 1000;

#[derive(Clone, Debug)]
pub(super) enum Delivery {
    Clear(String),
    Event {
        kind: String,
        payload: Vec<(String, Argument)>,
        after_ms: Option<Argument>,
    },
}

// The core also loads declaration files directly, without the compiler.
// Hold events to the registry's closed object schema and camelCase kind.
pub(super) fn check_events(file: &Value) -> Result<(), String> {
    if file.get("events").is_some_and(|events| !events.is_array()) {
        return Err("events is a list".into());
    }
    let mut seen = BTreeSet::new();
    for (i, event) in listed(file, "events").enumerate() {
        let kind = event["kind"].as_str().unwrap_or_default();
        if !kind.as_bytes().first().is_some_and(u8::is_ascii_lowercase)
            || !kind.bytes().all(|b| b.is_ascii_alphanumeric())
        {
            return Err(format!("events[{i}].kind must be a camelCase event name"));
        }
        if !seen.insert(kind) {
            return Err(format!("events declares {kind} twice"));
        }
        let schema = &event["payloadSchema"];
        if schema["type"] != "object" {
            return Err(format!(
                "events[{i}].payloadSchema must be an object schema"
            ));
        }
        check_schema(schema, &format!("events[{i}].payloadSchema"))?;
    }
    Ok(())
}

// ajv checks values. Reject unsupported schema keywords here so authors
// never rely on a payload constraint that the interpreter would skip.
fn check_schema(schema: &Value, at: &str) -> Result<(), String> {
    let Some(fields) = schema.as_object() else {
        return Err(format!("{at} must declare a type"));
    };
    for (key, value) in fields {
        let valid = match key.as_str() {
            "type" | "description" | "title" => value.is_string(),
            "enum" => value.as_array().is_some_and(|items| !items.is_empty()),
            "const" => true,
            "minimum" | "maximum" => value.is_number(),
            "minLength" | "maxLength" | "minItems" | "maxItems" | "minProperties"
            | "maxProperties" => value.is_u64(),
            "properties" => value.is_object(),
            "required" => value.as_array().is_some_and(|names| {
                names.iter().all(|name| {
                    name.as_str()
                        .is_some_and(|name| schema["properties"].get(name).is_some())
                })
            }),
            "additionalProperties" => value == false,
            "items" => value.is_object(),
            _ => return Err(format!("{at} does not support {key}")),
        };
        if !valid {
            return Err(format!("{at}.{key} is invalid"));
        }
    }
    match schema["type"].as_str() {
        Some("object") => {
            if schema["additionalProperties"] != false {
                return Err(format!("{at} requires additionalProperties: false"));
            }
            if let Some(properties) = schema["properties"].as_object() {
                for (key, field) in properties {
                    check_schema(field, &format!("{at}.properties.{key}"))?;
                }
            }
        }
        Some("array") => check_schema(&schema["items"], &format!("{at}.items"))?,
        Some("integer" | "number" | "string" | "boolean" | "null") => {}
        _ => return Err(format!("{at} must declare a supported type")),
    }
    Ok(())
}

fn schema_for<'a>(file: &'a Value, kind: &str) -> Option<&'a Value> {
    listed(file, "events")
        .find(|event| event["kind"] == kind)
        .map(|event| &event["payloadSchema"])
}

pub(super) fn check_payload(file: &Value, kind: &str, payload: &Value) -> Hook<()> {
    let schema = schema_for(file, kind)
        .ok_or_else(|| Refusal::invalid_argument(format!("undeclared event {kind}")))?;
    if !serde_json::to_vec(payload).is_ok_and(|bytes| bytes.len() <= MAX_BYTES) {
        return Err(Refusal::invalid_argument(format!(
            "event {kind} payload exceeds {MAX_BYTES} bytes"
        ))
        .into());
    }
    if let Some(issue) = ajv::issues(schema, payload, ajv::Words::Params).first() {
        return Err(Refusal::invalid_argument(format!(
            "event {kind} payload{}: {}",
            issue.path, issue.message
        ))
        .into());
    }
    Ok(())
}

fn delay(value: &Value) -> Option<i64> {
    value.as_i64().filter(|ms| (1..=MAX_DELAY_MS).contains(ms))
}

impl Delivery {
    pub(super) fn parse(
        effect: &str,
        raw: &Value,
        at: &str,
        declared: &Declared<'_>,
        earlier: &[Effect],
    ) -> Result<Self, String> {
        if earlier
            .iter()
            .filter(|effect| matches!(effect, Effect::Delivery(_)))
            .count()
            >= MAX_EFFECTS
        {
            return Err(format!(
                "{at} exceeds the limit of {MAX_EFFECTS} event effects per operation"
            ));
        }
        let Some(fields) = raw.as_object() else {
            return Err(format!("{at} is an object naming an event kind"));
        };
        let keys: &[&str] = match effect {
            "arm" => &["afterMs", "kind", "payload"],
            "clear" => &["kind"],
            _ => &["kind", "payload"],
        };
        unknown(at, fields, keys)?;
        let kind = raw["kind"].as_str().unwrap_or_default();
        let Some(schema) = schema_for(declared.file, kind) else {
            return Err(format!("{at}.kind must name a declared event"));
        };
        if effect != "emit" && !declared.declaration.arms_deadlines {
            return Err(format!("{at} requires armsDeadlines: true"));
        }
        if effect == "clear" {
            return Ok(Self::Clear(kind.to_owned()));
        }
        let after_ms = if effect == "arm" {
            let arg = Argument::parse(&raw["afterMs"], &format!("{at}.afterMs"), earlier)?;
            if matches!(&arg, Argument::Operand(Operand::Literal(ms)) if delay(ms).is_none()) {
                return Err(format!(
                    "{at}.afterMs must be an integer in 1..={MAX_DELAY_MS}"
                ));
            }
            Some(arg)
        } else {
            None
        };
        let mut payload = Vec::new();
        if let Some(given) = fields.get("payload") {
            let Some(members) = given.as_object() else {
                return Err(format!("{at}.payload is an object of operands"));
            };
            for (key, raw) in members {
                let Some(property) = schema["properties"].get(key) else {
                    return Err(format!("{at}.payload.{key} is not declared by {kind}"));
                };
                let arg = Argument::parse(raw, &format!("{at}.payload.{key}"), earlier)?;
                if let Argument::Operand(Operand::Literal(value)) = &arg {
                    if !ajv::valid(property, value) {
                        return Err(format!(
                            "{at}.payload.{key} does not match {kind}'s payloadSchema"
                        ));
                    }
                }
                payload.push((key.clone(), arg));
            }
        }
        for key in listed(schema, "required").filter_map(Value::as_str) {
            if raw["payload"].get(key).is_none() {
                return Err(format!("{at}.payload requires {key} for {kind}"));
            }
        }
        Ok(Self::Event {
            kind: kind.to_owned(),
            payload,
            after_ms,
        })
    }

    pub(super) fn arms(&self, name: &str) -> bool {
        matches!(self, Self::Event { kind, after_ms: Some(_), .. } if name == kind)
    }

    pub(super) fn members(&self, add: &mut dyn FnMut(&str)) {
        if let Self::Event {
            payload, after_ms, ..
        } = self
        {
            for (_, value) in payload {
                value.members(add);
            }
            if let Some(ms) = after_ms {
                ms.members(add);
            }
        }
    }

    pub(super) fn apply(
        &self,
        cx: &Cx<'_, DeclarativeConfig>,
        file: &Value,
        env: &Env<'_>,
        results: &Results,
    ) -> Hook<()> {
        match self {
            Self::Clear(kind) => cx.clear(kind),
            Self::Event {
                kind,
                payload,
                after_ms,
            } => {
                let mut object = Map::new();
                for (key, arg) in payload {
                    if let Some(value) = arg.value(env, results)? {
                        object.insert(key.clone(), value);
                    }
                }
                let value = Value::Object(object);
                check_payload(file, kind, &value)?;
                if let Some(ms) = after_ms {
                    let at = ms.value(env, results)?.as_ref().and_then(delay)
                        .and_then(|ms| cx.now().checked_add(ms))
                        .ok_or_else(|| Refusal::invalid_argument(format!(
                            "arm {kind}: afterMs must be an integer in 1..={MAX_DELAY_MS} giving a valid deadline"
                        )))?;
                    cx.arm(kind, at, value)
                } else {
                    cx.emit(kind, value)
                }
            }
        }
    }
}
