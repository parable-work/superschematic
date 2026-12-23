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
