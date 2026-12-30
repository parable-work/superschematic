//! What a field's document may be (#1348). The cases every language's checker
//! answers the same run in rules-behaviors, against the core's own validator.

mod support;

use serde_json::{json, Value};
use superschematic_rules_document::check;

fn found(content: Value) -> Vec<(String, &'static str)> {
    let doc = json!({ "type": "doc", "content": content });
    check(&doc, &support::spec())
        .into_iter()
        .map(|problem| (problem.path, problem.code.as_str()))
        .collect()
}

fn text(marks: Value) -> Value {
    json!([{ "type": "paragraph", "content": [{ "type": "text", "text": "a", "marks": marks }] }])
}

#[test]
fn each_kind_of_problem_is_found_at_its_place() {
    let at = |path: &str, code: &'static str| vec![(path.to_owned(), code)];
    assert_eq!(found(json!([])), []);
    assert_eq!(
        found(json!([{ "type": "video" }])),
        at("/content/0", "unknown_type")
    );
    assert_eq!(
        found(json!([{ "type": "text", "text": "a" }])),
        at("/content/0", "wrong_place")
    );
    assert_eq!(
        found(json!([{ "type": "listItem" }])),
        at("/content/0", "wrong_place")
    );
    assert_eq!(
        found(json!([{ "type": "heading", "attrs": { "level": 7 } }])),
        at("/content/0/attrs/level", "bad_attr")
    );
    assert_eq!(
        found(json!([{ "type": "InvoiceCard" }])),
        at("/content/0/attrs/invoice", "bad_attr")
    );
    let twice = json!({ "type": "paragraph", "attrs": { "id": "a" } });
    assert_eq!(
        found(json!([twice, twice])),
        at("/content/1/attrs/id", "duplicate_id")
    );
    let mark = "/content/0/content/0/marks";
    assert_eq!(
        found(text(json!([{ "type": "bold" }, { "type": "bold" }]))),
        at(&format!("{mark}/1"), "duplicate_mark")
    );
    assert_eq!(
        found(text(json!([{ "type": "blink" }]))),
        at(&format!("{mark}/0"), "unknown_mark")
    );
    let link = json!([{ "type": "link", "attrs": { "href": "java\nscript:alert(1)" } }]);
    assert_eq!(
        found(text(link)),
        at(&format!("{mark}/0/attrs/href"), "bad_url")
    );
}

#[test]
fn a_document_past_its_size_or_its_depth_is_one_problem() {
    let many: Vec<Value> = (0..20_500)
        .map(|_| json!({ "type": "paragraph" }))
        .collect();
    assert_eq!(
        found(Value::Array(many)),
        [("/content/20000".to_owned(), "too_large")]
    );
    let mut deep = json!({ "type": "paragraph" });
    for _ in 0..60 {
        deep = json!({ "type": "blockquote", "content": [deep] });
    }
    let path = "/content/0".repeat(33);
    assert_eq!(found(json!([deep])), [(path, "too_deep")]);
}

#[test]
fn a_table_has_a_cell_in_each_row_for_each_column() {
    let node = |kind: &str, content: Vec<Value>| json!({ "type": kind, "content": content });
    let column = json!({ "type": "tableColumn" });
    let row = |cells: usize| node("tableRow", vec![json!({ "type": "tableCell" }); cells]);
    let table = |parts: Vec<Value>| json!([node("table", parts)]);
    let columns = |count: usize| vec![column.clone(); count];
    let with = |mut parts: Vec<Value>, more: Vec<Value>| {
        parts.extend(more);
        table(parts)
    };
    let at = |path: &str, code: &'static str| vec![(path.to_owned(), code)];
    let bad = |path: &str| at(path, "bad_table");

    // An empty one is one, and so is one of 64 columns.
    assert_eq!(found(table(vec![])), []);
    assert_eq!(found(json!([{ "type": "table", "content": 7 }])).len(), 1);
    assert_eq!(found(with(columns(2), vec![row(2), row(2)])), []);
    assert_eq!(found(with(columns(64), vec![row(64)])), []);
    // No more, no fewer, and then its rows are not looked at for it.
    let table_at = "/content/0";
    assert_eq!(
        found(with(columns(65), vec![row(65), row(2)])),
        bad(table_at)
    );
    assert_eq!(found(table(columns(2))), bad(table_at));
    assert_eq!(found(table(vec![row(1), row(0)])), bad(table_at));
    // A row too short, too wide, and with no content that is a list.
    assert_eq!(
        found(with(columns(2), vec![row(1), row(2), row(3)])),
        [bad("/content/0/content/2"), bad("/content/0/content/4")].concat()
    );
    let no_list = json!({ "type": "tableRow" });
    assert_eq!(
        found(with(columns(1), vec![no_list])),
        bad("/content/0/content/1")
    );
    // A column after a row has no place and counts as one all the same.
    assert_eq!(
        found(table(vec![column.clone(), row(2), column.clone(), row(1)])),
        [
            at("/content/0/content/2", "wrong_place"),
            bad("/content/0/content/3")
        ]
        .concat()
    );
    // What is no part of one, and the parts of one anywhere else.
    let para = json!({ "type": "paragraph" });
    assert_eq!(
        found(table(vec![para.clone()])),
        [bad(table_at), at("/content/0/content/0", "wrong_place")].concat()
    );
    let odd = node("tableRow", vec![para.clone()]);
    assert_eq!(
        found(with(columns(1), vec![odd])),
        at("/content/0/content/1/content/0", "wrong_place")
    );
    for part in ["tableColumn", "tableRow", "tableCell"] {
        assert_eq!(
            found(json!([{ "type": part }])),
            at(table_at, "wrong_place")
        );
        let quoted = json!([{ "type": "blockquote", "content": [{ "type": part }] }]);
        assert_eq!(found(quoted), at("/content/0/content/0", "wrong_place"));
    }
    // A cell holds text, not blocks, and a column of a table nothing.
    let full = node("tableRow", vec![node("tableCell", vec![para])]);
    assert_eq!(
        found(with(columns(1), vec![full])),
        at("/content/0/content/1/content/0/content/0", "wrong_place")
    );
    let attrs = json!([{
        "type": "table",
        "attrs": { "headerRow": 1, "border": 2 },
        "content": [
            { "type": "tableColumn", "attrs": { "align": "middle", "width": 10_001 } },
            { "type": "tableRow", "attrs": { "id": "r" }, "content": [{ "type": "tableCell" }] }
        ]
    }]);
    let codes: Vec<_> = found(attrs).into_iter().map(|(_, code)| code).collect();
    assert_eq!(codes, ["unknown_attr", "bad_attr", "bad_attr", "bad_attr"]);
}

#[test]
fn columns_hold_columns() {
    let column =
        json!({ "type": "column", "attrs": { "width": 100 }, "content": [{ "type": "table" }] });
    let columns = |content: Value| json!([{ "type": "columns", "content": content }]);
    assert_eq!(found(columns(json!([column, column]))), []);
    assert_eq!(found(columns(json!([]))), []);
    let at = |path: &str, code: &'static str| vec![(path.to_owned(), code)];
    assert_eq!(found(json!([column])), at("/content/0", "wrong_place"));
    assert_eq!(
        found(columns(json!([{ "type": "paragraph" }]))),
        at("/content/0/content/0", "wrong_place")
    );
    assert_eq!(
        found(columns(
            json!([{ "type": "column", "attrs": { "width": 0 } }])
        )),
        at("/content/0/content/0/attrs/width", "bad_attr")
    );
}
