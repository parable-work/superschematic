//! What a document says apart from its form: its plain text, and the rows it
//! names. The database derives both for every write (#1348); the core reads
//! the text for its own use.

use std::collections::BTreeSet;

use serde_json::Value;

use crate::model::{Block, Body, Doc, Inline, MarkKey, Piece};
use crate::vocab::Spec;

/// The text of a text block's runs: a line break is a newline, a mention
/// nothing.
pub fn text_of_runs(runs: &[Inline]) -> String {
    let mut out = String::new();
    for run in runs {
        match &run.piece {
            Piece::Text(text) => out.push_str(text),
            Piece::Atom { kind, .. } if kind == "hardBreak" => out.push('\n'),
            Piece::Atom { .. } => {}
        }
    }
    out
}

/// A block's own text: a text block's, an image's alt or a file's name.
pub fn text_of_block(block: &Block) -> String {
    let attr = |name: &str| {
        let value = block.attrs.get(name).and_then(Value::as_str);
        value.unwrap_or_default().to_owned()
    };
    match (&block.body, block.kind.as_str()) {
        (Body::Text(runs), _) => text_of_runs(runs),
        (_, "image") => attr("alt"),
        (_, "file") => attr("name"),
        _ => String::new(),
    }
}

/// The document's text: its blocks' texts in document order, a line each,
/// empty ones left out.
pub fn text(doc: &Doc) -> String {
    let mut lines: Vec<String> = Vec::new();
    doc.walk(&mut |block| {
        let text = text_of_block(block);
        if !text.is_empty() {
            lines.push(text);
        }
    });
    lines.join("\n")
}

/// The rows the document names, as distinct pairs of a table and a key, in
/// that order.
pub fn references(doc: &Doc, spec: &Spec) -> Vec<(String, String)> {
    let mut found = BTreeSet::new();
    let pair = |attrs: &serde_json::Map<String, Value>| {
        let text = |name: &str| attrs.get(name).and_then(Value::as_str).map(str::to_owned);
        Some((text("table")?, text("key")?))
    };
    doc.walk(&mut |block| {
        if let Some(custom) = spec.custom(&block.kind) {
            for (attr, table) in &custom.refs {
                if let Some(key) = block.attrs.get(attr).and_then(Value::as_str) {
                    found.insert((table.clone(), key.to_owned()));
                }
            }
        }
        for run in block.runs() {
            if let Piece::Atom { kind, attrs } = &run.piece {
                if kind == "mention" {
                    found.extend(pair(attrs));
                }
            }
            if let Some(attrs) = run.marks.get(&MarkKey::RowLink) {
                found.extend(pair(attrs));
            }
        }
    });
    found.into_iter().collect()
}
