//! The hand-written scenarios of a history a person can use
//! (`core-revisions-fold.json`, #1360) replayed on the core: changes folded
//! into one revision and what ends it, names, restores, a list from either
//! end, and the revisions `keep` deletes. The format has no word for a field
//! a restore leaves as it is, so those are
//! `rules-behaviors/tests/revisions.rs`'s. Every step must answer as the
//! file writes, and the steps the replayer maps must not drop below the
//! floor.

use superschematic_rules_testkit::{hand_written_path, ported, replay_path};

/// The steps of `core-revisions-fold.json` the replayer maps and compares:
/// every one of its 2 scenarios', the 2 `open` steps among them, which count
/// and compare nothing.
const FLOOR: usize = 58;

#[test]
fn revisions_fold_scenarios_replay_on_the_core() {
    let report = replay_path(&hand_written_path("core-revisions-fold"), &ported)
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
