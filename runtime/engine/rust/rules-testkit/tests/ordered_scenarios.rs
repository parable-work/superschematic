//! The hand-written scenarios of Ordered (`core-ordered.json`, #1316)
//! replayed on the core: a create at the end of its group, each value of
//! within a group and the rows that hold none another; each move, beside a
//! row and to an end, and the moves that leave their row where it is; the
//! moves refused beside a row of another group, the row itself and no row;
//! a caller's write of the position and its place refused; arrange moving
//! the fewest rows, held to a group, every row of it and no other; an
//! update that changes within; a delete; a table with no within; within
//! held while the table has rows; and the define refusals. Every step must
//! answer as the file writes, and the steps the replayer maps must not
//! drop below the floor.

use superschematic_rules_testkit::{hand_written_path, ported, replay_path};

/// The steps of `core-ordered.json` the replayer maps and compares: all 80
/// of its 3 scenarios', the 3 `open` steps among them, which count and
/// compare nothing. None is left out: a caller's write of the position is
/// the core's to refuse, so the replayer hands it the write.
const FLOOR: usize = 80;

#[test]
fn ordered_scenarios_replay_on_the_core() {
    let report = replay_path(&hand_written_path("core-ordered"), &ported)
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
