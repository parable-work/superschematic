//! GFM's tables: a row of cells between pipes, a row of dashes that says how
//! many columns there are and how each is aligned, and more rows. A pipe
//! after a backslash is the cell's own, wherever it stands: rows are taken
//! apart before their text is read, so in code too.

use std::cell::Cell;

use serde_json::{Map, Value};

use crate::model::{self, Block, Body, Inline, MarkKey, Marks, Piece};
use crate::vocab::{Spec, MAX_COLUMNS, MAX_NODES};

use super::inline::{self, Links, Part};

/// A table as it is read, its cells not yet.
pub(super) struct Table {
    pub id: Option<String>,
    pub aligns: Vec<Option<&'static str>>,
    /// The header's line, and each row's under the dashes.
    pub lines: Vec<String>,
}

/// The cells of a row, each as its text is read.
fn cells(line: &str) -> impl Iterator<Item = String> + '_ {
    let line = line.trim_matches([' ', '\t']);
    let line = line.strip_prefix('|').unwrap_or(line);
    let mut rest = Some(line).filter(|line| !line.is_empty());
    std::iter::from_fn(move || {
        let text = rest?;
        let mut from = 0;
        let end = loop {
            let Some(at) = text[from..].find('|').map(|at| at + from) else {
                break text.len();
            };
            if !text[..at].ends_with('\\') {
                break at;
            }
            from = at + 1;
        };
        // After the last pipe is no cell.
        rest = text.get(end + 1..).filter(|rest| !rest.is_empty());
        Some(text[..end].trim_matches([' ', '\t']).replace("\\|", "|"))
    })
}

/// How the row of dashes aligns each column; `None` for a line that is none.
/// It has a pipe: one of dashes alone is a heading's.
pub(super) fn dashes(line: &str) -> Option<Vec<Option<&'static str>>> {
    let bare = |c: char| matches!(c, '|' | '-' | ':' | ' ' | '\t');
    if !line.contains('|') || !line.chars().all(bare) {
        return None;
    }
    let align = |cell: String| {
        let (left, right) = (cell.starts_with(':'), cell.ends_with(':'));
        let dashes = cell.strip_prefix(':').unwrap_or(&cell);
        let dashes = dashes.strip_suffix(':').unwrap_or(dashes);
        let known = !dashes.is_empty() && dashes.chars().all(|c| c == '-');
        known.then_some(match (left, right) {
            (true, true) => Some("center"),
            (true, false) => Some("left"),
            (false, true) => Some("right"),
            (false, false) => None,
        })
    };
    let aligns: Vec<_> = cells(line).map(align).collect::<Option<_>>()?;
    (!aligns.is_empty()).then_some(aligns)
}

/// Whether a line may be the header of a table of so many columns: it has a
/// pipe that stands for itself, and no line break at its end, after which it
/// goes on.
pub(super) fn heads(line: &str, columns: usize) -> bool {
    let slashes = line.len() - line.trim_end_matches('\\').len();
    let mut pipes = line.match_indices('|');
    pipes.any(|(at, _)| !line[..at].ends_with('\\'))
        && slashes.is_multiple_of(2)
        && cells(line).take(columns + 1).count() == columns
}

/// Whether two lines, one under the other, start a table.
pub(super) fn starts(line: &str, next: &str) -> bool {
    dashes(next).is_some_and(|aligns| heads(line, aligns.len()))
}

/// What a table's tag says of it, by the place of each column and row.
#[derive(Default)]
pub(super) struct Said {
    pub header_row: Option<bool>,
    pub header_column: Option<bool>,
    pub widths: Vec<Value>,
    pub columns: Vec<Value>,
    pub rows: Vec<Value>,
}

impl Said {
    /// What a tag's attributes say. One it does not know, or whose value is
    /// none for it, is passed over: a table has its text either way.
    pub fn of(attrs: &Map<String, Value>) -> Self {
        let list = |name: &str| attrs.get(name).and_then(Value::as_array).cloned();
        Said {
            header_row: attrs.get("headerRow").and_then(Value::as_bool),
            header_column: attrs.get("headerColumn").and_then(Value::as_bool),
            widths: list("widths").unwrap_or_default(),
            columns: list("columns").unwrap_or_default(),
            rows: list("rows").unwrap_or_default(),
        }
    }
}

impl Table {
    /// A table with nothing in it.
    pub fn empty() -> Self {
        Table {
            id: None,
            aligns: Vec::new(),
            lines: Vec::new(),
        }
    }

    /// The table's block. A short row is filled with empty cells and a long
    /// one cut, as GFM has it. `spare` is how many cells may be filled in the
    /// whole document, which bounds what a short text comes to: a table past
    /// it, or past the columns one may have, is refused as it is.
    pub fn finish(self, said: &Said, spec: &Spec, links: &Links, spare: &Cell<usize>) -> Block {
        let count = self.aligns.len();
        let ids = |ids: &[Value], count: usize| -> Vec<Option<String>> {
            let known = |id: &Value| id.as_str().map(str::to_owned);
            let ids: Vec<_> = ids.iter().map(known).collect();
            match ids.len() == count {
                true => ids,
                false => vec![None; count],
            }
        };
        let mut parts = Vec::with_capacity(count + self.lines.len());
        let columns = self.aligns.into_iter().zip(ids(&said.columns, count));
        for (at, (align, id)) in columns.enumerate() {
            let mut column = Block::new("tableColumn", Body::Nothing);
            column.id = id;
            let align = align.map(Value::from);
            let width = said.widths.get(at).cloned();
            for (name, value) in [("align", align), ("width", width)] {
                let rule = spec.attr("tableColumn", name);
                let known = |value: &Value| rule.is_some_and(|rule| spec.accepts(&rule, value));
                let value = value.filter(known);
                column
                    .attrs
                    .extend(value.map(|value| (name.to_owned(), value)));
            }
            parts.push(column);
        }
        let rows = ids(&said.rows, self.lines.len());
        for (line, id) in self.lines.iter().zip(rows) {
            let mut row: Vec<Block> = cells(line)
                .take(count)
                .map(|text| Block::new("tableCell", Body::Text(words(&text, links))))
                .collect();
            let short = count - row.len();
            if count <= MAX_COLUMNS && short <= spare.get() {
                spare.set(spare.get() - short);
                let empty = || Block::new("tableCell", Body::Text(Vec::new()));
                row.extend((0..short).map(|_| empty()));
            }
            let mut row = Block::new("tableRow", Body::Blocks(row));
            row.id = id;
            parts.push(row);
        }
        let mut table = Block::new("table", Body::Blocks(parts));
        table.id = self.id;
        let header_row = said.header_row.unwrap_or(true);
        table.attrs.insert("headerRow".into(), header_row.into());
        let header_column = said.header_column.map(Value::from);
        table
            .attrs
            .extend(header_column.map(|flag| ("headerColumn".to_owned(), flag)));
        table
    }
}

/// How many cells a document's tables may be filled with.
pub(super) fn spare() -> Cell<usize> {
    Cell::new(MAX_NODES)
}

// words is a cell's text. An image, which is a block of its own and has no
// place in one, is a link to it.
fn words(text: &str, links: &Links) -> Vec<Inline> {
    let mut out = Vec::new();
    for part in inline::read(text, links) {
        match part {
            Part::Text(runs) => {
                for run in runs {
                    match run.piece {
                        Piece::Text(text) => model::push_text(&mut out, &text, &run.marks),
                        Piece::Atom { .. } => out.push(run),
                    }
                }
            }
            Part::Image(image) => {
                let word = |name: &str| image.attrs.get(name).and_then(Value::as_str);
                let src = word("src").unwrap_or_default();
                let alt = word("alt").filter(|alt| !alt.is_empty()).unwrap_or(src);
                let mut attrs = Map::new();
                attrs.insert("href".into(), src.into());
                attrs.extend(word("title").map(|title| ("title".to_owned(), title.into())));
                model::push_text(&mut out, alt, &Marks::from([(MarkKey::Link, attrs)]));
            }
        }
    }
    out
}
