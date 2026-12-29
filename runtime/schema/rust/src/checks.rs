//! What a `@check` answers for one JSON value, as the generated Go,
//! TypeScript and Python validators answer it.
//! `testdata/check_vectors.json` holds the answers.

use std::cmp::Ordering;
use std::collections::BTreeMap;

use serde_json::{Map, Value};

use crate::errors::ValidationErrors;

/// A `@check` declaration, each field by its wire name.
#[derive(Debug, Clone)]
struct Check {
    name: String,
    when: Option<Map<String, Value>>,
    require: Map<String, Value>,
    message: String,
    /// The class whose view the value is, when the check is that class's.
    /// What a value of a view leaves out is unchanged and not empty, so the
    /// check says nothing of one that lacks a field it reads.
    from: String,
    kinds: BTreeMap<String, Kind>,
}

impl Check {
    /// Reads a declaration in its JSON form, or None for a value that is
    /// none.
    fn read(declaration: &Value) -> Option<Self> {
        let text = |key: &str| Some(declaration.get(key)?.as_str()?.to_owned());
        let mut kinds = BTreeMap::new();
        for (field, kind) in declaration.get("kinds")?.as_object()? {
            kinds.insert(field.clone(), Kind::read(kind.as_str()?)?);
        }
        Some(Self {
            name: text("name")?,
            when: declaration.get("when").and_then(Value::as_object).cloned(),
            require: declaration.get("require")?.as_object()?.clone(),
            message: text("message")?,
            from: text("from").unwrap_or_default(),
            kinds,
        })
    }
}

/// How two values of a field compare. The field's declared type decides it.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Kind {
    Whole,
    Decimal,
    Float,
    Time,
    Day,
    Bool,
    Text,
    Id,
    Presence,
    Json,
}

impl Kind {
    fn read(name: &str) -> Option<Self> {
        Some(match name {
            "whole" => Self::Whole,
            "decimal" => Self::Decimal,
            "float" => Self::Float,
            "time" => Self::Time,
            "day" => Self::Day,
            "bool" => Self::Bool,
            "text" => Self::Text,
            "id" => Self::Id,
            "presence" => Self::Presence,
            "json" => Self::Json,
            _ => return None,
        })
    }
}

/// An error of a check: the field it stands under, the validator it names
/// and its message.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct CheckRefusal<'a> {
    pub field: &'a str,
    pub validator: &'a str,
    pub message: &'a str,
}

/// The `@check` declarations of one type.
#[derive(Debug, Clone)]
pub struct Checks {
    checks: Vec<Check>,
    /// The to-one relations the checks read, each with the field of the
    /// related object that holds its id: the value a check compares.
    relations: Vec<(&'static str, &'static str)>,
}

impl Checks {
    /// Reads the declarations a generated validator carries.
    ///
    /// # Panics
    ///
    /// Panics on a text that is no declaration, which no generator writes.
    pub fn new(declarations: &[&str], relations: &[(&'static str, &'static str)]) -> Self {
        let read = |text: &&str| match serde_json::from_str(text)
            .ok()
            .as_ref()
            .and_then(Check::read)
        {
            Some(check) => check,
            None => panic!("a generated check does not read: {text}"),
        };
        Self {
            checks: declarations.iter().map(read).collect(),
            relations: relations.to_vec(),
        }
    }

    /// Judges value and adds the errors of the checks that refuse it.
    /// errors holds those of the value's own fields so far.
    pub fn judge(&self, value: &Value, errors: &mut ValidationErrors) {
        let paths: Vec<String> = errors.iter().map(|(path, _)| path.clone()).collect();
        for refusal in self.refused(value, paths.iter().map(String::as_str)) {
            errors.add(refusal.field, refusal.validator, refusal.message);
        }
    }

    /// The errors of the checks that refuse value, one under each field
    /// that `require` tests. errors are the paths of the errors of the
    /// value's own fields (`tags[0]`): a check that reads such a field is
    /// not judged, since that field holds nothing to compare.
    pub fn refused<'a>(
        &'a self,
        value: &Value,
        errors: impl Iterator<Item = &'a str>,
    ) -> Vec<CheckRefusal<'a>> {
        let Some(object) = value.as_object() else {
            return Vec::new();
        };
        let failed: Vec<&str> = errors
            .filter_map(|path| path.split(['.', '[']).next())
            .collect();
        let mut refusals = Vec::new();
        for check in &self.checks {
            let judge = Judge {
                kinds: &check.kinds,
                relations: &self.relations,
                object,
            };
            if check
                .kinds
                .keys()
                .any(|field| failed.contains(&field.as_str()))
                || judge.allows(check)
            {
                continue;
            }
            let mut under = Vec::new();
            tested(&check.require, &mut under);
            under.sort_unstable();
            under.dedup();
            refusals.extend(under.into_iter().map(|field| CheckRefusal {
                field,
                validator: &check.name,
                message: &check.message,
            }));
        }
        refusals
    }
}

/// Adds the fields a condition tests. One that is only compared with is
/// none.
fn tested<'a>(condition: &'a Map<String, Value>, into: &mut Vec<&'a str>) {
    for (key, part) in condition {
        match key.as_str() {
            "allOf" | "anyOf" => {
                for each in parts(part) {
                    tested(each, into);
                }
            }
            "hasValue" => {
                for (_, list) in part.as_object().into_iter().flatten() {
                    into.extend(names(list));
                }
            }
            _ => into.push(key),
        }
    }
}

fn parts(list: &Value) -> impl Iterator<Item = &Map<String, Value>> {
    list.as_array()
        .into_iter()
        .flatten()
        .filter_map(Value::as_object)
}

fn names(list: &Value) -> impl Iterator<Item = &str> {
    list.as_array()
        .into_iter()
        .flatten()
        .filter_map(Value::as_str)
}

/// Judges one object by one check.
struct Judge<'a> {
    kinds: &'a BTreeMap<String, Kind>,
    relations: &'a [(&'static str, &'static str)],
    object: &'a Map<String, Value>,
}

impl<'a> Judge<'a> {
    fn allows(&self, check: &Check) -> bool {
        if !check.from.is_empty()
            && check
                .kinds
                .keys()
                .any(|field| !self.object.contains_key(field))
        {
            return true;
        }
        check.when.as_ref().is_some_and(|when| !self.holds(when)) || self.holds(&check.require)
    }

    /// The field's value, or None when it has none. An empty text and an
    /// empty list are values, and null is one only in a field that holds
    /// any JSON.
    fn value(&self, field: &str) -> Option<&'a Value> {
        let mut value = self.object.get(field)?;
        if let Some((_, key)) = self
            .relations
            .iter()
            .find(|(relation, _)| *relation == field)
        {
            if let Some(related) = value.as_object() {
                value = related.get(*key)?;
            }
        }
        (!value.is_null() || self.kinds.get(field) == Some(&Kind::Json)).then_some(value)
    }

    fn holds(&self, condition: &Map<String, Value>) -> bool {
        condition.iter().all(|(key, part)| match key.as_str() {
            "allOf" => parts(part).all(|each| self.holds(each)),
            "anyOf" => parts(part).any(|each| self.holds(each)),
            "hasValue" => part.as_object().into_iter().flatten().all(|(word, list)| {
                let there = names(list)
                    .filter(|field| self.value(field).is_some())
                    .count();
                match word.as_str() {
                    "exactlyOne" => there == 1,
                    _ => there == 0 || there == names(list).count(),
                }
            }),
            // A value alone is what the field must equal.
            field => part.as_object().map_or_else(
                || self.test(field, "eq", part),
                |tests| {
                    tests
                        .iter()
                        .all(|(word, operand)| self.test(field, word, operand))
                },
            ),
        })
    }

    fn test(&self, field: &str, word: &str, operand: &Value) -> bool {
        let value = self.value(field);
        let kind = self.kinds.get(field).copied().unwrap_or(Kind::Text);
        let among = || {
            let entries = operand.as_array().into_iter().flatten();
            value.is_some_and(|value| {
                entries
                    .into_iter()
                    .any(|entry| compare(value, entry, kind) == Ordering::Equal)
            })
        };
        match word {
            "isNull" => return operand.as_bool() == Some(value.is_none()),
            "in" => return among(),
            "notIn" => return !among(),
            "between" => {
                let (low, high) = (
                    operand.get(0).unwrap_or(&Value::Null),
                    operand.get(1).unwrap_or(&Value::Null),
                );
                return self.test(field, "gte", low) && self.test(field, "lte", high);
            }
            _ => {}
        }
        let other = match operand.get("field").and_then(Value::as_str) {
            Some(other) => self.value(other),
            None => Some(operand),
        };
        let (Some(value), Some(other)) = (value, other) else {
            // One side with a value and one without are not the same, and
            // nothing else is true of them.
            return word == "ne" && value.is_some() != other.is_some();
        };
        let order = compare(value, other, kind);
        match word {
            "eq" => order.is_eq(),
            "ne" => order.is_ne(),
            "gt" => order.is_gt(),
            "gte" => order.is_ge(),
            "lt" => order.is_lt(),
            "lte" => order.is_le(),
            _ => false,
        }
    }
}

fn compare(a: &Value, b: &Value, kind: Kind) -> Ordering {
    let (a, b) = (text(a), text(b));
    match kind {
        Kind::Whole | Kind::Decimal => digits(&a).cmp(&digits(&b)),
        Kind::Float => {
            let number = |text: &str| text.parse::<f64>().unwrap_or(f64::NAN);
            number(&a)
                .partial_cmp(&number(&b))
                .unwrap_or(Ordering::Equal)
        }
        Kind::Time => milliseconds(&a).cmp(&milliseconds(&b)),
        Kind::Id => id(&a).cmp(&id(&b)),
        Kind::Day | Kind::Bool | Kind::Text | Kind::Presence | Kind::Json => a.cmp(&b),
    }
}

const BASE62: &[u8; 62] = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";

/// An id as the hexadecimal digits of its UUID, whichever of its two forms
/// `text` is: the one with hyphens, whose letters may be large or small, or
/// the short one in base 62, which tells large letters from small.
fn id(text: &str) -> String {
    let digits = text.replace('-', "").to_ascii_lowercase();
    if digits.len() == 32 && digits.bytes().all(|digit| digit.is_ascii_hexdigit()) {
        return digits;
    }
    if text.is_empty() || text.len() > 22 {
        return text.to_owned();
    }
    let number = text.bytes().try_fold(0_u128, |number, letter| {
        let digit = BASE62.iter().position(|each| *each == letter)?;
        number
            .checked_mul(62)?
            .checked_add(u128::try_from(digit).ok()?)
    });
    number.map_or_else(|| text.to_owned(), |number| format!("{number:032x}"))
}

/// A value's text: what it is in JSON, without quotes.
fn text(value: &Value) -> String {
    match value {
        Value::String(text) => text.clone(),
        other => other.to_string(),
    }
}

/// An exact number by its digits, which order as the number does: a
/// negative one below every other, then the digits before the point by
/// their count and themselves, then those after it.
#[derive(PartialEq, Eq)]
struct Digits {
    negative: bool,
    whole: String,
    part: String,
}

impl Ord for Digits {
    fn cmp(&self, other: &Self) -> Ordering {
        if self.negative != other.negative {
            return other.negative.cmp(&self.negative);
        }
        let size = (self.whole.len(), &self.whole, &self.part).cmp(&(
            other.whole.len(),
            &other.whole,
            &other.part,
        ));
        if self.negative {
            size.reverse()
        } else {
            size
        }
    }
}

impl PartialOrd for Digits {
    fn partial_cmp(&self, other: &Self) -> Option<Ordering> {
        Some(self.cmp(other))
    }
}

fn digits(text: &str) -> Digits {
    let text = text.trim();
    let negative = text.starts_with('-');
    let text = text.trim_start_matches(['+', '-']);
    let (number, exponent) = match text.split_once(['e', 'E']) {
        Some((number, exponent)) => (number, exponent.parse::<i64>().unwrap_or(0)),
        None => (text, 0),
    };
    let (before, after) = number.split_once('.').unwrap_or((number, ""));
    let point = i64::try_from(before.len()).unwrap_or(0) + exponent;
    let mut all = String::from(before);
    all.push_str(after);
    if point < 0 {
        all.insert_str(0, &"0".repeat(usize::try_from(-point).unwrap_or(0)));
    }
    let point = usize::try_from(point.max(0)).unwrap_or(0);
    while all.len() < point {
        all.push('0');
    }
    let (whole, part) = all.split_at(point);
    let (whole, part) = (whole.trim_start_matches('0'), part.trim_end_matches('0'));
    Digits {
        negative: negative && !(whole.is_empty() && part.is_empty()),
        whole: whole.to_owned(),
        part: part.to_owned(),
    }
}

/// A date-time as whole milliseconds since 1970. Finer digits are cut off,
/// not rounded. None for a text that is none, which the field's own rules
/// have refused by then.
fn milliseconds(text: &str) -> Option<i64> {
    let number = |from: usize, to: usize| text.get(from..to)?.parse::<i64>().ok();
    let (year, month, day) = (number(0, 4)?, number(5, 7)?, number(8, 10)?);
    let (hour, minute, second) = (number(11, 13)?, number(14, 16)?, number(17, 19)?);
    let mut rest = text.get(19..)?;
    let mut thousandths = 0;
    if let Some(after) = rest.strip_prefix('.') {
        let end = after
            .find(|c: char| !c.is_ascii_digit())
            .unwrap_or(after.len());
        for place in 0..3 {
            let digit = after.as_bytes()[..end]
                .get(place)
                .map_or(0, |digit| i64::from(digit - b'0'));
            thousandths = thousandths * 10 + digit;
        }
        rest = &after[end..];
    }
    let offset = if rest.eq_ignore_ascii_case("z") {
        0
    } else {
        let sign = if rest.starts_with('-') { -1 } else { 1 };
        let minutes: String = rest.chars().filter(char::is_ascii_digit).collect();
        let minutes = minutes.parse::<i64>().ok()?;
        sign * (minutes / 100 * 60 + minutes % 100)
    };
    // The days since 1970 of a day of the calendar, counted in years that
    // begin in March, so a leap day is the last of its year.
    let year = if month <= 2 { year - 1 } else { year };
    let era = year.div_euclid(400);
    let of_era = year - era * 400;
    let of_year = (153 * ((month + 9) % 12) + 2) / 5 + day - 1;
    let days = era * 146_097 + of_era * 365 + of_era / 4 - of_era / 100 + of_year - 719_468;
    Some((((days * 24 + hour) * 60 + minute - offset) * 60 + second) * 1000 + thousandths)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn answers_as_the_vectors_say() {
        let vectors: Value =
            serde_json::from_str(include_str!("../../../../testdata/check_vectors.json")).unwrap();
        let cases = vectors["cases"].as_array().unwrap();
        assert!(cases.len() > 50);
        for case in cases {
            let mut check = case["check"].clone();
            check["name"] = "it".into();
            check["message"] = "No.".into();
            check["kinds"] = vectors["kinds"].clone();
            let checks = Checks::new(&[&check.to_string()], &[]);
            let holds = checks
                .refused(&case["value"], std::iter::empty())
                .is_empty();
            assert_eq!(Some(holds), case["holds"].as_bool(), "{}", case["say"]);
        }
    }

    #[test]
    fn a_moment_is_the_same_on_every_clock() {
        for (text, want) in [
            ("1970-01-01T00:00:00Z", 0),
            ("1969-12-31T23:59:59.9999Z", -1),
            ("2000-02-29T12:00:00+01:30", 951_820_200_000),
            ("1600-03-01T00:00:00z", -11_670_912_000_000),
            ("2026-12-26T04:31:00.123456-05:00", 1_798_277_460_123),
        ] {
            assert_eq!(milliseconds(text), Some(want), "{text}");
        }
    }

    #[test]
    fn a_relation_is_the_id_it_holds() {
        let checks = Checks::new(
            &[
                r#"{"name":"two","require":{"a":{"ne":{"field":"b"}}},"message":"No.","kinds":{"a":"id","b":"id"}}"#,
            ],
            &[("a", "id"), ("b", "id")],
        );
        let refused = |value: Value| checks.refused(&value, std::iter::empty()).len();
        assert_eq!(
            refused(
                serde_json::json!({"a": {"id": "A"}, "b": {"id": "00000000-0000-0000-0000-00000000000A"}})
            ),
            1
        );
        for (a, b) in [("X", "x"), ("", "0"), ("", "00000000000000000000000")] {
            let value = serde_json::json!({"a": {"id": a}, "b": {"id": b}});
            assert_eq!(refused(value), 0, "{a:?} is not {b:?}");
        }
        assert_eq!(
            refused(serde_json::json!({"a": {"id": "x"}, "b": {"id": "y"}})),
            0
        );
        assert_eq!(refused(serde_json::json!({"a": null, "b": {"id": "y"}})), 0);
    }

    #[test]
    fn a_field_with_an_error_is_not_judged() {
        let checks = Checks::new(
            &[
                r#"{"name":"some","require":{"tags":{"isNull":true}},"message":"No.","kinds":{"tags":"presence"}}"#,
            ],
            &[],
        );
        let value = serde_json::json!({"tags": [1]});
        let mut errors = ValidationErrors::new();
        checks.judge(&value, &mut errors);
        assert_eq!(errors.errors_at("tags").map(<[_]>::len), Some(1));
        let mut errors = ValidationErrors::new();
        errors.add("tags[0]", "type", "expected a string");
        checks.judge(&value, &mut errors);
        assert_eq!(errors.len(), 1);
    }
}
