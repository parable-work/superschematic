//! A row that became another (D147, #1348): where a document names it, in the
//! mark of a link, in a mention and in an attribute of a project's block, it
//! names the other. Nothing else of the document changes: no block is made or
//! moved, and no letter written, so an editor's caret and what others type at
//! the same time stay as they are.
//!
//! The caller says which key is the row's and what is written for it, for a
//! key may have more than one form.

use loro::{Container, LoroMap, LoroResult, LoroText, LoroTree, LoroValue, ValueOrContainer};
use serde_json::{Map, Value};

use crate::tree::{from_loro, to_loro, ATOM_MARK, ATTR, TEXT, TYPE};
use crate::vocab::Spec;

const ROW_LINK: &str = "rowLink";
const MENTION: &str = "mention";

/// The key to write for one a document holds, when it is the row's that
/// became another.
type Key<'a> = &'a dyn Fn(&str) -> Option<String>;

// named makes the attributes of a link or a mention name the other row. It
// answers whether they named the row.
fn named(attrs: Option<&mut Value>, table: &str, key: Key<'_>) -> bool {
    let Some(attrs) = attrs.and_then(Value::as_object_mut) else {
        return false;
    };
    if attrs.get("table").and_then(Value::as_str) != Some(table) {
        return false;
    }
    held(attrs, "key", key)
}

// held writes the other row's key in the attribute that holds the row's.
fn held(attrs: &mut Map<String, Value>, attr: &str, key: Key<'_>) -> bool {
    let Some(value) = attrs.get_mut(attr) else {
        return false;
    };
    match value.as_str().and_then(key) {
        Some(other) => {
            *value = Value::String(other);
            true
        }
        None => false,
    }
}

/// Makes a field's tree name the other row, the blocks that left the document
/// included: an undo brings one back. It answers whether anything named the
/// row.
pub fn tree(tree: &LoroTree, spec: &Spec, table: &str, key: Key<'_>) -> LoroResult<bool> {
    let mut changed = false;
    for node in tree.get_nodes(false) {
        let data = tree.get_meta(node.id)?;
        changed |= attrs(&data, spec, table, key)?;
        if let Some(ValueOrContainer::Container(Container::Text(text))) = data.get(TEXT) {
            changed |= marks(&text, table, key)?;
        }
    }
    Ok(changed)
}

fn attrs(data: &LoroMap, spec: &Spec, table: &str, key: Key<'_>) -> LoroResult<bool> {
    let text = |name: &str| match data.get(name) {
        Some(ValueOrContainer::Value(LoroValue::String(text))) => Some(text.to_string()),
        _ => None,
    };
    let kind = text(TYPE);
    let Some(custom) = kind.and_then(|kind| spec.custom(&kind)) else {
        return Ok(false);
    };
    let mut changed = false;
    for (attr, _) in custom.refs.iter().filter(|(_, of)| of == table) {
        let name = format!("{ATTR}{attr}");
        if let Some(other) = text(&name).as_deref().and_then(key) {
            data.insert(&name, other)?;
            changed = true;
        }
    }
    Ok(changed)
}

// marks writes a mark again over the letters it is on, which is how a text
// says a mark's new value.
fn marks(text: &LoroText, table: &str, key: Key<'_>) -> LoroResult<bool> {
    let mut writes: Vec<(std::ops::Range<usize>, &str, Value)> = Vec::new();
    let mut at = 0;
    for run in text.to_delta() {
        let loro::TextDelta::Insert { insert, attributes } = run else {
            continue;
        };
        let end = at + insert.chars().count();
        for (name, value) in attributes.into_iter().flatten() {
            let mut value = from_loro(&value);
            let (name, renamed) = match name.as_str() {
                ROW_LINK => (ROW_LINK, named(Some(&mut value), table, key)),
                ATOM_MARK if value.get("type").and_then(Value::as_str) == Some(MENTION) => {
                    (ATOM_MARK, named(value.get_mut("attrs"), table, key))
                }
                _ => continue,
            };
            if !renamed {
                continue;
            }
            // A link over bold and plain letters is one link.
            match writes
                .iter_mut()
                .rfind(|(_, mark, _)| *mark == name)
                .filter(|(range, _, last)| range.end == at && *last == value)
            {
                Some((range, _, _)) => range.end = end,
                None => writes.push((at..end, name, value)),
            }
        }
        at = end;
    }
    for (range, mark, value) in &writes {
        text.mark(range.clone(), mark, to_loro(value))?;
    }
    Ok(!writes.is_empty())
}

/// Makes a document's JSON name the other row, and leaves everything else of
/// it as it was written. It answers whether anything named the row.
pub fn value(node: &mut Value, spec: &Spec, table: &str, key: Key<'_>) -> bool {
    let Some(node) = node.as_object_mut() else {
        return false;
    };
    let mut changed = false;
    let kind = node.get("type").and_then(Value::as_str).unwrap_or_default();
    if kind == MENTION {
        changed |= named(node.get_mut("attrs"), table, key);
    } else if let Some(custom) = spec.custom(kind) {
        if let Some(attrs) = node.get_mut("attrs").and_then(Value::as_object_mut) {
            for (attr, _) in custom.refs.iter().filter(|(_, of)| of == table) {
                changed |= held(attrs, attr, key);
            }
        }
    }
    for mark in node
        .get_mut("marks")
        .and_then(Value::as_array_mut)
        .into_iter()
        .flatten()
    {
        if mark.get("type").and_then(Value::as_str) == Some(ROW_LINK) {
            changed |= named(mark.get_mut("attrs"), table, key);
        }
    }
    for child in node
        .get_mut("content")
        .and_then(Value::as_array_mut)
        .into_iter()
        .flatten()
    {
        changed |= value(child, spec, table, key);
    }
    changed
}
