//! What the crate's tests share: a repeatable source of chance, a field's
//! spec with two blocks of a project's, and documents made at random from
//! every block, mark and attribute.

#![allow(dead_code)]

use loro::LoroDoc;
use serde_json::{json, Map, Value};
use superschematic_rules_document::model::push_text;
use superschematic_rules_document::{tree, Block, Body, Doc, Inline, MarkKey, Marks, Piece, Spec};

/// A small generator (xorshift*), seeded, so a failure repeats.
pub struct Rng(pub u64);

impl Rng {
    pub fn next(&mut self) -> u64 {
        self.0 ^= self.0 >> 12;
        self.0 ^= self.0 << 25;
        self.0 ^= self.0 >> 27;
        self.0.wrapping_mul(0x2545_F491_4F6C_DD1D)
    }

    pub fn below(&mut self, most: usize) -> usize {
        (self.next() >> 16) as usize % most.max(1)
    }

    pub fn one_in(&mut self, n: usize) -> bool {
        self.below(n) == 0
    }

    pub fn pick<'t, T>(&mut self, from: &'t [T]) -> &'t T {
        &from[self.below(from.len())]
    }
}

/// Enough of JSON Schema for the tests' two blocks: the rules core gives its
/// own validator.
pub fn holds(schema: &Value, value: &Value) -> bool {
    let is = |name: &str| match name {
        "string" => value.is_string(),
        "integer" => value.as_i64().is_some(),
        "number" => value.is_number(),
        "boolean" => value.is_boolean(),
        "object" => value.is_object(),
        "null" => value.is_null(),
        _ => false,
    };
    let typed = match schema.get("type") {
        Some(Value::String(name)) => is(name),
        Some(Value::Array(names)) => names.iter().filter_map(Value::as_str).any(is),
        _ => true,
    };
    let most = schema.get("maxLength").and_then(Value::as_u64);
    typed
        && value
            .as_str()
            .zip(most)
            .is_none_or(|(text, most)| text.chars().count() as u64 <= most)
}

pub fn schema() -> Value {
    json!({
        "type": ["object", "null"],
        "x-collaborative-kind": "document",
        "x-rich-text": { "blocks": [
            {
                "name": "InvoiceCard",
                "content": "none",
                "attrs": {
                    "type": "object",
                    "additionalProperties": false,
                    "required": ["invoice"],
                    "properties": {
                        "invoice": { "type": "string", "maxLength": 255 },
                        "count": { "type": "integer" },
                        "rate": { "type": "number" },
                        "shown": { "type": "boolean", "default": true },
                        "note": { "type": "string" },
                        "extra": { "type": "object" }
                    }
                },
                "refs": [{ "attr": "invoice", "table": "Invoice" }]
            },
            {
                "name": "Panel",
                "content": "blocks",
                "attrs": {
                    "type": "object",
                    "additionalProperties": false,
                    "properties": { "title": { "type": "string" } }
                }
            }
        ] }
    })
}

pub fn spec() -> Spec {
    Spec::of_schema(&schema(), holds)
}

const WORDS: [&str; 44] = [
    "alpha",
    "beta",
    "gamma",
    " ",
    " ",
    " ",
    "  ",
    "*",
    "**",
    "_",
    "__",
    "~~",
    "~",
    "`",
    "``",
    "[",
    "]",
    "(",
    ")",
    "<",
    ">",
    "&",
    "&amp;",
    "&#32;",
    "\\",
    "#",
    "##",
    "-",
    "+",
    "1.",
    "2)",
    "=",
    "---",
    "🚀",
    "é",
    "\u{a0}",
    "\n",
    "\t",
    "!",
    "|",
    "<u>",
    "</callout>",
    "<!-- id: 1 -->",
    "https://a.example",
];

/// Text made of ordinary words and of everything Markdown reads as its own.
pub fn text(rng: &mut Rng, most: usize) -> String {
    (0..=rng.below(most)).map(|_| *rng.pick(&WORDS)).collect()
}

fn marks(rng: &mut Rng) -> Marks {
    let mut marks = Marks::new();
    if rng.one_in(2) {
        return marks;
    }
    for _ in 0..=rng.below(2) {
        let (key, attrs) = match rng.below(9) {
            0 | 1 => (MarkKey::Bold, json!({})),
            2 => (MarkKey::Italic, json!({})),
            3 => (MarkKey::Underline, json!({})),
            4 => (MarkKey::Strike, json!({})),
            5 => (MarkKey::Code, json!({})),
            6 => {
                let href = *rng.pick(&[
                    "https://a.example/x?a=1&b=2",
                    "/pages/a (b)",
                    "#risks",
                    "mailto:ann@a.example",
                    "https://a.example/<\"'>\\",
                    "https://a.example/a\nb",
                ]);
                match rng.below(3) {
                    0 => (
                        MarkKey::Link,
                        json!({ "href": href, "title": text(rng, 3) }),
                    ),
                    1 => (MarkKey::Link, json!({ "href": href, "title": "" })),
                    _ => (MarkKey::Link, json!({ "href": href })),
                }
            }
            7 => (
                MarkKey::RowLink,
                json!({ "table": "Page", "key": text(rng, 2) }),
            ),
            _ => {
                let thread = format!("t{}", rng.below(3));
                (MarkKey::Comment(thread), json!({}))
            }
        };
        marks.insert(key, attrs.as_object().cloned().unwrap_or_default());
    }
    marks
}

pub fn runs(rng: &mut Rng, code: bool) -> Vec<Inline> {
    let mut out = Vec::new();
    for _ in 0..rng.below(6) {
        let mut marks = marks(rng);
        if code {
            marks.retain(|key, _| matches!(key, MarkKey::Comment(_)));
        }
        let piece = match rng.below(8) {
            0 if !code => Piece::Atom {
                kind: "hardBreak".into(),
                attrs: Map::new(),
            },
            1 if !code => Piece::Atom {
                kind: "mention".into(),
                attrs: object(json!({ "table": "Page", "key": text(rng, 2) })),
            },
            _ => {
                let text = text(rng, 5);
                push_text(&mut out, &text, &marks);
                continue;
            }
        };
        out.push(Inline { piece, marks });
    }
    out
}

pub fn object(value: Value) -> Map<String, Value> {
    value.as_object().cloned().unwrap_or_default()
}

fn some_attrs(rng: &mut Rng, all: Value) -> Map<String, Value> {
    let mut attrs = object(all);
    attrs.retain(|_, _| rng.one_in(2));
    attrs
}

pub fn blocks(rng: &mut Rng, deep: usize, most: usize) -> Vec<Block> {
    (0..rng.below(most + 1)).map(|_| block(rng, deep)).collect()
}

pub fn block(rng: &mut Rng, deep: usize) -> Block {
    let kind = if deep == 0 {
        rng.below(8)
    } else {
        rng.below(19)
    };
    let items = |rng: &mut Rng, item: &str| -> Body {
        let count = rng.below(4);
        Body::Blocks(
            (0..count)
                .map(|_| {
                    let mut block = Block::new(item, Body::Blocks(blocks(rng, deep - 1, 2)));
                    if item == "taskItem" {
                        block.attrs = {
                            let checked = rng.one_in(2);
                            some_attrs(rng, json!({ "checked": checked }))
                        };
                    }
                    block
                })
                .collect(),
        )
    };
    let (kind, attrs, body) = match kind {
        0..=2 => ("paragraph", Map::new(), Body::Text(runs(rng, false))),
        3 => {
            let level = 1 + rng.below(6);
            (
                "heading",
                some_attrs(rng, json!({ "level": level })),
                Body::Text(runs(rng, false)),
            )
        }
        4 => {
            let language = *rng.pick(&["rust", "", "c++", "a b", "`x`", "\"\"", "&amp;"]);
            (
                "codeBlock",
                some_attrs(rng, json!({ "language": language })),
                Body::Text(runs(rng, true)),
            )
        }
        5 => ("horizontalRule", Map::new(), Body::Nothing),
        6 => {
            let mut attrs = match rng.below(3) {
                0 => object(json!({ "attachment": "att_1" })),
                1 => object(json!({ "src": "/files/a (1).png" })),
                _ => object(json!({ "src": "https://a.example/a.png" })),
            };
            let words = json!({ "alt": text(rng, 3), "title": text(rng, 3) });
            attrs.extend(some_attrs(rng, words));
            if rng.one_in(3) {
                attrs.insert("alt".into(), json!(""));
            }
            ("image", attrs, Body::Nothing)
        }
        7 => {
            if rng.one_in(2) {
                let mut attrs = object(json!({ "attachment": text(rng, 2) }));
                attrs.extend(some_attrs(rng, json!({ "name": "report <1>.pdf" })));
                ("file", attrs, Body::Nothing)
            } else {
                let mut attrs = object(json!({ "invoice": text(rng, 2) }));
                attrs.extend(some_attrs(
                    rng,
                    json!({
                        "count": -3, "rate": 2.5, "shown": false,
                        "note": "a \"b\" <c>\n&amp; {d}",
                        "extra": { "a": [1, null, "}>"], "b": { "c": true } }
                    }),
                ));
                ("InvoiceCard", attrs, Body::Nothing)
            }
        }
        8 => (
            "blockquote",
            Map::new(),
            Body::Blocks(blocks(rng, deep - 1, 3)),
        ),
        9 => {
            let icon = text(rng, 2);
            (
                "callout",
                some_attrs(rng, json!({ "icon": icon })),
                Body::Blocks(blocks(rng, deep - 1, 3)),
            )
        }
        10 => {
            let open = rng.one_in(2);
            (
                "toggle",
                some_attrs(rng, json!({ "open": open })),
                Body::Blocks(blocks(rng, deep - 1, 3)),
            )
        }
        11 | 12 => ("bulletList", Map::new(), items(rng, "listItem")),
        13 => {
            let start = *rng.pick(&[1_i64, 2, 7, 0, -4, 1_234_567_890_123]);
            (
                "orderedList",
                some_attrs(rng, json!({ "start": start })),
                items(rng, "listItem"),
            )
        }
        14 => ("taskList", Map::new(), items(rng, "taskItem")),
        15 => {
            let mut body = items(rng, "column");
            if let Body::Blocks(columns) = &mut body {
                for column in columns {
                    let width = 1 + rng.below(100);
                    column.attrs = some_attrs(rng, json!({ "width": width }));
                }
            }
            ("columns", Map::new(), body)
        }
        16 | 17 => return table(rng),
        _ => {
            let title = text(rng, 2);
            (
                "Panel",
                some_attrs(rng, json!({ "title": title })),
                Body::Blocks(blocks(rng, deep - 1, 3)),
            )
        }
    };
    Block {
        id: None,
        kind: kind.into(),
        attrs,
        body,
    }
}

/// A row of so many cells, a third of them empty.
pub fn row(rng: &mut Rng, wide: usize) -> Block {
    let mut cells = Vec::new();
    for _ in 0..wide {
        let words = match rng.one_in(3) {
            true => Vec::new(),
            false => runs(rng, false),
        };
        cells.push(Block::new("tableCell", Body::Text(words)));
    }
    Block::new("tableRow", Body::Blocks(cells))
}

pub fn column(rng: &mut Rng) -> Block {
    let mut column = Block::new("tableColumn", Body::Nothing);
    let align = *rng.pick(&["left", "center", "right"]);
    column.attrs = some_attrs(rng, json!({ "align": align }));
    if rng.one_in(5) {
        let width = 1 + rng.below(10_000);
        column.attrs.insert("width".into(), json!(width));
    }
    column
}

/// A table, one in eight with nothing in it.
pub fn table(rng: &mut Rng) -> Block {
    let mut parts = Vec::new();
    if !rng.one_in(8) {
        let wide = 1 + rng.below(4);
        parts.extend((0..wide).map(|_| column(rng)));
        parts.extend((0..1 + rng.below(4)).map(|_| row(rng, wide)));
    }
    let mut table = Block::new("table", Body::Blocks(parts));
    let (row, column) = (!rng.one_in(3), rng.one_in(3));
    table.attrs = some_attrs(rng, json!({ "headerRow": row, "headerColumn": column }));
    table
}

pub fn doc(rng: &mut Rng) -> Doc {
    Doc {
        blocks: blocks(rng, 3, 8),
    }
}

/// A draft with one writer.
pub fn draft(peer: u64) -> LoroDoc {
    let doc = LoroDoc::new();
    doc.set_peer_id(peer).expect("a fresh draft takes a peer");
    tree::style(&doc);
    doc
}
