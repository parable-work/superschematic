//! Walk either the stored JSON or the editor's typed document without
//! converting between them. Each adapter only supplies borrowed nodes.

use std::collections::BTreeSet;

use serde_json::{Map, Value};

use super::vocab::{self, Spec};

pub type Attrs = Map<String, Value>;

/// The block, inline and mark information that affects derived values.
pub enum Part<'a> {
    Block(&'a str, Option<&'a Attrs>),
    Text(&'a str),
    Atom(&'a str, Option<&'a Attrs>),
    RowLink(Option<&'a Attrs>),
}

pub trait Document {
    fn visit(&self, emit: &mut dyn FnMut(Part<'_>));
}

impl Document for Value {
    fn visit(&self, emit: &mut dyn FnMut(Part<'_>)) {
        let kind = self.get("type").and_then(Value::as_str).unwrap_or_default();
        let attrs = self.get("attrs").and_then(Value::as_object);
        if kind == "text" {
            emit(Part::Text(
                self.get("text").and_then(Value::as_str).unwrap_or_default(),
            ));
        } else if vocab::atom_attrs(kind).is_some() {
            emit(Part::Atom(kind, attrs));
        } else {
            emit(Part::Block(kind, attrs));
        }
        for mark in self
            .get("marks")
            .and_then(Value::as_array)
            .into_iter()
            .flatten()
        {
            if mark.get("type").and_then(Value::as_str) == Some("rowLink") {
                emit(Part::RowLink(mark.get("attrs").and_then(Value::as_object)));
            }
        }
        for child in self
            .get("content")
            .and_then(Value::as_array)
            .into_iter()
            .flatten()
        {
            child.visit(emit);
        }
    }
}

fn attr<'a>(attrs: Option<&'a Attrs>, name: &str) -> Option<&'a str> {
    attrs?.get(name)?.as_str()
}

/// Text of a document, one nonempty block per line.
pub fn text(doc: &impl Document) -> String {
    let mut out = String::new();
    let mut inline = false;
    let mut start = true;
    doc.visit(&mut |part| {
        let piece = match part {
            Part::Block(kind, attrs) => {
                inline = vocab::standard(kind).is_some_and(|b| b.holds.text());
                start = true;
                match kind {
                    "image" => attr(attrs, "alt"),
                    "file" => attr(attrs, "name"),
                    _ => None,
                }
            }
            Part::Text(s) if inline => Some(s),
            Part::Atom("hardBreak", _) if inline => Some("\n"),
            _ => None,
        };
        if let Some(s) = piece.filter(|s| !s.is_empty()) {
            if start && !out.is_empty() {
                out.push('\n');
            }
            out.push_str(s);
            start = false;
        }
    });
    out
}

/// Distinct rows in table and key order.
pub fn references(doc: &impl Document, spec: Option<&Spec>) -> Vec<(String, String)> {
    let mut found = BTreeSet::new();
    let mut add = |table: &str, key: &str| {
        if !table.is_empty() && !key.is_empty() {
            found.insert((table.to_owned(), key.to_owned()));
        }
    };
    doc.visit(&mut |part| match part {
        Part::Block(kind, attrs) => {
            if let Some(block) = spec.and_then(|s| s.custom(kind)) {
                for (name, table) in &block.refs {
                    if let Some(key) = attr(attrs, name) {
                        add(table, key);
                    }
                }
            }
        }
        Part::Atom("mention", attrs) | Part::RowLink(attrs) => {
            if let (Some(table), Some(key)) = (attr(attrs, "table"), attr(attrs, "key")) {
                add(table, key);
            }
        }
        _ => {}
    });
    found.into_iter().collect()
}
