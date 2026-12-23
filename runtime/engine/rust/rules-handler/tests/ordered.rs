//! Development-mode integration tests for Ordered (#1316): a type defined
//! as a JSON document, with no generated code, whose rows a person orders;
//! a list with no sort reads them in that order, by group where the config
//! names one, a page at a time; the moves and arrange through the handler;
//! a row's position in its Get and List views, which no write of the row
//! sets; and a sort a request gives, which is taken as given.

mod common;

use common::Host;
use serde_json::{json, Value};
use superschematic_rules::Code;
use superschematic_rules_handler::filter::Sort;
use superschematic_rules_handler::Request;

fn row_doc(config: Value) -> Value {
    json!({
        "name": "Row",
        "fields": [
            {"name": "title", "typeRef": {"name": "string"}, "required": true},
            {"name": "sheet", "typeRef": {"name": "string"}}
        ],
        "behaviors": [{"name": "Ordered", "field": "rank", "config": config}]
    })
}

fn make(host: &mut Host, title: &str, sheet: Option<&str>) -> String {
    let created = host
        .create("Row", json!({"title": title, "sheet": sheet}))
        .unwrap_or_else(|refusal| panic!("create {title}: {}", refusal.message));
    created["id"].as_str().expect("an id").to_owned()
}

fn page(host: &mut Host, sort: Vec<Sort>, limit: Option<usize>, cursor: Option<String>) -> Value {
    host.ok(&Request::List {
        type_name: "Row".into(),
        filter: json!({}),
        sort,
        limit,
        cursor,
        deleted: false,
    })
}

// The titles of the type's rows as a list with no sort reads them.
fn titles(host: &mut Host) -> Vec<String> {
    let listed = page(host, Vec::new(), None, None);
    listed["items"]
        .as_array()
        .expect("items")
        .iter()
        .map(|item| item["title"].as_str().unwrap_or_default().to_owned())
        .collect()
}

fn mv(host: &mut Host, id: &str, operation: &str, params: Value) -> Value {
    host.ok(&Request::Operation {
        type_name: "Row".into(),
        id: id.into(),
        use_id: "rank".into(),
        operation: operation.into(),
        params,
        preconditions: serde_json::Map::new(),
        expected_version: None,
    })
}

fn arrange(host: &mut Host, params: Value) -> Value {
    host.ok(&Request::TableOperation {
        type_name: "Row".into(),
        use_id: "rank".into(),
        operation: "arrange".into(),
        params,
    })
}

#[test]
fn a_list_with_no_sort_reads_the_rows_in_the_order_a_person_set() {
    let mut host = Host::new();
    host.publish(row_doc(json!({})));
    let ids: Vec<String> = ["a", "b", "c", "d"]
        .iter()
        .map(|title| make(&mut host, title, None))
        .collect();
    assert_eq!(titles(&mut host), ["a", "b", "c", "d"]);

    let moved = mv(&mut host, &ids[3], "moveBefore", json!({"id": ids[0]}));
    assert!(moved["position"].is_string(), "{moved}");
    assert_eq!(titles(&mut host), ["d", "a", "b", "c"]);
    mv(&mut host, &ids[0], "moveAfter", json!({"id": ids[2]}));
    assert_eq!(titles(&mut host), ["d", "b", "c", "a"]);
    mv(&mut host, &ids[1], "moveToEnd", json!({}));
    mv(&mut host, &ids[2], "moveToStart", json!({}));
    assert_eq!(titles(&mut host), ["c", "d", "a", "b"]);

    // The position is the row's rank, in its Get and List views.
    let got = host.get("Row", &ids[2]).expect("the row");
    assert_eq!(
        got["rank"],
        mv(&mut host, &ids[2], "moveToStart", json!({}))["position"]
    );

    // A page at a time, in the same order.
    let first = page(&mut host, Vec::new(), Some(3), None);
    let next = first["next"].as_str().expect("a next").to_owned();
    let second = page(&mut host, Vec::new(), Some(3), Some(next));
    let read = |listed: &Value| -> Vec<String> {
        listed["items"]
            .as_array()
            .expect("items")
            .iter()
            .map(|item| item["title"].as_str().unwrap_or_default().to_owned())
            .collect()
    };
    assert_eq!(read(&first), ["c", "d", "a"]);
    assert_eq!(read(&second), ["b"]);
    assert_eq!(second["next"], Value::Null);

    // A sort the request gives is taken as given.
    let by_title = page(
        &mut host,
        vec![Sort {
            field: "title".into(),
            desc: true,
        }],
        None,
        None,
    );
    assert_eq!(read(&by_title), ["d", "c", "b", "a"]);

    // arrange puts every row where the list says, writing the fewest.
    let arranged = arrange(&mut host, json!({"ids": [ids[0], ids[1], ids[2], ids[3]]}));
    assert!(
        arranged["moved"]
            .as_array()
            .is_some_and(|moved| moved.len() < 4),
        "{arranged}"
    );
    assert_eq!(titles(&mut host), ["a", "b", "c", "d"]);
}

#[test]
fn rows_read_by_group_and_no_write_sets_a_position() {
    let mut host = Host::new();
    host.publish(row_doc(json!({"within": "sheet"})));
    let b1 = make(&mut host, "b1", Some("s2"));
    let a1 = make(&mut host, "a1", Some("s1"));
    let a2 = make(&mut host, "a2", Some("s1"));
    let b2 = make(&mut host, "b2", Some("s2"));
    let n1 = make(&mut host, "n1", None);
    mv(&mut host, &a2, "moveBefore", json!({"id": a1}));
    // Each sheet's rows together, in their order; the rows of no sheet last.
    assert_eq!(titles(&mut host), ["a2", "a1", "b1", "b2", "n1"]);

    // A row that changes sheet goes to the end of the one it joins.
    host.update("Row", &b1, json!({"sheet": "s1"}))
        .expect("it moves");
    assert_eq!(titles(&mut host), ["a2", "a1", "b1", "b2", "n1"]);
    host.update("Row", &a2, json!({"sheet": "s2"}))
        .expect("it moves");
    assert_eq!(titles(&mut host), ["a1", "b1", "b2", "a2", "n1"]);

    arrange(&mut host, json!({"ids": [a2, b2], "within": "s2"}));
    assert_eq!(titles(&mut host), ["a1", "b1", "a2", "b2", "n1"]);

    // The position is the behavior's.
    let refusal = host
        .update("Row", &n1, json!({"rank": "A"}))
        .expect_err("a write of the position");
    assert_eq!(refusal.code, Code::InvalidInstance, "{}", refusal.message);
    let refusal = host
        .create("Row", json!({"title": "x", "rank": "A"}))
        .expect_err("a create with a position");
    assert_eq!(refusal.code, Code::InvalidInstance, "{}", refusal.message);
    let refusal = host.refused(&Request::Operation {
        type_name: "Row".into(),
        id: n1.clone(),
        use_id: "rank".into(),
        operation: "moveAfter".into(),
        params: json!({"id": a1}),
        preconditions: serde_json::Map::new(),
        expected_version: None,
    });
    assert_eq!(refusal.code, Code::InvalidArgument);
    assert_eq!(
        refusal.message,
        format!("moveAfter: Row {a1} is of another sheet: rows are ordered within one")
    );
}

#[test]
fn a_within_that_names_no_field_is_refused_at_define() {
    let mut host = Host::new();
    // What only the document shows: a list, JSON and a secret.
    for (field, reason) in [
        (
            json!({"name": "tags", "typeRef": {"name": "string", "isArray": true}}),
            "within tags holds a list, a map or JSON, which no one group is told by",
        ),
        (
            json!({"name": "tags", "typeRef": {"name": "Generic.JSON"}}),
            "within tags holds a list, a map or JSON, which no one group is told by",
        ),
        (
            json!({"name": "tags", "typeRef": {"name": "string"}, "secret": true}),
            "within tags is secret: a group is named by what it holds, and a secret is in no table but its own",
        ),
    ] {
        let mut document = row_doc(json!({"within": "tags"}));
        document["fields"].as_array_mut().expect("fields").push(field);
        let refusal = host.refused(&Request::Define { document });
        assert_eq!(refusal.code, Code::InvalidSchema);
        assert!(refusal.message.contains(reason), "{}", refusal.message);
    }
    let refusal = host.refused(&Request::Define {
        document: row_doc(json!({"within": "board"})),
    });
    assert_eq!(refusal.code, Code::InvalidSchema);
    assert!(
        refusal.message.contains(
            "within board is no own field and no to-one relation of Row, so its rows have no group to be ordered in"
        ),
        "{}",
        refusal.message
    );
}
