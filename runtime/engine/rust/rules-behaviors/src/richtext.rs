//! What Collaborative does with a RichText field's document (#1348): the
//! spec its schema states, the reasons a document is refused for, and the
//! edits an operation's parameters state. The document itself, its tree in a
//! draft and its text form are the crate `superschematic-rules-document`'s.

use serde_json::{json, Map, Value};
use superschematic_rules_document::edit::{Edit, Place, Refusal};
use superschematic_rules_document::{check, markdown, Block, Code, Doc, Problem, Spec};

use crate::ajv;

/// The most problems of one document a refusal or a pending draft lists: a
/// document of thousands of blocks that breaks one rule may break it in each.
const MOST_PROBLEMS: usize = 20;

/// The spec of a field whose schema says its draft is a document's tree.
pub(crate) fn spec_of(schema: &Value) -> Option<Spec> {
    let kind = schema.get("x-collaborative-kind").and_then(Value::as_str);
    (kind == Some("document")).then(|| Spec::of_schema(schema, ajv::valid))
}

/// A document's value as a row holds it. An empty one says so with a
/// `content` of its own: a row's own fields change by a merge patch, where a
/// member left out is a member left alone.
pub(crate) fn value_of(doc: &Doc) -> Value {
    let mut value = doc.to_json();
    if let Some(members) = value.as_object_mut() {
        members
            .entry("content")
            .or_insert_with(|| Value::Array(Vec::new()));
    }
    value
}

/// A rule a document breaks: where, as a refusal's paths are written
/// (`body.content[2].attrs.level`), the rule's code, and in words.
pub(crate) struct Issue {
    pub path: String,
    pub code: &'static str,
    pub message: String,
}

// dotted is a JSON Pointer under a name, as a refusal's paths are written.
fn dotted(name: &str, pointer: &str) -> String {
    let mut out = name.to_owned();
    for step in pointer.split('/').skip(1) {
        let step = step.replace("~1", "/").replace("~0", "~");
        if !step.is_empty() && step.bytes().all(|b| b.is_ascii_digit()) {
            out.push_str(&format!("[{step}]"));
        } else {
            out.push('.');
            out.push_str(&step);
        }
    }
    out
}

pub(crate) fn stated(name: &str, problems: Vec<Problem>) -> Vec<Issue> {
    let more = problems.len().saturating_sub(MOST_PROBLEMS);
    let mut issues: Vec<Issue> = problems
        .into_iter()
        .take(MOST_PROBLEMS)
        .map(|problem| {
            let path = dotted(name, &problem.path);
            Issue {
                message: format!("{path} {}", problem.code.words()),
                code: problem.code.as_str(),
                path,
            }
        })
        .collect();
    if let (Some(last), true) = (issues.last_mut(), more > 0) {
        last.message.push_str(&format!(" (and {more} more)"));
    }
    issues
}

/// The rules a field's document breaks.
pub(crate) fn issues(field: &str, value: &Value, spec: &Spec) -> Vec<Issue> {
    stated(field, check(value, spec))
}

/// How an operation's content is written.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum Format {
    Json,
    Markdown,
}

impl Format {
    pub fn of(params: &Value) -> Self {
        match params.get("format").and_then(Value::as_str) {
            Some("markdown") => Format::Markdown,
            _ => Format::Json,
        }
    }
}

/// Why `editDocument` or `annotate` makes no edit: the veto's code and what
/// it says.
#[derive(Debug, PartialEq, Eq)]
pub(crate) struct Refused {
    pub code: &'static str,
    pub message: String,
}

pub(crate) const VETO_NOT_A_DOCUMENT: &str = "not_a_document_field";
pub(crate) const VETO_INVALID_EDIT: &str = "invalid_edit";
pub(crate) const VETO_INVALID_CONTENT: &str = "invalid_content";
pub(crate) const VETO_BLOCK_NOT_FOUND: &str = "block_not_found";
pub(crate) const VETO_TEXT_NOT_FOUND: &str = "text_not_found";
pub(crate) const VETO_TEXT_NOT_UNIQUE: &str = "text_not_unique";
pub(crate) const VETO_QUOTE_CHANGED: &str = "quote_changed";
pub(crate) const VETO_BREAKS_TABLE: &str = "breaks_table";

impl Refused {
    fn new(code: &'static str, message: impl Into<String>) -> Self {
        Refused {
            code,
            message: message.into(),
        }
    }

    /// The refusal said of one of a list of edits.
    pub fn at(mut self, edit: &str) -> Self {
        self.message = format!("{edit}: {}", self.message);
        self
    }
}

impl From<Refusal> for Refused {
    fn from(refusal: Refusal) -> Self {
        match refusal {
            Refusal::NoBlock(id) => Refused::new(
                VETO_BLOCK_NOT_FOUND,
                format!("the document has no block {id}"),
            ),
            Refusal::HoldsNone(id) => Refused::new(
                VETO_INVALID_EDIT,
                format!("block {id} holds no blocks, so nothing goes into it"),
            ),
            Refusal::IntoItself(id) => Refused::new(
                VETO_INVALID_EDIT,
                format!("block {id} cannot move beside or into itself"),
            ),
            Refusal::NoText(text) => Refused::new(
                VETO_TEXT_NOT_FOUND,
                format!("nothing says {}", quoted(&text)),
            ),
            Refusal::ManyTexts(text, count) => Refused::new(
                VETO_TEXT_NOT_UNIQUE,
                format!(
                    "{count} places say {}: name the block, or more of the words around it",
                    quoted(&text)
                ),
            ),
            Refusal::QuoteChanged => Refused::new(
                VETO_QUOTE_CHANGED,
                "the words there are not the ones quoted any more: read the document again",
            ),
            Refusal::BreaksTable(words) => Refused::new(VETO_BREAKS_TABLE, words),
        }
    }
}

// quoted is the words a caller gave, cut to what a message has room for.
fn quoted(text: &str) -> String {
    let mut words: String = text.chars().take(80).collect();
    if words.len() < text.len() {
        words.push('…');
    }
    Value::String(words).to_string()
}

const VERBS: [&str; 7] = [
    "insert",
    "replace",
    "replaceSection",
    "replaceText",
    "delete",
    "move",
    "setDocument",
];

const PLACES: [&str; 4] = ["before", "after", "into", "at"];

type Members = Map<String, Value>;

fn given<'v>(edit: &'v Members, name: &str) -> Option<&'v Value> {
    edit.get(name).filter(|value| !value.is_null())
}

fn text<'v>(edit: &'v Members, name: &str) -> Result<&'v str, Refused> {
    given(edit, name)
        .and_then(Value::as_str)
        .ok_or_else(|| Refused::new(VETO_INVALID_EDIT, format!("{name} is a string")))
}

/// The edits `editDocument`'s parameters state, each checked on its own.
pub(crate) fn edits(params: &Value, spec: &Spec) -> Result<Vec<Edit>, Refused> {
    let format = Format::of(params);
    let listed = params.get("edits").and_then(Value::as_array);
    let listed = listed.map_or(&[][..], Vec::as_slice);
    if listed.is_empty() {
        return Err(Refused::new(VETO_INVALID_EDIT, "edits is empty"));
    }
    let read = |(at, edit): (usize, &Value)| {
        let empty = Members::new();
        let edit = edit.as_object().unwrap_or(&empty);
        edit_of(edit, format, spec).map_err(|refused| refused.at(&format!("edits[{at}]")))
    };
    listed.iter().enumerate().map(read).collect()
}

fn edit_of(edit: &Members, format: Format, spec: &Spec) -> Result<Edit, Refused> {
    let wrong = |message: String| Err(Refused::new(VETO_INVALID_EDIT, message));
    let named: Vec<&str> = VERBS
        .into_iter()
        .filter(|verb| given(edit, verb).is_some())
        .collect();
    let [verb] = named.as_slice() else {
        return wrong(match named.as_slice() {
            [] => format!("it takes one of {}", VERBS.join(", ")),
            many => format!("it takes one of {}, not several", many.join(", ")),
        });
    };
    let takes: &[&str] = match *verb {
        "insert" | "move" => &PLACES,
        "replace" | "replaceSection" => &["with"],
        "replaceText" => &["with", "in"],
        _ => &[],
    };
    for name in PLACES.iter().chain(&["with", "in"]) {
        if given(edit, name).is_some() && !takes.contains(name) {
            return wrong(format!("{verb} takes no {name}"));
        }
    }
    let content = |name: &str| match given(edit, name) {
        Some(value) => content(name, value, format, spec),
        None => Err(Refused::new(
            VETO_INVALID_EDIT,
            format!("{verb} takes {name}"),
        )),
    };
    Ok(match *verb {
        "insert" => Edit::Insert {
            blocks: content("insert")?,
            place: place(edit, verb)?,
        },
        "replace" => Edit::Replace {
            block: text(edit, verb)?.to_owned(),
            with: content("with")?,
        },
        "replaceSection" => Edit::ReplaceSection {
            heading: text(edit, verb)?.to_owned(),
            with: content("with")?,
        },
        "replaceText" => Edit::ReplaceText {
            text: text(edit, verb)?.to_owned(),
            with: text(edit, "with")?.to_owned(),
            block: match given(edit, "in") {
                Some(_) => Some(text(edit, "in")?.to_owned()),
                None => None,
            },
        },
        "delete" => Edit::Delete {
            block: text(edit, verb)?.to_owned(),
        },
        "move" => Edit::Move {
            block: text(edit, verb)?.to_owned(),
            place: place(edit, verb)?,
        },
        _ => Edit::SetDocument {
            blocks: content("setDocument")?,
        },
    })
}

fn place(edit: &Members, verb: &str) -> Result<Place, Refused> {
    let named: Vec<&str> = PLACES
        .into_iter()
        .filter(|name| given(edit, name).is_some())
        .collect();
    let [name] = named.as_slice() else {
        return Err(Refused::new(
            VETO_INVALID_EDIT,
            format!("{verb} takes one of {}", PLACES.join(", ")),
        ));
    };
    let value = text(edit, name)?.to_owned();
    match *name {
        "before" => Ok(Place::Before(value)),
        "after" => Ok(Place::After(value)),
        "into" => Ok(Place::Into(value)),
        _ => match value.as_str() {
            "start" => Ok(Place::Start),
            "end" => Ok(Place::End),
            _ => Err(Refused::new(VETO_INVALID_EDIT, "at is start or end")),
        },
    }
}

// content is the blocks an edit brings: Markdown, or a block, a list of them
// or a whole document in JSON. What a caller states wrong is refused rather
// than left out, or put in a draft others wait on.
fn content(name: &str, value: &Value, format: Format, spec: &Spec) -> Result<Vec<Block>, Refused> {
    if format == Format::Markdown {
        let Some(text) = value.as_str() else {
            return Err(Refused::new(
                VETO_INVALID_CONTENT,
                format!("{name} is Markdown text, for the format is markdown"),
            ));
        };
        return Ok(markdown::parse_blocks(text, spec));
    }
    let is_doc = value.get("type").and_then(Value::as_str) == Some("doc");
    let nodes = match value {
        Value::Array(nodes) => nodes.clone(),
        Value::Object(_) if is_doc => match value.get("content") {
            Some(Value::Array(nodes)) => nodes.clone(),
            None | Some(Value::Null) => Vec::new(),
            Some(_) => {
                return Err(Refused::new(
                    VETO_INVALID_CONTENT,
                    format!("{name}.content is a list of blocks"),
                ))
            }
        },
        Value::Object(_) => vec![value.clone()],
        _ => {
            return Err(Refused::new(
                VETO_INVALID_CONTENT,
                format!(
                    "{name} is a block, a list of blocks or a document, for the format is json"
                ),
            ))
        }
    };
    let kind = |node: &Value| node.get("type").and_then(Value::as_str).map(str::to_owned);
    let first = nodes.first().and_then(kind).unwrap_or_default();
    let alone = nodes
        .iter()
        .all(|node| kind(node).as_deref() == Some(first.as_str()));
    let of = |kind: &str, content: Vec<Value>| json!({ "type": kind, "content": content });
    let list = |kind: &str| Some((of(kind, nodes.clone()), "/content/0/content"));
    // Items alone go into a list, and rows alone into a table, so they are
    // checked in one.
    let around = match first.as_str() {
        _ if !alone => None,
        "listItem" => list("bulletList"),
        "taskItem" => list("taskList"),
        "column" => list("columns"),
        "tableRow" => list("table"),
        "tableCell" => Some((
            of("table", vec![of("tableRow", nodes.clone())]),
            "/content/0/content/0/content",
        )),
        _ => None,
    };
    let (whole, lead) = match around {
        Some((block, lead)) => (of("doc", vec![block]), lead),
        None if is_doc => (value.clone(), ""),
        None => (of("doc", nodes.clone()), "/content"),
    };
    // How many columns there are is the table's to say that they go into.
    let part = alone && matches!(first.as_str(), "tableRow" | "tableCell");
    let problems: Vec<Problem> = check(&whole, spec)
        .into_iter()
        .filter(|problem| !(part && problem.code == Code::BadTable))
        .map(|mut problem| {
            if let Some(rest) = problem.path.strip_prefix(lead) {
                problem.path = rest.to_owned();
            }
            problem
        })
        .collect();
    if !problems.is_empty() {
        let found: Vec<String> = stated(name, problems)
            .into_iter()
            .map(|issue| issue.message)
            .collect();
        return Err(Refused::new(VETO_INVALID_CONTENT, found.join("; ")));
    }
    Ok(Doc::blocks_of_json(&Value::Array(nodes), spec))
}

#[cfg(test)]
mod tests {
    use std::path::PathBuf;

    use superschematic_rules_document::derive;

    use super::*;

    // The cases every language's checker and the database's triggers answer
    // the same (#1348). The files are another package's; a checkout without
    // them runs the document crate's own cases alone.
    fn cases(name: &str) -> Vec<Value> {
        let file = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
            .join("../../../schema/testdata/richtext")
            .join(name);
        let Ok(text) = std::fs::read_to_string(&file) else {
            eprintln!("{} is not in this checkout", file.display());
            return Vec::new();
        };
        serde_json::from_str(&text).expect("the file is a list of cases")
    }

    #[test]
    fn every_shared_case_of_the_checker_answers_as_the_others_do() {
        for case in cases("validate.json") {
            let spec = Spec::of_schema(&case["spec"], ajv::valid);
            let problems: Value = check(&case["value"], &spec)
                .into_iter()
                .map(|problem| json!({ "path": problem.path, "code": problem.code.as_str() }))
                .collect();
            assert_eq!(problems, case["problems"], "{}", case["name"]);
        }
    }

    #[test]
    fn every_shared_case_of_the_text_and_the_references_answers_as_the_others_do() {
        for case in cases("derive.json") {
            let spec = Spec::of_schema(&case["spec"], ajv::valid);
            let doc = Doc::of_json(&case["doc"], &spec);
            assert_eq!(json!(derive::text(&doc)), case["text"], "{}", case["name"]);
            let refs: Value = derive::references(&doc, &spec)
                .into_iter()
                .map(|(table, key)| json!({ "table": table, "key": key }))
                .collect();
            assert_eq!(refs, case["refs"], "{}", case["name"]);
        }
    }

    fn standard() -> Spec {
        Spec::standard(ajv::valid)
    }

    fn refused(params: Value) -> (&'static str, String) {
        let refused = edits(&params, &standard()).expect_err("it is refused");
        (refused.code, refused.message)
    }

    #[test]
    fn an_edit_states_one_verb_and_what_the_verb_takes() {
        let para = json!({ "type": "paragraph" });
        for (edit, says) in [
            (json!({}), "edits[0]: it takes one of insert"),
            (
                json!({ "delete": "a", "move": "b" }),
                "edits[0]: it takes one of delete, move, not several",
            ),
            (
                json!({ "delete": "a", "with": para }),
                "edits[0]: delete takes no with",
            ),
            (
                json!({ "insert": para }),
                "edits[0]: insert takes one of before",
            ),
            (
                json!({ "insert": para, "at": "end", "after": "x" }),
                "edits[0]: insert takes one of before",
            ),
            (
                json!({ "insert": para, "at": "middle" }),
                "edits[0]: at is start or end",
            ),
            (json!({ "replace": "a" }), "edits[0]: replace takes with"),
            (
                json!({ "replaceText": "a", "with": para }),
                "edits[0]: with is a string",
            ),
        ] {
            let (code, message) = refused(json!({ "edits": [edit] }));
            assert_eq!(code, VETO_INVALID_EDIT);
            assert!(message.starts_with(says), "{message}");
        }
    }

    #[test]
    fn content_a_document_may_not_hold_is_refused_where_it_stands() {
        let wrong =
            json!([{ "type": "paragraph" }, { "type": "heading", "attrs": { "level": 9 } }]);
        let (code, message) = refused(json!({ "edits": [{ "insert": wrong, "at": "end" }] }));
        assert_eq!(code, VETO_INVALID_CONTENT);
        assert!(
            message.starts_with("edits[0]: insert[1].attrs.level "),
            "{message}"
        );
        // Items are what goes into a list.
        let item = json!({ "type": "listItem", "content": [{ "type": "paragraph" }] });
        let into = json!({ "edits": [{ "insert": item, "into": "1@2" }] });
        assert_eq!(edits(&into, &standard()).expect("an edit").len(), 1);
        let (_, message) =
            refused(json!({ "format": "markdown", "edits": [{ "insert": 1, "at": "end" }] }));
        assert_eq!(
            message,
            "edits[0]: insert is Markdown text, for the format is markdown"
        );
    }
}
