//! Workflow's named states' hand-written scenarios
//! (`core-workflow-named.json`, #817) replayed on the core: a transition to
//! a named state moves the status to its category and sets the relation in
//! the same command, a move between two named states of one category sets
//! the relation alone, `to` alone takes the category's first named state by
//! order or none, another team's named state is refused, and a create starts
//! in a named state of the initial category alone, which the engine
//! recorded none of. Every step must answer as the file writes, and the
//! steps the replayer maps must not drop below the floor.

use superschematic_rules_testkit::{hand_written_path, ported, replay_path};

/// The steps of `core-workflow-named.json` the replayer maps and compares:
/// all 44 of its 2 scenarios', the 2 `open` steps among them, which count
/// and compare nothing. None is left out.
const FLOOR: usize = 44;

#[test]
fn workflow_named_scenarios_replay_on_the_core() {
    let report = replay_path(&hand_written_path("core-workflow-named"), &ported)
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
