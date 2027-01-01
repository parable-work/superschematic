//! Runtime mode on a local Postgres (D117): each scenario of `common` in a
//! database of its own, a publish's plan applied by the Go runner,
//! `superschematic-migrate apply --plan -`, beside it; the tables a publish
//! wrote are the ones a compiled build's plan writes; and a behavior
//! table's columns, sub-table and queues hold what the core wrote.
//! Skipped without `SUPERSCHEMATIC_RULES_TEST_DATABASE_URL`, a server whose
//! role may create a database.

#![cfg(feature = "postgres")]

mod common;

use std::collections::BTreeMap;

use postgres::Client;
use serde_json::json;
use superschematic_rules::Code;
use superschematic_rules_runtime::{Publish, Runtime};

use common::database::Database;
use common::{binaries, skipped};

macro_rules! scenario {
    ($test:ident, $name:literal, $run:expr) => {
        #[test]
        fn $test() {
            let Some(binaries) = binaries() else {
                return skipped();
            };
            let Some(database) = Database::new($name) else {
                return;
            };
            $run(&database.open(), &binaries);
        }
    };
}

scenario!(
    a_schema_published_to_an_empty_database_is_extended_and_served,
    "extend",
    common::publish_and_extend
);
scenario!(a_rename_keeps_its_values, "rename", common::rename);
scenario!(
    a_formulas_source_is_checked_and_settled,
    "formulas_sources",
    common::formulas::sources
);
scenario!(
    a_formulas_source_is_held_to_its_types,
    "formulas_types",
    common::formulas::source_types
);
scenario!(
    a_formulas_source_reads_objects_and_lists,
    "formulas_objects",
    common::formulas::objects_and_lists
);
scenario!(
    a_publish_that_moves_a_source_computes_the_rows_again,
    "formulas_moved",
    common::formulas::a_moved_source
);
scenario!(
    a_running_total_settles_two_messages_a_row,
    "formulas_running",
    |open, binaries| common::formulas::a_running_total(open, binaries, 200)
);
scenario!(
    a_lookup_keeps_to_tables_without_an_audience,
    "formulas_audience",
    common::formulas::a_lookup_keeps_to_tables_without_an_audience
);
scenario!(
    a_sets_path_reads_what_the_set_reads,
    "formulas_paths",
    common::formulas::a_sets_path_reads_what_the_set_reads
);
scenario!(
    a_plan_tries_a_draft_on_sample_rows,
    "samples",
    common::samples::a_plan_tries_a_draft
);
scenario!(
    a_sample_is_a_plans_and_bounded,
    "samples_bounds",
    common::samples::a_sample_is_a_plans_and_bounded
);
scenario!(
    a_plan_that_changes_a_table_samples_no_row_of_it,
    "samples_skipped",
    common::samples::a_plan_that_changes_a_table_skips_its_type
);
scenario!(
    a_sample_runs_a_total_down_its_rows,
    "samples_running",
    common::samples::a_sample_runs_a_total_down_its_rows
);
scenario!(
    a_sample_keeps_to_the_callers_audience,
    "samples_audience",
    common::samples::a_sample_keeps_to_the_callers_audience
);
scenario!(
    a_sample_keeps_to_the_policy,
    "samples_policy",
    common::samples::a_sample_keeps_to_the_policy
);
scenario!(
    a_planned_layout_samples_no_other_column,
    "samples_planned",
    common::samples::a_planned_layout_reads_no_other_column
);
scenario!(
    a_sample_over_http_and_as_a_tool,
    "samples_http",
    common::samples::a_sample_over_http_and_as_a_tool
);
scenario!(
    a_row_is_answered_without_its_secrets,
    "secrets_rows",
    common::secrets::no_row_answers_one
);
scenario!(
    no_read_asks_about_a_secret,
    "secrets_reads",
    common::secrets::no_read_asks_about_one
);
scenario!(
    a_history_is_answered_without_its_secrets,
    "secrets_history",
    common::secrets::no_history_answers_one
);
scenario!(
    a_ready_made_plan_is_held_to_the_same_checks,
    "secrets_planned",
    common::secrets::a_ready_made_plan_answers_none
);
scenario!(
    a_drop_is_refused_unless_allowed,
    "drop",
    common::drop_refused_unless_allowed
);
scenario!(
    a_plan_is_answered_without_being_applied,
    "plan",
    common::plan_without_applying
);
scenario!(
    a_publish_of_config_alone_migrates_nothing,
    "config",
    common::config_only_publish
);
scenario!(
    a_publish_asks_each_behaviors_config_change_rule,
    "config_rules",
    common::config_change_rules
);
scenario!(
    a_renamed_type_is_asked_as_its_recorded_type,
    "renamed_type",
    common::renamed_type_rules
);
scenario!(
    an_audience_answers_as_a_compiled_server_does,
    "audience_parity",
    common::audience::answers_as_a_compiled_server
);
scenario!(
    an_audience_holds_every_read_of_a_row,
    "audience_reads",
    common::audience::reads_hold_every_row
);
scenario!(
    an_audience_holds_every_read_through_a_row,
    "audience_through",
    common::audience::reads_through_a_row_hold_every_row
);
scenario!(
    an_audience_holds_every_write_of_a_row,
    "audience_writes",
    common::audience::writes_hold_every_row
);
scenario!(
    an_audience_holds_table_operations_and_not_the_background,
    "audience_table",
    common::audience::table_operations_and_the_background
);
scenario!(
    an_audience_holds_an_operation_of_the_namespace,
    "audience_namespace",
    common::audience::namespace_operations_hold_every_row
);
scenario!(
    event_cursors_survive_clock_skew_and_pruning,
    "event_cursors",
    common::events::cursors
);
scenario!(
    an_audience_holds_events_signals_and_tools,
    "audience_events",
    common::audience::events_signals_and_tools_hold_every_row
);
scenario!(
    a_publish_resolves_the_audience_of_every_row,
    "audience_publish",
    common::audience::publishes_resolve_every_row
);
scenario!(
    an_audience_a_queue_passes_down_is_resolved_in_the_background,
    "audience_queue",
    common::audience::a_queue_passes_an_audience_down
);
scenario!(
    guests_and_links_read_what_is_theirs,
    "share_reads",
    common::share::guests_and_links_read_what_is_theirs
);
scenario!(
    guests_and_links_write_what_is_theirs,
    "share_writes",
    common::share::guests_and_links_write_what_is_theirs
);
scenario!(
    a_search_answers_as_a_compiled_server_does,
    "search_parity",
    common::search::answers_as_a_compiled_server
);
scenario!(
    a_search_holds_every_row,
    "search_access",
    common::search::a_search_holds_every_row
);
scenario!(
    a_search_follows_the_row_and_not_the_index,
    "search_follows",
    common::search::a_search_follows_the_row_and_not_the_index
);
scenario!(
    a_publish_indexes_the_rows_there_are,
    "search_publish",
    common::search::a_publish_indexes_the_rows_there_are
);
scenario!(
    references_and_files_answer_as_a_compiled_server_does,
    "rowfeatures_parity",
    common::rowfeatures::answers_as_a_compiled_server
);
scenario!(
    references_hold_both_rows,
    "references_rows",
    common::rowfeatures::references_hold_both_rows
);
scenario!(
    references_over_http_and_tools,
    "references_paths",
    common::rowfeatures::references_over_http_and_tools
);
scenario!(
    a_policy_answers_for_both_rows_types,
    "references_policy",
    common::rowfeatures::a_policy_answers_for_both_rows_types
);
scenario!(
    a_marked_row_is_not_there,
    "rowfeatures_marked",
    common::rowfeatures::a_marked_row_is_not_there
);
scenario!(
    a_conversations_ref_blocks_are_backlinks,
    "references_blocks",
    common::rowfeatures::a_conversations_ref_blocks_are_backlinks
);
scenario!(
    a_delete_clears_references,
    "references_cleared",
    common::rowfeatures::a_delete_clears_references
);
scenario!(
    a_publish_adds_and_drops_references,
    "references_publish",
    common::rowfeatures::a_publish_adds_and_drops_references
);
scenario!(
    files_hold_their_row,
    "files_rows",
    common::attachments::files_hold_their_row
);
scenario!(
    files_over_http_and_tools,
    "files_paths",
    common::attachments::files_over_http_and_tools
);
scenario!(
    a_policy_answers_for_a_files_types,
    "files_policy",
    common::attachments::a_policy_answers_for_a_files_types
);
scenario!(
    an_upload_is_held_to_what_the_bucket_holds,
    "files_uploads",
    common::attachments::an_upload_is_held_to_what_the_bucket_holds
);
scenario!(
    an_object_goes_with_its_last_file,
    "files_released",
    common::attachments::an_object_goes_with_its_last_file
);
scenario!(
    a_publish_adds_and_drops_files,
    "files_publish",
    common::attachments::a_publish_adds_and_drops_files
);
scenario!(
    a_list_answers_in_sql_as_development_mode_does_from_every_row,
    "parity",
    common::parity::lists_answer_as_development_mode
);
scenario!(
    a_trees_trash_comes_back_in_part_or_whole_and_is_purged,
    "tree_trash",
    common::trees::trash
);
scenario!(
    a_tree_is_deleted_and_moved_within_its_callers_reach,
    "tree_reach",
    common::trees::reach
);
scenario!(
    a_tree_answers_as_development_mode_does,
    "tree_parity",
    common::trees::answers_as_development_mode
);
scenario!(
    two_moves_at_once_close_no_cycle,
    "tree_moves",
    common::trees::moves_at_once
);

/// A soft-deletable table serves its live rows alone, and its table keeps
/// the deleted row, stamped, with its behavior's columns.
#[test]
fn a_soft_delete_stamps_the_row_and_serves_the_live_rows_alone() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let Some(database) = Database::new("soft") else {
        return;
    };
    let (shelf, book) = common::parity::soft_deletes(&database.open(), &binaries);
    let mut client = database.client();
    let hyphenated = |id: &str| {
        let n = superschematic_rules_handler::values::uuid_of(id).expect("a UUID");
        superschematic_rules_runtime::values::hyphenate(n)
    };
    let row = client
        .query_one(
            "SELECT deleted_at IS NOT NULL FROM shelf WHERE id = $1::text::uuid",
            &[&hyphenated(&shelf)],
        )
        .expect("the shelf's row stays");
    assert!(row.get::<_, bool>(0));
    let row = client
        .query_one(
            "SELECT deleted_at IS NOT NULL, status, _version FROM book WHERE id = $1::text::uuid",
            &[&hyphenated(&book)],
        )
        .expect("the book's row stays");
    assert!(row.get::<_, bool>(0));
    assert_eq!(row.get::<_, String>(1), "out");
    assert_eq!(row.get::<_, i64>(2), 5);
}

/// What a database holds of a schema: each table's columns by name with
/// their type, nullability and default, its constraints and indexes by
/// name with their definitions, and its triggers, the runner's and runtime
/// mode's own tables left out.
fn catalog(client: &mut Client) -> BTreeMap<String, String> {
    let mut out = BTreeMap::new();
    let own = "NOT LIKE 'superschematic\\_%'";
    for row in client
        .query(
            &format!(
                "SELECT table_name, column_name, data_type, is_nullable, coalesce(column_default, '') FROM information_schema.columns WHERE table_schema = current_schema() AND table_name {own}"
            ),
            &[],
        )
        .expect("the columns")
    {
        let (table, column): (String, String) = (row.get(0), row.get(1));
        out.insert(
            format!("column {table}.{column}"),
            format!(
                "{} {} {}",
                row.get::<_, String>(2),
                row.get::<_, String>(3),
                row.get::<_, String>(4)
            ),
        );
    }
    for row in client
        .query(
            &format!(
                "SELECT c.relname, k.conname, pg_get_constraintdef(k.oid), k.convalidated FROM pg_constraint k JOIN pg_class c ON c.oid = k.conrelid WHERE c.relnamespace = current_schema()::regnamespace AND c.relname {own}"
            ),
            &[],
        )
        .expect("the constraints")
    {
        out.insert(
            format!("constraint {}.{}", row.get::<_, String>(0), row.get::<_, String>(1)),
            format!("{} valid={}", row.get::<_, String>(2), row.get::<_, bool>(3)),
        );
    }
    for row in client
        .query(
            &format!(
                "SELECT indexname, indexdef FROM pg_indexes WHERE schemaname = current_schema() AND tablename {own}"
            ),
            &[],
        )
        .expect("the indexes")
    {
        out.insert(format!("index {}", row.get::<_, String>(0)), row.get(1));
    }
    for row in client
        .query(
            &format!(
                "SELECT c.relname, t.tgname, pg_get_triggerdef(t.oid) FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid WHERE NOT t.tgisinternal AND c.relnamespace = current_schema()::regnamespace AND c.relname {own}"
            ),
            &[],
        )
        .expect("the triggers")
    {
        out.insert(
            format!("trigger {}.{}", row.get::<_, String>(0), row.get::<_, String>(1)),
            row.get(2),
        );
    }
    out
}

/// The tables a publish wrote are the ones a compiled build writes: the
/// database v1 and then v2 took holds what the build's plan of v2 from an
/// empty database writes, and the plan from the model it recorded to v2 is
/// empty.
#[test]
fn the_tables_a_publish_writes_are_a_builds() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let (Some(published), Some(built)) = (
        Database::new("converge_runtime"),
        Database::new("converge_build"),
    ) else {
        return;
    };
    let mut runtime = Runtime::postgres(&published.url)
        .expect("the database opens")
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

    common::build_from_empty(&binaries, "postgres", &[common::v2()], &built.url);
    let want = catalog(&mut built.client());
    let got = catalog(&mut published.client());
    assert!(
        want.keys()
            .any(|key| key.starts_with("column task.project_id")),
        "{want:?}"
    );
    assert_eq!(got, want);
}

/// A table that composes Workflow and Timers, written through the core in
/// runtime mode on Postgres.
#[test]
fn a_behavior_table_is_written_through_the_core() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let Some(database) = Database::new("behaviors") else {
        return;
    };
    let (escalated, _) = common::behavior_tables(&database.open(), &binaries);
    let mut client = database.client();
    let n = superschematic_rules_handler::values::uuid_of(&escalated).expect("a UUID");
    let id = superschematic_rules_runtime::values::hyphenate(n);
    let row = client
        .query_one(
            "SELECT status, status_entered_at IS NOT NULL, _version FROM ticket WHERE id = $1::text::uuid",
            &[&id],
        )
        .expect("the ticket's row");
    assert_eq!(row.get::<_, String>(0), "escalated");
    assert!(row.get::<_, bool>(1));
    assert_eq!(row.get::<_, i64>(2), 2);
    let counts = client
        .query_one(
            "SELECT (SELECT count(*) FROM ticket_timers_deadlines), (SELECT count(*) FROM ticket_change_queue WHERE state = 'ready'), (SELECT count(*) FROM ticket_deadline_queue)",
            &[],
        )
        .expect("the counts");
    assert_eq!(counts.get::<_, i64>(0), 2, "a Timers row per ticket");
    assert_eq!(counts.get::<_, i64>(1), 0, "every change run and spent");
    assert_eq!(
        counts.get::<_, i64>(2),
        0,
        "every deadline spent or cleared"
    );
}

/// A request waits on the lock a publish holds and then reads the new
/// layout; a plan in progress serves none.
#[test]
fn a_plan_in_progress_serves_no_request() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let Some(database) = Database::new("in_progress") else {
        return;
    };
    let mut runtime = Runtime::postgres(&database.url)
        .expect("the database opens")
        .with_binaries(binaries);
    runtime
        .publish(&Publish::of(vec![common::v1()]))
        .expect("v1");
    let mut client = database.client();
    client
        .batch_execute("UPDATE superschematic_schema_state SET plan_hash = 'abc'")
        .expect("a plan in progress");
    let refused = common::ask(&mut runtime, json!({"kind": "list", "type": "Task"}))
        .expect_err("a plan in progress");
    assert_eq!(refused.code, Code::Busy);
    client
        .batch_execute("UPDATE superschematic_schema_state SET plan_hash = NULL")
        .expect("the plan done");
    common::ok(&mut runtime, json!({"kind": "list", "type": "Task"}));
}

scenario!(
    general_documents_publish_as_their_tables,
    "general",
    common::moves::general_documents_publish_as_their_tables
);
scenario!(
    general_documents_publish_as_the_service_named,
    "named",
    common::moves::named_general_documents_publish
);

/// A development store in a Postgres schema of a database of its own moves
/// to an empty runtime database with its rows (decision 5).
#[test]
fn a_development_store_moves_with_its_rows() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let (Some(development), Some(database)) = (Database::new("move_dev"), Database::new("move"))
    else {
        return;
    };
    let mut dev = superschematic_rules_dev::Dev::postgres(&development.url, "superschematic_dev")
        .expect("a development store");
    common::moves::development_moves_with_its_rows(&database.open(), &binaries, &mut dev);
}

scenario!(
    ordered_rows_read_as_development_mode,
    "ordered_rows",
    common::parity::ordered_rows_read_as_development_mode
);

scenario!(
    a_batch_answers_as_development_mode,
    "batch",
    common::parity::a_batch_answers_as_development_mode
);

scenario!(
    targeted_behavior_reads_answer_as_development_mode,
    "targeted_reads",
    common::parity::targeted_behavior_reads_answer_as_development_mode
);

scenario!(
    moves_read_a_neighbor_as_development_mode,
    "neighbor",
    common::parity::moves_read_a_neighbor_as_development_mode
);

scenario!(
    a_lookup_answers_as_development_mode,
    "lookup",
    common::parity::lookups_answer_as_development_mode
);

/// How often each of a table's indexes was scanned, by its name, and how
/// often the table was scanned whole, once no other session is left to
/// report its counts: a backend reports them as it exits.
fn scans(database: &Database, table: &str) -> (i64, BTreeMap<String, i64>) {
    let mut client = database.client();
    for _ in 0..200 {
        let others: i64 = client
            .query_one(
                "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()",
                &[],
            )
            .expect("the sessions")
            .get(0);
        if others == 0 {
            break;
        }
        std::thread::sleep(std::time::Duration::from_millis(50));
    }
    let whole: i64 = client
        .query_one(
            "SELECT COALESCE(seq_scan, 0) FROM pg_stat_user_tables WHERE relname = $1",
            &[&table],
        )
        .expect("the table's counts")
        .get(0);
    let by_index = client
        .query(
            "SELECT indexrelname::text, COALESCE(idx_scan, 0) FROM pg_stat_user_indexes WHERE relname = $1",
            &[&table],
        )
        .expect("the indexes' counts")
        .iter()
        .map(|row| (row.get::<_, String>(0), row.get::<_, i64>(1)))
        .collect();
    (whole, by_index)
}

/// A lookup, and the check a write's unique keys are held to, read the
/// unique index and never the table whole (#1315): each column is compared
/// as it is, so the planner may use its index. The planner is told not to
/// prefer a scan of a table this small, which leaves it one only where no
/// index answers.
#[test]
fn a_lookup_reads_the_unique_index_and_not_the_table() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let Some(database) = Database::new("lookup_index") else {
        return;
    };
    database
        .client()
        .batch_execute(&format!(
            "ALTER DATABASE {} SET enable_seqscan = off",
            database.name
        ))
        .expect("the planner's setting");
    common::parity::catalog_models(&database.open(), &binaries);
    let (whole_before, indexes_before) = scans(&database, "model");
    common::parity::catalog_lookups(&database.open(), &binaries);
    let (whole_after, indexes_after) = scans(&database, "model");
    assert_eq!(
        whole_after, whole_before,
        "a lookup scanned the table: {indexes_before:?} then {indexes_after:?}"
    );
    assert!(indexes_after.len() >= 9, "{indexes_after:?}");
    for (index, after) in &indexes_after {
        let before = indexes_before.get(index).copied().unwrap_or_default();
        assert!(
            *after > before,
            "{index} answered no lookup: {indexes_before:?} then {indexes_after:?}"
        );
    }
}

#[test]
fn a_unique_index_of_every_key_is_enforced() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let Some(database) = Database::new("unique_keys") else {
        return;
    };
    common::parity::unique_indexes_of_every_key(&database.open(), &binaries);
}

#[test]
fn partial_unique_indexes_and_audit_actors_are_enforced_and_stamped() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let Some(database) = Database::new("partial_unique_audit") else {
        return;
    };
    let (active_id, deleted_id) =
        common::parity::partial_unique_indexes_and_audit_actors(&database.open(), &binaries);
    let mut client = database.client();
    let hyphenated = |id: &str| {
        let n = superschematic_rules_handler::values::uuid_of(id).expect("a UUID");
        superschematic_rules_runtime::values::hyphenate(n)
    };
    let row = client
        .query_one(
            "SELECT created_by FROM account WHERE id = $1::text::uuid",
            &[&hyphenated(&active_id)],
        )
        .expect("active row");
    assert_eq!(row.get::<_, Option<String>>(0).as_deref(), Some("alice"));
    let row = client
        .query_one(
            "SELECT created_by, deleted_at IS NOT NULL, deleted_by FROM account WHERE id = $1::text::uuid",
            &[&hyphenated(&deleted_id)],
        )
        .expect("deleted row");
    assert_eq!(row.get::<_, Option<String>>(0).as_deref(), Some("alice"));
    assert!(row.get::<_, bool>(1));
    assert_eq!(row.get::<_, Option<String>>(2).as_deref(), Some("bob"));
}

/// A runtime database exports as a compiled DB service whose first plan
/// from the recorded model is empty.
#[test]
fn a_runtime_database_exports_to_compiled() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let Some(database) = Database::new("export") else {
        return;
    };
    common::moves::exports_to_compiled(&database.open(), &binaries, &database.url, "postgres");
}

/// A move beside a row reads its neighbor by the index on the position
/// and never the table whole (#1316): the position's column is compared
/// and ordered as it is laid out, so the planner may use its index, and it
/// is told not to prefer a scan of a table this small.
#[test]
fn a_move_reads_its_neighbor_by_the_positions_index() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let Some(database) = Database::new("neighbor_index") else {
        return;
    };
    database
        .client()
        .batch_execute(&format!(
            "ALTER DATABASE {} SET enable_seqscan = off",
            database.name
        ))
        .expect("the planner's setting");
    common::parity::sheet_rows(&database.open(), &binaries);
    let (whole_before, indexes_before) = scans(&database, "row");
    common::parity::sheet_moves(&database.open(), &binaries);
    let (whole_after, indexes_after) = scans(&database, "row");
    assert_eq!(
        whole_after, whole_before,
        "a move scanned the table: {indexes_before:?} then {indexes_after:?}"
    );
    let by_rank = |indexes: &BTreeMap<String, i64>| -> i64 {
        indexes
            .iter()
            .filter(|(index, _)| index.contains("rank"))
            .map(|(_, scans)| *scans)
            .sum()
    };
    assert!(
        by_rank(&indexes_after) >= by_rank(&indexes_before) + 4,
        "the position's index answered no neighbor read: {indexes_before:?} then {indexes_after:?}"
    );
}

/// A development store's rows move under their types' audiences.
#[test]
fn a_move_gives_every_row_its_audience() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let (Some(development), Some(database)) = (
        Database::new("audience_dev"),
        Database::new("audience_moved"),
    ) else {
        return;
    };
    let mut dev = superschematic_rules_dev::Dev::postgres(&development.url, "superschematic_dev")
        .expect("a development store");
    common::audience::a_move_gives_every_row_its_audience(&database.open(), &binaries, &mut dev);
}

#[test]
fn a_closed_serving_session_reopens_and_a_lock_timeout_does_not_poison_it() {
    let Some(binaries) = binaries() else {
        return skipped();
    };
    let Some(database) = Database::new("session") else {
        return;
    };
    let mut runtime = database.open()().with_binaries(binaries);
    runtime.publish(&Publish::of(vec![common::v1()])).unwrap();
    let client = runtime.postgres_client().unwrap();
    let pid: i32 = client
        .query_one("SELECT pg_backend_pid()", &[])
        .unwrap()
        .get(0);
    let mut other = database.client();
    other
        .query_one("SELECT pg_terminate_backend($1)", &[&pid])
        .unwrap();
    // Make the loss visible to the synchronous client before the next request.
    assert!(client.simple_query("SELECT 1").is_err());
    let write = json!({"kind":"create", "type":"Project", "data":{"name":"Desk"}});
    assert_eq!(common::ok(&mut runtime, write)["name"], "Desk");
    let client = runtime.postgres_client().unwrap();
    let timeout: String = client.query_one("SHOW lock_timeout", &[]).unwrap().get(0);
    assert_ne!(timeout, "0");
    client.batch_execute("SET lock_timeout = '30ms'").unwrap();
    other
        .batch_execute(
            "SELECT pg_advisory_lock(hashtext('superschematic_runtime:' || current_schema()))",
        )
        .unwrap();
    let next = json!({"kind":"create", "type":"Project", "data":{"name":"Lamp"}});
    assert_eq!(
        common::ask(&mut runtime, next.clone()).unwrap_err().code,
        Code::Busy
    );
    other
        .batch_execute("SELECT pg_advisory_unlock_all()")
        .unwrap();
    assert_eq!(common::ok(&mut runtime, next)["name"], "Lamp");
}
