//! Groups and totals (#1318): an `aggregate` request folds the rows of one
//! type a list's filter keeps into groups, each group the rows that hold
//! one value of every field it is keyed by, and answers each group's
//! measures: a count, or the sum, the least, the greatest or the mean of a
//! field. A totals row is the grouping by no field, a pivot one by two.
//!
//! - A key is an own field, the key or a field a behavior keeps in the
//!   row, of a kind a sort orders, and not a list. A field a behavior
//!   computes at a read is none of these, as a list's filter finds it.
//! - A date-time or a date keys by a bucket too: the day, the week (from
//!   its Monday) or the month it falls in, a date-time's in the request's
//!   time zone, UTC unless it names one. A bucket reads as `2026-03-01`,
//!   the week's Monday as its date, or `2026-03`.
//! - `count` counts the group's rows, or with a field the rows that hold a
//!   value of it. `sum` and `avg` take a number, `min` and `max` a number,
//!   a date-time, a date or text. A sum of no value is 0, and the others
//!   of no value are null.
//! - The groups read in their keys' order, each key as its kind orders it
//!   and a row with no value of it last, and page by a cursor, as a list's
//!   rows do.
//!
//! A sum and a mean are floating-point: over fractions their last digit
//! may differ between stores, which add in different orders. A whole
//! number below 2^53 is exact in every one.
//!
//! By [`crate::Reading::Rows`] the handler folds the rows it read, as it
//! filters a list's. By [`crate::Reading::Queries`] the store answers the
//! groups in one query of its own ([`crate::StoreRead::Groups`]), held to
//! this module's answer.

use std::cmp::Ordering;

use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Number, Value};
use superschematic_rules::Refusal;
pub use superschematic_rules_behaviors::calendar::Zone;

use crate::document::{Kind, Model};
use crate::filter::{self, Place};
use crate::store::StoredRow;
use crate::values::{instant_of, iso_of, order};

/// The most fields a grouping is keyed by.
pub const MAX_GROUP_BY: usize = 3;

/// The most measures a request asks for.
pub const MAX_MEASURES: usize = 16;

/// One field a grouping is keyed by, and for a date-time or a date the
/// bucket its values fall in.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct GroupBy {
    pub field: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub bucket: Option<Bucket>,
}

/// The span of time a date-time's or a date's key is.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum Bucket {
    Day,
    Week,
    Month,
}

impl Bucket {
    pub fn named(name: &str) -> Option<Bucket> {
        Some(match name {
            "day" => Bucket::Day,
            "week" => Bucket::Week,
            "month" => Bucket::Month,
            _ => return None,
        })
    }

    pub fn name(self) -> &'static str {
        match self {
            Bucket::Day => "day",
            Bucket::Week => "week",
            Bucket::Month => "month",
        }
    }
}

/// How a measure folds a group's rows.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum Op {
    Count,
    Sum,
    Min,
    Max,
    Avg,
}

impl Op {
    pub fn named(name: &str) -> Option<Op> {
        Some(match name {
            "count" => Op::Count,
            "sum" => Op::Sum,
            "min" => Op::Min,
            "max" => Op::Max,
            "avg" => Op::Avg,
            _ => return None,
        })
    }

    pub fn name(self) -> &'static str {
        match self {
            Op::Count => "count",
            Op::Sum => "sum",
            Op::Min => "min",
            Op::Max => "max",
            Op::Avg => "avg",
        }
    }
}

/// One measure a request asks for: the name its answer goes by, how it
/// folds, and the field it folds, which a count may leave out.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Measure {
    pub name: String,
    pub op: Op,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub field: Option<String>,
}

/// One group as a store answers it ([`crate::StoreAnswer::Groups`]): its keys'
/// values in the grouping's order, null for no value, and its measures'
/// in the request's.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Group {
    pub key: Vec<Value>,
    pub measures: Vec<Value>,
}

/// A key of a compiled grouping: where its value sits in a row, its kind
/// and its bucket.
#[derive(Clone, Debug, PartialEq)]
pub struct Key {
    pub field: String,
    pub place: Place,
    pub kind: Kind,
    pub bucket: Option<Bucket>,
}

impl Key {
    /// The kind its values compare and order as: text for a bucket, the
    /// field's own otherwise.
    pub fn compared(&self) -> Kind {
        if self.bucket.is_some() {
            Kind::Text
        } else {
            self.kind.clone()
        }
    }
}

/// A measure of a compiled grouping: the place and kind of the field it
/// folds, none for a count of rows.
#[derive(Clone, Debug, PartialEq)]
pub struct Fold {
    pub name: String,
    pub op: Op,
    pub over: Option<(Place, Kind)>,
}

/// A grouping compiled against a type.
#[derive(Clone, Debug, PartialEq)]
pub struct Plan {
    pub type_name: String,
    pub keys: Vec<Key>,
    pub folds: Vec<Fold>,
    /// The zone a date-time's bucket is read in.
    pub zone: Zone,
}

pub(crate) fn refused(type_name: &str, message: impl std::fmt::Display) -> Refusal {
    Refusal::invalid_argument(format!("aggregate of {type_name}: {message}"))
}

fn is_name(name: &str) -> bool {
    let mut chars = name.chars();
    name.len() <= 64
        && chars
            .next()
            .is_some_and(|c| c.is_ascii_alphabetic() || c == '_')
        && chars.all(|c| c.is_ascii_alphanumeric() || c == '_')
}

/// A grouping compiled against a type: each key and each measure held to
/// the type's fields. With no measure it counts each group's rows, as
/// `count`.
pub fn compile(
    model: &Model,
    group_by: &[GroupBy],
    measures: &[Measure],
    time_zone: Option<&str>,
) -> Result<Plan, Refusal> {
    let name = &model.name;
    if group_by.len() > MAX_GROUP_BY {
        return Err(refused(
            name,
            format!(
                "groupBy names {} fields, and a grouping takes at most {MAX_GROUP_BY}",
                group_by.len()
            ),
        ));
    }
    if measures.len() > MAX_MEASURES {
        return Err(refused(
            name,
            format!(
                "it asks for {} measures, and a request takes at most {MAX_MEASURES}",
                measures.len()
            ),
        ));
    }
    let zone = match time_zone {
        None => Zone::utc(),
        Some(zone) => {
            Zone::named(zone).map_err(|message| refused(name, format!("timeZone: {message}")))?
        }
    };
    let mut keys: Vec<Key> = Vec::with_capacity(group_by.len());
    for by in group_by {
        let field = &by.field;
        if keys.iter().any(|key| key.field == *field) {
            return Err(refused(name, format!("groupBy names {field} twice")));
        }
        if let Some(why) = filter::secret_problem(model, field) {
            return Err(refused(name, why));
        }
        let Some((place, kind, list)) = filter::place_of(model, field) else {
            return Err(refused(
                name,
                format!("{name} has no field {field} a grouping takes"),
            ));
        };
        if list || !kind.sorts() {
            return Err(refused(
                name,
                format!("{field} holds values no grouping keys by"),
            ));
        }
        if by.bucket.is_some() && !matches!(kind, Kind::DateTime | Kind::Date) {
            return Err(refused(
                name,
                format!("{field} is no date-time and no date, and a bucket takes one"),
            ));
        }
        keys.push(Key {
            field: field.clone(),
            place,
            kind,
            bucket: by.bucket,
        });
    }
    let mut folds: Vec<Fold> = Vec::with_capacity(measures.len().max(1));
    for measure in measures {
        let named = &measure.name;
        if !is_name(named) {
            return Err(refused(
                name,
                format!("a measure's name is a letter or _ and then letters, digits and _, at most 64, not {named:?}"),
            ));
        }
        if folds.iter().any(|fold| fold.name == *named) {
            return Err(refused(name, format!("two measures are named {named}")));
        }
        let op = measure.op.name();
        let over = match (&measure.field, measure.op) {
            (None, Op::Count) => None,
            (None, _) => {
                return Err(refused(
                    name,
                    format!("measure {named}: {op} takes a field"),
                ))
            }
            (Some(field), _) => {
                if let Some(why) = filter::secret_problem(model, field) {
                    return Err(refused(name, format!("measure {named}: {why}")));
                }
                let Some((place, kind, list)) = filter::place_of(model, field) else {
                    return Err(refused(
                        name,
                        format!("measure {named}: {name} has no field {field} a measure takes"),
                    ));
                };
                let takes = match measure.op {
                    Op::Count => true,
                    Op::Sum | Op::Avg => matches!(kind, Kind::Number | Kind::Integer),
                    Op::Min | Op::Max => matches!(
                        kind,
                        Kind::Number
                            | Kind::Integer
                            | Kind::DateTime
                            | Kind::Date
                            | Kind::Text
                            | Kind::Enum(_)
                    ),
                };
                if list || !takes {
                    let wanted = match measure.op {
                        Op::Sum | Op::Avg => "a number",
                        _ => "a number, a date-time, a date or text",
                    };
                    return Err(refused(
                        name,
                        format!("measure {named}: {op} takes {wanted}, which {field} is not"),
                    ));
                }
                Some((place, kind))
            }
        };
        folds.push(Fold {
            name: named.clone(),
            op: measure.op,
            over,
        });
    }
    if folds.is_empty() {
        folds.push(Fold {
            name: "count".to_owned(),
            op: Op::Count,
            over: None,
        });
    }
    Ok(Plan {
        type_name: name.clone(),
        keys,
        folds,
        zone,
    })
}

/// A number as an answer holds it: a whole one below 2^53 as its digits,
/// any other as the shortest text that reads back to it, and null for one
/// that is no number.
pub fn number(x: f64) -> Value {
    if !x.is_finite() {
        return Value::Null;
    }
    if x.fract() == 0.0 && x.abs() < 9_007_199_254_740_992.0 {
        return Value::from(x as i64);
    }
    Number::from_f64(x).map_or(Value::Null, Value::Number)
}

/// The date of a day counted from 1970-01-01: its year, month and day.
fn civil(day: i64) -> (i64, i64, i64) {
    let z = day + 719_468;
    let era = z.div_euclid(146_097);
    let doe = z.rem_euclid(146_097);
    let yoe = (doe - doe / 1_460 + doe / 36_524 - doe / 146_096) / 365;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let d = doy - (153 * mp + 2) / 5 + 1;
    let m = if mp < 10 { mp + 3 } else { mp - 9 };
    (yoe + era * 400 + i64::from(m <= 2), m, d)
}

/// The day, counted from 1970-01-01, of a date.
fn day_number(y: i64, m: i64, d: i64) -> i64 {
    let y = if m <= 2 { y - 1 } else { y };
    let era = y.div_euclid(400);
    let yoe = y.rem_euclid(400);
    let doy = (153 * (if m > 2 { m - 3 } else { m + 9 }) + 2) / 5 + d - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146_097 + doe - 719_468
}

/// The day, counted from 1970-01-01, a date's text (`YYYY-MM-DD`) names.
fn day_of_date(text: &str) -> Option<i64> {
    let bytes = text.as_bytes();
    if bytes.len() != 10 || bytes[4] != b'-' || bytes[7] != b'-' {
        return None;
    }
    let digits = |range: std::ops::Range<usize>| -> Option<i64> {
        let part = &text[range];
        part.bytes()
            .all(|b| b.is_ascii_digit())
            .then(|| part.parse().ok())
            .flatten()
    };
    let (y, m, d) = (digits(0..4)?, digits(5..7)?, digits(8..10)?);
    if !(1..=12).contains(&m) || !(1..=31).contains(&d) {
        return None;
    }
    let day = day_number(y, m, d);
    // A day no month holds, the 31st of April, reads back as another date.
    (civil(day) == (y, m, d)).then_some(day)
}

/// A day's bucket as its text: the day's date, the date of its week's
/// Monday, or its year and month.
fn bucket_text(day: i64, bucket: Bucket) -> String {
    let day = match bucket {
        // 1970-01-01, day 0, was a Thursday.
        Bucket::Week => day - (day + 3).rem_euclid(7),
        _ => day,
    };
    let (y, m, d) = civil(day);
    match bucket {
        Bucket::Month => format!("{y:04}-{m:02}"),
        _ => format!("{y:04}-{m:02}-{d:02}"),
    }
}

/// The bucket a date-time's or a date's value falls in, as its text: an
/// instant's (its text, or its epoch milliseconds) read in the zone, and a
/// date's as it is. `None` for a value that is neither, and for an instant
/// past the range the time zone database answers.
pub fn bucket_of(kind: &Kind, bucket: Bucket, value: &Value, zone: &Zone) -> Option<String> {
    let day = match kind {
        Kind::DateTime => zone.day_of(instant_of(value)?)?,
        Kind::Date => day_of_date(value.as_str()?)?,
        _ => return None,
    };
    Some(bucket_text(day, bucket))
}

/// The value a row holds at a place, as its row's answer gives it: an
/// instant a behavior keeps as its `toISOString` text.
fn held(place: &Place, kind: &Kind, row: &StoredRow) -> Option<Value> {
    match place {
        Place::Key => Some(Value::String(row.id.clone())),
        Place::Own(_) => place.of(row).cloned(),
        Place::Owned(..) => {
            let value = place.of(row)?;
            match (kind, value.as_i64()) {
                (Kind::DateTime, Some(ms)) => {
                    Some(iso_of(ms).map_or_else(|| value.clone(), Value::String))
                }
                _ => Some(value.clone()),
            }
        }
    }
}

/// A measure's number as its answer holds it: a whole number as it is,
/// any other through [`number`].
fn numeric(value: &Value) -> Value {
    if value.as_i64().is_some() {
        return value.clone();
    }
    value.as_f64().map_or(Value::Null, number)
}

fn compare_values(kind: &Kind, a: &Value, b: &Value) -> Ordering {
    filter::compare(kind, a, b).unwrap_or_else(|| order(a, b))
}

/// How two keys' values order: as the kind orders them, no value last.
fn compare_key(kind: &Kind, a: &Value, b: &Value) -> Ordering {
    match (a.is_null(), b.is_null()) {
        (true, true) => Ordering::Equal,
        (true, false) => Ordering::Greater,
        (false, true) => Ordering::Less,
        (false, false) => compare_values(kind, a, b),
    }
}

/// One measure being folded.
enum Acc {
    Count(u64),
    Sum(f64),
    Avg(f64, u64),
    Least(Option<Value>),
    Greatest(Option<Value>),
}

impl Plan {
    /// A row's key: each key's value, null for none.
    fn key_of(&self, row: &StoredRow) -> Vec<Value> {
        self.keys
            .iter()
            .map(|key| {
                let value = held(&key.place, &key.kind, row);
                match (key.bucket, value) {
                    (Some(bucket), Some(value)) => bucket_of(&key.kind, bucket, &value, &self.zone)
                        .map_or(Value::Null, Value::String),
                    (None, Some(value)) => value,
                    (_, None) => Value::Null,
                }
            })
            .collect()
    }

    /// How two groups' keys order.
    pub fn compare(&self, a: &[Value], b: &[Value]) -> Ordering {
        for (index, key) in self.keys.iter().enumerate() {
            let by = compare_key(&key.compared(), &a[index], &b[index]);
            if by != Ordering::Equal {
                return by;
            }
        }
        Ordering::Equal
    }

    fn start(&self) -> Vec<Acc> {
        self.folds
            .iter()
            .map(|fold| match fold.op {
                Op::Count => Acc::Count(0),
                Op::Sum => Acc::Sum(0.0),
                Op::Avg => Acc::Avg(0.0, 0),
                Op::Min => Acc::Least(None),
                Op::Max => Acc::Greatest(None),
            })
            .collect()
    }

    fn add(&self, accs: &mut [Acc], row: &StoredRow) {
        for (fold, acc) in self.folds.iter().zip(accs.iter_mut()) {
            let value = match &fold.over {
                None => None,
                Some((place, kind)) => match held(place, kind, row) {
                    Some(value) => Some((kind, value)),
                    // A row with no value of the field adds to no measure
                    // of it.
                    None => continue,
                },
            };
            match (acc, value) {
                (Acc::Count(n), _) => *n += 1,
                (Acc::Sum(sum), Some((_, value))) => *sum += value.as_f64().unwrap_or(0.0),
                (Acc::Avg(sum, n), Some((_, value))) => {
                    if let Some(x) = value.as_f64() {
                        *sum += x;
                        *n += 1;
                    }
                }
                (Acc::Least(least), Some((kind, value))) => {
                    if least
                        .as_ref()
                        .is_none_or(|held| compare_values(kind, &value, held) == Ordering::Less)
                    {
                        *least = Some(value);
                    }
                }
                (Acc::Greatest(greatest), Some((kind, value))) => {
                    if greatest
                        .as_ref()
                        .is_none_or(|held| compare_values(kind, &value, held) == Ordering::Greater)
                    {
                        *greatest = Some(value);
                    }
                }
                (_, None) => {}
            }
        }
    }

    fn finish(&self, accs: Vec<Acc>) -> Vec<Value> {
        self.folds
            .iter()
            .zip(accs)
            .map(|(fold, acc)| match acc {
                Acc::Count(n) => Value::from(n),
                Acc::Sum(sum) => number(sum),
                Acc::Avg(_, 0) => Value::Null,
                Acc::Avg(sum, n) => number(sum / n as f64),
                Acc::Least(value) | Acc::Greatest(value) => match (value, &fold.over) {
                    (Some(value), Some((_, Kind::Number | Kind::Integer))) => numeric(&value),
                    (Some(value), _) => value,
                    (None, _) => Value::Null,
                },
            })
            .collect()
    }

    /// Every group of the rows, in the keys' order. A grouping by no field
    /// is one group, of no rows too.
    pub fn fold(&self, rows: &[&StoredRow]) -> Vec<Group> {
        let mut keyed: Vec<(Vec<Value>, &StoredRow)> =
            rows.iter().map(|row| (self.key_of(row), *row)).collect();
        keyed.sort_by(|a, b| self.compare(&a.0, &b.0));
        let mut groups: Vec<Group> = Vec::new();
        let mut open: Option<(Vec<Value>, Vec<Acc>)> = None;
        for (key, row) in keyed {
            let same = open
                .as_ref()
                .is_some_and(|(held, _)| self.compare(held, &key) == Ordering::Equal);
            if !same {
                if let Some((key, accs)) = open.take() {
                    groups.push(Group {
                        key,
                        measures: self.finish(accs),
                    });
                }
                open = Some((key, self.start()));
            }
            if let Some((_, accs)) = open.as_mut() {
                self.add(accs, row);
            }
        }
        if open.is_none() && self.keys.is_empty() {
            open = Some((Vec::new(), self.start()));
        }
        if let Some((key, accs)) = open {
            groups.push(Group {
                key,
                measures: self.finish(accs),
            });
        }
        groups
    }

    /// A cursor's key: what [`Plan::cursor`] wrote, each value null or one
    /// its key compares as. Refused when it is not one this grouping
    /// returned.
    pub fn read_cursor(&self, cursor: &str) -> Result<Vec<Value>, Refusal> {
        let wrong = || {
            refused(
                &self.type_name,
                "the cursor is not one this grouping returned",
            )
        };
        let tuple: Vec<Value> = serde_json::from_str(cursor).map_err(|_| wrong())?;
        if tuple.len() != self.keys.len() {
            return Err(wrong());
        }
        for (key, value) in self.keys.iter().zip(&tuple) {
            if !value.is_null() && !filter::holds_kind(&key.compared(), value) {
                return Err(wrong());
            }
        }
        Ok(tuple)
    }

    /// The cursor after a group: its key, as JSON text.
    pub fn cursor(&self, group: &Group) -> String {
        Value::Array(group.key.clone()).to_string()
    }

    /// A group as the answer gives it: its key by field, and its measures
    /// by name.
    pub fn render(&self, group: &Group) -> Value {
        let key: Map<String, Value> = self
            .keys
            .iter()
            .zip(&group.key)
            .map(|(key, value)| (key.field.clone(), value.clone()))
            .collect();
        let measures: Map<String, Value> = self
            .folds
            .iter()
            .zip(&group.measures)
            .map(|(fold, value)| (fold.name.clone(), value.clone()))
            .collect();
        json!({"key": key, "measures": measures})
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_day_reads_as_its_date_and_back() {
        for (day, date) in [
            (0, (1970, 1, 1)),
            (-1, (1969, 12, 31)),
            (19_782, (2024, 2, 29)),
            (20_513, (2026, 3, 1)),
        ] {
            assert_eq!(civil(day), date);
            assert_eq!(day_number(date.0, date.1, date.2), day);
        }
        assert_eq!(day_of_date("2026-03-01"), Some(20_513));
        assert_eq!(day_of_date("2026-04-31"), None);
        assert_eq!(day_of_date("2026-3-1"), None);
    }

    #[test]
    fn a_bucket_is_the_day_the_weeks_monday_or_the_month() {
        // 2026-03-01 was a Sunday: its week began on Monday 2026-02-23.
        assert_eq!(bucket_text(20_513, Bucket::Day), "2026-03-01");
        assert_eq!(bucket_text(20_513, Bucket::Week), "2026-02-23");
        assert_eq!(bucket_text(20_513, Bucket::Month), "2026-03");
        assert_eq!(bucket_text(20_514, Bucket::Week), "2026-03-02");
        let utc = Zone::utc();
        let late = json!("2026-03-01T03:30:00.000Z");
        assert_eq!(
            bucket_of(&Kind::DateTime, Bucket::Day, &late, &utc).as_deref(),
            Some("2026-03-01")
        );
        // Half past three in the morning in UTC is still February in New York.
        let new_york = Zone::named("America/New_York").expect("a zone");
        assert_eq!(
            bucket_of(&Kind::DateTime, Bucket::Month, &late, &new_york).as_deref(),
            Some("2026-02")
        );
        assert_eq!(
            bucket_of(&Kind::Date, Bucket::Month, &json!("2026-03-01"), &new_york).as_deref(),
            Some("2026-03")
        );
        assert_eq!(
            bucket_of(&Kind::DateTime, Bucket::Day, &json!("soon"), &utc),
            None
        );
    }

    #[test]
    fn a_number_reads_as_its_digits() {
        assert_eq!(number(33.0), json!(33));
        assert_eq!(number(-0.0), json!(0));
        assert_eq!(number(2.5), json!(2.5));
        assert_eq!(number(f64::NAN), Value::Null);
    }
}
