//! The converter a caller with no draft uses (#1348): held to every case of
//! `runtime/engine/testdata/richtext/markdown.json`, both ways, as the Go
//! binding and `@superschematic/rules` are, with the core's own check of a
//! project's block; and what it says of a value that is no document.

use serde_json::{json, Value};
use superschematic_rules_behaviors::document::{convert_json, from_markdown, to_markdown};

fn cases() -> Vec<Value> {
    let file: Value =
        serde_json::from_str(include_str!("../../../testdata/richtext/markdown.json"))
            .expect("markdown.json");
    file.as_array().expect("a list of cases").clone()
}

#[test]
fn every_recorded_text_form_reads_and_writes_the_same() {
    let cases = cases();
    assert!(cases.len() >= 40, "{} cases", cases.len());
    for case in &cases {
        let name = &case["name"];
        let text = case["markdown"].as_str().expect("a text");
        let ids = case["ids"] == true;
        assert_eq!(
            from_markdown(text, Some(&case["spec"])),
            case["doc"],
            "{name}"
        );
        let want = case["written"].as_str().unwrap_or(text);
        let written = to_markdown(&case["doc"], Some(&case["spec"]), ids);
        assert_eq!(written.as_deref(), Ok(want), "{name}");
        // The ABI's operation is the same two functions.
        let read = convert_json(&json!({ "markdown": text, "spec": case["spec"] }));
        assert_eq!(read, Ok(json!({ "document": case["doc"] })), "{name}");
        let written =
            convert_json(&json!({ "document": case["doc"], "spec": case["spec"], "ids": ids }));
        assert_eq!(written, Ok(json!({ "markdown": want })), "{name}");
    }
}

#[test]
fn a_field_with_no_spec_takes_the_standard_blocks() {
    let text = "<InvoiceCard invoice=\"inv_1\" />\n\n- [x] done\n";
    let read = from_markdown(text, None);
    // A tag of no block of the field's is the text it is.
    assert_eq!(read["content"][0]["type"], "paragraph");
    assert_eq!(read["content"][1]["type"], "taskList");
    assert_eq!(
        to_markdown(&read, None, false).as_deref(),
        Ok("\\<InvoiceCard invoice=\"inv_1\" />\n\n- [x] done\n")
    );
}

#[test]
fn a_value_that_is_no_document_is_refused_with_every_problem() {
    let wrong = json!({ "type": "doc", "content": [
        { "type": "heading", "attrs": { "level": 9 } },
        { "type": "InvoiceCard" }
    ] });
    let refused = to_markdown(&wrong, None, false).expect_err("a refusal");
    assert_eq!(
        refused.to_string(),
        "the value is no document of the field: /content/0/attrs/level: bad_attr; /content/1: unknown_type"
    );
    let optional = json!({ "type": ["object", "null"], "x-rich-text": { "blocks": [] } });
    for value in [
        Value::Null,
        json!("# a"),
        json!({ "type": "page" }),
        json!(12),
    ] {
        let refused = to_markdown(&value, Some(&optional), false).expect_err("a refusal");
        assert_eq!(
            refused.to_string(),
            "the value is no document of the field: not_a_document",
            "{value}"
        );
    }
    let many = json!({ "type": "doc", "content": vec![json!({ "type": "x" }); 23] });
    let refused = to_markdown(&many, None, false).expect_err("a refusal");
    assert_eq!(refused.problems.len(), 23);
    assert!(
        refused
            .to_string()
            .ends_with("/content/19: unknown_type; and 3 more"),
        "{refused}"
    );
}

#[test]
fn an_input_that_is_neither_is_refused_with_what_it_takes() {
    for (input, reason) in [
        (json!({}), "one of the two"),
        (
            json!({ "markdown": "a", "document": { "type": "doc" } }),
            "one of the two",
        ),
        (json!({ "markdown": null }), "markdown is a text"),
        (json!({ "markdown": "a", "spec": "PageBody" }), "an object"),
        (
            json!({ "document": { "type": "doc" }, "ids": 1 }),
            "ids is true or false",
        ),
        (json!({ "document": null }), "not_a_document"),
    ] {
        let refused = convert_json(&input).expect_err("a refusal");
        assert!(refused.contains(reason), "{input}: {refused}");
    }
}
