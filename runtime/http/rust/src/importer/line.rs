//! What a line gives an importer's fields, and what its result keeps of a
//! refusal (#820).

use std::collections::{BTreeMap, HashSet};

use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};

use super::file::{number_of, number_text, KeptAs};
use super::ImporterPlan;
use crate::response::problem_body;
use crate::ApiError;

/// A rule a member of a line breaks.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub(super) struct FieldError {
    pub validator: String,
    pub message: String,
}

impl FieldError {
    pub fn new(validator: &str, message: impl Into<String>) -> Self {
        Self {
            validator: validator.to_owned(),
            message: message.into(),
        }
    }
}

pub(super) type FieldErrors = BTreeMap<String, Vec<FieldError>>;

/// The 400 of a body whose members break `errors`, as a route refuses one.
pub(super) fn refused_input(errors: &FieldErrors) -> ApiError {
    ApiError::bad_request("Request body does not match the declared input")
        .with_details(serde_json::json!({"location": "body", "reason": "validation failed"}))
        .with_errors(serde_json::json!(errors))
}

/// The refusal of a line that gives nothing for `names`, none for none.
pub(super) fn required(names: &[&str]) -> Result<(), ApiError> {
    if names.is_empty() {
        return Ok(());
    }
    let errors = names.iter().map(|name| {
        (
            (*name).to_owned(),
            vec![FieldError::new("required", "required field")],
        )
    });
    Err(refused_input(&errors.collect()))
}

/// What a record gives an importer's fields.
#[derive(Default)]
pub(super) struct Line {
    /// Its values by field, in their wire form.
    pub values: Map<String, Value>,
    /// The fields it gives nothing for though they are never null.
    pub blank: HashSet<String>,
    /// Of the fields it gives what they cannot hold.
    pub errors: FieldErrors,
    /// The line's own words, which no result repeats.
    words: Vec<String>,
}

impl Line {
    /// Reads a record: each of its columns that sets a field, as the kind
    /// of value the field holds.
    pub fn of(
        plan: &ImporterPlan,
        columns: &BTreeMap<String, String>,
        header: &[String],
        read: &KeptAs,
    ) -> Self {
        let mut line = Self::default();
        match read {
            KeptAs::Refused(_) => {}
            KeptAs::Cells(cells) => {
                for (column, cell) in header.iter().zip(cells) {
                    if !cell.trim().is_empty() {
                        line.words.push(cell.trim().to_owned());
                    }
                    line.set(plan, columns, column, |kind| cell_of(kind, cell));
                }
            }
            KeptAs::Object(value) => {
                for (name, value) in value.as_object().into_iter().flatten() {
                    words_of(value, &mut line.words);
                    line.set(plan, columns, name, |_| Ok(value.clone()));
                }
            }
        }
        line
    }

    fn set(
        &mut self,
        plan: &ImporterPlan,
        columns: &BTreeMap<String, String>,
        column: &str,
        value: impl FnOnce(&str) -> Result<Value, FieldError>,
    ) {
        let Some(field) = columns
            .get(column)
            .and_then(|to| plan.fields.iter().find(|field| field.name == *to))
        else {
            return;
        };
        let name = field.name.clone();
        match value(&field.kind) {
            Err(broken) => {
                self.errors.insert(name, vec![broken]);
            }
            Ok(value) if holds_nul(&value) => {
                let broken = FieldError::new("text", "holds a NUL character");
                self.errors.insert(name, vec![broken]);
            }
            Ok(Value::Null) if !field.nullable => {
                self.blank.insert(name);
            }
            Ok(value) => {
                self.values.insert(name, value);
            }
        }
    }

    /// The line's values for `names`, as a body holds them.
    pub fn body<'n>(&self, names: impl IntoIterator<Item = &'n str>) -> Value {
        let held = names
            .into_iter()
            .filter_map(|name| Some((name.to_owned(), self.values.get(name)?.clone())));
        Value::Object(held.collect())
    }

    /// Whether `text` repeats one of the line's words, apart from the
    /// letters and digits around it.
    fn repeated_by(&self, text: &str) -> bool {
        let within = text.to_lowercase();
        let letter = |found: Option<char>| found.is_some_and(char::is_alphanumeric);
        self.words.iter().any(|word| {
            let sought = word.to_lowercase();
            !sought.is_empty()
                && within.char_indices().any(|(at, _)| {
                    within[at..].starts_with(&sought)
                        && !letter(within[..at].chars().next_back())
                        && !letter(within[at + sought.len()..].chars().next())
                })
        })
    }
}

/// A CSV cell as a kind of field holds it, null for an empty one, or the
/// rule it breaks.
fn cell_of(kind: &str, cell: &str) -> Result<Value, FieldError> {
    let text = cell.trim();
    if cell.is_empty() || (kind != "text" && text.is_empty()) {
        return Ok(Value::Null);
    }
    match kind {
        "number" => number_cell(text).ok_or_else(|| FieldError::new("number", "is not a number")),
        "boolean" => match text.to_lowercase().as_str() {
            "true" | "1" => Ok(Value::Bool(true)),
            "false" | "0" => Ok(Value::Bool(false)),
            _ => Err(FieldError::new("boolean", "is neither true nor false")),
        },
        "json" => serde_json::from_str(text).map_err(|_| FieldError::new("json", "is not JSON")),
        _ => Ok(Value::from(cell)),
    }
}

/// The decimal number `text` writes: digits with a sign, a point and an
/// exponent at most.
fn number_cell(text: &str) -> Option<Value> {
    if !text
        .bytes()
        .all(|b| matches!(b, b'0'..=b'9' | b'+' | b'-' | b'.' | b'e' | b'E'))
    {
        return None;
    }
    if let Ok(whole) = text.strip_prefix('+').unwrap_or(text).parse::<i64>() {
        return (!text.starts_with("+-")).then(|| Value::from(whole));
    }
    let number: f64 = text.parse().ok()?;
    number.is_finite().then(|| number_of(number))
}

fn holds_nul(value: &Value) -> bool {
    match value {
        Value::String(text) => text.contains('\0'),
        Value::Array(items) => items.iter().any(holds_nul),
        Value::Object(members) => members
            .iter()
            .any(|(name, held)| name.contains('\0') || holds_nul(held)),
        _ => false,
    }
}

/// Every text and number `value` holds, as a message would write it.
fn words_of(value: &Value, out: &mut Vec<String>) {
    match value {
        Value::String(text) if !text.trim().is_empty() => out.push(text.trim().to_owned()),
        Value::Number(number) => {
            out.push(number.to_string());
            out.extend(number.as_f64().map(number_text));
        }
        Value::Array(items) => items.iter().for_each(|item| words_of(item, out)),
        Value::Object(members) => {
            for (name, held) in members {
                out.push(name.clone());
                words_of(held, out);
            }
        }
        _ => {}
    }
}

/// What came of a line.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub(super) struct Outcome {
    pub outcome: &'static str,
    pub row_id: Option<String>,
    pub status: Option<u16>,
    pub code: Option<String>,
    pub detail: Option<String>,
    /// The field errors, as JSON.
    pub errors: Option<String>,
}

impl Outcome {
    pub fn new(outcome: &'static str, row_id: String) -> Self {
        Self {
            outcome,
            row_id: Some(row_id),
            ..Self::default()
        }
    }

    pub fn refused(status: u16, code: &str, detail: impl Into<String>) -> Self {
        Self {
            outcome: super::REFUSED,
            status: Some(status),
            code: Some(code.to_owned()),
            detail: Some(detail.into()),
            ..Self::default()
        }
    }
}

const REFUSED_LINE: &str = "The line does not match the declared input";

/// What a line of a status is refused for, when its own words are not to be
/// kept.
fn plain_detail(status: u16) -> &'static str {
    match status {
        401 | 403 => "The person who started the import may not do this",
        404 => "A row the line names is not there",
        409 => "The line conflicts with a row that exists",
        _ => "The line was refused",
    }
}

/// The member an error's path begins with, and the places in its lists.
fn member_path(path: &str) -> &str {
    let name = |b: u8| b.is_ascii_alphanumeric() || b == b'_';
    let bytes = path.as_bytes();
    if bytes.first().is_none_or(u8::is_ascii_digit) {
        return path;
    }
    let mut end = bytes.iter().take_while(|&&b| name(b)).count();
    if end == 0 {
        return path;
    }
    while bytes.get(end) == Some(&b'[') {
        let digits = bytes[end + 1..]
            .iter()
            .take_while(|b| b.is_ascii_digit())
            .count();
        if digits == 0 || bytes.get(end + 1 + digits) != Some(&b']') {
            break;
        }
        end += digits + 2;
    }
    &path[..end]
}

/// The result of a refused line, without its values, or `err` for a failure
/// that is no line's.
pub(super) fn refusal_of(err: ApiError, line: &Line) -> Result<Outcome, ApiError> {
    if !err.status.is_client_error() {
        return Err(err);
    }
    let status = err.status.as_u16();
    let body = problem_body(&err, None);
    let errors: BTreeMap<String, Vec<FieldError>> = body
        .get("errors")
        .and_then(|errors| serde_json::from_value(errors.clone()).ok())
        .unwrap_or_default();
    if errors.is_empty() {
        let detail = if line.repeated_by(&err.message) {
            plain_detail(status).to_owned()
        } else {
            err.message
        };
        return Ok(Outcome::refused(status, &err.code, detail));
    }
    let mut kept = FieldErrors::new();
    for (path, rules) in errors {
        for mut rule in rules {
            if line.repeated_by(&rule.message) {
                "does not meet this rule".clone_into(&mut rule.message);
            }
            kept.entry(member_path(&path).to_owned())
                .or_default()
                .push(rule);
        }
    }
    Ok(Outcome {
        errors: Some(serde_json::json!(kept).to_string()),
        ..Outcome::refused(status, &err.code, REFUSED_LINE)
    })
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    #[test]
    fn a_cell_is_a_number_as_the_other_runtimes_read_one() {
        for (text, want) in [
            ("12", Some(json!(12))),
            ("-0.5", Some(json!(-0.5))),
            ("+7", Some(json!(7))),
            ("1.", Some(json!(1))),
            (".5", Some(json!(0.5))),
            ("1e3", Some(json!(1000))),
            ("007", Some(json!(7))),
            ("+-7", None),
            ("1e999", None),
            ("0x10", None),
            ("inf", None),
            ("1,000", None),
            ("e", None),
        ] {
            assert_eq!(number_cell(text), want, "{text}");
        }
    }

    #[test]
    fn a_refusal_repeats_no_value_of_the_line() {
        let line = Line {
            words: vec!["Ada".to_owned(), "42".to_owned()],
            ..Line::default()
        };
        let plain = refusal_of(ApiError::conflict("a row named ada exists"), &line).unwrap();
        assert_eq!(
            plain.detail.as_deref(),
            Some("The line conflicts with a row that exists")
        );
        let kept = refusal_of(ApiError::conflict("a row of adage 420 exists"), &line).unwrap();
        assert_eq!(kept.detail.as_deref(), Some("a row of adage 420 exists"));
        let errors = refused_input(&FieldErrors::from([
            (
                "tags[2].name".to_owned(),
                vec![FieldError::new("max", "42 is over 10")],
            ),
            (
                "name".to_owned(),
                vec![FieldError::new("minLength", "is too short")],
            ),
        ]));
        let refused = refusal_of(errors, &line).unwrap();
        assert_eq!(refused.detail.as_deref(), Some(REFUSED_LINE));
        let errors: Value = serde_json::from_str(&refused.errors.unwrap()).unwrap();
        assert_eq!(
            errors,
            json!({
                "tags[2]": [{"validator": "max", "message": "does not meet this rule"}],
                "name": [{"validator": "minLength", "message": "is too short"}],
            })
        );
        assert!(refusal_of(ApiError::internal("Ada"), &line).is_err());
    }
}
