//! Definition checks and the identity of the values covered by a check.
#[path = "support/soft.rs"]
mod soft;
mod support;

use serde_json::{json, Value};
use soft::Soft;
use superschematic_rules::{FieldSpec, TypeSpec, UseSpec};
use superschematic_rules_behaviors::{checklist::NAME, core};
use support::{caller, changed, define, refused, result, rule, veto_of, Host};

fn release(config: Value) -> TypeSpec {
    TypeSpec::new("Release")
        .with_field(FieldSpec::new("build", "number"))
        .with(UseSpec::on_type(NAME, config))
        .with(UseSpec::on_field(
            "status",
            "Workflow",
            json!({
                "states":["released","draft"], "initial":"draft",
                "transitions":[{"from":"draft","to":"released"}]
            }),
        ))
}

fn config() -> Value {
    json!({"items":{"qa":{"resetOn":["build"]}}, "gates":{"released":["qa"]}, "frozenIn":["released"]})
}

#[test]
fn gates_are_checked_against_the_selected_workflow_and_own_fields() {
    define(&core(), &release(config())).unwrap();
    for (member, value, why) in [
        ("gates", json!({"draft":["qa"]}), "initial state"),
        ("gates", json!({"released":["other"]}), "unknown item"),
        ("frozenIn", json!(["archived"]), "unknown Workflow state"),
        (
            "items",
            json!({"qa":{"resetOn":["ghost"]}}),
            "unknown field",
        ),
    ] {
        let mut c = config();
        c[member] = value;
        let problem = rule(&core(), &release(c), NAME);
        assert!(problem.contains(why), "{problem}");
    }
}

fn checked(build: Value) -> Host {
    let mut host = Host::new(core(), release(config()));
    let alice = caller("alice", &[]);
    changed(host.create(&alice, "r", json!({"build":build})));
    for (item, evidence) in [("unknown", "run"), ("qa", "   ")] {
        let error = refused(host.invoke(
            &alice,
            "r",
            NAME,
            "recordCheck",
            json!({"item":item,"complete":true,"evidence":evidence}),
        ));
        assert_eq!(error["code"], "invalid_argument");
    }
    changed(host.invoke(
        &alice,
        "r",
        NAME,
        "recordCheck",
        json!({"item":"qa","complete":true,"evidence":"run"}),
    ));
    host
}

#[test]
fn an_equivalent_number_stays_checked_even_on_a_frozen_release() {
    let mut host = checked(json!(1));
    let alice = caller("alice", &[]);
    changed(host.invoke(
        &alice,
        "r",
        "status",
        "transition",
        json!({"to":"released"}),
    ));
    changed(host.update(&alice, "r", json!({"build":1.0})));
    let checks = result(host.invoke(&alice, "r", NAME, "getChecklist", json!({})));
    assert_eq!(checks["missing"]["released"], json!([]));
    assert_eq!(checks["checks"][0]["complete"], true);
    assert_eq!(
        veto_of(host.update(&alice, "r", json!({"build":2}))).0,
        "checks_closed"
    );
}

#[test]
fn distinct_large_integer_inputs_invalidate_the_check() {
    let mut host = checked(json!(9_007_199_254_740_992_i64));
    let alice = caller("alice", &[]);
    changed(host.update(&alice, "r", json!({"build":9_007_199_254_740_993_i64})));
    let (code, details) = veto_of(host.invoke(
        &alice,
        "r",
        "status",
        "transition",
        json!({"to":"released"}),
    ));
    assert_eq!(code, "checks_missing");
    assert_eq!(details["missing"], json!(["qa"]));
}

#[test]
fn significant_decimal_digits_are_never_rounded_away() {
    let mut host = checked(json!(1));
    let patch = serde_json::from_str(r#"{"build":1.0000000000000001}"#).unwrap();
    let alice = caller("alice", &[]);
    changed(host.update(&alice, "r", patch));
    let checks = result(host.invoke(&alice, "r", NAME, "getChecklist", json!({})));
    assert_eq!(checks["missing"]["released"], json!(["qa"]));
}

/// A check stays over a delete and a restore, unless the restore's patch
/// changes what the check was of, which a frozen state refuses (#1360).
#[test]
fn a_restores_patch_resets_the_checks_it_invalidates() {
    let alice = caller("alice", &[]);
    let checked = |patch| {
        let mut host = Soft::new(core(), [release(config())]);
        host.create("Release", &alice, 1, "r", json!({"build": 1}))
            .unwrap();
        let check = json!({"item": "qa", "complete": true, "evidence": "run"});
        host.call("Release", &alice, 2, "r", "Checklist.recordCheck", check)
            .unwrap();
        host.delete("Release", &alice, 3, "r").unwrap();
        host.restore("Release", &alice, 4, "r", patch).unwrap();
        let moved = host.call(
            "Release",
            &alice,
            5,
            "r",
            "status.transition",
            json!({"to": "released"}),
        );
        (host, moved)
    };
    let (_, moved) = checked(json!({"build": 2}));
    soft::vetoed(moved);
    let (mut host, moved) = checked(json!({}));
    moved.unwrap();
    host.delete("Release", &alice, 6, "r").unwrap();
    soft::vetoed(host.restore("Release", &alice, 7, "r", json!({"build": 2})));
    host.restore("Release", &alice, 7, "r", json!({})).unwrap();
}
