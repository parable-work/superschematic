//! How the behaviors that hold a row's own fields compare their values
//! (D16, D104): two values as the engine's `jsonEqual` compares them, with
//! absent and null one value, none, since a merge patch removes a member
//! with null, and two whole numbers by their digits; whether a field holds
//! a value; the order a field that moves one way is held to, in which no
//! value is below every value; and a date-time's epoch milliseconds as the
//! ISO 8601 text a refusal names it by.

use std::cmp::Ordering;

use serde_json::{Map, Number, Value};
use superschematic_rules::{SubRow, View};

use crate::constants::OneWayKind;
use crate::timers::parse_date_time;

/// Read the string members of a validated list, defaulting to an empty list.
pub(crate) fn strings(value: Option<&Value>) -> Vec<String> {
    value
        .and_then(Value::as_array)
        .into_iter()
        .flatten()
        .filter_map(Value::as_str)
        .map(str::to_owned)
        .collect()
}

/// The row a refusal names, with the key when it has one.
pub(crate) fn row<C>(view: &View<'_, C>) -> String {
    match view.key() {
        Some(key) => format!("{} {key}", view.type_name()),
        None => view.type_name().to_owned(),
    }
}

/// On field anchors, include the field in the row's display name.
pub(crate) fn target<C>(view: &View<'_, C>) -> String {
    let row = row(view);
    match view.field() {
        Some(field) => format!("{row}'s {field}"),
        None => row,
    }
}

/// Subtables keyed by increasing number use ten decimal digits so that a
/// string comparison visits their rows in numeric order.
pub(crate) fn key_of(number: i64) -> String {
    format!("{number:010}")
}

pub(crate) fn number_of(row: &SubRow) -> Option<i64> {
    row.key.parse().ok()
}

/// JSON numbers may have a fraction or exponent but must represent an
/// exact signed 64-bit integer. Parse the digits to avoid saturating a
/// float cast or rounding an adjacent Int64 to the same value.
pub(crate) fn whole(value: &Value) -> Option<i64> {
    let number = value.as_number()?;
    if let Some(n) = number.as_i64() {
        return Some(n);
    }
    let text = number.as_str();
    let (mantissa, power) = match text.split_once(['e', 'E']) {
        Some((mantissa, power)) => (mantissa, power.parse::<i32>().ok()?),
        None => (text, 0),
    };
    let (integer, fraction) = mantissa.split_once('.').unwrap_or((mantissa, ""));
    let digits = [integer, fraction].concat();
    let significant = digits.trim_end_matches('0');
    if matches!(significant, "" | "-") {
        return Some(0);
    }
    let zeros = i32::try_from(digits.len() - significant.len()).ok()?;
    let scale = power
        .checked_sub(i32::try_from(fraction.len()).ok()?)?
        .checked_add(zeros)?;
    let multiplier = 10_i64.checked_pow(scale.try_into().ok()?)?;
    significant.parse::<i64>().ok()?.checked_mul(multiplier)
}

/// Column readers for adapters that return BIGINT as decimal text also
/// accept that representation. JSON-only readers use `whole` directly.
pub(crate) fn bigint(value: &Value) -> Option<i64> {
    match value {
        Value::String(text) => text.parse().ok(),
        _ => whole(value),
    }
}

/// Declarative comparisons compare integer spellings before converting
/// decimal expressions to floating point. Their text operands allow spaces.
pub(crate) fn integer_operand(value: &Value) -> Option<i64> {
    match value {
        Value::String(text) => text.trim().parse().ok(),
        _ => value.as_i64(),
    }
}

#[cfg(test)]
mod integer_tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn whole_numbers_are_exact_without_saturation() {
        let parse = |s: &str| whole(&serde_json::from_str(s).unwrap());
        for (s, n) in [
            ("123.00", 123),
            ("1.23e2", 123),
            ("-100E-2", -1),
            ("-0.0", 0),
            ("9007199254740993.0", 9007199254740993),
            ("9223372036854775807", i64::MAX),
            ("-9223372036854775808.00", i64::MIN),
        ] {
            assert_eq!(parse(s), Some(n), "{s}");
        }
        for s in [
            "9223372036854775808",
            "-9223372036854775809",
            "1.0000000000000000001",
            "1e100",
            "1e-100",
            "null",
            "true",
        ] {
            assert_eq!(parse(s), None, "{s}");
        }
    }

    #[test]
    fn only_text_aware_readers_accept_decimal_strings() {
        assert_eq!(whole(&json!("17")), None);
        assert_eq!(bigint(&json!("17")), Some(17));
        assert_eq!(bigint(&json!(" 17 ")), None);
        assert_eq!(bigint(&json!("17.0")), None);
        assert_eq!(bigint(&json!(17.0)), Some(17));
        assert_eq!(integer_operand(&json!(" 17 ")), Some(17));
        assert_eq!(integer_operand(&json!(17.0)), None);
    }
}

/// A number as JavaScript holds it, as JSON: a whole one under 10^21 as
/// its digits, any other its shortest text, null for one JSON cannot
/// write.
pub(crate) fn number_json(value: f64) -> Value {
    if !value.is_finite() {
        return Value::Null;
    }
    // JavaScript writes -0 as 0.
    let value = if value == 0.0 { 0.0 } else { value };
    let text = if value.fract() == 0.0 && value.abs() < 1e21 {
        format!("{value:.0}")
    } else {
        format!("{value}")
    };
    serde_json::from_str::<Number>(&text)
        .map(Value::Number)
        .unwrap_or(Value::Null)
}

// A number a row holds, as JavaScript reads it.
pub(crate) fn number_value(value: &Value) -> Option<f64> {
    match value {
        Value::Number(number) => number
            .as_f64()
            .or_else(|| number.to_string().parse::<f64>().ok()),
        _ => None,
    }
}

/// An object's keys in the order a JavaScript object iterates them: the
/// keys that are array indexes (`0` to 2^32 - 2, with no leading zero)
/// ascending, then the rest in the order they were inserted.
pub(crate) fn js_keys(members: &Map<String, Value>) -> Vec<&str> {
    let index = |key: &str| -> Option<u32> {
        if key.is_empty() || !key.bytes().all(|b| b.is_ascii_digit()) {
            return None;
        }
        if key.len() > 1 && key.starts_with('0') {
            return None;
        }
        key.parse::<u32>().ok().filter(|index| *index != u32::MAX)
    };
    let mut indexes: Vec<(u32, &str)> = Vec::new();
    let mut rest: Vec<&str> = Vec::new();
    for key in members.keys() {
        match index(key) {
            Some(at) => indexes.push((at, key)),
            None => rest.push(key),
        }
    }
    indexes.sort_unstable();
    indexes
        .into_iter()
        .map(|(_, key)| key)
        .chain(rest)
        .collect()
}

/// `JSON.stringify(value)`, compact: an object's members in the order
/// [`js_keys`] gives, a number as JavaScript writes the double it reads.
pub(crate) fn stringify(value: &Value) -> String {
    let mut out = String::new();
    write_js(value, &mut out);
    out
}

fn write_js(value: &Value, out: &mut String) {
    match value {
        Value::Null => out.push_str("null"),
        Value::Bool(flag) => out.push_str(if *flag { "true" } else { "false" }),
        Value::Number(number) => {
            let double = match number.as_i64() {
                Some(whole) => whole as f64,
                None => number.to_string().parse::<f64>().unwrap_or(f64::NAN),
            };
            if !double.is_finite() {
                out.push_str("null");
            } else if double == 0.0 {
                out.push('0');
            } else {
                out.push_str(ryu_js::Buffer::new().format(double));
            }
        }
        Value::String(text) => quote_into(text, out),
        Value::Array(items) => {
            out.push('[');
            for (index, item) in items.iter().enumerate() {
                if index > 0 {
                    out.push(',');
                }
                write_js(item, out);
            }
            out.push(']');
        }
        Value::Object(members) => {
            out.push('{');
            for (index, key) in js_keys(members).into_iter().enumerate() {
                if index > 0 {
                    out.push(',');
                }
                quote_into(key, out);
                out.push(':');
                write_js(&members[key], out);
            }
            out.push('}');
        }
    }
}

// quote_into writes a string literal with JavaScript's escapes.
fn quote_into(text: &str, out: &mut String) {
    out.push('"');
    for c in text.chars() {
        match c {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\u{08}' => out.push_str("\\b"),
            '\u{0c}' => out.push_str("\\f"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            c if (c as u32) < 0x20 => out.push_str(&format!("\\u{:04x}", c as u32)),
            c => out.push(c),
        }
    }
    out.push('"');
}

// A database round trip can turn 1.00 into 1. Trim only insignificant
// zeros, never round a precise decimal or Int64 through an f64.
pub(crate) fn normalize_numbers(value: &mut Value) {
    match value {
        Value::Array(items) => items.iter_mut().for_each(normalize_numbers),
        Value::Object(fields) => fields.values_mut().for_each(normalize_numbers),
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

/// Whether two values that may be absent are one value, as the engine's
/// `js_equal` compares them: absent and null are one value, none; objects
/// by member, arrays in order, numbers by value, anything else as JSON.
/// Two whole numbers compare by their digits, so a `Generic.Int64` past
/// 2^53, which an adapter gives whole, is not one value with its neighbour
/// that rounds to the same double.
pub(crate) fn equal(a: Option<&Value>, b: Option<&Value>) -> bool {
    match (present(a), present(b)) {
        (None, None) => true,
        (Some(a), Some(b)) => json_equal(a, b),
        _ => false,
    }
}

/// Whether an own field holds a value: neither absent nor null. `""` and
/// `[]` are held.
pub(crate) fn held(own: &Map<String, Value>, field: &str) -> bool {
    own.get(field).is_some_and(|value| !value.is_null())
}

/// How two values of a one-way field compare: Less, Equal or Greater, no
/// value below every value; None when either is a value the kind cannot read.
pub(crate) fn one_way_order(
    kind: OneWayKind,
    a: Option<&Value>,
    b: Option<&Value>,
) -> Option<Ordering> {
    match (present(a), present(b)) {
        (None, None) => Some(Ordering::Equal),
        (None, Some(b)) => read(kind, b).map(|_| Ordering::Less),
        (Some(a), None) => read(kind, a).map(|_| Ordering::Greater),
        (Some(a), Some(b)) => read(kind, a)?.compare(&read(kind, b)?),
    }
}

// present is a value that is there: an absent one and a null are none.
fn present(value: Option<&Value>) -> Option<&Value> {
    value.filter(|value| !value.is_null())
}

fn json_equal(a: &Value, b: &Value) -> bool {
    match (a, b) {
        (Value::Number(x), Value::Number(y)) => {
            match (whole_digits(&x.to_string()), whole_digits(&y.to_string())) {
                (Some(x), Some(y)) => x == y,
                _ => match (x.as_f64(), y.as_f64()) {
                    (Some(x), Some(y)) => x == y,
                    _ => x == y,
                },
            }
        }
        (Value::Array(x), Value::Array(y)) => {
            x.len() == y.len() && x.iter().zip(y).all(|(x, y)| json_equal(x, y))
        }
        (Value::Object(x), Value::Object(y)) => {
            x.len() == y.len()
                && x.iter()
                    .all(|(key, value)| y.get(key).is_some_and(|other| json_equal(value, other)))
        }
        _ => a == b,
    }
}

// A value of a one-way field as its kind orders it.
enum Ordered {
    Boolean(bool),
    Whole(i128),
    Number(f64),
}

impl Ordered {
    fn compare(&self, other: &Ordered) -> Option<Ordering> {
        match (self, other) {
            (Ordered::Boolean(a), Ordered::Boolean(b)) => Some(a.cmp(b)),
            (Ordered::Whole(a), Ordered::Whole(b)) => Some(a.cmp(b)),
            (a, b) => a.number()?.partial_cmp(&b.number()?),
        }
    }

    fn number(&self) -> Option<f64> {
        match self {
            Ordered::Boolean(_) => None,
            Ordered::Whole(n) => Some(*n as f64),
            Ordered::Number(n) => Some(*n),
        }
    }
}

// read reads a value as its kind orders it: a boolean (or 0 and 1, as an
// adapter may read one), a number (or a string that holds a decimal
// number, as an adapter may read a BIGINT), or a date-time's epoch
// milliseconds (a whole number, or ISO 8601 text as Timers reads it).
fn read(kind: OneWayKind, value: &Value) -> Option<Ordered> {
    match kind {
        OneWayKind::Boolean => match value {
            Value::Bool(flag) => Some(Ordered::Boolean(*flag)),
            Value::Number(number) => match whole_digits(&number.to_string())? {
                0 => Some(Ordered::Boolean(false)),
                1 => Some(Ordered::Boolean(true)),
                _ => None,
            },
            _ => None,
        },
        OneWayKind::Number => match value {
            Value::Number(number) => numeric(&number.to_string()),
            Value::String(text) if is_decimal(text) => numeric(text),
            _ => None,
        },
        OneWayKind::DateTime => match value {
            Value::Number(number) => whole_digits(&number.to_string()).map(Ordered::Whole),
            Value::String(text) => parse_date_time(text).map(|at| Ordered::Whole(i128::from(at))),
            _ => None,
        },
    }
}

/// The ISO 8601 text of a time in epoch milliseconds, as JavaScript's
/// `toISOString` writes it, the form a table's API gives a date-time in;
/// `None` where `toISOString` throws ([`superschematic_rules::civil::iso_of`]).
pub(crate) use superschematic_rules::civil::iso_of as date_time_text;

// numeric reads a number's text: a whole number as one, any other as the
// double nearest it.
fn numeric(text: &str) -> Option<Ordered> {
    if let Some(n) = whole_digits(text) {
        return Some(Ordered::Whole(n));
    }
    text.parse::<f64>().ok().map(Ordered::Number)
}

// whole reads text that is a whole number, digits with an optional minus.
fn whole_digits(text: &str) -> Option<i128> {
    let digits = text.strip_prefix('-').unwrap_or(text);
    if digits.is_empty() || !digits.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    text.parse().ok()
}

// is_decimal says whether text is `-?[0-9]+(\.[0-9]+)?`.
fn is_decimal(text: &str) -> bool {
    let digits = text.strip_prefix('-').unwrap_or(text);
    let (whole, fraction) = match digits.split_once('.') {
        Some((whole, fraction)) => (whole, Some(fraction)),
        None => (digits, None),
    };
    let all = |part: &str| !part.is_empty() && part.bytes().all(|b| b.is_ascii_digit());
    all(whole) && fraction.is_none_or(all)
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn absent_and_null_are_one_value() {
        assert!(equal(None, Some(&Value::Null)));
        assert!(equal(Some(&json!(5)), Some(&json!(5.0))));
        assert!(equal(
            Some(&json!({"a": [1, 2]})),
            Some(&json!({"a": [1.0, 2]}))
        ));
        assert!(!equal(
            Some(&json!({"a": [1, 2]})),
            Some(&json!({"a": [2, 1]}))
        ));
        assert!(!equal(Some(&json!("")), None));
        assert!(!equal(
            Some(&json!(9_007_199_254_740_993_i64)),
            Some(&json!(9_007_199_254_740_992_i64))
        ));
        assert!(equal(
            Some(&json!(9_007_199_254_740_993_i64)),
            Some(&json!(9_007_199_254_740_993_u64))
        ));
        let own = json!({"a": "", "b": [], "c": 0, "d": null});
        let own = own.as_object().expect("an object");
        for field in ["a", "b", "c"] {
            assert!(held(own, field), "{field}");
        }
        assert!(!held(own, "d") && !held(own, "e"));
    }

    #[test]
    fn a_date_time_is_written_as_javascripts_to_iso_string_writes_it() {
        // Each recorded from Node.js's Date.prototype.toISOString.
        for (ms, text) in [
            (0, Some("1970-01-01T00:00:00.000Z")),
            (1_767_225_600_000, Some("2026-01-01T00:00:00.000Z")),
            (1_769_904_000_123, Some("2026-02-01T00:00:00.123Z")),
            (951_782_400_000, Some("2000-02-29T00:00:00.000Z")),
            (-1, Some("1969-12-31T23:59:59.999Z")),
            (-62_198_755_200_000, Some("-000001-01-01T00:00:00.000Z")),
            (253_402_300_800_000, Some("+010000-01-01T00:00:00.000Z")),
            (8_640_000_000_000_000, Some("+275760-09-13T00:00:00.000Z")),
            (8_640_000_000_000_001, None),
        ] {
            assert_eq!(date_time_text(ms).as_deref(), text, "{ms}");
            if let Some(text) = text {
                assert_eq!(crate::timers::parse_date_time(text), Some(ms), "{text}");
            }
        }
    }

    #[test]
    fn no_value_is_below_every_value() {
        let order = |kind, a: Value, b: Value| one_way_order(kind, Some(&a), Some(&b));
        assert_eq!(
            order(OneWayKind::Boolean, json!(false), json!(true)),
            Some(Ordering::Less)
        );
        assert_eq!(
            order(OneWayKind::Boolean, json!(1), json!(false)),
            Some(Ordering::Greater)
        );
        assert_eq!(
            order(OneWayKind::Boolean, json!(null), json!(false)),
            Some(Ordering::Less)
        );
        assert_eq!(
            order(OneWayKind::Boolean, json!(true), json!(null)),
            Some(Ordering::Greater)
        );
        assert_eq!(
            order(OneWayKind::Boolean, json!(null), json!(null)),
            Some(Ordering::Equal)
        );
        assert_eq!(order(OneWayKind::Boolean, json!(2), json!(true)), None);
        assert_eq!(
            order(OneWayKind::Number, json!(2), json!(1.5)),
            Some(Ordering::Greater)
        );
        assert_eq!(
            order(OneWayKind::Number, json!(2), json!(2.0)),
            Some(Ordering::Equal)
        );
        assert_eq!(
            order(
                OneWayKind::Number,
                json!("9007199254740993"),
                json!(9_007_199_254_740_992_i64)
            ),
            Some(Ordering::Greater)
        );
        assert_eq!(
            order(OneWayKind::Number, json!("-1.5"), json!(-1)),
            Some(Ordering::Less)
        );
        assert_eq!(order(OneWayKind::Number, json!("1e3"), json!(1)), None);
        assert_eq!(order(OneWayKind::Number, json!(true), json!(1)), None);
        assert_eq!(
            order(
                OneWayKind::DateTime,
                json!("2026-01-01T00:00:00Z"),
                json!(1_767_225_600_001_i64)
            ),
            Some(Ordering::Less)
        );
        assert_eq!(order(OneWayKind::DateTime, json!(1.5), json!(2)), None);
        assert_eq!(order(OneWayKind::DateTime, json!("soon"), json!(2)), None);
        assert_eq!(
            one_way_order(OneWayKind::Number, None, Some(&json!("x"))),
            None
        );
    }
}
