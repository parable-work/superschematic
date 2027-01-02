//! Row values shared by the repository-backed services.
use std::time::{SystemTime, UNIX_EPOCH};

use serde_json::{json, Value};

use super::{rfc3339_millis, FindOptions, Values, WriteOptions};

pub(super) fn obj(value: Value) -> Values {
    match value {
        Value::Object(map) => map,
        _ => Values::new(),
    }
}

pub(super) fn eq(value: impl Into<Value>) -> Value {
    json!({ "eq": value.into() })
}

pub(super) fn string(row: &Values, member: &str) -> String {
    match row.get(member) {
        Some(Value::String(text)) => text.clone(),
        Some(Value::Null) | None => String::new(),
        Some(other) => other.to_string(),
    }
}

pub(super) fn opt(row: &Values, member: &str) -> Option<String> {
    Some(string(row, member)).filter(|text| !text.is_empty())
}

pub(super) fn number(row: &Values, member: &str) -> i64 {
    as_number(row.get(member))
}

pub(super) fn as_number(value: Option<&Value>) -> i64 {
    match value {
        Some(Value::Number(n)) => n
            .as_i64()
            .or_else(|| n.as_f64().map(|f| f as i64))
            .unwrap_or(0),
        Some(Value::String(s)) => s.parse().unwrap_or(0),
        _ => 0,
    }
}

pub(super) fn at_text(time: SystemTime) -> Value {
    Value::String(rfc3339_millis(time))
}

pub(super) fn many(limit: u32) -> FindOptions {
    FindOptions {
        limit: Some(limit),
        skip_count: true,
        ..FindOptions::default()
    }
}

pub(super) fn key(id: &str) -> Value {
    Value::String(id.to_owned())
}

pub(super) fn millis(time: SystemTime) -> i64 {
    time.duration_since(UNIX_EPOCH)
        .map_or(0, |d| i64::try_from(d.as_millis()).unwrap_or(i64::MAX))
}

pub(super) fn string_items(value: Option<&Value>) -> Option<impl Iterator<Item = &str>> {
    Some(value?.as_array()?.iter().filter_map(Value::as_str))
}

pub(super) fn strings(value: Option<&Value>) -> Option<Vec<String>> {
    Some(string_items(value)?.map(str::to_owned).collect())
}

pub(super) fn none() -> WriteOptions {
    WriteOptions::default()
}

#[cfg(test)]
pub(super) fn string_list(value: &Value) -> Vec<String> {
    strings(Some(value)).unwrap_or_default()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn numeric_fields_accept_json_numbers_and_integer_text() {
        let row = obj(json!({"float": -3.75, "integer": 19, "text": "21", "other": false}));
        assert_eq!(number(&row, "float"), -3);
        assert_eq!(number(&row, "integer"), 19);
        assert_eq!(number(&row, "text"), 21);
        assert_eq!(number(&row, "other"), 0);
        assert_eq!(number(&row, "missing"), 0);
    }

    #[test]
    fn absent_lists_allow_fallbacks_while_empty_lists_override_them() {
        let row = obj(json!({"unset": null, "empty": [], "mixed": ["a", 1, "b"]}));
        assert_eq!(strings(row.get("missing")), None);
        assert_eq!(strings(row.get("unset")), None);
        assert_eq!(strings(row.get("empty")), Some(vec![]));
        assert_eq!(
            strings(row.get("mixed")),
            Some(vec!["a".into(), "b".into()])
        );
    }
}
