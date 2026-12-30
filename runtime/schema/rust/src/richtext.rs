//! The value of a RichText field (#1348): the document as the row holds it,
//! its nodes, the check every write is held to, and the plain text and the
//! references read out of it. The Go (`ir/richtext`), TypeScript and Python
//! runtimes have the same, and `runtime/schema/testdata/richtext` holds the
//! cases all four run.

use std::collections::{BTreeMap, BTreeSet, HashSet};
use std::fmt;
use std::sync::OnceLock;

use regex::Regex;
use serde::de::DeserializeOwned;
use serde::{Deserialize, Deserializer, Serialize, Serializer};
use serde_json::{Map, Value};

use crate::pattern::translate_pattern;
use crate::text::code_points;

/// The deepest a block may be.
pub const RICH_TEXT_MAX_DEPTH: usize = 32;
/// The most nodes a document may have.
pub const RICH_TEXT_MAX_NODES: usize = 20000;
/// The most columns a table may have.
pub const RICH_TEXT_MAX_COLUMNS: usize = 64;

/// What every language reads exactly as a number.
const MAX_SAFE_INTEGER: f64 = 9007199254740991.0;

/// A document. An optional field that has none is `None`; `null` in a
/// required one is kept and fails its check.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct RichText(pub Value);

/// A node of a document: the document itself, a block or a piece of text.
/// The attributes of one of the project's own blocks are its class's fields,
/// which [`RichTextNode::decode_attrs`] reads into the class's generated
/// type.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct RichTextNode {
    pub kind: String,
    pub attrs: Option<Map<String, Value>>,
    pub content: Option<Vec<RichTextNode>>,
    pub marks: Option<Vec<RichTextMark>>,
    pub text: Option<String>,
}

/// A mark on a text.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct RichTextMark {
    pub kind: String,
    pub attrs: Option<Map<String, Value>>,
}

/// A row a document points at.
#[derive(Clone, Debug, PartialEq, Eq, PartialOrd, Ord)]
pub struct RichTextRef {
    pub table: String,
    pub key: String,
}

/// One thing wrong with a document: a JSON Pointer into it, and a code.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct RichTextProblem {
    pub path: String,
    pub code: String,
}

impl fmt::Display for RichTextProblem {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        if self.path.is_empty() {
            f.write_str(&self.code)
        } else {
            write!(f, "{}: {}", self.path, self.code)
        }
    }
}

// The serde impls are written out: this crate, which every generated types
// crate builds, takes serde without its derive macros.
impl Serialize for RichText {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        self.0.serialize(serializer)
    }
}

impl<'de> Deserialize<'de> for RichText {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        Value::deserialize(deserializer).map(Self)
    }
}

impl RichTextMark {
    fn read(value: &Value) -> Result<Self, String> {
        let kind = kind_of(object(value)?).ok_or("a mark has no type")?;
        Ok(Self {
            kind: kind.to_string(),
            attrs: optional_object(&value["attrs"])?,
        })
    }

    fn write(&self) -> Value {
        let mut mark = Map::new();
        mark.insert("type".into(), self.kind.clone().into());
        if let Some(attrs) = &self.attrs {
            mark.insert("attrs".into(), attrs.clone().into());
        }
        mark.into()
    }
}

fn object(value: &Value) -> Result<&Map<String, Value>, String> {
    value
        .as_object()
        .ok_or_else(|| "expected an object".to_string())
}

fn optional_object(value: &Value) -> Result<Option<Map<String, Value>>, String> {
    match value {
        Value::Null => Ok(None),
        value => object(value).cloned().map(Some),
    }
}

fn optional_list<T>(
    value: &Value,
    read: impl Fn(&Value) -> Result<T, String>,
) -> Result<Option<Vec<T>>, String> {
    match value {
        Value::Null => Ok(None),
        Value::Array(items) => items.iter().map(read).collect::<Result<_, _>>().map(Some),
        _ => Err("expected a list".to_string()),
    }
}

impl RichTextNode {
    fn read(value: &Value) -> Result<Self, String> {
        let kind = kind_of(object(value)?).ok_or("a node has no type")?;
        Ok(Self {
            kind: kind.to_string(),
            attrs: optional_object(&value["attrs"])?,
            content: optional_list(&value["content"], Self::read)?,
            marks: optional_list(&value["marks"], RichTextMark::read)?,
            text: value["text"].as_str().map(str::to_string),
        })
    }

    fn write(&self) -> Value {
        let mut node = Map::new();
        node.insert("type".into(), self.kind.clone().into());
        if let Some(attrs) = &self.attrs {
            node.insert("attrs".into(), attrs.clone().into());
        }
        if let Some(content) = &self.content {
            node.insert("content".into(), content.iter().map(Self::write).collect());
        }
        if let Some(marks) = &self.marks {
            let marks = marks.iter().map(RichTextMark::write);
            node.insert("marks".into(), marks.collect());
        }
        if let Some(text) = &self.text {
            node.insert("text".into(), text.clone().into());
        }
        node.into()
    }

    /// A block with this content.
    pub fn block(kind: impl Into<String>, content: Vec<RichTextNode>) -> Self {
        Self {
            kind: kind.into(),
            content: Some(content),
            ..Self::default()
        }
    }

    /// A piece of text, which may not be empty.
    pub fn text(text: impl Into<String>) -> Self {
        Self {
            kind: "text".into(),
            text: Some(text.into()),
            ..Self::default()
        }
    }

    /// The node with these attributes: for one of the project's own blocks,
    /// a value of its class's generated type.
    pub fn with_attrs(mut self, attrs: &impl Serialize) -> Result<Self, serde_json::Error> {
        self.attrs = match serde_json::to_value(attrs)? {
            Value::Object(attrs) => Some(attrs),
            _ => None,
        };
        Ok(self)
    }

    /// The node's attributes as a value of the generated type of the
    /// block's class.
    pub fn decode_attrs<T: DeserializeOwned>(&self) -> Result<T, serde_json::Error> {
        serde_json::from_value(Value::Object(self.attrs.clone().unwrap_or_default()))
    }
}

impl RichText {
    /// The document with these blocks.
    pub fn new(blocks: Vec<RichTextNode>) -> Self {
        let mut root = RichTextNode::block("doc", blocks);
        root.attrs = Some(Map::from_iter([("version".to_string(), Value::from(1))]));
        Self(root.write())
    }

    /// The document's root node. An error is a value that is no tree of
    /// nodes, which no checked document is.
    pub fn decode(&self) -> Result<RichTextNode, String> {
        RichTextNode::read(&self.0)
    }

    /// Every problem of the document; see [`check_rich_text`].
    pub fn check(&self, spec: Option<&RichTextSpec>) -> Vec<RichTextProblem> {
        check_rich_text(&self.0, spec)
    }

    /// The document's text: the text of each text block and of each cell of
    /// a table, an image's alt and a file's name, a line each, empty ones
    /// left out.
    pub fn plain_text(&self) -> String {
        let mut lines = Vec::new();
        walk(&self.0, &mut |node| {
            let line = match kind_of(node) {
                Some("paragraph" | "heading" | "codeBlock" | "tableCell") => inline_text(node),
                Some("image") => attr(node, "alt").unwrap_or_default().to_string(),
                Some("file") => attr(node, "name").unwrap_or_default().to_string(),
                _ => String::new(),
            };
            if !line.is_empty() {
                lines.push(line);
            }
        });
        lines.join("\n")
    }

    /// The rows the document points at, each once, by table then key: its
    /// links to rows, its mentions, and the references of the field's own
    /// blocks.
    pub fn refs(&self, spec: Option<&RichTextSpec>) -> Vec<RichTextRef> {
        let mut refs = BTreeSet::new();
        let mut add = |table: Option<&str>, key: Option<&str>| {
            if let (Some(table), Some(key)) = (table, key) {
                if !table.is_empty() && !key.is_empty() {
                    refs.insert(RichTextRef {
                        table: table.to_string(),
                        key: key.to_string(),
                    });
                }
            }
        };
        walk(&self.0, &mut |node| {
            let kind = kind_of(node).unwrap_or_default();
            if kind == "mention" {
                add(attr(node, "table"), attr(node, "key"));
            }
            for reference in spec.and_then(|s| s.refs.get(kind)).into_iter().flatten() {
                add(Some(&reference.table), attr(node, &reference.attr));
            }
            let marks = node.get("marks").and_then(Value::as_array);
            for mark in marks.into_iter().flatten().filter_map(Value::as_object) {
                if kind_of(mark) == Some("rowLink") {
                    add(attr(mark, "table"), attr(mark, "key"));
                }
            }
        });
        refs.into_iter().collect()
    }
}

impl From<Value> for RichText {
    fn from(value: Value) -> Self {
        Self(value)
    }
}

impl From<RichText> for Value {
    fn from(document: RichText) -> Self {
        document.0
    }
}

fn kind_of(node: &Map<String, Value>) -> Option<&str> {
    node.get("type").and_then(Value::as_str)
}

fn attr<'a>(node: &'a Map<String, Value>, name: &str) -> Option<&'a str> {
    node.get("attrs")?.get(name)?.as_str()
}

fn inline_text(node: &Map<String, Value>) -> String {
    let content = node.get("content").and_then(Value::as_array);
    let children = content.into_iter().flatten().filter_map(Value::as_object);
    children
        .map(|child| match kind_of(child) {
            Some("text") => child.get("text").and_then(Value::as_str).unwrap_or(""),
            Some("hardBreak") => "\n",
            _ => "",
        })
        .collect()
}

fn walk(value: &Value, visit: &mut impl FnMut(&Map<String, Value>)) {
    let Some(node) = value.as_object() else {
        return;
    };
    visit(node);
    for child in node
        .get("content")
        .and_then(Value::as_array)
        .into_iter()
        .flatten()
    {
        walk(child, visit);
    }
}

/// What a field's documents are checked against: its JSON Schema, as the
/// build writes it.
pub struct RichTextSpec {
    required: bool,
    custom: BTreeMap<String, NodeRule>,
    refs: BTreeMap<String, Vec<BlockRef>>,
}

struct BlockRef {
    attr: String,
    table: String,
}

/// The part of JSON Schema the build writes for an attribute.
struct AttrSchema {
    kind: String,
    values: Option<Vec<Value>>,
    length: (usize, usize),
    pattern: Option<Regex>,
    range: (f64, f64),
    item_count: (usize, usize),
    items: Option<Box<AttrSchema>>,
}

impl AttrSchema {
    fn new(json: &Value) -> Result<Self, String> {
        let kind = match &json["type"] {
            Value::Array(kinds) => kinds.iter().find(|kind| *kind != "null"),
            kind => Some(kind),
        };
        let number = |name: &str| json[name].as_f64();
        let count = |name: &str| json[name].as_u64().and_then(|n| usize::try_from(n).ok());
        let pattern = json["pattern"]
            .as_str()
            .filter(|pattern| !pattern.is_empty());
        Ok(Self {
            kind: kind.map(text_of).unwrap_or_default(),
            values: json["enum"].as_array().cloned(),
            length: (
                count("minLength").unwrap_or(0),
                count("maxLength").unwrap_or(usize::MAX),
            ),
            pattern: pattern
                .map(|pattern| Regex::new(&translate_pattern(pattern)))
                .transpose()
                .map_err(|error| error.to_string())?,
            range: (
                number("minimum").unwrap_or(f64::NEG_INFINITY),
                number("maximum").unwrap_or(f64::INFINITY),
            ),
            item_count: (
                count("minItems").unwrap_or(0),
                count("maxItems").unwrap_or(usize::MAX),
            ),
            items: match &json["items"] {
                Value::Null => None,
                items => Some(Box::new(Self::new(items)?)),
            },
        })
    }

    fn matches(&self, value: &Value) -> bool {
        if self
            .values
            .as_ref()
            .is_some_and(|values| !values.contains(value))
        {
            return false;
        }
        match value {
            Value::String(text) => {
                self.kind == "string"
                    && storable(text)
                    && within(code_points(text), self.length)
                    && self.pattern.as_ref().is_none_or(|re| re.is_match(text))
            }
            Value::Number(number) => number.as_f64().is_some_and(|number| {
                (self.kind == "number" || self.kind == "integer" && number.fract() == 0.0)
                    && within(number, self.range)
            }),
            Value::Bool(_) => self.kind == "boolean",
            Value::Array(items) => {
                self.kind == "array"
                    && within(items.len(), self.item_count)
                    && self
                        .items
                        .as_ref()
                        .is_none_or(|schema| items.iter().all(|item| schema.matches(item)))
            }
            _ => false,
        }
    }
}

/// Whether a database can hold a text: Postgres has no NUL.
fn storable(text: &str) -> bool {
    !text.contains('\0')
}

fn within<T: PartialOrd>(value: T, (least, most): (T, T)) -> bool {
    value >= least && value <= most
}

impl RichTextSpec {
    /// Reads a field's JSON Schema, with its `x-rich-text` keyword.
    pub fn parse(schema: &str) -> Result<Self, String> {
        Self::from_value(&serde_json::from_str(schema).map_err(|error| error.to_string())?)
    }

    /// [`RichTextSpec::parse`] for a schema already read.
    pub fn from_value(schema: &Value) -> Result<Self, String> {
        let mut spec = Self {
            required: schema["type"] == "object",
            custom: BTreeMap::new(),
            refs: BTreeMap::new(),
        };
        for block in list(&schema["x-rich-text"]["blocks"]) {
            let name = text_of(&block["name"]);
            let required = list(&block["attrs"]["required"]);
            let mut attrs = Vec::new();
            for (name, schema) in block["attrs"]["properties"]
                .as_object()
                .into_iter()
                .flatten()
            {
                attrs.push(AttrRule {
                    required: required.iter().any(|required| required == name),
                    check: Check::Schema(AttrSchema::new(schema)?),
                    name: name.clone().into(),
                });
            }
            let content = if block["content"] == "blocks" {
                Holds::Blocks
            } else {
                Holds::Nothing
            };
            let refs = list(&block["refs"]).iter().map(|reference| BlockRef {
                attr: text_of(&reference["attr"]),
                table: text_of(&reference["table"]),
            });
            spec.refs.insert(name.clone(), refs.collect());
            spec.custom.insert(name, NodeRule { content, attrs });
        }
        Ok(spec)
    }
}

fn list(value: &Value) -> &[Value] {
    value.as_array().map_or(&[], Vec::as_slice)
}

fn text_of(value: &Value) -> String {
    value.as_str().unwrap_or_default().to_string()
}

/// A field's spec, read the first time it checks a document. Generated
/// validators hold one per RichText field in a `static`.
pub struct RichTextField {
    schema: &'static str,
    value: OnceLock<Value>,
    spec: OnceLock<RichTextSpec>,
}

impl RichTextField {
    pub const fn new(schema: &'static str) -> Self {
        Self {
            schema,
            value: OnceLock::new(),
            spec: OnceLock::new(),
        }
    }

    /// The field's JSON Schema, with its `x-rich-text` keyword. The rules
    /// core's converter reads it to know the field's own blocks
    /// (`superschematic_rules_behaviors::document`). Panics on a schema that
    /// does not parse, which only a generator writes.
    pub fn schema(&self) -> &Value {
        self.value
            .get_or_init(|| serde_json::from_str(self.schema).expect("a generated RichText schema"))
    }

    /// The spec. Panics on a schema that does not parse, which only a
    /// generator writes.
    pub fn spec(&self) -> &RichTextSpec {
        self.spec
            .get_or_init(|| RichTextSpec::parse(self.schema).expect("a generated RichText schema"))
    }

    pub fn check(&self, value: &Value) -> Vec<RichTextProblem> {
        check_rich_text(value, Some(self.spec()))
    }
}

/// What a node may have in its content.
#[derive(Clone, Copy, PartialEq)]
enum Holds {
    Nothing,
    Inline,
    /// Text whose only marks are comments.
    Code,
    Blocks,
    /// A table's columns, then its rows.
    Table,
    /// The block of this name, which stands nowhere else.
    Only(&'static str),
}

/// The blocks that stand only in a parent of their own.
const PARTS: [&str; 6] = [
    "listItem",
    "taskItem",
    "column",
    "tableColumn",
    "tableRow",
    "tableCell",
];

/// A table as its children are read: its columns, none for one refused
/// itself, and whether a row of it was read.
struct TableShape {
    columns: Option<usize>,
    rows: bool,
}

enum Check {
    Text(usize, usize),
    OneOf(&'static [&'static str]),
    Integer(f64, f64),
    Boolean,
    Url { link: bool },
    Schema(AttrSchema),
}

impl Check {
    fn problem(&self, value: &Value) -> Option<&'static str> {
        let holds = match self {
            Self::Text(least, most) => value
                .as_str()
                .is_some_and(|text| storable(text) && within(code_points(text), (*least, *most))),
            Self::OneOf(texts) => value.as_str().is_some_and(|text| texts.contains(&text)),
            Self::Integer(least, most) => value
                .as_f64()
                .is_some_and(|number| number.fract() == 0.0 && within(number, (*least, *most))),
            Self::Boolean => value.is_boolean(),
            Self::Url { link } => {
                if let Some(text) = value.as_str() {
                    return (!is_rich_text_url(text, *link)).then_some("bad_url");
                }
                false
            }
            Self::Schema(schema) => schema.matches(value),
        };
        (!holds).then_some("bad_attr")
    }
}

struct AttrRule {
    name: std::borrow::Cow<'static, str>,
    required: bool,
    check: Check,
}

struct NodeRule {
    content: Holds,
    attrs: Vec<AttrRule>,
}

/// Whether a document may hold text as a url: http, https, a path from the
/// site's root and, for a link, mailto and a place in the page. A browser
/// reads a scheme with the control characters taken out, in any case, and
/// reads a backslash as a slash, so this does too. None holds a NUL, which
/// no text of a document may.
pub fn is_rich_text_url(text: &str, link: bool) -> bool {
    if !storable(text) {
        return false;
    }
    let plain: String = text.chars().filter(|c| !c.is_ascii_control()).collect();
    let plain = plain.trim_matches(' ');
    if let Some(rest) = plain.strip_prefix('/') {
        return !rest.starts_with(['/', '\\']);
    }
    if plain.starts_with('#') {
        return link;
    }
    match plain.split_once(':') {
        None | Some((_, "")) => false,
        Some((scheme, _)) => match scheme.to_ascii_lowercase().as_str() {
            "http" | "https" => true,
            "mailto" => link,
            _ => false,
        },
    }
}

struct Rules {
    id: AttrRule,
    blocks: BTreeMap<&'static str, NodeRule>,
    inline: BTreeMap<&'static str, NodeRule>,
    marks: BTreeMap<&'static str, Vec<AttrRule>>,
}

fn optional(name: &'static str, check: Check) -> AttrRule {
    AttrRule {
        name: name.into(),
        required: false,
        check,
    }
}

fn required(name: &'static str, check: Check) -> AttrRule {
    AttrRule {
        name: name.into(),
        required: true,
        check,
    }
}

fn row_attrs() -> Vec<AttrRule> {
    vec![
        required("table", Check::Text(1, 255)),
        required("key", Check::Text(1, 255)),
    ]
}

fn rules() -> &'static Rules {
    static RULES: OnceLock<Rules> = OnceLock::new();
    RULES.get_or_init(|| {
        let node = |content, attrs| NodeRule { content, attrs };
        Rules {
            id: optional("id", Check::Text(1, 64)),
            blocks: BTreeMap::from([
                ("paragraph", node(Holds::Inline, vec![])),
                (
                    "heading",
                    node(
                        Holds::Inline,
                        vec![optional("level", Check::Integer(1.0, 6.0))],
                    ),
                ),
                (
                    "codeBlock",
                    node(Holds::Code, vec![optional("language", Check::Text(0, 64))]),
                ),
                ("blockquote", node(Holds::Blocks, vec![])),
                (
                    "callout",
                    node(Holds::Blocks, vec![optional("icon", Check::Text(0, 64))]),
                ),
                (
                    "toggle",
                    node(Holds::Blocks, vec![optional("open", Check::Boolean)]),
                ),
                ("bulletList", node(Holds::Only("listItem"), vec![])),
                (
                    "orderedList",
                    node(
                        Holds::Only("listItem"),
                        vec![optional(
                            "start",
                            Check::Integer(-MAX_SAFE_INTEGER, MAX_SAFE_INTEGER),
                        )],
                    ),
                ),
                ("taskList", node(Holds::Only("taskItem"), vec![])),
                ("listItem", node(Holds::Blocks, vec![])),
                (
                    "taskItem",
                    node(Holds::Blocks, vec![optional("checked", Check::Boolean)]),
                ),
                ("horizontalRule", node(Holds::Nothing, vec![])),
                (
                    "image",
                    node(
                        Holds::Nothing,
                        vec![
                            optional("src", Check::Url { link: false }),
                            optional("attachment", Check::Text(1, 255)),
                            optional("alt", Check::Text(0, 1000)),
                            optional("title", Check::Text(0, 1000)),
                        ],
                    ),
                ),
                (
                    "file",
                    node(
                        Holds::Nothing,
                        vec![
                            required("attachment", Check::Text(1, 255)),
                            optional("name", Check::Text(0, 255)),
                        ],
                    ),
                ),
                ("columns", node(Holds::Only("column"), vec![])),
                (
                    "column",
                    node(
                        Holds::Blocks,
                        vec![optional("width", Check::Integer(1.0, 100.0))],
                    ),
                ),
                (
                    "table",
                    node(
                        Holds::Table,
                        vec![
                            optional("headerRow", Check::Boolean),
                            optional("headerColumn", Check::Boolean),
                        ],
                    ),
                ),
                (
                    "tableColumn",
                    node(
                        Holds::Nothing,
                        vec![
                            optional("align", Check::OneOf(&["left", "center", "right"])),
                            optional("width", Check::Integer(1.0, 10000.0)),
                        ],
                    ),
                ),
                ("tableRow", node(Holds::Only("tableCell"), vec![])),
                ("tableCell", node(Holds::Inline, vec![])),
            ]),
            inline: BTreeMap::from([
                ("text", node(Holds::Nothing, vec![])),
                ("hardBreak", node(Holds::Nothing, vec![])),
                ("mention", node(Holds::Nothing, row_attrs())),
            ]),
            marks: BTreeMap::from([
                ("bold", vec![]),
                ("italic", vec![]),
                ("underline", vec![]),
                ("strike", vec![]),
                ("code", vec![]),
                (
                    "link",
                    vec![
                        required("href", Check::Url { link: true }),
                        optional("title", Check::Text(0, 1000)),
                    ],
                ),
                ("rowLink", row_attrs()),
                ("comment", vec![required("thread", Check::Text(1, 64))]),
            ]),
        }
    })
}

/// The problems as a refusal of the field lists them, each its path and
/// code. Past the first twenty it says how many are left.
pub fn rich_text_messages(problems: &[RichTextProblem]) -> Vec<String> {
    let mut messages: Vec<String> = problems.iter().take(20).map(ToString::to_string).collect();
    if problems.len() > messages.len() {
        messages.push(format!("and {} more", problems.len() - messages.len()));
    }
    messages
}

/// Every problem of value, a document as JSON, against the field spec is
/// of, in document order: a node's own first, then its attributes' by name,
/// its marks' and its content's. Null is no document, and a problem only of
/// a required field. Without a spec the field is an optional one with the
/// standard blocks alone.
pub fn check_rich_text(value: &Value, spec: Option<&RichTextSpec>) -> Vec<RichTextProblem> {
    let mut checker = Checker {
        rules: rules(),
        spec,
        problems: Vec::new(),
        ids: HashSet::new(),
        nodes: 0,
        full: false,
    };
    checker.document(value);
    checker.problems
}

struct Checker<'a> {
    rules: &'static Rules,
    spec: Option<&'a RichTextSpec>,
    problems: Vec<RichTextProblem>,
    ids: HashSet<&'a str>,
    nodes: usize,
    full: bool,
}

/// A member's value, unless it is missing or null.
fn present<'a>(node: &'a Map<String, Value>, name: &str) -> Option<&'a Value> {
    node.get(name).filter(|value| !value.is_null())
}

/// The names in order. serde_json keeps them so, unless its preserve_order
/// feature is on in the crate that builds this one.
fn sorted(node: &Map<String, Value>) -> Vec<&str> {
    let mut names: Vec<&str> = node
        .iter()
        .filter(|(_, value)| !value.is_null())
        .map(|(name, _)| name.as_str())
        .collect();
    names.sort_unstable();
    names
}

fn pointer(path: &str, name: &str) -> String {
    format!("{path}/{}", name.replace('~', "~0").replace('/', "~1"))
}

impl<'a> Checker<'a> {
    fn report(&mut self, path: impl Into<String>, code: &str) {
        self.problems.push(RichTextProblem {
            path: path.into(),
            code: code.to_string(),
        });
    }

    fn document(&mut self, value: &'a Value) {
        if value.is_null() {
            if self.spec.is_some_and(|spec| spec.required) {
                self.report("", "not_a_document");
            }
            return;
        }
        let Some(doc) = value
            .as_object()
            .filter(|node| kind_of(node) == Some("doc"))
        else {
            return self.report("", "not_a_document");
        };
        self.members(doc, "", &["type", "attrs", "content", "marks"]);
        match present(doc, "attrs") {
            None => {}
            Some(Value::Object(attrs)) => {
                self.members(attrs, "/attrs", &["version"]);
                if present(attrs, "version").is_some_and(|version| version.as_f64() != Some(1.0)) {
                    self.report("/attrs/version", "unknown_version");
                }
            }
            Some(_) => self.report("/attrs", "not_a_document"),
        }
        self.marks(doc, "/marks", Holds::Nothing);
        self.content(doc, "/content", Holds::Blocks, 1, None);
    }

    fn members(&mut self, node: &Map<String, Value>, path: &str, known: &[&str]) {
        for name in sorted(node) {
            if !known.contains(&name) {
                self.report(pointer(path, name), "unknown_attr");
            }
        }
    }

    fn attrs(
        &mut self,
        node: &'a Map<String, Value>,
        path: &str,
        rules: &[AttrRule],
        block: bool,
        kind: &str,
    ) {
        static NONE: OnceLock<Map<String, Value>> = OnceLock::new();
        let given = match present(node, "attrs") {
            None => NONE.get_or_init(Map::new),
            Some(Value::Object(given)) => given,
            Some(_) => return self.report(path, "not_a_document"),
        };
        let image = kind == "image";
        let mut names: BTreeSet<&str> = sorted(given).into_iter().collect();
        names.extend(rules.iter().filter(|r| r.required).map(|r| r.name.as_ref()));
        if image {
            names.insert("src");
        }
        for name in names {
            let at = pointer(path, name);
            let value = present(given, name);
            if image && name == "src" && value.is_some() == present(given, "attachment").is_some() {
                self.report(at, "bad_attr");
                continue;
            }
            let is_id = block && name == "id";
            let rule = if is_id {
                Some(&self.rules.id)
            } else {
                rules.iter().find(|rule| rule.name == name)
            };
            let Some(value) = value else {
                if rule.is_some_and(|rule| rule.required) {
                    self.report(at, "bad_attr");
                }
                continue;
            };
            let problem = match rule {
                None => Some("unknown_attr"),
                Some(rule) => rule.check.problem(value),
            };
            if let Some(code) = problem {
                self.report(at, code);
            } else if is_id && !self.ids.insert(value.as_str().unwrap_or_default()) {
                self.report(at, "duplicate_id");
            }
        }
    }

    fn marks(&mut self, node: &'a Map<String, Value>, path: &str, place: Holds) {
        let marks = match present(node, "marks") {
            None => return,
            Some(Value::Array(marks)) => marks,
            Some(_) => return self.report(path, "not_a_document"),
        };
        let known = self.rules;
        let mut seen = HashSet::new();
        for (i, mark) in marks.iter().enumerate() {
            let at = format!("{path}/{i}");
            let Some((mark, kind)) = mark.as_object().and_then(|m| Some((m, kind_of(m)?))) else {
                self.report(at, "not_a_document");
                continue;
            };
            let Some(rules) = known.marks.get(kind) else {
                self.report(at, "unknown_mark");
                continue;
            };
            let comment = kind == "comment";
            if place == Holds::Nothing || place == Holds::Code && !comment {
                self.report(at, "wrong_place");
                continue;
            }
            let thread = if comment { attr(mark, "thread") } else { None };
            if !seen.insert((kind, thread.unwrap_or_default())) {
                self.report(at.as_str(), "duplicate_mark");
            }
            self.members(mark, &at, &["type", "attrs"]);
            self.attrs(mark, &format!("{at}/attrs"), rules, false, kind);
        }
    }

    /// A table is empty, or has columns, no more than it may, and rows
    /// (#1348).
    fn table(&mut self, node: &Map<String, Value>, path: &str) -> TableShape {
        let children = node.get("content").map_or(&[][..], list);
        let count = |kind: &str| {
            let of_kind = |child: &&Value| child.as_object().and_then(kind_of) == Some(kind);
            children.iter().filter(of_kind).count()
        };
        let (columns, rows) = (count("tableColumn"), count("tableRow"));
        let bad =
            !children.is_empty() && (columns == 0 || columns > RICH_TEXT_MAX_COLUMNS || rows == 0);
        if bad {
            self.report(path, "bad_table");
        }
        TableShape {
            columns: (!bad).then_some(columns),
            rows: false,
        }
    }

    /// The children of a node, table its shape when it is a table.
    fn content(
        &mut self,
        node: &'a Map<String, Value>,
        path: &str,
        place: Holds,
        depth: usize,
        mut table: Option<TableShape>,
    ) {
        match present(node, "content") {
            None => {}
            Some(Value::Array(nodes)) => {
                for (i, node) in nodes.iter().enumerate() {
                    if self.full {
                        return;
                    }
                    self.node(node, format!("{path}/{i}"), place, depth, table.as_mut());
                }
            }
            Some(_) => self.report(path, "not_a_document"),
        }
    }

    fn node(
        &mut self,
        value: &'a Value,
        path: String,
        place: Holds,
        depth: usize,
        table: Option<&mut TableShape>,
    ) {
        self.nodes += 1;
        if self.nodes > RICH_TEXT_MAX_NODES {
            self.full = true;
            return self.report(path, "too_large");
        }
        let Some((node, kind)) = value.as_object().and_then(|n| Some((n, kind_of(n)?))) else {
            return self.report(path, "not_a_document");
        };
        let known = self.rules;
        let custom = self.spec.and_then(|spec| spec.custom.get(kind));
        let inline = known.inline.get(kind);
        let Some(rule) = inline.or_else(|| known.blocks.get(kind)).or(custom) else {
            return self.report(path, "unknown_type");
        };
        let block = inline.is_none();
        if block && depth > RICH_TEXT_MAX_DEPTH {
            return self.report(path, "too_deep");
        }
        let allowed = match place {
            Holds::Nothing => false,
            Holds::Inline => !block,
            Holds::Code => kind == "text",
            Holds::Blocks => block && !PARTS.contains(&kind),
            Holds::Table => {
                let rows = table.as_ref().is_some_and(|table| table.rows);
                kind == "tableRow" || kind == "tableColumn" && !rows
            }
            Holds::Only(part) => kind == part,
        };
        if !allowed {
            self.report(path.as_str(), "wrong_place");
        }
        // What a node that holds nothing holds is not read further, so
        // nesting that no rule about depth counts goes no deeper than one.
        if place == Holds::Nothing {
            return;
        }
        if let Some(table) = table.filter(|_| kind == "tableRow") {
            table.rows = true;
            let cells = node.get("content").map_or(0, |cells| list(cells).len());
            if table.columns.is_some_and(|columns| columns != cells) {
                self.report(path.as_str(), "bad_table");
            }
        }
        let shape = (kind == "table").then(|| self.table(node, &path));
        if kind == "text" {
            self.members(node, &path, &["type", "attrs", "content", "marks", "text"]);
            match node.get("text").and_then(Value::as_str) {
                None => self.report(format!("{path}/text"), "not_a_document"),
                Some("") => self.report(format!("{path}/text"), "empty_text"),
                Some(text) if !storable(text) => {
                    self.report(format!("{path}/text"), "not_a_document");
                }
                Some(_) => {}
            }
        } else {
            self.members(node, &path, &["type", "attrs", "content", "marks"]);
        }
        self.attrs(node, &format!("{path}/attrs"), &rule.attrs, block, kind);
        let marks = match (block, place) {
            (true, _) => Holds::Nothing,
            (false, Holds::Code) => Holds::Code,
            (false, _) => Holds::Inline,
        };
        self.marks(node, &format!("{path}/marks"), marks);
        let depth = if block { depth + 1 } else { depth };
        self.content(node, &format!("{path}/content"), rule.content, depth, shape);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn cases(text: &str) -> Vec<Value> {
        serde_json::from_str(text).unwrap()
    }

    #[test]
    fn the_checker_answers_the_shared_cases() {
        let cases = cases(include_str!("../../testdata/richtext/validate.json"));
        assert!(cases.len() >= 60);
        for case in cases {
            let spec = RichTextSpec::from_value(&case["spec"]).unwrap();
            let got = check_rich_text(&case["value"], Some(&spec));
            let got: Vec<Value> = got
                .iter()
                .map(|problem| json!({"path": problem.path, "code": problem.code}))
                .collect();
            assert_eq!(Value::from(got), case["problems"], "{}", case["name"]);
        }
    }

    /// The converter of the rules core reads the schema a generator wrote.
    #[test]
    fn a_field_keeps_its_schema() {
        static FIELD: RichTextField =
            RichTextField::new(r#"{"type":"object","x-rich-text":{"blocks":[]}}"#);
        assert_eq!(
            FIELD.schema(),
            &json!({"type": "object", "x-rich-text": {"blocks": []}})
        );
    }

    #[test]
    fn a_document_derives_the_shared_cases() {
        let cases = cases(include_str!("../../testdata/richtext/derive.json"));
        assert!(cases.len() >= 20);
        for case in cases {
            let spec = RichTextSpec::from_value(&case["spec"]).unwrap();
            let doc = RichText(case["doc"].clone());
            assert_eq!(case["text"], doc.plain_text(), "{}", case["name"]);
            let refs: Vec<Value> = doc
                .refs(Some(&spec))
                .iter()
                .map(|reference| json!({"table": reference.table, "key": reference.key}))
                .collect();
            assert_eq!(Value::from(refs), case["refs"], "{}", case["name"]);
        }
    }

    #[test]
    fn the_checker_stops_at_the_node_limit() {
        let mut nodes = vec![json!({"type": "paragraph"}); RICH_TEXT_MAX_NODES];
        let doc = json!({"type": "doc", "content": nodes});
        assert_eq!(check_rich_text(&doc, None), []);
        nodes.extend([json!({"type": "nope"}), json!({"type": "nope"})]);
        let got = check_rich_text(&json!({"type": "doc", "content": nodes}), None);
        assert_eq!(got.len(), 1);
        assert_eq!(got[0].to_string(), "/content/20000: too_large");

        // A table, its column, each row and each cell are a node each.
        let table = |rows: usize| {
            let row = json!({"type": "tableRow", "content": [{"type": "tableCell"}]});
            let mut content = vec![json!({"type": "tableColumn"})];
            content.resize(rows + 1, row);
            json!({"type": "doc", "content": [{"type": "table", "content": content}]})
        };
        let rows = RICH_TEXT_MAX_NODES / 2 - 1;
        assert!(check_rich_text(&table(rows), None).is_empty());
        let got = check_rich_text(&table(rows + 1), None);
        assert_eq!(got.len(), 1);
        assert_eq!(got[0].to_string(), "/content/0/content/10000: too_large");
    }

    #[test]
    fn a_document_is_made_of_nodes_and_read_back() {
        let attrs = json!({"invoice": "i1"});
        let block = RichTextNode {
            kind: "Card".into(),
            ..Default::default()
        };
        let document = RichText::new(vec![
            block.with_attrs(&attrs).unwrap(),
            RichTextNode::block("paragraph", vec![RichTextNode::text("hi")]),
        ]);
        assert_eq!(
            document.0,
            json!({"type": "doc", "attrs": {"version": 1}, "content": [
                {"type": "Card", "attrs": {"invoice": "i1"}},
                {"type": "paragraph", "content": [{"type": "text", "text": "hi"}]},
            ]})
        );
        let root = document.decode().unwrap();
        let read: Value = root.content.unwrap()[0].decode_attrs().unwrap();
        assert_eq!(read, attrs);

        let text = serde_json::to_string(&document).unwrap();
        assert_eq!(serde_json::from_str::<RichText>(&text).unwrap(), document);
    }
}
