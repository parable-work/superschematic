//! The schedule is read at an explicit business date, independently of
//! the command timestamp. All mutations run through the ordinary host.

mod support;
mod tables;

use serde_json::{json, Value};
use superschematic_rules::{
    Action, Answer, Caller, Command, LockKey, Outcome, ReadRequest, Refusal, Source, TypeSpec,
    UseSpec,
};
use superschematic_rules_behaviors::{core, effective_dates::NAME};
use support::{caller, changed, define, refused, result, veto_of};
use tables::Host;

fn price(config: Value) -> TypeSpec {
    TypeSpec::new("Price").with(UseSpec::on_type(NAME, config))
}

fn config(kind: &str) -> Value {
    json!({"writePermission":"price.edit","readPermission":"price.read","valueType":kind})
}

fn editor() -> Caller {
    caller("editor", &["price.edit", "price.read"])
}

fn hosting(kind: &str) -> Host {
    let mut host = Host::new(core(), [price(config(kind))]);
    changed(host.create("Price", &editor(), 1, "sku", json!({})));
    host
}

fn invoke(host: &mut Host, operation: &str, params: Value) -> Outcome {
    host.invoke("Price", &editor(), 2, "sku", NAME, operation, params)
}

fn resolve(host: &mut Host, date: &str) -> Value {
    result(invoke(host, "resolveAt", json!({"date":date})))
}

fn pinned(host: &mut Host, version: &Value) -> Value {
    result(invoke(
        host,
        "getEffectiveVersion",
        json!({"version":version}),
    ))
}

#[test]
fn adjacent_dates_gaps_and_non_overlapping_business_keys() {
    let mut host = hosting("integer");
    let next = result(invoke(
        &mut host,
        "schedule",
        json!({"from":"2028-03-01","value":1299}),
    ));
    let prior = result(invoke(
        &mut host,
        "schedule",
        json!({"from":"2028-02-01","until":"2028-03-01","value":1199}),
    ));
    assert_ne!(next["version"], prior["version"]);
    let row_version = host.row("Price", "sku").version;
    assert_eq!(row_version, 3);
    assert_eq!(resolve(&mut host, "2028-01-31"), json!({"found":false}));
    assert_eq!(resolve(&mut host, "2028-02-29")["interval"], prior);
    assert_eq!(resolve(&mut host, "2028-03-01")["interval"], next);
    assert_eq!(resolve(&mut host, "9999-12-31")["interval"], next);

    for proposed in [
        json!({"from":"2028-03-01","value":1299}),
        json!({"from":"2028-02-10","until":"2028-02-13","value":1199}),
        json!({"from":"2028-01-01","until":"2028-04-01","value":1}),
        json!({"from":"2028-01-01","until":"2028-02-02","value":999}),
    ] {
        assert_eq!(
            veto_of(invoke(&mut host, "schedule", proposed)).0,
            "interval_overlap"
        );
    }
    assert_eq!(host.row("Price", "sku").version, row_version);
    assert_eq!(host.tables.sub_rows.len(), 2);
    changed(host.create("Price", &editor(), 3, "second", json!({})));
    changed(host.invoke(
        "Price",
        &editor(),
        4,
        "second",
        NAME,
        "schedule",
        json!({"from":"2028-02-01","value":99}),
    ));
    assert_eq!(resolve(&mut host, "2028-03-01")["interval"], next);
}

#[test]
fn a_backdated_correction_splits_a_range_and_preserves_the_order_snapshot() {
    let mut host = hosting("integer");
    let order = result(invoke(
        &mut host,
        "schedule",
        json!({"from":"2025-01-01","value":1299}),
    ));
    let original = &order["version"];
    assert_eq!(resolve(&mut host, "2025-01-15")["interval"], order);
    let edit = result(invoke(
        &mut host,
        "supersede",
        json!({"version":original,"from":"2025-01-10","until":"2025-01-20","value":1099}),
    ));
    let change = &edit["interval"];
    assert_eq!(edit["retained"].as_array().unwrap().len(), 2);
    let before = resolve(&mut host, "2025-01-09");
    let after = resolve(&mut host, "2025-01-20");
    assert_eq!(before["interval"]["value"], 1299);
    assert_eq!(before["interval"]["version"], edit["retained"][0]);
    assert_eq!(after["interval"]["version"], edit["retained"][1]);
    assert_eq!(after["interval"]["value"], 1299);
    assert_eq!(resolve(&mut host, "2025-01-10")["interval"], *change);
    assert_eq!(resolve(&mut host, "2025-01-15")["interval"]["value"], 1099);
    assert_eq!(
        pinned(&mut host, original),
        json!({"found":true,"active":false,"interval":order})
    );

    for operation in ["cancel", "supersede"] {
        let mut params = json!({"version":original});
        if operation == "supersede" {
            params["from"] = json!("2025-01-15");
            params["value"] = json!(1200);
        }
        assert_eq!(
            veto_of(invoke(&mut host, operation, params)).0,
            "inactive_version"
        );
    }
    let cancel = json!({"version":change["version"]});
    assert_eq!(result(invoke(&mut host, "cancel", cancel.clone())), cancel);
    assert_eq!(resolve(&mut host, "2025-01-10"), json!({"found":false}));
    assert_eq!(resolve(&mut host, "2025-01-20"), after);
    assert_eq!(
        pinned(&mut host, &change["version"]),
        json!({"found":true,"active":false,"interval":change})
    );
    assert_eq!(pinned(&mut host, &json!("missing")), json!({"found":false}));
    assert_eq!(
        veto_of(invoke(&mut host, "cancel", cancel)).0,
        "inactive_version"
    );
    changed(invoke(
        &mut host,
        "schedule",
        json!({"from":"2025-01-10","until":"2025-01-20","value":1150}),
    ));
    assert_eq!(pinned(&mut host, original)["interval"], order);
}

#[test]
fn a_bounded_policy_cannot_be_extended_by_superseding_it() {
    let mut host = hosting("object");
    let first = result(invoke(
        &mut host,
        "schedule",
        json!({"from":"2026-01-01","until":"2026-08-01","value":{"refund":{"days":14}}}),
    ));
    for (from, until) in [("2025-12-31", "2026-01-05"), ("2026-07-01", "2026-08-02")] {
        assert_eq!(
            veto_of(invoke(
                &mut host,
                "supersede",
                json!({"version":first["version"],"from":from,"until":until,"value":{}})
            ))
            .0,
            "outside_interval"
        );
    }
    let next = result(invoke(
        &mut host,
        "supersede",
        json!({"version":first["version"],"from":"2026-05-01","value":{"refund":{"days":30}}}),
    ));
    assert_eq!(next["retained"].as_array().unwrap().len(), 1);
    assert_eq!(next["interval"]["until"], "2026-08-01");
    assert_eq!(
        resolve(&mut host, "2026-04-30")["interval"]["value"],
        first["value"]
    );
    assert_eq!(
        resolve(&mut host, "2026-05-01")["interval"]["value"]["refund"]["days"],
        30
    );
    assert_eq!(resolve(&mut host, "2026-08-01")["found"], false);
}

#[test]
fn invalid_dates_and_wrong_value_types_leave_no_changes() {
    let mut host = hosting("integer");
    for proposed in [
        json!({"from":"2027-02-29","value":1}),
        json!({"from":"2026-01-01","until":"2026-04-31","value":1}),
        json!({"from":"2026-01-01","until":"2026-01-01","value":1}),
        json!({"from":"2026-02-01","until":"2026-01-01","value":1}),
    ] {
        assert_eq!(
            veto_of(invoke(&mut host, "schedule", proposed)).0,
            "invalid_interval"
        );
    }
    assert_eq!(
        veto_of(invoke(&mut host, "resolveAt", json!({"date":"0000-01-01"}))).0,
        "invalid_interval"
    );
    assert_eq!(
        refused(invoke(
            &mut host,
            "resolveAt",
            json!({"date":"2026-04-01T00:00:00Z"})
        ))["class"],
        "OperationParamsError"
    );
    for value in [
        json!("1299"),
        json!(12.9),
        json!(9007199254740992_i64),
        json!(false),
        json!({}),
    ] {
        assert_eq!(
            veto_of(invoke(
                &mut host,
                "schedule",
                json!({"from":"2026-01-01","value":value})
            ))
            .0,
            "invalid_value"
        );
    }
    assert_eq!(host.row("Price", "sku").version, 1);
    assert!(host.tables.sub_rows.is_empty());
    for (kind, value) in [
        ("number", json!(1.25)),
        ("boolean", json!(false)),
        ("string", json!("gold")),
    ] {
        let mut host = hosting(kind);
        changed(invoke(
            &mut host,
            "schedule",
            json!({"from":"2026-01-01","value":value}),
        ));
        assert_eq!(resolve(&mut host, "2026-01-01")["interval"]["value"], value);
    }
}

#[test]
fn permissions_and_config_changes_preserve_type_and_history() {
    for bad in [
        json!({"valueType":"integer"}),
        json!({"valueType":"integer","writePermission":""}),
        config("invalid"),
    ] {
        assert!(define(&core(), &price(bad)).is_err());
    }
    let mut host = hosting("integer");
    let reader = caller("reader", &["price.read"]);
    let guest = caller("guest", &[]);
    let proposal = json!({"from":"2026-01-01","value":1299});
    let interval = result(invoke(&mut host, "schedule", proposal.clone()));
    for (who, op, params) in [
        (&reader, "schedule", proposal),
        (&reader, "supersede", interval.clone()),
        (&reader, "cancel", json!({"version":interval["version"]})),
        (&guest, "resolveAt", json!({"date":"2026-01-01"})),
        (
            &guest,
            "getEffectiveVersion",
            json!({"version":interval["version"]}),
        ),
    ] {
        assert_eq!(
            refused(host.invoke("Price", who, 3, "sku", NAME, op, params))["code"],
            "forbidden"
        );
    }
    let publish = Command::new(
        editor(),
        4,
        Action::Publish {
            from: Some(host.spec("Price")),
        },
    );
    for unsafe_change in [price(config("string")), TypeSpec::new("Price")] {
        assert!(host
            .core
            .drive(&unsafe_change, &publish, &mut host.tables)
            .into_result()
            .is_err());
    }
    let public = price(json!({"valueType":"integer","writePermission":"sale.edit"}));
    changed(host.core.drive(&public, &publish, &mut host.tables));
    host.tables.specs.insert("Price".into(), public);
    assert_eq!(
        result(host.invoke(
            "Price",
            &guest,
            5,
            "sku",
            NAME,
            "resolveAt",
            json!({"date":"2026-01-01"})
        ))["interval"],
        interval
    );
}

// A writer has loaded the business row and is waiting for a competing
// transaction to commit. Its interval reads must happen after the lock.
struct CompetingWriter<'a> {
    host: &'a mut Host,
    locked: bool,
}

impl Source for CompetingWriter<'_> {
    fn answer(&mut self, request: &ReadRequest) -> Result<Answer, Refusal> {
        if matches!(request, ReadRequest::SubRows { .. }) {
            assert!(self.locked, "schedule was read before locking");
        }
        self.host.tables.answer(request)
    }

    fn lock(&mut self, key: &LockKey) -> Result<(), Refusal> {
        assert_eq!(key.as_str(), "EffectiveDates/Price/sku");
        if !self.locked {
            changed(invoke(
                self.host,
                "schedule",
                json!({"from":"2027-04-01","value":1299}),
            ));
        }
        self.locked = true;
        Ok(())
    }
}

#[test]
fn competing_schedules_cannot_both_fill_an_empty_range() {
    let mut host = hosting("integer");
    let contender = Command::new(
        editor(),
        10,
        Action::Operation {
            key: "sku".into(),
            use_id: NAME.into(),
            operation: "schedule".into(),
            params: json!({"from":"2027-03-01","until":"2027-05-01","value":1599}),
        },
    )
    .with_request("contender");
    let spec = host.spec("Price");
    let mut source = CompetingWriter {
        host: &mut host,
        locked: false,
    };
    let loser = core().drive(&spec, &contender, &mut source);
    assert_eq!(veto_of(loser).0, "interval_overlap");
    assert_eq!(host.tables.sub_rows.len(), 1);
    assert_eq!(resolve(&mut host, "2027-04-01")["interval"]["value"], 1299);
}
