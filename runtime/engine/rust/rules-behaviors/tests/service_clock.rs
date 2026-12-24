//! ServiceClock through the same command, queue and in-memory adapter as
//! the other built-ins. Every timestamp is an explicit UTC instant.

#[path = "support/soft.rs"]
mod soft;
mod support;

use serde_json::{json, Map, Value};
use soft::Soft;
use superschematic_rules::{
    Action, Caller, ChangeSet, RowChange, RowImage, TypeSpec, UseSpec, WriteKind,
};
use superschematic_rules_behaviors::{
    core,
    service_clock::{BREACH, GET_SERVICE_CLOCK, NAME, WARNING},
};
use support::{caller, changed, define, refused, result, Host};

const MIN: i64 = 60_000;

fn at(iso: &str) -> i64 {
    iso.parse::<jiff::Timestamp>().unwrap().as_millisecond()
}

fn config() -> Value {
    json!({
        "active":["open"], "paused":["waiting"], "stopped":["resolved"],
        "targetMs":120*MIN, "warningMs":60*MIN, "permission":"ticket.clock",
        "calendarVersion":"east-1", "timeZone":"America/New_York",
        "hours": {
            "mon":[["09:00","17:00"]], "tue":[["09:00","17:00"]], "wed":[["09:00","17:00"]],
            "thu":[["09:00","17:00"]], "fri":[["09:00","17:00"]]
        },
        "holidays":["2026-03-09"]
    })
}

fn ticket(config: Value) -> TypeSpec {
    TypeSpec::new("Ticket")
        .with(UseSpec::on_type(NAME, config))
        .with(UseSpec::on_field(
            "status",
            "Workflow",
            json!({
                "states":["open","waiting","resolved"],
                "transitions":[
                    {"from":"open","to":"waiting"}, {"from":"waiting","to":"open"},
                    {"from":"open","to":"resolved"}, {"from":"waiting","to":"resolved"},
                    {"from":"resolved","to":"open"}
                ]
            }),
        ))
}

fn reader() -> Caller {
    caller("operator", &["ticket.clock"])
}

fn create(config: Value, start: i64) -> Host {
    let mut host = Host::new(core(), ticket(config));
    changed(host.run(
        &reader(),
        start,
        Action::Create {
            id: Some("t".into()),
            own: Map::new(),
            params: Map::new(),
        },
    ));
    host
}

fn read(host: &mut Host, now: i64) -> Value {
    result(host.invoke_at(&reader(), now, "t", NAME, GET_SERVICE_CLOCK, json!({})))
}

fn transition(host: &mut Host, now: i64, to: &str) -> ChangeSet {
    changed(host.invoke_at(
        &caller("agent", &[]),
        now,
        "t",
        "status",
        "transition",
        json!({"to":to}),
    ))
}

fn deliver(host: &mut Host, now: i64, name: &str, due: i64) -> ChangeSet {
    changed(host.run(
        &caller("worker", &[]),
        now,
        Action::Deadline {
            key: "t".into(),
            use_id: NAME.into(),
            name: name.into(),
            at: due,
            payload: Value::Null,
        },
    ))
}

#[test]
fn friday_to_tuesday_and_a_pause_across_a_daylight_saving_weekend() {
    // 16:30 EST Friday. Monday is a holiday and Tuesday is on EDT.
    let start = at("2026-03-06T21:30:00Z");
    let tuesday = at("2026-03-10T13:00:00Z"); // 09:00 EDT
    let mut host = create(config(), start);
    let first = read(&mut host, tuesday);
    assert_eq!(
        first,
        json!({
            "cycle":1,"state":"active","calendarVersion":"east-1","targetMs":120*MIN,
            "elapsedMs":30*MIN,"activeSince":start,"warned":false,"breached":false,
            "warningAt":tuesday+30*MIN,"dueAt":tuesday+90*MIN
        })
    );
    transition(&mut host, tuesday, "waiting");
    assert!(host.memory.armed.is_empty());
    let paused = read(&mut host, tuesday + 30 * MIN);
    assert_eq!(paused["elapsedMs"], 30 * MIN);
    assert!(paused.get("dueAt").is_none());
    transition(&mut host, tuesday + 30 * MIN, "open");
    let resumed = read(&mut host, tuesday + 30 * MIN);
    assert_eq!(resumed["dueAt"], tuesday + 120 * MIN); // 11:00 EDT
    assert_eq!(resumed["warningAt"], tuesday + 60 * MIN);
    // A stale delivery must not remove the moved warning.
    assert!(
        deliver(&mut host, tuesday + 30 * MIN, WARNING, tuesday + 30 * MIN)
            .events
            .is_empty()
    );
    let events = host.fall_due(tuesday + 60 * MIN, &caller("worker", &[]));
    assert_eq!(events.len(), 1);
    let warning = changed(events.into_iter().next().unwrap().1);
    assert_eq!(warning.events.len(), 1);
    assert_eq!(warning.events[0].kind, WARNING);
    assert_eq!(
        warning.events[0].payload,
        json!({
            "cycle":1, "calendarVersion":"east-1", "thresholdMs":60*MIN,
            "dueAt":tuesday+60*MIN, "firedAt":tuesday+60*MIN
        })
    );
    assert!(
        deliver(&mut host, tuesday + 60 * MIN, WARNING, tuesday + 60 * MIN)
            .events
            .is_empty()
    );
    let breach = deliver(&mut host, tuesday + 130 * MIN, BREACH, tuesday + 120 * MIN);
    assert_eq!(breach.events.len(), 1);
    assert_eq!(breach.events[0].kind, BREACH);
    assert_eq!(
        breach.events[0].payload,
        json!({
            "cycle":1, "calendarVersion":"east-1", "thresholdMs":120*MIN,
            "dueAt":tuesday+120*MIN, "firedAt":tuesday+130*MIN
        })
    );
    assert!(host.memory.armed.is_empty());
    assert!(
        deliver(&mut host, tuesday + 140 * MIN, BREACH, tuesday + 120 * MIN)
            .events
            .is_empty()
    );
}

#[test]
fn a_ticket_can_start_stopped_and_change_active_states_without_resetting() {
    let start = at("2026-03-10T13:00:00Z");
    let mut policy = config();
    policy["stopped"] = json!(["open"]);
    policy["active"] = json!(["waiting", "resolved"]);
    policy.as_object_mut().unwrap().remove("paused");
    let mut host = create(policy, start);
    assert!(host.memory.armed.is_empty());
    assert_eq!(read(&mut host, start)["cycle"], 0);

    transition(&mut host, start + 15 * MIN, "waiting");
    transition(&mut host, start + 45 * MIN, "resolved");
    let active = read(&mut host, start + 45 * MIN);
    assert_eq!(active["cycle"], 1);
    assert_eq!(active["elapsedMs"], 30 * MIN);
    assert_eq!(active["dueAt"], start + 135 * MIN);
}

#[test]
fn a_stop_settles_overdue_events_and_reopening_uses_the_new_calendar() {
    let start = at("2026-03-10T13:00:00Z");
    let mut host = create(config(), start);
    let mut revised = config();
    revised["hours"]["tue"] = json!([["13:00", "17:00"]]);
    revised["calendarVersion"] = json!("east-2");
    revised["targetMs"] = json!(90 * MIN);
    host.spec = ticket(revised);
    transition(&mut host, start + 30 * MIN, "waiting");
    transition(&mut host, start + 60 * MIN, "open");
    let v1 = read(&mut host, start + 90 * MIN);
    assert_eq!(v1["calendarVersion"], "east-1");
    assert_eq!(v1["dueAt"], start + 150 * MIN);
    // Closing before a worker catches up must still emit both thresholds.
    let closed = transition(&mut host, start + 150 * MIN, "resolved");
    assert_eq!(
        closed
            .events
            .iter()
            .map(|event| event.kind.as_str())
            .collect::<Vec<_>>(),
        [WARNING, BREACH]
    );
    assert!(host.memory.armed.is_empty());
    let stopped = read(&mut host, start + 180 * MIN);
    assert_eq!(stopped["state"], "stopped");
    assert_eq!(stopped["elapsedMs"], 120 * MIN);
    assert_eq!(stopped["breached"], true);
    transition(&mut host, start + 180 * MIN, "open");
    let v2 = read(&mut host, start + 180 * MIN);
    assert_eq!(v2["cycle"], 2);
    assert_eq!(v2["elapsedMs"], 0);
    assert_eq!(v2["calendarVersion"], "east-2");
    assert_eq!(v2["warned"], false);
    assert_eq!(v2["breached"], false);
    assert_eq!(v2["dueAt"], start + 330 * MIN);
    let both = deliver(&mut host, start + 330 * MIN, BREACH, start + 330 * MIN);
    assert_eq!(both.events.len(), 2);
    for event in both.events {
        assert_eq!(event.payload["cycle"], 2);
    }
    assert!(
        deliver(&mut host, start + 331 * MIN, WARNING, start + 300 * MIN)
            .events
            .is_empty()
    );
}

#[test]
fn local_gaps_and_folds_count_real_staffed_minutes() {
    for (start, target, expected) in [
        // Spring skips 02:00..03:00, so the third hour falls next Sunday.
        ("2026-03-08T06:00:00Z", 180, "2026-03-15T06:00:00Z"),
        // Fall repeats 01:00..02:00, so four hours fit in one shift.
        ("2026-11-01T05:00:00Z", 240, "2026-11-01T09:00:00Z"),
    ] {
        let mut config = config();
        config["hours"] = json!({"sun":[["01:00","04:00"]]});
        config["targetMs"] = json!(target * MIN);
        config.as_object_mut().unwrap().remove("warningMs");
        let mut host = create(config, at(start));
        let clock = read(&mut host, at(expected));
        assert_eq!(clock["dueAt"], at(expected));
        assert_eq!(clock["elapsedMs"], target * MIN);
        assert_eq!(host.memory.armed.len(), 1);
    }
}

#[test]
fn a_heard_change_uses_the_write_time_and_reads_require_permission() {
    let start = at("2026-03-10T13:00:00Z");
    let mut host = create(config(), start);
    let guest = caller("guest", &[]);
    let denied = host.invoke_at(&guest, start, "t", NAME, GET_SERVICE_CLOCK, json!({}));
    assert_eq!(refused(denied)["code"], "forbidden");
    let invalid = host.invoke_at(
        &reader(),
        start,
        "t",
        NAME,
        GET_SERVICE_CLOCK,
        json!({"reset":true}),
    );
    assert_eq!(refused(invalid)["class"], "OperationParamsError");
    let mut image = RowImage {
        own: Map::new(),
        owned: host.row("t").owned.clone(),
    };
    let before = image.clone();
    image
        .owned
        .get_mut("status")
        .unwrap()
        .insert("status".into(), json!("waiting"));
    host.memory.rows.get_mut("t").unwrap().owned = image.owned.clone();
    let heard = Action::Change {
        key: "t".into(),
        change: RowChange {
            write: WriteKind::Update,
            at: start + 25 * MIN,
            before: Some(before),
            after: Some(image),
            resume: None,
        },
    };
    let change = changed(host.run(&guest, start + 90 * MIN, heard.clone()));
    assert!(change.events.is_empty());
    assert!(host.memory.armed.is_empty());
    assert_eq!(read(&mut host, start + 90 * MIN)["elapsedMs"], 25 * MIN);
    assert!(changed(host.run(&guest, start + 91 * MIN, heard))
        .sub_rows
        .is_empty());
}

#[test]
fn checks_workflow_partition_hours_holidays_and_thresholds() {
    assert!(define(&core(), &ticket(config())).is_ok());
    for (key, value) in [
        ("timeZone", json!("Invalid/Nowhere")),
        ("hours", json!({})),
        (
            "hours",
            json!({"mon":[["09:00","13:00"],["12:00","17:00"]]}),
        ),
        ("hours", json!({"mon":[["24:01","25:00"]]})),
        ("holidays", json!(["2026-02-29"])),
        ("paused", json!(["open"])),
        ("paused", json!(["absent"])),
        ("status", json!("other")),
        ("targetMs", json!(0)),
        ("warningMs", json!(120 * MIN)),
    ] {
        let mut bad = config();
        bad[key] = value;
        assert!(define(&core(), &ticket(bad.clone())).is_err(), "{bad}");
    }
    let mut missing = config();
    missing.as_object_mut().unwrap().remove("paused");
    assert!(define(&core(), &ticket(missing)).is_err());
}

/// The clock runs on while a row is deleted, and a restore arms its warning
/// and its breach again (#1360): each that passed is told once, at once, and
/// a stopped clock arms neither.
#[test]
fn a_restore_arms_the_warning_and_the_breach() {
    let start = at("2026-03-10T13:00:00Z");
    let who = reader();
    let mut host = Soft::new(core(), [ticket(config())]);
    host.create("Ticket", &who, start, "t", json!({})).unwrap();
    host.delete("Ticket", &who, start + MIN, "t").unwrap();
    assert!(host.armed("Ticket", "t").is_empty());
    host.restore("Ticket", &who, start + 30 * MIN, "t", json!({}))
        .unwrap();
    assert_eq!(
        host.armed_at("Ticket", "t", NAME, WARNING),
        Some(start + 60 * MIN)
    );
    assert_eq!(
        host.armed_at("Ticket", "t", NAME, BREACH),
        Some(start + 120 * MIN)
    );
    host.delete("Ticket", &who, start + 30 * MIN, "t").unwrap();
    host.restore("Ticket", &who, start + 90 * MIN, "t", json!({}))
        .unwrap();
    host.fall_due(start + 90 * MIN);
    let clock = host
        .call(
            "Ticket",
            &who,
            start + 90 * MIN,
            "t",
            "ServiceClock.getServiceClock",
            json!({}),
        )
        .unwrap();
    assert_eq!(
        (&clock["warned"], &clock["breached"]),
        (&json!(true), &json!(false))
    );
    assert_eq!(
        host.armed_at("Ticket", "t", NAME, BREACH),
        Some(start + 120 * MIN)
    );
    host.call(
        "Ticket",
        &who,
        start + 91 * MIN,
        "t",
        "status.transition",
        json!({"to": "resolved"}),
    )
    .unwrap();
    host.delete("Ticket", &who, start + 91 * MIN, "t").unwrap();
    host.restore("Ticket", &who, start + 200 * MIN, "t", json!({}))
        .unwrap();
    assert!(host.armed("Ticket", "t").is_empty());
}
