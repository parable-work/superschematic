//! The value of a RichText field (#1348): the document as the row holds it,
//! its nodes, the check every write is held to, and the plain text and the
//! references read out of it. The Go (`ir/richtext`), TypeScript and Python
//! runtimes have the same, and `runtime/schema/testdata/richtext` holds the
//! cases all four run.

use std::collections::BTreeMap;
use std::fmt;
use std::sync::OnceLock;

use regex::Regex;
use serde::de::DeserializeOwned;
use serde::{Deserialize, Deserializer, Serialize, Serializer};
use serde_json::{Map, Value};

use crate::pattern::translate_pattern;
use crate::text::code_points;

pub use crate::richtext_core::vocab::{
    allowed_url as is_rich_text_url, MAX_COLUMNS as RICH_TEXT_MAX_COLUMNS,
    MAX_DEPTH as RICH_TEXT_MAX_DEPTH, MAX_NODES as RICH_TEXT_MAX_NODES,
};
use crate::richtext_core::{
    check, derive,
    vocab::{self, storable, Spec},
};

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
        root.attrs = Some(Map::from_iter([(
            "version".to_string(),
            Value::from(vocab::VERSION),
        )]));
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
        derive::text(&self.0)
    }

    /// The rows the document points at, each once, by table then key: its
    /// links to rows, its mentions, and the references of the field's own
    /// blocks.
    pub fn refs(&self, spec: Option<&RichTextSpec>) -> Vec<RichTextRef> {
        derive::references(&self.0, spec.map(|s| &s.document))
            .into_iter()
            .map(|(table, key)| RichTextRef { table, key })
            .collect()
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

/// What a field's documents are checked against: its JSON Schema, as the
/// build writes it.
pub struct RichTextSpec {
    document: Spec,
    attrs: BTreeMap<String, BTreeMap<String, AttrSchema>>,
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
        let document = Spec::of_schema(schema, |schema, value| {
            AttrSchema::new(schema).is_ok_and(|attr| attr.matches(value))
        });
        let mut attrs = BTreeMap::new();
        for block in &document.blocks {
            let mut fields = BTreeMap::new();
            for (name, schema) in block.attrs["properties"].as_object().into_iter().flatten() {
                fields.insert(name.clone(), AttrSchema::new(schema)?);
            }
            attrs.insert(block.name.clone(), fields);
        }
        Ok(Self { document, attrs })
    }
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
        self.spec.get_or_init(|| {
            RichTextSpec::from_value(self.schema()).expect("a generated RichText schema")
        })
    }

    pub fn check(&self, value: &Value) -> Vec<RichTextProblem> {
        check_rich_text(value, Some(self.spec()))
    }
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
    let problems = match spec {
        Some(field) => check::check_with(value, &field.document, &|block, name, _, value| {
            field
                .attrs
                .get(block)
                .and_then(|fields| fields.get(name))
                .is_some_and(|attr| attr.matches(value))
        }),
        None => check::check(value, &Spec::standard(|_, _| false)),
    };
    problems
        .into_iter()
        .map(|problem| RichTextProblem {
            path: problem.path,
            code: problem.code.as_str().to_owned(),
        })
        .collect()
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

    #[test]
    fn shared_checker_keeps_compiled_attribute_rules_and_number_forms() {
        let schema = json!({"x-rich-text": {"blocks": [{
            "name": "Card",
            "attrs": {"properties": {
                "tag": {"type": "string", "pattern": "^A+$"},
                "quantity": {"type":"integer", "minimum":1, "maximum": 10}
            }, "required": ["tag", "quantity"]}
        }]}});
        let spec = RichTextSpec::from_value(&schema).unwrap();
        for raw in ["2", "2.0", "2e0"] {
            let number: Value = serde_json::from_str(raw).unwrap();
            let mut doc = json!({"type":"doc", "content":[
                {"type":"Card","attrs":{"tag":"AA","quantity":number}},
                {"type":"heading","attrs":{"level":number}}
            ]});
            assert!(check_rich_text(&doc, Some(&spec)).is_empty(), "{raw}");
            doc["content"][0]["attrs"] = json!({"quantity":2.5,"tag":"b"});
            let messages = rich_text_messages(&check_rich_text(&doc, Some(&spec)));
            assert_eq!(
                messages,
                [
                    "/content/0/attrs/quantity: bad_attr",
                    "/content/0/attrs/tag: bad_attr"
                ]
            );
        }
        let mut invalid = schema;
        invalid["x-rich-text"]["blocks"][0]["attrs"]["properties"]["tag"]["pattern"] = json!("[");
        assert!(RichTextSpec::from_value(&invalid).is_err());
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
