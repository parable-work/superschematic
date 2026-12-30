//! The blocks, inline atoms and marks a document is made of (#1348), and the
//! rule each attribute is held to. The checker, the reader of a draft's tree
//! and the Markdown converter all ask here, so a block is described once.

use serde_json::{Map, Value};

/// The version a document of this vocabulary carries.
pub const VERSION: i64 = 1;
/// How many blocks deep a document may nest.
pub const MAX_DEPTH: usize = 32;
/// How many nodes a document may hold, its text nodes among them.
pub const MAX_NODES: usize = 20_000;
/// The longest a block's id, or a comment's thread, may be.
pub const MAX_ID: usize = 64;
/// How many columns a table may have. A reader shows a cell for each row and
/// column of a table, there or not, so this bounds what a small draft reads
/// as.
pub const MAX_COLUMNS: usize = 64;

/// The character an inline atom takes in a block's text.
pub const ATOM: char = '\u{FFFC}';

/// Whether a database can hold a text: Postgres has no NUL.
pub fn storable(text: &str) -> bool {
    !text.contains('\0')
}

/// Whether a database can hold every text of an attribute's value.
fn storable_value(value: &Value) -> bool {
    match value {
        Value::String(text) => storable(text),
        Value::Array(items) => items.iter().all(storable_value),
        Value::Object(members) => members.values().all(storable_value),
        _ => true,
    }
}

/// Whether a block's text shows a character: not the atoms' own, which is no
/// text, nor one no database holds. A draft keeps what a client wrote of
/// either, and no reader shows it.
pub fn shows(c: char) -> bool {
    c != ATOM && c != '\0'
}

/// What a block's content is.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Holds {
    /// Text, atoms and marks.
    Inline,
    /// Text that takes no mark but `comment`, and no atom: a code block's.
    Code,
    /// Any block but a list's item, a column and a part of a table.
    Blocks,
    /// The items of one kind: a list's, or the columns side by side.
    Items(&'static str),
    /// A table's columns, and then its rows.
    Table,
    /// A row's cells, one for each column of its table.
    Cells,
    /// Nothing.
    Nothing,
}

impl Holds {
    /// Whether a block of it is a text block.
    pub fn text(self) -> bool {
        matches!(self, Holds::Inline | Holds::Code)
    }

    /// Whether a block of it holds other blocks. A table and a row do not:
    /// each takes its own parts alone.
    pub fn blocks(self) -> bool {
        matches!(self, Holds::Blocks | Holds::Items(_))
    }
}

/// The rule of a standard attribute's value. Lengths count Unicode code
/// points.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Rule {
    /// A string of at most so many.
    Text(usize),
    /// A string of one to so many.
    Name(usize),
    /// Any whole number.
    Whole,
    /// A whole number between two.
    Between(i64, i64),
    /// True or false.
    Flag,
    /// An image's address.
    Src,
    /// A link's address.
    Href,
    /// One of a few words.
    OneOf(&'static [&'static str]),
}

/// One attribute of a standard block, atom or mark.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Attr {
    pub name: &'static str,
    pub rule: Rule,
    pub required: bool,
}

const fn attr(name: &'static str, rule: Rule) -> Attr {
    Attr {
        name,
        rule,
        required: false,
    }
}

const fn needed(name: &'static str, rule: Rule) -> Attr {
    Attr {
        name,
        rule,
        required: true,
    }
}

/// A standard block, by the name Tiptap gives it.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Standard {
    pub name: &'static str,
    pub holds: Holds,
    pub attrs: &'static [Attr],
}

/// The standard blocks.
pub const BLOCKS: [Standard; 20] = [
    Standard {
        name: "paragraph",
        holds: Holds::Inline,
        attrs: &[],
    },
    Standard {
        name: "heading",
        holds: Holds::Inline,
        attrs: &[attr("level", Rule::Between(1, 6))],
    },
    Standard {
        name: "codeBlock",
        holds: Holds::Code,
        attrs: &[attr("language", Rule::Text(64))],
    },
    Standard {
        name: "blockquote",
        holds: Holds::Blocks,
        attrs: &[],
    },
    Standard {
        name: "callout",
        holds: Holds::Blocks,
        attrs: &[attr("icon", Rule::Text(64))],
    },
    Standard {
        name: "toggle",
        holds: Holds::Blocks,
        attrs: &[attr("open", Rule::Flag)],
    },
    Standard {
        name: "bulletList",
        holds: Holds::Items("listItem"),
        attrs: &[],
    },
    Standard {
        name: "orderedList",
        holds: Holds::Items("listItem"),
        attrs: &[attr("start", Rule::Whole)],
    },
    Standard {
        name: "taskList",
        holds: Holds::Items("taskItem"),
        attrs: &[],
    },
    Standard {
        name: "listItem",
        holds: Holds::Blocks,
        attrs: &[],
    },
    Standard {
        name: "taskItem",
        holds: Holds::Blocks,
        attrs: &[attr("checked", Rule::Flag)],
    },
    Standard {
        name: "horizontalRule",
        holds: Holds::Nothing,
        attrs: &[],
    },
    Standard {
        name: "image",
        holds: Holds::Nothing,
        attrs: &[
            attr("src", Rule::Src),
            attr("attachment", Rule::Name(255)),
            attr("alt", Rule::Text(1000)),
            attr("title", Rule::Text(1000)),
        ],
    },
    Standard {
        name: "file",
        holds: Holds::Nothing,
        attrs: &[
            needed("attachment", Rule::Name(255)),
            attr("name", Rule::Text(255)),
        ],
    },
    // Blocks side by side. A column's width is its share beside the others'.
    Standard {
        name: "columns",
        holds: Holds::Items("column"),
        attrs: &[],
    },
    Standard {
        name: "column",
        holds: Holds::Blocks,
        attrs: &[attr("width", Rule::Between(1, 100))],
    },
    // A cell is of the column at its place in its row.
    Standard {
        name: "table",
        holds: Holds::Table,
        attrs: &[
            attr("headerRow", Rule::Flag),
            attr("headerColumn", Rule::Flag),
        ],
    },
    Standard {
        name: "tableColumn",
        holds: Holds::Nothing,
        attrs: &[
            attr("align", Rule::OneOf(&["left", "center", "right"])),
            attr("width", Rule::Between(1, 10_000)),
        ],
    },
    Standard {
        name: "tableRow",
        holds: Holds::Cells,
        attrs: &[],
    },
    Standard {
        name: "tableCell",
        holds: Holds::Inline,
        attrs: &[],
    },
];

const REFERENCE: [Attr; 2] = [
    needed("table", Rule::Name(255)),
    needed("key", Rule::Name(255)),
];

const LINK: [Attr; 2] = [needed("href", Rule::Href), attr("title", Rule::Text(1000))];
const COMMENT: [Attr; 1] = [needed("thread", Rule::Name(MAX_ID))];

/// The attributes of an inline atom; `None` for a type that is none.
pub fn atom_attrs(name: &str) -> Option<&'static [Attr]> {
    match name {
        "hardBreak" => Some(&[]),
        "mention" => Some(&REFERENCE),
        _ => None,
    }
}

/// The attributes of a mark; `None` for a type that is none.
pub fn mark_attrs(name: &str) -> Option<&'static [Attr]> {
    match name {
        "bold" | "italic" | "underline" | "strike" | "code" => Some(&[]),
        "link" => Some(&LINK),
        "rowLink" => Some(&REFERENCE),
        "comment" => Some(&COMMENT),
        _ => None,
    }
}

/// Whether a block is an item of a list, or a column among columns, which
/// stands nowhere else.
pub fn is_item(name: &str) -> bool {
    matches!(name, "listItem" | "taskItem" | "column")
}

/// Whether a block is a part of a table, which stands nowhere else.
pub fn is_part(name: &str) -> bool {
    matches!(name, "tableColumn" | "tableRow" | "tableCell")
}

/// The value an absent standard attribute counts as.
pub fn default_of(block: &str, name: &str) -> Option<Value> {
    match (block, name) {
        ("heading", "level") | ("orderedList", "start") => Some(Value::from(1)),
        ("taskItem", "checked") | ("table", "headerRow" | "headerColumn") => {
            Some(Value::Bool(false))
        }
        _ => None,
    }
}

impl Rule {
    /// Whether a value keeps the rule.
    pub fn accepts(self, value: &Value) -> bool {
        let long = |max: usize| {
            value
                .as_str()
                .is_some_and(|text| storable(text) && text.chars().nth(max).is_none())
        };
        match self {
            Rule::Text(max) => long(max),
            Rule::Name(max) => value.as_str() != Some("") && long(max),
            Rule::Whole => whole(value).is_some(),
            Rule::Between(low, high) => whole(value).is_some_and(|n| (low..=high).contains(&n)),
            Rule::Flag => value.is_boolean(),
            Rule::Src => value.as_str().is_some_and(|text| allowed_url(text, false)),
            Rule::Href => value.as_str().is_some_and(|text| allowed_url(text, true)),
            Rule::OneOf(words) => value.as_str().is_some_and(|text| words.contains(&text)),
        }
    }
}

/// A number that is whole, however it is written (`2`, `2.0`, `2e0`), and no
/// larger than every language reads exactly.
pub fn whole(value: &Value) -> Option<i64> {
    const MOST: f64 = 9_007_199_254_740_991.0;
    let float = value.as_f64()?;
    (float.fract() == 0.0 && float.abs() <= MOST).then_some(float as i64)
}

/// Whether an address may stand in a document: http and https, and a path
/// from the site's root; for a link, mailto and a fragment too. The scheme is
/// read as a browser reads it, past control characters and in any case, so
/// `java\nscript:` is no path to a script. A path starts with one slash: two,
/// or a slash and a backslash, name another host. None holds a NUL.
pub fn allowed_url(text: &str, link: bool) -> bool {
    if !storable(text) {
        return false;
    }
    let cleaned: String = text.chars().filter(|c| !c.is_ascii_control()).collect();
    let cleaned = cleaned.trim_matches(' ');
    if let Some(rest) = cleaned.strip_prefix('/') {
        return !rest.starts_with(['/', '\\']);
    }
    if cleaned.starts_with('#') {
        return link;
    }
    let Some((scheme, rest)) = cleaned.split_once(':') else {
        return false;
    };
    if rest.is_empty() {
        return false;
    }
    match scheme.to_ascii_lowercase().as_str() {
        "http" | "https" => true,
        "mailto" => link,
        _ => false,
    }
}

/// Checks a value against a JSON Schema: whether it holds. The rules core
/// gives its own validator, so a project's block is held to its fields as the
/// core holds any value to a schema.
pub type SchemaCheck = fn(&Value, &Value) -> bool;

/// A project's block (`@block`), as `x-rich-text` states it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Custom {
    pub name: String,
    pub holds: Holds,
    /// The JSON Schema of its attributes, an object's.
    pub attrs: Value,
    /// The attributes that hold a row's key, each with the row's table.
    pub refs: Vec<(String, String)>,
}

/// What a field's document may hold beyond the standard blocks.
#[derive(Clone, Debug)]
pub struct Spec {
    pub blocks: Vec<Custom>,
    /// Whether the field always has a document.
    pub required: bool,
    check: SchemaCheck,
}

impl PartialEq for Spec {
    fn eq(&self, other: &Self) -> bool {
        self.blocks == other.blocks && self.required == other.required
    }
}

impl Eq for Spec {}

/// One attribute's rule, standard or a project's.
#[derive(Clone, Copy, Debug)]
pub enum AttrRule<'s> {
    Standard(Attr),
    Custom { schema: &'s Value, required: bool },
}

impl AttrRule<'_> {
    /// Whether a block without the attribute is wrong.
    pub fn required(&self) -> bool {
        match self {
            AttrRule::Standard(attr) => attr.required,
            AttrRule::Custom { required, .. } => *required,
        }
    }
}

impl Spec {
    /// The spec of a field with no block of a project's.
    pub fn standard(check: SchemaCheck) -> Self {
        Spec {
            blocks: Vec::new(),
            required: false,
            check,
        }
    }

    /// The spec a RichText field's JSON Schema states (`x-rich-text`). An
    /// entry with no name, or of a standard block's name, is passed over,
    /// which the build refuses.
    pub fn of_schema(schema: &Value, check: SchemaCheck) -> Self {
        let listed = schema
            .get("x-rich-text")
            .and_then(|rich| rich.get("blocks"))
            .and_then(Value::as_array);
        let blocks = listed
            .into_iter()
            .flatten()
            .filter_map(|block| {
                let name = block.get("name")?.as_str()?;
                if name.is_empty() || standard(name).is_some() {
                    return None;
                }
                let text = |entry: &Value, key: &str| {
                    entry.get(key).and_then(Value::as_str).map(str::to_owned)
                };
                Some(Custom {
                    name: name.to_owned(),
                    holds: match block.get("content").and_then(Value::as_str) {
                        Some("blocks") => Holds::Blocks,
                        _ => Holds::Nothing,
                    },
                    attrs: block.get("attrs").cloned().unwrap_or(Value::Null),
                    refs: block
                        .get("refs")
                        .and_then(Value::as_array)
                        .into_iter()
                        .flatten()
                        .filter_map(|entry| Some((text(entry, "attr")?, text(entry, "table")?)))
                        .collect(),
                })
            })
            .collect();
        Spec {
            blocks,
            required: schema.get("type").and_then(Value::as_str) == Some("object"),
            check,
        }
    }

    /// A project's block, by its class's name.
    pub fn custom(&self, name: &str) -> Option<&Custom> {
        self.blocks.iter().find(|block| block.name == name)
    }

    /// What a block of a type holds; `None` for a type the field has none of.
    pub fn holds(&self, name: &str) -> Option<Holds> {
        standard(name)
            .map(|block| block.holds)
            .or_else(|| self.custom(name).map(|block| block.holds))
    }

    /// The rule of a block's attribute; `None` for one it does not take.
    pub fn attr(&self, block: &str, name: &str) -> Option<AttrRule<'_>> {
        if let Some(standard) = standard(block) {
            let found = standard.attrs.iter().find(|attr| attr.name == name);
            return found.copied().map(AttrRule::Standard);
        }
        let schema = self.custom(block)?.attrs.as_object()?;
        let of_name = schema.get("properties")?.get(name)?;
        Some(AttrRule::Custom {
            schema: of_name,
            required: required(schema, name),
        })
    }

    /// The names of the attributes a block takes, in their declared order.
    pub fn attr_names(&self, block: &str) -> Vec<&str> {
        if let Some(standard) = standard(block) {
            return standard.attrs.iter().map(|attr| attr.name).collect();
        }
        self.custom(block)
            .and_then(|custom| custom.attrs.get("properties"))
            .and_then(Value::as_object)
            .map(|properties| properties.keys().map(String::as_str).collect())
            .unwrap_or_default()
    }

    /// Whether a value keeps an attribute's rule.
    pub fn accepts(&self, rule: &AttrRule<'_>, value: &Value) -> bool {
        match rule {
            AttrRule::Standard(attr) => attr.rule.accepts(value),
            AttrRule::Custom { schema, .. } => storable_value(value) && (self.check)(schema, value),
        }
    }

    /// The value an absent attribute counts as: a standard one's default, or
    /// the `default` a project's field states.
    pub fn default(&self, block: &str, name: &str) -> Option<Value> {
        if standard(block).is_some() {
            return default_of(block, name);
        }
        match self.attr(block, name)? {
            AttrRule::Custom { schema, .. } => schema
                .get("default")
                .filter(|value| (self.check)(schema, value))
                .cloned(),
            AttrRule::Standard(_) => None,
        }
    }
}

fn required(schema: &Map<String, Value>, name: &str) -> bool {
    schema
        .get("required")
        .and_then(Value::as_array)
        .is_some_and(|names| names.iter().any(|one| one.as_str() == Some(name)))
}

/// A standard block, by name.
pub fn standard(name: &str) -> Option<&'static Standard> {
    BLOCKS.iter().find(|block| block.name == name)
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn a_link_takes_the_schemes_it_lists_however_they_are_written() {
        for good in [
            "https://a.example/x?y#z",
            "HTTP://a.example",
            " https://a.example ",
            "ht\ntps://a.example",
            "mailto:ann@a.example",
            "/pages/1",
            "/",
            "#risks",
        ] {
            assert!(allowed_url(good, true), "{good:?}");
        }
        for bad in [
            "",
            "javascript:alert(1)",
            "JaVa\tScRiPt:alert(1)",
            "\u{1}javascript:alert(1)",
            " data:text/html,x",
            "//other.example",
            "/\\other.example",
            "/\n/other.example",
            "ftp://a.example",
            "pages/1",
            "vbscript:x",
        ] {
            assert!(!allowed_url(bad, true), "{bad:?}");
        }
        assert!(!allowed_url("mailto:ann@a.example", false));
        assert!(!allowed_url("#risks", false));
    }

    #[test]
    fn a_whole_number_is_one_however_it_is_written() {
        for (text, want) in [
            ("2", Some(2)),
            ("2.0", Some(2)),
            ("2.5", None),
            ("-3", Some(-3)),
        ] {
            let value: Value = serde_json::from_str(text).expect("a number");
            assert_eq!(whole(&value), want, "{text}");
        }
        assert_eq!(whole(&json!("2")), None);
    }
}
