//! The fixed layout inside a synchronous transaction a host holds (D58), on
//! SQLite over plain rusqlite and on Postgres over the synchronous
//! `postgres` client: an engine with no storage of its own runs each
//! operation through `Engine::run_on` over a storage bound for the call,
//! inside the host's transaction, and the host's commit keeps the call's
//! writes and its rollback undoes them. The layout's released rows (D139)
//! and the reads an entity's history is built from (D138) are held to the
//! cases every adapter takes, in both dialects. The Postgres tests read
//! SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL and skip without it.
//!
//! The synchronous `postgres` client blocks on a runtime of its own, so
//! these tests run on no tokio runtime.

mod support;

use std::sync::Arc;

use serde_json::json;
use superschematic_versiongraph_engine::fixed::{
    self, ClientError, Dialect, FixedLayout, HostClient, HostTx, Options, SqlValue,
};
use superschematic_versiongraph_engine::storage::ReleasedWrite;
use superschematic_versiongraph_engine::{
    ready, CommitOptions, Edits, Engine, Error, KindEdits, Options as EngineOptions, Ref,
};

use support::hosts::{PostgresHost, PostgresSchema};

const COOK: &str = "Cook";
const BREAD: &str = "Bread";

fn adapter(dialect: Dialect) -> Arc<FixedLayout> {
    let options = Options {
        graph: "recipe".to_owned(),
        ..Options::default()
    };
    Arc::new(
        FixedLayout::with_dialect(dialect, &support::descriptor(), options)
            .expect("the fixture's adapter"),
    )
}

fn engine() -> Engine {
    Engine::unbound(
        &support::descriptor(),
        EngineOptions {
            schema_epoch: support::FIXTURE_SCHEMA_EPOCH,
            snapshot_every: support::FIXTURE_SNAPSHOT_EVERY,
            ..EngineOptions::default()
        },
    )
    .expect("the fixture's engine")
}

fn step(key: &str, position: i64) -> Edits {
    let edits = KindEdits {
        upsert: vec![
            json!({"entity_key": key, "position": position, "instruction": key, "timings": {}}),
        ],
        ..KindEdits::default()
    };
    Edits::from([("step".to_owned(), edits)])
}

/// A host that forwards statements and bounds no operation, so each runs
/// in the host's transaction itself, with no transaction control.
struct NoSavepoints<H>(H);

impl<H: HostTx> HostTx for NoSavepoints<H> {
    fn query(&mut self, sql: &str, args: &[SqlValue]) -> Result<Vec<Vec<SqlValue>>, ClientError> {
        self.0.query(sql, args)
    }

    fn execute(&mut self, sql: &str, args: &[SqlValue]) -> Result<u64, ClientError> {
        self.0.execute(sql, args)
    }
}

/// The first call: a primary line, a second of the same name refused
/// (rolled back alone in the operation's savepoint, the host's transaction
/// going on), a change set, a save and a commit.
fn first_call(adapter: &Arc<FixedLayout>, engine: &Engine, host: &mut dyn HostTx) -> (Ref, Ref) {
    let storage = adapter.bind(HostClient::new(host));
    let main = engine
        .run_on(&storage, |e| e.create_primary(COOK, BREAD, "main"))
        .expect("create the primary line");
    let taken = engine.run_on(&storage, |e| e.create_primary(COOK, BREAD, "main"));
    assert!(matches!(taken, Err(Error::NameTaken(_))), "{taken:?}");
    let draft = engine
        .run_on(&storage, |e| e.branch(COOK, &main.id, "draft"))
        .expect("branch");
    let edits = step("Mix", 1);
    let saved = engine
        .run_on(&storage, |e| e.save(COOK, &draft.id, draft.version, &edits))
        .expect("save");
    let options = CommitOptions {
        message: "mix".to_owned(),
        tag: true,
        ..CommitOptions::default()
    };
    let committed = engine
        .run_on(&storage, |e| {
            e.commit(COOK, &draft.id, saved.ref_.version, &options)
        })
        .expect("commit");
    let commit = committed.commit.expect("a commit");
    assert_eq!(commit.sequence, Some(1));
    (main, committed.ref_)
}

/// The second call, which the host rolls back: a change set of its own.
fn second_call(adapter: &Arc<FixedLayout>, engine: &Engine, host: &mut dyn HostTx, main: &Ref) {
    let storage = adapter.bind(HostClient::new(host));
    engine
        .run_on(&storage, |e| e.branch(COOK, &main.id, "dropped"))
        .expect("branch");
}

/// The third call reads what the first wrote and the second did not.
fn third_call(adapter: &Arc<FixedLayout>, engine: &Engine, host: &mut dyn HostTx, draft: &Ref) {
    let storage = adapter.bind(HostClient::new(host));
    let tree = engine
        .run_on(&storage, |e| e.compose(&draft.id))
        .expect("compose");
    assert_eq!(tree.tree["step"].len(), 1, "{:?}", tree.tree);
    assert_eq!(tree.tree["step"][0]["instruction"], "Mix");
    let history = engine
        .run_on(&storage, |e| e.history(&draft.id))
        .expect("history");
    assert_eq!(history.len(), 1);
    assert_eq!(history[0].message, "mix");
    assert_eq!(history[0].content_hash, tree.content_hash);
    let materialized = engine
        .run_on(&storage, |e| e.materialize(&history[0].id))
        .expect("materialize");
    assert_eq!(materialized.content_hash, tree.content_hash);
}

/// The names of the graph's refs, as the host reads them.
fn ref_names(host: &mut dyn HostTx) -> Vec<String> {
    host.query("SELECT name FROM \"graph_ref\" ORDER BY name", &[])
        .expect("read the refs")
        .into_iter()
        .map(|row| match row.as_slice() {
            [SqlValue::Text(name)] => name.clone(),
            other => panic!("a ref's name is {other:?}"),
        })
        .collect()
}

#[cfg(feature = "rusqlite")]
#[test]
fn a_hosts_transaction_on_sqlite_runs_each_operation_inside_it() {
    use superschematic_versiongraph_engine::sqlite;
    use support::hosts::RusqliteHost;

    let mut connection = rusqlite::Connection::open_in_memory().expect("open a database");
    connection
        .execute_batch("PRAGMA foreign_keys = ON")
        .expect("foreign keys on");
    for statement in sqlite::layout(&fixed::default_table_name).expect("the layout") {
        connection
            .execute_batch(&statement)
            .expect("create the layout");
    }
    let (adapter, engine) = (adapter(Dialect::Sqlite), engine());
    let tx = connection.transaction().expect("the host's transaction");
    let (main, draft) = first_call(&adapter, &engine, &mut RusqliteHost { connection: &tx });
    tx.commit().expect("commit the first call");
    let tx = connection.transaction().expect("the host's transaction");
    second_call(
        &adapter,
        &engine,
        &mut RusqliteHost { connection: &tx },
        &main,
    );
    tx.rollback().expect("roll back the second call");
    let tx = connection.transaction().expect("the host's transaction");
    let mut host = RusqliteHost { connection: &tx };
    third_call(&adapter, &engine, &mut host, &draft);
    assert_eq!(ref_names(&mut host), ["draft", "main"]);
    // Without savepoints, a call whose operation fails on a taken name
    // writes nothing of it, and the call goes on.
    let mut host = NoSavepoints(RusqliteHost { connection: &tx });
    let storage = adapter.bind(HostClient::new(&mut host));
    let taken = engine.run_on(&storage, |e| e.create_primary(COOK, BREAD, "main"));
    assert!(matches!(taken, Err(Error::NameTaken(_))), "{taken:?}");
    engine
        .run_on(&storage, |e| e.create_primary(COOK, "Soup", "main"))
        .expect("the call goes on");
    assert_eq!(ref_names(&mut host), ["draft", "main", "main"]);
}

#[test]
fn a_hosts_transaction_on_postgres_runs_each_operation_inside_it() {
    let Some(dsn) =
        support::database("a_hosts_transaction_on_postgres_runs_each_operation_inside_it")
    else {
        return;
    };
    let schema = PostgresSchema::create(&dsn, "vg_rust_host");
    let mut client = schema.connect();
    // The layout's statements run again without harm, its keys dropped and
    // added again.
    let layout = fixed::layout(Dialect::Postgres, &fixed::default_table_name).expect("the layout");
    for _ in 0..2 {
        let mut tx = client.transaction().expect("a transaction");
        for statement in &layout {
            tx.batch_execute(statement).expect("create the layout");
        }
        tx.commit().expect("commit the layout");
    }
    let (adapter, engine) = (adapter(Dialect::Postgres), engine());
    let mut tx = client.transaction().expect("the host's transaction");
    let (main, draft) = first_call(
        &adapter,
        &engine,
        &mut PostgresHost {
            transaction: &mut tx,
        },
    );
    tx.commit().expect("commit the first call");
    let mut tx = client.transaction().expect("the host's transaction");
    second_call(
        &adapter,
        &engine,
        &mut PostgresHost {
            transaction: &mut tx,
        },
        &main,
    );
    tx.rollback().expect("roll back the second call");
    let mut tx = client.transaction().expect("the host's transaction");
    let mut host = PostgresHost {
        transaction: &mut tx,
    };
    third_call(&adapter, &engine, &mut host, &draft);
    assert_eq!(ref_names(&mut host), ["draft", "main"]);
    // Without savepoints, a call whose operation finds a name taken writes
    // nothing of it and leaves the transaction usable: the insert does
    // nothing on the conflict rather than fail, which would abort it.
    let mut host = NoSavepoints(host);
    let storage = adapter.bind(HostClient::new(&mut host));
    let taken = engine.run_on(&storage, |e| e.create_primary(COOK, BREAD, "main"));
    assert!(matches!(taken, Err(Error::NameTaken(_))), "{taken:?}");
    engine
        .run_on(&storage, |e| e.create_primary(COOK, "Soup", "main"))
        .expect("the call goes on");
    assert_eq!(ref_names(&mut host), ["draft", "main", "main"]);
    tx.commit().expect("commit the third call");
}

/// The fixed layout's adapter of graph `graph`, in `dialect`.
fn adapter_of(dialect: Dialect, graph: &str) -> Arc<FixedLayout> {
    let options = Options {
        graph: graph.to_owned(),
        ..Options::default()
    };
    Arc::new(
        FixedLayout::with_dialect(dialect, &support::descriptor(), options)
            .expect("the fixture's adapter"),
    )
}

/// Every released part of a graph, as the host reads them from the released
/// table under its default name. Each row's `data` is the canonical object
/// of the part's content columns alone, its members sorted, a column the
/// row lacked null.
fn released_parts(host: &mut dyn HostTx, graph: &str) -> Vec<support::ReleasedPart> {
    let args = [
        SqlValue::Text(graph.to_owned()),
        SqlValue::Text("part".to_owned()),
    ];
    host.query(
        "SELECT root_id, entity_key, commit_id, sequence, data FROM \"graph_released\" WHERE graph = ? AND kind = ?",
        &args,
    )
    .expect("read the released rows")
    .into_iter()
    .map(|row| match row.as_slice() {
        [SqlValue::Text(root), SqlValue::Text(key), SqlValue::Text(commit), SqlValue::Int(sequence), SqlValue::Text(data)] =>
        {
            let members: serde_json::Value = serde_json::from_str(data).expect("data is JSON");
            let text = |name: &str| members[name].as_str().map(str::to_owned);
            let part = support::ReleasedPart {
                root: root.clone(),
                key: key.clone(),
                heading: text("heading").expect("a heading"),
                rank: text("rank").expect("a rank"),
                parent: text("parent_key"),
                commit: commit.clone(),
                sequence: *sequence,
            };
            let canonical =
                json!({"heading": part.heading, "parent_key": part.parent, "rank": part.rank});
            assert_eq!(*data, canonical.to_string(), "the data of {key}");
            part
        }
        other => panic!("a released row is {other:?}"),
    })
    .collect()
}

/// Runs one `write_released` of an adapter in a transaction of its own
/// inside the host's.
fn write_released(
    adapter: &Arc<FixedLayout>,
    host: &mut dyn HostTx,
    kind: &str,
    write: ReleasedWrite,
) -> Result<(), Error> {
    let storage = adapter.bind(HostClient::new(host));
    ready(support::write_released(&storage, kind, write)).expect("one poll")
}

/// `write_released` on the fixed layout (D139), inside a host's
/// transaction: the cases every adapter is held to, each row's `data` the
/// canonical object of its content columns; then what the layout alone
/// refuses, a commit of another root and a commit of another graph; and
/// another graph's rows of the same root and kind, which a replace leaves.
fn released_rows(dialect: Dialect, host: &mut dyn HostTx) {
    fn commits(adapter: &Arc<FixedLayout>, host: &mut dyn HostTx) -> ([String; 2], String) {
        let storage = adapter.bind(HostClient::new(host));
        ready(support::released_commits(&storage))
            .expect("one poll")
            .expect("the commits")
    }
    let (recipe, menu) = (adapter_of(dialect, "recipe"), adapter_of(dialect, "menu"));
    // Another graph of the same tables, with a row of the same root, kind
    // and entity.
    let (menu_bread, _) = commits(&menu, host);
    let of_menu = |commit: &str| ReleasedWrite {
        root: "Bread".to_owned(),
        commit: commit.to_owned(),
        sequence: 1,
        replace: true,
        upsert: vec![json!({"entity_key": "Mix", "rank": "V", "heading": "Today's menu"})],
        ..ReleasedWrite::default()
    };
    write_released(&menu, host, "part", of_menu(&menu_bread[0]))
        .expect("write another graph's row");
    let menus = released_parts(host, "menu");
    assert_eq!(menus.len(), 1, "{menus:?}");

    let (bread, soup) = commits(&recipe, host);
    for case in support::released_cases(&bread, &soup) {
        let result = write_released(&recipe, host, case.kind, case.write.clone());
        support::check_released(&case, result, released_parts(host, "recipe"));
    }
    let left = released_parts(host, "recipe");
    let missing = "Missing".to_owned();
    for (what, adapter, commit) in [
        ("a commit of another root", &recipe, &soup),
        ("a commit of another graph", &menu, &bread[0]),
        ("a commit that does not exist", &recipe, &missing),
    ] {
        match write_released(adapter, host, "part", of_menu(commit)) {
            Err(error) => assert!(
                error.to_string().contains("is not a commit of root"),
                "{what}: {error}"
            ),
            Ok(()) => panic!("{what}: written"),
        }
    }
    assert_eq!(released_parts(host, "recipe"), left);
    assert_eq!(released_parts(host, "menu"), menus);
}

#[cfg(feature = "rusqlite")]
#[test]
fn write_released_rewrites_one_roots_rows_of_a_kind_on_sqlite() {
    use superschematic_versiongraph_engine::sqlite;
    use support::hosts::RusqliteHost;

    let mut connection = rusqlite::Connection::open_in_memory().expect("open a database");
    connection
        .execute_batch("PRAGMA foreign_keys = ON")
        .expect("foreign keys on");
    let name = &fixed::default_table_name;
    let released = sqlite::released_layout(name).expect("the released layout");
    for statement in sqlite::layout(name)
        .expect("the layout")
        .into_iter()
        .chain(released)
    {
        connection
            .execute_batch(&statement)
            .expect("create the layout");
    }
    let tx = connection.transaction().expect("the host's transaction");
    released_rows(Dialect::Sqlite, &mut RusqliteHost { connection: &tx });
    tx.commit().expect("commit");
}

#[test]
fn write_released_rewrites_one_roots_rows_of_a_kind_on_the_fixed_layout_on_postgres() {
    let Some(dsn) = support::database(
        "write_released_rewrites_one_roots_rows_of_a_kind_on_the_fixed_layout_on_postgres",
    ) else {
        return;
    };
    let schema = PostgresSchema::create(&dsn, "vg_rust_host");
    let mut client = schema.connect();
    // The released table's statement runs again without harm, as the
    // layout's do.
    let name = &fixed::default_table_name;
    let mut layout = fixed::layout(Dialect::Postgres, name).expect("the layout");
    layout.extend(fixed::released_layout(Dialect::Postgres, name).expect("the released layout"));
    for _ in 0..2 {
        let mut tx = client.transaction().expect("a transaction");
        for statement in &layout {
            tx.batch_execute(statement).expect("create the layout");
        }
        tx.commit().expect("commit the layout");
    }
    let mut tx = client.transaction().expect("the host's transaction");
    released_rows(
        Dialect::Postgres,
        &mut PostgresHost {
            transaction: &mut tx,
        },
    );
    tx.commit().expect("commit");
}

/// The fixed layout's two reads an entity's history is built from (D138),
/// inside a host's transaction: the cases every adapter is held to, over an
/// adapter whose clock moves at each read, so the refs it writes were
/// created at different times. They run in another graph of the same
/// tables first, whose lines of the same roots the second run does not
/// read.
fn entity_reads(dialect: Dialect, host: &mut dyn HostTx) {
    for graph in ["menu", "recipe"] {
        let now = std::sync::atomic::AtomicI64::new(1_800_000_000_000_000);
        let options = Options {
            graph: graph.to_owned(),
            clock: Some(Arc::new(move || {
                now.fetch_add(1_000_000, std::sync::atomic::Ordering::SeqCst)
            })),
            ..Options::default()
        };
        let adapter = Arc::new(
            FixedLayout::with_dialect(dialect, &support::descriptor(), options)
                .expect("the fixture's adapter"),
        );
        let storage = adapter.bind(HostClient::new(&mut *host));
        ready(support::check_entity_reads(&storage)).expect("one poll");
    }
}

#[cfg(feature = "rusqlite")]
#[test]
fn primary_refs_and_entity_patches_read_an_entitys_history_on_sqlite() {
    use superschematic_versiongraph_engine::sqlite;
    use support::hosts::RusqliteHost;

    let mut connection = rusqlite::Connection::open_in_memory().expect("open a database");
    connection
        .execute_batch("PRAGMA foreign_keys = ON")
        .expect("foreign keys on");
    for statement in sqlite::layout(&fixed::default_table_name).expect("the layout") {
        connection
            .execute_batch(&statement)
            .expect("create the layout");
    }
    let tx = connection.transaction().expect("the host's transaction");
    entity_reads(Dialect::Sqlite, &mut RusqliteHost { connection: &tx });
    tx.commit().expect("commit");
}

#[test]
fn primary_refs_and_entity_patches_read_an_entitys_history_on_the_fixed_layout_on_postgres() {
    let Some(dsn) = support::database(
        "primary_refs_and_entity_patches_read_an_entitys_history_on_the_fixed_layout_on_postgres",
    ) else {
        return;
    };
    let schema = PostgresSchema::create(&dsn, "vg_rust_host");
    let mut client = schema.connect();
    let mut tx = client.transaction().expect("a transaction");
    for statement in
        fixed::layout(Dialect::Postgres, &fixed::default_table_name).expect("the layout")
    {
        tx.batch_execute(&statement).expect("create the layout");
    }
    tx.commit().expect("commit the layout");
    let mut tx = client.transaction().expect("the host's transaction");
    entity_reads(
        Dialect::Postgres,
        &mut PostgresHost {
            transaction: &mut tx,
        },
    );
    tx.commit().expect("commit");
}

/// A host that keeps the statements it executes.
struct Counting<'h> {
    host: &'h mut dyn HostTx,
    executed: Vec<String>,
}

impl Counting<'_> {
    /// How many statements it executed that begin with `prefix` and name
    /// `table`.
    fn count(&self, prefix: &str, table: &str) -> usize {
        self.executed
            .iter()
            .filter(|sql| sql.starts_with(prefix) && sql.contains(table))
            .count()
    }
}

impl HostTx for Counting<'_> {
    fn query(&mut self, sql: &str, args: &[SqlValue]) -> Result<Vec<Vec<SqlValue>>, ClientError> {
        self.executed.push(sql.to_owned());
        self.host.query(sql, args)
    }

    fn execute(&mut self, sql: &str, args: &[SqlValue]) -> Result<u64, ClientError> {
        self.executed.push(sql.to_owned());
        self.host.execute(sql, args)
    }

    fn begin(&mut self) -> Result<(), ClientError> {
        self.host.begin()
    }

    fn commit(&mut self) -> Result<(), ClientError> {
        self.host.commit()
    }

    fn rollback(&mut self) -> Result<(), ClientError> {
        self.host.rollback()
    }
}

/// Patches, a snapshot's entries and released rows, more of each than one
/// statement takes, are written 100 to a statement, in the order given,
/// and read back as given, each column of the type one statement a row
/// stored: keys of digits alone text, versions and sequences integers. A
/// released key the upserts repeat keeps its first row's place and takes
/// its last row, which on Postgres one statement could not write twice.
fn batched_writes(dialect: Dialect, host: &mut dyn HostTx) {
    use superschematic_versiongraph_engine::storage::{
        NewCommit, NewRef, Patch, SnapshotEntry, Storage,
    };

    const N: i64 = 250;
    let operations = ["ADD", "UPDATE", "DELETE"];
    let patches: Vec<Patch> = (0..N)
        .map(|i| Patch {
            commit: String::new(),
            kind: "step".to_owned(),
            entity_key: (i + 1).to_string(),
            entity_id: (1000 + i).to_string(),
            entity_version: i + 1,
            operation: operations[(i % 3) as usize].to_owned(),
        })
        .collect();
    let entries: Vec<SnapshotEntry> = patches
        .iter()
        .map(|p| SnapshotEntry {
            kind: p.kind.clone(),
            entity_key: p.entity_key.clone(),
            entity_id: p.entity_id.clone(),
            entity_version: p.entity_version,
        })
        .collect();
    let mut upsert: Vec<serde_json::Value> = (1..=N)
        .map(|i| json!({"entity_key": i.to_string(), "heading": format!("Part {i}"), "rank": i.to_string()}))
        .collect();
    upsert.push(json!({"entity_key": "200", "heading": "Again", "rank": "200"}));
    let delete: Vec<String> = (1..=150).map(|i: i64| i.to_string()).collect();

    let adapter = adapter(dialect);
    let mut counting = Counting {
        host,
        executed: Vec::new(),
    };
    let (commit, patches_read, entries_read) = {
        let storage = adapter.bind(HostClient::new(&mut counting));
        ready(async {
            let mut tx = storage.begin().await?;
            let line = tx
                .create_ref(NewRef {
                    root: BREAD.to_owned(),
                    name: "batch".to_owned(),
                    actor: COOK.to_owned(),
                    ..NewRef::default()
                })
                .await?;
            let commit = tx
                .insert_commit(NewCommit {
                    root: BREAD.to_owned(),
                    ref_id: line.id,
                    content_hash: "h".to_owned(),
                    sequence: Some(1),
                    actor: COOK.to_owned(),
                    ..NewCommit::default()
                })
                .await?
                .id;
            tx.insert_patches(&commit, &patches).await?;
            tx.insert_snapshot(&commit, &entries).await?;
            let patches = tx.patches(std::slice::from_ref(&commit)).await?;
            let entries = tx.snapshot(&commit).await?;
            tx.commit().await?;
            Ok::<_, Error>((commit, patches, entries))
        })
        .expect("one poll")
        .expect("write and read the patches and the snapshot")
    };
    assert_eq!(counting.count("INSERT INTO", "graph_patch"), 3);
    assert_eq!(counting.count("INSERT INTO", "graph_snapshot_entry"), 3);
    let mut patches_read = patches_read;
    patches_read.sort_by_key(|p| p.entity_version);
    for p in &mut patches_read {
        assert_eq!(p.commit, commit);
        p.commit.clear();
    }
    assert_eq!(patches_read, patches);
    let mut entries_read = entries_read;
    entries_read.sort_by_key(|e| e.entity_version);
    assert_eq!(entries_read, entries);

    let write =
        |sequence: i64, upsert: Vec<serde_json::Value>, delete: Vec<String>| ReleasedWrite {
            root: BREAD.to_owned(),
            commit: commit.clone(),
            sequence,
            replace: false,
            upsert,
            delete,
        };
    write_released(
        &adapter,
        &mut counting,
        "part",
        write(7, upsert, Vec::new()),
    )
    .expect("upsert the released rows");
    assert_eq!(counting.count("INSERT INTO", "graph_released"), 3);
    write_released(
        &adapter,
        &mut counting,
        "part",
        write(8, Vec::new(), delete),
    )
    .expect("delete released rows");
    assert_eq!(counting.count("DELETE FROM", "graph_released"), 2);

    let order = match dialect {
        Dialect::Sqlite => "rowid",
        Dialect::Postgres => "ctid",
    };
    for table in ["graph_patch", "graph_snapshot_entry"] {
        let rows = counting
            .query(
                &format!("SELECT entity_key, entity_version FROM \"{table}\" ORDER BY {order}"),
                &[],
            )
            .expect("read the rows");
        let want: Vec<Vec<SqlValue>> = (1..=N)
            .map(|i| vec![SqlValue::Text(i.to_string()), SqlValue::Int(i)])
            .collect();
        assert_eq!(rows, want, "{table}");
    }
    let rows = counting
        .query(
            &format!("SELECT entity_key, sequence, data FROM \"graph_released\" ORDER BY {order}"),
            &[],
        )
        .expect("read the released rows");
    let want: Vec<Vec<SqlValue>> = (151..=N)
        .map(|i| {
            let heading = if i == 200 {
                "Again".to_owned()
            } else {
                format!("Part {i}")
            };
            vec![
                SqlValue::Text(i.to_string()),
                SqlValue::Int(7),
                SqlValue::Text(format!(
                    "{{\"heading\":\"{heading}\",\"parent_key\":null,\"rank\":\"{i}\"}}"
                )),
            ]
        })
        .collect();
    assert_eq!(rows, want);
}

#[cfg(feature = "rusqlite")]
#[test]
fn patches_a_snapshot_and_released_rows_are_written_a_hundred_to_a_statement_on_sqlite() {
    use superschematic_versiongraph_engine::sqlite;
    use support::hosts::RusqliteHost;

    let mut connection = rusqlite::Connection::open_in_memory().expect("open a database");
    connection
        .execute_batch("PRAGMA foreign_keys = ON")
        .expect("foreign keys on");
    let name = &fixed::default_table_name;
    let released = sqlite::released_layout(name).expect("the released layout");
    for statement in sqlite::layout(name)
        .expect("the layout")
        .into_iter()
        .chain(released)
    {
        connection
            .execute_batch(&statement)
            .expect("create the layout");
    }
    let tx = connection.transaction().expect("the host's transaction");
    batched_writes(Dialect::Sqlite, &mut RusqliteHost { connection: &tx });
    tx.commit().expect("commit");
}

#[test]
fn patches_a_snapshot_and_released_rows_are_written_a_hundred_to_a_statement_on_postgres() {
    let Some(dsn) = support::database(
        "patches_a_snapshot_and_released_rows_are_written_a_hundred_to_a_statement_on_postgres",
    ) else {
        return;
    };
    let schema = PostgresSchema::create(&dsn, "vg_rust_host");
    let mut client = schema.connect();
    let name = &fixed::default_table_name;
    let mut layout = fixed::layout(Dialect::Postgres, name).expect("the layout");
    layout.extend(fixed::released_layout(Dialect::Postgres, name).expect("the released layout"));
    let mut tx = client.transaction().expect("a transaction");
    for statement in &layout {
        tx.batch_execute(statement).expect("create the layout");
    }
    tx.commit().expect("commit the layout");
    let mut tx = client.transaction().expect("the host's transaction");
    batched_writes(
        Dialect::Postgres,
        &mut PostgresHost {
            transaction: &mut tx,
        },
    );
    tx.commit().expect("commit");
}

/// Every tree here has just one kind with images. Each immutable commit
/// requires one history walk and one image read within an operation. A later
/// operation must read it again even on the same host transaction.
#[cfg(feature = "rusqlite")]
#[test]
fn immutable_commit_images_are_shared_only_within_one_operation() {
    use superschematic_versiongraph_engine::sqlite;
    use support::hosts::RusqliteHost;

    let mut connection = rusqlite::Connection::open_in_memory().expect("open a database");
    for statement in sqlite::layout(&fixed::default_table_name).expect("the layout") {
        connection
            .execute_batch(&statement)
            .expect("create the layout");
    }
    let tx = connection.transaction().expect("the host's transaction");
    let mut host = RusqliteHost { connection: &tx };
    let adapter = adapter(Dialect::Sqlite);
    let engine = engine();
    let (main, draft) = first_call(&adapter, &engine, &mut host);
    let options = CommitOptions::default();
    let mut counting = Counting {
        host: &mut host,
        executed: Vec::new(),
    };
    let check = |counting: &mut Counting<'_>, count, operation| {
        assert_eq!(
            counting.count("WITH RECURSIVE chain", "graph_commit"),
            count,
            "walks for {operation}"
        );
        assert_eq!(
            counting.count("SELECT h.data", "graph_member_history"),
            count,
            "images for {operation}"
        );
        counting.executed.clear();
    };

    let (main, concurrent, ready_to_commit) = {
        let storage = adapter.bind(HostClient::new(&mut counting));
        let main = engine
            .run_on(&storage, |e| {
                e.merge(COOK, &draft.id, &main.id, main.version, &[], &options)
            })
            .expect("initial merge")
            .ref_;
        let concurrent = engine
            .run_on(&storage, |e| e.branch(COOK, &main.id, "concurrent"))
            .expect("branch without a head");
        let next = engine
            .run_on(&storage, |e| e.branch(COOK, &main.id, "next"))
            .expect("next branch");
        let edits = step("Bake", 2);
        let saved = engine
            .run_on(&storage, |e| e.save(COOK, &next.id, next.version, &edits))
            .expect("save");
        (main, concurrent, saved.ref_)
    };
    counting.executed.clear();
    let next = {
        let storage = adapter.bind(HostClient::new(&mut counting));
        engine
            .run_on(&storage, |e| {
                e.commit(COOK, &ready_to_commit.id, ready_to_commit.version, &options)
            })
            .expect("first commit")
            .ref_
    };
    check(&mut counting, 1, "first commit with the base as its parent");
    let merged = {
        let storage = adapter.bind(HostClient::new(&mut counting));
        engine
            .run_on(&storage, |e| {
                e.merge(COOK, &next.id, &main.id, main.version, &[], &options)
            })
            .expect("merge onto the base")
    };
    check(&mut counting, 2, "merge of a source into its base");
    {
        let storage = adapter.bind(HostClient::new(&mut counting));
        let result = engine
            .run_on(&storage, |e| {
                e.rebase(COOK, &concurrent.id, concurrent.version, &[])
            })
            .expect("rebase");
        assert!(result.conflicts.is_empty());
        assert_eq!(result.ref_.base, merged.ref_.head);
    }
    check(&mut counting, 2, "rebase without a draft head");
    let head = merged.ref_.head.expect("merged head");
    for _ in 0..2 {
        {
            let storage = adapter.bind(HostClient::new(&mut counting));
            let changes = engine
                .run_on(&storage, |e| e.diff(&head, &head))
                .expect("same tree");
            assert!(changes.is_empty());
        }
        check(&mut counting, 1, "identical diff inputs");
    }
}
