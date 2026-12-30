//! Writes a document in its text form. Each block is written as people write
//! it, and a text whose marks Markdown's own signs cannot write where they
//! stand (a bold that ends in a space) takes tags in their place: the text is
//! read back before it is given, so what is written is what is meant.

use serde_json::{Map, Value};

use crate::model::{Block, Body, Doc, Inline, MarkKey, Marks, Piece};
use crate::vocab::{self, Spec};

use super::inline::{self, Links, Part};
use super::{table, tag};

/// Writes a document as its text form, with each block's id before it when
/// asked.
pub fn render(doc: &Doc, ids: bool, spec: &Spec) -> String {
    render_blocks(&doc.blocks, ids, spec)
}

/// Writes some blocks in their text form.
pub fn render_blocks(blocks: &[Block], ids: bool, spec: &Spec) -> String {
    let writer = Writer { ids, spec };
    let mut out = writer.blocks(blocks, false).join("\n");
    if !out.is_empty() {
        out.push('\n');
    }
    out
}

struct Writer<'s> {
    ids: bool,
    spec: &'s Spec,
}

/// The signs a text's marks are written with.
#[derive(Clone, Copy)]
struct Signs {
    bold: bool,
    italic: Option<char>,
    strike: bool,
    code: bool,
}

/// The ways to write a text's marks, the plainest first. The last is tags
/// alone, which stand anywhere.
const WAYS: [Signs; 5] = [
    Signs {
        bold: true,
        italic: Some('*'),
        strike: true,
        code: true,
    },
    Signs {
        bold: true,
        italic: Some('_'),
        strike: true,
        code: true,
    },
    Signs {
        bold: false,
        italic: Some('*'),
        strike: true,
        code: true,
    },
    Signs {
        bold: false,
        italic: None,
        strike: false,
        code: true,
    },
    Signs {
        bold: false,
        italic: None,
        strike: false,
        code: false,
    },
];

impl Writer<'_> {
    // blocks is some blocks' lines, a blank line between two. `item` says
    // they are a list item's.
    fn blocks(&self, blocks: &[Block], item: bool) -> Vec<String> {
        let mut lines: Vec<String> = Vec::new();
        // The sign of the list just written, which the next one may not have.
        let mut before: Option<(bool, bool)> = None;
        for (at, block) in blocks.iter().enumerate() {
            let ordered = block.kind == "orderedList";
            let list = ordered || matches!(block.kind.as_str(), "bulletList" | "taskList");
            let other = match before {
                Some((was, other)) if list && was == ordered => !other,
                _ => false,
            };
            let id = block.id.as_deref().filter(|_| self.ids);
            let first = item && at == 0;
            let written = self.block(block, other, first);
            // A list goes right under the words of its item, as people write
            // it, when it cannot be read as more of them, nor the two as a
            // table's first lines.
            let tight =
                item && list
                    && at > 0
                    && blocks[at - 1].kind == "paragraph"
                    && id.is_none()
                    && written.first().is_some_and(|line| {
                        ["- ", "* ", "1. ", "1) "].iter().any(|sign| {
                            line.strip_prefix(sign).is_some_and(|rest| !rest.is_empty())
                        }) && !lines.last().is_some_and(|over| table::starts(over, line))
                    });
            if at > 0 && !tight {
                lines.push(String::new());
            }
            lines.extend(id.map(id_line));
            lines.extend(written);
            before = list.then_some((ordered, other));
        }
        lines
    }

    fn block(&self, block: &Block, other: bool, first: bool) -> Vec<String> {
        match (block.kind.as_str(), &block.body) {
            ("paragraph", Body::Text(runs)) => match runs.is_empty() {
                true => vec!["<p></p>".to_owned()],
                false => lines_of(&text(runs, Of::Paragraph)),
            },
            ("heading", Body::Text(runs)) => {
                let level = block
                    .attrs
                    .get("level")
                    .and_then(vocab::whole)
                    .map_or(1, |level| level.clamp(1, 6));
                let mut line = "#".repeat(usize::try_from(level).unwrap_or(1));
                if !runs.is_empty() {
                    line.push(' ');
                    line.push_str(&text(runs, Of::Heading));
                }
                vec![line]
            }
            ("codeBlock", Body::Text(runs)) => code(block, runs),
            ("blockquote", Body::Blocks(children)) => {
                let lines = self.blocks(children, false);
                if lines.is_empty() {
                    return vec![">".to_owned()];
                }
                let quoted = lines.into_iter().map(|line| match line.is_empty() {
                    true => ">".to_owned(),
                    false => format!("> {line}"),
                });
                quoted.collect()
            }
            ("bulletList" | "orderedList" | "taskList", Body::Blocks(items)) => {
                self.list(block, items, other)
            }
            // In an item `---` would be read with the item's own sign.
            ("horizontalRule", _) => vec![if first { "___" } else { "---" }.to_owned()],
            ("image", _) => vec![image(block)],
            ("table", Body::Blocks(parts)) => self.table(block, parts),
            (kind, Body::Blocks(children)) => {
                let mut lines = vec![tag::written(kind, in_order(block, self.spec), false)];
                lines.extend(self.blocks(children, false));
                lines.push(format!("</{kind}>"));
                lines
            }
            (kind, _) => {
                let attrs = in_order(block, self.spec);
                vec![tag::written(kind, attrs, true)]
            }
        }
    }

    // table writes a table as GFM does. What that has no words for, a first
    // row that is no header, a first column that is one, a width and an id,
    // goes in a tag around it.
    fn table(&self, table: &Block, parts: &[Block]) -> Vec<String> {
        let (columns, rows): (Vec<&Block>, Vec<&Block>) =
            parts.iter().partition(|part| part.kind == "tableColumn");
        let mut lines = Vec::new();
        for row in rows.iter().filter(|_| !columns.is_empty()) {
            let cells = (0..columns.len()).map(|at| row.children().get(at));
            let cells = cells.map(|cell| cell.map_or(String::new(), |cell| in_cell(cell.runs())));
            lines.push(format!("| {} |", cells.collect::<Vec<_>>().join(" | ")));
            if lines.len() == 1 {
                let align = |column: &&Block| match column.attrs.get("align")?.as_str()? {
                    "left" => Some(":---"),
                    "center" => Some(":---:"),
                    "right" => Some("---:"),
                    _ => None,
                };
                let dashes = columns.iter().map(|column| align(column).unwrap_or("---"));
                lines.push(format!("| {} |", dashes.collect::<Vec<_>>().join(" | ")));
            }
        }
        let flag = |name: &str| table.attrs.get(name).and_then(Value::as_bool) == Some(true);
        let mut said = String::new();
        if !flag("headerRow") {
            said.push_str(" headerRow={false}");
        }
        if flag("headerColumn") {
            said.push_str(" headerColumn={true}");
        }
        let mut list = |name: &str, values: Vec<Value>| {
            if values.iter().any(|value| !value.is_null()) {
                said.push_str(&format!(" {name}={{{}}}", Value::Array(values)));
            }
        };
        let width = |column: &&Block| column.attrs.get("width").cloned().unwrap_or_default();
        list("widths", columns.iter().map(width).collect());
        if self.ids {
            let id = |part: &&Block| Value::from(part.id.clone());
            list("columns", columns.iter().map(id).collect());
            list("rows", rows.iter().map(id).collect());
        }
        if !said.is_empty() || lines.is_empty() {
            lines.insert(0, format!("<table{said}>"));
            lines.push("</table>".to_owned());
        }
        lines
    }

    fn list(&self, list: &Block, items: &[Block], other: bool) -> Vec<String> {
        let ordered = list.kind == "orderedList";
        let start = list.attrs.get("start").and_then(vocab::whole).unwrap_or(1);
        let last = i64::try_from(items.len())
            .ok()
            .and_then(|count| start.checked_add(count));
        let counts = start >= 0 && last.is_some_and(|last| last <= 1_000_000_000);
        if items.is_empty() || !counts {
            let name = match list.kind.as_str() {
                "orderedList" => "ordered-list",
                "taskList" => "task-list",
                _ => "bullet-list",
            };
            let mut lines = vec![tag::written(name, &list.attrs, false)];
            if !items.is_empty() {
                let mut plain = list.clone();
                plain.attrs = Map::new();
                lines.extend(self.list(&plain, items, false));
            }
            lines.push(format!("</{name}>"));
            return lines;
        }
        let mut lines = Vec::new();
        for (at, item) in items.iter().enumerate() {
            let mut sign = match (ordered, other) {
                (false, false) => "-".to_owned(),
                (false, true) => "*".to_owned(),
                (true, _) => {
                    let number = start.saturating_add(i64::try_from(at).unwrap_or(i64::MAX));
                    format!("{number}{}", if other { ')' } else { '.' })
                }
            };
            let indent = " ".repeat(sign.len() + 1);
            if item.kind == "taskItem" {
                let checked = item.attrs.get("checked").and_then(Value::as_bool);
                sign.push_str(if checked == Some(true) {
                    " [x]"
                } else {
                    " [ ]"
                });
            }
            let id = item.id.as_deref().filter(|_| self.ids);
            if let Some(id) = id {
                sign.push(' ');
                sign.push_str(&id_line(id));
            }
            let mut inside = self.blocks(item.children(), true).into_iter();
            // A list in an item, and a block with its own id, start a line of
            // their own.
            let apart = id.is_some()
                || item.children().first().is_some_and(|first| {
                    matches!(
                        first.kind.as_str(),
                        "bulletList" | "orderedList" | "taskList"
                    )
                });
            if !apart {
                if let Some(line) = inside.next() {
                    sign.push(' ');
                    sign.push_str(&line);
                }
            }
            lines.push(sign);
            lines.extend(inside.map(|line| match line.is_empty() {
                true => line,
                false => format!("{indent}{line}"),
            }));
        }
        lines
    }
}

// in_order is a block's attributes in the order its type lists them.
fn in_order<'b>(block: &'b Block, spec: &Spec) -> Vec<(&'b String, &'b Value)> {
    let names = spec.attr_names(&block.kind);
    let place = |name: &str| names.iter().position(|one| *one == name);
    let mut attrs: Vec<(&String, &Value)> = block.attrs.iter().collect();
    attrs.sort_by_key(|(name, _)| place(name));
    attrs
}

fn id_line(id: &str) -> String {
    let mut out = "<!-- id: ".to_owned();
    for c in id.chars() {
        if c.is_alphanumeric() || matches!(c, '-' | '_' | '@' | ':' | '.' | '/') {
            out.push(c);
        } else {
            tag::push_reference(&mut out, c);
        }
    }
    out.push_str(" -->");
    out
}

fn lines_of(text: &str) -> Vec<String> {
    text.split('\n').map(str::to_owned).collect()
}

fn image(block: &Block) -> String {
    let word = |name: &str| block.attrs.get(name).and_then(Value::as_str);
    let (src, alt, title) = (word("src"), word("alt"), word("title"));
    match src {
        Some(src) if alt != Some("") => {
            let mut out = "![".to_owned();
            escape(&mut out, alt.unwrap_or_default(), true, true, false);
            out.push_str("](");
            push_target(&mut out, src, title);
            out.push(')');
            out
        }
        _ => tag::written("image", &block.attrs, true),
    }
}

fn push_target(out: &mut String, href: &str, title: Option<&str>) {
    let bare = !href.is_empty()
        && !href.contains(|c: char| c == ' ' || c.is_control() || matches!(c, '(' | ')' | '<'));
    if !bare {
        out.push('<');
    }
    push_quoted(out, href, &['<', '>', '\\']);
    if !bare {
        out.push('>');
    }
    if let Some(title) = title {
        out.push_str(" \"");
        push_quoted(out, title, &['"', '\\']);
        out.push('"');
    }
}

fn push_quoted(out: &mut String, text: &str, signs: &[char]) {
    for (at, c) in text.char_indices() {
        match c {
            c if signs.contains(&c) => {
                out.push('\\');
                out.push(c);
            }
            '\n' | '\r' => tag::push_reference(out, c),
            '&' if tag::looks_like_entity(&text[at..]) => out.push_str("&amp;"),
            c => out.push(c),
        }
    }
}

// code writes a code block between fences no line of it is as long as. One
// that is commented on, or holds a carriage return, is a tag, whose lines
// hold the comments' tags.
fn code(block: &Block, runs: &[Inline]) -> Vec<String> {
    let mut plain = String::new();
    for run in runs {
        if let Piece::Text(text) = &run.piece {
            plain.push_str(text);
        }
    }
    if plain.contains('\r') || runs.iter().any(|run| !run.marks.is_empty()) {
        let mut out = tag::written("code-block", &block.attrs, false);
        out.push('\n');
        marked(&mut out, runs, |out, run, _| {
            let Piece::Text(text) = &run.piece else {
                return;
            };
            for (at, c) in text.char_indices() {
                let rest = &text[at..];
                match c {
                    '\\' => out.push_str("\\\\"),
                    '<' => out.push_str("\\<"),
                    '&' if tag::looks_like_entity(rest) => out.push_str("&amp;"),
                    '\r' => tag::push_reference(out, c),
                    c => out.push(c),
                }
            }
        });
        out.push_str("\n</code-block>");
        return lines_of(&out);
    }
    let longest = |sign: char| {
        let mut most = 0;
        let mut now = 0;
        for c in plain.chars() {
            now = if c == sign { now + 1 } else { 0 };
            most = most.max(now);
        }
        most
    };
    let mut info = String::new();
    match block.attrs.get("language").and_then(Value::as_str) {
        Some("") => info.push_str("\"\""),
        Some(language) => {
            for c in language.chars() {
                match c {
                    '&' | '\\' | '`' | '"' | '<' => tag::push_reference(&mut info, c),
                    c if c.is_whitespace() || c.is_control() => tag::push_reference(&mut info, c),
                    c => info.push(c),
                }
            }
        }
        None => {}
    }
    // A language that starts with the other fence's sign is no longer fence.
    let fence = "`".repeat(longest('`').max(2) + 1);
    let mut lines = vec![format!("{fence}{info}")];
    if !plain.is_empty() {
        lines.extend(lines_of(&plain));
    }
    lines.push(fence);
    lines
}

// marked writes each run between the tags of its marks, a mark that several
// runs share once around them all.
fn marked(out: &mut String, runs: &[Inline], mut each: impl FnMut(&mut String, &Inline, usize)) {
    tagged(out, runs, &WAYS[4], |_| None, &mut each);
}

type Held<'r> = (&'r MarkKey, &'r Map<String, Value>);

// tagged writes runs under their marks. `left_out` names a mark that the
// run's own text writes.
fn tagged(
    out: &mut String,
    runs: &[Inline],
    signs: &Signs,
    left_out: impl Fn(&Inline) -> Option<MarkKey>,
    each: &mut impl FnMut(&mut String, &Inline, usize),
) {
    let none = Marks::new();
    let mut open: Vec<Held<'_>> = Vec::new();
    for at in 0..=runs.len() {
        let run = runs.get(at);
        let marks = run.map_or(&none, |run| &run.marks);
        let own = run.and_then(&left_out);
        let wanted =
            |(key, attrs): &Held<'_>| own.as_ref() != Some(*key) && marks.get(*key) == Some(*attrs);
        let stay = open
            .iter()
            .position(|held| !wanted(held))
            .unwrap_or(open.len());
        while open.len() > stay {
            if let Some((key, attrs)) = open.pop() {
                close_mark(out, key, attrs, signs);
            }
        }
        let Some(run) = run else {
            return;
        };
        let mut new: Vec<(usize, Held<'_>)> = marks
            .iter()
            .filter(|held| wanted(held) && !open.contains(held))
            .map(|held| {
                // The mark that lasts longest goes around the others.
                let lasts = runs[at..].iter().take(64);
                let lasts = lasts.take_while(|run| run.marks.get(held.0) == Some(held.1));
                (lasts.count(), held)
            })
            .collect();
        new.sort_by(|a, b| b.0.cmp(&a.0).then(b.1 .0.cmp(a.1 .0)));
        for (_, held) in new {
            open_mark(out, held.0, held.1, signs);
            open.push(held);
        }
        each(out, run, at);
    }
}

// sign is what a mark is written with on both sides, `None` when it takes a
// tag.
fn sign(key: &MarkKey, signs: &Signs) -> Option<&'static str> {
    match key {
        MarkKey::Bold if signs.bold => Some("**"),
        MarkKey::Italic => match signs.italic? {
            '_' => Some("_"),
            _ => Some("*"),
        },
        MarkKey::Strike if signs.strike => Some("~~"),
        _ => None,
    }
}

fn mark_tag(key: &MarkKey) -> &'static str {
    match key {
        MarkKey::Bold => "b",
        MarkKey::Italic => "i",
        MarkKey::Underline => "u",
        MarkKey::Strike => "s",
        MarkKey::Code => "code",
        MarkKey::RowLink => "row-link",
        MarkKey::Comment(_) | MarkKey::Link => "comment",
    }
}

fn open_mark(out: &mut String, key: &MarkKey, attrs: &Map<String, Value>, signs: &Signs) {
    if let Some(sign) = sign(key, signs) {
        return out.push_str(sign);
    }
    match key {
        MarkKey::Link => out.push('['),
        MarkKey::Comment(thread) => {
            let mut attrs = Map::new();
            attrs.insert("thread".into(), Value::from(thread.as_str()));
            out.push_str(&tag::written("comment", &attrs, false));
        }
        key => out.push_str(&tag::written(mark_tag(key), attrs, false)),
    }
}

fn close_mark(out: &mut String, key: &MarkKey, attrs: &Map<String, Value>, signs: &Signs) {
    if let Some(sign) = sign(key, signs) {
        return out.push_str(sign);
    }
    if *key == MarkKey::Link {
        let word = |name: &str| attrs.get(name).and_then(Value::as_str);
        out.push_str("](");
        push_target(out, word("href").unwrap_or_default(), word("title"));
        return out.push(')');
    }
    out.push_str("</");
    out.push_str(mark_tag(key));
    out.push('>');
}

/// The block a text is of, which says what its lines are.
#[derive(Clone, Copy, PartialEq, Eq)]
enum Of {
    Paragraph,
    /// One line, whose first sign is its own.
    Heading,
    /// A part of a line.
    Cell,
}

// in_cell writes a cell's runs. A pipe would end the cell, wherever it
// stands, and after a backslash it does not.
fn in_cell(runs: &[Inline]) -> String {
    text(runs, Of::Cell).replace('|', "\\|")
}

// text writes a text block's runs, in the plainest way that reads back.
fn text(runs: &[Inline], of: Of) -> String {
    let links = Links::new();
    let mut out = String::new();
    for signs in &WAYS {
        out = text_with(runs, of, signs);
        let read = inline::read(&out, &links);
        if matches!(read.as_slice(), [Part::Text(read)] if read == runs) {
            break;
        }
    }
    out
}

fn text_with(runs: &[Inline], of: Of, signs: &Signs) -> String {
    let mut out = String::new();
    // Code between backticks is written with its text.
    let own = |run: &Inline| match &run.piece {
        Piece::Text(text)
            if signs.code
                && run.marks.contains_key(&MarkKey::Code)
                && !text.contains(['\n', '\r']) =>
        {
            Some(MarkKey::Code)
        }
        _ => None,
    };
    let is_break = |run: Option<&Inline>| {
        run.is_none_or(|run| matches!(&run.piece, Piece::Atom { kind, .. } if kind == "hardBreak"))
    };
    tagged(&mut out, runs, signs, own, &mut |out, run, at| {
        match &run.piece {
            Piece::Text(text) if own(run).is_some() => {
                let mut most = 0;
                let mut now = 0;
                for c in text.chars() {
                    now = if c == '`' { now + 1 } else { 0 };
                    most = most.max(now);
                }
                let fence = "`".repeat(most + 1);
                let spaced = text.starts_with(' ') && text.ends_with(' ');
                let pad = text.starts_with('`')
                    || text.ends_with('`')
                    || spaced && !text.trim_matches(' ').is_empty();
                let pad = if pad { " " } else { "" };
                out.push_str(&format!("{fence}{pad}{text}{pad}{fence}"));
            }
            Piece::Text(text) => {
                let starts = out.is_empty() || out.ends_with('\n');
                let mut text = text.as_str();
                // No block starts in a cell, but its edges are no text.
                if let Some(rest) = text
                    .strip_prefix([' ', '\t'])
                    .filter(|_| starts && of == Of::Cell)
                {
                    tag::push_reference(out, if text.starts_with(' ') { ' ' } else { '\t' });
                    text = rest;
                }
                let starts = starts && of != Of::Cell;
                let last = at + 1 == runs.len();
                escape(out, text, starts, is_break(runs.get(at + 1)), last);
                // A heading's closing signs are no part of it.
                if of == Of::Heading && last && text.ends_with('#') && out.ends_with('#') {
                    out.pop();
                    if out.ends_with('\\') {
                        out.pop();
                    }
                    out.push_str("\\#");
                }
            }
            Piece::Atom { kind, .. } if kind == "hardBreak" => {
                let last = at + 1 == runs.len();
                out.push_str(match of {
                    Of::Paragraph if !last => "\\\n",
                    _ => "<br>",
                });
            }
            Piece::Atom { kind, attrs } => out.push_str(&tag::written(kind, attrs, true)),
        }
    });
    out
}

// escape writes a text so that nothing in it stands for more than itself.
// `starts` says it starts a line, `ends` that it ends one, and `last_run` that
// nothing at all follows, such as a link, which makes a `!` before it an image.
fn escape(out: &mut String, text: &str, starts: bool, ends: bool, last_run: bool) {
    let mut rest = text;
    if starts {
        rest = escape_start(out, text);
    }
    let last = rest.char_indices().next_back().map(|(at, _)| at);
    let mut before = out.chars().next_back().filter(|_| rest.len() < text.len());
    for (at, c) in rest.char_indices() {
        let after = &rest[at + c.len_utf8()..];
        let next = after.chars().next();
        match c {
            '\n' | '\r' => tag::push_reference(out, c),
            ' ' | '\t' if ends && Some(at) == last => tag::push_reference(out, c),
            '\\' | '`' | '*' | '~' | '[' | ']' => {
                out.push('\\');
                out.push(c);
            }
            // Between two letters it is no sign.
            '_' if before.is_some_and(char::is_alphanumeric)
                && next.is_some_and(char::is_alphanumeric) =>
            {
                out.push(c);
            }
            '_' => out.push_str("\\_"),
            '!' if next.is_none() && !last_run => out.push_str("\\!"),
            '<' if next.is_none_or(|c| c.is_alphabetic() || matches!(c, '/' | '!' | '?')) => {
                out.push_str("\\<");
            }
            '&' if tag::looks_like_entity(&rest[at..]) => out.push_str("&amp;"),
            c => out.push(c),
        }
        before = Some(c);
    }
}

// escape_start writes what a line may not start with, and answers what is
// left of the text.
fn escape_start<'t>(out: &mut String, text: &'t str) -> &'t str {
    let Some(first) = text.chars().next() else {
        return text;
    };
    let ended = |text: &str| text.is_empty() || text.starts_with([' ', '\t']);
    let rest = &text[first.len_utf8()..];
    match first {
        ' ' | '\t' => tag::push_reference(out, first),
        '>' | '=' => {
            out.push('\\');
            out.push(first);
        }
        '#' if ended(text.trim_start_matches('#')) => out.push_str("\\#"),
        '-' if ended(rest) || rest.starts_with('-') => out.push_str("\\-"),
        '+' if ended(rest) => out.push_str("\\+"),
        '0'..='9' => {
            let after = text.trim_start_matches(|c: char| c.is_ascii_digit());
            let digits = text.len() - after.len();
            let sign = after.chars().next().filter(|c| matches!(c, '.' | ')'));
            let Some(sign) = sign.filter(|_| ended(&after[1..])) else {
                return text;
            };
            out.push_str(&text[..digits]);
            out.push('\\');
            out.push(sign);
            return &after[1..];
        }
        _ => return text,
    }
    rest
}
