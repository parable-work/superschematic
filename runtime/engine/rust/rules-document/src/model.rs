//! A document as the rest of the crate reads it: typed, and in one form.
//! Two values that say the same thing come to one [`Doc`]: runs of text with
//! the same marks are one run, a mark has one place among a run's marks, a
//! null attribute is none, and a whole number is written as one.

use std::collections::hash_map::DefaultHasher;
use std::collections::BTreeMap;
use std::hash::{Hash, Hasher};

use serde_json::{json, Map, Value};

use crate::vocab::{self, whole, Holds, Spec, ATOM, VERSION};

/// A document: its blocks.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Doc {
    pub blocks: Vec<Block>,
}

/// A block, its attributes without its id.
#[derive(Clone, Debug, PartialEq)]
pub struct Block {
    pub id: Option<String>,
    pub kind: String,
    pub attrs: Map<String, Value>,
    pub body: Body,
}

/// What a block holds.
#[derive(Clone, Debug, PartialEq)]
pub enum Body {
    Nothing,
    Text(Vec<Inline>),
    Blocks(Vec<Block>),
}

/// A run of text, or an atom, under its marks.
#[derive(Clone, Debug, PartialEq)]
pub struct Inline {
    pub piece: Piece,
    pub marks: Marks,
}

#[derive(Clone, Debug, PartialEq)]
pub enum Piece {
    Text(String),
    Atom {
        kind: String,
        attrs: Map<String, Value>,
    },
}

/// A mark's place among a run's marks, which its order here is. A run takes
/// each once, and a `comment` once for each thread.
#[derive(Clone, Debug, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub enum MarkKey {
    Bold,
    Italic,
    Underline,
    Strike,
    Code,
    Link,
    RowLink,
    Comment(String),
}

/// The marks of a run, each with its attributes. A comment's thread is its
/// key's.
pub type Marks = BTreeMap<MarkKey, Map<String, Value>>;

impl MarkKey {
    /// The key a draft's text keeps the mark under. A comment has one for
    /// each thread, so two comments may cover the same words.
    pub fn loro(&self) -> String {
        match self {
            MarkKey::Comment(thread) => format!("comment:{thread}"),
            other => other.name().to_owned(),
        }
    }

    /// The mark's type.
    pub fn name(&self) -> &'static str {
        match self {
            MarkKey::Bold => "bold",
            MarkKey::Italic => "italic",
            MarkKey::Underline => "underline",
            MarkKey::Strike => "strike",
            MarkKey::Code => "code",
            MarkKey::Link => "link",
            MarkKey::RowLink => "rowLink",
            MarkKey::Comment(_) => "comment",
        }
    }

    /// The mark a draft's key and value state; `None` for one this
    /// vocabulary has none of, or whose attributes break its rule.
    pub fn of_loro(key: &str, attrs: &Value) -> Option<(MarkKey, Map<String, Value>)> {
        if let Some(thread) = key.strip_prefix("comment:") {
            return MarkKey::of("comment", &json!({ "thread": thread }));
        }
        if key == "comment" {
            return None;
        }
        MarkKey::of(key, attrs)
    }

    /// The mark of a type and its attributes, if they are ones it takes. An
    /// attribute the mark does not take is left out.
    pub fn of(kind: &str, attrs: &Value) -> Option<(MarkKey, Map<String, Value>)> {
        let mut kept = kept_attrs(vocab::mark_attrs(kind)?, attrs)?;
        let key = match kind {
            "bold" => MarkKey::Bold,
            "italic" => MarkKey::Italic,
            "underline" => MarkKey::Underline,
            "strike" => MarkKey::Strike,
            "code" => MarkKey::Code,
            "link" => MarkKey::Link,
            "rowLink" => MarkKey::RowLink,
            _ => {
                let Some(Value::String(thread)) = kept.remove("thread") else {
                    return None;
                };
                MarkKey::Comment(thread)
            }
        };
        Some((key, kept))
    }
}

/// The attributes of an atom or a mark that keep their rules; `None` when a
/// required one is missing or breaks its rule.
fn kept_attrs(rules: &[vocab::Attr], attrs: &Value) -> Option<Map<String, Value>> {
    let mut kept = Map::new();
    for rule in rules {
        match attrs.get(rule.name).filter(|value| !value.is_null()) {
            Some(value) if rule.rule.accepts(value) => {
                kept.insert(rule.name.to_owned(), canonical(value));
            }
            _ if rule.required => return None,
            _ => {}
        }
    }
    Some(kept)
}

/// An atom of a type and its attributes, if they are ones it takes.
pub fn atom(kind: &str, attrs: &Value) -> Option<Piece> {
    Some(Piece::Atom {
        kind: kind.to_owned(),
        attrs: kept_attrs(vocab::atom_attrs(kind)?, attrs)?,
    })
}

/// A line break under no mark.
pub fn line_break() -> Inline {
    Inline {
        piece: Piece::Atom {
            kind: "hardBreak".into(),
            attrs: Map::new(),
        },
        marks: Marks::new(),
    }
}

/// A value with its numbers in one form and its members in one order: a
/// whole number has no fraction, however it was written.
pub fn canonical(value: &Value) -> Value {
    match value {
        Value::Number(number) => match whole(value) {
            Some(n) => Value::from(n),
            None => number
                .as_f64()
                .and_then(serde_json::Number::from_f64)
                .map_or_else(|| value.clone(), Value::Number),
        },
        Value::Array(items) => Value::Array(items.iter().map(canonical).collect()),
        Value::Object(members) => {
            let sorted: BTreeMap<&String, &Value> = members.iter().collect();
            Value::Object(
                sorted
                    .into_iter()
                    .map(|(name, value)| (name.clone(), canonical(value)))
                    .collect(),
            )
        }
        other => other.clone(),
    }
}

/// Adds a run to a block's text, joined to the one before it when both are
/// text under the same marks. What no text shows is left out.
pub fn push_text(runs: &mut Vec<Inline>, text: &str, marks: &Marks) {
    let mut kept = String::new();
    let text = if text.contains([ATOM, '\0']) {
        kept.extend(text.chars().filter(|c| vocab::shows(*c)));
        kept.as_str()
    } else {
        text
    };
    if text.is_empty() {
        return;
    }
    if let Some(Inline {
        piece: Piece::Text(before),
        marks: same,
    }) = runs.last_mut()
    {
        if same == marks {
            before.push_str(text);
            return;
        }
    }
    runs.push(Inline {
        piece: Piece::Text(text.to_owned()),
        marks: marks.clone(),
    });
}

impl Block {
    /// A block with no id.
    pub fn new(kind: &str, body: Body) -> Self {
        Block {
            id: None,
            kind: kind.to_owned(),
            attrs: Map::new(),
            body,
        }
    }

    /// A paragraph of some text.
    pub fn paragraph(runs: Vec<Inline>) -> Self {
        Block::new("paragraph", Body::Text(runs))
    }

    /// The blocks it holds.
    pub fn children(&self) -> &[Block] {
        match &self.body {
            Body::Blocks(children) => children,
            _ => &[],
        }
    }

    /// Its text's runs.
    pub fn runs(&self) -> &[Inline] {
        match &self.body {
            Body::Text(runs) => runs,
            _ => &[],
        }
    }

    /// Whether the attributes of two blocks of one type say the same, an
    /// absent one its default.
    pub fn same_attrs(&self, other: &Block, spec: &Spec) -> bool {
        self.kind == other.kind
            && self
                .attrs
                .keys()
                .chain(other.attrs.keys())
                .all(|name| self.attr(name, spec) == other.attr(name, spec))
    }

    /// An attribute's value, its default when absent.
    pub fn attr(&self, name: &str, spec: &Spec) -> Option<Value> {
        self.attrs
            .get(name)
            .cloned()
            .or_else(|| spec.default(&self.kind, name))
    }

    /// Whether two blocks say the same, ids aside.
    pub fn same(&self, other: &Block, spec: &Spec) -> bool {
        self.same_attrs(other, spec)
            && match (&self.body, &other.body) {
                (Body::Blocks(a), Body::Blocks(b)) => same_blocks(a, b, spec),
                (a, b) => a == b,
            }
    }

    /// A number equal for two blocks that say the same, ids aside.
    pub fn digest(&self, spec: &Spec) -> u64 {
        let mut hasher = DefaultHasher::new();
        self.feed(spec, &mut hasher);
        hasher.finish()
    }

    fn feed(&self, spec: &Spec, hasher: &mut DefaultHasher) {
        self.kind.hash(hasher);
        let attrs: BTreeMap<&String, String> = self
            .attrs
            .iter()
            .filter(|(name, value)| spec.default(&self.kind, name).as_ref() != Some(value))
            .map(|(name, value)| (name, canonical(value).to_string()))
            .collect();
        attrs.hash(hasher);
        match &self.body {
            Body::Nothing => 0_u8.hash(hasher),
            Body::Text(runs) => {
                1_u8.hash(hasher);
                runs.len().hash(hasher);
                for run in runs {
                    match &run.piece {
                        Piece::Text(text) => text.hash(hasher),
                        Piece::Atom { kind, attrs } => {
                            kind.hash(hasher);
                            Value::Object(attrs.clone()).to_string().hash(hasher);
                        }
                    }
                    for (key, attrs) in &run.marks {
                        key.hash(hasher);
                        Value::Object(attrs.clone()).to_string().hash(hasher);
                    }
                }
            }
            Body::Blocks(children) => {
                2_u8.hash(hasher);
                children.len().hash(hasher);
                for child in children {
                    child.feed(spec, hasher);
                }
            }
        }
    }

    /// Runs over the block and every block inside it, in document order.
    pub fn walk<'b>(&'b self, visit: &mut impl FnMut(&'b Block)) {
        visit(self);
        for child in self.children() {
            child.walk(visit);
        }
    }

    fn to_json(&self) -> Value {
        let mut out = Map::new();
        out.insert("type".into(), Value::from(self.kind.as_str()));
        let mut attrs = Map::new();
        if let Some(id) = &self.id {
            attrs.insert("id".into(), Value::from(id.as_str()));
        }
        attrs.extend(self.attrs.clone());
        if !attrs.is_empty() {
            out.insert("attrs".into(), Value::Object(attrs));
        }
        let content: Vec<Value> = match &self.body {
            Body::Nothing => Vec::new(),
            Body::Text(runs) => runs.iter().map(Inline::to_json).collect(),
            Body::Blocks(children) => children.iter().map(Block::to_json).collect(),
        };
        if !content.is_empty() {
            out.insert("content".into(), Value::Array(content));
        }
        Value::Object(out)
    }

    /// The block a checked value states. One of a type the field has none of
    /// is a paragraph of its text, as a draft's reader shows it.
    fn of_json(value: &Value, spec: &Spec) -> Self {
        let kind = value.get("type").and_then(Value::as_str).unwrap_or("");
        let content = || value.get("content").and_then(Value::as_array).into_iter();
        let (kind, holds) = match spec.holds(kind) {
            Some(holds) => (kind, holds),
            None => ("paragraph", Holds::Inline),
        };
        let mut id = None;
        let mut attrs = Map::new();
        for (name, given) in value
            .get("attrs")
            .and_then(Value::as_object)
            .into_iter()
            .flatten()
            .filter(|(_, given)| !given.is_null())
        {
            if name == "id" {
                id = given.as_str().map(str::to_owned);
            } else if spec.attr(kind, name).is_some() {
                attrs.insert(name.clone(), canonical(given));
            }
        }
        let body = match holds {
            Holds::Inline | Holds::Code => Body::Text(runs_of_json(content().flatten())),
            Holds::Blocks | Holds::Items(_) | Holds::Table | Holds::Cells => Body::Blocks(
                content()
                    .flatten()
                    .map(|child| Block::of_json(child, spec))
                    .collect(),
            ),
            Holds::Nothing => Body::Nothing,
        };
        Block {
            id,
            kind: kind.to_owned(),
            attrs,
            body,
        }
    }
}

/// Whether two lists of blocks say the same, ids aside.
pub fn same_blocks(a: &[Block], b: &[Block], spec: &Spec) -> bool {
    a.len() == b.len() && a.iter().zip(b).all(|(a, b)| a.same(b, spec))
}

/// The runs a text block's content states.
pub fn runs_of_json<'v>(content: impl Iterator<Item = &'v Value>) -> Vec<Inline> {
    let mut runs = Vec::new();
    let empty = Value::Null;
    for node in content {
        let kind = node.get("type").and_then(Value::as_str).unwrap_or("");
        let marks: Marks = node
            .get("marks")
            .and_then(Value::as_array)
            .into_iter()
            .flatten()
            .filter_map(|mark| {
                MarkKey::of(
                    mark.get("type").and_then(Value::as_str)?,
                    mark.get("attrs").unwrap_or(&empty),
                )
            })
            .collect();
        if kind == "text" {
            let text = node.get("text").and_then(Value::as_str).unwrap_or("");
            push_text(&mut runs, text, &marks);
        } else if let Some(piece) = atom(kind, node.get("attrs").unwrap_or(&empty)) {
            runs.push(Inline { piece, marks });
        }
    }
    runs
}

impl Inline {
    fn to_json(&self) -> Value {
        let mut out = Map::new();
        match &self.piece {
            Piece::Text(text) => {
                out.insert("type".into(), Value::from("text"));
                out.insert("text".into(), Value::from(text.as_str()));
            }
            Piece::Atom { kind, attrs } => {
                out.insert("type".into(), Value::from(kind.as_str()));
                if !attrs.is_empty() {
                    out.insert("attrs".into(), Value::Object(attrs.clone()));
                }
            }
        }
        if !self.marks.is_empty() {
            let marks = self.marks.iter().map(|(key, attrs)| {
                let mut attrs = attrs.clone();
                if let MarkKey::Comment(thread) = key {
                    attrs.insert("thread".into(), Value::from(thread.as_str()));
                }
                if attrs.is_empty() {
                    json!({ "type": key.name() })
                } else {
                    json!({ "type": key.name(), "attrs": attrs })
                }
            });
            out.insert("marks".into(), Value::Array(marks.collect()));
        }
        Value::Object(out)
    }
}

impl Doc {
    /// The document a checked value states. A value the checker refuses still
    /// reads as one: what breaks a rule is left out.
    pub fn of_json(value: &Value, spec: &Spec) -> Self {
        Doc {
            blocks: Doc::blocks_of_json(value.get("content").unwrap_or(&Value::Null), spec),
        }
    }

    /// The blocks a checked list of nodes states.
    pub fn blocks_of_json(content: &Value, spec: &Spec) -> Vec<Block> {
        content
            .as_array()
            .into_iter()
            .flatten()
            .map(|block| Block::of_json(block, spec))
            .collect()
    }

    /// The document as the row holds it, its version with it.
    pub fn to_json(&self) -> Value {
        let mut out = Map::new();
        out.insert("type".into(), Value::from("doc"));
        out.insert("attrs".into(), json!({ "version": VERSION }));
        if !self.blocks.is_empty() {
            let content = self.blocks.iter().map(Block::to_json).collect();
            out.insert("content".into(), Value::Array(content));
        }
        Value::Object(out)
    }

    /// Whether two documents say the same, ids aside.
    pub fn same(&self, other: &Doc, spec: &Spec) -> bool {
        same_blocks(&self.blocks, &other.blocks, spec)
    }

    /// Runs over every block, in document order.
    pub fn walk<'d>(&'d self, visit: &mut impl FnMut(&'d Block)) {
        for block in &self.blocks {
            block.walk(visit);
        }
    }
}
