//! Stock.low as an owned column maintained by the core across creates, stock
//! operations, own lowAt field updates, and deletes (#587).

mod support;
mod tables;

use serde_json::json;
use superschematic_rules::{Caller, FieldSpec, TypeSpec, UseSpec};
use superschematic_rules_behaviors::{core, stock};
use support::changed;
use tables::Host;

const T0: i64 = 1_772_323_200_000;

#[test]
fn low_owned_column_tracks_counts_and_own_low_at_field_updates() {
    let spec = TypeSpec::new("Sku")
        .with(UseSpec::on_type(
            stock::NAME,
            json!({"permission": "stock.adjust", "lowAt": {"field": "reorderAt"}}),
        ))
        .with_field(FieldSpec::new("reorderAt", "Generic.Int64"));
    let mut host = Host::new(core(), vec![spec]);
    let clerk = Caller::new("clerk", ["stock.adjust"]);

    // Create starts at 0 on hand with reorderAt 5 -> low = true.
    changed(host.create("Sku", &clerk, T0, "s1", json!({"reorderAt": 5})));
    assert_eq!(
        host.row("Sku", "s1").owned[stock::NAME][stock::LOW],
        json!(true)
    );

    // Receive 10 units -> available 10 > 5 -> low = false.
    changed(host.invoke(
        "Sku",
        &clerk,
        T0 + 1,
        "s1",
        stock::NAME,
        stock::RECEIVE_STOCK,
        json!({"quantity": 10, "reason": "restock"}),
    ));
    assert_eq!(
        host.row("Sku", "s1").owned[stock::NAME][stock::LOW],
        json!(false)
    );

    // Raising reorderAt to 12 via row update triggers after_change -> low = true.
    changed(host.update("Sku", &clerk, T0 + 2, "s1", json!({"reorderAt": 12})));
    assert_eq!(
        host.row("Sku", "s1").owned[stock::NAME][stock::LOW],
        json!(true)
    );

    // Clearing reorderAt via row update -> low = false.
    changed(host.update("Sku", &clerk, T0 + 3, "s1", json!({"reorderAt": null})));
    assert_eq!(
        host.row("Sku", "s1").owned[stock::NAME][stock::LOW],
        json!(false)
    );

    // Deleting the row succeeds without writing to the deleted row.
    let changes = changed(host.delete("Sku", &clerk, T0 + 4, "s1"));
    assert_eq!(changes.rows.len(), 1);
}
