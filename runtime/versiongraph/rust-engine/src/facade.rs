//! What a generated typed facade shares: typed values to canonical rows and
//! back, by a column-to-field map the generator writes per kind.
//!
//! A typed value serializes, through serde, to the schema runtime's JSON
//! keyed by field name. A canonical row is keyed by column name. The
//! generator knows which field each column holds, and whether the field is a
//! to-one relation, whose column holds the target's key.
//!
//! An operation that takes ids and no rows, as arrange and an entity's
//! history do, takes its kind and each id through [`text`], and a patch
//! operation the engine returns is typed through [`parse`]. An order key is
//! a string as it stands, so `order_keys` needs nothing here.
//!
//! A write's time needs nothing here either (#1043): a facade whose graph
//! has an import permission gives it to the engine it builds
//! ([`Engine::with_import_permission`]), and its save, commit and merge hand
//! the engine the time and the permissions they were given, as text
//! ([`Engine::save_with`] with a [`crate::SaveOptions`], and
//! [`crate::CommitOptions`]).
//!
//! A conflict names its unit by column, and a typed facade reports it by
//! field, as an edit and a tree's row name it: [`conflict_by_field`] renames
//! a conflict the engine returned, and [`resolution_by_column`] a resolution
//! the facade was given, which may name its unit either way.

use serde::de::DeserializeOwned;
use serde::Serialize;
use serde_json::{Map, Value};

use crate::{Conflict, Engine, Error, Resolution};

/// The member of a to-one relation's value that holds the target's key.
const RELATION_KEY: &str = "id";

/// One column of a kind's rows and the field of the typed value that holds
/// it.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Column {
    /// The column's name.
    pub column: &'static str,
    /// The field's name in the typed value's JSON.
    pub field: &'static str,
    /// Whether the field is a to-one relation: the column holds the target's
    /// key, the `id` of the field's value.
    pub relation: bool,
}

impl Column {
    /// A column that holds a field's value.
    pub const fn field(column: &'static str, field: &'static str) -> Self {
        Column {
            column,
            field,
            relation: false,
        }
    }

    /// A column that holds the key of a to-one relation's target.
    pub const fn relation(column: &'static str, field: &'static str) -> Self {
        Column {
            column,
            field,
            relation: true,
        }
    }
}

fn invalid(what: &str, error: serde_json::Error) -> Error {
    Error::Invalid(format!("{what}: {error}"))
}

/// The canonical row of a typed value of `kind`: each of `columns` from its
/// field, `null` where the value leaves the field out, checked and
/// normalized by the kind's value classes. A row whose entity key is `null`
/// is a new entity.
pub fn row<T: Serialize>(
    engine: &Engine,
    kind: &str,
    value: &T,
    columns: &[Column],
) -> Result<Value, Error> {
    let value = serde_json::to_value(value).map_err(|e| invalid(kind, e))?;
    let mut row = Map::new();
    for c in columns {
        let field = value.get(c.field).unwrap_or(&Value::Null);
        let held = if c.relation {
            field.get(RELATION_KEY).unwrap_or(&Value::Null)
        } else {
            field
        };
        row.insert(c.column.to_owned(), held.clone());
    }
    engine.canonical_row(kind, &Value::Object(row))
}

/// The typed value of a canonical row: each of `columns` the row has, into
/// its field. A relation's column is left out, since its target is not in
/// the row.
pub fn value<T: DeserializeOwned>(kind: &str, row: &Value, columns: &[Column]) -> Result<T, Error> {
    let mut fields = Map::new();
    for c in columns.iter().filter(|c| !c.relation) {
        if let Some(held) = row.get(c.column) {
            fields.insert(c.field.to_owned(), held.clone());
        }
    }
    serde_json::from_value(Value::Object(fields)).map_err(|e| invalid(kind, e))
}

/// A typed value of the string the engine returned: an entity kind, a patch
/// operation or an id, through its serde form.
pub fn parse<T: DeserializeOwned>(what: &str, text: &str) -> Result<T, Error> {
    serde_json::from_value(Value::String(text.to_owned())).map_err(|e| invalid(what, e))
}

/// The string the engine takes of a typed value: an entity kind or an id,
/// through its serde form.
pub fn text<T: Serialize>(what: &str, value: &T) -> Result<String, Error> {
    match serde_json::to_value(value).map_err(|e| invalid(what, e))? {
        Value::String(text) => Ok(text),
        other => Err(Error::Invalid(format!("{what}: {other} is not a string"))),
    }
}

/// A unit path's first reference token, unescaped as RFC 6901 escapes it,
/// and the rest of the path; both empty for the whole entity (`""`).
fn split_path(path: &str) -> (String, &str) {
    let Some(tokens) = path.strip_prefix('/') else {
        return (String::new(), "");
    };
    let (token, rest) = match tokens.find('/') {
        Some(end) => tokens.split_at(end),
        None => (tokens, ""),
    };
    (token.replace("~1", "/").replace("~0", "~"), rest)
}

/// The unit path of a first reference token and the rest of a path.
fn join_path(token: &str, rest: &str) -> String {
    format!("/{}{rest}", token.replace('~', "~0").replace('/', "~1"))
}

/// The column of `columns` a typed value names `name`: by its field, else by
/// the column's own name.
fn named<'a>(columns: &'a [Column], name: &str) -> Option<&'a Column> {
    columns
        .iter()
        .find(|c| c.field == name)
        .or_else(|| columns.iter().find(|c| c.column == name))
}

/// An object of a kind's columns keyed by field, as a typed value's JSON
/// is: a to-one relation as the object that holds its key. A member that is
/// no column of the kind keeps its name, and a value that is no object is
/// returned as it is. A number keeps its digits.
fn fields_of(value: Value, columns: &[Column]) -> Value {
    let Value::Object(members) = value else {
        return value;
    };
    let mut out = Map::new();
    for (name, member) in members {
        match columns.iter().find(|c| c.column == name) {
            None => out.insert(name, member),
            Some(c) if c.relation && !member.is_null() => {
                let mut target = Map::new();
                target.insert(RELATION_KEY.to_owned(), member);
                out.insert(c.field.to_owned(), Value::Object(target))
            }
            Some(c) => out.insert(c.field.to_owned(), member),
        };
    }
    Value::Object(out)
}

/// [`fields_of`]'s inverse: an object keyed by field, or by column already,
/// keyed by column, a to-one relation as its target's key.
fn columns_of(value: Value, columns: &[Column]) -> Value {
    let Value::Object(members) = value else {
        return value;
    };
    let mut out = Map::new();
    for (name, mut member) in members {
        match named(columns, &name) {
            None => out.insert(name, member),
            Some(c) if c.relation && member.is_object() => {
                let key = member
                    .get_mut(RELATION_KEY)
                    .map_or(Value::Null, Value::take);
                out.insert(c.column.to_owned(), key)
            }
            Some(c) => out.insert(c.column.to_owned(), member),
        };
    }
    Value::Object(out)
}

/// A conflict the engine returned, named by field as a typed value is,
/// given every column of its kind: its path's column (`/content_hash`
/// reads `/contentHash`), the columns it lists, which are fields then, and
/// the members of a group's value and of a whole entity's row. A unit under
/// a column (a key of a keyed column, say) keeps its own names, and so does
/// the name of a group.
pub fn conflict_by_field(mut conflict: Conflict, columns: &[Column]) -> Conflict {
    let (token, rest) = split_path(&conflict.path);
    match columns.iter().find(|c| c.column == token) {
        Some(c) => conflict.path = join_path(c.field, rest),
        // The whole entity (""), or a group: each value is an object of
        // columns.
        None => {
            for side in [&mut conflict.base, &mut conflict.ours, &mut conflict.theirs] {
                *side = side.take().map(|value| fields_of(value, columns));
            }
        }
    }
    if let Some(names) = &mut conflict.columns {
        for name in names {
            if let Some(c) = columns.iter().find(|c| c.column == *name) {
                *name = c.field.to_owned();
            }
        }
    }
    conflict
}

/// The resolution the engine takes for one a typed facade was given, given
/// every column of its kind: its path's field as the column that holds it,
/// and a group's value keyed by column. A path that names a column already,
/// as the engine's conflicts do, is kept, and so is the whole entity's
/// (`""`).
pub fn resolution_by_column(mut resolution: Resolution, columns: &[Column]) -> Resolution {
    let (token, rest) = split_path(&resolution.path);
    if let Some(c) = named(columns, &token) {
        resolution.path = join_path(c.column, rest);
    } else if !resolution.path.is_empty() {
        resolution.value = resolution
            .value
            .take()
            .map(|value| columns_of(value, columns));
    }
    resolution
}

#[cfg(test)]
mod tests {
    use std::sync::Arc;

    use async_trait::async_trait;
    use serde::Deserialize;
    use serde_json::json;

    use super::*;
    use crate::storage::{Storage, Tx};
    use crate::Options;

    struct NoStorage;

    #[async_trait]
    impl Storage for NoStorage {
        async fn begin(&self) -> Result<Box<dyn Tx + '_>, Error> {
            Err(Error::Invalid("no storage".to_owned()))
        }
    }

    fn engine() -> Engine {
        let path = concat!(
            env!("CARGO_MANIFEST_DIR"),
            "/../testdata/fixture/recipe.json"
        );
        let descriptor = std::fs::read_to_string(path).expect("read the fixture");
        Engine::new(&descriptor, Arc::new(NoStorage), Options::default()).expect("an engine")
    }

    const NOTE: &[Column] = &[
        Column::field("id", "id"),
        Column::relation("recipe_id", "recipe"),
        Column::field("reply_to", "replyTo"),
        Column::field("body", "body"),
        Column::field("entity_key", "entityKey"),
    ];

    #[derive(Debug, PartialEq, Serialize, Deserialize)]
    struct Note {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        id: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        recipe: Option<Value>,
        #[serde(rename = "replyTo", default, skip_serializing_if = "Option::is_none")]
        reply_to: Option<String>,
        body: String,
        #[serde(rename = "entityKey", default, skip_serializing_if = "Option::is_none")]
        entity_key: Option<String>,
    }

    /// A typed value's row takes each column from its field, a relation's
    /// column from its target's id, and null for a field the value leaves
    /// out; the kind's classes normalize it.
    #[test]
    fn a_row_takes_each_column_from_its_field() {
        let note = Note {
            id: None,
            recipe: Some(json!({"id": "00000000-0000-0000-0000-00000000000a", "title": "Bread"})),
            reply_to: None,
            body: "Knead longer".to_owned(),
            entity_key: Some("00000000-0000-0000-0000-000000000001".to_owned()),
        };
        let row = row(&engine(), "note", &note, NOTE).expect("a row");
        assert_eq!(
            row,
            json!({"id": null, "recipe_id": "A", "reply_to": null, "body": "Knead longer", "entity_key": "1"})
        );
        let refused = super::row(
            &engine(),
            "note",
            &note,
            &[Column::field("nowhere", "body")],
        );
        assert!(refused.is_err(), "a column the kind lacks: {refused:?}");
    }

    /// A canonical row reads back into the typed value, leaving out a
    /// relation's column, whose target the row does not hold.
    #[test]
    fn a_value_reads_each_field_but_a_relation_from_its_column() {
        let row = json!({"id": "B", "recipe_id": "A", "reply_to": null, "body": "Knead", "entity_key": "1", "_version": 2});
        let note: Note = value("note", &row, NOTE).expect("a note");
        assert_eq!(
            note,
            Note {
                id: Some("B".to_owned()),
                recipe: None,
                reply_to: None,
                body: "Knead".to_owned(),
                entity_key: Some("1".to_owned()),
            }
        );
    }

    /// Every column of a kind with a relation, a field whose column has
    /// another name, and a column whose name needs escaping in a path.
    const TASTING: &[Column] = &[
        Column::field("id", "id"),
        Column::relation("recipe_id", "recipe"),
        Column::field("content_hash", "contentHash"),
        Column::field("score", "score"),
        Column::field("a/b~c", "odd/field~name"),
        Column::field("entity_key", "entityKey"),
    ];

    /// JSON text as a value, each number as its digits.
    fn exact(text: &str) -> Value {
        serde_json::from_str(text).expect("JSON")
    }

    fn conflict(path: &str, sides: Value, columns: Option<&[&str]>) -> Conflict {
        Conflict {
            kind: "tasting".to_owned(),
            entity_key: "1".to_owned(),
            path: path.to_owned(),
            base: sides.get("base").cloned(),
            ours: sides.get("ours").cloned(),
            theirs: sides.get("theirs").cloned(),
            columns: columns.map(|names| names.iter().map(|&name| name.to_owned()).collect()),
            ours_author: Some(json!("A")),
            theirs_author: None,
        }
    }

    /// A conflict's path names its column's field, an entry under a column
    /// keeps its own names, and a column's value is left as it is.
    #[test]
    fn a_conflict_names_its_column_by_field() {
        let sides = json!({"base": {"content_hash": 1}, "ours": "x", "theirs": null});
        let named = conflict_by_field(conflict("/content_hash", sides.clone(), None), TASTING);
        assert_eq!(named.path, "/contentHash");
        assert_eq!(
            (named.base, named.ours, named.theirs),
            (
                Some(json!({"content_hash": 1})),
                Some(json!("x")),
                Some(Value::Null)
            )
        );
        assert_eq!(named.columns, None);
        assert_eq!(named.ours_author, Some(json!("A")));
        let entry = conflict_by_field(conflict("/content_hash/a~1b/score", sides, None), TASTING);
        assert_eq!(entry.path, "/contentHash/a~1b/score");
        let escaped = conflict_by_field(conflict("/a~1b~0c", json!({}), None), TASTING);
        assert_eq!(escaped.path, "/odd~1field~0name");
    }

    /// A group's values and a whole entity's rows are keyed by field, a
    /// relation as the object that holds its key, with each number's digits
    /// as written; the columns a conflict lists are fields; and a group's
    /// name is kept.
    #[test]
    fn a_group_and_a_whole_entity_are_keyed_by_field() {
        let wide: Value = serde_json::from_str(
            r#"{"content_hash": 123456789012345678901234567890, "score": 4.50, "recipe_id": "A", "_version": 2}"#,
        )
        .expect("a row");
        let whole = conflict_by_field(
            conflict(
                "",
                json!({"ours": wide, "theirs": {"recipe_id": null}}),
                Some(&["content_hash", "score"]),
            ),
            TASTING,
        );
        assert_eq!(whole.path, "");
        assert_eq!(whole.base, None);
        // Compared as values, whose numbers are their digits, since a
        // map's order is not the engine's to rely on.
        assert_eq!(
            whole.ours,
            Some(exact(
                r#"{"_version":2,"contentHash":123456789012345678901234567890,"recipe":{"id":"A"},"score":4.50}"#
            ))
        );
        assert_eq!(whole.theirs, Some(json!({"recipe": null})));
        assert_eq!(
            whole.columns,
            Some(vec!["contentHash".to_owned(), "score".to_owned()])
        );
        let group = conflict_by_field(
            conflict(
                "/rating",
                json!({"base": {"content_hash": "h", "score": 1}}),
                Some(&["content_hash"]),
            ),
            TASTING,
        );
        assert_eq!(group.path, "/rating");
        assert_eq!(group.base, Some(json!({"contentHash": "h", "score": 1})));
        assert_eq!(group.columns, Some(vec!["contentHash".to_owned()]));
    }

    /// A resolution's path is read by field, else by column, and a group's
    /// value is keyed by column either way; the whole entity's is kept.
    #[test]
    fn a_resolution_names_its_unit_by_field_or_by_column() {
        let resolution = |path: &str, value: Option<Value>| Resolution {
            kind: "tasting".to_owned(),
            entity_key: "1".to_owned(),
            path: path.to_owned(),
            take: None,
            value,
        };
        let by_field = resolution_by_column(
            resolution("/contentHash/a", Some(json!({"contentHash": 1}))),
            TASTING,
        );
        assert_eq!(by_field.path, "/content_hash/a");
        assert_eq!(by_field.value, Some(json!({"contentHash": 1})));
        let by_column = resolution_by_column(resolution("/content_hash", None), TASTING);
        assert_eq!(by_column.path, "/content_hash");
        let escaped = resolution_by_column(resolution("/odd~1field~0name", None), TASTING);
        assert_eq!(escaped.path, "/a~1b~0c");
        let wide: Value = serde_json::from_str(
            r#"{"contentHash": 123456789012345678901234567890, "score": 5, "recipe": {"id": "A"}, "other": 1}"#,
        )
        .expect("a value");
        let group = resolution_by_column(resolution("/rating", Some(wide)), TASTING);
        assert_eq!(group.path, "/rating");
        assert_eq!(
            group.value,
            Some(exact(
                r#"{"content_hash":123456789012345678901234567890,"other":1,"recipe_id":"A","score":5}"#
            ))
        );
        let mixed = resolution_by_column(
            resolution(
                "/rating",
                Some(json!({"content_hash": "h", "recipe": null})),
            ),
            TASTING,
        );
        assert_eq!(
            mixed.value,
            Some(json!({"content_hash": "h", "recipe_id": null}))
        );
        let scalar = resolution_by_column(resolution("/rating", Some(json!(3))), TASTING);
        assert_eq!(scalar.value, Some(json!(3)));
        let whole = resolution_by_column(resolution("", Some(json!({"contentHash": 1}))), TASTING);
        assert_eq!(
            (whole.path.as_str(), whole.value),
            ("", Some(json!({"contentHash": 1})))
        );
    }

    #[test]
    fn strings_parse_and_print_through_serde() {
        #[derive(Debug, PartialEq, Serialize, Deserialize)]
        enum Kind {
            #[serde(rename = "step")]
            Step,
        }
        assert_eq!(parse::<Kind>("kind", "step").expect("a kind"), Kind::Step);
        assert!(parse::<Kind>("kind", "stop").is_err());
        assert_eq!(text("kind", &Kind::Step).expect("a string"), "step");
        assert!(text("kind", &1).is_err());
    }
}
