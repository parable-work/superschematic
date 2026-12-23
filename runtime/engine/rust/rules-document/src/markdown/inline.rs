//! The text of a paragraph or a heading: emphasis by CommonMark's delimiter
//! algorithm, code, links, and this form's tags. Each mark is a span over the
//! pieces of the text, laid down once they are all known, so what is nested
//! costs no more than what is not.

use std::collections::{BTreeMap, HashMap};

use serde_json::{json, Map, Value};

use crate::model::{self, Block, Body, Inline, MarkKey, Marks, Piece};
use crate::vocab;

use super::tag;

/// The addresses a document's definitions give: `[label]: address "title"`.
pub(super) type Links = HashMap<String, (String, Option<String>)>;

/// The most comments read over one word. Past it a comment's words stay and
/// its mark does not, so a text of nothing but opening tags stays as small as
/// it was.
const COMMENTS: usize = 64;

/// A part of a text: words, or an image, which is a block of its own.
pub(super) enum Part {
    Text(Vec<Inline>),
    Image(Block),
}

enum Node {
    Text(String),
    Atom(Piece),
    Image(Block),
}

struct Span {
    from: usize,
    to: usize,
    key: MarkKey,
    attrs: Map<String, Value>,
}

struct Delim {
    node: usize,
    sign: char,
    count: usize,
    /// How many signs the run had, which the rule of three reads.
    was: usize,
    opens: bool,
    closes: bool,
}

// What was open before a bracket or a tag, which a pair goes back to.
struct Before {
    node: usize,
    delims: usize,
    spans: usize,
}

struct Bracket {
    before: Before,
    image: bool,
    /// Where its text starts, for a link by its own label.
    at: usize,
}

struct Tagged {
    before: Before,
    name: String,
    mark: (MarkKey, Map<String, Value>),
}

struct Reader<'t> {
    text: &'t str,
    at: usize,
    links: &'t Links,
    nodes: Vec<Node>,
    spans: Vec<Span>,
    delims: Vec<Delim>,
    brackets: Vec<Bracket>,
    /// How many of the brackets are before a link that closed: a link holds
    /// no link, so none of them starts one.
    spent: usize,
    tags: Vec<Tagged>,
    /// How many tags of each name are open.
    named: HashMap<String, usize>,
    /// Where each length of backticks stands, found once.
    ticks: Option<HashMap<usize, Vec<usize>>>,
}

/// The parts of a text block's text.
pub(super) fn read(text: &str, links: &Links) -> Vec<Part> {
    let mut reader = Reader {
        text,
        at: 0,
        links,
        nodes: Vec::new(),
        spans: Vec::new(),
        delims: Vec::new(),
        brackets: Vec::new(),
        spent: 0,
        tags: Vec::new(),
        named: HashMap::new(),
        ticks: None,
    };
    reader.run();
    reader.emphasis(0);
    reader.parts()
}

/// Reads the text of a `<code-block>`, where only comments, character
/// references and escapes stand for anything.
pub(super) fn read_code(text: &str) -> Vec<Inline> {
    let mut runs = Vec::new();
    let mut open: Vec<MarkKey> = Vec::new();
    let mut plain = String::new();
    let mut rest = text;
    let marks = |open: &[MarkKey]| -> Marks {
        let named = open.iter().take(COMMENTS);
        named.map(|key| (key.clone(), Map::new())).collect()
    };
    while !rest.is_empty() {
        let opened = tag::open(rest).filter(|tag| tag.name == "comment" && !tag.closed);
        let mark = opened.and_then(|tag| {
            let (key, _) = MarkKey::of("comment", &Value::Object(tag.attrs))?;
            Some((key, tag.len))
        });
        if let Some((key, len)) = mark {
            model::push_text(&mut runs, &std::mem::take(&mut plain), &marks(&open));
            open.push(key);
            rest = &rest[len..];
            continue;
        }
        if let Some((_, len)) = tag::close(rest).filter(|(name, _)| *name == "comment") {
            if !open.is_empty() {
                model::push_text(&mut runs, &std::mem::take(&mut plain), &marks(&open));
                open.pop();
                rest = &rest[len..];
                continue;
            }
        }
        let first = rest.chars().next().map_or(1, char::len_utf8);
        let next = rest[first..].find(['<', '&', '\\']);
        let len = match (rest.as_bytes()[0], tag::entity(rest)) {
            (_, Some((_, len))) => len,
            (b'\\', _) if rest[1..].starts_with(|c: char| c.is_ascii_punctuation()) => 2,
            _ => next.map_or(rest.len(), |at| at + first),
        };
        plain.push_str(&tag::unescaped(&rest[..len], true));
        rest = &rest[len..];
    }
    model::push_text(&mut runs, &plain, &marks(&open));
    runs
}

impl<'t> Reader<'t> {
    fn rest(&self) -> &'t str {
        &self.text[self.at..]
    }

    fn push(&mut self, text: &str) {
        self.nodes.push(Node::Text(text.to_owned()));
    }

    // literal takes the next bytes as the text they are.
    fn literal(&mut self, len: usize) {
        let text = self.text[self.at..self.at + len].to_owned();
        self.nodes.push(Node::Text(text));
        self.at += len;
    }

    fn atom(&mut self, kind: &str) {
        self.nodes
            .extend(model::atom(kind, &Value::Null).map(Node::Atom));
    }

    fn before(&self) -> Before {
        Before {
            node: self.nodes.len(),
            delims: self.delims.len(),
            spans: self.spans.len(),
        }
    }

    fn run(&mut self) {
        const SIGNS: [char; 11] = ['\\', '\n', ' ', '`', '*', '_', '~', '[', ']', '<', '&'];
        while self.at < self.text.len() {
            let rest = self.rest();
            let sign = rest.as_bytes()[0];
            match sign {
                b'\\' => self.escape(),
                b'\n' | b' ' => self.spaces(),
                b'`' => self.code(),
                b'*' | b'_' | b'~' => self.delim(sign as char),
                b'[' => self.bracket(false, 1),
                b'!' if rest.starts_with("![") => self.bracket(true, 2),
                b']' => self.close_bracket(),
                b'<' => self.tag(),
                b'&' => match tag::entity(rest) {
                    Some((c, len)) => {
                        self.at += len;
                        self.push(c.encode_utf8(&mut [0; 4]));
                    }
                    None => self.literal(1),
                },
                _ => {
                    let first = rest.chars().next().map_or(1, char::len_utf8);
                    let mut end = rest.find(SIGNS).unwrap_or(rest.len());
                    // An image's sign ends the words before it.
                    if let Some(image) = rest[..rest.len().min(end + 1)].find("![") {
                        end = image;
                    }
                    self.literal(end.max(first));
                }
            }
        }
    }

    fn escape(&mut self) {
        let next = self.rest()[1..].chars().next();
        match next {
            Some('\n') => {
                self.at += 2;
                self.skip_spaces();
                self.atom("hardBreak");
            }
            Some(c) if c.is_ascii_punctuation() => {
                self.at += 1;
                self.literal(1);
            }
            _ => self.literal(1),
        }
    }

    fn skip_spaces(&mut self) {
        let rest = self.rest();
        self.at += rest.len() - rest.trim_start_matches([' ', '\t']).len();
    }

    // spaces reads a run of spaces: before the end of a line two make a line
    // break, and fewer are the one space the line's end is.
    fn spaces(&mut self) {
        let rest = self.rest();
        let count = rest.len() - rest.trim_start_matches(' ').len();
        match rest[count..].chars().next() {
            Some('\n') => {
                self.at += count + 1;
                self.skip_spaces();
                if count >= 2 {
                    self.atom("hardBreak");
                } else {
                    self.push(" ");
                }
            }
            _ => self.literal(count),
        }
    }

    fn code(&mut self) {
        let text = self.text;
        let ticks = self.ticks.get_or_insert_with(|| {
            let mut found: HashMap<usize, Vec<usize>> = HashMap::new();
            let mut at = 0;
            while let Some(next) = text[at..].find('`') {
                let start = at + next;
                let run = &text[start..];
                let len = run.len() - run.trim_start_matches('`').len();
                found.entry(len).or_default().push(start);
                at = start + len;
            }
            found
        });
        let rest = &text[self.at..];
        let len = rest.len() - rest.trim_start_matches('`').len();
        let start = self.at + len;
        let found = ticks.get(&len).and_then(|same| {
            let next = same.partition_point(|&at| at < start);
            same.get(next).copied()
        });
        let Some(end) = found else {
            return self.literal(len);
        };
        let inner = text[start..end].replace('\n', " ");
        let inner = match inner
            .strip_prefix(' ')
            .and_then(|text| text.strip_suffix(' '))
        {
            Some(bare) if !inner.trim_matches(' ').is_empty() => bare,
            _ => inner.as_str(),
        };
        self.at = end + len;
        let node = self.nodes.len();
        self.push(inner);
        self.spans.push(Span {
            from: node,
            to: node + 1,
            key: MarkKey::Code,
            attrs: Map::new(),
        });
    }

    fn delim(&mut self, sign: char) {
        let rest = self.rest();
        let count = rest.len() - rest.trim_start_matches(sign).len();
        let before = self.text[..self.at].chars().next_back().unwrap_or(' ');
        let after = rest[count..].chars().next().unwrap_or(' ');
        // Unicode's punctuation and symbols, as what is neither a letter, a
        // digit, a space nor a sign that joins to the letter before it.
        let joins = |c: char| matches!(c, '\u{300}'..='\u{36f}' | '\u{200b}'..='\u{200d}' | '\u{fe00}'..='\u{fe0f}');
        let sign_like = |c: char| !c.is_alphanumeric() && !c.is_whitespace() && !joins(c);
        let left = !after.is_whitespace()
            && (!sign_like(after) || before.is_whitespace() || sign_like(before));
        let right = !before.is_whitespace()
            && (!sign_like(before) || after.is_whitespace() || sign_like(after));
        let (opens, closes) = match sign {
            '_' => (
                left && (!right || sign_like(before)),
                right && (!left || sign_like(after)),
            ),
            '~' => (left && count == 2, right && count == 2),
            _ => (left, right),
        };
        if opens || closes {
            self.delims.push(Delim {
                node: self.nodes.len(),
                sign,
                count,
                was: count,
                opens,
                closes,
            });
        }
        self.literal(count);
    }

    // emphasis pairs the delimiters found since a place, and forgets them.
    fn emphasis(&mut self, from: usize) {
        let mut delims: Vec<Delim> = self.delims.drain(from..).collect();
        let mut open: Vec<usize> = Vec::new();
        // How much of `open` holds no opener for a closer of each kind.
        let mut bottom: HashMap<(char, bool, usize), usize> = HashMap::new();
        for at in 0..delims.len() {
            while delims[at].closes && delims[at].count > 0 {
                let closer = &delims[at];
                let kind = (closer.sign, closer.opens, closer.was % 3);
                let least = bottom.get(&kind).copied().unwrap_or(0).min(open.len());
                let found = (least..open.len()).rev().find(|&i| {
                    let opener = &delims[open[i]];
                    let thirds = (opener.closes || closer.opens)
                        && (opener.was + closer.was).is_multiple_of(3)
                        && !(opener.was.is_multiple_of(3) && closer.was.is_multiple_of(3));
                    opener.sign == closer.sign && (closer.sign == '~' || !thirds)
                });
                let Some(place) = found else {
                    bottom.insert(kind, open.len());
                    break;
                };
                let opener = open[place];
                open.truncate(place + 1);
                for least in bottom.values_mut() {
                    *least = (*least).min(place);
                }
                let both = delims[opener].count.min(delims[at].count);
                let used = both.min(2);
                let key = match (delims[at].sign, used) {
                    ('~', _) => MarkKey::Strike,
                    (_, 2) => MarkKey::Bold,
                    _ => MarkKey::Italic,
                };
                self.spans.push(Span {
                    from: delims[opener].node + 1,
                    to: delims[at].node,
                    key,
                    attrs: Map::new(),
                });
                delims[opener].count -= used;
                delims[at].count -= used;
                if delims[opener].count == 0 {
                    open.pop();
                }
            }
            if delims[at].opens && delims[at].count > 0 {
                open.push(at);
            }
        }
        for delim in delims.iter().filter(|delim| delim.count < delim.was) {
            let left = delim.sign.to_string().repeat(delim.count);
            self.nodes[delim.node] = Node::Text(left);
        }
    }

    fn bracket(&mut self, image: bool, len: usize) {
        self.brackets.push(Bracket {
            before: self.before(),
            image,
            at: self.at + len,
        });
        self.literal(len);
    }

    fn close_bracket(&mut self) {
        let Some(bracket) = self.brackets.pop() else {
            return self.literal(1);
        };
        let spent = self.brackets.len() < self.spent;
        self.spent = self.spent.min(self.brackets.len());
        if spent && !bracket.image {
            return self.literal(1);
        }
        let label = &self.text[bracket.at..self.at];
        let Some((href, title, len)) = self.target(label) else {
            return self.literal(1);
        };
        self.at += 1 + len;
        let node = bracket.before.node;
        while self.tags.last().is_some_and(|tag| tag.before.node > node) {
            self.pop_tag();
        }
        self.emphasis(bracket.before.delims);
        let attrs = |name: &str| {
            let mut attrs = Map::new();
            attrs.insert(name.to_owned(), Value::from(href.as_str()));
            attrs.extend(
                title
                    .iter()
                    .map(|title| ("title".to_owned(), Value::from(title.as_str()))),
            );
            attrs
        };
        if bracket.image {
            self.spans.truncate(bracket.before.spans);
            let alt: String = self.nodes[node + 1..]
                .iter()
                .filter_map(|node| match node {
                    Node::Text(text) => Some(text.as_str()),
                    Node::Atom(Piece::Atom { kind, .. }) if kind == "hardBreak" => Some("\n"),
                    _ => None,
                })
                .collect();
            self.nodes.truncate(node);
            if !vocab::allowed_url(&href, false) {
                return self.nodes.push(Node::Text(alt));
            }
            let mut image = Block::new("image", Body::Nothing);
            image.attrs = attrs("src");
            if !alt.is_empty() {
                image.attrs.insert("alt".into(), Value::from(alt));
            }
            return self.nodes.push(Node::Image(image));
        }
        self.nodes[node] = Node::Text(String::new());
        // An address a document may not hold leaves the words alone.
        if let Some((key, attrs)) = MarkKey::of("link", &Value::Object(attrs("href"))) {
            self.spans.push(Span {
                from: node,
                to: self.nodes.len(),
                key,
                attrs,
            });
        }
        self.spent = self.brackets.len();
    }

    fn pop_tag(&mut self) -> Option<Tagged> {
        let tag = self.tags.pop()?;
        if let Some(count) = self.named.get_mut(&tag.name) {
            *count -= 1;
        }
        Some(tag)
    }

    // target is where the bracket that closes here points, and how many
    // bytes after the bracket say so.
    fn target(&self, label: &str) -> Option<(String, Option<String>, usize)> {
        let rest = &self.text[self.at + 1..];
        if let Some(found) = rest.strip_prefix('(').and_then(direct) {
            return Some((found.0, found.1, found.2 + 1));
        }
        let (name, len) = match rest.strip_prefix('[').and_then(label_of) {
            Some(("", len)) => (label, len + 1),
            Some((name, len)) => (name, len + 1),
            None => (label, 0),
        };
        if name.len() > 999 {
            return None;
        }
        let (href, title) = self.links.get(&folded(name))?;
        Some((href.clone(), title.clone(), len))
    }

    fn tag(&mut self) {
        let rest = self.rest();
        if let Some((name, len)) = tag::close(rest) {
            if self.named.get(name).is_none_or(|count| *count == 0) {
                return self.literal(1);
            }
            let open = loop {
                match self.pop_tag() {
                    Some(tag) if tag.name == name => break tag,
                    Some(_) => {}
                    None => return self.literal(1),
                }
            };
            let node = open.before.node;
            while self
                .brackets
                .last()
                .is_some_and(|bracket| bracket.before.node > node)
            {
                self.brackets.pop();
            }
            self.spent = self.spent.min(self.brackets.len());
            self.at += len;
            self.emphasis(open.before.delims);
            self.nodes[node] = Node::Text(String::new());
            self.spans.push(Span {
                from: node,
                to: self.nodes.len(),
                key: open.mark.0,
                attrs: open.mark.1,
            });
            return;
        }
        let Some(tag) = tag::open(rest) else {
            return match autolink(rest) {
                Some((href, text, len)) => {
                    let node = self.nodes.len();
                    let mark = MarkKey::of("link", &json!({ "href": href }));
                    let text = text.to_owned();
                    self.at += len;
                    self.push(&text);
                    self.spans.extend(mark.map(|(key, attrs)| Span {
                        from: node,
                        to: node + 1,
                        key,
                        attrs,
                    }));
                }
                None => self.literal(1),
            };
        };
        let (name, len, closed) = (tag.name.to_owned(), tag.len, tag.closed);
        let attrs = Value::Object(tag.attrs);
        if name == "br" {
            self.at += len;
            return self.atom("hardBreak");
        }
        if name == "mention" {
            if let Some(mention) = model::atom("mention", &attrs) {
                self.nodes.push(Node::Atom(mention));
                self.at += len;
                let rest = self.rest();
                if let (false, Some(("mention", len))) = (closed, tag::close(rest)) {
                    self.at += len;
                }
                return;
            }
        }
        let kind = match name.as_str() {
            "u" => "underline",
            "b" => "bold",
            "i" => "italic",
            "s" => "strike",
            "code" => "code",
            "comment" => "comment",
            "row-link" => "rowLink",
            _ => return self.literal(1),
        };
        let mark = MarkKey::of(kind, &attrs).filter(|_| !closed);
        let Some(mark) = mark else {
            return self.literal(1);
        };
        *self.named.entry(name.clone()).or_default() += 1;
        self.tags.push(Tagged {
            before: self.before(),
            name,
            mark,
        });
        self.literal(len);
    }

    // parts lays the spans over the pieces.
    fn parts(self) -> Vec<Part> {
        let mut opens: Vec<Vec<usize>> = vec![Vec::new(); self.nodes.len() + 1];
        let mut closes: Vec<Vec<usize>> = vec![Vec::new(); self.nodes.len() + 1];
        for (i, span) in self.spans.iter().enumerate() {
            if span.from < span.to {
                opens[span.from].push(i);
                closes[span.to].push(i);
            }
        }
        // The spans of each mark that are open, the innermost last.
        let mut open: BTreeMap<&MarkKey, Vec<usize>> = BTreeMap::new();
        let mut comments = 0;
        let mut marks = Marks::new();
        let mut parts = Vec::new();
        let mut runs = Vec::new();
        for (at, node) in self.nodes.into_iter().enumerate() {
            let changed = !closes[at].is_empty() || !opens[at].is_empty();
            for span in &closes[at] {
                let key = &self.spans[*span].key;
                let Some(spans) = open.get_mut(key) else {
                    continue;
                };
                if let Some(place) = spans.iter().rposition(|one| one == span) {
                    spans.remove(place);
                }
                if spans.is_empty() {
                    open.remove(key);
                    comments -= usize::from(matches!(key, MarkKey::Comment(_)));
                }
            }
            // A span found later is around those found before it.
            for span in opens[at].iter().rev() {
                let key = &self.spans[*span].key;
                if matches!(key, MarkKey::Comment(_)) && !open.contains_key(key) {
                    if comments == COMMENTS {
                        continue;
                    }
                    comments += 1;
                }
                open.entry(key).or_default().push(*span);
            }
            if changed {
                marks = open
                    .iter()
                    .filter_map(|(key, spans)| {
                        let span = &self.spans[*spans.last()?];
                        Some(((*key).clone(), span.attrs.clone()))
                    })
                    .collect();
            }
            match node {
                Node::Text(text) => model::push_text(&mut runs, &text, &marks),
                Node::Atom(piece) => runs.push(Inline {
                    piece,
                    marks: marks.clone(),
                }),
                Node::Image(image) => {
                    parts.push(Part::Text(std::mem::take(&mut runs)));
                    parts.push(Part::Image(image));
                }
            }
        }
        parts.push(Part::Text(runs));
        parts
    }
}

/// The words of a label as two labels are compared: in one case, and one
/// space between them.
pub(super) fn folded(label: &str) -> String {
    let words: Vec<String> = label.split_whitespace().map(str::to_lowercase).collect();
    words.join(" ")
}

// label_of reads a label up to its closing bracket.
fn label_of(text: &str) -> Option<(&str, usize)> {
    let mut escaped = false;
    for (at, c) in text.char_indices().take(1000) {
        match c {
            _ if escaped => escaped = false,
            '\\' => escaped = true,
            '[' => return None,
            ']' => return Some((&text[..at], at + 1)),
            _ => {}
        }
    }
    None
}

fn trimmed(text: &str) -> &str {
    text.trim_start_matches([' ', '\t', '\n'])
}

// direct reads `address "title")`.
fn direct(text: &str) -> Option<(String, Option<String>, usize)> {
    let rest = trimmed(text);
    if let Some(after) = rest.strip_prefix(')') {
        return Some((String::new(), None, text.len() - after.len()));
    }
    let (href, after) = destination(rest)?;
    let rest = trimmed(after);
    if let Some(end) = rest.strip_prefix(')') {
        return Some((href, None, text.len() - end.len()));
    }
    if rest.len() == after.len() {
        return None;
    }
    let (title, after) = title(rest)?;
    let end = trimmed(after).strip_prefix(')')?;
    Some((href, Some(title), text.len() - end.len()))
}

fn destination(text: &str) -> Option<(String, &str)> {
    let mut escaped = false;
    if let Some(inner) = text.strip_prefix('<') {
        for (at, c) in inner.char_indices() {
            match c {
                '\n' | '<' if !escaped || c == '\n' => return None,
                '>' if !escaped => {
                    return Some((tag::unescaped(&inner[..at], true), &inner[at + 1..]));
                }
                _ => escaped = c == '\\' && !escaped,
            }
        }
        return None;
    }
    let mut deep = 0_usize;
    let mut end = text.len();
    for (at, c) in text.char_indices() {
        match c {
            c if c == ' ' || c.is_ascii_control() => {
                end = at;
                break;
            }
            '(' if !escaped => deep += 1,
            ')' if !escaped && deep == 0 => {
                end = at;
                break;
            }
            ')' if !escaped => deep -= 1,
            _ => {}
        }
        if deep > 32 {
            return None;
        }
        escaped = c == '\\' && !escaped;
    }
    (deep == 0 && end > 0).then(|| (tag::unescaped(&text[..end], true), &text[end..]))
}

fn title(text: &str) -> Option<(String, &str)> {
    let end = match text.chars().next()? {
        '"' => '"',
        '\'' => '\'',
        '(' => ')',
        _ => return None,
    };
    let inner = &text[1..];
    let mut escaped = false;
    for (at, c) in inner.char_indices() {
        if c == end && !escaped {
            return Some((tag::unescaped(&inner[..at], true), &inner[at + 1..]));
        }
        if c == '(' && end == ')' && !escaped {
            return None;
        }
        escaped = c == '\\' && !escaped;
    }
    None
}

/// The definitions a paragraph starts with, taken into `links`, the first of
/// a label the one that counts; and what is left of it.
pub(super) fn definitions<'t>(text: &'t str, links: &mut Links) -> &'t str {
    let mut rest = text;
    while let Some((label, href, title, after)) = definition(rest) {
        links.entry(label).or_insert((href, title));
        rest = after;
    }
    rest
}

fn definition(text: &str) -> Option<(String, String, Option<String>, &str)> {
    let (label, len) = label_of(text.strip_prefix('[')?)?;
    let label = Some(folded(label)).filter(|label| !label.is_empty())?;
    let rest = trimmed(text[1 + len..].strip_prefix(':')?);
    let (href, after) = destination(rest)?;
    let line_end = |text: &'_ str| -> Option<usize> {
        let bare = text.trim_start_matches([' ', '\t']);
        match bare.strip_prefix('\n') {
            Some(after) => Some(text.len() - after.len()),
            None => bare.is_empty().then_some(text.len()),
        }
    };
    let spaced = trimmed(after);
    if spaced.len() < after.len() {
        if let Some((title, end)) = title(spaced) {
            if let Some(len) = line_end(end) {
                return Some((label, href, Some(title), &end[len..]));
            }
        }
    }
    let len = line_end(after)?;
    Some((label, href, None, &after[len..]))
}

// autolink reads `<https://…>` and `<name@host>`.
fn autolink(text: &str) -> Option<(String, &str, usize)> {
    let inner = text.strip_prefix('<')?;
    let end = inner.find(|c: char| c == '>' || c == '<' || c == ' ' || c.is_ascii_control())?;
    let inner = inner[..end].trim_end_matches('>');
    if !text[1 + end..].starts_with('>') {
        return None;
    }
    let (scheme, _) = inner.split_once(':').unwrap_or_default();
    let schemed = (2..=32).contains(&scheme.len())
        && scheme.starts_with(|c: char| c.is_ascii_alphabetic())
        && scheme
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, '+' | '.' | '-'));
    if schemed {
        return Some((inner.to_owned(), inner, end + 2));
    }
    let (name, host) = inner.split_once('@')?;
    let part = |text: &str, signs: &str| {
        !text.is_empty()
            && text
                .chars()
                .all(|c| c.is_ascii_alphanumeric() || signs.contains(c))
    };
    let mail = part(name, ".!#$%&'*+/=?^_`{|}~-") && part(host, ".-");
    mail.then(|| (format!("mailto:{inner}"), inner, end + 2))
}
