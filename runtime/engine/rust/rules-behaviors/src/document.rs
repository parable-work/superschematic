//! A RichText field's document and its text form (#1348), for a caller with
//! no draft to read: a script that fills a field from a Markdown column, an
//! export, an import. The converter is the one `Collaborative`'s
//! `readDocument` and `editDocument` use, `superschematic-rules-document`'s.
//!
//! A field is named by its JSON Schema, the one the build writes with the
//! keyword `x-rich-text`, which lists the field's own blocks. A generated
//! Rust types crate has it as `validators::PAGE_BODY_RICH_TEXT.schema()`.
//! Without one the field takes the standard blocks alone.
//!
//! ```
//! use superschematic_rules_behaviors::document;
//!
//! let body = document::from_markdown("# Plan\n\n- one\n", None);
//! assert_eq!(body["content"][0]["type"], "heading");
//! assert_eq!(document::to_markdown(&body, None, false).unwrap(), "# Plan\n\n- one\n");
//! ```

use std::fmt;

use serde_json::{json, Value};
use superschematic_rules_document::{check, markdown, Doc, Spec};

pub use superschematic_rules_document::{Code, Problem};

use crate::ajv;

/// The most problems of one document an error lists, as the generated
/// validators list them.
const MOST_PROBLEMS: usize = 20;

/// A value that is no document of the field, and every reason.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct NotADocument {
    pub problems: Vec<Problem>,
}

impl fmt::Display for NotADocument {
    /// The problems in the words of the generated validators: each its path
    /// and code, and past the first twenty how many are left.
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("the value is no document of the field: ")?;
        for (index, problem) in self.problems.iter().take(MOST_PROBLEMS).enumerate() {
            if index > 0 {
                f.write_str("; ")?;
            }
            if !problem.path.is_empty() {
                write!(f, "{}: ", problem.path)?;
            }
            f.write_str(problem.code.as_str())?;
        }
        match self.problems.len().saturating_sub(MOST_PROBLEMS) {
            0 => Ok(()),
            more => write!(f, "; and {more} more"),
        }
    }
}

impl std::error::Error for NotADocument {}

fn spec_of(schema: Option<&Value>) -> Spec {
    schema.map_or_else(
        || Spec::standard(ajv::valid),
        |schema| Spec::of_schema(schema, ajv::valid),
    )
}

/// Reads a document from Markdown and the tags of the text form. It never
/// fails: what is no Markdown and no tag is the text it is.
///
/// What it reads may still be more than a field takes, as any write says: a
/// text nested past 32 blocks or of more than 20000 nodes, a tag of a
/// project's block that lacks an attribute the block must have, or one id
/// given to two blocks.
pub fn from_markdown(text: &str, schema: Option<&Value>) -> Value {
    markdown::parse(text, &spec_of(schema)).to_json()
}

/// Writes a document as Markdown, with each block's id in a comment before
/// it when `ids` says so. A value that is no document of the field is
/// refused, and so is null, which an optional field holds in place of one.
pub fn to_markdown(
    document: &Value,
    schema: Option<&Value>,
    ids: bool,
) -> Result<String, NotADocument> {
    let mut spec = spec_of(schema);
    spec.required = true;
    let problems = check(document, &spec);
    if !problems.is_empty() {
        return Err(NotADocument { problems });
    }
    Ok(markdown::render(&Doc::of_json(document, &spec), ids, &spec))
}

/// The two conversions as the ABI's `document` operation has them:
/// `{"markdown", "spec"?}` to `{"document"}`, and `{"document", "spec"?,
/// "ids"?}` to `{"markdown"}`, or the reason the input is refused.
pub fn convert_json(input: &Value) -> Result<Value, String> {
    let schema = match input.get("spec") {
        None | Some(Value::Null) => None,
        Some(schema) if schema.is_object() => Some(schema),
        Some(_) => return Err("spec is a RichText field's JSON Schema, an object".to_owned()),
    };
    let ids = match input.get("ids") {
        None | Some(Value::Null) => false,
        Some(Value::Bool(ids)) => *ids,
        Some(_) => return Err("ids is true or false".to_owned()),
    };
    match (input.get("markdown"), input.get("document")) {
        (Some(Value::String(text)), None) => Ok(json!({ "document": from_markdown(text, schema) })),
        (Some(_), None) => Err("markdown is a text".to_owned()),
        (None, Some(document)) => to_markdown(document, schema, ids)
            .map(|text| json!({ "markdown": text }))
            .map_err(|refused| refused.to_string()),
        _ => Err("takes a markdown to read or a document to write, one of the two".to_owned()),
    }
}
