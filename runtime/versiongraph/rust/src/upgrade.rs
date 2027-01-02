//! `upgrade`: read a tree written at an older schema epoch as a newer epoch
//! reads it.
//!
//! A graph's epoch steps say how a row written before an epoch reads at
//! that epoch. A step is `{"epoch", "kinds": {"<kind>": [transform, ...]}}`;
//! the steps are listed in rising epoch order, and `upgrade` applies, in
//! order, each step whose epoch is above `from` and at most `to`, each
//! kind's transforms in the order listed, to every row of the kind,
//! tombstones included. A transform names columns of the row as it stands
//! when the transform runs, so a step reads the shape the step before it
//! left. It never names a role column: the entity key, row id, ref, root,
//! tombstone, version and author are what history and pins find a row by.
//!
//! Reading forward only: a step can drop a value or fold two values into
//! one, so no step reads backward, and `from` above `to` is refused.

use std::collections::BTreeSet;

use serde_json::{Map, Value};

use crate::descriptor::{Graph, Kind};
use crate::error::Error;
use crate::tree;

/// The largest epoch: an epoch is a Postgres `BIGINT` read as a JavaScript
/// number, so it stays inside +/-(2^53-1), as a commit's epoch column does.
const MAX_EPOCH: i64 = tree::MAX_EXACT_ORDER;

/// One transform of a kind's rows.
#[derive(Debug, Clone)]
enum Transform {
    /// The column `from` is named `to`: a row that holds `from` holds its
    /// value under `to` instead, over any value `to` held.
    Rename { from: String, to: String },
    /// The column is gone: a row that holds it loses it.
    Drop { column: String },
    /// A row whose column is absent or null holds `value` there.
    Fill { column: String, value: Value },
    /// A row whose column holds one of the pairs' first values, as JSON
    /// (a number as written), holds that pair's second value instead.
    Map {
        column: String,
        values: Vec<(Value, Value)>,
    },
}

/// One epoch step: the transforms of each kind it changes, by kind index.
#[derive(Debug, Clone)]
pub struct Step {
    pub epoch: i64,
    kinds: Vec<(usize, Vec<Transform>)>,
}

/// Read and check a graph's epoch steps against its descriptor. Each step
/// is at most `to`, the epoch the steps read up to.
pub fn parse_steps(graph: &Graph, value: Value, to: i64) -> Result<Vec<Step>, Error> {
    let Value::Array(steps) = value else {
        return Err(Error::transform("epochs: the epoch steps are a JSON array"));
    };
    let mut parsed: Vec<Step> = Vec::with_capacity(steps.len());
    for (i, step) in steps.into_iter().enumerate() {
        let at = format!("epochs[{i}]");
        let step = parse_step(graph, &at, step)?;
        if let Some(previous) = parsed.last() {
            if step.epoch <= previous.epoch {
                return Err(Error::transform(format!(
                    "{at}: epoch {} follows epoch {}; the steps are listed in rising epoch order, each epoch once",
                    step.epoch, previous.epoch
                )));
            }
        }
        if step.epoch > to {
            return Err(Error::transform(format!(
                "{at}: epoch {} is above epoch {to}, the epoch the steps are read up to",
                step.epoch
            )));
        }
        parsed.push(step);
    }
    Ok(parsed)
}

fn parse_step(graph: &Graph, at: &str, value: Value) -> Result<Step, Error> {
    let Value::Object(mut members) = value else {
        return Err(Error::transform(format!(
            "{at}: a step is a JSON object of \"epoch\" and \"kinds\""
        )));
    };
    for member in ["epoch", "kinds"] {
        if !members.contains_key(member) {
            return Err(Error::transform(format!("{at}: missing member {member:?}")));
        }
    }
    if let Some(unknown) = members.keys().find(|k| *k != "epoch" && *k != "kinds") {
        return Err(Error::transform(format!(
            "{at}: unknown member {unknown:?}"
        )));
    }
    let epoch = match members.remove("epoch") {
        Some(Value::Number(n)) => n.as_i64().filter(|e| (1..=MAX_EPOCH).contains(e)),
        _ => None,
    }
    .ok_or_else(|| {
        Error::transform(format!(
            "{at}.epoch: an epoch step's epoch is an integer from 1 to {MAX_EPOCH}"
        ))
    })?;
    let Some(Value::Object(kinds)) = members.remove("kinds") else {
        return Err(Error::transform(format!(
            "{at}.kinds: a JSON object of kind name to transforms"
        )));
    };
    if kinds.is_empty() {
        return Err(Error::transform(format!(
            "{at}.kinds: a step transforms at least one kind; an epoch that reads older rows as they are has no step"
        )));
    }
    let mut parsed = Vec::with_capacity(kinds.len());
    for (name, transforms) in kinds {
        let Some(index) = graph.kind_index(&name) else {
            return Err(Error::new(
                "unknown_kind",
                format!("{at}.kinds: kind {name:?} is not in the descriptor"),
            ));
        };
        let at = format!("{at}.kinds.{name}");
        let Value::Array(transforms) = transforms else {
            return Err(Error::transform(format!(
                "{at}: a kind's transforms are a JSON array"
            )));
        };
        if transforms.is_empty() {
            return Err(Error::transform(format!(
                "{at}: a kind a step names has at least one transform"
            )));
        }
        let kind = &graph.kinds[index];
        let transforms = transforms
            .into_iter()
            .enumerate()
            .map(|(i, t)| parse_transform(kind, &format!("{at}[{i}]"), t))
            .collect::<Result<Vec<_>, _>>()?;
        parsed.push((index, transforms));
    }
    Ok(Step {
        epoch,
        kinds: parsed,
    })
}

fn parse_transform(kind: &Kind, at: &str, value: Value) -> Result<Transform, Error> {
    let Value::Object(members) = value else {
        return Err(Error::transform(format!(
            "{at}: a transform is a JSON object of one member: rename, drop, fill or map"
        )));
    };
    if members.len() != 1 {
        return Err(Error::transform(format!(
            "{at}: a transform is a JSON object of one member: rename, drop, fill or map"
        )));
    }
    let (name, args) = members.into_iter().next().expect("one member");
    let at = format!("{at}.{name}");
    let transform = match name.as_str() {
        "rename" => {
            let mut args = arguments(&at, args, &["from", "to"])?;
            let from = column(kind, &at, "from", args.remove("from"))?;
            let to = column(kind, &at, "to", args.remove("to"))?;
            if from == to {
                return Err(Error::transform(format!(
                    "{at}: renames {from:?} to itself"
                )));
            }
            Transform::Rename { from, to }
        }
        "drop" => {
            let mut args = arguments(&at, args, &["column"])?;
            Transform::Drop {
                column: column(kind, &at, "column", args.remove("column"))?,
            }
        }
        "fill" => {
            let mut args = arguments(&at, args, &["column", "value"])?;
            let column = column(kind, &at, "column", args.remove("column"))?;
            let value = args.remove("value").unwrap_or(Value::Null);
            if value.is_null() {
                return Err(Error::transform(format!(
                    "{at}.value: a fill's value is not null, which a row lacking the column already reads as"
                )));
            }
            Transform::Fill { column, value }
        }
        "map" => {
            let mut args = arguments(&at, args, &["column", "values"])?;
            let column = column(kind, &at, "column", args.remove("column"))?;
            let values = map_values(&at, args.remove("values").unwrap_or(Value::Null))?;
            Transform::Map { column, values }
        }
        other => {
            return Err(Error::transform(format!(
                "{at}: unknown transform {other:?}; a transform is rename, drop, fill or map"
            )))
        }
    };
    Ok(transform)
}

/// A transform's arguments: an object with exactly the members named.
fn arguments(at: &str, value: Value, names: &[&str]) -> Result<Map<String, Value>, Error> {
    let Value::Object(members) = value else {
        return Err(Error::transform(format!(
            "{at}: the arguments are a JSON object of {}",
            names.join(", ")
        )));
    };
    for name in names {
        if !members.contains_key(*name) {
            return Err(Error::transform(format!("{at}: missing member {name:?}")));
        }
    }
    if let Some(unknown) = members.keys().find(|k| !names.contains(&k.as_str())) {
        return Err(Error::transform(format!(
            "{at}: unknown member {unknown:?}"
        )));
    }
    Ok(members)
}

/// A column a transform names: a non-empty string that is not one of the
/// kind's role columns.
fn column(kind: &Kind, at: &str, member: &str, value: Option<Value>) -> Result<String, Error> {
    let Some(Value::String(column)) = value else {
        return Err(Error::transform(format!(
            "{at}.{member}: a column name is a string"
        )));
    };
    if column.is_empty() {
        return Err(Error::transform(format!(
            "{at}.{member}: a column name is not empty"
        )));
    }
    if kind.is_role(&column) {
        return Err(Error::transform(format!(
            "{at}.{member}: {column:?} is a role column of kind {:?}; history and pins find a row by its role columns, so no transform names one",
            kind.name
        )));
    }
    Ok(column)
}

fn map_values(at: &str, value: Value) -> Result<Vec<(Value, Value)>, Error> {
    let message = || {
        Error::transform(format!(
            "{at}.values: a non-empty JSON array of [old, new] pairs"
        ))
    };
    let Value::Array(pairs) = value else {
        return Err(message());
    };
    if pairs.is_empty() {
        return Err(message());
    }
    let mut seen = BTreeSet::new();
    let mut out = Vec::with_capacity(pairs.len());
    for (i, pair) in pairs.into_iter().enumerate() {
        let Value::Array(pair) = pair else {
            return Err(message());
        };
        let Ok::<[Value; 2], _>([old, new]) = pair.try_into() else {
            return Err(message());
        };
        if !seen.insert(old.to_string()) {
            return Err(Error::transform(format!(
                "{at}.values[{i}]: {old} is mapped twice"
            )));
        }
        out.push((old, new));
    }
    Ok(out)
}

/// Apply every step above `from` and at most `to` to the tree's rows,
/// then read the result as a tree of the descriptor.
pub fn upgrade(
    graph: &Graph,
    steps: &[Step],
    from: i64,
    to: i64,
    value: Value,
) -> Result<Value, Error> {
    let (_, rendered) = upgrade_tree(graph, steps, from, to, value)?;
    Ok(serde_json::json!({ "tree": rendered }))
}

/// Upgrade while retaining the checked rows as well as their ordered
/// representation, so subsequent native operations need not parse them again.
pub fn upgrade_tree(
    graph: &Graph,
    steps: &[Step],
    from: i64,
    to: i64,
    value: Value,
) -> Result<(tree::Tree, Value), Error> {
    let mut rows = raw_tree(graph, value)?;
    for step in steps.iter().filter(|s| s.epoch > from && s.epoch <= to) {
        for (index, transforms) in &step.kinds {
            for row in &mut rows[*index] {
                for transform in transforms {
                    apply(transform, row);
                }
            }
        }
    }
    let mut out = Map::new();
    for (kind, rows) in graph.kinds.iter().zip(rows) {
        out.insert(
            kind.name.clone(),
            Value::Array(rows.into_iter().map(Value::Object).collect()),
        );
    }
    let tree = tree::parse(graph, "tree", Value::Object(out))?;
    tree::check(graph, "tree", &tree)?;
    let kinds = tree
        .kinds
        .iter()
        .map(|rows| rows.iter().collect())
        .collect();
    let rendered = tree::render(graph, kinds);
    Ok((tree, rendered))
}

/// A tree's rows by kind index, as JSON objects: a row is read by its role
/// columns only once every step has run, since a step may rename a parent
/// key or order column into the descriptor's name for it.
fn raw_tree(graph: &Graph, value: Value) -> Result<Vec<Vec<Map<String, Value>>>, Error> {
    let Value::Object(members) = value else {
        return Err(Error::request(
            "tree: a tree is a JSON object of kind name to rows",
        ));
    };
    let mut kinds = vec![Vec::new(); graph.kinds.len()];
    for (name, rows) in members {
        let Some(index) = graph.kind_index(&name) else {
            return Err(Error::new(
                "unknown_kind",
                format!("tree: kind {name:?} is not in the descriptor"),
            ));
        };
        let Value::Array(rows) = rows else {
            return Err(Error::request(format!(
                "tree.{name}: rows are a JSON array"
            )));
        };
        for (i, row) in rows.into_iter().enumerate() {
            let Value::Object(row) = row else {
                return Err(Error::row(format!(
                    "tree.{name}[{i}]: a row is a JSON object"
                )));
            };
            kinds[index].push(row);
        }
    }
    Ok(kinds)
}

fn apply(transform: &Transform, row: &mut Map<String, Value>) {
    match transform {
        Transform::Rename { from, to } => {
            if let Some(value) = row.remove(from) {
                row.insert(to.clone(), value);
            }
        }
        Transform::Drop { column } => {
            row.remove(column);
        }
        Transform::Fill { column, value } => {
            if row.get(column).is_none_or(Value::is_null) {
                row.insert(column.clone(), value.clone());
            }
        }
        Transform::Map { column, values } => {
            if let Some(current) = row.get_mut(column) {
                if let Some((_, new)) = values.iter().find(|(old, _)| old == current) {
                    *current = new.clone();
                }
            }
        }
    }
}

/// Read an epoch: an integer from 0 to [`MAX_EPOCH`].
pub fn epoch(member: &str, value: &Value) -> Result<i64, Error> {
    match value {
        Value::Number(n) => n.as_i64().filter(|e| (0..=MAX_EPOCH).contains(e)),
        _ => None,
    }
    .ok_or_else(|| {
        Error::request(format!(
            "upgrade: {member} is an epoch, an integer from 0 to {MAX_EPOCH}"
        ))
    })
}
