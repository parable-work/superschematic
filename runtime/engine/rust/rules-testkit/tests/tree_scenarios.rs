//! The hand-written scenarios of Tree (`core-tree.json`, #1360) replayed on
//! the core: rows made under one another; a move under a row below refused,
//! one beside a row, last and nowhere new; the rows above and below; a copy
//! and a delete that take the rows below along; the bounds; and the define
//! refusals. The format has no word for a row a delete keeps, so a restore,
//! a purge and the trash are `rules-behaviors/tests/tree.rs`'s. Every step
//! must answer as the file writes, and the steps the replayer maps must not
//! drop below the floor.

use superschematic_rules_testkit::{hand_written_path, ported, replay_path};

/// The steps of `core-tree.json` the replayer maps and compares: all 53 of
/// its 3 scenarios', the 3 `open` steps among them, which count and compare
/// nothing.
const FLOOR: usize = 53;

#[test]
fn tree_scenarios_replay_on_the_core() {
    let report = replay_path(&hand_written_path("core-tree"), &ported)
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
