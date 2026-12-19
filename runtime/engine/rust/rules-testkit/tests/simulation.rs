//! Exercise the executable with the files shipped in the simulation guide.

use std::process::Command;

use serde_json::{json, Value};

const SIMULATE: &str = env!("CARGO_BIN_EXE_superschematic-simulate");

fn report(args: &[&str], status: i32) -> Value {
    let output = Command::new(SIMULATE).args(args).output().unwrap();
    assert_eq!(
        output.status.code(),
        Some(status),
        "{}\n{}",
        String::from_utf8_lossy(&output.stderr),
        String::from_utf8_lossy(&output.stdout),
    );
    serde_json::from_slice(&output.stdout).unwrap()
}

#[test]
fn claim_is_atomic_even_when_the_last_effect_is_refused() {
    let observed = report(
        &["../../../../examples/engine-jobs/claim.json", "--explain"],
        0,
    );
    let rejected = &observed["steps"][2];
    assert_eq!(
        rejected["outcome"]["row"],
        rejected["explanation"]["before"]
    );
    assert_eq!(rejected["outcome"]["rows"], json!([]));
    assert_eq!(rejected["outcome"]["subRows"], json!([]));
    assert_eq!(
        rejected["explanation"]["rulePath"],
        "/declarations/0/rules/operations/startJob"
    );
    assert_eq!(
        rejected["explanation"]["rules"]["effects"][2]["call"]["use"],
        "Budget"
    );
    let accepted = &observed["steps"][4]["outcome"];
    assert_eq!(accepted["deadlines"][0]["name"], "expire");
    assert_eq!(accepted["result"]["token"], 1);
}

#[test]
fn lease_expiry_and_veto_are_reproducible() {
    let args = ["examples/lease.json", "--explain"];
    let observed = report(&args, 0);
    assert_eq!(observed, report(&args, 0));
    assert_eq!(observed["passed"], true);
    let steps = &observed["steps"];
    assert_eq!(steps[1]["explanation"]["uses"][0]["config"]["ttlMs"], 3000);
    assert_eq!(steps[1]["explanation"]["locks"], json!([]));
    let rejected = &steps[2];
    assert_eq!(
        rejected["explanation"]["before"],
        rejected["outcome"]["row"]
    );
    let refusal = &rejected["outcome"]["refusal"];
    assert_eq!(refusal["status"], 409);
    assert_eq!(refusal["details"]["vetoCode"], "held_by_another");
    assert_eq!(refusal["details"]["vetoDetails"]["expiresAt"], 4000);
    assert_eq!(steps[4]["outcome"]["result"]["Lease"]["active"], false);
}

#[test]
fn shorter_lease_changes_the_deadline_and_admits_the_second_caller() {
    let observed = report(
        &[
            "examples/lease.json",
            "--against",
            "examples/lease-shorter.json",
            "--explain",
        ],
        1,
    );
    assert_eq!(observed["passed"], false);
    assert_eq!(observed["failures"], json!([]));
    let changes = observed["differences"].as_array().unwrap();
    assert_eq!(changes.len(), 4);
    // A config change alone does not count. The first affected step is acquire.
    assert_eq!(changes[0]["step"], 2);
    assert_eq!(changes[0]["after"]["deadlines"][0]["at"], 3000);
    assert_eq!(changes[1]["before"]["refusal"]["code"], "vetoed");
    assert_eq!(changes[1]["after"]["result"]["token"], 3);
    assert_eq!(changes[2]["after"]["commands"], json!([]));
    assert_eq!(changes[3]["after"]["result"]["Lease"]["active"], true);
}

#[test]
fn comment_emits_an_event_and_leaves_the_original_timer_armed() {
    let observed = report(
        &[
            "examples/timers.json",
            "--against",
            "examples/timers-later.json",
        ],
        1,
    );
    assert_eq!(observed["failures"], json!([]));
    let steps = &observed["steps"];
    assert!(steps[0].get("explanation").is_none());
    assert_eq!(steps[1]["outcome"]["events"][0]["kind"], "mentioned");
    assert!(!steps[1]["outcome"]["subRows"]
        .as_array()
        .unwrap()
        .is_empty());
    assert_eq!(steps[0]["outcome"]["pendingChanges"], 1);
    assert_eq!(steps[2]["outcome"]["pendingChanges"], 0);
    assert_eq!(steps[2]["outcome"]["commands"][0]["queuedBy"], Value::Null);
    assert_eq!(steps[2]["outcome"]["commands"][0]["change"]["at"], 1000);
    let changes = &observed["differences"];
    assert_eq!(changes[0]["after"]["deadlines"][0]["at"], 4000);
    assert_eq!(changes[1]["step"], 4);
    assert_eq!(
        changes[2]["after"]["row"]["owned"]["status"]["status"],
        "open"
    );
}

#[test]
fn invalid_input_has_a_distinct_exit_status() {
    for args in [
        vec!["examples/lease-shorter.json"],
        vec!["examples/lease.json", "--against"],
        vec!["--unknown"],
    ] {
        let output = Command::new(SIMULATE).args(args).output().unwrap();
        assert_eq!(output.status.code(), Some(2));
        assert!(output.stdout.is_empty());
        assert!(!output.stderr.is_empty());
    }
}

#[test]
fn reminders_replace_clear_and_emit_once() {
    let observed = report(&["examples/reminders.json", "--explain"], 0);
    let steps = &observed["steps"];
    let rejected = &steps[1]["outcome"];
    assert_eq!(rejected["row"], steps[1]["explanation"]["before"]);
    assert_eq!(rejected["events"], json!([]));
    let latest = &steps[3]["outcome"]["deadlines"][0];
    assert_eq!(latest["at"], steps[2]["outcome"]["deadlines"][0]["at"]);
    let delivered = &steps[5]["outcome"]["commands"][0]["outcome"];
    assert_eq!(delivered["events"][0]["payload"], latest["payload"]);
    assert_eq!(delivered["events"][0]["payload"]["recipient"], "alice");
    for index in [4, 6, 9] {
        assert_eq!(steps[index]["outcome"]["commands"], json!([]));
    }
}

#[test]
fn checks_survive_unrelated_edits_but_cannot_be_revived_by_reverting_a_field() {
    let observed = report(&["examples/checklist.json", "--explain"], 0);
    let steps = &observed["steps"];
    assert_eq!(
        steps[8]["outcome"]["result"]["missing"]["released"],
        json!([])
    );
    assert_eq!(
        steps[11]["outcome"]["result"]["checks"],
        json!([
            {"item":"notes","actor":"alice","complete":true,"changedAt":7,"evidence":"Published changelog"},
            {"item":"qa","actor":"bob","complete":false,"changedAt":4,"evidence":"Run 1","invalidatedAt":10}
        ])
    );
    assert_eq!(
        steps[13]["outcome"]["result"]["missing"]["released"],
        json!([])
    );
    assert_eq!(observed["passed"], true);
}

#[test]
fn a_timer_that_moves_a_named_workflow_state_invalidates_its_check() {
    assert_eq!(
        report(&["examples/checklist-timer.json"], 0)["passed"],
        true
    );
}

#[test]
fn review_and_service_time_examples_pass() {
    for example in ["examples/evidence.json", "examples/service-clock.json"] {
        assert_eq!(report(&[example, "--explain"], 0)["passed"], true);
    }
}

/// A line's formulas (#1312, #1313): a caller's write of a formula field
/// refused, the chain settled in dependency order by one call, a basis
/// that moved vetoed, a field whose input settled to the value it held
/// left fresh, and a failed function failing the field that reads it. An
/// order's (#1315, #1319): its customer's tier read through a path, its
/// lines' totals as a set with a condition, a person's value over an
/// overridable field held past a settle and given back by recompute, and
/// a line's write that leaves the set heard by the order.
#[test]
fn the_formulas_example_settles_a_chain_and_stops_where_a_value_did_not_move() {
    let formulas = report(&["examples/formulas.json", "--explain"], 0);
    assert_eq!(formulas["passed"], true);
    let own = |step: usize| formulas["steps"][step]["outcome"]["row"]["own"].clone();
    assert_eq!(own(4)["subtotal"], 10);
    assert_eq!(own(4)["total"], 15);
    // 5 x 2 is the subtotal 2 x 5 was: total, which awaited it, is fresh
    // without a value given for it.
    assert_eq!(
        formulas["steps"][7]["outcome"]["row"]["owned"]["Formulas"]["hasStale"],
        false
    );
    assert_eq!(own(7)["total"], 15);
    let failed = &formulas["steps"][9]["outcome"]["row"]["owned"]["Formulas"];
    assert_eq!(failed["hasError"], true);
    assert_eq!(failed["settled"]["total"]["error"]["class"], "input");
    // The order reads its customer's tier and the sum of its lines'
    // totals; the first line, of no order, is in no set.
    let result = |step: usize| formulas["steps"][step]["outcome"]["result"].clone();
    assert_eq!(
        result(17)["items"][0]["inputs"],
        json!({"customer.tier": "gold"})
    );
    assert_eq!(
        result(17)["items"][1]["inputs"],
        json!({"lines": 15, "shipping": 5})
    );
    // The clerk's discount holds: what reads it is computed from it, and
    // the host's value for it is skipped.
    assert_eq!(result(20)["items"][0]["inputs"]["discount"], 0);
    let order = &formulas["steps"][21]["outcome"]["row"];
    assert_eq!(order["own"]["discount"], 0);
    assert_eq!(order["own"]["due"], 20);
    assert_eq!(
        order["owned"]["Formulas"]["settled"]["discount"]["overridden"]["by"],
        "alice"
    );
    // A line whose quantity falls to 0 leaves the set, which the order
    // hears from the line's change; recompute gives the discount back.
    assert_eq!(
        formulas["steps"][23]["outcome"]["commands"][0]["outcome"]["rows"][0]["key"],
        "o1"
    );
    assert_eq!(result(25)["items"][1]["inputs"]["lines"], 0);
    assert_eq!(result(25)["items"][0]["field"], "discount");
}

/// A sheet's rows in the order a person sets (#1316): a create at the end
/// of its sheet, a move that writes the one row and one that writes none,
/// a move beside a row of another sheet and a write of the position
/// refused, an arrange that writes the fewest rows, and a row that changes
/// sheet placed at the end of the one it joins.
#[test]
fn the_ordered_example_moves_one_row_and_arranges_with_the_fewest_writes() {
    let ordered = report(&["examples/ordered.json", "--explain"], 0);
    assert_eq!(ordered["passed"], true);
    let position =
        |step: usize| ordered["steps"][step]["outcome"]["row"]["owned"]["rank"]["position"].clone();
    // Each sheet starts at the middle key, and a create goes a step above
    // the last.
    assert_eq!(
        [position(0), position(1), position(2)],
        ["V", "V0001", "V0002"]
    );
    assert_eq!(position(3), "V");
    // Water moves between Rent and Power; the same move again writes
    // nothing.
    assert_eq!(position(4), "V0000V");
    assert_eq!(
        ordered["steps"][5]["outcome"]["rows"],
        serde_json::json!([])
    );
    // Power joins the plan after Launch.
    assert_eq!(position(10), "V0001");
}

#[test]
fn fulfillment_examples_cover_expiry_price_corrections_and_lost_responses() {
    let waitlist = report(&["examples/waitlist.json", "--explain"], 0);
    assert_eq!(waitlist["passed"], true);
    let winner = &waitlist["steps"][13]["outcome"]["result"];
    assert_eq!(winner, &json!({"state": "accepted", "position": 2}));
    assert_eq!(
        waitlist["steps"][14]["outcome"]["result"]["Stock"]["available"],
        0
    );

    let prices = report(&["examples/effective-dates.json", "--explain"], 0);
    assert_eq!(prices["passed"], true);
    let original = &prices["steps"][5]["outcome"]["result"]["interval"];
    let retired = &prices["steps"][8]["outcome"]["result"];
    assert_eq!(retired["active"], false);
    assert_eq!(&retired["interval"], original);

    let action = report(&["examples/external-action.json", "--explain"], 0);
    assert_eq!(action["passed"], true);
    let result = &action["steps"][6]["outcome"]["result"];
    assert_eq!(result["state"], "succeeded");
    assert_eq!(result["attempt"], 1);
    assert_eq!(result["history"][0]["outcome"], "unknown");
    assert_eq!(result["history"][0]["recovery"]["method"], "query");
}
