//! A declaration that starts a job in one command. The same guard,
//! parameter and lease checks apply to each step as to a caller's request.

#[path = "support/soft.rs"]
mod soft;
mod support;

use serde_json::{json, Value};
use soft::Soft;
use superschematic_rules::{Action, FieldSpec, TypeSpec, UseSpec};
use superschematic_rules_behaviors::{core_declaring, Declarative};
use support::{caller, changed, define, object, refused, result, rule, veto_of, Host, START};

const STARTER: &str = "test.Starter";

fn declaration(rules: Value) -> Value {
    json!({
        "name": STARTER,
        "operations": [{
            "name": "start", "writes": true,
            "paramsSchema": {"type": "object", "additionalProperties": false}
        }],
        "rules": {"operations": {"start": rules}}
    })
}

fn start() -> Value {
    json!({
        "effects": [
            {"call": {"use": "Lease", "operation": "acquire", "as": "lease"}},
            {"call": {"use": "status", "operation": "transition",
                      "params": {"to": "running"}, "leaseFrom": "lease"}},
            {"call": {"use": "Budget", "operation": "reserve", "as": "budget",
                      "params": {"meter": "cpuSeconds"}, "leaseFrom": "lease"}}
        ],
        "result": {
            "token": {"result": "lease", "path": "/token"},
            "reserved": {"result": "budget", "path": "/reserved/cpuSeconds"}
        }
    })
}

fn job() -> TypeSpec {
    TypeSpec::new("Job")
        .with_field(FieldSpec::new("title", "string"))
        .with(UseSpec::on_type(STARTER, None))
        .with(UseSpec::on_type("Lease", json!({
            "ttlMs": 30000, "requireToken": true, "directPermission": "jobs.direct"
        })))
        .with(UseSpec::on_field("status", "Workflow", json!({
            "states": ["queued", "running", "done"],
            "transitions": [{"from": "queued", "to": "running"}, {"from": "running", "to": "done"}]
        })))
        .with(UseSpec::on_type("Budget", json!({
            "meters": {"cpuSeconds": {"limit": 600, "reserve": 60}}
        })))
}

fn jobs(rules: Value, used: i64) -> Host {
    let core = core_declaring(&[declaration(rules)]).expect("declaration");
    let spec = job();
    define(&core, &spec).expect("define");
    let mut host = Host::new(core, spec);
    let alice = caller("alice", &[]);
    changed(host.create(&alice, "j", json!({})));
    changed(host.invoke(
        &alice,
        "j",
        "Budget",
        "recordUsage",
        json!({
            "meter": "cpuSeconds", "amount": used
        }),
    ));
    host
}

#[test]
fn one_version_one_new_lease_and_one_reservation() {
    let mut host = jobs(start(), 540);
    let before = host.row("j").version;
    // The caller can also present the old token on the outer command.
    // Only the two calls that ask for it get the newly issued token.
    let answer = result(host.run_presenting(
        &caller("alice", &[]),
        START,
        Action::Operation {
            key: "j".into(),
            use_id: STARTER.into(),
            operation: "start".into(),
            params: json!({}),
        },
        object(json!({"Lease": {"token": 0}})),
    ));
    assert_eq!(answer, json!({"token": 1, "reserved": 60}));
    assert_eq!(host.row("j").version, before + 1);
    assert_eq!(host.row("j").owned["status"]["status"], "running");
    assert_eq!(host.row("j").owned["Lease"]["holder"], "alice");
    assert_eq!(host.row("j").owned["Lease"]["token"], 1);
    assert_eq!(
        host.memory.armed[&("j".into(), "Lease".into(), "expire".into())],
        START + 30000
    );
    assert_eq!(
        host.sub_rows("j", "Budget", "meters")[0].values["reserved"],
        60
    );
}

#[test]
fn over_limit_refuses_the_whole_command() {
    let mut host = jobs(start(), 550);
    let before = host.row("j").clone();
    let meters = host.memory.sub_rows.clone();
    let armed = host.memory.armed.clone();
    let events = host.memory.events.clone();
    let (code, details) =
        veto_of(host.invoke(&caller("alice", &[]), "j", STARTER, "start", json!({})));
    assert_eq!(code, "over_limit");
    assert_eq!(details["remaining"], 50);
    assert_eq!(host.row("j"), &before);
    assert_eq!(host.memory.sub_rows, meters);
    assert_eq!(host.memory.armed, armed);
    assert_eq!(host.memory.events, events);
}

#[test]
fn a_result_can_supply_a_later_parameter_and_be_returned_whole() {
    let mut rules = start();
    rules["effects"][2]["call"]["params"]["amount"] = json!({"result": "lease", "path": "/token"});
    rules["result"] = json!({"result": "budget"});
    let mut host = jobs(rules, 599);
    let answer = result(host.invoke(&caller("alice", &[]), "j", STARTER, "start", json!({})));
    assert_eq!(answer, json!({"reserved": {"cpuSeconds": 1}}));
}

#[test]
fn the_forwarded_token_is_scoped_to_one_call() {
    let mut rules = start();
    rules["effects"][2]["call"]
        .as_object_mut()
        .unwrap()
        .remove("leaseFrom");
    let mut host = jobs(rules, 540);
    let before = host.row("j").clone();
    let outcome = host.invoke(&caller("alice", &[]), "j", STARTER, "start", json!({}));
    assert_eq!(veto_of(outcome).0, "token_required");
    assert_eq!(host.row("j"), &before);
}

#[test]
fn an_update_does_not_inherit_an_earlier_calls_token() {
    let mut rules = start();
    rules["effects"].as_array_mut().unwrap().push(json!({
        "update": {"title": "Claimed"}
    }));
    let mut host = jobs(rules, 540);
    let before = host.row("j").clone();
    let outcome = host.invoke(&caller("alice", &[]), "j", STARTER, "start", json!({}));
    assert_eq!(veto_of(outcome).0, "token_required");
    assert_eq!(host.row("j"), &before);
}

#[test]
fn a_released_lease_cannot_authorize_a_later_call() {
    let mut rules = start();
    rules["effects"][1] = json!({"call": {
        "use": "Lease", "operation": "release", "leaseFrom": "lease"
    }});
    let mut host = jobs(rules, 540);
    let before = host.row("j").clone();
    let outcome = host.invoke(&caller("alice", &[]), "j", STARTER, "start", json!({}));
    assert_eq!(veto_of(outcome).0, "token_stale");
    assert_eq!(host.row("j"), &before);
}

#[test]
fn directives_still_require_the_callers_permission() {
    let mut rules = start();
    rules["effects"][2]["call"] = json!({"use": "Lease", "operation": "direct",
        "params": {"name": "stop"}, "leaseFrom": "lease"});
    rules["result"] = json!({"result": "lease"});
    let mut host = jobs(rules, 540);
    let before = host.row("j").clone();
    let err = refused(host.invoke(&caller("alice", &[]), "j", STARTER, "start", json!({})));
    assert_eq!(err["code"], "forbidden", "{err}");
    assert_eq!(host.row("j"), &before);
}

#[test]
fn a_missing_result_member_or_bad_target_parameters_abort_the_command() {
    let mut missing = start();
    missing["result"]["token"]["path"] = json!("/absent");
    let mut bad = start();
    bad["effects"][2]["call"]["params"]["amount"] = json!({"result":"lease"});
    for (rules, detail) in [(missing, "/absent"), (bad, "/amount")] {
        let mut host = jobs(rules, 540);
        let before = host.row("j").clone();
        let err = refused(host.invoke(&caller("alice", &[]), "j", STARTER, "start", json!({})));
        assert_eq!(err["code"], "invalid_argument", "{err}");
        assert!(err["message"].as_str().unwrap().contains(detail), "{err}");
        assert_eq!(host.row("j"), &before);
        assert!(host.memory.armed.is_empty());
    }
}

#[test]
fn define_checks_targets_against_real_uses_and_their_row_operations() {
    for (id, operation, reason) in [
        ("Workflow", "transition", "no use Workflow"),
        ("Lease", "expireHolder", "no ordinary row operation"),
        ("status", "absent", "no ordinary row operation"),
        (STARTER, "start", "another use"),
        ("test.Other", "start", "built-in"),
        ("Comments", "post", "no ordinary row operation"),
    ] {
        let mut other = declaration(json!({}));
        other["name"] = json!("test.Other");
        let core = core_declaring(&[
            other,
            declaration(json!({
                "effects": [{"call": {"use": id, "operation": operation}}]
            })),
        ])
        .unwrap();
        let spec = job()
            .with(UseSpec::on_type("test.Other", None))
            .with(UseSpec::on_type("Comments", None));
        let message = rule(&core, &spec, STARTER);
        assert!(message.contains(reason), "{message}");
    }
}

#[test]
fn calls_are_static_bounded_and_ordered() {
    let acquire = json!({"call": {"use": "Lease", "operation": "acquire", "as": "lease"}});
    let calls = vec![json!({"call": {"use": "Lease", "operation": "acquire"}}); 17];
    let cases = [
        (json!({"effects": calls}), "limit of 16"),
        (json!({"effects": [acquire, acquire]}), "repeats the label"),
        (
            json!({"effects": [acquire, {"move":{"to":"running"}}]}),
            "mixes call and move",
        ),
        (
            json!({"effects": [{"call": {"use":"Lease", "operation":{"param":"op"}}}]}),
            "nonempty string",
        ),
        (
            json!({"effects": [{"call": {"use":"Lease", "operation":"acquire", "leaseFrom":"lease"}}, acquire]}),
            "earlier Lease.acquire",
        ),
        (
            json!({"effects": [{"call": {"use":"Lease", "operation":"acquire", "params":{"ttlMs":{"result":"lease"}}}}, acquire]}),
            "no earlier call",
        ),
        (
            json!({"effects": [acquire], "result":{"result":"missing"}}),
            "no earlier call",
        ),
        (
            json!({"effects": [acquire], "result":{"result":"lease","path":"/bad~2"}}),
            "JSON pointer",
        ),
    ];
    for (rules, reason) in cases {
        let error = Declarative::from_document(&declaration(rules)).unwrap_err();
        assert!(error.contains(reason), "{error}");
    }
    let mut doc = declaration(start());
    doc["operations"][0]["beside"] = json!(true);
    assert!(Declarative::from_document(&doc)
        .unwrap_err()
        .contains("beside"));
    let mut doc = declaration(start());
    doc["operations"][0]["asks"] = json!("read");
    assert!(Declarative::from_document(&doc)
        .unwrap_err()
        .contains("read access"));
    let mut doc = declaration(start());
    doc["hearsChanges"] = json!(true);
    doc["rules"]["reactions"] = json!([{"when":{}, "then":[acquire]}]);
    assert!(Declarative::from_document(&doc)
        .unwrap_err()
        .contains("calls an operation"));
}

/// A guard may name restore; one on delete says nothing of a restore, and
/// one on update is asked for a restore that patches the row (#1360).
#[test]
fn a_guard_names_a_restore() {
    let guarded = |on: &str| {
        let document = json!({
            "name": "test.Guarded",
            "vetoes": [{"code": "locked", "description": "The row is locked."}],
            "rules": {"guards": [{
                "on": [on], "require": {"open": {"eq": true}}, "veto": "locked", "message": "it is locked"
            }]}
        });
        let core = core_declaring(&[document]).expect("declaration");
        let spec = TypeSpec::new("Door")
            .with_field(FieldSpec::new("open", "boolean"))
            .with_field(FieldSpec::new("name", "string"))
            .with(UseSpec::on_type("test.Guarded", None));
        let mut host = Soft::new(core, [spec]);
        let who = caller("alice", &[]);
        host.create("Door", &who, 1, "d", json!({"open": on == "delete"}))
            .unwrap();
        host.delete("Door", &who, 2, "d").unwrap();
        (host, who)
    };
    let (mut host, who) = guarded("restore");
    let (code, _) = soft::vetoed(host.restore("Door", &who, 3, "d", json!({})));
    assert_eq!(code, "locked");
    let (mut host, who) = guarded("delete");
    host.restore("Door", &who, 3, "d", json!({"open": false}))
        .unwrap();
    let (mut host, who) = guarded("update");
    let (code, _) = soft::vetoed(host.restore("Door", &who, 3, "d", json!({"name": "Front"})));
    assert_eq!(code, "locked");
    host.restore("Door", &who, 3, "d", json!({})).unwrap();
}
