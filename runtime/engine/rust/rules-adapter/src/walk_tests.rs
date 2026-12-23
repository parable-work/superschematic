//! The check of a walk read under a lock (#1360), on SQLite in memory: it
//! holds while nothing the walk read moved, and no longer once a row it
//! reached is written, leaves, or is joined by another.

use rusqlite::Connection;
use superschematic_rules::{Core, Cursor, ReadRequest, TypeSpec, Walk};

use super::{read_walk, walk_fence, walk_of, Dialect, Store};
use crate::sqlite::{finish, SqliteStore};
use crate::{Column, Host, Layout, Live, Table};

fn layout() -> Layout {
    Layout::new([Table {
        type_name: "Page".into(),
        table: "page".into(),
        key: Column::new("id", "id", "string"),
        version: "_version".into(),
        live: Some(Live {
            column: "deleted_at".into(),
        }),
        own: vec![Column::new("parentId", "parent_id", "string")],
        audit: Vec::new(),
        updated_at: None,
        uses: Vec::new(),
        deadlines: None,
        changes: None,
        events: None,
        search_queue: None,
        fences: Vec::new(),
        spec: TypeSpec::new("Page"),
    }])
}

// a > b > d > e, a > c, and z beside them.
fn pages() -> Connection {
    let conn = Connection::open_in_memory().expect("SQLite opens");
    conn.execute_batch(
        "CREATE TABLE page (id TEXT PRIMARY KEY, parent_id TEXT, deleted_at TEXT, _version INTEGER NOT NULL DEFAULT 1);
         INSERT INTO page (id, parent_id) VALUES ('a', NULL), ('b', 'a'), ('c', 'a'), ('d', 'b'), ('e', 'd'), ('z', NULL);",
    )
    .expect("the rows");
    conn
}

/// Whether the check of a walk still holds after a write.
fn holds(request: &ReadRequest, write: &str) -> bool {
    let (core, layout, conn) = (Core::new(), layout(), pages());
    let host = Host::new(&core, &layout);
    let store = SqliteStore { conn: &conn };
    let walk = || {
        walk_of(&host, Dialect::Sqlite, request)
            .expect("a walk")
            .expect("a table")
    };
    let page = finish(read_walk(&store, walk())).expect("the walk reads");
    conn.execute_batch(write).expect("the write");
    let fence = walk_fence(walk(), &page).expect("a check");
    finish(store.apply(&[fence])).expect("the check runs")
}

const BESIDE: &str = "UPDATE page SET _version = 2 WHERE id = 'z'";

#[test]
fn a_walk_below_is_held_to_its_rows_their_versions_and_no_others() {
    let below = ReadRequest::below("Page", "parentId", "a", 8, 100, None, Walk::default());
    assert!(holds(&below, ""));
    assert!(holds(&below, BESIDE));
    // The row the walk starts from is no part of it.
    assert!(holds(&below, "UPDATE page SET _version = 2 WHERE id = 'a'"));
    for write in [
        "UPDATE page SET _version = 2 WHERE id = 'e'",
        "UPDATE page SET deleted_at = 'now' WHERE id = 'b'",
        "UPDATE page SET parent_id = 'c' WHERE id = 'd'; UPDATE page SET parent_id = 'b' WHERE id = 'c'",
        "INSERT INTO page (id, parent_id) VALUES ('f', 'e')",
        "UPDATE page SET parent_id = 'c' WHERE id = 'z'",
    ] {
        assert!(!holds(&below, write), "{write}");
    }
    // A page is held as far as it read, and to there being more.
    let first = ReadRequest::below("Page", "parentId", "a", 8, 2, None, Walk::default());
    assert!(holds(&first, "UPDATE page SET _version = 2 WHERE id = 'e'"));
    for write in [
        "INSERT INTO page (id, parent_id) VALUES ('bb', 'a')",
        "UPDATE page SET _version = 2 WHERE id = 'c'",
        "DELETE FROM page WHERE id IN ('d', 'e')",
    ] {
        assert!(!holds(&first, write), "{write}");
    }
    let last = ReadRequest::below(
        "Page",
        "parentId",
        "a",
        8,
        2,
        Some(Cursor::new(1, "c")),
        Walk::default(),
    );
    assert!(holds(&last, "UPDATE page SET _version = 2 WHERE id = 'c'"));
    assert!(!holds(&last, "UPDATE page SET _version = 2 WHERE id = 'd'"));
}

#[test]
fn an_empty_walk_is_held_to_its_being_empty() {
    let deleted = ReadRequest::below("Page", "parentId", "a", 8, 100, None, Walk::deleted());
    assert!(holds(&deleted, BESIDE));
    assert!(!holds(
        &deleted,
        "UPDATE page SET deleted_at = 'now' WHERE id = 'c'"
    ));
    let top = ReadRequest::above("Page", "parentId", "a", 8, false);
    assert!(holds(&top, BESIDE));
    assert!(!holds(
        &top,
        "UPDATE page SET parent_id = 'z' WHERE id = 'a'"
    ));
}

#[test]
fn a_walk_above_is_held_to_its_rows_in_their_places() {
    let above = ReadRequest::above("Page", "parentId", "e", 8, false);
    assert!(holds(&above, "UPDATE page SET _version = 2 WHERE id = 'c'"));
    for write in [
        "UPDATE page SET _version = 2 WHERE id = 'a'",
        "UPDATE page SET parent_id = 'z' WHERE id = 'a'",
        "UPDATE page SET deleted_at = 'now' WHERE id = 'b'",
    ] {
        assert!(!holds(&above, write), "{write}");
    }
}
