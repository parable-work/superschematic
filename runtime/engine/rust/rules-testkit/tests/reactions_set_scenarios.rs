//! The hand-written scenarios of Reactions' set (#818,
//! `core-reactions-set.json`) replayed on the core: a rule that sets own
//! fields of the row itself (a literal, null, a field of the row), the
//! row's own rule hearing that write from its change queue, and a set that
//! leaves the fields as they are writing nothing; a rule that sets fields
//! of the row its link points at with fields of the row it heard, the
//! target's own rule hearing the write, and a guard of the target (a
//! StateRules state that freezes a field) vetoing an update, which leaves
//! the target and lets the rule's other set stand; an anyTerminal rule
//! that sets a field to one of the linking row it heard; a rule that moves
//! and sets as one step (#1253), on the row and through a link, into a state
//! that requires one of the fields and freezes another, and a target whose
//! move is vetoed or has no transition keeping its fields; a completed cycle
//! that hands each of its unfinished issues to the next cycle of its team
//! by week (each, unfinished, next), the last cycle handing them to none;
//! and the define refusals, a then that neither moves nor sets, a then with
//! each that moves and a next of a field that is no relation among them. No
//! engine ran a set, so no recording holds these. Every step must answer as
//! the file writes, and the steps the replayer maps must not drop below the
//! floor.

use superschematic_rules_testkit::{hand_written_path, ported, replay_path};

/// The steps of `core-reactions-set.json` the replayer maps and compares:
/// all 127 of its 6 scenarios', the 6 `open` steps among them, which count
/// and compare nothing, and the runDues, which count once the changes they
/// ran answered. None is left out.
const FLOOR: usize = 127;

#[test]
fn reactions_set_scenarios_replay_on_the_core() {
    let report = replay_path(&hand_written_path("core-reactions-set"), &ported)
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
