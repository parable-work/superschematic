//! Runtime mode on a SQLite file (D117): each scenario of `common` on a
//! file of its own, a publish's plan applied by the Rust runner in this
//! process; the tables a publish wrote are the ones a compiled build's plan
//! writes; a behavior table's columns, sub-table and queues hold what the
//! core wrote; and a plan in progress serves no request.

mod common;

use std::collections::BTreeMap;
use std::path::PathBuf;

use rusqlite::Connection;
use serde_json::json;
use superschematic_rules::Code;
use superschematic_rules_runtime::{Publish, Runtime};

use common::{binaries, skipped};

fn file(name: &str) -> PathBuf {
    let dir = std::path::Path::new(env!("CARGO_TARGET_TMPDIR")).join("rules-runtime");
    std::fs::create_dir_all(&dir).expect("the test's directory");
    let path = dir.join(format!("{name}-{}.db", std::process::id()));
    let _ = std::fs::remove_file(&path);
    path
}

fn opener(path: PathBuf) -> impl Fn() -> Runtime {
    move || Runtime::open(&path).expect("the file opens")
}

#[test]
fn a_schema_published_to_an_empty_file_is_extended_and_served() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::publish_and_extend(&opener(file("extend")), &binaries);
}

#[test]
fn a_rename_keeps_its_values() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::rename(&opener(file("rename")), &binaries);
}

#[test]
fn a_drop_is_refused_unless_allowed() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::drop_refused_unless_allowed(&opener(file("drop")), &binaries);
}

#[test]
fn a_plan_is_answered_without_being_applied() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::plan_without_applying(&opener(file("plan")), &binaries);
}

#[test]
fn a_publish_of_config_alone_migrates_nothing() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::config_only_publish(&opener(file("config")), &binaries);
}

#[test]
fn a_publish_asks_each_behaviors_config_change_rule() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::config_change_rules(&opener(file("config-rules")), &binaries);
}

#[test]
fn a_renamed_type_is_asked_as_its_recorded_type() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::renamed_type_rules(&opener(file("renamed-type")), &binaries);
}

#[test]
fn an_audience_answers_as_a_compiled_server_does() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::audience::answers_as_a_compiled_server(&opener(file("audience-parity")), &binaries);
}

#[test]
fn an_audience_holds_every_read_of_a_row() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::audience::reads_hold_every_row(&opener(file("audience-reads")), &binaries);
}

#[test]
fn an_audience_holds_every_read_through_a_row() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::audience::reads_through_a_row_hold_every_row(
        &opener(file("audience-through")),
        &binaries,
    );
}

#[test]
fn an_audience_holds_every_write_of_a_row() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::audience::writes_hold_every_row(&opener(file("audience-writes")), &binaries);
}

#[test]
fn an_audience_holds_table_operations_and_not_the_background() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::audience::table_operations_and_the_background(
        &opener(file("audience-table")),
        &binaries,
    );
}

#[test]
fn event_cursors_survive_clock_skew_and_pruning() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::events::cursors(&opener(file("event-cursors")), &binaries);
}

#[test]
fn an_audience_holds_events_signals_and_tools() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::audience::events_signals_and_tools_hold_every_row(
        &opener(file("audience-events")),
        &binaries,
    );
}

#[test]
fn a_publish_resolves_the_audience_of_every_row() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::audience::publishes_resolve_every_row(&opener(file("audience-publish")), &binaries);
}

#[test]
fn guests_and_links_read_what_is_theirs() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::share::guests_and_links_read_what_is_theirs(&opener(file("share-reads")), &binaries);
}

#[test]
fn guests_and_links_write_what_is_theirs() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::share::guests_and_links_write_what_is_theirs(&opener(file("share-writes")), &binaries);
}

#[test]
fn an_audience_a_queue_passes_down_is_resolved_in_the_background() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::audience::a_queue_passes_an_audience_down(&opener(file("audience-queue")), &binaries);
}

#[test]
fn a_search_answers_as_a_compiled_server_does() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::search::answers_as_a_compiled_server(&opener(file("search-parity")), &binaries);
}

#[test]
fn a_search_holds_every_row() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::search::a_search_holds_every_row(&opener(file("search-access")), &binaries);
}

#[test]
fn a_search_follows_the_row_and_not_the_index() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::search::a_search_follows_the_row_and_not_the_index(
        &opener(file("search-follows")),
        &binaries,
    );
}

#[test]
fn a_publish_indexes_the_rows_there_are() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::search::a_publish_indexes_the_rows_there_are(
        &opener(file("search-publish")),
        &binaries,
    );
}

#[test]
fn references_and_files_answer_as_a_compiled_server_does() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::rowfeatures::answers_as_a_compiled_server(
        &opener(file("rowfeatures-parity")),
        &binaries,
    );
}

#[test]
fn references_hold_both_rows() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::rowfeatures::references_hold_both_rows(&opener(file("references-rows")), &binaries);
}

#[test]
fn references_over_http_and_tools() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::rowfeatures::references_over_http_and_tools(
        &opener(file("references-paths")),
        &binaries,
    );
}

#[test]
fn a_policy_answers_for_both_rows_types() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::rowfeatures::a_policy_answers_for_both_rows_types(
        &opener(file("references-policy")),
        &binaries,
    );
}

#[test]
fn a_marked_row_is_not_there() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::rowfeatures::a_marked_row_is_not_there(&opener(file("rowfeatures-marked")), &binaries);
}

#[test]
fn a_conversations_ref_blocks_are_backlinks() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::rowfeatures::a_conversations_ref_blocks_are_backlinks(
        &opener(file("references-blocks")),
        &binaries,
    );
}

#[test]
fn a_delete_clears_references() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::rowfeatures::a_delete_clears_references(&opener(file("references-cleared")), &binaries);
}

#[test]
fn a_publish_adds_and_drops_references() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::rowfeatures::a_publish_adds_and_drops_references(
        &opener(file("references-publish")),
        &binaries,
    );
}

#[test]
fn files_hold_their_row() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::attachments::files_hold_their_row(&opener(file("files-rows")), &binaries);
}

#[test]
fn files_over_http_and_tools() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::attachments::files_over_http_and_tools(&opener(file("files-paths")), &binaries);
}

#[test]
fn a_policy_answers_for_a_files_types() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::attachments::a_policy_answers_for_a_files_types(
        &opener(file("files-policy")),
        &binaries,
    );
}

#[test]
fn an_upload_is_held_to_what_the_bucket_holds() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::attachments::an_upload_is_held_to_what_the_bucket_holds(
        &opener(file("files-uploads")),
        &binaries,
    );
}

#[test]
fn an_object_goes_with_its_last_file() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::attachments::an_object_goes_with_its_last_file(
        &opener(file("files-released")),
        &binaries,
    );
}

#[test]
fn a_publish_adds_and_drops_files() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::attachments::a_publish_adds_and_drops_files(&opener(file("files-publish")), &binaries);
}

/// An upload never completed goes once its URL has expired, its row's file
/// and the bytes the bucket was given, and an object whose delete failed is
/// deleted once its message is due again.
#[test]
fn an_upload_never_completed_is_released() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let path = file("files-expired");
    common::attachments::an_upload_never_completed_is_released(
        &opener(path.clone()),
        &binaries,
        &mut |statements| {
            Connection::open(&path)
                .expect("the file")
                .execute_batch(statements)
                .expect("the statements");
        },
    );
}

/// A message whose work fails is tried again as a build's worker tries it:
/// it waits the queue's backoff with its cause recorded, the request that
/// ran it is answered, and it runs once it is due.
#[test]
fn a_message_that_fails_is_tried_again() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let path = file("audience-queue-fails");
    let types = json!({
        "Passing": {"name": "Passing", "role": "EmbeddedStruct", "queue": {}, "fields": []},
        "Shelf": {"name": "Shelf", "role": "DBTable", "audience": {"owner": "owner"}, "fields": [
            {"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true},
            {"name": "owner", "typeRef": {"name": "Identity.UUID"}, "required": true}]},
        "Book": {"name": "Book", "role": "DBTable",
            "audience": {"owner": "owner", "inheritFrom": "shelf", "queue": "Passing"}, "fields": [
            {"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true},
            {"name": "owner", "typeRef": {"name": "Identity.UUID"}, "required": true},
            {"name": "shelf", "typeRef": {"name": "Shelf"}, "relation": {"type": "Shelf"}}]}
    });
    let mut runtime = Runtime::open(&path)
        .expect("the file opens")
        .with_binaries(binaries);
    runtime
        .publish(&Publish::of(vec![common::document(types)]))
        .expect("a publish");
    let owner = "11111111-1111-4111-8111-111111111111";
    let me = superschematic_rules::Caller::new(owner, Vec::<String>::new());
    let other = superschematic_rules::Caller::new("someone", Vec::<String>::new());
    let mut does = |by: &superschematic_rules::Caller, request: serde_json::Value| {
        runtime.answer(by, &request)
    };
    for (type_name, data) in [
        (
            "Shelf",
            json!({"id": "s", "owner": owner, "audience": "private"}),
        ),
        ("Book", json!({"id": "b", "owner": owner, "shelfId": "s"})),
    ] {
        does(
            &me,
            json!({"kind": "create", "type": type_name, "data": data}),
        )
        .expect("a row");
    }
    let conn = Connection::open(&path).expect("the file");
    conn.execute_batch(
        "DELETE FROM passing_queue; CREATE TRIGGER held BEFORE UPDATE ON book BEGIN SELECT RAISE(ABORT, 'held for the test'); END",
    )
    .expect("a trigger that fails the work");
    let share =
        json!({"kind": "update", "type": "Shelf", "id": "s", "patch": {"audience": "everyone"}});
    does(&me, share).expect("the write is answered");
    let message = || {
        conn.query_row(
            "SELECT state, attempts, last_error LIKE '%held for the test%', due_at > strftime('%Y-%m-%dT%H:%M:%fZ', 'now') FROM passing_queue",
            [],
            |row| Ok((row.get::<_, String>(0)?, row.get::<_, i64>(1)?, row.get::<_, Option<bool>>(2)?, row.get::<_, bool>(3)?)),
        )
        .expect("the message")
    };
    assert_eq!(message(), ("ready".to_owned(), 1, Some(true), true));
    let book = json!({"kind": "get", "type": "Book", "id": "b"});
    assert_eq!(does(&other, book.clone()).expect_err("not yet").status, 404);
    conn.execute_batch(
        "DROP TRIGGER held; UPDATE passing_queue SET due_at = '2020-01-01T00:00:00.000Z'",
    )
    .expect("the message due");
    does(&me, book.clone()).expect("a request, whose background runs it");
    does(&other, book).expect("the book");
    assert_eq!(message().0, "done");
}

#[test]
fn a_list_answers_in_sql_as_development_mode_does_from_every_row() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::parity::lists_answer_as_development_mode(&opener(file("parity")), &binaries);
}

/// A soft-deletable table serves its live rows alone, and its table keeps
/// the deleted row, stamped, with its version moved on and its sub-table
/// rows.
#[test]
fn a_soft_delete_stamps_the_row_and_serves_the_live_rows_alone() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let path = file("soft");
    let (shelf, book) = common::parity::soft_deletes(&opener(path.clone()), &binaries);
    let conn = Connection::open(&path).expect("the file");
    let deleted_at: Option<String> = conn
        .query_row(
            "SELECT deleted_at FROM shelf WHERE id = ?1",
            [uuid_text(&shelf)],
            |row| row.get(0),
        )
        .expect("the shelf's row stays");
    assert!(
        deleted_at.as_deref().is_some_and(|at| at.ends_with('Z')),
        "{deleted_at:?}"
    );
    let (book_deleted, status, version): (Option<String>, String, i64) = conn
        .query_row(
            "SELECT deleted_at, status, _version FROM book WHERE id = ?1",
            [uuid_text(&book)],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
        )
        .expect("the book's row stays");
    assert!(book_deleted.is_some());
    assert_eq!(status, "out", "its behavior's columns stay");
    assert_eq!(
        version, 5,
        "the create, the transition, the delete, the restore and the delete"
    );
}

/// What a file holds of a schema, by table: each column's type,
/// nullability, default and key, each index's columns and uniqueness, each
/// foreign key, and each trigger, the runner's and runtime mode's own
/// tables left out. Columns compare by name, since a column a plan adds
/// sits at the table's end.
fn catalog(conn: &Connection) -> BTreeMap<String, serde_json::Value> {
    let mut out = BTreeMap::new();
    let mut tables = conn
        .prepare("SELECT name, type FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' AND name NOT LIKE 'superschematic_%' ORDER BY name")
        .expect("the catalog");
    let names: Vec<(String, String)> = tables
        .query_map([], |row| Ok((row.get(0)?, row.get(1)?)))
        .expect("the catalog's rows")
        .map(|row| row.expect("a row"))
        .collect();
    for (name, kind) in names {
        let entry = match kind.as_str() {
            "table" => {
                let columns: BTreeMap<String, String> = conn
                    .prepare(&format!("PRAGMA table_info(\"{name}\")"))
                    .expect("table_info")
                    .query_map([], |row| {
                        Ok((
                            row.get::<_, String>(1)?,
                            format!(
                                "{} notnull={} default={:?} pk={}",
                                row.get::<_, String>(2)?,
                                row.get::<_, i64>(3)?,
                                row.get::<_, Option<String>>(4)?,
                                row.get::<_, i64>(5)?
                            ),
                        ))
                    })
                    .expect("columns")
                    .map(|row| row.expect("a column"))
                    .collect();
                let keys: Vec<String> = conn
                    .prepare(&format!("PRAGMA foreign_key_list(\"{name}\")"))
                    .expect("foreign_key_list")
                    .query_map([], |row| {
                        Ok(format!(
                            "{} -> {}.{} on delete {}",
                            row.get::<_, String>(3)?,
                            row.get::<_, String>(2)?,
                            row.get::<_, String>(4)?,
                            row.get::<_, String>(6)?
                        ))
                    })
                    .expect("keys")
                    .map(|row| row.expect("a key"))
                    .collect();
                json!({"columns": columns, "foreignKeys": keys})
            }
            "index" => {
                let columns: Vec<String> = conn
                    .prepare(&format!("PRAGMA index_info(\"{name}\")"))
                    .expect("index_info")
                    .query_map([], |row| row.get::<_, String>(2))
                    .expect("index columns")
                    .map(|row| row.expect("a column"))
                    .collect();
                let sql: Option<String> = conn
                    .query_row(
                        "SELECT sql FROM sqlite_master WHERE name = ?1",
                        [&name],
                        |row| row.get(0),
                    )
                    .expect("the index's SQL");
                json!({"index": columns, "unique": sql.unwrap_or_default().starts_with("CREATE UNIQUE")})
            }
            _ => {
                let sql: Option<String> = conn
                    .query_row(
                        "SELECT sql FROM sqlite_master WHERE name = ?1",
                        [&name],
                        |row| row.get(0),
                    )
                    .expect("the object's SQL");
                json!({kind.clone(): sql})
            }
        };
        out.insert(name, entry);
    }
    out
}

/// The tables a publish wrote are the ones a compiled build writes: the
/// file v1 and then v2 took holds what the build's plan of v2 from an empty
/// database writes (sqlgen's DDL), and the plan from the model the file
/// recorded to v2 is empty.
#[test]
fn the_tables_a_publish_writes_are_a_builds() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let runtime_file = file("converge-runtime");
    let mut runtime = Runtime::open(&runtime_file)
        .expect("the file opens")
        .with_binaries(binaries.clone());
    runtime
        .publish(&Publish::of(vec![common::v1()]))
        .expect("v1");
    runtime
        .publish(&Publish::of(vec![common::v2()]))
        .expect("v2");
    let empty = runtime
        .plan(&Publish::of(vec![common::v2()]))
        .expect("the plan again");
    assert_eq!(empty["steps"], json!([]), "{empty}");

    let built_file = file("converge-build");
    common::build_from_empty(
        &binaries,
        "sqlite",
        &[common::v2()],
        &built_file.to_string_lossy(),
    );
    let built = catalog(&Connection::open(&built_file).expect("the build's file"));
    let published = catalog(runtime.sqlite().expect("a SQLite file"));
    assert!(
        built.contains_key("task") && built.contains_key("project"),
        "{built:?}"
    );
    assert_eq!(published, built);
}

/// A table that composes Workflow and Timers, written through the core in
/// runtime mode: its status column, its sub-table and its queues hold what
/// the core wrote.
#[test]
fn a_behavior_table_is_written_through_the_core() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let path = file("behaviors");
    let (escalated, waiting) = common::behavior_tables(&opener(path.clone()), &binaries);
    let conn = Connection::open(&path).expect("the file");
    let status = |id: &str| -> (String, Option<String>, i64) {
        let key = uuid_text(id);
        conn.query_row(
            "SELECT status, status_entered_at, _version FROM ticket WHERE id = ?1",
            [key],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
        )
        .expect("the ticket's row")
    };
    let (state, entered, version) = status(&escalated);
    assert_eq!(state, "escalated");
    assert!(
        entered.is_some_and(|at| at.ends_with('Z')),
        "an instant as ISO text"
    );
    assert_eq!(version, 2);
    assert_eq!(status(&waiting).0, "waiting");
    let deadlines: i64 = conn
        .query_row("SELECT count(*) FROM ticket_timers_deadlines", [], |row| {
            row.get(0)
        })
        .expect("the sub-table");
    assert_eq!(deadlines, 2, "a Timers row per ticket");
    let pending: i64 = conn
        .query_row(
            "SELECT count(*) FROM ticket_change_queue WHERE state = 'ready'",
            [],
            |row| row.get(0),
        )
        .expect("the change queue");
    assert_eq!(
        pending, 0,
        "every change the trigger wrote was run and spent"
    );
    let armed: i64 = conn
        .query_row("SELECT count(*) FROM ticket_deadline_queue", [], |row| {
            row.get(0)
        })
        .expect("the deadline queue");
    assert_eq!(
        armed, 0,
        "the fired deadline is spent and the cleared one gone"
    );
}

/// The hyphenated text of a UUID the handler gives in its base62 form.
fn uuid_text(id: &str) -> String {
    let n = superschematic_rules_handler::values::uuid_of(id).expect("a UUID");
    superschematic_rules_runtime::values::hyphenate(n)
}

/// A request meets a plan in progress, as another process's would between
/// the runner's steps: it is refused as busy, and served once the plan is
/// done.
#[test]
fn a_plan_in_progress_serves_no_request() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let path = file("in-progress");
    let mut runtime = Runtime::open(&path)
        .expect("the file opens")
        .with_binaries(binaries);
    runtime
        .publish(&Publish::of(vec![common::v1()]))
        .expect("v1");
    let conn = Connection::open(&path).expect("the file");
    conn.execute(
        "UPDATE superschematic_schema_state SET plan_hash = 'abc'",
        [],
    )
    .expect("a plan in progress");
    let refused = common::ask(&mut runtime, json!({"kind": "list", "type": "Task"}))
        .expect_err("a plan in progress");
    assert_eq!(refused.code, Code::Busy);
    assert!(
        refused.message.contains("plan abc is in progress"),
        "{}",
        refused.message
    );
    conn.execute(
        "UPDATE superschematic_schema_state SET plan_hash = NULL",
        [],
    )
    .expect("the plan done");
    common::ok(&mut runtime, json!({"kind": "list", "type": "Task"}));
}

/// A runtime host handed a declarative behavior's declaration (D103's step
/// 5) runs it through its core after the core's own, and refuses a file the
/// vocabulary does not read. A publish of a table that composes it plans
/// through the compiler of a project that registers it, which the core's
/// own planner here is not, so no table is published.
#[test]
fn a_runtime_declaring_a_declarative_behavior_runs_it_through_its_core() {
    let votes: serde_json::Value = serde_json::from_str(include_str!(
        "../../../testdata/rules/declarations/test.Votes.behavior.json"
    ))
    .expect("the declaration file");
    let runtime = Runtime::open(file("declaring"))
        .expect("the file opens")
        .declaring(std::slice::from_ref(&votes))
        .expect("the declaration reads");
    assert!(runtime.core().declaration("test.Votes").is_some());
    assert_eq!(
        runtime.core().names().last().map(String::as_str),
        Some("test.Votes")
    );
    let refused = Runtime::open(file("declaring-refused"))
        .expect("the file opens")
        .declaring(&[json!({"name": "test.Plain"})]);
    let refusal = refused.err().expect("a file with no rules is refused");
    assert_eq!(refusal.code, Code::InvalidArgument);
    assert!(
        refusal.message.contains("states no rules"),
        "{}",
        refusal.message
    );
}

/// Development mode's General documents publish as the tables `format
/// --to=ts` writes them as (D117, decision 3).
#[test]
fn general_documents_publish_as_their_tables() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::moves::general_documents_publish_as_their_tables(&opener(file("general")), &binaries);
}

/// The jobs example's General documents publish as the service named.
#[test]
fn general_documents_publish_as_the_service_named() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::moves::named_general_documents_publish(&opener(file("named")), &binaries);
}

/// A development store in memory moves to an empty runtime file with its
/// rows (decision 5).
#[test]
fn a_development_store_moves_with_its_rows() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let mut dev = superschematic_rules_dev::Dev::memory().expect("a development store");
    common::moves::development_moves_with_its_rows(&opener(file("move")), &binaries, &mut dev);
}

/// A development file's schemas publish to runtime mode, its rows left
/// behind.
#[test]
fn a_development_file_publishes_its_schemas() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let mut dev =
        superschematic_rules_dev::Dev::open(file("development")).expect("a development file");
    common::moves::development_documents_publish(&opener(file("schemas")), &binaries, &mut dev);
}

/// A replayed create runs its rules: a batch stamps its steps again.
#[test]
fn a_replayed_create_makes_its_rows_again() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let mut dev = superschematic_rules_dev::Dev::memory().expect("a development store");
    common::moves::a_create_makes_its_rows_again(&opener(file("stamped")), &binaries, &mut dev);
}

/// A runtime file exports as a compiled DB service whose first plan from
/// the recorded model is empty.
#[test]
fn a_runtime_file_exports_to_compiled() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let path = file("export");
    let url = path.to_str().expect("a path").to_owned();
    common::moves::exports_to_compiled(&opener(path), &binaries, &url, "sqlite");
}

#[test]
fn ordered_rows_read_as_development_mode() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::parity::ordered_rows_read_as_development_mode(&opener(file("ordered")), &binaries);
}

#[test]
fn moves_read_a_neighbor_as_development_mode() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::parity::moves_read_a_neighbor_as_development_mode(&opener(file("neighbor")), &binaries);
}

#[test]
fn a_lookup_answers_as_development_mode() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::parity::lookups_answer_as_development_mode(&opener(file("lookup")), &binaries);
}

#[test]
fn a_batch_answers_as_development_mode() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::parity::a_batch_answers_as_development_mode(&opener(file("batch")), &binaries);
}

#[test]
fn targeted_behavior_reads_answer_as_development_mode() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::parity::targeted_behavior_reads_answer_as_development_mode(
        &opener(file("targeted-reads")),
        &binaries,
    );
}

#[test]
fn a_unique_index_of_every_key_is_enforced() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::parity::unique_indexes_of_every_key(&opener(file("unique-keys")), &binaries);
}

#[test]
fn partial_unique_indexes_and_audit_actors_are_enforced_and_stamped() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let path = file("partial-unique-audit");
    let (active_id, deleted_id) =
        common::parity::partial_unique_indexes_and_audit_actors(&opener(path.clone()), &binaries);
    let conn = Connection::open(&path).expect("the file");
    let created_by: Option<String> = conn
        .query_row(
            "SELECT created_by FROM account WHERE id = ?1",
            [uuid_text(&active_id)],
            |row| row.get(0),
        )
        .expect("active row");
    assert_eq!(created_by.as_deref(), Some("alice"));
    let (created_by_2, deleted_at, deleted_by): (Option<String>, Option<String>, Option<String>) =
        conn.query_row(
            "SELECT created_by, deleted_at, deleted_by FROM account WHERE id = ?1",
            [uuid_text(&deleted_id)],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
        )
        .expect("deleted row");
    assert_eq!(created_by_2.as_deref(), Some("alice"));
    assert!(deleted_at.is_some());
    assert_eq!(deleted_by.as_deref(), Some("bob"));
}

/// A development store's rows move under their types' audiences.
#[test]
fn a_move_gives_every_row_its_audience() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let mut dev = superschematic_rules_dev::Dev::memory().expect("a development store");
    common::audience::a_move_gives_every_row_its_audience(
        &opener(file("audience-move")),
        &binaries,
        &mut dev,
    );
}

/// An operation of the namespace reads the rows its caller may read.
#[test]
fn an_audience_holds_an_operation_of_the_namespace() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::audience::namespace_operations_hold_every_row(
        &opener(file("audience-namespace")),
        &binaries,
    );
}

#[test]
fn a_trees_trash_comes_back_in_part_or_whole_and_is_purged() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::trees::trash(&opener(file("tree-trash")), &binaries);
}

#[test]
fn a_tree_is_deleted_and_moved_within_its_callers_reach() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::trees::reach(&opener(file("tree-reach")), &binaries);
}

#[test]
fn a_tree_answers_as_development_mode_does() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::trees::answers_as_development_mode(&opener(file("tree-parity")), &binaries);
}

#[test]
fn two_moves_at_once_close_no_cycle() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::trees::moves_at_once(&opener(file("tree-moves")), &binaries);
}

#[test]
fn a_formulas_source_is_checked_and_settled() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::formulas::sources(&opener(file("formulas-sources")), &binaries);
}

#[test]
fn a_formulas_source_is_held_to_its_types() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::formulas::source_types(&opener(file("formulas-types")), &binaries);
}

#[test]
fn a_formulas_source_reads_objects_and_lists() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::formulas::objects_and_lists(&opener(file("formulas-objects")), &binaries);
}

#[test]
fn a_publish_that_moves_a_source_computes_the_rows_again() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::formulas::a_moved_source(&opener(file("formulas-moved")), &binaries);
}

#[test]
fn a_running_total_settles_two_messages_a_row() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::formulas::a_running_total(&opener(file("formulas-running")), &binaries, 1000);
}

#[test]
fn a_lookup_keeps_to_tables_without_an_audience() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::formulas::a_lookup_keeps_to_tables_without_an_audience(
        &opener(file("formulas-audience")),
        &binaries,
    );
}

#[test]
fn a_sets_path_reads_what_the_set_reads() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::formulas::a_sets_path_reads_what_the_set_reads(
        &opener(file("formulas-paths")),
        &binaries,
    );
}

#[test]
fn a_plan_tries_a_draft_on_sample_rows() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::samples::a_plan_tries_a_draft(&opener(file("samples")), &binaries);
}

#[test]
fn a_sample_is_a_plans_and_bounded() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::samples::a_sample_is_a_plans_and_bounded(&opener(file("samples-bounds")), &binaries);
}

#[test]
fn a_plan_that_changes_a_table_samples_no_row_of_it() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::samples::a_plan_that_changes_a_table_skips_its_type(
        &opener(file("samples-skipped")),
        &binaries,
    );
}

#[test]
fn a_sample_runs_a_total_down_its_rows() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::samples::a_sample_runs_a_total_down_its_rows(
        &opener(file("samples-running")),
        &binaries,
    );
}

#[test]
fn a_sample_keeps_to_the_callers_audience() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::samples::a_sample_keeps_to_the_callers_audience(
        &opener(file("samples-audience")),
        &binaries,
    );
}

#[test]
fn a_sample_keeps_to_the_policy() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::samples::a_sample_keeps_to_the_policy(&opener(file("samples-policy")), &binaries);
}

#[test]
fn a_planned_layout_samples_no_other_column() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::samples::a_planned_layout_reads_no_other_column(
        &opener(file("samples-planned")),
        &binaries,
    );
}

#[test]
fn a_row_is_answered_without_its_secrets() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::secrets::no_row_answers_one(&opener(file("secrets-rows")), &binaries);
}

#[test]
fn no_read_asks_about_a_secret() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::secrets::no_read_asks_about_one(&opener(file("secrets-reads")), &binaries);
}

#[test]
fn a_history_is_answered_without_its_secrets() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::secrets::no_history_answers_one(&opener(file("secrets-history")), &binaries);
}

#[test]
fn a_ready_made_plan_is_held_to_the_same_checks() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::secrets::a_ready_made_plan_answers_none(&opener(file("secrets-planned")), &binaries);
}

#[test]
fn a_sample_over_http_and_as_a_tool() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    common::samples::a_sample_over_http_and_as_a_tool(&opener(file("samples-http")), &binaries);
}

#[test]
fn a_failed_drain_keeps_the_committed_response() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let mut runtime = opener(file("drain-error"))()
        .with_binaries(binaries)
        .with_drain(superschematic_rules_runtime::Drain::AfterEachRequest);
    runtime
        .publish(&Publish::of(vec![common::tickets()]))
        .unwrap();
    // Invoice writes do not touch the Ticket queue, but the drain reads it.
    runtime
        .sqlite()
        .unwrap()
        .execute_batch("DROP TABLE ticket_deadline_queue")
        .unwrap();
    let invoice = common::create(&mut runtime, "Invoice", json!({"title":"Rent"}));
    assert_eq!(invoice["number"], "INV-01");
    // The feature path also drains after obtaining its own answer.
    let search = common::ok(&mut runtime, json!({"kind":"search", "q":"Rent"}));
    assert_eq!(search["items"], json!([]));
    assert!(
        runtime.run_due().is_err(),
        "explicit drains must still report the broken queue"
    );
    let count: i64 = runtime
        .sqlite()
        .unwrap()
        .query_row("SELECT count(*) FROM invoice", [], |row| row.get(0))
        .unwrap();
    assert_eq!(count, 1);
}

#[test]
fn a_busy_commit_rolls_back_before_the_next_request() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let path = file("commit-busy");
    let mut runtime = opener(path.clone())().with_binaries(binaries);
    runtime.publish(&Publish::of(vec![common::v1()])).unwrap();
    let conn = runtime.sqlite().unwrap();
    conn.execute_batch("PRAGMA journal_mode=DELETE; PRAGMA busy_timeout=1")
        .unwrap();
    let reader = Connection::open(&path).unwrap();
    reader
        .execute_batch("BEGIN; SELECT * FROM project")
        .unwrap();
    let write = json!({"kind":"create", "type":"Project", "data":{"name":"Desk"}});
    let refused = common::ask(&mut runtime, write.clone()).unwrap_err();
    assert_eq!(refused.code, Code::Busy);
    assert!(runtime.sqlite().unwrap().is_autocommit());
    reader.execute_batch("ROLLBACK").unwrap();
    let project = common::ok(&mut runtime, write);
    assert_eq!(project["name"], "Desk");
}
