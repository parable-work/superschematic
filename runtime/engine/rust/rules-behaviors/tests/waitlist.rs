//! The Waitlist reference scenario's actual Workflow, Holds and Stock.
//! Exercise optimistic retries over the full shared tables and outbox.
#[path = "../../rules-testkit/src/host.rs"]
pub mod host;

use host::{Applied, MemoryHost, Store};
use serde_json::{json, Value};
use superschematic_rules::{Action, Caller, Code, Command, Refusal, TypeSpec};
use superschematic_rules_behaviors::core;

type Result = std::result::Result<Applied, Refusal>;

fn scenario() -> Value {
    serde_json::from_str(include_str!("../../rules-testkit/examples/waitlist.json")).unwrap()
}

fn caller(subject: &str) -> Caller {
    match subject {
        "worker" => Caller::new(subject, ["queue.promote"]),
        "clerk" => Caller::new(subject, ["inventory.adjust"]),
        _ => Caller::new(subject, Vec::<String>::new()),
    }
}

fn create(id: &str, fields: Value) -> Command {
    Command::new(
        caller("clerk"),
        0,
        Action::Create {
            id: Some(id.into()),
            own: fields.as_object().unwrap().clone(),
            params: Default::default(),
        },
    )
}

fn load(types: Value) -> MemoryHost {
    let mut host = MemoryHost::new(core().with(Edit));
    for ty in types.as_array().unwrap() {
        let spec: TypeSpec = serde_json::from_value(ty.clone()).unwrap();
        let name = spec.name.clone();
        host.define(spec, &caller("clerk"), 0).unwrap();
        host.publish(&name, &caller("clerk"), 0).unwrap();
    }
    host
}

fn setup(quantity: i64) -> MemoryHost {
    let mut host = load(scenario()["types"].clone());
    host.execute("Product", create("p", json!({}))).unwrap();
    if quantity > 0 {
        host.execute(
            "Product",
            Command::new(
                caller("clerk"),
                0,
                Action::Operation {
                    key: "p".into(),
                    use_id: "Stock".into(),
                    operation: "receiveStock".into(),
                    params: json!({"quantity":quantity, "reason":"shipment"}),
                },
            ),
        )
        .unwrap();
    }
    for (key, owner) in [("a", "alice"), ("b", "bob"), ("c", "carol"), ("d", "alice")] {
        host.execute(
            "Claim",
            create(key, json!({"customer":owner, "stockId":"p"})),
        )
        .unwrap();
    }
    host
}

fn operation(subject: &str, id: &str, name: &str, at: i64) -> Command {
    Command::new(
        caller(subject),
        at,
        Action::Operation {
            key: id.into(),
            use_id: "Waitlist".into(),
            operation: name.into(),
            params: json!({}),
        },
    )
}

fn act(host: &mut MemoryHost, subject: &str, id: &str, name: &str) -> Result {
    host.execute("Claim", operation(subject, id, name, 10))
}

fn veto(result: Result, code: &str) {
    let error = result.unwrap_err();
    assert_eq!(error.code, Code::Vetoed, "{error:?}");
    assert_eq!(
        error.details.as_ref().unwrap()["vetoCode"],
        code,
        "{error:?}"
    );
}

fn counts(host: &MemoryHost, on_hand: i64, held: i64) {
    let stock = &host.store().row("Product", "p").unwrap().owned["Stock"];
    assert_eq!(stock["onHand"], on_hand);
    assert_eq!(stock["held"], held);
}

fn race(store: &mut Store, command: Command) {
    let mut other = MemoryHost::with_store(core(), store.clone());
    other.execute("Claim", command).unwrap();
    *store = other.into_store();
}

#[test]
fn concurrent_joins_cannot_duplicate_a_ticket_or_skip_the_waiting_head() {
    let mut host = setup(1);
    let bob = host
        .execute_racing(
            "Claim",
            operation("bob", "b", "join", 10),
            |store, attempt| {
                if attempt == 0 {
                    race(store, operation("alice", "a", "join", 10));
                }
            },
        )
        .unwrap();
    assert_eq!(bob.attempts, 2);
    assert_eq!(bob.result()["position"], 2);
    veto(act(&mut host, "alice", "d", "join"), "waitlist_duplicate");
    veto(act(&mut host, "carol", "c", "reserve"), "waitlist_order");
    veto(act(&mut host, "worker", "b", "offer"), "waitlist_order");
    counts(&host, 1, 0);
    act(&mut host, "worker", "a", "offer").unwrap();
    counts(&host, 1, 1);
    veto(act(&mut host, "alice", "d", "join"), "waitlist_duplicate");
    let before = host.store().clone();
    veto(act(&mut host, "worker", "b", "offer"), "unavailable");
    assert_eq!(&before, host.store());
    let decline = act(&mut host, "alice", "a", "decline").unwrap();
    assert_eq!(
        decline.changes.events[0].payload,
        json!({"claim":"b","position":2})
    );
    counts(&host, 1, 0);
    let again = act(&mut host, "alice", "d", "join").unwrap();
    assert_eq!(again.result()["position"], 3);
    act(&mut host, "worker", "b", "offer").unwrap();
    counts(&host, 1, 1);
}

#[test]
fn direct_reservation_rechecks_the_queue_after_a_racing_join() {
    let mut host = setup(1);
    let result = host.execute_racing(
        "Claim",
        operation("alice", "a", "reserve", 11),
        |store, attempt| {
            assert_eq!(attempt, 0);
            race(store, operation("bob", "b", "join", 10));
        },
    );
    veto(result, "waitlist_order");
    assert!(host.store().deadlines().is_empty());
    counts(&host, 1, 0);
    let ticket = act(&mut host, "alice", "a", "join").unwrap();
    assert_eq!(ticket.result()["position"], 2);
}

#[test]
fn two_promoters_can_only_offer_the_last_unit_once() {
    let mut host = setup(1);
    act(&mut host, "alice", "a", "join").unwrap();
    let cmd = operation("worker", "a", "offer", 11);
    let result = host.execute_racing("Claim", cmd.clone(), |store, attempt| {
        assert_eq!(attempt, 0);
        race(store, cmd.clone());
    });
    veto(result, "waitlist_state");
    counts(&host, 1, 1);
    assert_eq!(host.store().deadlines().len(), 1);
    assert_eq!(
        host.store()
            .outbox()
            .iter()
            .filter(|e| e.event.kind == "offered")
            .count(),
        1
    );
}

#[test]
fn expiry_and_acceptance_compete_for_the_same_claim_and_deadline() {
    let mut host = setup(1);
    act(&mut host, "alice", "a", "reserve").unwrap();
    let expire = Command::new(
        caller("worker"),
        60010,
        Action::Deadline {
            key: "a".into(),
            use_id: "Waitlist".into(),
            name: "expireOffer".into(),
            at: 60010,
            payload: json!({"position":1,"expiresAt":60010}),
        },
    );
    let accept = operation("alice", "a", "accept", 60009);
    let mut other = MemoryHost::with_store(core(), host.store().clone());
    let result = host.execute_racing("Claim", accept.clone(), |store, attempt| {
        assert_eq!(attempt, 0);
        race(store, expire.clone());
    });
    veto(result, "waitlist_state");
    counts(&host, 1, 0);
    assert_eq!(
        act(&mut host, "alice", "a", "getWaitlist")
            .unwrap()
            .result()["state"],
        "expired"
    );
    assert!(host.run_due(70000, &caller("worker")).is_empty());
    // When acceptance wins first, retrying the deadline sees its arming gone.
    let result = other.execute_racing("Claim", expire, |store, attempt| {
        assert_eq!(attempt, 0);
        race(store, accept.clone());
    });
    assert!(result.is_err());
    counts(&other, 0, 0);
    assert_eq!(
        act(&mut other, "alice", "a", "getWaitlist")
            .unwrap()
            .result()["state"],
        "accepted"
    );
    assert!(other.run_due(70000, &caller("worker")).is_empty());
}

#[test]
fn withdrawal_repairs_both_links_and_preserves_the_next_claims_ticket() {
    let mut host = setup(1);
    for (key, customer) in [("a", "alice"), ("b", "bob"), ("c", "carol")] {
        act(&mut host, customer, key, "join").unwrap();
    }
    let mid = act(&mut host, "bob", "b", "withdraw").unwrap();
    assert!(mid.changes.events.is_empty());
    let first = act(&mut host, "alice", "a", "withdraw").unwrap();
    assert_eq!(
        first.changes.events[0].payload,
        json!({"claim":"c","position":3})
    );
    let promoted = act(&mut host, "worker", "c", "offer").unwrap();
    assert_eq!(promoted.result()["position"], 3);
    let end = host
        .execute("Claim", operation("carol", "c", "withdraw", 60012))
        .unwrap();
    assert_eq!(end.result()["state"], "expired");
    counts(&host, 1, 0);
    assert!(host.store().deadlines().is_empty());
    assert_eq!(
        act(&mut host, "alice", "d", "reserve").unwrap().result()["position"],
        4
    );
}

#[test]
fn active_claims_reject_owner_or_resource_changes_delete_and_direct_transitions() {
    let mut host = setup(1);
    act(&mut host, "alice", "a", "join").unwrap();
    for state in ["waiting", "offered"] {
        let before = host.store().clone();
        for patch in [json!({"customer":"bob"}), json!({"stockId":"q"})] {
            let update = Action::Update {
                key: "a".into(),
                patch: patch.as_object().unwrap().clone(),
                list_ops: Default::default(),
            };
            veto(
                host.execute("Claim", Command::new(caller("alice"), 10, update)),
                if state == "offered" && patch.get("stockId").is_some() {
                    "held_fields"
                } else {
                    "waitlist_protected"
                },
            );
        }
        veto(
            host.execute(
                "Claim",
                Command::new(caller("alice"), 10, Action::Delete { key: "a".into() }),
            ),
            "waitlist_protected",
        );
        let to = if state == "waiting" {
            "offered"
        } else {
            "accepted"
        };
        for (id, name, params) in [
            ("status", "transition", json!({"to":to})),
            ("Holds", "retakeHolds", json!({})),
        ] {
            let action = Action::Operation {
                key: "a".into(),
                use_id: id.into(),
                operation: name.into(),
                params,
            };
            veto(
                host.execute("Claim", Command::new(caller("alice"), 10, action)),
                "waitlist_protected",
            );
        }
        for op in ["getWaitlist", "offer", "withdraw", "decline", "accept"] {
            assert_eq!(
                act(&mut host, "bob", "a", op).unwrap_err().code,
                Code::Forbidden
            );
        }
        assert_eq!(&before, host.store());
        if state == "waiting" {
            act(&mut host, "worker", "a", "offer").unwrap();
        }
    }
    act(&mut host, "alice", "a", "withdraw").unwrap();
    counts(&host, 1, 0);
}

#[test]
fn configuration_requires_the_holds_lifecycle_and_an_unconditional_release() {
    for (pointer, value) in [
        ("/1/config/holds/unit/quantity", json!(2)),
        ("/1/config/takeOn/0", json!("draft")),
        ("/2/config/claimant", json!("stockId")),
        ("/2/config/claimant", json!("missing")),
        ("/2/config/accepted", json!("released")),
        ("/2/config/offerMs", json!(0)),
        ("/0/config/transitions/1/permission", json!("queue.promote")),
        ("/0/config/transitions/3/by", json!(["customer"])),
        ("/0/config/transitions/3/to", json!("draft")),
    ] {
        let mut claim = scenario()["types"][1].clone();
        let (parent, key) = pointer.rsplit_once('/').unwrap();
        let target = claim["uses"].pointer_mut(parent).unwrap();
        if let Ok(i) = key.parse::<usize>() {
            target[i] = value;
        } else {
            target[key] = value;
        }
        let spec: TypeSpec = serde_json::from_value(claim).unwrap();
        assert!(
            MemoryHost::new(core())
                .define(spec, &caller("clerk"), 0)
                .is_err(),
            "{pointer}"
        );
    }
}

#[test]
fn a_duplicate_join_on_another_row_loses_to_the_first_commit() {
    let mut host = setup(1);
    let second = host.execute_racing(
        "Claim",
        operation("alice", "d", "join", 10),
        |store, attempt| {
            assert_eq!(attempt, 0);
            race(store, operation("alice", "a", "join", 10));
        },
    );
    veto(second, "waitlist_duplicate");
    assert_eq!(
        act(&mut host, "alice", "d", "getWaitlist")
            .unwrap()
            .result(),
        &json!({"state":"new"})
    );
    let bob = act(&mut host, "bob", "b", "join").unwrap();
    assert_eq!(bob.result()["position"], 2);
}

#[test]
fn a_second_resource_has_its_own_fifo_and_membership() {
    let mut host = setup(1);
    host.execute("Product", create("q", json!({}))).unwrap();
    host.execute(
        "Claim",
        create("x", json!({"stockId":"q","customer":"alice"})),
    )
    .unwrap();
    act(&mut host, "alice", "a", "join").unwrap();
    let claim = act(&mut host, "alice", "x", "join").unwrap();
    assert_eq!(claim.result()["position"], 1);
    veto(act(&mut host, "worker", "x", "offer"), "unavailable");
    act(&mut host, "worker", "a", "offer").unwrap();
    counts(&host, 1, 1);
}

#[test]
fn uuid_equivalents_share_one_membership_even_before_storage_normalizes_the_row() {
    let mut types = scenario()["types"].clone();
    types[1]["fields"][0]["type"] = json!("Identity.UserID");
    let mut host = load(types);
    host.execute("Product", create("p", json!({}))).unwrap();
    for (key, owner) in [("a", "00000000-0000-0000-0000-000000000001"), ("b", "01")] {
        host.execute(
            "Claim",
            create(key, json!({"stockId":"p","customer":owner})),
        )
        .unwrap();
    }
    act(&mut host, "1", "a", "join").unwrap();
    veto(act(&mut host, "1", "b", "join"), "waitlist_duplicate");
}

#[test]
fn missing_or_backordered_stock_cannot_issue_tickets() {
    for backorder in [false, true] {
        let mut types = scenario()["types"].clone();
        types[0]["uses"][0]["config"]["backorder"] = json!(backorder);
        let mut host = load(types);
        if backorder {
            host.execute("Product", create("p", json!({}))).unwrap();
            host.execute(
                "Claim",
                create("a", json!({"stockId":"p","customer":"alice"})),
            )
            .unwrap();
            veto(act(&mut host, "alice", "a", "reserve"), "waitlist_resource");
        } else {
            host.execute(
                "Claim",
                create("a", json!({"stockId":"missing","customer":"alice"})),
            )
            .unwrap();
        }
        veto(act(&mut host, "alice", "a", "join"), "waitlist_resource");
        assert!(host.store().shared_rows("Claim").is_empty());
    }
}

// The same guards apply to code running on the claim, including a
// Behavior making a move on behalf of its caller.
struct Edit;

impl superschematic_rules::Behavior for Edit {
    type Config = ();

    fn declaration(&self) -> superschematic_rules::Declaration {
        superschematic_rules::Declaration::new("acme.Edit")
            .operation("reassign", true)
            .operation("move", true)
            .operation("offerAndDecline", true)
    }

    fn parse_config(
        &self,
        _: &Value,
        _: &superschematic_rules::ConfigTarget<'_>,
    ) -> std::result::Result<(), superschematic_rules::ConfigError> {
        Ok(())
    }

    fn operation(
        &self,
        cx: &superschematic_rules::Cx<'_, ()>,
        name: &str,
        _: &Value,
    ) -> superschematic_rules::Hook<Value> {
        match name {
            "reassign" => {
                cx.update(&json!({"customer":"bob"}))?;
                Ok(Value::Null)
            }
            "move" => cx.call_as_caller("status", "transition", &json!({"to":"offered"})),
            _ => {
                cx.call_as_caller("Waitlist", "offer", &json!({}))?;
                cx.call_as_caller("Waitlist", "decline", &json!({}))
            }
        }
    }
}

#[test]
fn another_use_cannot_move_an_active_claim_or_skip_its_hold() {
    let mut types = scenario()["types"].clone();
    types[1]["uses"]
        .as_array_mut()
        .unwrap()
        .push(json!({"behavior":"acme.Edit"}));
    let mut host = load(types);
    host.execute("Product", create("p", json!({}))).unwrap();
    host.execute(
        "Product",
        Command::new(
            caller("clerk"),
            0,
            Action::Operation {
                key: "p".into(),
                use_id: "Stock".into(),
                operation: "receiveStock".into(),
                params: json!({"quantity":1,"reason":"shipment"}),
            },
        ),
    )
    .unwrap();
    host.execute(
        "Claim",
        create("a", json!({"customer":"worker","stockId":"p"})),
    )
    .unwrap();
    act(&mut host, "worker", "a", "join").unwrap();
    let before = host.store().clone();
    for (operation, code) in [
        ("move", "waitlist_protected"),
        ("reassign", "waitlist_protected"),
        ("offerAndDecline", "waitlist_state"),
    ] {
        let action = Action::Operation {
            key: "a".into(),
            use_id: "acme.Edit".into(),
            operation: operation.into(),
            params: json!({}),
        };
        veto(
            host.execute("Claim", Command::new(caller("worker"), 10, action)),
            code,
        );
        assert_eq!(&before, host.store());
    }
}

#[test]
fn a_legacy_reservation_cannot_become_a_new_waitlist_claim_on_publish() {
    let mut types = scenario()["types"].clone();
    let spec: TypeSpec = serde_json::from_value(types[1].clone()).unwrap();
    types[1]["uses"].as_array_mut().unwrap().pop();
    let mut host = load(types);
    let clerk = caller("clerk");
    // A definition prepared while the table was empty must check again
    // if claims arrived before the publish.
    host.define(spec, &clerk, 0).unwrap();
    host.execute(
        "Claim",
        create("old", json!({"stockId":"p","customer":"alice"})),
    )
    .unwrap();
    let old =
        serde_json::from_value(json!({"status":{"status":"offered"},"Holds":{"state":"held"}}))
            .unwrap();
    host.store_mut().write_owned("Claim", "old", &old, 1);
    let error = host.publish("Claim", &clerk, 2).unwrap_err();
    assert_eq!(error.code, Code::IncompatibleChange);
    assert!(error.message.contains("Waitlist"));
    let mut migrated = setup(1);
    migrated.store_mut().write_owned("Claim", "a", &old, 1);
    veto(act(&mut migrated, "alice", "a", "join"), "waitlist_state");
    let unset = serde_json::from_value(json!({"Waitlist":{"state":null}})).unwrap();
    migrated.store_mut().write_owned("Claim", "a", &unset, 2);
    for operation in ["getWaitlist", "join", "reserve"] {
        veto(
            act(&mut migrated, "alice", "a", operation),
            "waitlist_state",
        );
    }
    assert!(migrated.store().shared_rows("Claim").is_empty());
}
