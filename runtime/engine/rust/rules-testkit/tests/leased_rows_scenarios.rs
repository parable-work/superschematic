//! The hand-written scenarios of who works on a leased row
//! (`core-leased-rows.json`, #1260) replayed on the core: Lease's acquire
//! of a row an acquireOnly seat of Seats is taken in, by a subject seated
//! there and by others; a use Lease's exemptCallers names, whose deadline
//! moves a row past its holder while another caller's move is held; the
//! named state an exempt transition writes, for that deadline and for any
//! caller under `exempt`; and the define refusals. Every step must answer as the file writes, and the steps
//! the replayer maps must not drop below the floor.
//!
//! A subject in either UUID form, and a behavior's own acquire, are
//! `rules-behaviors/tests/seats.rs`'s and `tests/lease.rs`'s.

use superschematic_rules_testkit::{hand_written_path, ported, replay_path};

/// The steps of `core-leased-rows.json` the replayer maps and compares: all
/// of its 5 scenarios', the 5 `open` steps among them, which count and
/// compare nothing.
const FLOOR: usize = 64;

#[test]
fn leased_rows_scenarios_replay_on_the_core() {
    let report = replay_path(&hand_written_path("core-leased-rows"), &ported)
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
