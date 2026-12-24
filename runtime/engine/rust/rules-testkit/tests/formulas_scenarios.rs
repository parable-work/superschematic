//! The hand-written scenarios of Formulas (`core-formulas.json`, #1312,
//! #1313) replayed on the core: a new row stale down its chain, pending's
//! items in dependency order and the basis, a chain settled by one call, a
//! value for a field that awaits another skipped, a caller's write of a
//! formula field refused, a basis that moved vetoed, a field whose input
//! settled to the value it held left fresh, a failed function failing the
//! field that reads it, staleFormulas a page at a time and with all, a
//! list filtered on the stale flag, the permission, and the define
//! refusals; an override (#1319), held, skipped by a settle, read by what
//! reads its field and given back by recompute; and an order's paths and
//! sets (#1315), a set's where with tests beyond equality among them, a
//! line's write that crosses a test heard by the order it points at; a
//! lookup by a unique key, a running total over the row before in an
//! Ordered field's order, and a set's or, paths and dates (#1315). Every
//! step must answer as the file writes, and the steps the replayer
//! maps must not drop below the floor.

use superschematic_rules_testkit::{hand_written_path, ported, replay_path};

/// The steps of `core-formulas.json` the replayer maps and compares: all
/// 235 of its 7 scenarios', the 7 `open` steps among them, which count and
/// compare nothing. None is left out.
const FLOOR: usize = 235;

#[test]
fn formulas_scenarios_replay_on_the_core() {
    let report = replay_path(&hand_written_path("core-formulas"), &ported)
        .unwrap_or_else(|error| panic!("{error}"));
    println!("{}", report.details());
    assert!(
        report.mismatches().is_empty(),
        "the core answered otherwise than the file writes:\n{}",
        report.details()
    );
    assert!(
        report.checked() >= FLOOR,
        "{} steps checked, under the floor of {FLOOR}:\n{}",
        report.checked(),
        report.details()
    );
}
