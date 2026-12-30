//! The cases the core and the browser's package read the same (#1348):
//! `runtime/engine/testdata/richtext/tree.json`, a draft's snapshot and the
//! document it reads as, and `markdown.json`, a text form and its document.
//! Both are written from the cases here, with `UPDATE_RICHTEXT=1`.

mod support;

use std::collections::BTreeMap;
use std::path::PathBuf;

use base64::engine::general_purpose::STANDARD as BASE64;
use base64::Engine as _;
use loro::{ExportMode, LoroText, LoroTree, TreeID, TreeParentId};
use serde_json::{json, Map, Value};
use superschematic_rules_document::model::push_text;
use superschematic_rules_document::{check, markdown, tree, Block, Body, Doc, Marks, Spec};
use support::{draft, spec};

fn file(name: &str) -> PathBuf {
    PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .join("../../testdata/richtext")
        .join(name)
}

fn updating() -> bool {
    std::env::var_os("UPDATE_RICHTEXT").is_some()
}

fn keep(name: &str, cases: &[Value]) {
    let lines: Vec<String> = cases.iter().map(|case| format!("  {case}")).collect();
    let path = file(name);
    std::fs::create_dir_all(path.parent().expect("a directory")).expect("the directory is made");
    std::fs::write(&path, format!("[\n{}\n]\n", lines.join(",\n"))).expect("the file is written");
}

fn kept(name: &str) -> Vec<Value> {
    let text = std::fs::read_to_string(file(name)).expect("the file is in the checkout");
    serde_json::from_str(&text).expect("the file is a list of cases")
}

/// Writes nodes as a case states them, whatever they say: `type`, `attrs`,
/// `text` (words, or runs of `[words, {mark: attrs}]`), `gone`, `data` (keys
/// of the data map as they are) and `children`. A node takes a name with
/// `as`, and a cell names its column's with `of`.
fn grow(
    tree: &LoroTree,
    parent: TreeParentId,
    nodes: &Value,
    names: &mut BTreeMap<String, TreeID>,
) {
    for node in nodes.as_array().into_iter().flatten() {
        let id = tree.create(parent).expect("a node");
        let data = tree.get_meta(id).expect("its data");
        if let Some(name) = node["as"].as_str() {
            names.insert(name.to_owned(), id);
        }
        if let Some(column) = node["of"].as_str() {
            data.insert("column", names[column].to_string())
                .expect("set");
        }
        if let Some(kind) = node.get("type") {
            data.insert("type", tree::to_loro(kind)).expect("set");
        }
        for (name, value) in node["attrs"].as_object().into_iter().flatten() {
            data.insert(&format!("a:{name}"), tree::to_loro(value))
                .expect("set");
        }
        for (name, value) in node["data"].as_object().into_iter().flatten() {
            data.insert(name, tree::to_loro(value)).expect("set");
        }
        if node["bare"] != true {
            let text = data
                .insert_container("text", LoroText::new())
                .expect("its text");
            let runs = match &node["text"] {
                Value::String(words) => json!([[words, {}]]),
                other => other.clone(),
            };
            let mut spans = Vec::new();
            for run in runs.as_array().into_iter().flatten() {
                let from = text.len_unicode();
                text.insert(from, run[0].as_str().expect("words"))
                    .expect("typed");
                spans.push((from..text.len_unicode(), &run[1]));
            }
            for (range, marks) in spans {
                for (mark, attrs) in marks.as_object().into_iter().flatten() {
                    text.mark(range.clone(), mark, tree::to_loro(attrs))
                        .expect("marked");
                }
            }
        }
        if node["gone"] == true {
            data.insert("gone", true).expect("set");
        }
        grow(tree, TreeParentId::Node(id), &node["children"], names);
    }
}

// A column by its name, and a cell of it.
fn column(name: &str) -> Value {
    json!({ "type": "tableColumn", "as": name })
}

fn cell(column: &str, words: &str) -> Value {
    json!({ "type": "tableCell", "of": column, "text": words })
}

fn row(cells: &[Value]) -> Value {
    json!({ "type": "tableRow", "children": cells })
}

fn table(parts: &[Value]) -> Value {
    json!({ "type": "table", "children": parts })
}

// with is a node with some members more.
fn with(mut node: Value, more: Value) -> Value {
    for (name, value) in more.as_object().into_iter().flatten() {
        node[name] = value.clone();
    }
    node
}

fn gone(node: Value) -> Value {
    with(node, json!({ "gone": true }))
}

fn holding(node: Value, children: &[Value]) -> Value {
    with(node, json!({ "children": children }))
}

/// Tables and columns, a case for each rule their reader has.
fn grids() -> Vec<(&'static str, Value)> {
    let para = |words: &str| json!({ "type": "paragraph", "text": words });
    let atom = |value: Value| json!(["\u{fffc}", { "atom": value }]);
    // Under so many quotes that left, which show what they hold in their place.
    let under = |deep: usize, inside: Value| {
        (0..deep).fold(
            inside,
            |held, _| json!({ "type": "blockquote", "gone": true, "children": [held] }),
        )
    };
    let (a, b) = (column("a"), column("b"));
    let small = table(&[a.clone(), row(&[cell("a", "x")])]);
    let many: Vec<Value> = (0..67).map(|n| column(&format!("c{n}"))).collect();
    let across: Vec<Value> = (0..67)
        .map(|n| cell(&format!("c{n}"), &format!("{n}")))
        .collect();
    let left = |mut parts: Vec<Value>, at: usize| {
        parts[at] = gone(parts[at].clone());
        parts
    };
    vec![
        (
            "a table, its columns and its header",
            json!([
                { "type": "table", "attrs": { "headerRow": true, "headerColumn": false }, "children": [
                    { "type": "tableColumn", "as": "a", "attrs": { "align": "left", "width": 120 } },
                    { "type": "tableColumn", "as": "b", "attrs": { "align": "right" } },
                    row(&[cell("a", "Item"), cell("b", "Price")]),
                    row(&[cell("a", "Tea"), cell("b", "3")])
                ] },
                para("after")
            ]),
        ),
        (
            "marks, a mention and a line break in a cell",
            json!([table(&[
                a.clone(),
                row(&[with(
                    cell("a", ""),
                    json!({ "text": [
                ["b", { "bold": {} }], ["c|d", { "code": {}, "comment:t": {} }],
                atom(json!({ "type": "mention", "attrs": { "table": "Page", "key": "pg_2" } })),
                atom(json!({ "type": "hardBreak", "attrs": {} })), ["e", {}]
            ] })
                )])
            ])]),
        ),
        (
            "a table with nothing in it",
            json!([{ "type": "table", "attrs": { "headerRow": true } }]),
        ),
        (
            "an attribute of a table that breaks its rule",
            json!([{ "type": "table", "attrs": { "headerRow": "yes", "headerColumn": true, "gap": 1 }, "children": [
                { "type": "tableColumn", "as": "a", "attrs": { "align": "middle", "width": 0 } },
                { "type": "tableRow", "attrs": { "height": 3 }, "children": [
                    with(cell("a", "x"), json!({ "attrs": { "align": "left" } }))
                ] }
            ] }]),
        ),
        (
            "a cell stands under the column it names, wherever it is in its row",
            json!([table(&[
                a.clone(),
                row(&[cell("a", "1")]),
                b.clone(),
                row(&[cell("b", "2b"), cell("a", "2a")])
            ])]),
        ),
        (
            "a cell nobody made is empty and has no id",
            json!([table(&[
                a.clone(),
                b.clone(),
                row(&[]),
                row(&[cell("b", "x")])
            ])]),
        ),
        (
            "two cells at one place show the words of both under the first's id",
            json!([table(&[
                a.clone(),
                b.clone(),
                row(&[
                    cell("a", "one"),
                    cell("b", "-"),
                    cell("a", "two"),
                    cell("a", ""),
                    cell("a", "three")
                ]),
                row(&[cell("a", ""), cell("a", "x"), cell("b", ""), cell("b", "")])
            ])]),
        ),
        (
            "two cells at one place, the first gone",
            json!([table(&[
                a.clone(),
                b.clone(),
                row(&[
                    gone(cell("a", "one")),
                    cell("a", "two"),
                    gone(cell("b", "")),
                    cell("b", "x")
                ]),
                row(&[
                    gone(cell("a", "one")),
                    gone(cell("a", "two")),
                    gone(cell("b", ""))
                ])
            ])]),
        ),
        (
            "a row that left stays while a cell of it holds words",
            json!([table(&[
                a.clone(),
                b.clone(),
                gone(row(&[cell("a", ""), gone(cell("b", ""))])),
                gone(row(&[gone(cell("a", "typed")), gone(cell("b", ""))])),
                row(&[cell("a", "x"), cell("b", "y")])
            ])]),
        ),
        (
            "a column that left stays while a cell of it holds words",
            json!([table(&[
                gone(a.clone()),
                with(gone(b.clone()), json!({ "attrs": { "align": "center" } })),
                column("c"),
                row(&[
                    gone(cell("a", "")),
                    gone(cell("b", "typed")),
                    cell("c", "x")
                ]),
                row(&[gone(cell("a", "")), gone(cell("b", "")), cell("c", "y")])
            ])]),
        ),
        (
            "a row and a column that both left, with words where they meet",
            json!([table(&[
                a.clone(),
                gone(b.clone()),
                row(&[cell("a", "x"), gone(cell("b", ""))]),
                gone(row(&[gone(cell("a", "")), gone(cell("b", "typed"))]))
            ])]),
        ),
        (
            "what is no text keeps no row",
            json!([table(&[
                a.clone(),
                gone(row(&[with(
                    cell("a", ""),
                    json!({ "text": [
                    ["\0", {}], ["\u{fffc}", {}], atom(json!({ "type": "emoji", "attrs": { "name": "tada" } }))
                ] })
                )])),
                row(&[cell("a", "x")])
            ])]),
        ),
        (
            "a cell of no column of its table shows after it",
            json!([
                small,
                table(&[
                    b.clone(),
                    row(&[
                        cell("b", "y"),
                        cell("a", "another's"),
                        cell("a", ""),
                        cell_alone("none"),
                        with(
                            cell_alone("no such"),
                            json!({ "data": { "column": "99@9" } })
                        ),
                        with(cell_alone("no text"), json!({ "data": { "column": 7 } }))
                    ]),
                    gone(row(&[gone(cell("a", "in a row that left"))]))
                ]),
                para("after")
            ]),
        ),
        (
            "blocks under a table, a row, a column and a cell show after it",
            json!([
                table(&[
                    para("under the table"),
                    holding(
                        a.clone(),
                        &[
                            para("under the column"),
                            cell("a", "a cell under the column")
                        ]
                    ),
                    holding(
                        row(&[]),
                        &[
                            para("under the row"),
                            holding(
                                cell("a", "x"),
                                &[
                                    para("under the cell"),
                                    json!({ "type": "listItem", "children": [para("item")] })
                                ]
                            ),
                            holding(cell("a", ""), &[para("under the second")]),
                            b.clone(),
                            row(&[cell("a", "a row under the row")])
                        ]
                    ),
                    gone(holding(
                        row(&[]),
                        &[holding(
                            gone(cell("a", "")),
                            &[para("under a row that left")]
                        )]
                    )),
                    cell("a", "a cell under the table"),
                    json!({ "type": "blockquote", "text": "own", "children": [small] }),
                    gone(para(""))
                ]),
                para("after")
            ]),
        ),
        (
            "the text of a table, a row and a column themselves",
            json!([with(
                table(&[
                    with(a.clone(), json!({ "text": "column" })),
                    gone(with(b.clone(), json!({ "text": "left column" }))),
                    with(row(&[cell("a", "x")]), json!({ "text": "row" })),
                    gone(with(row(&[]), json!({ "text": "left row" })))
                ]),
                json!({ "text": "table" })
            )]),
        ),
        (
            "the parts of a table outside one",
            json!([
                cell_alone("a cell"), cell_alone(""), gone(cell_alone("a cell that left")),
                holding(cell_alone("a cell"), &[para("and under it")]),
                with(row(&[cell_alone("in a row"), cell_alone(""), para("beside it")]), json!({ "text": "row" })),
                holding(with(a.clone(), json!({ "text": "column" })), &[para("under a column")]),
                row(&[]), b.clone(),
                { "type": "blockquote", "children": [row(&[cell_alone("quoted")])] },
                { "type": "bulletList", "children": [cell_alone("listed"), row(&[])] }
            ]),
        ),
        (
            "a table that left with words in it",
            json!([
                para("before"),
                gone(with(
                    table(&[
                        gone(a.clone()),
                        with(b.clone(), json!({ "text": "column" })),
                        gone(row(&[gone(cell("a", "")), gone(cell("b", "typed"))])),
                        row(&[cell("a", "added"), cell("b", ""), para("under")]),
                        para("beside")
                    ]),
                    json!({ "text": "table" })
                )),
                para("after")
            ]),
        ),
        (
            "a table with no column that shows",
            json!([
                table(&[gone(a.clone()), row(&[cell("a", "")])]),
                table(&[row(&[cell_alone("x"), cell_alone("")]), row(&[])])
            ]),
        ),
        (
            "a table with no row that shows",
            json!([
                table(&[a.clone(), b.clone()]),
                table(&[a.clone(), gone(row(&[cell("a", "")]))])
            ]),
        ),
        (
            "more columns than a table may have",
            json!([
                table(
                    &[
                        many.clone(),
                        vec![row(&across), row(&[cell("c1", "y"), cell("c66", "z")])]
                    ]
                    .concat()
                ),
                table(&[left(many, 2), vec![row(&left_empty(&across, 2))]].concat())
            ]),
        ),
        (
            "a table as deep as one may show, and one deeper",
            json!([
                under(61, small.clone()),
                under(62, with(small.clone(), json!({ "text": "own" })))
            ]),
        ),
        (
            "a table in a list, a cell and a quote",
            json!([
                { "type": "bulletList", "children": [with(small.clone(), json!({ "text": "own" }))] },
                { "type": "blockquote", "children": [small] },
                table(&[a.clone(), row(&[holding(cell("a", "x"), std::slice::from_ref(&small))])])
            ]),
        ),
        (
            "blocks side by side",
            json!([{ "type": "columns", "children": [
                { "type": "column", "attrs": { "width": 30 }, "children": [para("a"), small] },
                { "type": "column", "children": [para("b")] },
                { "type": "column", "attrs": { "width": 101 } }
            ] }]),
        ),
        (
            "a block straight in columns, an item in them, and a column outside",
            json!([
                { "type": "columns", "text": "own", "children": [
                    para("a"), { "type": "column", "children": [para("b")] },
                    { "type": "listItem", "children": [para("c"), para("d")] },
                    gone(json!({ "type": "column", "children": [para("e")] })), small
                ] },
                { "type": "column", "children": [para("f"), para("g")] },
                { "type": "bulletList", "children": [{ "type": "column", "children": [para("h")] }] },
                { "type": "columns" }
            ]),
        ),
    ]
}

fn cell_alone(words: &str) -> Value {
    json!({ "type": "tableCell", "text": words })
}

fn left_empty(cells: &[Value], at: usize) -> Vec<Value> {
    let mut cells = cells.to_vec();
    cells[at]["text"] = json!("");
    cells
}

fn trees() -> Vec<(&'static str, Value)> {
    let para = |words: &str| json!({ "type": "paragraph", "text": words });
    let atom = |value: Value| json!(["\u{fffc}", { "atom": value }]);
    let mention = atom(json!({ "type": "mention", "attrs": { "table": "Page", "key": "pg_2" } }));
    let line_break = atom(json!({ "type": "hardBreak", "attrs": {} }));
    vec![
        ("a tree nobody wrote is an empty document", json!([])),
        (
            "paragraphs in order",
            json!([para("one"), para("two"), para("")]),
        ),
        (
            "every block that holds text",
            json!([
                { "type": "heading", "attrs": { "level": 3 }, "text": "Risks" },
                { "type": "heading", "text": "no level" },
                { "type": "codeBlock", "attrs": { "language": "rust" }, "text": "fn a() {}\n\n  b" }
            ]),
        ),
        (
            "every block that holds blocks",
            json!([
                { "type": "blockquote", "children": [para("a")] },
                { "type": "callout", "attrs": { "icon": "💡" }, "children": [para("b")] },
                { "type": "toggle", "attrs": { "open": true }, "children": [para("c")] },
                { "type": "bulletList", "children": [{ "type": "listItem", "children": [para("d")] }] },
                { "type": "orderedList", "attrs": { "start": 4 }, "children": [
                    { "type": "listItem", "children": [para("e")] }
                ] },
                { "type": "taskList", "children": [
                    { "type": "taskItem", "attrs": { "checked": true }, "children": [para("f")] }
                ] }
            ]),
        ),
        (
            "every block that holds nothing",
            json!([
                { "type": "horizontalRule" },
                { "type": "image", "attrs": { "src": "/a.png", "alt": "a", "title": "t" } },
                { "type": "image", "attrs": { "attachment": "att_1" } },
                { "type": "file", "attrs": { "attachment": "att_2", "name": "b.pdf" } }
            ]),
        ),
        (
            "every mark",
            json!([{ "type": "paragraph", "text": [
            ["b", { "bold": {} }], ["i", { "italic": {} }], ["u", { "underline": {} }],
            ["s", { "strike": {} }], ["c", { "code": {} }],
            ["l", { "link": { "href": "https://a.example", "title": "t" } }],
            ["r", { "rowLink": { "table": "Page", "key": "pg_1" } }],
            ["t", { "comment:t1": {} }], ["n", {}]
        ] }]),
        ),
        (
            "marks over the same words, two comments among them",
            json!([{ "type": "paragraph", "text": [
            ["a", { "comment:t2": {}, "comment:t1": {}, "strike": {}, "bold": {} }],
            ["b", { "comment:t2": {}, "bold": {} }]
        ] }]),
        ),
        (
            "a mention and a line break",
            json!([{ "type": "paragraph", "text": [
            ["see ", {}], mention, line_break, ["next", {}]
        ] }]),
        ),
        (
            "an atom under a mark",
            json!([{ "type": "paragraph", "text": [
            ["\u{fffc}", { "bold": {}, "atom": { "type": "mention", "attrs": { "table": "Page", "key": "k" } } }]
        ] }]),
        ),
        (
            "two atoms side by side",
            json!([{ "type": "paragraph", "text": [
            mention, atom(json!({ "type": "mention", "attrs": { "table": "Page", "key": "pg_3" } }))
        ] }]),
        ),
        (
            "an atom's character that is no atom is no text",
            json!([para("a\u{fffc}b")]),
        ),
        (
            "a NUL, which no database holds, is no text",
            json!([
                { "type": "paragraph", "text": [["a\0b", { "bold": {} }], ["\0", {}], ["c", {}]] },
                { "type": "codeBlock", "attrs": { "language": "a\0" }, "text": "\0a\0" },
                para("\0")
            ]),
        ),
        (
            "an atom this version has none of is left out",
            json!([{ "type": "paragraph", "text": [
            ["a", {}], atom(json!({ "type": "emoji", "attrs": { "name": "tada" } })), ["b", {}]
        ] }]),
        ),
        (
            "a mention with no key is left out",
            json!([{ "type": "paragraph", "text": [
            ["a", {}], atom(json!({ "type": "mention", "attrs": { "table": "Page" } }))
        ] }]),
        ),
        (
            "letters under an atom's mark are letters",
            json!([{ "type": "paragraph", "text": [
            ["ab", { "atom": { "type": "hardBreak", "attrs": {} } }]
        ] }]),
        ),
        (
            "emoji and letters past the first plane",
            json!([{ "type": "paragraph", "text": [
            ["🚀👩‍👩‍👧 ", {}], ["𝔘é", { "bold": {} }], [" 漢字", {}]
        ] }]),
        ),
        (
            "a mark this version has none of is left out",
            json!([{ "type": "paragraph", "text": [
            ["a", { "bold": {}, "highlight": { "color": "red" } }], ["b", { "bold": {} }]
        ] }]),
        ),
        (
            "a mark whose attributes break its rule is left out",
            json!([{ "type": "paragraph", "text": [
            ["a", { "link": { "href": "javascript:alert(1)" } }], ["b", { "rowLink": { "table": "Page" } }],
            ["c", { "comment:": {} }], ["d", { "comment": { "thread": "t" } }]
        ] }]),
        ),
        (
            "an attribute a mark does not take is left out",
            json!([{ "type": "paragraph", "text": [
            ["a", { "link": { "href": "/a", "target": "_blank" }, "bold": { "weight": 700 } }]
        ] }]),
        ),
        (
            "a block that left shows nothing",
            json!([
                para("a"), { "type": "paragraph", "gone": true }, para("b")
            ]),
        ),
        (
            "a block that left with words in it is a paragraph",
            json!([
                { "type": "heading", "attrs": { "level": 2 }, "text": "typed", "gone": true }
            ]),
        ),
        (
            "the blocks in one that left show in its place",
            json!([
                para("a"),
                { "type": "blockquote", "gone": true, "children": [para("b"), para("c")] },
                para("d")
            ]),
        ),
        (
            "a list that left, its items not",
            json!([
                { "type": "bulletList", "gone": true, "children": [
                    { "type": "listItem", "children": [para("a")] },
                    { "type": "listItem", "children": [para("b"), para("c")] }
                ] }
            ]),
        ),
        (
            "an item that left in a list that stays",
            json!([
                { "type": "bulletList", "children": [
                    { "type": "listItem", "children": [para("a")] },
                    { "type": "listItem", "gone": true, "children": [para("b")] }
                ] }
            ]),
        ),
        (
            "a gone that is no true is none",
            json!([
                { "type": "paragraph", "text": "a", "data": { "gone": false } },
                { "type": "paragraph", "text": "b", "data": { "gone": "yes" } }
            ]),
        ),
        (
            "the blocks under a paragraph show after it",
            json!([
                { "type": "paragraph", "text": "a", "children": [
                    { "type": "paragraph", "text": "b", "children": [para("c")] }, para("d")
                ] },
                para("e")
            ]),
        ),
        (
            "the words of a quote are its first paragraph",
            json!([
                { "type": "blockquote", "text": "a", "children": [para("b")] }
            ]),
        ),
        (
            "the words of a list are an item",
            json!([
                { "type": "bulletList", "text": "a", "children": [
                    { "type": "listItem", "children": [para("b")] }
                ] }
            ]),
        ),
        (
            "the words of an item are its first paragraph",
            json!([
                { "type": "taskList", "children": [{ "type": "taskItem", "text": "a" }] }
            ]),
        ),
        (
            "the words and the blocks of a rule show after it",
            json!([
                { "type": "horizontalRule", "text": "a", "children": [para("b")] }
            ]),
        ),
        (
            "an item outside a list shows what it holds",
            json!([
                { "type": "listItem", "children": [para("a"), para("b")] },
                { "type": "blockquote", "children": [{ "type": "taskItem", "children": [para("c")] }] }
            ]),
        ),
        (
            "a block straight in a list is wrapped in an item",
            json!([
                { "type": "bulletList", "children": [
                    para("a"), { "type": "listItem", "children": [para("b")] }, para("c")
                ] },
                { "type": "taskList", "children": [{ "type": "heading", "text": "d" }] }
            ]),
        ),
        (
            "an item of the other kind of list",
            json!([
                { "type": "taskList", "children": [
                    { "type": "listItem", "children": [para("a"), para("b")] },
                    { "type": "taskItem", "children": [para("c")] }
                ] }
            ]),
        ),
        (
            "a list straight in a list",
            json!([
                { "type": "bulletList", "children": [
                    { "type": "bulletList", "children": [{ "type": "listItem", "children": [para("a")] }] }
                ] }
            ]),
        ),
        (
            "a list and an item with nothing in them",
            json!([
                { "type": "bulletList" },
                { "type": "bulletList", "children": [{ "type": "listItem" }] }
            ]),
        ),
        (
            "a type this version has none of is a paragraph",
            json!([
                { "type": "board", "text": "a", "attrs": { "gap": 4 }, "children": [para("b")] },
                { "type": "video", "attrs": { "src": "/a.mp4" } }
            ]),
        ),
        (
            "a type every object has is none",
            json!([
                { "type": "constructor", "text": "a" }, { "type": "__proto__", "text": "b" }
            ]),
        ),
        (
            "a type that is no text, and none at all",
            json!([
                { "type": 7, "text": "a" }, { "text": "b" }
            ]),
        ),
        (
            "an attribute a block does not take is left out",
            json!([
                { "type": "paragraph", "text": "a", "attrs": { "align": "center", "level": 2 } }
            ]),
        ),
        (
            "an attribute that breaks its rule takes its default, or is left out",
            json!([
                { "type": "heading", "attrs": { "level": 9 }, "text": "a" },
                { "type": "orderedList", "attrs": { "start": "x" }, "children": [
                    { "type": "listItem", "children": [para("b")] }
                ] },
                { "type": "taskList", "children": [
                    { "type": "taskItem", "attrs": { "checked": "yes" }, "children": [para("c")] }
                ] },
                { "type": "toggle", "attrs": { "open": 1 }, "children": [para("d")] },
                { "type": "image", "attrs": { "src": "data:image/png;base64,xx", "alt": "e" } }
            ]),
        ),
        (
            "a null attribute is none",
            json!([
                { "type": "callout", "attrs": { "icon": null }, "children": [para("a")] }
            ]),
        ),
        (
            "a whole number written with a point",
            json!([
                { "type": "heading", "attrs": { "level": 2.0 }, "text": "a" }
            ]),
        ),
        (
            "code shows comments and no other mark",
            json!([
                { "type": "codeBlock", "text": [
                    ["a", { "bold": {}, "comment:t": {} }], ["b", { "code": {} }]
                ] }
            ]),
        ),
        (
            "an atom in code",
            json!([
                { "type": "codeBlock", "text": [["a", {}], line_break, ["b", {}], mention] }
            ]),
        ),
        (
            "a paragraph made code keeps its line breaks",
            json!([
                { "type": "codeBlock", "text": [["a\n", {}], line_break] }
            ]),
        ),
        (
            "a node with no text of its own",
            json!([
                { "type": "paragraph", "bare": true }, { "type": "blockquote", "bare": true, "children": [para("a")] }
            ]),
        ),
        (
            "a text that is no text container",
            json!([
                { "type": "paragraph", "bare": true, "data": { "text": "a" } }
            ]),
        ),
    ]
}

type Edits = Vec<Box<dyn Fn(&mut Doc)>>;

/// Two people at once, each edit whole: a page, and what each makes of it.
fn pairs(spec: &Spec) -> Vec<(&'static str, Doc, Edits, Edits)> {
    let one = |edit: fn(&mut Doc)| -> Edits { vec![Box::new(edit)] };
    let list = markdown::parse("- one\n- two\n\nend\n", spec);
    let known = spec.clone();
    let more = move |page: &mut Doc| {
        let mut next = markdown::parse("- one, *still*\n- two\n- three\n\nend\n", &known);
        next.adopt(page, &known);
        *page = next;
    };
    let words = |words: &str| match words {
        "" => json!({ "type": "tableCell" }),
        words => json!({ "type": "tableCell", "content": [{ "type": "text", "text": words }] }),
    };
    let lines = |lines: &[[&str; 2]]| -> Doc {
        let rows = lines
            .iter()
            .map(|line| json!({ "type": "tableRow", "content": [words(line[0]), words(line[1])] }));
        let columns = [
            json!({ "type": "tableColumn" }),
            json!({ "type": "tableColumn" }),
        ];
        let parts: Vec<Value> = columns.into_iter().chain(rows).collect();
        let table = json!({ "type": "table", "attrs": { "headerRow": true }, "content": parts });
        Doc::of_json(&json!({ "type": "doc", "content": [table] }), spec)
    };
    let small = lines(&[["a", "b"], ["c", ""]]);
    vec![
        (
            "a list one person deleted while another wrote in it",
            list,
            one(|page| drop(page.blocks.remove(0))),
            vec![Box::new(more)],
        ),
        (
            "a row one person deleted while another wrote in it",
            small.clone(),
            one(|page| drop(parts(page).remove(3))),
            one(|page| type_in(&mut parts(page)[3], 1, "typed")),
        ),
        (
            "a column one person deleted while another wrote in it",
            small.clone(),
            one(|page| {
                for part in &mut parts(page)[2..] {
                    cells(part).remove(1);
                }
                parts(page).remove(1);
            }),
            one(|page| type_in(&mut parts(page)[3], 1, "typed")),
        ),
        (
            "a row and a column added at once",
            small.clone(),
            one(|page| {
                let mut row = parts(page)[3].clone();
                row.id = None;
                for cell in cells(&mut row) {
                    *cell = Block::new("tableCell", Body::Text(Vec::new()));
                }
                type_in(&mut row, 0, "row");
                parts(page).insert(3, row);
            }),
            one(|page| {
                for part in &mut parts(page)[2..] {
                    cells(part).push(Block::new("tableCell", Body::Text(Vec::new())));
                    type_in(part, 2, "column");
                }
                parts(page).insert(2, Block::new("tableColumn", Body::Nothing));
            }),
        ),
        (
            "a table one person deleted while another added a row to it",
            small,
            one(|page| page.blocks.clear()),
            one(|page| {
                let mut row = Block::new("tableRow", Body::Blocks(Vec::new()));
                for _ in 0..2 {
                    cells(&mut row).push(Block::new("tableCell", Body::Text(Vec::new())));
                }
                type_in(&mut row, 1, "added");
                parts(page).push(row);
            }),
        ),
    ]
}

fn cells(row: &mut Block) -> &mut Vec<Block> {
    match &mut row.body {
        Body::Blocks(cells) => cells,
        other => panic!("no row: {other:?}"),
    }
}

// The columns and the rows of the page's first table.
fn parts(page: &mut Doc) -> &mut Vec<Block> {
    cells(&mut page.blocks[0])
}

fn type_in(row: &mut Block, at: usize, words: &str) {
    if let Body::Text(runs) = &mut cells(row)[at].body {
        push_text(runs, words, &Marks::new());
    }
}

#[test]
fn every_tree_reads_as_the_file_says() {
    let spec = Spec::standard(support::holds);
    let field = "body";
    let mut made = Vec::new();
    for (name, nodes) in trees().into_iter().chain(grids()) {
        let doc = draft(7);
        // A mark of a later version is one its own browser knows.
        doc.config_default_text_style(Some(loro::StyleConfig {
            expand: loro::ExpandType::None,
        }));
        let tree = doc.get_tree(field);
        tree.enable_fractional_index(0);
        grow(&tree, TreeParentId::Root, &nodes, &mut BTreeMap::new());
        doc.commit();
        let read = tree::read(&tree, &spec).to_json();
        let snapshot = doc.export(ExportMode::Snapshot).expect("a snapshot");
        made.push(json!({
            "name": name, "field": field, "snapshot": BASE64.encode(snapshot), "doc": read
        }));
    }
    for (name, base, ann, bob) in pairs(&spec) {
        let (one, two) = (draft(11), draft(12));
        let tree = one.get_tree(field);
        tree::write(&tree, &base, &spec).expect("written");
        one.commit();
        two.import(&one.export(ExportMode::Snapshot).expect("a snapshot"))
            .expect("loaded");
        for (doc, edits) in [(&one, ann), (&two, bob)] {
            for edit in edits {
                let tree = doc.get_tree(field);
                let mut page = tree::read(&tree, &spec);
                edit(&mut page);
                tree::write(&tree, &page, &spec).expect("written");
                doc.commit();
            }
        }
        one.import(&two.export(ExportMode::all_updates()).expect("the edits"))
            .expect("merged");
        made.push(json!({
            "name": name,
            "field": field,
            "snapshot": BASE64.encode(one.export(ExportMode::Snapshot).expect("a snapshot")),
            "doc": tree::read(&tree, &spec).to_json()
        }));
    }
    assert!(made.len() >= 30);
    if updating() {
        keep("tree.json", &made);
    }
    let kept = kept("tree.json");
    let names = |cases: &[Value]| -> Vec<Value> {
        cases
            .iter()
            .map(|case| json!([case["name"], case["doc"]]))
            .collect()
    };
    assert_eq!(
        names(&kept),
        names(&made),
        "UPDATE_RICHTEXT=1 writes the file"
    );
    for case in &kept {
        let bytes = BASE64
            .decode(case["snapshot"].as_str().expect("a snapshot"))
            .expect("base64");
        let doc = draft(1);
        doc.import(&bytes).expect("the snapshot loads");
        let tree = doc.get_tree(case["field"].as_str().expect("a field"));
        let before = doc.len_ops();
        let read = tree::read(&tree, &spec);
        assert_eq!(read.to_json(), case["doc"], "{}", case["name"]);
        // What is read is a document, but for an image whose address was
        // left out, and written back it is no edit.
        let bad = check(&case["doc"], &spec);
        assert!(
            bad.iter().all(|one| one.path.ends_with("/attrs/src")),
            "{}: {bad:?}",
            case["name"]
        );
        tree::write(&tree, &read, &spec).expect("the write runs");
        doc.commit();
        assert_eq!(doc.len_ops(), before, "{}", case["name"]);
    }
}

/// The text forms: a name, the text, and what it is written as when that is
/// not the same.
fn texts() -> Vec<(&'static str, &'static str, Option<&'static str>)> {
    vec![
        ("nothing", "", None),
        ("paragraphs", "one\n\ntwo\n", None),
        ("lines of one paragraph", "one\ntwo\n", Some("one two\n")),
        ("line breaks", "one\\\ntwo<br>\n", None),
        ("two spaces at a line's end", "one  \ntwo\n", Some("one\\\ntwo\n")),
        ("an empty paragraph", "<p></p>\n", None),
        ("headings", "# a\n\n###### b\n\n##\n", None),
        ("an underlined heading, and one closed", "a\n---\n\n## b ##\n", Some("## a\n\n## b\n")),
        ("marks", "**a** *b* ~~c~~ `d` <u>e</u>\n", None),
        ("a bold that ends in a space", "<b>a </b>b\n", None),
        ("bold inside a word", "a**b**c\n", None),
        ("marks that cross", "**a *b*** *c*\n", None),
        ("underscores", "__a__ _b_ c_d_e\n", Some("**a** *b* c_d_e\n")),
        ("code with a backtick", "`` a`b `` and `` ` ``\n", Some("``a`b`` and `` ` ``\n")),
        ("links", "[a](https://a.example/x?a=1&b=2 \"t\") [**b**](</a b>) [c](#d)\n", None),
        ("a link by its label, and an address by itself",
            "[a] <https://a.example/>\n\n[a]: /b \"t\"\n",
            Some("[a](/b \"t\") [https://a.example/](https://a.example/)\n")),
        ("an address no document holds", "[a](javascript:alert(1)) ![b](//c.example/d.png)\n", Some("a b\n")),
        ("signs that stand for nothing",
            "\\# a \\*b\\* 1 \\< 2 &amp;amp; \\[c\\] a_b\n", Some("\\# a \\*b\\* 1 < 2 &amp;amp; \\[c\\] a_b\n")),
        ("signs that start a line", "\\- a\\\n1\\. b\\\n\\> c\\\n\\+ d\\\n\\=\n", None),
        ("spaces at the edges", "&#32;a  b&#32;\n", None),
        ("a bullet list", "- a\n- b\n  - c\n\n  d\n- <p></p>\n", None),
        ("an ordered list", "3. a\n4. b\n", None),
        ("an ordered list from a number Markdown has none for",
            "<ordered-list start={-1}>\n1. a\n</ordered-list>\n", None),
        ("a task list", "- [ ] a\n- [x] b\n  - [ ] c\n", None),
        ("two lists side by side", "- a\n\n* b\n\n- [ ] c\n\n1. d\n\n1) e\n", None),
        ("a list with no item", "<bullet-list>\n</bullet-list>\n", None),
        ("an item that starts with a list", "-\n  - a\n", None),
        ("a quote", "> a\n>\n> - b\n\n>\n", None),
        ("a line that goes on under a quote", "> a\nb\n", Some("> a b\n")),
        ("code", "```rust\nfn a() {}\n\n  b\n```\n", None),
        ("code with a fence in it", "````\n```\na\n```\n````\n", None),
        ("code that is indented", "    a\n      b\n", Some("```\na\n  b\n```\n")),
        ("code with a comment on it",
            "<code-block language=\"rust\">\nlet <comment thread=\"t1\">a</comment> = b \\< c;\n</code-block>\n", None),
        ("a rule", "a\n\n---\n\n- ___\n", None),
        ("images", "![a](/a.png \"t\")\n\n<image src=\"/b.png\" alt=\"\" />\n\n<image attachment=\"att_1\" alt=\"c\" />\n", None),
        ("an image in a sentence", "see ![a](/a.png) here\n", Some("see\n\n![a](/a.png)\n\nhere\n")),
        ("a file", "<file attachment=\"att_1\" name=\"a &quot;b&quot;.pdf\" />\n", None),
        ("a callout and a toggle",
            "<callout icon=\"💡\">\na\n\n- b\n</callout>\n\n<toggle open>\n</toggle>\n\n<toggle open={false}>\nc\n</toggle>\n", None),
        ("a callout on one line", "<callout>a</callout> b\n", Some("<callout>\na\n</callout>\n\nb\n")),
        ("a callout on a line of its own", "<callout>a</callout>\n", Some("<callout>\na\n</callout>\n")),
        ("blocks of a project's",
            "<InvoiceCard invoice=\"inv_1\" count={2} extra={{\"a\":[1,\"}\"]}} />\n\n<Panel title=\"t\">\na\n</Panel>\n", None),
        ("a block's number and flag in quotes",
            "<InvoiceCard invoice=\"1\" count=\"2\" shown=\"false\"/>\n",
            Some("<InvoiceCard invoice=\"1\" count={2} shown={false} />\n")),
        ("a mention, a link to a row and a comment",
            "<mention table=\"Page\" key=\"pg_1\" /> <row-link table=\"Page\" key=\"pg_2\">a **b**</row-link> <comment thread=\"t1\">c</comment>\n", None),
        ("two comments that cross",
            "<comment thread=\"1\">a<comment thread=\"2\">b</comment></comment><comment thread=\"2\">c</comment>\n", None),
        ("a table", "| Item | Price |  |\n| --- | ---: | :---: |\n| Tea | 3 | **x** |\n|  |  |  |\n", None),
        ("a pipe, a line break and a mention in a cell",
            "| a \\| b | `c\\|d` |\n| --- | --- |\n| e<br>f | <mention table=\"Page\" key=\"pg\\|1\" /> &#32; |\n",
            None),
        ("a table as people write one",
            "a:\na|b\n| c | d |\n|:-|-|\ne\nf|g|h\n\ni",
            Some("a: a|b\n\n| c | d |\n| :--- | --- |\n| e |  |\n| f | g |\n\ni\n")),
        ("a table that says more than its lines can",
            "<table headerRow={false} headerColumn={true} widths={[120,null]}>\n| a | b |\n| --- | --- |\n| c | d |\n</table>\n",
            None),
        ("a table with nothing in it",
            "<table>\n</table>\n\n<table headerRow={false}>\n</table>\n", None),
        ("a table's tag with more in it than a table",
            "<table widths=\"wide\" border={1}>\na\n\n| b |\n| - |\n\n- c\n</table>\n",
            Some("| b |\n| --- |\n\na\n\n- c\n")),
        ("a table in an item and in a quote",
            "- | a |\n  | --- |\n  | b |\n\n> | c |\n> | --- |\n", None),
        ("words that look like a table",
            "a | b\\\n\\--- | ---\n\n| c |\n\n\\- | -\n\n- a | b\n\n  - | -\n", None),
        ("columns",
            "<columns>\n<column width={30}>\n# a\n</column>\n\n<column>\n- b\n\n| c |\n| --- |\n</column>\n</columns>\n\n<columns>\n</columns>\n",
            None),
        ("a block straight in columns, and columns in none",
            "<columns>\na\n\n- b\n</columns>\n\n<column>c</column><column>d</column>\n",
            Some("<columns>\n<column>\na\n</column>\n\n<column>\n- b\n</column>\n</columns>\n\n<columns>\n<column>\nc\n</column>\n\n<column>\nd\n</column>\n</columns>\n")),
        ("tags that are no tags of this form",
            "<div class=\"a\">b</div> <u>c <script>d</script>\n",
            Some("\\<div class=\"a\">b\\</div> \\<u>c \\<script>d\\</script>\n")),
    ]
}

#[test]
fn every_text_form_reads_and_writes_as_the_file_says() {
    let spec = spec();
    let schema = support::schema();
    let mut made = Vec::new();
    for (name, text, written) in texts() {
        let doc = markdown::parse(text, &spec);
        let mut case = Map::new();
        case.insert("name".into(), json!(name));
        case.insert("spec".into(), schema.clone());
        case.insert("markdown".into(), json!(text));
        case.insert("doc".into(), doc.to_json());
        if let Some(written) = written {
            case.insert("written".into(), json!(written));
        }
        made.push(Value::Object(case));
    }
    let ids = "<!-- id: 0@1 -->\n# a\n\n<!-- id: 1@1 -->\n- <!-- id: 2@1 -->\n  <!-- id: 3@1 -->\n  b\n- [x] <!-- id: 4@1 -->\n  c\n";
    let ids_written = "<!-- id: 0@1 -->\n# a\n\n<!-- id: 1@1 -->\n- <!-- id: 2@1 -->\n  <!-- id: 3@1 -->\n  b\n\n* [x] <!-- id: 4@1 -->\n  c\n";
    made.push(json!({
        "name": "the ids of blocks and of items", "spec": schema, "markdown": ids, "ids": true,
        "doc": markdown::parse(ids, &spec).to_json(), "written": ids_written
    }));
    let ids = "<!-- id: 0@1 -->\n<table headerColumn={true} columns={[\"1@1\",\"2@1\"]} rows={[\"3@1\",null]}>\n| a | b |\n| --- | --- |\n| c | d |\n</table>\n\n<!-- id: 4@1 -->\n| e |\n| --- |\n";
    made.push(json!({
        "name": "the ids of a table, its columns and its rows", "spec": schema, "markdown": ids,
        "ids": true, "doc": markdown::parse(ids, &spec).to_json()
    }));
    if updating() {
        keep("markdown.json", &made);
    }
    let kept = kept("markdown.json");
    assert_eq!(kept, made, "UPDATE_RICHTEXT=1 writes the file");
    for case in &kept {
        let spec = Spec::of_schema(&case["spec"], support::holds);
        let text = case["markdown"].as_str().expect("a text");
        let read = markdown::parse(text, &spec);
        assert_eq!(read.to_json(), case["doc"], "{}", case["name"]);
        assert_eq!(check(&case["doc"], &spec), [], "{}", case["name"]);
        let written = markdown::render(
            &Doc::of_json(&case["doc"], &spec),
            case["ids"] == true,
            &spec,
        );
        let want = case.get("written").and_then(Value::as_str).unwrap_or(text);
        assert_eq!(written, want, "{}", case["name"]);
        assert!(
            markdown::parse(&written, &spec).same(&read, &spec),
            "{}",
            case["name"]
        );
    }
}
