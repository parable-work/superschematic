//! A sub-table read's condition as SQL (#588): the tests of a
//! [`superschematic_rules::Condition`] the adapter maps onto a sub-table's
//! columns, each an SQL clause the read and its check under a lock add to
//! the row's key. The core applies the whole condition to the rows it is
//! answered, so a test this cannot map is left out: the read answers more
//! rows, never fewer. The Go and TypeScript adapters map the same tests
//! the same way.
//!
//! A test maps when its column holds a string, a number, a timestamp, a
//! UUID or a boolean and its operand is a value of that kind: `eq`, `ne`
//! and `in` on each, and `gt`, `gte`, `lt` and `lte` on a string (in code
//! point order: `COLLATE "C"` on Postgres, SQLite's binary order), a number
//! and a timestamp (SQLite's text of one normalized by `strftime`, so a
//! row another writer stamped in another form compares by its instant).
//! `isNull` maps on any column. A list, a JSON value, a wall date-time and
//! a whole-number column's operand that is no whole number map nothing.
//!
//! A count read's condition (#587) is mapped whole or not at all: the core
//! holds no rows to apply a test left out to, so one this cannot map is the
//! adapter's own failure, refused as internal.

use serde_json::Value;
use superschematic_rules::Condition;

use crate::convert::{internal, to_column, Bind, UUID_TYPES};
use crate::layout::{Column, Convert, SubTable, Table};
use crate::sql::{placeholder, quote, Dialect};
use crate::Error;

/// What a column's tests compare as.
#[derive(Clone, Copy, PartialEq)]
enum Kind {
    Text,
    Integer,
    Number,
    Moment,
    Uuid,
    Boolean,
    /// A list, a JSON value or a wall date-time: `isNull` alone maps.
    Other,
}

fn kind_of(column: &Column) -> Kind {
    if column.list || column.type_name == "Generic.JSON" {
        return Kind::Other;
    }
    match column.convert {
        Some(Convert::EpochMillis) => return Kind::Moment,
        Some(Convert::LocalDateTime) => return Kind::Other,
        _ => {}
    }
    if UUID_TYPES.contains(&column.type_name.as_str()) {
        return Kind::Uuid;
    }
    match column.type_name.as_str() {
        "string" => Kind::Text,
        "boolean" => Kind::Boolean,
        "Generic.Int64" | "Generic.Int32" => Kind::Integer,
        "number" | "Generic.Float64" | "Generic.Float32" => Kind::Number,
        _ => Kind::Other,
    }
}

// fits reports whether an operand is a value of the kind a column compares
// as.
fn fits(kind: Kind, operand: &Value) -> bool {
    match kind {
        Kind::Text | Kind::Uuid => operand.is_string(),
        Kind::Integer => operand.is_i64() || operand.is_u64(),
        Kind::Number | Kind::Moment => operand.is_number(),
        Kind::Boolean => operand.is_boolean(),
        Kind::Other => false,
    }
}

/// The SQL clauses of a condition on a sub-table's rows, ANDed after the
/// row's own, their placeholders numbered from `first`, and their binds in
/// order. A field the layout's sub-table does not hold is the adapter's
/// own failure.
#[cfg(test)]
pub(crate) fn condition_clauses(
    dialect: Dialect,
    table: &Table,
    sub: &SubTable,
    condition: &Condition,
    first: usize,
) -> Result<(Vec<String>, Vec<Bind>), Error> {
    let (clauses, binds, _) = clauses_of(dialect, table, sub, condition, first, false)?;
    Ok((clauses, binds))
}

/// [`condition_clauses`], and whether every test of the condition is among
/// them (#1360): a page that leaves one out is cut at no limit, or rows that
/// do not meet the test would take the places of rows that do.
pub(crate) fn page_clauses(
    dialect: Dialect,
    table: &Table,
    sub: &SubTable,
    condition: &Condition,
    first: usize,
) -> Result<(Vec<String>, Vec<Bind>, bool), Error> {
    clauses_of(dialect, table, sub, condition, first, false)
}

/// [`condition_clauses`] for a count of a sub-table's rows (#587), which
/// the core cannot apply the condition to after: a test the adapter cannot
/// map would count more rows than meet it, so it is the adapter's own
/// failure.
pub(crate) fn count_clauses(
    dialect: Dialect,
    table: &Table,
    sub: &SubTable,
    condition: &Condition,
    first: usize,
) -> Result<(Vec<String>, Vec<Bind>), Error> {
    let (clauses, binds, _) = clauses_of(dialect, table, sub, condition, first, true)?;
    Ok((clauses, binds))
}

// clauses_of maps a condition's tests, leaving out one it cannot map, or,
// when exact, refusing it, and says whether it left none out. An `in` of an
// empty list, which filters nothing, maps to no clause and counts as left
// out.
fn clauses_of(
    dialect: Dialect,
    table: &Table,
    sub: &SubTable,
    condition: &Condition,
    first: usize,
    exact: bool,
) -> Result<(Vec<String>, Vec<Bind>, bool), Error> {
    let mut whole = true;
    let mut clauses = Vec::new();
    let mut binds = Vec::new();
    for (field, tests) in &condition.0 {
        let column = if sub.key.name == *field {
            &sub.key.column
        } else if let Some(owned) = sub.fields.iter().find(|owned| owned.name == *field) {
            &owned.column
        } else {
            return Err(internal(format!(
                "{}'s sub-table {} has no field {field} in the behaviors' layout",
                table.type_name, sub.name
            ))
            .into());
        };
        let kind = kind_of(column);
        let name = quote(&column.column);
        let expression = |ordered: bool| match (kind, dialect) {
            (Kind::Moment, Dialect::Sqlite) => format!("strftime('%Y-%m-%dT%H:%M:%fZ', {name})"),
            (Kind::Text, Dialect::Postgres) if ordered => format!("{name} COLLATE \"C\""),
            _ => name.clone(),
        };
        let bind = |binds: &mut Vec<Bind>, operand: &Value| -> Option<String> {
            if !fits(kind, operand) {
                return None;
            }
            let bound = to_column(operand, column, table).ok()?;
            binds.push(bound);
            Some(placeholder(dialect, first + binds.len() - 1))
        };
        for (test, operand) in tests {
            let mapped = clauses.len();
            map_test(
                &mut clauses,
                &mut binds,
                test,
                operand,
                kind,
                dialect,
                &expression,
                &bind,
                &name,
            );
            whole &= clauses.len() > mapped;
            if exact && !whole {
                return Err(internal(format!(
                    "a count of {}'s sub-table {} tests {field} {test} {operand}, which the adapter cannot apply in SQL, and a count holds no rows for the core to apply it to (#587)",
                    table.type_name, sub.name
                ))
                .into());
            }
        }
    }
    Ok((clauses, binds, whole))
}

// map_test adds the clause of one test to clauses, binding its operand,
// or nothing for a test it cannot map.
#[allow(clippy::too_many_arguments)]
fn map_test(
    clauses: &mut Vec<String>,
    binds: &mut Vec<Bind>,
    test: &str,
    operand: &Value,
    kind: Kind,
    dialect: Dialect,
    expression: &dyn Fn(bool) -> String,
    bind: &dyn Fn(&mut Vec<Bind>, &Value) -> Option<String>,
    name: &str,
) {
    if test == "isNull" {
        match operand.as_bool() {
            Some(true) => clauses.push(format!("{name} IS NULL")),
            Some(false) => clauses.push(format!("{name} IS NOT NULL")),
            None => {}
        }
        return;
    }
    let ordered = matches!(test, "gt" | "gte" | "lt" | "lte");
    if ordered && matches!(kind, Kind::Uuid | Kind::Boolean) {
        return;
    }
    let op = match test {
        "eq" => "=",
        "ne" => match dialect {
            Dialect::Postgres => "IS DISTINCT FROM",
            Dialect::Sqlite => "IS NOT",
        },
        "gt" => ">",
        "gte" => ">=",
        "lt" => "<",
        "lte" => "<=",
        "in" => {
            let Some(items) = operand.as_array().filter(|items| !items.is_empty()) else {
                return;
            };
            if !items.iter().all(|item| fits(kind, item)) {
                return;
            }
            let mark = binds.len();
            let mut held = Vec::with_capacity(items.len());
            for item in items {
                match bind(binds, item) {
                    Some(placeholder) => held.push(placeholder),
                    None => break,
                }
            }
            if held.len() != items.len() {
                binds.truncate(mark);
                return;
            }
            clauses.push(format!("{} IN ({})", expression(false), held.join(", ")));
            return;
        }
        _ => return,
    };
    if let Some(placeholder) = bind(binds, operand) {
        clauses.push(format!("{} {op} {placeholder}", expression(ordered)));
    }
}

/// The clauses of a condition as an SQL suffix: ` AND <clause>` each.
pub(crate) fn and_clauses(clauses: &[String]) -> String {
    clauses
        .iter()
        .map(|clause| format!(" AND {clause}"))
        .collect()
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;
    use crate::layout::OwnedField;

    fn field(name: &str, type_name: &str) -> OwnedField {
        serde_json::from_value(
            json!({"name": name, "field": name, "column": name, "type": type_name}),
        )
        .expect("field")
    }

    fn attempts() -> (Table, SubTable) {
        let table: Table = serde_json::from_value(json!({
            "type": "Job", "table": "job", "version": "_version",
            "key": {"field": "id", "column": "id", "type": "string"},
            "uses": [], "spec": {"name": "Job"}
        }))
        .expect("table");
        let mut at = field("at", "Temporal.DateTime");
        at.column.convert = Some(Convert::EpochMillis);
        let sub = SubTable {
            name: "attempts".into(),
            table: "job_retries_attempts".into(),
            row: "job_id".into(),
            key: field("number", "string"),
            fields: vec![
                at,
                field("failure", "string"),
                field("score", "number"),
                field("kept", "boolean"),
                field("tries", "Generic.Int64"),
                field("subject", "Identity.UUID"),
                field("detail", "Generic.JSON"),
            ],
            search_queue: None,
        };
        (table, sub)
    }

    fn clauses(dialect: Dialect, condition: Value) -> (Vec<String>, Vec<Bind>) {
        let (table, sub) = attempts();
        let condition: Condition = serde_json::from_value(condition).expect("condition");
        condition_clauses(dialect, &table, &sub, &condition, 2).expect("clauses")
    }

    /// Each test maps onto its column in each dialect, its placeholders
    /// numbered after the row's key: a timestamp as its ISO text, SQLite's
    /// normalized; a string ordered by code point; `ne` true of a NULL.
    #[test]
    fn each_test_maps_onto_its_column_in_each_dialect() {
        let condition = json!({
            "at": {"gt": 1000},
            "failure": {"lte": "b", "ne": "x"},
            "number": {"in": ["1", "2"]},
            "kept": {"eq": true, "isNull": false}
        });
        let (postgres, binds) = clauses(Dialect::Postgres, condition.clone());
        assert_eq!(
            postgres,
            [
                r#""at" > $2"#,
                r#""failure" COLLATE "C" <= $3"#,
                r#""failure" IS DISTINCT FROM $4"#,
                r#""kept" = $5"#,
                r#""kept" IS NOT NULL"#,
                r#""number" IN ($6, $7)"#,
            ]
        );
        assert_eq!(binds[0], Bind::Text("1970-01-01T00:00:01.000Z".into()));
        let (sqlite, _) = clauses(Dialect::Sqlite, condition);
        assert_eq!(
            sqlite,
            [
                r#"strftime('%Y-%m-%dT%H:%M:%fZ', "at") > ?2"#,
                r#""failure" <= ?3"#,
                r#""failure" IS NOT ?4"#,
                r#""kept" = ?5"#,
                r#""kept" IS NOT NULL"#,
                r#""number" IN (?6, ?7)"#,
            ]
        );
    }

    /// A test the adapter cannot map is left out, for the core to apply: an
    /// order of a UUID or a boolean, a JSON column, an operand of another
    /// kind than its column's, a whole-number column's fraction, an empty
    /// `in`; `isNull` maps on any column. A field the layout lacks is the
    /// adapter's failure.
    #[test]
    fn a_test_it_cannot_map_is_left_for_the_core() {
        let (left, binds) = clauses(
            Dialect::Postgres,
            json!({
                "subject": {"gt": "a"},
                "kept": {"lt": true},
                "detail": {"eq": {"a": 1}, "isNull": true},
                "score": {"gt": "high"},
                "tries": {"gte": 1.5, "lt": 3},
                "failure": {"in": []}
            }),
        );
        assert_eq!(left, [r#""detail" IS NULL"#, r#""tries" < $2"#]);
        assert_eq!(binds.len(), 1);
        let (table, sub) = attempts();
        let missing = Condition::new().test("size", "eq", json!(1));
        assert!(condition_clauses(Dialect::Postgres, &table, &sub, &missing, 2).is_err());
    }

    /// A count's condition (#587) maps as a read's does, and a test a read
    /// leaves for the core is the adapter's failure instead, naming it.
    #[test]
    fn a_count_refuses_a_test_it_cannot_map() {
        let (table, sub) = attempts();
        let mapped =
            Condition::new()
                .test("at", "gt", json!(1000))
                .test("kept", "isNull", json!(false));
        let (clauses, binds) =
            count_clauses(Dialect::Sqlite, &table, &sub, &mapped, 2).expect("clauses");
        assert_eq!(
            clauses,
            [
                r#"strftime('%Y-%m-%dT%H:%M:%fZ', "at") > ?2"#,
                r#""kept" IS NOT NULL"#
            ]
        );
        assert_eq!(binds.len(), 1);
        let unmapped = Condition::new().test("tries", "gte", json!(1.5));
        let Err(Error::Refused(refusal)) =
            count_clauses(Dialect::Postgres, &table, &sub, &unmapped, 2)
        else {
            panic!("a test the adapter cannot map is refused");
        };
        assert_eq!(refusal.code, superschematic_rules::Code::Internal);
        assert_eq!(
            refusal.message,
            "rules: a count of Job's sub-table attempts tests tries gte 1.5, which the adapter cannot apply in SQL, and a count holds no rows for the core to apply it to (#587)"
        );
    }
}
