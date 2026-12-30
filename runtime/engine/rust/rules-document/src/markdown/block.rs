//! The blocks of the text form, read line by line as CommonMark reads them:
//! each line first continues the blocks it stands in, then opens the ones it
//! starts, and what is left is text. A tag that holds Markdown is one more
//! block a line can stand in, which every line continues until its closing
//! tag. The text of paragraphs waits until the last line, for a link may be
//! defined after it.

use std::cell::Cell;

use serde_json::{Map, Value};

use crate::model::{self, Block, Body, Doc, Inline};
use crate::vocab::{Holds, Spec};

use super::inline::{self, Links, Part};
use super::table::{self, Said, Table};
use super::tag;

/// How many blocks a line may stand in. A document is half as deep, a list
/// and its item two of its levels; past it a sign is the text it is.
const DEEPEST: usize = 64;

/// A block that holds others, still open.
struct Open {
    kind: Kind,
    id: Option<String>,
    children: Vec<Raw>,
    /// The id a comment gave the next block here.
    next_id: Option<String>,
}

enum Kind {
    Doc,
    Quote,
    List {
        sign: char,
        start: i64,
    },
    Item {
        /// How far its content is indented.
        offset: usize,
        checked: Option<bool>,
        /// Whether it has anything yet: one that starts with a blank line
        /// ends at a second.
        begun: bool,
    },
    Tag {
        name: String,
        attrs: Map<String, Value>,
        /// How far its first line is indented, which every line may be.
        indent: Option<usize>,
    },
}

/// A block read, its text not yet.
enum Raw {
    Text {
        id: Option<String>,
        /// A heading's level.
        level: Option<usize>,
        text: String,
    },
    List {
        id: Option<String>,
        sign: char,
        start: i64,
        items: Vec<Item>,
    },
    Quote {
        id: Option<String>,
        children: Vec<Raw>,
    },
    Tag {
        id: Option<String>,
        name: String,
        attrs: Map<String, Value>,
        children: Vec<Raw>,
    },
    Table(Table),
    Done(Block),
}

struct Item {
    id: Option<String>,
    checked: Option<bool>,
    children: Vec<Raw>,
}

/// The block the last line added to, when it holds text.
enum Leaf {
    None,
    Paragraph {
        id: Option<String>,
        text: String,
        /// Whether its last line may head a table: one that left the quote or
        /// the item the paragraph is in does not, nor one indented as code.
        heads: bool,
    },
    Table(Table),
    Fence {
        id: Option<String>,
        sign: char,
        len: usize,
        indent: usize,
        language: Option<String>,
        lines: Vec<String>,
    },
    Indented {
        id: Option<String>,
        lines: Vec<String>,
    },
    Code {
        id: Option<String>,
        attrs: Map<String, Value>,
        lines: Vec<String>,
    },
}

/// A place in a line. A tab stands for the spaces up to the next column of
/// four, which a block may take a part of.
#[derive(Clone, Copy)]
struct Cursor<'l> {
    rest: &'l str,
    column: usize,
    /// Spaces of a tab that is taken in part.
    spare: usize,
}

impl<'l> Cursor<'l> {
    fn indent(&self) -> usize {
        let mut column = self.column + self.spare;
        for b in self.rest.bytes() {
            match b {
                b' ' => column += 1,
                b'\t' => column += 4 - column % 4,
                _ => break,
            }
        }
        column - self.column
    }

    fn words(&self) -> &'l str {
        self.rest.trim_start_matches([' ', '\t'])
    }

    fn blank(&self) -> bool {
        self.words().is_empty()
    }

    // skip takes some columns of space, or all there are.
    fn skip(&mut self, columns: usize) {
        let mut left = columns;
        while left > 0 {
            if self.spare > 0 {
                let used = self.spare.min(left);
                self.spare -= used;
                self.column += used;
                left -= used;
                continue;
            }
            match self.rest.as_bytes().first() {
                Some(b' ') => self.spare = 1,
                Some(b'\t') => self.spare = 4 - self.column % 4,
                _ => return,
            }
            self.rest = &self.rest[1..];
        }
    }

    fn skip_indent(&mut self) {
        self.skip(self.indent());
    }

    // take takes bytes that are no space.
    fn take(&mut self, len: usize) {
        self.column += self.rest[..len].chars().count();
        self.rest = &self.rest[len..];
    }

    // text is what is left, with the spaces a taken tab left over.
    fn text(&self) -> String {
        format!("{}{}", " ".repeat(self.spare), self.rest)
    }
}

struct Blocks<'s> {
    spec: &'s Spec,
    open: Vec<Open>,
    leaf: Leaf,
    links: Links,
}

/// Reads a document from its text form. Any text reads as one: what is no
/// Markdown and no tag of this form is the text it is.
pub fn parse(text: &str, spec: &Spec) -> Doc {
    Doc {
        blocks: side_by_side(parse_blocks(text, spec)),
    }
}

/// Reads the blocks of a part of a document. A `<column>` outside `<columns>`
/// is one still, for where the part goes says whether it has a place.
pub fn parse_blocks(text: &str, spec: &Spec) -> Vec<Block> {
    let mut blocks = Blocks {
        spec,
        open: Vec::new(),
        leaf: Leaf::None,
        links: Links::new(),
    };
    blocks.start(Kind::Doc);
    let text = text.strip_prefix('\u{feff}').unwrap_or(text);
    let mut rest = text;
    while !rest.is_empty() {
        let end = rest.find(['\n', '\r']).unwrap_or(rest.len());
        blocks.line(&rest[..end]);
        let ending = if rest[end..].starts_with("\r\n") {
            2
        } else {
            1
        };
        rest = rest.get(end + ending..).unwrap_or_default();
    }
    blocks.settle(1);
    let children = blocks.open.pop().map(|doc| doc.children);
    let finish = Finish {
        spec,
        links: &blocks.links,
        spare: table::spare(),
    };
    finish.all(children.unwrap_or_default())
}

// marker is a list item's sign, the number it gives, and its length.
fn marker(text: &str) -> Option<(char, i64, usize)> {
    let first = text.chars().next()?;
    let (sign, start, len) = if matches!(first, '-' | '+' | '*') {
        (first, 1, 1)
    } else {
        let digits = text.bytes().take_while(u8::is_ascii_digit).count();
        if !(1..=9).contains(&digits) {
            return None;
        }
        let sign = text[digits..].chars().next()?;
        if !matches!(sign, '.' | ')') {
            return None;
        }
        (sign, text[..digits].parse().ok()?, digits + 1)
    };
    let ended = text[len..].is_empty() || text[len..].starts_with([' ', '\t']);
    ended.then_some((sign, start, len))
}

fn is_rule(text: &str) -> bool {
    let sign = text.chars().next().filter(|c| matches!(c, '-' | '_' | '*'));
    sign.is_some_and(|sign| {
        text.chars().filter(|c| *c == sign).count() >= 3
            && text.chars().all(|c| c == sign || c == ' ' || c == '\t')
    })
}

// is_pipe says a line is a pipe alone, which is no row of a table.
fn is_pipe(text: &str) -> bool {
    text.trim_end_matches([' ', '\t']) == "|"
}

// fence is a code fence's sign, its length and the rest of its line.
fn fence(text: &str) -> Option<(char, usize, &str)> {
    let sign = text.chars().next().filter(|c| matches!(c, '`' | '~'))?;
    let info = text.trim_start_matches(sign);
    let len = text.len() - info.len();
    (len >= 3 && !(sign == '`' && info.contains('`'))).then_some((sign, len, info))
}

// heading is an ATX heading's level and its text.
fn heading(text: &str) -> Option<(usize, &str)> {
    let rest = text.trim_start_matches('#');
    let level = text.len() - rest.len();
    if !(1..=6).contains(&level) || !(rest.is_empty() || rest.starts_with([' ', '\t'])) {
        return None;
    }
    let bare = rest.trim_matches([' ', '\t']);
    let opened = bare.trim_end_matches('#');
    let closed = opened.is_empty() || opened.ends_with([' ', '\t']);
    let words = if closed { opened } else { bare };
    Some((level, words.trim_end_matches([' ', '\t'])))
}

// block_tag is the type a tag that stands on its own is of.
fn block_tag<'n>(name: &'n str, spec: &'n Spec) -> Option<&'n str> {
    match name {
        "callout" | "toggle" | "image" | "file" | "columns" | "column" | "table" => Some(name),
        "code-block" => Some("codeBlock"),
        "bullet-list" => Some("bulletList"),
        "ordered-list" => Some("orderedList"),
        "task-list" => Some("taskList"),
        name => spec.custom(name).map(|custom| custom.name.as_str()),
    }
}

// closed_in is what stands before a tag's closing one on its line, and what
// stands after it.
fn closed_in<'t>(text: &'t str, name: &str) -> Option<(&'t str, &'t str)> {
    let mut open = 1;
    let mut from = 0;
    while let Some(at) = text[from..].find('<').map(|at| at + from) {
        from = at + 1;
        if text[..at].ends_with('\\') {
            continue;
        }
        if let Some((_, len)) = tag::close(&text[at..]).filter(|(one, _)| *one == name) {
            open -= 1;
            if open == 0 {
                return Some((&text[..at], &text[at + len..]));
            }
        } else if let Some(tag) = tag::open(&text[at..]) {
            open += usize::from(tag.name == name && !tag.closed);
            from = at + tag.len;
        }
    }
    None
}

// language is a fence's: the first word after it.
fn language(info: &str) -> Option<String> {
    let word = info.split_whitespace().next()?;
    Some(match word {
        "\"\"" => String::new(),
        word => tag::unescaped(word, true),
    })
}

fn code(id: Option<String>, mut attrs: Map<String, Value>, runs: Vec<Inline>, spec: &Spec) -> Raw {
    let id = id.or_else(|| taken_id(&mut attrs));
    Raw::Done(Block {
        id,
        attrs: fitted("codeBlock", attrs, spec),
        kind: "codeBlock".into(),
        body: Body::Text(runs),
    })
}

fn plain(lines: &[String]) -> Vec<Inline> {
    let mut runs = Vec::new();
    model::push_text(&mut runs, &lines.join("\n"), &model::Marks::new());
    runs
}

fn taken_id(attrs: &mut Map<String, Value>) -> Option<String> {
    match attrs.get("id") {
        Some(Value::String(id)) => {
            let id = id.clone();
            attrs.remove("id");
            Some(id)
        }
        _ => None,
    }
}

// fitted makes a value written as text the number or the flag its attribute
// takes: `level="2"` for `level={2}`. What fits neither way stays, for the
// checker to name.
fn fitted(kind: &str, mut attrs: Map<String, Value>, spec: &Spec) -> Map<String, Value> {
    for (name, value) in &mut attrs {
        let (Some(rule), Value::String(text)) = (spec.attr(kind, name), &*value) else {
            continue;
        };
        if spec.accepts(&rule, value) {
            continue;
        }
        if let Ok(read) = serde_json::from_str::<Value>(text) {
            if spec.accepts(&rule, &read) {
                *value = read;
            }
        }
    }
    attrs
}

impl Blocks<'_> {
    fn start(&mut self, kind: Kind) {
        let id = self.take_id();
        self.open.push(Open {
            kind,
            id,
            children: Vec::new(),
            next_id: None,
        });
    }

    fn take_id(&mut self) -> Option<String> {
        self.open.last_mut().and_then(|open| open.next_id.take())
    }

    fn add(&mut self, raw: Raw) {
        if let Some(open) = self.open.last_mut() {
            open.children.push(raw);
        }
    }

    // room makes the last open block one that takes any block: a list takes
    // its items alone.
    fn room(&mut self) {
        if matches!(
            self.open.last(),
            Some(Open {
                kind: Kind::List { .. },
                ..
            })
        ) {
            self.settle(self.open.len() - 1);
        }
    }

    fn close_leaf(&mut self) {
        let raw = match std::mem::replace(&mut self.leaf, Leaf::None) {
            Leaf::None => return,
            Leaf::Table(table) => Raw::Table(table),
            Leaf::Paragraph { id, text, .. } => {
                let text = inline::definitions(&text, &mut self.links);
                let text = text.trim_end_matches([' ', '\t', '\n']);
                if text.is_empty() {
                    // An item of definitions alone has something all the same.
                    let last = self.open.last_mut().map(|open| &mut open.kind);
                    if let Some(Kind::Item { begun, .. }) = last {
                        *begun = true;
                    }
                    return;
                }
                Raw::Text {
                    id,
                    level: None,
                    text: text.to_owned(),
                }
            }
            Leaf::Fence {
                id,
                language,
                lines,
                ..
            } => {
                let mut attrs = Map::new();
                attrs.extend(language.map(|name| ("language".to_owned(), Value::from(name))));
                code(id, attrs, plain(&lines), self.spec)
            }
            Leaf::Indented { id, mut lines } => {
                while lines.last().is_some_and(|line| line.trim().is_empty()) {
                    lines.pop();
                }
                code(id, Map::new(), plain(&lines), self.spec)
            }
            Leaf::Code { id, attrs, lines } => {
                code(id, attrs, inline::read_code(&lines.join("\n")), self.spec)
            }
        };
        self.add(raw);
    }

    // settle closes every block past the first few.
    fn settle(&mut self, keep: usize) {
        self.close_leaf();
        while self.open.len() > keep.max(1) {
            let Some(done) = self.open.pop() else {
                return;
            };
            let Open {
                kind,
                id,
                children,
                next_id,
            } = done;
            let raw = match kind {
                Kind::Doc => return,
                Kind::Quote => Raw::Quote { id, children },
                Kind::Tag { name, attrs, .. } => Raw::Tag {
                    id,
                    name,
                    attrs,
                    children,
                },
                Kind::Item { checked, .. } => {
                    // A list holds its items among its children, one each.
                    Raw::List {
                        id: None,
                        sign: ' ',
                        start: 0,
                        items: vec![Item {
                            id,
                            checked,
                            children,
                        }],
                    }
                }
                Kind::List { sign, start } => {
                    // The id a comment gave no item is the next block's.
                    if let Some(open) = self.open.last_mut() {
                        open.next_id = next_id.or(open.next_id.take());
                    }
                    Raw::List {
                        id,
                        sign,
                        start,
                        items: children
                            .into_iter()
                            .flat_map(|raw| match raw {
                                Raw::List { items, .. } => items,
                                _ => Vec::new(),
                            })
                            .collect(),
                    }
                }
            };
            self.add(raw);
        }
    }

    fn has_open_tag(&self, name: &str) -> Option<usize> {
        self.open.iter().rposition(
            |open| matches!(&open.kind, Kind::Tag { name: one, .. } if one.as_str() == name),
        )
    }

    // continued takes what of a line continues the open blocks, and answers
    // how many it does.
    fn continued(&mut self, cursor: &mut Cursor<'_>) -> usize {
        let last = self.open.len() - 1;
        let has_leaf = !matches!(self.leaf, Leaf::None);
        for (at, open) in self.open.iter_mut().enumerate() {
            let has_more = at < last || has_leaf || !open.children.is_empty();
            match &mut open.kind {
                Kind::Doc | Kind::List { .. } => {}
                Kind::Quote => {
                    if cursor.indent() > 3 || !cursor.words().starts_with('>') {
                        return at;
                    }
                    cursor.skip_indent();
                    cursor.take(1);
                    cursor.skip(1);
                }
                Kind::Item { offset, begun, .. } => {
                    let begun = *begun || has_more;
                    if cursor.indent() >= *offset && (begun || !cursor.blank()) {
                        cursor.skip(*offset);
                    } else if cursor.blank() && begun {
                        cursor.skip_indent();
                    } else {
                        return at;
                    }
                }
                Kind::Tag { indent, .. } => match indent {
                    Some(indent) => cursor.skip((*indent).min(cursor.indent())),
                    None if cursor.blank() => {}
                    None => {
                        *indent = Some(cursor.indent());
                        cursor.skip_indent();
                    }
                },
            }
        }
        self.open.len()
    }

    fn line(&mut self, line: &str) {
        let mut cursor = Cursor {
            rest: line,
            column: 0,
            spare: 0,
        };
        let keep = self.continued(&mut cursor);
        // Whether the line stands where the last one did.
        let same = keep == self.open.len();
        if same && self.leaf_line(&mut cursor) {
            return;
        }
        self.starts(cursor, keep, same);
    }

    // starts reads what is left of a line: the blocks it starts, and text.
    fn starts(&mut self, mut cursor: Cursor<'_>, mut keep: usize, mut same: bool) {
        // Closing tags at the end of the line, for after what is before them.
        let mut closing = Vec::new();
        self.strip_closing(&mut cursor, &mut closing);
        while !cursor.blank() {
            let paragraph = matches!(self.leaf, Leaf::Paragraph { .. });
            if cursor.indent() > 3 {
                let table = same && matches!(self.leaf, Leaf::Table(_));
                if paragraph || table && !self.interrupts(cursor.words()) {
                    break;
                }
                self.settle(keep);
                self.room();
                cursor.skip(4);
                self.leaf = Leaf::Indented {
                    id: self.take_id(),
                    lines: vec![cursor.text()],
                };
                return self.close_tags(closing);
            }
            let words = cursor.words();
            if same && paragraph && self.dashed(words) {
                return self.close_tags(closing);
            }
            if let Some((level, text)) = heading(words) {
                self.settle(keep);
                self.room();
                let id = self.take_id();
                self.add(Raw::Text {
                    id,
                    level: Some(level),
                    text: text.to_owned(),
                });
                return self.close_tags(closing);
            }
            if same && paragraph && self.underlined(words) {
                return self.close_tags(closing);
            }
            if let Some((sign, len, info)) = fence(words) {
                self.settle(keep);
                self.room();
                self.leaf = Leaf::Fence {
                    id: self.take_id(),
                    sign,
                    len,
                    indent: cursor.indent(),
                    language: language(info),
                    lines: Vec::new(),
                };
                return self.close_tags(closing);
            }
            if is_rule(words) {
                self.settle(keep);
                self.room();
                let mut rule = Block::new("horizontalRule", Body::Nothing);
                rule.id = self.take_id();
                self.add(Raw::Done(rule));
                return self.close_tags(closing);
            }
            let deep = self.open.len().min(keep) >= DEEPEST;
            if words.starts_with('>') && !deep {
                self.settle(keep);
                self.room();
                cursor.skip_indent();
                cursor.take(1);
                cursor.skip(1);
                self.start(Kind::Quote);
            } else if let Some(found) = marker(words).filter(|_| !deep) {
                // A list may stand right under a paragraph only when it
                // cannot be a line of it that starts with a sign.
                let (_, start, len) = found;
                if same && paragraph && (start != 1 || words[len..].trim().is_empty()) {
                    break;
                }
                self.settle(keep);
                self.item(&mut cursor, found);
            } else if words.starts_with('<') && !deep {
                if !self.tag_line(&mut cursor, keep) {
                    break;
                }
            } else {
                break;
            }
            keep = self.open.len();
            same = false;
            if !matches!(self.leaf, Leaf::None) {
                return self.close_tags(closing);
            }
        }
        self.text_line(cursor, keep, same);
        self.close_tags(closing);
    }

    // leaf_line gives a line to the code it stands in.
    fn leaf_line(&mut self, cursor: &mut Cursor<'_>) -> bool {
        match &mut self.leaf {
            Leaf::Fence {
                sign,
                len,
                indent,
                lines,
                ..
            } => {
                let words = cursor.words();
                let bare = words.trim_start_matches(*sign);
                if cursor.indent() <= 3
                    && words.len() - bare.len() >= *len
                    && bare.trim_matches([' ', '\t']).is_empty()
                {
                    self.close_leaf();
                    return true;
                }
                cursor.skip((*indent).min(cursor.indent()));
                lines.push(cursor.text());
                true
            }
            Leaf::Code { lines, .. } => {
                if tag::close(cursor.words()).is_some_and(|(name, _)| name == "code-block") {
                    self.close_leaf();
                } else {
                    lines.push(cursor.text());
                }
                true
            }
            Leaf::Indented { lines, .. } => {
                if cursor.blank() || cursor.indent() > 3 {
                    cursor.skip(4);
                    lines.push(cursor.text());
                    return true;
                }
                self.close_leaf();
                false
            }
            _ => false,
        }
    }

    // interrupts says whether a line ends the table above it, though it is
    // indented as code is.
    fn interrupts(&self, words: &str) -> bool {
        let tag = || match (tag::open(words), tag::close(words)) {
            (Some(tag), _) => tag.name == "p" || block_tag(tag.name, self.spec).is_some(),
            (_, Some((name, _))) => self.has_open_tag(name).is_some(),
            _ => tag::id(words).is_some(),
        };
        heading(words).is_some()
            || fence(words).is_some()
            || is_rule(words)
            || words.starts_with('>')
            || marker(words).is_some()
            || is_pipe(words)
            || tag()
    }

    // dashed makes a table of the last line of a paragraph when this one is
    // the row of dashes under it. That line is the paragraph's only one, or
    // starts with a pipe, which ends the paragraph before it.
    fn dashed(&mut self, words: &str) -> bool {
        let Leaf::Paragraph { text, heads, id } = &mut self.leaf else {
            return false;
        };
        let Some(aligns) = table::dashes(words).filter(|_| *heads) else {
            return false;
        };
        // What it defines is no part of it, and is read once.
        let left = inline::definitions(text, &mut self.links).len();
        text.drain(..text.len() - left);
        let at = text.rfind('\n').map_or(0, |at| at + 1);
        let header = &text[at..];
        if at > 0 && !header.starts_with('|') || !table::heads(header, aligns.len()) {
            return false;
        }
        let mut table = Table {
            id: None,
            aligns,
            lines: vec![header.to_owned()],
        };
        text.truncate(at);
        if at == 0 {
            table.id = id.take();
        }
        self.close_leaf();
        self.leaf = Leaf::Table(table);
        true
    }

    fn underlined(&mut self, words: &str) -> bool {
        let bare = words.trim_end_matches([' ', '\t']);
        let level = match bare.chars().next() {
            Some('=') if bare.bytes().all(|b| b == b'=') => 1,
            Some('-') if bare.bytes().all(|b| b == b'-') => 2,
            _ => return false,
        };
        let Leaf::Paragraph { id, text, .. } = &mut self.leaf else {
            return false;
        };
        let left = inline::definitions(text, &mut self.links);
        let left = left.trim_end_matches([' ', '\t', '\n']).to_owned();
        if left.is_empty() {
            text.clear();
            return false;
        }
        let id = id.take();
        self.leaf = Leaf::None;
        self.add(Raw::Text {
            id,
            level: Some(level),
            text: left,
        });
        true
    }

    fn item(&mut self, cursor: &mut Cursor<'_>, (sign, start, len): (char, i64, usize)) {
        let goes_on = matches!(
            self.open.last(),
            Some(Open { kind: Kind::List { sign: one, .. }, .. }) if *one == sign
        );
        if !goes_on {
            self.room();
            self.start(Kind::List { sign, start });
        }
        let indent = cursor.indent();
        cursor.skip_indent();
        cursor.take(len);
        let spaces = match cursor.indent() {
            _ if cursor.blank() => 1,
            spaces if spaces > 4 => 1,
            spaces => spaces,
        };
        cursor.skip(spaces);
        let mut checked = None;
        if matches!(sign, '-' | '+' | '*') {
            for (mark, value) in [("[ ]", false), ("[x]", true), ("[X]", true)] {
                let after = cursor.rest.strip_prefix(mark);
                if after.is_some_and(|after| after.is_empty() || after.starts_with([' ', '\t'])) {
                    checked = Some(value);
                }
            }
        }
        if checked.is_some() {
            cursor.take(3);
            cursor.skip(1);
        }
        self.start(Kind::Item {
            offset: indent + len + spaces,
            checked,
            begun: checked.is_some(),
        });
        if let Some((id, len)) = tag::id(cursor.rest) {
            cursor.take(len);
            if let Some(open) = self.open.last_mut() {
                open.id = Some(id);
                if let Kind::Item { begun, .. } = &mut open.kind {
                    *begun = true;
                }
            }
            if cursor.indent() <= 4 {
                cursor.skip_indent();
            }
        }
    }

    // tag_line reads a tag that stands where a block starts: it answers false
    // for one that is no block's, which is text.
    fn tag_line(&mut self, cursor: &mut Cursor<'_>, keep: usize) -> bool {
        let words = cursor.words();
        if let Some((id, len)) = tag::id(words) {
            cursor.skip_indent();
            cursor.take(len);
            cursor.skip_indent();
            self.settle(keep);
            if let Some(open) = self.open.last_mut() {
                open.next_id = Some(id);
            }
            return true;
        }
        if let Some((name, len)) = tag::close(words) {
            let Some(place) = self.has_open_tag(name).filter(|place| *place < keep) else {
                return false;
            };
            cursor.skip_indent();
            cursor.take(len);
            self.settle(place);
            return true;
        }
        let Some(found) = tag::open(words) else {
            return false;
        };
        let (name, len, closed) = (found.name, found.len, found.closed);
        let mut attrs = found.attrs;
        if name == "p" {
            let rest = words[len..].trim_end_matches([' ', '\t']);
            let text = if closed {
                Some(rest)
            } else {
                rest.strip_suffix("</p>")
            };
            let Some(text) = text.filter(|text| !closed || text.is_empty()) else {
                return false;
            };
            self.settle(keep);
            self.room();
            let id = taken_id(&mut attrs).or(self.take_id());
            self.add(Raw::Text {
                id,
                level: None,
                text: text.trim_matches([' ', '\t']).to_owned(),
            });
            cursor.rest = "";
            cursor.spare = 0;
            return true;
        }
        let Some(kind) = block_tag(name, self.spec).map(str::to_owned) else {
            return false;
        };
        cursor.skip_indent();
        cursor.take(len);
        self.settle(keep);
        self.room();
        let id = taken_id(&mut attrs).or(self.take_id());
        if kind == "codeBlock" {
            let inner = cursor.rest.trim_end_matches([' ', '\t']);
            let one = inner.strip_suffix("</code-block>");
            if let Some(text) = one.or(closed.then_some("")) {
                self.add(code(id, attrs, inline::read_code(text), self.spec));
                if one.is_some() {
                    cursor.rest = "";
                }
                return true;
            }
            let mut lines = Vec::new();
            if !cursor.blank() {
                lines.push(cursor.text());
            }
            self.leaf = Leaf::Code { id, attrs, lines };
            cursor.rest = "";
            return true;
        }
        let holds = self.spec.holds(&kind).unwrap_or(Holds::Nothing);
        let void = matches!(name, "image" | "file");
        let ended = tag::close(cursor.words())
            .filter(|(end, _)| holds == Holds::Nothing && !closed && *end == name)
            .map(|(_, len)| len);
        if closed || void || ended.is_some() {
            if let Some(len) = ended {
                cursor.skip_indent();
                cursor.take(len);
            }
            self.add(Raw::Tag {
                id,
                name: kind,
                attrs,
                children: Vec::new(),
            });
            return true;
        }
        self.start(Kind::Tag {
            name: name.to_owned(),
            attrs,
            indent: None,
        });
        if let Some(open) = self.open.last_mut() {
            open.id = id;
        }
        // One that closes on its own line, which may have more after it.
        if let Some((inner, after)) = closed_in(cursor.rest, name) {
            let place = self.open.len();
            let mut inside = *cursor;
            inside.rest = inner;
            self.starts(inside, place, false);
            self.settle(place - 1);
            cursor.take(cursor.rest.len() - after.len());
            cursor.spare = 0;
        }
        true
    }

    // strip_closing takes the closing tags of open blocks from the end of a
    // line that has more.
    fn strip_closing(&self, cursor: &mut Cursor<'_>, closing: &mut Vec<String>) {
        loop {
            let line = cursor.rest.trim_end_matches([' ', '\t']);
            let Some(at) = line.rfind("</").filter(|_| line.ends_with('>')) else {
                return;
            };
            let Some((name, len)) = tag::close(&line[at..]) else {
                return;
            };
            let before = &line[..at];
            let known = closing.iter().filter(|one| one.as_str() == name).count();
            let open = self.open.iter().filter(
                |open| matches!(&open.kind, Kind::Tag { name: one, .. } if one.as_str() == name),
            );
            if at + len != line.len()
                || before.trim().is_empty()
                || before.ends_with('\\')
                || open.count() <= known
            {
                return;
            }
            closing.push(name.to_owned());
            cursor.rest = before;
        }
    }

    fn close_tags(&mut self, closing: Vec<String>) {
        for name in closing.iter().rev() {
            if let Some(place) = self.has_open_tag(name) {
                self.settle(place);
            }
        }
    }

    // text_line gives what is left of a line to a paragraph.
    fn text_line(&mut self, mut cursor: Cursor<'_>, keep: usize, same: bool) {
        if cursor.blank() {
            if same {
                self.close_leaf();
            } else {
                self.settle(keep);
            }
            return;
        }
        let deep = cursor.indent() > 3;
        cursor.skip_indent();
        // A line under a paragraph is a line of it, though it left the quote
        // or the item the paragraph stands in.
        if let Leaf::Paragraph { text, heads, .. } = &mut self.leaf {
            if !text.is_empty() {
                text.push('\n');
            }
            text.push_str(cursor.rest);
            *heads = same && !deep;
            return;
        }
        // One under a table is a row of it, with a pipe or without, but for a
        // pipe alone.
        if let Leaf::Table(table) = &mut self.leaf {
            if same && !is_pipe(cursor.rest) {
                table.lines.push(cursor.rest.to_owned());
                return;
            }
        }
        self.settle(keep);
        self.room();
        self.leaf = Leaf::Paragraph {
            id: self.take_id(),
            text: cursor.rest.to_owned(),
            heads: true,
        };
    }
}

/// What the text of a block is read with, once every line has been.
struct Finish<'f> {
    spec: &'f Spec,
    links: &'f Links,
    /// How many cells may still be filled in.
    spare: Cell<usize>,
}

impl Finish<'_> {
    fn all(&self, children: Vec<Raw>) -> Vec<Block> {
        let mut out = Vec::new();
        for child in children {
            self.one(child, &mut out);
        }
        out
    }

    // one reads the text of a block, and adds what the block comes to.
    fn one(&self, raw: Raw, out: &mut Vec<Block>) {
        let spec = self.spec;
        let all = |children: Vec<Raw>| side_by_side(self.all(children));
        match raw {
            Raw::Done(block) => out.push(block),
            Raw::Text { id, level, text } => finish_text(id, level, &text, self.links, out),
            Raw::Table(table) => {
                out.push(table.finish(&Said::default(), spec, self.links, &self.spare));
            }
            Raw::Quote { id, children } => {
                let mut quote = Block::new("blockquote", Body::Blocks(all(children)));
                quote.id = id;
                out.push(quote);
            }
            Raw::List {
                id,
                sign,
                start,
                items,
            } => {
                let mut id = id;
                let ordered = matches!(sign, '.' | ')');
                let mut before: Option<&str> = None;
                for item in items {
                    let (kind, list) = match item.checked {
                        Some(_) => ("taskItem", "taskList"),
                        None if ordered => ("listItem", "orderedList"),
                        None => ("listItem", "bulletList"),
                    };
                    let mut block = Block::new(kind, Body::Blocks(all(item.children)));
                    block.id = item.id;
                    let checked = item.checked.map(|on| ("checked".into(), Value::Bool(on)));
                    block.attrs.extend(checked);
                    // Items with a box and items with none are two lists.
                    if before == Some(list) {
                        if let Some(Body::Blocks(items)) = out.last_mut().map(|list| &mut list.body)
                        {
                            items.push(block);
                        }
                        continue;
                    }
                    before = Some(list);
                    let mut block = Block::new(list, Body::Blocks(vec![block]));
                    block.id = id.take();
                    if ordered {
                        block.attrs.insert("start".into(), Value::from(start));
                    }
                    out.push(block);
                }
            }
            Raw::Tag {
                id,
                name,
                attrs,
                children,
            } => {
                let kind = block_tag(&name, spec).unwrap_or(&name).to_owned();
                if kind == "table" {
                    return self.table(id, &fitted(&kind, attrs, spec), children, out);
                }
                let children = match kind.as_str() {
                    "columns" => self.all(children),
                    _ => all(children),
                };
                let body = match spec.holds(&kind) {
                    Some(Holds::Items(item)) => Body::Blocks(items(item, children)),
                    Some(Holds::Nothing) if children.is_empty() => Body::Nothing,
                    _ => Body::Blocks(children),
                };
                out.push(Block {
                    id,
                    attrs: fitted(&kind, attrs, spec),
                    kind,
                    body,
                });
            }
        }
    }
}

impl Finish<'_> {
    // table adds the table a tag says more of, and after it whatever else is
    // written there. With no table there is only that.
    fn table(
        &self,
        id: Option<String>,
        attrs: &Map<String, Value>,
        mut children: Vec<Raw>,
        out: &mut Vec<Block>,
    ) {
        let first = children.iter().position(|raw| matches!(raw, Raw::Table(_)));
        let table = match first.map(|at| children.remove(at)) {
            Some(Raw::Table(table)) => Some(table),
            _ => children.is_empty().then(Table::empty),
        };
        if let Some(mut table) = table {
            table.id = id.or(table.id);
            out.push(table.finish(&Said::of(attrs), self.spec, self.links, &self.spare));
        }
        out.extend(self.all(children));
    }
}

// side_by_side puts each run of columns that stand in no `columns` in one.
fn side_by_side(blocks: Vec<Block>) -> Vec<Block> {
    if blocks.iter().all(|block| block.kind != "column") {
        return blocks;
    }
    let mut out: Vec<Block> = Vec::new();
    let mut beside = false;
    for block in blocks {
        let column = block.kind == "column";
        match out.last_mut().map(|last| &mut last.body) {
            Some(Body::Blocks(columns)) if column && beside => columns.push(block),
            _ if column => out.push(Block::new("columns", Body::Blocks(vec![block]))),
            _ => out.push(block),
        }
        beside = column;
    }
    out
}

// items is a list tag's content: the items of the lists written in it, and
// any other block as an item of its own. In `columns` a list is one such
// block: its items are lines, and not beside each other.
fn items(item: &str, children: Vec<Block>) -> Vec<Block> {
    let mut out = Vec::new();
    for child in children {
        match (child.kind.as_str(), child.body) {
            (kind, body) if kind == item => out.push(Block { body, ..child }),
            ("bulletList" | "orderedList" | "taskList", Body::Blocks(items))
                if item != "column" =>
            {
                out.extend(items.into_iter().map(|mut one| {
                    if one.kind != item {
                        one.attrs = Map::new();
                        item.clone_into(&mut one.kind);
                    }
                    one
                }));
            }
            (_, body) => out.push(Block::new(
                item,
                Body::Blocks(vec![Block { body, ..child }]),
            )),
        }
    }
    out
}

// finish_text adds a paragraph or a heading. An image in it is a block of its
// own, and the text around it blocks before and after.
fn finish_text(
    id: Option<String>,
    level: Option<usize>,
    text: &str,
    links: &Links,
    out: &mut Vec<Block>,
) {
    let block = |level: Option<usize>, runs: Vec<Inline>| {
        let mut block = Block::paragraph(runs);
        if let Some(level) = level {
            block.kind = "heading".into();
            block.attrs.insert("level".into(), Value::from(level));
        }
        block
    };
    let mut parts = inline::read(text, links);
    let mut id = id;
    if let [Part::Text(_)] = parts.as_slice() {
        if let Some(Part::Text(runs)) = parts.pop() {
            let mut block = block(level, runs);
            block.id = id;
            out.push(block);
        }
        return;
    }
    let mut level = level;
    for part in parts {
        let mut block = match part {
            Part::Image(image) => image,
            Part::Text(runs) => {
                let runs = trimmed(runs);
                if runs.is_empty() {
                    continue;
                }
                block(level.take(), runs)
            }
        };
        block.id = id.take();
        out.push(block);
    }
}

// trimmed is the text beside an image without the spaces that set it apart.
fn trimmed(mut runs: Vec<Inline>) -> Vec<Inline> {
    let bare = |run: &Inline| match &run.piece {
        model::Piece::Text(text) => text.trim().is_empty(),
        model::Piece::Atom { kind, .. } => kind == "hardBreak",
    };
    runs.drain(..runs.iter().take_while(|run| bare(run)).count());
    while runs.last().is_some_and(bare) {
        runs.pop();
    }
    if let Some(model::Piece::Text(text)) = runs.first_mut().map(|run| &mut run.piece) {
        *text = text.trim_start().to_owned();
    }
    if let Some(model::Piece::Text(text)) = runs.last_mut().map(|run| &mut run.piece) {
        *text = text.trim_end().to_owned();
    }
    runs
}
