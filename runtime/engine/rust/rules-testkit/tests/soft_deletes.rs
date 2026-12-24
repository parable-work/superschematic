//! The reference host over a type with soft delete (#1360), with a toy
//! behavior that keeps the type's rows in a tree by their `parentId`: a
//! delete, a restore and a purge that take the rows below along, applied all
//! or nothing; the walks, live and deleted, past a cycle; a deleted row out
//! of every other read; the deadline that purges, kept through the queued
//! change of its row's delete; and the read and write filters.

use serde_json::{json, Map, Value};

use superschematic_rules::{
    Action, Along, AlongOf, AlongRow, Answer, Behavior, Caller, Change, Code, Command, ConfigError,
    ConfigTarget, Core, Cursor, Cx, Declaration, Hook, KeyedRow, ReadRequest, TypeSpec, UseSpec,
    Walk, WriteKind,
};
use superschematic_rules_testkit::{ApplyError, DeadlineKey, MemoryHost};

const NOW: i64 = 1_000_000;
const DAY: i64 = 86_400_000;

// Nest: a delete marks every row it takes along with the key of the row the
// caller deleted, writes a note of the row and arms what purges it; a restore
// brings back the rows so marked; a purge takes what is below, `atOnce` rows
// at most, the farthest first.
struct Nest;

fn below(cx: &Cx<'_, Value>, walk: Walk) -> Hook<Vec<KeyedRow>> {
    let key = cx.key().unwrap_or_default();
    let mut rows: Vec<KeyedRow> = Vec::new();
    loop {
        let after = rows
            .last()
            .map(|row| Cursor::new(row.depth.unwrap_or_default(), &row.key));
        // A page of two, so every tree here takes more than one.
        let read = cx.read_below("Page", "parentId", key, 64, 2, after, walk)?;
        rows.extend(read.rows.iter().cloned());
        if !read.more {
            return Ok(rows);
        }
    }
}

impl Behavior for Nest {
    type Config = Value;

    fn declaration(&self) -> Declaration {
        Declaration::new("Nest")
            .field("takenWith")
            .table("notes")
            .arms_deadlines()
            .hears_changes()
            .purges("purge")
            .operation("note", true)
            .operation("see", false)
    }

    fn parse_config(&self, raw: &Value, _: &ConfigTarget<'_>) -> Result<Value, ConfigError> {
        Ok(raw.clone())
    }

    fn along(&self, cx: &Cx<'_, Value>, what: AlongOf) -> Hook<Along> {
        let key = cx.key().unwrap_or_default();
        let mut along = Along::default();
        match what {
            AlongOf::Delete => {
                along.rows = below(cx, Walk::default())?
                    .into_iter()
                    .map(|row| AlongRow::new(row.key, row.row).with("takenWith", key))
                    .collect();
            }
            AlongOf::Restore => {
                along.rows = below(cx, Walk::deleted())?
                    .into_iter()
                    .filter(|row| row.row.owned("Nest", "takenWith") == Some(&json!(key)))
                    .map(|row| AlongRow::new(row.key, row.row).with("takenWith", Value::Null))
                    .collect();
            }
            AlongOf::Purge => {
                let mut rows = below(cx, Walk::deleted())?;
                let most = cx.config().get("atOnce").and_then(Value::as_u64);
                if let Some(most) = most.map(|most| most as usize) {
                    if rows.len() > most {
                        rows = rows.split_off(rows.len() - most);
                        along.stays = true;
                        cx.arm("purge", cx.now(), Value::Null)?;
                    }
                }
                along.rows = rows
                    .into_iter()
                    .map(|row| AlongRow::new(row.key, row.row))
                    .collect();
            }
            _ => {}
        }
        Ok(along)
    }

    fn operation(&self, cx: &Cx<'_, Value>, name: &str, _: &Value) -> Hook<Value> {
        let key = cx.key().unwrap_or_default();
        if name == "note" {
            cx.insert_row("notes", "n1", Map::new())?;
            cx.arm("nag", cx.now() + 1, Value::Null)?;
            return Ok(Value::Null);
        }
        let keys = |rows: &[KeyedRow]| {
            rows.iter()
                .map(|row| json!([row.key, row.depth]))
                .collect::<Vec<_>>()
        };
        let walk = |walk| cx.read_below("Page", "parentId", key, 64, 100, None, walk);
        Ok(json!({
            "above": keys(&cx.read_above("Page", "parentId", key, 64, false)?.rows),
            "readableAbove": keys(&cx.read_above("Page", "parentId", key, 64, true)?.rows),
            "below": keys(&walk(Walk::default())?.rows),
            "readable": keys(&walk(Walk::readable())?.rows),
            "writable": keys(&walk(Walk::writable())?.rows),
            "deleted": keys(&walk(Walk::deleted())?.rows),
            "mine": cx.row_of_to_write("Page", key)?.is_some(),
            "read": cx.row_of_as_caller("Page", key)?.is_some(),
        }))
    }

    fn deadline(&self, _: &Cx<'_, Value>, _: &str, _: &Value) -> Hook<()> {
        Ok(())
    }

    fn after_change(&self, cx: &Cx<'_, Value>, change: &Change<'_>) -> Hook<()> {
        if *change == Change::Delete && cx.get("takenWith").is_none() {
            cx.arm("purge", cx.now() + DAY, Value::Null)?;
        }
        Ok(())
    }
}

fn alice() -> Caller {
    Caller::new("alice", Vec::<String>::new())
}

fn at(now: i64, action: Action) -> Command {
    Command::new(alice(), now, action)
}

fn delete(key: &str) -> Command {
    at(NOW, Action::Delete { key: key.into() })
}

fn restore(key: &str, patch: Value) -> Command {
    at(
        NOW + 1,
        Action::Restore {
            key: key.into(),
            patch: patch.as_object().cloned().unwrap_or_default(),
        },
    )
}

fn operation(key: &str, name: &str) -> Command {
    at(
        NOW,
        Action::Operation {
            key: key.into(),
            use_id: "Nest".into(),
            operation: name.into(),
            params: json!({}),
        },
    )
}

fn deadline(key: &str, name: &str) -> DeadlineKey {
    DeadlineKey {
        type_name: "Page".into(),
        key: key.into(),
        use_id: "Nest".into(),
        name: name.into(),
    }
}

// p1 > p2 > p4, p1 > p3, and p9 beside them, p2 with a note and a deadline
// that purges nothing.
fn host_of(config: Value, soft: bool) -> MemoryHost {
    let mut host = MemoryHost::new(Core::new().with(Nest));
    host.define(
        TypeSpec::new("Page").with(UseSpec::on_type("Nest", config)),
        &alice(),
        NOW,
    )
    .unwrap();
    host.publish("Page", &alice(), NOW).unwrap();
    if soft {
        host.store_mut().set_soft_deletes(["Page"]);
    }
    for (key, parent) in [
        ("p1", None),
        ("p2", Some("p1")),
        ("p3", Some("p1")),
        ("p4", Some("p2")),
        ("p9", None),
    ] {
        let own = json!({"title": key, "parentId": parent});
        let create = Action::Create {
            id: Some(key.into()),
            own: own.as_object().cloned().unwrap_or_default(),
            params: Map::new(),
        };
        host.execute("Page", at(NOW, create)).unwrap();
    }
    host.execute("Page", operation("p2", "note")).unwrap();
    host.run_changes(&alice(), NOW);
    host
}

fn host() -> MemoryHost {
    host_of(json!({}), true)
}

fn live(host: &MemoryHost) -> Vec<&str> {
    host.store()
        .rows("Page")
        .into_iter()
        .map(|(key, _)| key)
        .collect()
}

#[test]
fn a_soft_delete_keeps_the_rows_and_their_sub_rows_and_the_deadline_that_purges() {
    let mut host = host();
    let applied = host.execute("Page", delete("p1")).unwrap();
    assert_eq!(applied.version, None);
    assert_eq!(live(&host), ["p9"]);
    assert_eq!(host.store().trash("Page"), ["p1", "p2", "p3", "p4"]);
    // One time and one caller for every row, and the mark the write carried.
    for (key, mark) in [("p1", None), ("p2", Some("p1")), ("p4", Some("p1"))] {
        let trashed = host.store().trashed("Page", key).unwrap();
        assert_eq!((trashed.at, trashed.by.as_str()), (NOW, "alice"), "{key}");
        assert_eq!(
            trashed.row.as_row().owned("Nest", "takenWith"),
            mark.map(|mark| json!(mark)).as_ref(),
            "{key}"
        );
    }
    assert_eq!(host.store().trashed("Page", "p1").unwrap().row.version, 2);
    // Its sub-table rows stay for a restore, and its own deadlines go.
    assert_eq!(host.store().sub_rows("Page", "p2").len(), 1);
    assert_eq!(host.store().armed_at(&deadline("p2", "nag")), None);
    let purge = deadline("p1", "purge");
    assert_eq!(host.store().armed_at(&purge), Some(NOW + DAY));

    // The deletes are heard, as updates of the rows they keep, and the
    // command that finds each row gone keeps the deadline that purges it.
    let queued: Vec<(String, WriteKind)> = host
        .store()
        .changes()
        .iter()
        .map(|queued| (queued.key.clone(), queued.change.write))
        .collect();
    assert_eq!(
        queued,
        ["p4", "p3", "p2", "p1"].map(|key| (key.to_owned(), WriteKind::Update))
    );
    for (queued, outcome) in host.run_changes(&alice(), NOW) {
        outcome.unwrap_or_else(|refusal| panic!("{}: {refusal:?}", queued.key));
    }
    assert_eq!(host.store().armed_at(&purge), Some(NOW + DAY));
    assert_eq!(host.store().sub_rows("Page", "p2").len(), 1);
}

#[test]
fn no_other_read_finds_a_deleted_row_and_no_write_reaches_it() {
    let mut host = host();
    host.execute("Page", delete("p2")).unwrap();
    let store = host.store();
    assert!(store.row("Page", "p2").is_none());
    assert!(store
        .linked("Page", "parentId", "p2", None, 10)
        .rows
        .is_empty());
    let row = |key: &str, deleted| {
        store.answer(&ReadRequest::Row {
            type_name: "Page".into(),
            key: key.into(),
            as_caller: false,
            write: false,
            deleted,
        })
    };
    assert_eq!(row("p2", false), Some(Answer::Row(None)));
    assert!(matches!(row("p2", true), Some(Answer::Row(Some(_)))));
    // A read of the deleted rows finds no live one.
    assert_eq!(row("p1", true), Some(Answer::Row(None)));

    let refusal = host.execute("Page", operation("p2", "note")).unwrap_err();
    assert_eq!(refusal.code, Code::NotFound);
    let refusal = host.execute("Page", delete("p2")).unwrap_err();
    assert_eq!(refusal.code, Code::NotFound);
    // Its key is still taken.
    let again = Action::Create {
        id: Some("p2".into()),
        own: Map::new(),
        params: Map::new(),
    };
    let refusal = host.execute("Page", at(NOW, again)).unwrap_err();
    assert_eq!(refusal.code, Code::Conflict);
}

#[test]
fn a_restore_brings_back_what_its_delete_took_and_clears_the_purge() {
    let mut host = host();
    // p4 went by itself first, so p1's restore leaves it.
    host.execute("Page", delete("p4")).unwrap();
    host.execute("Page", delete("p1")).unwrap();
    host.run_changes(&alice(), NOW);
    let applied = host
        .execute("Page", restore("p1", json!({"title": "Again"})))
        .unwrap();
    assert_eq!(applied.version, Some(3));
    let mut rows = live(&host);
    rows.sort_unstable();
    assert_eq!(rows, ["p1", "p2", "p3", "p9"]);
    assert_eq!(host.store().trash("Page"), ["p4"]);
    let row = host.store().row("Page", "p1").unwrap();
    assert_eq!(row.own.get("title"), Some(&json!("Again")));
    let taken = host.store().row("Page", "p2").unwrap().as_row();
    assert_eq!(taken.owned("Nest", "takenWith"), None);
    assert_eq!(host.store().armed_at(&deadline("p1", "purge")), None);
    assert!(host.store().armed_at(&deadline("p4", "purge")).is_some());
    // A restore is heard as an update and logged as a restore.
    assert!(host
        .store()
        .changes()
        .iter()
        .all(|queued| queued.change.write == WriteKind::Update));
    assert_eq!(
        host.store()
            .log_of("Page", "p2")
            .last()
            .map(|entry| entry.kind()),
        Some("restore")
    );
    // A live row is no deleted one.
    let refusal = host.execute("Page", restore("p1", json!({}))).unwrap_err();
    assert_eq!(refusal.code, Code::NotFound);
}

#[test]
fn the_deadline_purges_the_row_and_what_is_below_for_good() {
    let mut host = host();
    host.execute("Page", delete("p1")).unwrap();
    host.run_changes(&alice(), NOW);
    let ran = host.run_due(NOW + DAY, &alice());
    assert_eq!(ran.len(), 1);
    ran[0].1.as_ref().expect("the purge ran");
    assert!(host.store().trash("Page").is_empty());
    assert_eq!(live(&host), ["p9"]);
    assert!(host.store().sub_rows("Page", "p2").is_empty());
    assert!(host.store().deadlines().is_empty());
    // Nobody hears a purge: its rows were gone to every reader.
    assert!(host.store().changes().is_empty());
}

#[test]
fn a_purge_past_its_bound_leaves_the_row_and_its_deadline_for_the_next() {
    let mut host = host_of(json!({"atOnce": 1}), true);
    host.execute("Page", delete("p1")).unwrap();
    for left in [vec!["p1", "p2", "p3"], vec!["p1", "p2"], vec![]] {
        let ran = host.run_due(NOW + DAY, &alice());
        assert_eq!(ran.len(), 1);
        ran[0].1.as_ref().expect("the purge ran");
        assert_eq!(host.store().trash("Page"), left);
    }
    assert!(host.store().deadlines().is_empty());
}

#[test]
fn a_purge_of_a_row_that_is_no_deleted_one_writes_nothing_and_is_spent() {
    // Of a type with no soft delete the delete is for good, and takes the
    // deadline it armed with it.
    let mut hard = host_of(json!({}), false);
    hard.execute("Page", delete("p1")).unwrap();
    assert_eq!(live(&hard), ["p9"]);
    assert!(hard.store().trash("Page").is_empty());
    assert!(hard.store().deadlines().is_empty());

    // A live row whose purge was not cleared keeps its row and loses the
    // deadline.
    let mut host = host();
    host.execute("Page", delete("p9")).unwrap();
    let purge = Action::Deadline {
        key: "p9".into(),
        use_id: "Nest".into(),
        name: "purge".into(),
        at: NOW + DAY,
        payload: Value::Null,
    };
    let (changes, before) = {
        let mut other = host.store().clone();
        other
            .apply(
                "Page",
                &restore("p9", json!({})),
                &superschematic_rules::ChangeSet {
                    rows: vec![superschematic_rules::RowWrite::Restore {
                        whole: Vec::new(),
                        type_name: "Page".into(),
                        key: "p9".into(),
                        expected_version: 2,
                        own: Map::new(),
                        owned: Default::default(),
                    }],
                    ..Default::default()
                },
            )
            .unwrap();
        let mut live = MemoryHost::with_store(Core::new().with(Nest), other);
        let applied = live.execute("Page", at(NOW + DAY, purge)).unwrap();
        assert!(live.store().row("Page", "p9").is_some());
        assert_eq!(live.store().armed_at(&deadline("p9", "purge")), None);
        (applied.changes, live.store().log().len())
    };
    assert!(changes.rows.is_empty());
    assert_eq!(before, host.store().log().len() + 1);
}

#[test]
fn a_change_set_whose_deleted_row_moved_applies_nothing() {
    let mut host = host();
    host.execute("Page", delete("p1")).unwrap();
    let held = host.store().clone();
    let stale = |key: &str| superschematic_rules::RowWrite::Purge {
        type_name: "Page".into(),
        key: key.into(),
        expected_version: 1,
    };
    let current = superschematic_rules::RowWrite::Purge {
        type_name: "Page".into(),
        key: "p4".into(),
        expected_version: 2,
    };
    let changes = superschematic_rules::ChangeSet {
        rows: vec![current, stale("p2")],
        ..Default::default()
    };
    assert_eq!(
        host.store_mut().apply("Page", &delete("p1"), &changes),
        Err(ApplyError::Moved)
    );
    assert_eq!(*host.store(), held);
}

#[test]
fn the_walks_keep_the_rows_the_caller_may_read_and_may_write() {
    // p2 is hidden from the caller, who may write p3 and p4.
    let filtered = |host: MemoryHost| {
        host.with_read_filter(|caller, name, key, _| {
            caller.subject == "alice" && name == "Page" && key != "p2"
        })
        .with_write_filter(|_, _, key, _| matches!(key, "p3" | "p4"))
    };
    let mut host = filtered(host());
    let seen = |host: &mut MemoryHost, key: &str| {
        host.execute("Page", operation(key, "see"))
            .unwrap()
            .result()
            .clone()
    };
    assert_eq!(
        seen(&mut host, "p1"),
        json!({
            "above": [],
            "readableAbove": [],
            "below": [["p2", 1], ["p3", 1], ["p4", 2]],
            // A walk goes on through a row the caller does not see.
            "readable": [["p3", 1], ["p4", 2]],
            "writable": [["p3", 1], ["p4", 2]],
            "deleted": [],
            "mine": false,
            "read": true,
        })
    );
    let of = seen(&mut host, "p4");
    assert_eq!(of["above"], json!([["p2", 1], ["p1", 2]]));
    assert_eq!(of["readableAbove"], json!([["p1", 2]]));
    assert_eq!(of["mine"], json!(true));

    host.execute("Page", delete("p2")).unwrap();
    let of = seen(&mut host, "p1");
    assert_eq!(of["below"], json!([["p3", 1]]));
    assert_eq!(of["deleted"], json!([["p2", 1], ["p4", 2]]));
}

#[test]
fn a_cycle_a_raw_write_left_ends_both_walks() {
    let mut host = host();
    let own = json!({"title": "p1", "parentId": "p4"});
    host.store_mut().write_row(
        "Page",
        "p1",
        own.as_object().cloned().unwrap_or_default(),
        NOW,
    );
    let walk = |request| match host.store().answer(&request) {
        Some(Answer::Linked(rows)) => rows
            .rows
            .iter()
            .map(|row| (row.depth.unwrap_or_default(), row.key.clone()))
            .collect::<Vec<_>>(),
        other => panic!("{other:?}"),
    };
    let below = walk(ReadRequest::Below {
        type_name: "Page".into(),
        field: "parentId".into(),
        key: "p1".into(),
        depth: 64,
        after: None,
        limit: 100,
        as_caller: false,
        write: false,
        deleted: false,
    });
    assert_eq!(
        below,
        [(1, "p2".into()), (1, "p3".into()), (2, "p4".into())]
    );
    let above = walk(ReadRequest::Above {
        type_name: "Page".into(),
        field: "parentId".into(),
        key: "p1".into(),
        depth: 5,
        as_caller: false,
    });
    assert_eq!(above.len(), 5);
    assert_eq!(above[2], (3, "p1".to_owned()));
}
