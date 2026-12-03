//! The hand-written scenarios of Timers' write start (#813,
//! `core-timers-write.json`) replayed on the core: a deadline due afterMs
//! after the last command that wrote the row (the create, an update, a
//! transition), a row idle for afterMs moved by its fire, which starts it
//! nothing again, nor does the fire's move heard from the change queue,
//! while the next write does; a raw write heard from the change queue,
//! queued behind the creates, starting it again from the write's time; the
//! use's own snooze and reset keeping theirs; and a message in the row's
//! conversation, a write beside the row, starting nothing. The engine had
//! no write start, so no recording holds these. Every step must answer as
//! the file writes, and the steps the replayer maps must not drop below
//! the floor.

use superschematic_rules_testkit::{hand_written_path, ported, replay_path};

/// The steps of `core-timers-write.json` the replayer maps and compares:
/// 48 of its 3 scenarios' 49, the 3 `open` steps among them, which count
/// and compare nothing, and the runDues, which count once the changes and
/// deadlines they ran answered. The one left out is the raw write, which
/// the replayer applies past the adapter and does not compare.
const FLOOR: usize = 48;

#[test]
fn timers_write_scenarios_replay_on_the_core() {
    let report = replay_path(&hand_written_path("core-timers-write"), &ported)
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
