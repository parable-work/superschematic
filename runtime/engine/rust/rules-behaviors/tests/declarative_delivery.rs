//! The reminder example run through the core, including refusal paths
//! that a normal deadline worker never sends to the core.

mod support;

use serde_json::{json, Value};
use superschematic_rules::{Action, TypeSpec, UseSpec};
use superschematic_rules_behaviors::{core_declaring, Declarative};
use support::{caller, changed, define, refused, Host, START};

const USE: &str = "tasks.Reminders";

fn reminder() -> Value {
    let scenario: Value =
        serde_json::from_str(include_str!("../../rules-testkit/examples/reminders.json")).unwrap();
    scenario["declarations"][0].clone()
}

fn tasks(doc: Value) -> Host {
    let core = core_declaring(&[doc]).unwrap();
    let spec = TypeSpec::new("Task")
        .with(UseSpec::on_type(USE, None))
        .with(UseSpec::on_type("Lease", None));
    define(&core, &spec).unwrap();
    let mut host = Host::new(core, spec);
    changed(host.create(&caller("alice", &[]), "t", json!({})));
    host
}

#[test]
fn the_payload_can_capture_an_earlier_calls_result() {
    let mut doc = reminder();
    doc["events"][0]["payloadSchema"] = json!({
        "type": "object", "properties": {"token": {"type":"integer"}},
        "required": ["token"], "additionalProperties": false
    });
    doc["rules"]["operations"]["schedule"]["effects"] = json!([
        {"call": {"use":"Lease","operation":"acquire","as":"lease"}},
        {"emit": {"kind":"reminderSet","payload":{"token":{"result":"lease","path":"/token"}}}}
    ]);
    let mut host = tasks(doc);
    let changes = changed(host.invoke(
        &caller("alice", &[]),
        "t",
        USE,
        "schedule",
        json!({"delayMs":100,"message":"review"}),
    ));
    assert_eq!(changes.events.len(), 1);
    assert_eq!(changes.events[0].payload, json!({"token":1}));
}

#[test]
fn invalid_delays_and_payloads_undo_even_an_earlier_emit() {
    let mut host = tasks(reminder());
    let row = host.row("t").clone();
    for (now, delay, message, reason) in [
        (START, 0_i64, "review", "afterMs"),
        (START, -1, "review", "afterMs"),
        (START, 31_536_000_001, "review", "afterMs"),
        (i64::MAX, 1, "review", "afterMs"),
        (START, 20, "", "/message"),
        (START, 20, &"x".repeat(65536), "65536 bytes"),
    ] {
        let err = refused(host.invoke_at(
            &caller("alice", &[]),
            now,
            "t",
            USE,
            "schedule",
            json!({"delayMs":delay,"message":message}),
        ));
        assert_eq!(err["code"], "invalid_argument", "{err}");
        assert!(err["message"].as_str().unwrap().contains(reason), "{err}");
        assert!(host.memory.events.is_empty());
        assert!(host.memory.armed.is_empty());
        assert_eq!(host.row("t"), &row);
    }
}

#[test]
fn a_worker_may_only_deliver_a_declared_deadline_with_a_valid_snapshot() {
    let mut host = tasks(reminder());
    for (name, payload) in [
        ("reminderSet", json!({"recipient":"alice"})),
        ("unknown", json!({})),
        ("reminderDue", json!({"recipient":"alice","message":false})),
        (
            "reminderDue",
            json!({"recipient":"alice","message":"draft","extra":1}),
        ),
    ] {
        let err = refused(host.run(
            &caller("worker", &[]),
            START,
            Action::Deadline {
                key: "t".into(),
                use_id: USE.into(),
                name: name.into(),
                at: START,
                payload,
            },
        ));
        assert_eq!(err["code"], "invalid_argument", "{err}");
        assert!(host.memory.events.is_empty());
    }
}

#[test]
fn invalid_event_declarations_and_references_fail_before_execution() {
    for (path, value, reason) in [
        ("/events/0/kind", json!("reminderDue"), "twice"),
        ("/events/0/kind", json!("user.kind"), "camelCase"),
        ("/events/0/payloadSchema", json!({}), "object schema"),
        (
            "/events/0/payloadSchema/additionalProperties",
            json!(true),
            "additionalProperties",
        ),
        (
            "/events/0/payloadSchema/properties/recipient/type",
            json!("not-a-type"),
            "supported type",
        ),
        ("/armsDeadlines", json!(false), "armsDeadlines"),
        ("/operations/0/writes", json!(false), "does not write"),
        (
            "/rules/operations/schedule/effects/0/emit/kind",
            json!({"param":"kind"}),
            "declared event",
        ),
        (
            "/rules/operations/schedule/effects/0/emit/payload",
            json!({}),
            "requires recipient",
        ),
        (
            "/rules/operations/schedule/effects/0/emit/payload/recipient",
            json!(true),
            "payloadSchema",
        ),
        (
            "/rules/operations/schedule/effects/1/arm/afterMs",
            json!(0),
            "afterMs",
        ),
        (
            "/rules/operations/cancel/effects",
            json!(vec![json!({"clear":{"kind":"reminderDue"}}); 17]),
            "limit of 16",
        ),
    ] {
        let mut doc = reminder();
        *doc.pointer_mut(path).unwrap() = value;
        let error = Declarative::from_document(&doc).unwrap_err();
        assert!(error.contains(reason), "{path}: {error}");
    }
    let mut doc = reminder();
    doc["hearsChanges"] = json!(true);
    doc["rules"]["reactions"] = json!([{"when":{}, "then":[{"clear":{"kind":"reminderDue"}}]}]);
    assert!(Declarative::from_document(&doc)
        .unwrap_err()
        .contains("only in writing operations"));
}
