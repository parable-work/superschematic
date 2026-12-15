//! Exercise the boundary between committing a send and acknowledging it.

mod support;

use serde_json::{json, Value};
use superschematic_rules::{Action, Caller, Outcome, TypeSpec, UseSpec};
use superschematic_rules_behaviors::{core, external_action::NAME};
use support::{caller, changed, define, refused, result, veto_of, Host, START};

fn config(recovery: &str) -> Value {
    json!({
        "recovery": recovery, "leaseMs": 1000,
        "requestPermission": "jobs.request", "workerPermission": "jobs.send",
        "reviewPermission": "jobs.review"
    })
}

fn spec(policy: Value) -> TypeSpec {
    TypeSpec::new("Provision").with(UseSpec::on_type(NAME, policy))
}

fn worker() -> Caller {
    caller("adapter", &["jobs.send"])
}

fn reviewer() -> Caller {
    caller("operator", &["jobs.review"])
}

fn setup(recovery: &str) -> Host {
    let mut host = Host::new(core(), spec(config(recovery)));
    define(&host.core, &host.spec).unwrap();
    changed(host.create(&caller("alice", &[]), "p1", json!({})));
    host
}

fn request(host: &mut Host, data: Value) -> Outcome {
    host.invoke(
        &caller("alice", &["jobs.request"]),
        "p1",
        NAME,
        "requestAction",
        json!({"request":data}),
    )
}

fn send(host: &mut Host, name: &str, params: Value) -> Outcome {
    host.invoke(&worker(), "p1", NAME, name, params)
}

fn start(host: &mut Host) -> Value {
    let first = changed(request(
        host,
        json!({"account":"desk-42","roles":["editor"]}),
    ));
    assert_eq!(first.events.len(), 1);
    let dispatch = &first.events[0];
    assert_eq!(dispatch.kind, "dispatch");
    assert_eq!(
        dispatch.payload,
        json!({"key":first.result["key"],"attempt":1})
    );
    assert_eq!(first.result["key"].as_str().unwrap().len(), 64);
    dispatch.payload.clone()
}

fn claim(host: &mut Host, ticket: &Value) -> Value {
    result(send(host, "claimAction", ticket.clone()))
}

fn report(ticket: &Value, outcome: &str) -> Value {
    json!({"key":ticket["key"], "attempt":ticket["attempt"], "outcome":outcome, "reference":"acct-42","receipt":{"confirmation":1}})
}

fn unknown(host: &mut Host) -> Value {
    let ticket = start(host);
    claim(host, &ticket);
    let change = changed(send(host, "reportAction", report(&ticket, "unknown")));
    assert_eq!(change.events[0].kind, "actionUnknown");
    assert_eq!(change.result["state"], "unknown");
    assert!(host.memory.armed.is_empty());
    ticket
}

#[test]
fn the_same_intent_can_be_resubmitted_after_a_lost_response() {
    let mut host = setup("query");
    let ticket = start(&mut host);
    let initial_version = host.row("p1").version;
    let repeat = changed(request(
        &mut host,
        json!({"roles":["editor"], "account":"desk-42"}),
    ));
    assert_eq!(repeat.result["key"], ticket["key"]);
    assert!(repeat.result.get("request").is_none());
    assert!(repeat.rows.is_empty() && repeat.events.is_empty() && repeat.sub_rows.is_empty());
    assert_eq!(
        veto_of(request(&mut host, json!({"account":"other"}))).0,
        "intent_exists"
    );
    assert_eq!(veto_of(host.delete(&worker(), "p1")).0, "action_pending");
    assert_eq!(host.row("p1").version, initial_version);
    assert_eq!(host.memory.events.len(), 1);
}

#[test]
fn a_crash_after_provider_success_requires_a_lookup_instead_of_a_second_send() {
    let mut host = setup("query");
    let ticket = start(&mut host);
    let claimed = claim(&mut host, &ticket);
    assert_eq!(claimed["request"]["account"], "desk-42");
    assert_eq!(claimed["leaseUntil"], START + 1000);
    // The provider commits the effect. Its reply is lost with the process.
    let provider = [(claimed["key"].clone(), "acct-42")];
    let expired = START + 1000;
    let late = report(&ticket, "succeeded");
    assert_eq!(
        veto_of(host.invoke_at(&worker(), expired, "p1", NAME, "reportAction", late.clone())).0,
        "stale_attempt"
    );
    let result = changed(host.run(
        &worker(),
        expired,
        Action::Deadline {
            key: "p1".into(),
            use_id: NAME.into(),
            name: "lease".into(),
            at: expired,
            payload: ticket.clone(),
        },
    ));
    assert_eq!(result.events[0].kind, "actionUnknown");
    assert_eq!(result.events[0].payload["recovery"], "query");
    assert_eq!(
        veto_of(send(&mut host, "claimAction", ticket.clone())).0,
        "stale_attempt"
    );
    assert_eq!(
        veto_of(send(&mut host, "retryAction", ticket.clone())).0,
        "recovery_required"
    );
    assert_eq!(
        veto_of(send(&mut host, "reportAction", late)).0,
        "stale_attempt"
    );
    let status = changed(send(&mut host, "getAction", json!({}))).result;
    assert_eq!(status["state"], "unknown");
    assert_eq!(status["history"][0]["expired"], true);
    let found = provider
        .iter()
        .find(|(key, _)| *key == status["key"])
        .unwrap();
    let mut lookup = report(&ticket, "succeeded");
    lookup["reference"] = json!(found.1);
    let done = changed(host.invoke_at(
        &worker(),
        expired + 1,
        "p1",
        NAME,
        "reconcileAction",
        lookup.clone(),
    ));
    assert_eq!(done.events[0].kind, "actionCompleted");
    assert_eq!(done.result["reference"], "acct-42");
    assert_eq!(done.result["receipt"], lookup["receipt"]);
    assert_eq!(done.result["state"], "succeeded");
    assert_eq!(done.result["history"][0]["outcome"], "unknown");
    assert_eq!(done.result["history"][0]["recovery"]["method"], "query");
    assert_eq!(
        veto_of(send(&mut host, "reconcileAction", lookup)).0,
        "stale_attempt"
    );
    assert_eq!(
        host.memory
            .events
            .iter()
            .filter(|e| e.kind == "dispatch")
            .count(),
        1
    );
    changed(host.delete(&reviewer(), "p1"));
}

#[test]
fn every_retry_reuses_the_key_and_fences_old_or_wrong_holders() {
    for policy in ["idempotent", "query", "manual"] {
        let mut host = setup(policy);
        let first = unknown(&mut host);
        let decision = json!({"key":first["key"], "attempt":1,"decision":"retry","receipt":{"reason":"checked account list"}});
        assert_eq!(
            refused(send(&mut host, "resolveAction", decision.clone()))["code"],
            "forbidden"
        );
        let retry = changed(match policy {
            "idempotent" => send(&mut host, "retryAction", first.clone()),
            "query" => send(&mut host, "reconcileAction", report(&first, "absent")),
            _ => {
                // Changing the config cannot convert outstanding manual work
                // to automatic replay.
                host.spec = spec(config("idempotent"));
                assert_eq!(
                    veto_of(send(&mut host, "retryAction", first.clone())).0,
                    "recovery_required"
                );
                assert_eq!(
                    veto_of(send(&mut host, "reconcileAction", report(&first, "absent"))).0,
                    "recovery_required"
                );
                host.invoke(&reviewer(), "p1", NAME, "resolveAction", decision)
            }
        });
        let next = retry.events[0].payload.clone();
        assert_eq!(next, json!({"key":first["key"],"attempt":2}));
        assert_eq!(retry.result["history"][0]["recovery"]["method"], policy);
        assert_eq!(
            veto_of(send(&mut host, "claimAction", first.clone())).0,
            "stale_attempt"
        );
        let claimed = claim(&mut host, &next);
        assert_eq!(claimed["key"], first["key"]);
        assert_eq!(
            veto_of(send(&mut host, "claimAction", next.clone())).0,
            "stale_attempt"
        );
        assert_eq!(
            veto_of(send(&mut host, "reportAction", report(&first, "succeeded"))).0,
            "stale_attempt"
        );
        let failed = report(&next, "failed");
        assert_eq!(
            veto_of(host.invoke(
                &caller("other", &["jobs.send"]),
                "p1",
                NAME,
                "reportAction",
                failed.clone()
            ))
            .0,
            "stale_attempt"
        );
        let final_status = result(send(&mut host, "reportAction", failed));
        assert_eq!(final_status["state"], "failed");
        assert!(host.memory.armed.is_empty());
        assert_eq!(final_status["history"].as_array().unwrap().len(), 2);
        assert_eq!(final_status["history"][0]["receipt"]["confirmation"], 1);
        assert_eq!(final_status["history"][1]["outcome"], "failed");
    }
}

#[test]
fn authorization_validation_and_limits_protect_the_saved_request() {
    let mut host = setup("manual");
    assert_eq!(
        refused(send(&mut host, "requestAction", json!({"request":{"x":1}})))["code"],
        "forbidden"
    );
    for data in [json!({}), json!({"x":"a".repeat(16*1024)})] {
        assert_eq!(
            refused(request(&mut host, data))["code"],
            "invalid_argument"
        );
    }
    let ticket = start(&mut host);
    for (op, params) in [
        ("getAction", json!({})),
        ("claimAction", ticket.clone()),
        ("reportAction", report(&ticket, "failed")),
    ] {
        assert_eq!(
            refused(host.invoke(&caller("stranger", &[]), "p1", NAME, op, params))["code"],
            "forbidden"
        );
    }
    claim(&mut host, &ticket);
    for receipt in [None, Some(json!({})), Some(json!({"x":"x".repeat(2048)}))] {
        let mut completion = json!({"key":ticket["key"],"attempt":1,"outcome":"succeeded"});
        if let Some(value) = receipt {
            completion["receipt"] = value;
        }
        assert_eq!(
            refused(send(&mut host, "reportAction", completion))["code"],
            "invalid_argument"
        );
    }
    assert_eq!(host.memory.armed.len(), 1);
    assert_eq!(host.memory.events.len(), 1);
    assert_eq!(
        result(send(&mut host, "getAction", json!({})))["state"],
        "claimed"
    );
}

#[test]
fn repeated_uncertainty_has_a_bounded_history_and_an_operator_can_close_it() {
    let mut host = setup("idempotent");
    let mut ticket = start(&mut host);
    for attempt in 1..=16 {
        claim(&mut host, &ticket);
        let reported = changed(send(&mut host, "reportAction", report(&ticket, "unknown")));
        if attempt == 16 {
            assert_eq!(reported.events[0].payload["recovery"], "manual");
            break;
        }
        ticket = changed(send(&mut host, "retryAction", ticket)).events[0]
            .payload
            .clone();
    }
    assert_eq!(
        veto_of(send(&mut host, "retryAction", ticket.clone())).0,
        "recovery_required"
    );
    let decision = json!({"key":ticket["key"],"attempt":16,"decision":"failed","receipt":{"reason":"cancelled by provider"}});
    let done = result(host.invoke(&reviewer(), "p1", NAME, "resolveAction", decision));
    assert_eq!(done["state"], "failed");
    assert_eq!(done["history"][15]["recovery"]["by"], "operator");
}

#[test]
fn duplicate_checks_do_not_round_distinct_decimal_amounts_to_the_same_value() {
    // Parse raw JSON to keep every digit before the operation sees it.
    let amount = |n: &str| -> Value {
        serde_json::from_str(&format!(r#"{{"items":[{{"amount":{n}}}]}}"#)).unwrap()
    };
    let mut host = setup("manual");
    let first = result(request(&mut host, amount("9007199254740992.0")));
    let same = changed(request(&mut host, amount("9007199254740992")));
    assert_eq!(first["key"], same.result["key"]);
    assert!(same.rows.is_empty());
    assert_eq!(
        veto_of(request(&mut host, amount("9007199254740993.0"))).0,
        "intent_exists"
    );
    assert_eq!(host.memory.events.len(), 1);
    let ticket = host.memory.events[0].payload.clone();
    assert_eq!(
        claim(&mut host, &ticket)["request"],
        amount("9007199254740992.0")
    );
}

#[test]
fn provider_deduplicates_a_retry_after_its_first_response_is_lost() {
    // The adapter keeps no local result. The provider commits a delivery
    // once per key, returning its original receipt on a repeated send.
    #[derive(Default)]
    struct Provider {
        ledger: std::collections::BTreeMap<String, (Value, Value)>,
        deliveries: Vec<Value>,
    }
    impl Provider {
        fn deliver(&mut self, claim: &Value) -> Value {
            let key = claim["key"].as_str().unwrap().to_owned();
            let (saved, receipt) = self.ledger.entry(key).or_insert_with(|| {
                self.deliveries.push(claim["request"].clone());
                (
                    claim["request"].clone(),
                    json!({"delivery":self.deliveries.len()}),
                )
            });
            assert_eq!(*saved, claim["request"]);
            receipt.clone()
        }
    }

    let mut host = setup("idempotent");
    let mut provider = Provider::default();
    let first = start(&mut host);
    let claimed = claim(&mut host, &first);
    provider.deliver(&claimed); // The first acknowledgment never reaches the adapter.
    let expiry = START + 1000;
    let expired = changed(host.run(
        &worker(),
        expiry,
        Action::Deadline {
            key: "p1".into(),
            use_id: NAME.into(),
            name: "lease".into(),
            at: expiry,
            payload: first.clone(),
        },
    ));
    assert_eq!(expired.events[0].kind, "actionUnknown");
    let retry = changed(host.invoke_at(
        &worker(),
        expiry + 1,
        "p1",
        NAME,
        "retryAction",
        first.clone(),
    ));
    let next = retry.events[0].payload.clone();
    assert_eq!(next, json!({"key":first["key"], "attempt":2}));
    let claimed = result(host.invoke_at(
        &worker(),
        expiry + 2,
        "p1",
        NAME,
        "claimAction",
        next.clone(),
    ));
    let receipt = provider.deliver(&claimed);
    let mut params = report(&next, "succeeded");
    params["receipt"] = receipt;
    let done = changed(host.invoke_at(&worker(), expiry + 3, "p1", NAME, "reportAction", params));
    assert_eq!(
        provider.deliveries,
        [json!({"account":"desk-42","roles":["editor"]})]
    );
    assert_eq!(done.result["receipt"], json!({"delivery":1}));
    assert_eq!(done.result["history"][0]["expired"], true);
    assert_eq!(done.result["history"][1]["outcome"], "succeeded");
    assert_eq!(done.events[0].kind, "actionCompleted");
    assert!(host.memory.armed.is_empty());
}
