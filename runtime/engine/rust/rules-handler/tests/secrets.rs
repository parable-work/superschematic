//! A `Secret<T>` field in development mode, over the rows a test holds in
//! memory: a write takes one, no answer, refusal or read holds or is asked by
//! one, and a config that has a behavior answer one is refused at define.

mod common;

use common::Host;
use serde_json::{json, Value};
use superschematic_rules::Code;
use superschematic_rules_handler::Request;

fn text(name: &str) -> Value {
    json!({"name": name, "typeRef": {"name": "string"}})
}

fn secret(name: &str) -> Value {
    json!({"name": name, "typeRef": {"name": "string"}, "secret": true, "unique": true})
}

fn request(value: Value) -> Request {
    serde_json::from_value(value).expect("a request")
}

fn doors() -> Host {
    let mut host = Host::new();
    host.publish(json!({"name": "Door", "fields": [
        text("name"), secret("pin"),
        {"name": "code", "typeRef": {"name": "string"}, "encryptedAtRest": true},
        {"name": "behind", "typeRef": {"name": "Door"}, "relation": {"type": "Door"}, "secret": true},
        {"name": "deletedAt", "typeRef": {"name": "Temporal.DateTime"}}
    ]}));
    host
}

#[test]
fn a_write_takes_a_secret_and_no_answer_holds_one() {
    let mut host = doors();
    let row = json!({"name": "front", "pin": "4711", "code": "0815"});
    let door = host.create("Door", row).expect("the door");
    let id = door["id"].as_str().expect("a key").to_owned();
    assert_eq!(door["name"], "front");
    let updated = host
        .update("Door", &id, json!({"pin": "4712"}))
        .expect("a new pin");
    let read = host.get("Door", &id).expect("the door");
    for answer in [&door, &updated, &read] {
        assert_eq!((answer.get("pin"), answer.get("code")), (None, None));
    }
    // The write was made: the pin before it is another door's to hold, and
    // the one after is not.
    host.create("Door", json!({"name": "back", "pin": "4711"}))
        .expect("a pin no door holds");
    let refused = host
        .create("Door", json!({"name": "side", "pin": "4712"}))
        .expect_err("a pin a door holds");
    assert_eq!(refused.code, Code::Conflict);
    assert_eq!(
        refused.message,
        format!("Door {id} holds pin, which is unique")
    );
}

#[test]
fn no_read_is_asked_by_a_secret() {
    let mut host = doors();
    host.create("Door", json!({"name": "front", "pin": "4711"}))
        .expect("the door");
    for (asked, why) in [
        (
            json!({"kind": "list", "type": "Door", "filter": {"pin": {"eq": "4711"}}}),
            "filter of Door: pin is secret, and a read is asked by no secret",
        ),
        (
            json!({"kind": "list", "type": "Door", "filter": {"code": {"isNull": true}}}),
            "filter of Door: code is secret, and a read is asked by no secret",
        ),
        (
            json!({"kind": "list", "type": "Door", "filter": {"behind": {"name": {"eq": "back"}}}}),
            "filter of Door: behind is secret, and a read is asked by no secret",
        ),
        (
            json!({"kind": "list", "type": "Door", "sort": [{"field": "pin"}]}),
            "sort of Door: pin is secret, and a read is asked by no secret",
        ),
        (
            json!({"kind": "aggregate", "type": "Door", "groupBy": [{"field": "pin"}]}),
            "aggregate of Door: pin is secret, and a read is asked by no secret",
        ),
        (
            json!({"kind": "aggregate", "type": "Door", "measures": [{"name": "most", "op": "max", "field": "pin"}]}),
            "aggregate of Door: measure most: pin is secret, and a read is asked by no secret",
        ),
    ] {
        let refused = host.refused(&request(asked));
        assert_eq!(refused.code, Code::InvalidArgument);
        assert_eq!(refused.message, why);
    }
}

#[test]
fn a_config_that_answers_a_secret_is_refused() {
    let mut host = Host::new();
    let page = |behavior: Value| {
        json!({"name": "Page", "behaviors": [behavior], "fields": [
            text("title"), secret("pin"),
            {"name": "parent", "typeRef": {"name": "Page"}, "relation": {"type": "Page"}}
        ]})
    };
    let tree = |label: &str| {
        page(
            json!({"name": "Tree", "implements": true, "config": {"parent": "parent", "label": label}}),
        )
    };
    let shared = |field: &str| {
        page(
            json!({"name": "Collaborative", "implements": true, "config": {"fields": ["title", field]}}),
        )
    };
    for (document, why) in [
        (
            tree("pin"),
            "label pin is secret, and tree.ancestors and tree.subtree answer the label",
        ),
        (
            shared("pin"),
            "fields: pin is secret, which cannot be collaborative",
        ),
    ] {
        let refused = host.refused(&Request::Define { document });
        assert_eq!(refused.code, Code::InvalidSchema, "{refused:?}");
        assert!(refused.message.contains(why), "{refused:?}");
    }
    host.ok(&Request::Define {
        document: tree("title"),
    });
}
