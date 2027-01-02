//! What a restore does with what a soft delete gave back (#1360), for the
//! behaviors whose rows hold each other's (Holds over Stock and over
//! Calendar, Payments over both), and one walk over every behavior the core
//! registers: each row deleted, left a while and restored.

#[path = "support/soft.rs"]
mod soft;

use serde_json::{json, Map, Value};
use soft::{object, vetoed, Soft};
use superschematic_rules::{
    Action, Caller, Code, Core, FieldSpec, LockKey, ReadRequest, Step, TypeSpec, UseSpec,
};
use superschematic_rules_behaviors::{core, core_declaring, supply, NAMES};

const T0: i64 = 1_792_573_200_000;
const HOUR: i64 = 3_600_000;
const DAY: i64 = 24 * HOUR;

fn alice() -> Caller {
    Caller::new("alice", ["stock.adjust", "desk.manage", "payments.record"])
}

// ---- Holds over Stock ----

fn sku() -> TypeSpec {
    TypeSpec::new("Sku")
        .with(UseSpec::on_type(
            "Stock",
            json!({"permission": "stock.adjust", "price": {"field": "priceCents", "currency": "GBP"}}),
        ))
        .with_field(FieldSpec::new("priceCents", "Generic.Int64"))
}

// A checkout holds its lines while held, sells them when placed and takes
// them back when returned.
fn checkout() -> TypeSpec {
    TypeSpec::new("Checkout")
        .with(UseSpec::on_field(
            "status",
            "Workflow",
            json!({
                "states": ["cart", "held", "placed", "expired", "returned"],
                "transitions": [
                    {"from": "cart", "to": "held"}, {"from": "held", "to": "placed"},
                    {"from": "held", "to": "expired"}, {"from": "placed", "to": "returned"}
                ]
            }),
        ))
        .with(UseSpec::on_type(
            "Holds",
            json!({
                "holds": {"lines": {
                    "each": {"field": "lines", "target": "skuId"}, "schema": "Sku",
                    "quantity": {"field": "quantity"}
                }},
                "takeOn": ["held"], "commitOn": ["placed"], "releaseOn": ["expired"], "returnOn": ["returned"]
            }),
        ))
        .with_field(FieldSpec::new("title", "string"))
        .with_field(FieldSpec::new("lines", "Line"))
}

// A shop with three of each sku and two carts, each asking two anvils and
// one rope.
fn shop() -> Soft {
    let mut host = Soft::new(core(), [sku(), checkout()]);
    for key in ["anvil", "rope"] {
        host.create("Sku", &alice(), T0, key, json!({"priceCents": 500}))
            .unwrap();
        let shipment = json!({"quantity": 3, "reason": "shipment"});
        host.call("Sku", &alice(), T0, key, "Stock.receiveStock", shipment)
            .unwrap();
    }
    for key in ["c1", "c2"] {
        let lines = json!([{"skuId": "anvil", "quantity": 2}, {"skuId": "rope", "quantity": 1}]);
        host.create("Checkout", &alice(), T0, key, json!({ "lines": lines }))
            .unwrap();
    }
    host
}

fn go(host: &mut Soft, key: &str, to: &str) -> soft::Ran {
    let params = json!({ "to": to });
    host.call("Checkout", &alice(), T0, key, "status.transition", params)
}

// What a sku has on hand and what of it is held.
fn counts(host: &Soft, key: &str) -> (i64, i64) {
    let count = |field| host.owned("Sku", key, "Stock", field).as_i64().unwrap();
    (count("onHand"), count("held"))
}

fn state(host: &Soft, key: &str) -> Value {
    host.owned("Checkout", key, "Holds", "state")
}

/// What a deleted claim held it holds again, at what its supply asks now,
/// and what it let go of is let go once: a later commit takes it, and a
/// release gives it back.
#[test]
fn a_restored_claim_holds_what_it_held() {
    let mut host = shop();
    go(&mut host, "c1", "held").unwrap();
    assert_eq!(counts(&host, "anvil"), (3, 2));
    host.delete("Checkout", &alice(), T0, "c1").unwrap();
    assert_eq!(counts(&host, "anvil"), (3, 0));
    host.update("Sku", &alice(), T0, "anvil", json!({"priceCents": 700}))
        .unwrap();
    host.restore("Checkout", &alice(), T0 + DAY, "c1", json!({}))
        .unwrap();
    assert_eq!(counts(&host, "anvil"), (3, 2));
    assert_eq!(counts(&host, "rope"), (3, 1));
    assert_eq!(state(&host, "c1"), "held");
    assert_eq!(
        host.owned("Checkout", "c1", "Holds", "total"),
        json!({"amount": 1900, "currency": "GBP"}),
        "the new price of the anvils"
    );
    // A later write does not take it a second time.
    host.update(
        "Checkout",
        &alice(),
        T0 + DAY,
        "c1",
        json!({"title": "Mine"}),
    )
    .unwrap();
    assert_eq!(counts(&host, "anvil"), (3, 2));
    go(&mut host, "c1", "placed").unwrap();
    assert_eq!(counts(&host, "anvil"), (1, 0));
}

/// A restore of a claim another has what it held of is refused as a take is,
/// and holds nothing: not the item that still fits either.
#[test]
fn a_restore_of_what_another_claim_holds_is_unavailable() {
    let mut host = shop();
    go(&mut host, "c1", "held").unwrap();
    host.delete("Checkout", &alice(), T0, "c1").unwrap();
    go(&mut host, "c2", "held").unwrap();
    let (code, details) = vetoed(host.restore("Checkout", &alice(), T0, "c1", json!({})));
    assert_eq!(code, "unavailable");
    assert_eq!(details["items"].as_array().unwrap().len(), 1, "{details}");
    assert_eq!(counts(&host, "anvil"), (3, 2));
    assert_eq!(counts(&host, "rope"), (3, 1));
    assert_eq!(host.0.store().trash("Checkout"), ["c1"]);
    // One that asks less fits.
    let lines = json!([{"skuId": "anvil", "quantity": 1}]);
    host.restore("Checkout", &alice(), T0, "c1", json!({ "lines": lines }))
        .unwrap();
    assert_eq!(counts(&host, "anvil"), (3, 3));
    assert_eq!(counts(&host, "rope"), (3, 1));
    let kept = host.sub_rows("Checkout", "c1", "Holds", "items");
    assert_eq!(kept.len(), 1, "{kept:?}");
    go(&mut host, "c1", "expired").unwrap();
    assert_eq!(counts(&host, "anvil"), (3, 2));
}

/// What a claim committed stays sold while it is deleted, is not sold again
/// by a restore, and can be returned after it; the fields it read do not
/// change.
#[test]
fn a_restored_claim_keeps_what_it_committed() {
    let mut host = shop();
    go(&mut host, "c1", "held").unwrap();
    go(&mut host, "c1", "placed").unwrap();
    assert_eq!(counts(&host, "anvil"), (1, 0));
    host.delete("Checkout", &alice(), T0, "c1").unwrap();
    assert_eq!(counts(&host, "anvil"), (1, 0));
    let (code, _) = vetoed(host.restore("Checkout", &alice(), T0, "c1", json!({"lines": []})));
    assert_eq!(code, "held_fields");
    host.restore("Checkout", &alice(), T0, "c1", json!({"title": "Back"}))
        .unwrap();
    assert_eq!(counts(&host, "anvil"), (1, 0));
    assert_eq!(state(&host, "c1"), "committed");
    go(&mut host, "c1", "returned").unwrap();
    assert_eq!(counts(&host, "anvil"), (3, 0));
    assert_eq!(counts(&host, "rope"), (3, 0));
}

/// A claim that held nothing takes nothing: one in its cart, and one that
/// expired. A supply that is gone refuses what was held of it, and leaves
/// what was committed as it is.
#[test]
fn a_restore_takes_only_what_was_held() {
    let mut host = shop();
    go(&mut host, "c2", "held").unwrap();
    go(&mut host, "c2", "expired").unwrap();
    for key in ["c1", "c2"] {
        host.delete("Checkout", &alice(), T0, key).unwrap();
        host.restore("Checkout", &alice(), T0, key, json!({}))
            .unwrap();
    }
    assert_eq!(counts(&host, "anvil"), (3, 0));

    let mut host = shop();
    go(&mut host, "c1", "held").unwrap();
    host.delete("Checkout", &alice(), T0, "c1").unwrap();
    host.delete("Sku", &alice(), T0, "rope").unwrap();
    let (code, _) = vetoed(host.restore("Checkout", &alice(), T0, "c1", json!({})));
    assert_eq!(code, "no_supply");
    host.restore("Sku", &alice(), T0, "rope", json!({}))
        .unwrap();
    host.restore("Checkout", &alice(), T0, "c1", json!({}))
        .unwrap();
    go(&mut host, "c1", "placed").unwrap();
    host.delete("Checkout", &alice(), T0, "c1").unwrap();
    host.delete("Sku", &alice(), T0, "rope").unwrap();
    host.restore("Checkout", &alice(), T0, "c1", json!({}))
        .unwrap();
    assert_eq!(state(&host, "c1"), "committed");
}

// ---- Budget in a Tree ----

/// A tree whose rows draw on their parents' budgets gives what a branch
/// reserved back above it when the branch is deleted, and reserves it there
/// again, once, when the branch is restored: each row holds for the rows
/// below it what it held.
#[test]
fn a_restored_branch_reserves_above_it_what_it_did() {
    let page = TypeSpec::new("Page")
        .with(UseSpec::on_type("Tree", json!({"parent": "parent"})))
        .with(UseSpec::on_type(
            "Budget",
            json!({"meters": {"calls": {"limit": 10, "scope": "parent"}}}),
        ))
        .with_field(FieldSpec::relation(
            "parentId",
            "Identity.UUID",
            "parent",
            "Page",
        ));
    let mut host = Soft::new(core(), [page]);
    for (key, parent) in [("a", None), ("b", Some("a")), ("c", Some("b"))] {
        host.create("Page", &alice(), T0, key, json!({ "parentId": parent }))
            .unwrap();
    }
    let reserve = |host: &mut Soft, key: &str, amount: i64| {
        let params = json!({"meter": "calls", "amount": amount});
        host.call("Page", &alice(), T0, key, "Budget.reserve", params)
    };
    reserve(&mut host, "b", 2).unwrap();
    reserve(&mut host, "c", 3).unwrap();
    let reserved = |host: &Soft, key: &str| {
        host.sub_rows("Page", key, "Budget", "meters")[0].1["reserved"].clone()
    };
    host.delete("Page", &alice(), T0, "b").unwrap();
    assert_eq!(host.0.store().trash("Page"), ["b", "c"]);
    assert_eq!(reserved(&host, "a"), 0);
    host.restore("Page", &alice(), T0, "b", json!({})).unwrap();
    for (key, amount) in [("a", 5), ("b", 5), ("c", 3)] {
        assert_eq!(reserved(&host, key), amount, "{key}");
    }
    host.call("Page", &alice(), T0, "c", "Budget.settle", json!({}))
        .unwrap();
    assert_eq!(reserved(&host, "a"), 2);

    // The whole branch or none of it.
    reserve(&mut host, "c", 3).unwrap();
    host.delete("Page", &alice(), T0, "b").unwrap();
    reserve(&mut host, "a", 7).unwrap();
    let (code, _) = vetoed(host.restore("Page", &alice(), T0, "b", json!({})));
    assert_eq!(code, "over_limit");
    assert_eq!(host.0.store().trash("Page"), ["b", "c"]);
    assert_eq!(reserved(&host, "a"), 7);
}

// ---- Holds over Calendar ----

fn desk() -> TypeSpec {
    let day = json!([["00:00", "24:00"]]);
    TypeSpec::new("Desk")
        .with(UseSpec::on_type(
            "Calendar",
            json!({
                "timeZone": "UTC",
                "hours": {"mon": day, "tue": day, "wed": day, "thu": day, "fri": day, "sat": day, "sun": day},
                "capacity": {"field": "places"}, "slotMs": 900_000, "minMs": 900_000, "maxMs": 7_200_000,
                "permission": "desk.manage"
            }),
        ))
        .with_field(FieldSpec::new("places", "Generic.Int64"))
}

fn booking() -> TypeSpec {
    TypeSpec::new("Booking")
        .with(UseSpec::on_field(
            "status",
            "Workflow",
            json!({
                "states": ["draft", "held", "booked"],
                "transitions": [{"from": "draft", "to": "held"}, {"from": "held", "to": "booked"}]
            }),
        ))
        .with(UseSpec::on_type(
            "Holds",
            json!({
                "holds": {"slot": {"link": "desk", "interval": {"start": "startsAt", "end": "endsAt"}}},
                "takeOn": ["held"], "commitOn": ["booked"]
            }),
        ))
        .with_field(FieldSpec::date_time("startsAt", "Temporal.DateTime"))
        .with_field(FieldSpec::date_time("endsAt", "Temporal.DateTime"))
        .with_field(FieldSpec::relation("deskId", "string", "desk", "Desk"))
}

fn office() -> Soft {
    let mut host = Soft::new(core(), [desk(), booking()]);
    host.create("Desk", &alice(), T0, "d1", json!({"places": 1}))
        .unwrap();
    for (key, hour) in [("b1", 9), ("b2", 9)] {
        let own = json!({
            "startsAt": format!("2026-10-23T{hour:02}:00:00Z"),
            "endsAt": format!("2026-10-23T{:02}:00:00Z", hour + 1),
            "deskId": "d1"
        });
        host.create("Booking", &alice(), T0, key, own).unwrap();
    }
    host
}

fn book(host: &mut Soft, key: &str, to: &str) -> soft::Ran {
    let params = json!({ "to": to });
    host.call("Booking", &alice(), T0, key, "status.transition", params)
}

/// A deleted booking's slot is another's to take: the restore is refused
/// while one has it, takes the slot again when it is free, and moves to
/// another time by its patch. A desk with a booking to come is not deleted,
/// and its restore's patch keeps the places it needs.
#[test]
fn a_restored_booking_takes_its_slot_again() {
    let mut host = office();
    book(&mut host, "b1", "held").unwrap();
    host.delete("Booking", &alice(), T0, "b1").unwrap();
    book(&mut host, "b2", "held").unwrap();
    let (code, _) = vetoed(host.restore("Booking", &alice(), T0, "b1", json!({})));
    assert_eq!(code, "unavailable");
    let later = json!({"startsAt": "2026-10-23T11:00:00Z", "endsAt": "2026-10-23T12:00:00Z"});
    host.restore("Booking", &alice(), T0, "b1", later).unwrap();
    book(&mut host, "b1", "booked").unwrap();

    let mut host = office();
    book(&mut host, "b1", "held").unwrap();
    host.delete("Booking", &alice(), T0, "b1").unwrap();
    host.restore("Booking", &alice(), T0, "b1", json!({}))
        .unwrap();
    assert_eq!(
        vetoed(book(&mut host, "b2", "held")).0,
        "unavailable",
        "the slot is b1's again"
    );
    vetoed(host.delete("Desk", &alice(), T0, "d1"));

    // The slot passed while the booking was deleted.
    host.delete("Booking", &alice(), T0, "b1").unwrap();
    vetoed(host.restore("Booking", &alice(), T0 + 9 * DAY, "b1", json!({})));
}

// ---- Payments ----

/// What an order owes is its fields', and a restore's patch may not move it
/// under an attempt that paid it.
#[test]
fn a_restores_patch_does_not_move_what_was_paid() {
    let order = TypeSpec::new("Order")
        .with(UseSpec::on_type(
            "Workflow",
            json!({"states": ["cart", "placed"], "transitions": [{"from": "cart", "to": "placed"}]}),
        ))
        .with(UseSpec::on_type(
            "Payments",
            json!({"amount": {"field": "totalCents"}, "currency": "GBP", "record": {"permission": "payments.record"}}),
        ))
        .with_field(FieldSpec::new("totalCents", "Generic.Int64"));
    let mut host = Soft::new(core(), [order]);
    let who = alice();
    host.create("Order", &who, T0, "o1", json!({"totalCents": 2500}))
        .unwrap();
    host.delete("Order", &who, T0, "o1").unwrap();
    host.restore("Order", &who, T0, "o1", json!({"totalCents": 2000}))
        .unwrap();
    assert_eq!(host.owned("Order", "o1", "Payments", "due"), 2000);
    let open = json!({"provider": "acmepay", "idempotencyKey": "k1"});
    let opened = host
        .call("Order", &who, T0, "o1", "Payments.openPayment", open)
        .unwrap();
    let paid = json!({
        "provider": "acmepay", "eventId": "e1", "kind": "captured", "amount": 2000, "currency": "GBP",
        "at": T0, "attempt": opened["attempt"], "providerRef": "pi_1"
    });
    host.call("Order", &who, T0, "o1", "Payments.recordPaymentEvent", paid)
        .unwrap();
    host.delete("Order", &who, T0, "o1").unwrap();
    host.restore("Order", &who, T0, "o1", json!({})).unwrap();
    assert_eq!(host.owned("Order", "o1", "Payments", "captured"), 2000);
    assert_eq!(host.owned("Order", "o1", "Payments", "outstanding"), 0);
}

// ---- every behavior ----

// A row of every behavior, each with the simplest config it takes: the
// behavior, the types of its case with the row's type first, and the row's
// own fields.
fn simplest(name: &str) -> (Vec<TypeSpec>, Value) {
    let flow = || {
        UseSpec::on_field(
            "status",
            "Workflow",
            json!({"states": ["open", "closed"], "transitions": [{"from": "open", "to": "closed"}]}),
        )
    };
    let row = || {
        TypeSpec::new("Row")
            .with_field(FieldSpec::new("title", "string"))
            .with_field(FieldSpec::new("amount", "Generic.Int64"))
            .with_field(FieldSpec::new("mark", "string"))
            .with_field(FieldSpec::relation(
                "parentId",
                "Identity.UUID",
                "parent",
                "Row",
            ))
    };
    let alone = |config: Value| vec![row().with(UseSpec::on_type(name, config))];
    let flowing = |config: Value| vec![row().with(UseSpec::on_type(name, config)).with(flow())];
    let marked = |config: Value| vec![row().with(UseSpec::on_field("mark", name, config))];
    let holds = |extra: Vec<UseSpec>| {
        let mut claim = TypeSpec::new("Row")
            .with(UseSpec::on_field(
                "status",
                "Workflow",
                json!({
                    "states": ["draft", "offered", "accepted", "released"],
                    "transitions": [
                        {"from": "draft", "to": "offered"}, {"from": "draft", "to": "released"},
                        {"from": "offered", "to": "accepted"}, {"from": "offered", "to": "released"}
                    ]
                }),
            ))
            .with(UseSpec::on_type(
                "Holds",
                json!({
                    "holds": {"unit": {"link": "stock", "quantity": 1}},
                    "takeOn": ["offered"], "commitOn": ["accepted"], "releaseOn": ["released"]
                }),
            ));
        for entry in extra {
            claim = claim.with(entry);
        }
        vec![
            claim
                .with_field(FieldSpec::new("title", "string"))
                .with_field(FieldSpec::relation("stockId", "string", "stock", "Sku")),
            sku(),
        ]
    };
    let own = json!({"title": "Row", "amount": 1});
    let types = match name {
        "Workflow" => vec![row().with(flow())],
        "Reactions" => flowing(json!({"rules": [{"when": {"enters": "open"}, "then": {"transition": "closed"}}]})),
        "Constants" => alone(json!({"fields": ["title"]})),
        "StateRules" => flowing(json!({"states": {"open": {"frozen": ["title"]}}})),
        "Approvals" => flowing(json!({"gates": {"closed": {"count": 1, "permission": "p", "excludeCreator": false}}})),
        "Timers" => alone(json!({"deadlines": {"stale": {"start": {"create": true}, "afterMs": 1000}}})),
        "Pool" => alone(json!({"order": "amount"})),
        "Lease" | "Comments" | "Revisions" => alone(json!({})),
        "Presence" => alone(json!({"ttlMs": 30_000, "principalField": "title"})),
        "Budget" => alone(json!({"meters": {"cpu": {"limit": 80}}})),
        "Retries" => flowing(json!({"classes": {"timeout": {"attempts": 1}}, "totalAttempts": 3, "exhaustedState": "closed"})),
        "Seats" => alone(json!({"seats": {"handles": {"take": "p"}}})),
        "Reconcile" => vec![row()
            .with(flow())
            .with(UseSpec::on_field("mark", name, json!({"status": "status", "observePermission": "p"})))],
        "Schedules" => alone(json!({"kinds": ["every"], "max": 3, "minMs": 60_000, "outcomes": ["told"]})),
        "Rollups" => flowing(json!({"rollups": {"rows": {"schema": "Row", "link": "parent", "function": "count"}}})),
        "Dependencies" => flowing(json!({})),
        "Numbering" => marked(json!({"format": "INV-{seq}"})),
        "Derived" => {
            let text = json!({"description": "A string value", "type": ["string", "null"]});
            vec![TypeSpec::new("Row")
                .with_field(FieldSpec::new("title", "string"))
                .with_field(FieldSpec::new("summary", "string").with_schema(text))
                .with(UseSpec::on_type(name, json!({
                    "permission": "p",
                    "fields": {"summary": {"from": ["title"], "instruction": "i", "model": "m"}}
                })))]
        }
        "Formulas" => {
            let text = json!({"description": "A string value", "type": ["string", "null"]});
            vec![TypeSpec::new("Row")
                .with_field(FieldSpec::new("title", "string"))
                .with_field(FieldSpec::new("label", "string").with_schema(text))
                .with(UseSpec::on_type(name, json!({
                    "permission": "p", "fields": {"label": {"from": ["title"], "function": "f"}}
                })))]
        }
        "Provenance" => alone(json!({"fields": ["title"]})),
        "Stock" => alone(json!({"permission": "stock.adjust"})),
        "Holds" => holds(Vec::new()),
        "Waitlist" => holds(vec![UseSpec::on_type(name, json!({
            "claimant": "title", "offered": "offered", "accepted": "accepted", "released": "released",
            "offerMs": 1000, "offerPermission": "p"
        }))]),
        "Calendar" => alone(json!({
            "timeZone": "UTC", "hours": {"mon": [["09:00", "17:00"]]}, "capacity": 1,
            "slotMs": 900_000, "minMs": 900_000, "maxMs": 7_200_000, "permission": "p"
        })),
        "Payments" => alone(json!({
            "amount": {"field": "amount"}, "currency": "GBP", "record": {"permission": "payments.record"}
        })),
        "Recurrence" => alone(json!({
            "anchors": ["calendar"], "timeZone": "UTC", "horizonDays": 45, "permission": "p", "managePermission": "p"
        })),
        "Blueprint" => vec![
            TypeSpec::new("Row")
                .with_field(FieldSpec::new("title", "string"))
                .with(UseSpec::on_type(name, json!({
                    "schema": "Step", "parentLink": "run", "keyField": "step", "steps": {"design": {}}
                }))),
            TypeSpec::new("Step")
                .with(UseSpec::on_type("Constants", json!({"fields": ["step"]})))
                .with(UseSpec::on_type("Dependencies", json!({})))
                .with(flow())
                .with_field(FieldSpec::new("step", "string"))
                .with_field(FieldSpec::relation("runId", "string", "run", "Row")),
        ],
        "Aliased" => vec![row().with(UseSpec::on_field("title", name, json!({})))],
        "Moderation" => alone(json!({"reasons": ["spam"], "moderatorPermission": "p", "tombstoneField": "title", "authorField": "mark"})),
        "Collaborative" => {
            let mut title = FieldSpec::new("title", "string");
            title.schema = Some(json!({"type": "string", "x-collaborative-kind": "text"}));
            vec![TypeSpec::new("Row")
                .with_field(title)
                .with(UseSpec::on_type(name, json!({"fields": ["title"]})))]
        }
        "ServiceClock" => flowing(json!({
            "active": ["open"], "stopped": ["closed"], "targetMs": 7_200_000, "warningMs": 3_600_000,
            "permission": "p", "calendarVersion": "v1", "timeZone": "UTC", "hours": {"mon": [["09:00", "17:00"]]}
        })),
        "Checklist" => flowing(json!({"items": {"qa": {"resetOn": ["title"]}}, "gates": {"closed": ["qa"]}})),
        "Evidence" => alone(json!({})),
        "EffectiveDates" => alone(json!({"valueType": "integer", "writePermission": "p"})),
        "ExternalAction" => alone(json!({
            "recovery": "query", "leaseMs": 1000, "requestPermission": "p", "workerPermission": "p", "reviewPermission": "p"
        })),
        "Ordered" => marked(json!({})),
        "Tree" => alone(json!({"parent": "parent"})),
        other => panic!("{other} has no case here: add its simplest config"),
    };
    (types, own)
}

// The own fields of a case's row that its type has and no use owns.
fn own_of(spec: &TypeSpec, own: &Value) -> Value {
    let kept: Map<String, Value> = object(own.clone())
        .into_iter()
        .filter(|(field, _)| spec.fields.iter().any(|known| &known.name == field))
        .collect();
    Value::Object(kept)
}

// Deletes a row, leaves it past every deadline of its case and restores it,
// twice: no hook may answer with a defect, no deadline that falls due may be
// refused, and the row's own fields are as they were.
fn walk(core: Core, name: &str, types: Vec<TypeSpec>, own: Value) {
    let spec = types[0].clone();
    let mut host = Soft::new(core, types);
    let who = Caller::new("alice", ["p", "stock.adjust", "payments.record"]);
    let mut now = T0;
    host.create("Row", &who, now, "r1", own_of(&spec, &own))
        .unwrap_or_else(|refusal| panic!("{name}: create: {refusal:?}"));
    let before = host.row("Row", "r1").own;
    for turn in 0..2 {
        now += 1;
        host.delete("Row", &who, now, "r1")
            .unwrap_or_else(|refusal| panic!("{name}: delete {turn}: {refusal:?}"));
        now += 100 * DAY;
        host.restore("Row", &who, now, "r1", json!({}))
            .unwrap_or_else(|refusal| panic!("{name}: restore {turn}: {refusal:?}"));
        assert_eq!(host.row("Row", "r1").own, before, "{name}");
        host.fall_due(now);
        for (queued, outcome) in host.0.run_changes(&who, now) {
            outcome.unwrap_or_else(|refusal| panic!("{name}: {}: {refusal:?}", queued.key));
        }
        let read = Action::Read { key: "r1".into() };
        host.run("Row", &who, now, read)
            .unwrap_or_else(|refusal| panic!("{name}: read {turn}: {refusal:?}"));
    }
}

/// Every behavior the core registers answers a delete and a restore of its
/// row, with the simplest config it takes: no defect and no refusal, and
/// what falls due after runs.
#[test]
fn every_behavior_takes_its_row_back() {
    for name in NAMES {
        let (types, own) = simplest(name);
        walk(core(), name, types, own);
    }
}

/// A behavior with no Rust of its own does too.
#[test]
fn a_declared_behavior_takes_its_row_back() {
    let rating = include_str!("../../../../../examples/acme-schematic/ext/rating.behavior.json");
    let core = core_declaring(&[serde_json::from_str(rating).unwrap()]).unwrap();
    let spec = TypeSpec::new("Row")
        .with(UseSpec::on_type("acme.Rating", json!({"maxStars": 5})))
        .with_field(FieldSpec::new("title", "string"));
    walk(core, "acme.Rating", vec![spec], json!({"title": "Row"}));
}

/// A row that was not deleted, or is deleted for good, has nothing to
/// restore.
#[test]
fn a_live_row_is_not_restored() {
    let mut host = shop();
    let refused = host
        .restore("Checkout", &alice(), T0, "c1", json!({}))
        .unwrap_err();
    assert_eq!(refused.code, Code::NotFound);
}

#[test]
fn a_claim_locks_and_releases_supplies_together() {
    let mut host = shop();
    host.update(
        "Checkout",
        &alice(),
        T0,
        "c1",
        json!({"lines":[
            {"skuId":"rope","quantity":1},
            {"skuId":"anvil","quantity":1},
            {"skuId":"anvil","quantity":1}
        ]}),
    )
    .unwrap();
    let (steps, outcome) = host.steps(
        "Checkout",
        &alice(),
        T0,
        Action::Operation {
            key: "c1".into(),
            use_id: "status".into(),
            operation: "transition".into(),
            params: json!({"to":"held"}),
        },
    );
    // Take and release both lock the distinct supplies in sorted order,
    // refresh the claim under lock, then read supplies in claim order.
    let supplies = |steps: &[Step]| {
        assert_eq!(steps[0].reads(), [ReadRequest::row("Checkout", "c1")]);
        assert_eq!(
            steps[1].reads(),
            [ReadRequest::sub_rows("Checkout", "c1", "Holds", "items")]
        );
        assert_eq!(
            steps[2].locks(),
            ["anvil", "rope"].map(|key| LockKey::new(supply::lock_key("Sku", key)))
        );
        assert_eq!(steps[..2], steps[3..5]);
        assert_eq!(steps[5].reads(), [ReadRequest::spec("Sku")]);
        assert_eq!(
            steps[6].reads(),
            ["rope", "anvil"].map(|key| ReadRequest::row("Sku", key))
        );
        assert_eq!(
            steps[7].reads(),
            ["rope", "anvil"].map(|key| ReadRequest::sub_rows("Sku", key, "Stock", "holds"))
        );
    };
    assert_eq!(steps.len(), 9, "{steps:?}");
    supplies(&steps);
    assert!(outcome.into_result().is_ok());

    go(&mut host, "c1", "held").unwrap();
    assert_eq!(counts(&host, "anvil"), (3, 2));
    assert_eq!(counts(&host, "rope"), (3, 1));
    let (steps, outcome) = host.steps(
        "Checkout",
        &alice(),
        T0,
        Action::Delete { key: "c1".into() },
    );
    assert_eq!(steps.len(), 8, "{steps:?}");
    supplies(&steps);
    assert!(outcome.into_result().is_ok());
    host.delete("Checkout", &alice(), T0, "c1").unwrap();
    assert_eq!(counts(&host, "anvil"), (3, 0));
    assert_eq!(counts(&host, "rope"), (3, 0));
}
