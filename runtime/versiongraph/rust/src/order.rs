//! Order keys (D137): `order_keys` makes string keys that sort between two
//! others, and `arrange` gives the fewest rows of one parent new keys so its
//! children read in the order wanted.

use std::collections::{BTreeMap, BTreeSet};

use serde_json::{Map, Value};
use superschematic_order_keys::{keys, longest_run};

use crate::descriptor::Graph;
use crate::error::Error;
use crate::tree::{self, Order, Row, Tree};

/// The most keys one `order_keys` call makes.
pub const MAX_COUNT: u64 = 1_000_000;

/// `order_keys`: `{"before"?, "after"?, "count"}` to `{"keys"}`.
pub fn order_keys(mut members: Map<String, Value>) -> Result<Value, Error> {
    let before = bound(&mut members, "before")?;
    let after = bound(&mut members, "after")?;
    let count = match members.get("count").and_then(Value::as_u64) {
        Some(count) if count <= MAX_COUNT => count as usize,
        _ => {
            return Err(Error::request(format!(
                "order_keys: count must be an integer from 0 to {MAX_COUNT}"
            )))
        }
    };
    let Some(keys) = keys(before.as_deref(), after.as_deref(), count) else {
        let name = |bound: Option<String>, absent: &str| match bound {
            Some(key) => format!("{key:?}"),
            None => absent.to_owned(),
        };
        return Err(Error::new(
            "no_order_key",
            format!(
                "order_keys: no key is made between {} and {}: the second must be above the first by more than trailing zeros",
                name(before, "the start"),
                name(after, "the end")
            ),
        ));
    };
    Ok(serde_json::json!({ "keys": keys }))
}

fn bound(members: &mut Map<String, Value>, member: &str) -> Result<Option<String>, Error> {
    match members.remove(member) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::String(key)) if tree::is_order_key(&key) => Ok(Some(key)),
        Some(_) => Err(Error::request(format!(
            "order_keys: {member} must be an order key, one or more characters of 0-9A-Za-z"
        ))),
    }
}

/// `arrange`: `{"descriptor", "tree", "kind", "parent"?, "keys"}` to
/// `{"rows"}`. `keys` are the entity keys of one parent's live children of
/// `kind` in the order wanted; `rows` are the children that need a new
/// order key to read so, each as an engine writes it, in that order. The
/// longest run of children already in order keeps its keys.
pub fn arrange(
    graph: &Graph,
    tree: &Tree,
    kind_name: &Value,
    parent: Option<&Value>,
    wanted: &Value,
) -> Result<Value, Error> {
    let Some(kind_name) = kind_name.as_str() else {
        return Err(Error::request("arrange: kind must be a string"));
    };
    let Some(index) = graph.kind_index(kind_name) else {
        return Err(Error::new(
            "unknown_kind",
            format!("arrange: kind {kind_name:?} is not in the descriptor"),
        ));
    };
    let kind = &graph.kinds[index];
    let column = match &kind.order {
        Some(column) if kind.order_is_key => column,
        Some(column) => {
            return Err(Error::new(
                "order_not_a_key",
                format!(
                    "arrange: kind {kind_name:?} orders by {column:?}, an integer; arrange gives string order keys, so save each row's order instead"
                ),
            ))
        }
        None => {
            return Err(Error::new(
                "order_not_a_key",
                format!("arrange: kind {kind_name:?} has no order column"),
            ))
        }
    };
    let parent = match parent {
        None | Some(Value::Null) => None,
        Some(Value::String(parent)) if !parent.is_empty() => {
            if kind.parent.is_none() {
                return Err(Error::new(
                    "invalid_arrangement",
                    format!("arrange: kind {kind_name:?} has no parent, so its rows have none"),
                ));
            }
            Some(parent.as_str())
        }
        Some(_) => {
            return Err(Error::request(
                "arrange: parent must be a non-empty string or null",
            ))
        }
    };
    let Value::Array(wanted) = wanted else {
        return Err(Error::request("arrange: keys must be an array of strings"));
    };
    let children: BTreeMap<&str, &Row> = tree.kinds[index]
        .iter()
        .filter(|row| !row.deleted && row.parent.as_deref() == parent)
        .map(|row| (row.key.as_str(), row))
        .collect();
    let mut rows: Vec<&Row> = Vec::with_capacity(wanted.len());
    let mut seen = BTreeSet::new();
    for key in wanted {
        let Some(key) = key.as_str() else {
            return Err(Error::request("arrange: keys must be an array of strings"));
        };
        let Some(row) = children.get(key) else {
            return Err(Error::new(
                "invalid_arrangement",
                format!("arrange: {kind_name} {key:?} is not a live child of the parent"),
            ));
        };
        if !seen.insert(key) {
            return Err(Error::new(
                "invalid_arrangement",
                format!("arrange: {kind_name} {key:?} is listed more than once"),
            ));
        }
        rows.push(row);
    }
    if let Some(missing) = children.keys().find(|key| !seen.contains(*key)) {
        return Err(Error::new(
            "invalid_arrangement",
            format!(
                "arrange: the parent's child {kind_name} {missing:?} is not listed; keys are every live child of the parent"
            ),
        ));
    }

    let orders: Vec<&str> = rows
        .iter()
        .map(|row| match &row.order {
            Order::Key(key) => key.as_str(),
            Order::Integer(_) => "",
        })
        .collect();
    // Children with equal order keys already sort by entity key.
    let mut kept = longest_run(rows.iter().map(|row| Some((&row.order, row.key.as_str()))));
    let mut out = Vec::new();
    let mut at = 0;
    while at < rows.len() {
        if kept[at] {
            at += 1;
            continue;
        }
        // A gap: the rows from here to the next kept one take keys between
        // their kept neighbors'. When no key lies between those, the
        // neighbor after gives its key up and the gap runs on to the next.
        let before = at.checked_sub(1).map(|i| orders[i]);
        let mut end = at;
        let new_keys = loop {
            while end < rows.len() && !kept[end] {
                end += 1;
            }
            let after = (end < rows.len()).then(|| orders[end]);
            match keys(before, after, end - at) {
                Some(keys) => break keys,
                None => kept[end] = false,
            }
        };
        for (row, key) in rows[at..end].iter().zip(new_keys) {
            if row.order == Order::Key(key.clone()) {
                continue;
            }
            let mut value = row.filled(kind);
            value.insert(column.clone(), Value::String(key));
            out.push(Value::Object(value));
        }
        at = end;
    }
    Ok(serde_json::json!({ "rows": out }))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn keys_divide_a_gap_evenly() {
        assert_eq!(keys(None, None, 1).unwrap(), ["V"]);
        assert_eq!(keys(None, None, 3).unwrap(), ["F", "V", "k"]);
        assert_eq!(keys(Some("A"), Some("C"), 1).unwrap(), ["B"]);
        assert_eq!(keys(Some("V"), Some("W"), 1).unwrap(), ["VV"]);
        assert_eq!(keys(Some("z"), None, 1).unwrap(), ["zV"]);
        assert_eq!(keys(None, Some("1"), 1).unwrap(), ["0V"]);
        assert_eq!(keys(None, None, 61).unwrap().len(), 61);
        assert_eq!(keys(None, None, 62).unwrap()[0], "0z");
    }

    #[test]
    fn keys_sort_strictly_between_their_bounds() {
        let bounds = [
            (None, None),
            (Some("A"), Some("A1")),
            (Some("A0"), Some("A01")),
            (Some("zzz"), None),
            (None, Some("001")),
            (Some("Vabc"), Some("Vabd")),
            (Some("9"), Some("A")),
        ];
        for (before, after) in bounds {
            for count in [1, 2, 7, 61, 62, 500] {
                let made = keys(before, after, count).unwrap();
                assert_eq!(made.len(), count);
                let mut last = before.unwrap_or("").to_owned();
                for key in &made {
                    assert!(tree::is_order_key(key));
                    assert!(!key.ends_with('0'));
                    assert!(*key > last, "{key} above {last}");
                    last = key.clone();
                }
                if let Some(after) = after {
                    assert!(last.as_str() < after);
                }
            }
        }
    }

    #[test]
    fn keys_refuse_bounds_with_nothing_between() {
        assert_eq!(keys(Some("A"), Some("A"), 1), None);
        assert_eq!(keys(Some("B"), Some("A"), 1), None);
        assert_eq!(keys(Some("A"), Some("A00"), 1), None);
        assert_eq!(keys(None, Some("0"), 1), None);
        assert_eq!(keys(Some("A"), Some("A"), 0).unwrap().len(), 0);
    }
}
