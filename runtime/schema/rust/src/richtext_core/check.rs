//! Holds a value to what a field's document may be (#1348): every problem, in
//! document order, each at its place. It follows no more than the depth and
//! the count a document may have, so a hostile value costs no more than a
//! large one.

use std::collections::{BTreeMap, BTreeSet};

use serde_json::{Map, Value};

use super::vocab::{self, AttrRule, Holds, Rule, Spec, MAX_COLUMNS, MAX_DEPTH, MAX_ID, MAX_NODES};

/// What is wrong at a place.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord)]
pub enum Code {
    NotADocument,
    UnknownVersion,
    UnknownType,
    WrongPlace,
    BadTable,
    UnknownAttr,
    BadAttr,
    UnknownMark,
    DuplicateMark,
    DuplicateId,
    BadUrl,
    EmptyText,
    TooDeep,
    TooLarge,
}

impl Code {
    /// The code a caller reads.
    pub fn as_str(self) -> &'static str {
        match self {
            Code::NotADocument => "not_a_document",
            Code::UnknownVersion => "unknown_version",
            Code::UnknownType => "unknown_type",
            Code::WrongPlace => "wrong_place",
            Code::BadTable => "bad_table",
            Code::UnknownAttr => "unknown_attr",
            Code::BadAttr => "bad_attr",
            Code::UnknownMark => "unknown_mark",
            Code::DuplicateMark => "duplicate_mark",
            Code::DuplicateId => "duplicate_id",
            Code::BadUrl => "bad_url",
            Code::EmptyText => "empty_text",
            Code::TooDeep => "too_deep",
            Code::TooLarge => "too_large",
        }
    }

    /// What the code says, for a person.
    pub fn words(self) -> &'static str {
        match self {
            Code::NotADocument => "is not a document",
            Code::UnknownVersion => "is a version of the document this server does not know",
            Code::UnknownType => "is of a type this field does not take",
            Code::WrongPlace => "does not belong where it stands",
            Code::BadTable => {
                "makes no table: one has rows and up to 64 columns, and each row a cell for each column"
            }
            Code::UnknownAttr => "is an attribute its node does not take",
            Code::BadAttr => "is missing, or not a value the attribute takes",
            Code::UnknownMark => "is a mark the text does not take",
            Code::DuplicateMark => "is a mark the text has already",
            Code::DuplicateId => "is the id of another block of the document",
            Code::BadUrl => "is not an address a document may hold",
            Code::EmptyText => "is a text node with no text",
            Code::TooDeep => "is nested too deep",
            Code::TooLarge => "is one node more than a document may hold",
        }
    }
}

/// One problem: a JSON Pointer into the document, and its code.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Problem {
    pub path: String,
    pub code: Code,
}

/// Where a node stands: what its parent holds, and, in a table, what of it
/// came before.
#[derive(Clone, Copy)]
struct Place {
    holds: Holds,
    /// Whether a row stands before the node: no column comes after one.
    after_row: bool,
    /// How many cells a row here has; `None` when its table is none, which is
    /// the table's problem and not each row's.
    cells: Option<usize>,
}

impl From<Holds> for Place {
    fn from(holds: Holds) -> Self {
        Place {
            holds,
            after_row: false,
            cells: None,
        }
    }
}

struct Checker<'s> {
    spec: &'s Spec,
    custom: &'s dyn Fn(&str, &str, &Value, &Value) -> bool,
    found: Vec<Problem>,
    ids: BTreeSet<String>,
    nodes: usize,
}

/// Every problem of a value, in document order: a node's own first, then its
/// attributes' by name, its marks' and its content's. A null is no document,
/// which only a field that always has one refuses. The validators generated
/// for each language answer the same, held to it by
/// `runtime/schema/testdata/richtext/validate.json`.
pub fn check(value: &Value, spec: &Spec) -> Vec<Problem> {
    check_with(value, spec, &|_, _, schema, value| {
        spec.accepts_custom(schema, value)
    })
}

// Generated validators precompile attribute patterns. The rules engine
// instead uses its full JSON Schema validator. Both walk the same nodes.
pub(crate) fn check_with(
    value: &Value,
    spec: &Spec,
    custom: &dyn Fn(&str, &str, &Value, &Value) -> bool,
) -> Vec<Problem> {
    let mut checker = Checker {
        spec,
        custom,
        found: Vec::new(),
        ids: BTreeSet::new(),
        nodes: 0,
    };
    checker.document(value);
    checker.found
}

fn pointer(at: &str, name: &str) -> String {
    format!("{at}/{}", name.replace('~', "~0").replace('/', "~1"))
}

fn type_of(node: &Value) -> Option<&str> {
    node.get("type").and_then(Value::as_str)
}

// children is a node's content, none when it is no list.
fn children(node: &Value) -> &[Value] {
    let content = node.get("content").and_then(Value::as_array);
    content.map_or(&[], Vec::as_slice)
}

// named is a node's members that have a value, by name.
fn named(members: &Map<String, Value>) -> BTreeMap<&str, &Value> {
    let named = members.iter().filter(|(_, value)| !value.is_null());
    named.map(|(name, value)| (name.as_str(), value)).collect()
}

impl Checker<'_> {
    fn add(&mut self, path: impl Into<String>, code: Code) {
        self.found.push(Problem {
            path: path.into(),
            code,
        });
    }

    fn document(&mut self, value: &Value) {
        if value.is_null() && !self.spec.required {
            return;
        }
        let Some(doc) = value.as_object().filter(|_| type_of(value) == Some("doc")) else {
            return self.add("", Code::NotADocument);
        };
        self.members(doc, "", &["type", "attrs", "content", "marks"]);
        match doc.get("attrs") {
            None | Some(Value::Null) => {}
            Some(Value::Object(attrs)) => {
                self.members(attrs, "/attrs", &["version"]);
                let version = attrs.get("version").filter(|version| !version.is_null());
                if version.is_some_and(|given| vocab::whole(given) != Some(vocab::VERSION)) {
                    self.add("/attrs/version", Code::UnknownVersion);
                }
            }
            Some(_) => self.add("/attrs", Code::NotADocument),
        }
        self.marks(value, "", Holds::Nothing);
        self.content(value, "", Holds::Blocks.into(), 1);
    }

    fn members(&mut self, node: &Map<String, Value>, at: &str, known: &[&str]) {
        for name in named(node).into_keys() {
            if !known.contains(&name) {
                self.add(pointer(at, name), Code::UnknownAttr);
            }
        }
    }

    // content is a node's children. It answers false once the document holds
    // more nodes than it may, past which nothing more is read.
    fn content(&mut self, parent: &Value, at: &str, mut place: Place, depth: usize) -> bool {
        let content = match parent.get("content") {
            None | Some(Value::Null) => return true,
            Some(Value::Array(content)) => content,
            Some(_) => {
                self.add(format!("{at}/content"), Code::NotADocument);
                return true;
            }
        };
        for (index, node) in content.iter().enumerate() {
            let path = format!("{at}/content/{index}");
            self.nodes += 1;
            if self.nodes > MAX_NODES {
                self.add(path, Code::TooLarge);
                return false;
            }
            if !self.node(node, &path, place, depth) {
                return false;
            }
            place.after_row |= type_of(node) == Some("tableRow");
        }
        true
    }

    // table is how many cells each row of a table has, `None` for one that is
    // empty or no table: one has rows and columns, and no more columns than it
    // may.
    fn table(&mut self, node: &Value, at: &str) -> Option<usize> {
        let count = |kind: &str| {
            let is = |child: &&Value| type_of(child) == Some(kind);
            children(node).iter().filter(is).count()
        };
        if children(node).is_empty() {
            return None;
        }
        let columns = count("tableColumn");
        let known = (1..=MAX_COLUMNS).contains(&columns) && count("tableRow") > 0;
        if !known {
            self.add(at, Code::BadTable);
        }
        known.then_some(columns)
    }

    fn node(&mut self, node: &Value, at: &str, place: Place, depth: usize) -> bool {
        let (Some(kind), Some(members)) = (type_of(node), node.as_object()) else {
            self.add(at, Code::NotADocument);
            return true;
        };
        let text = kind == "text";
        let inline = text || vocab::atom_attrs(kind).is_some();
        let holds = match self.spec.holds(kind) {
            Some(holds) => holds,
            None if inline => Holds::Nothing,
            None => {
                self.add(at, Code::UnknownType);
                return true;
            }
        };
        if !inline && depth > MAX_DEPTH {
            self.add(at, Code::TooDeep);
            return true;
        }
        let stands = match place.holds {
            Holds::Blocks => !inline && !vocab::is_item(kind) && !vocab::is_part(kind),
            Holds::Items(item) => kind == item,
            Holds::Table => kind == "tableRow" || kind == "tableColumn" && !place.after_row,
            Holds::Cells => kind == "tableCell",
            Holds::Inline => inline,
            Holds::Code => text,
            Holds::Nothing => false,
        };
        if !stands {
            self.add(at, Code::WrongPlace);
        }
        // What a node that holds nothing holds is not read, so nesting that
        // no rule about depth counts goes no deeper than one.
        if place.holds == Holds::Nothing {
            return true;
        }
        let mut inside = Place::from(holds);
        if holds == Holds::Table {
            inside.cells = self.table(node, at);
        }
        let cells = place.cells.filter(|_| kind == "tableRow");
        if cells.is_some_and(|cells| cells != children(node).len()) {
            self.add(at, Code::BadTable);
        }
        if text {
            self.members(members, at, &["type", "attrs", "content", "marks", "text"]);
            match node.get("text") {
                Some(Value::String(text)) if text.is_empty() => {
                    self.add(format!("{at}/text"), Code::EmptyText);
                }
                Some(Value::String(text)) if vocab::storable(text) => {}
                _ => self.add(format!("{at}/text"), Code::NotADocument),
            }
        } else {
            self.members(members, at, &["type", "attrs", "content", "marks"]);
        }
        if inline {
            let rules = vocab::atom_attrs(kind).unwrap_or_default();
            self.few_attrs(node, at, rules);
            let marks = match place.holds {
                Holds::Code => Holds::Code,
                _ => Holds::Inline,
            };
            self.marks(node, at, marks);
            return self.content(node, at, Holds::Nothing.into(), depth);
        }
        self.block_attrs(node, kind, at);
        self.marks(node, at, Holds::Nothing);
        self.content(node, at, inside, depth + 1)
    }

    fn attrs_of<'v>(&mut self, node: &'v Value, at: &str) -> Option<BTreeMap<&'v str, &'v Value>> {
        match node.get("attrs") {
            None | Some(Value::Null) => Some(BTreeMap::new()),
            Some(Value::Object(attrs)) => Some(named(attrs)),
            Some(_) => {
                self.add(format!("{at}/attrs"), Code::NotADocument);
                None
            }
        }
    }

    fn block_attrs(&mut self, node: &Value, kind: &str, at: &str) {
        let spec = self.spec;
        let Some(given) = self.attrs_of(node, at) else {
            return;
        };
        let at = format!("{at}/attrs");
        // An image is one address or one attachment.
        let image = kind == "image";
        let one_image = given.contains_key("src") != given.contains_key("attachment");
        let mut names: BTreeSet<&str> = given.keys().copied().collect();
        names.extend(spec.attr_names(kind).into_iter().filter(|name| {
            image && *name == "src" || spec.attr(kind, name).is_some_and(|rule| rule.required())
        }));
        for name in names {
            let path = pointer(&at, name);
            if image && name == "src" && !one_image {
                self.add(path, Code::BadAttr);
                continue;
            }
            let rule = spec.attr(kind, name);
            let Some(value) = given.get(name) else {
                if rule.is_some_and(|rule| rule.required()) {
                    self.add(path, Code::BadAttr);
                }
                continue;
            };
            if name == "id" {
                if !Rule::Name(MAX_ID).accepts(value) {
                    self.add(path, Code::BadAttr);
                } else if !self
                    .ids
                    .insert(value.as_str().unwrap_or_default().to_owned())
                {
                    self.add(path, Code::DuplicateId);
                }
                continue;
            }
            match rule {
                None => self.add(path, Code::UnknownAttr),
                Some(AttrRule::Standard(attr)) if !attr.rule.accepts(value) => {
                    self.add(path, refused(attr.rule, value));
                }
                Some(AttrRule::Custom { schema, .. })
                    if !(self.custom)(kind, name, schema, value) =>
                {
                    self.add(path, Code::BadAttr);
                }
                Some(_) => {}
            }
        }
    }

    // few_attrs holds an atom's or a mark's attributes to their rules.
    fn few_attrs(&mut self, node: &Value, at: &str, rules: &[vocab::Attr]) {
        let Some(given) = self.attrs_of(node, at) else {
            return;
        };
        let at = format!("{at}/attrs");
        let needed = rules
            .iter()
            .filter(|rule| rule.required)
            .map(|rule| rule.name);
        let names: BTreeSet<&str> = given.keys().copied().chain(needed).collect();
        for name in names {
            let rule = rules.iter().find(|rule| rule.name == name);
            match (rule, given.get(name)) {
                (None, _) => self.add(pointer(&at, name), Code::UnknownAttr),
                (Some(_), None) => self.add(pointer(&at, name), Code::BadAttr),
                (Some(rule), Some(value)) if rule.rule.accepts(value) => {}
                (Some(rule), Some(value)) => {
                    self.add(pointer(&at, name), refused(rule.rule, value));
                }
            }
        }
    }

    fn marks(&mut self, node: &Value, at: &str, place: Holds) {
        let marks = match node.get("marks") {
            None | Some(Value::Null) => return,
            Some(Value::Array(marks)) => marks,
            Some(_) => return self.add(format!("{at}/marks"), Code::NotADocument),
        };
        let mut seen: BTreeSet<String> = BTreeSet::new();
        for (index, mark) in marks.iter().enumerate() {
            let path = format!("{at}/marks/{index}");
            let (Some(kind), Some(members)) = (type_of(mark), mark.as_object()) else {
                self.add(path, Code::NotADocument);
                continue;
            };
            let Some(rules) = vocab::mark_attrs(kind) else {
                self.add(path, Code::UnknownMark);
                continue;
            };
            let takes = match place {
                Holds::Inline => true,
                Holds::Code => kind == "comment",
                _ => false,
            };
            if !takes {
                self.add(path, Code::WrongPlace);
                continue;
            }
            // Two comments may cover the same words, so a comment is one
            // mark for each thread.
            let thread = mark.pointer("/attrs/thread").and_then(Value::as_str);
            let key = match kind {
                "comment" => format!("comment:{}", thread.unwrap_or_default()),
                _ => kind.to_owned(),
            };
            if !seen.insert(key) {
                self.add(path.as_str(), Code::DuplicateMark);
            }
            self.members(members, &path, &["type", "attrs"]);
            self.few_attrs(mark, &path, rules);
        }
    }
}

// refused is the code of a standard attribute's value that breaks its rule.
fn refused(rule: Rule, value: &Value) -> Code {
    match rule {
        Rule::Src | Rule::Href if value.is_string() => Code::BadUrl,
        _ => Code::BadAttr,
    }
}

/// The attributes of a block as a reader shows them: each one it takes that
/// keeps its rule; one that breaks it takes its default, or is left out.
pub fn shown_attrs(kind: &str, stored: &Map<String, Value>, spec: &Spec) -> Map<String, Value> {
    let mut shown = Map::new();
    for name in spec.attr_names(kind) {
        let (Some(rule), Some(value)) = (spec.attr(kind, name), stored.get(name)) else {
            continue;
        };
        if value.is_null() {
            continue;
        }
        if spec.accepts(&rule, value) {
            shown.insert(name.to_owned(), value.clone());
        } else if let Some(default) = spec.default(kind, name) {
            shown.insert(name.to_owned(), default);
        }
    }
    shown
}
