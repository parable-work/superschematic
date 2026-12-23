//! Walks from one row of a type to the rows above or below it by an own
//! field that holds the key of another row of the type (#1360), over every
//! live row of the type: what a store that reads rows, development mode's,
//! is answered from. Runtime mode's store answers the same walks in one
//! statement each.

use std::collections::{BTreeMap, BTreeSet};

use superschematic_rules::{key_of, Cursor};

use crate::store::StoredRow;

/// A row a walk reached and its distance from the row it started at.
pub(crate) type Walked<'r> = (u32, &'r StoredRow);

fn parent_of(row: &StoredRow, field: &str) -> Option<String> {
    row.data.get(field).and_then(key_of)
}

/// The rows above `key`, nearest first, at most `depth`. It ends at a row
/// whose field holds none and at a key no row holds; a cycle runs to the
/// depth, which is the core's to find.
pub(crate) fn above<'r>(
    rows: &'r [StoredRow],
    field: &str,
    key: &str,
    depth: u32,
) -> Vec<Walked<'r>> {
    let by_id: BTreeMap<&str, &StoredRow> = rows.iter().map(|row| (row.id.as_str(), row)).collect();
    let mut out = Vec::new();
    let mut next = by_id.get(key).and_then(|row| parent_of(row, field));
    for at in 1..=depth {
        let Some(row) = next.as_deref().and_then(|key| by_id.get(key)).copied() else {
            break;
        };
        out.push((at, row));
        next = parent_of(row, field);
    }
    out
}

/// The rows below `key`, by distance and then key, at most `depth` levels
/// down, after a cursor. Never `key` itself nor a row twice, so a cycle ends
/// it.
pub(crate) fn below<'r>(
    rows: &'r [StoredRow],
    field: &str,
    key: &str,
    depth: u32,
    after: Option<&Cursor>,
) -> Vec<Walked<'r>> {
    let mut under: BTreeMap<String, Vec<&StoredRow>> = BTreeMap::new();
    for row in rows {
        if let Some(parent) = parent_of(row, field) {
            under.entry(parent).or_default().push(row);
        }
    }
    let mut seen: BTreeSet<&str> = BTreeSet::from([key]);
    let mut level: Vec<&str> = vec![key];
    let mut out = Vec::new();
    for at in 1..=depth {
        let mut found: Vec<&StoredRow> = Vec::new();
        for parent in &level {
            for row in under.get(*parent).into_iter().flatten() {
                if seen.insert(row.id.as_str()) {
                    found.push(row);
                }
            }
        }
        if found.is_empty() {
            break;
        }
        found.sort_by(|a, b| a.id.cmp(&b.id));
        level = found.iter().map(|row| row.id.as_str()).collect();
        out.extend(found.into_iter().map(|row| (at, row)));
    }
    if let Some(after) = after {
        out.retain(|(at, row)| (*at, row.id.as_str()) > (after.depth, after.key.as_str()));
    }
    out
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    fn rows(given: &[(&str, Option<&str>)]) -> Vec<StoredRow> {
        given
            .iter()
            .map(|(id, parent)| StoredRow {
                id: (*id).to_owned(),
                version: 1,
                data: json!({ "parentId": parent })
                    .as_object()
                    .cloned()
                    .unwrap_or_default(),
                ..StoredRow::default()
            })
            .collect()
    }

    fn keys(walked: Vec<Walked<'_>>) -> Vec<(u32, String)> {
        walked
            .into_iter()
            .map(|(at, row)| (at, row.id.clone()))
            .collect()
    }

    fn named(given: &[(u32, &str)]) -> Vec<(u32, String)> {
        given
            .iter()
            .map(|(at, id)| (*at, (*id).to_owned()))
            .collect()
    }

    #[test]
    fn a_walk_goes_by_distance_and_then_key() {
        let rows = rows(&[
            ("a", None),
            ("c", Some("a")),
            ("b", Some("a")),
            ("d", Some("c")),
            ("e", Some("b")),
            ("lost", Some("gone")),
        ]);
        assert_eq!(
            keys(above(&rows, "parentId", "e", 64)),
            named(&[(1, "b"), (2, "a")])
        );
        assert_eq!(keys(above(&rows, "parentId", "e", 1)), named(&[(1, "b")]));
        assert!(above(&rows, "parentId", "lost", 64).is_empty());
        assert_eq!(
            keys(below(&rows, "parentId", "a", 64, None)),
            named(&[(1, "b"), (1, "c"), (2, "d"), (2, "e")])
        );
        assert_eq!(
            keys(below(
                &rows,
                "parentId",
                "a",
                64,
                Some(&Cursor::new(1, "c"))
            )),
            named(&[(2, "d"), (2, "e")])
        );
        assert_eq!(
            keys(below(&rows, "parentId", "gone", 1, None)),
            named(&[(1, "lost")])
        );
    }

    #[test]
    fn a_cycle_ends_a_walk() {
        let rows = rows(&[("a", Some("c")), ("b", Some("a")), ("c", Some("b"))]);
        assert_eq!(
            keys(below(&rows, "parentId", "a", 64, None)),
            named(&[(1, "b"), (2, "c")])
        );
        assert_eq!(above(&rows, "parentId", "a", 7).len(), 7);
    }
}
