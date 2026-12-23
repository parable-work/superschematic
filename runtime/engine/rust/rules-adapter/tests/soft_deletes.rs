//! A delete, a restore and a purge of more than one row (#1360), and the
//! walks they read, on a real database of each dialect: a toy behavior
//! keeps `Page`'s rows in a tree by their own `parentId`, as the reference
//! host's tests do (`rules-testkit/tests/soft_deletes.rs`), under one lock.
//! The table is written by hand as sqlgen writes a soft-deletable one whose
//! behaviors keep a sub-table, arm deadlines and hear its changes. The
//! Postgres cases are skipped, saying so, without
//! `SUPERSCHEMATIC_RULES_TEST_DATABASE_URL`.

#![cfg(all(feature = "sqlite", feature = "postgres"))]
// A case tells one row's story on both databases; an assertion of it counts
// as a branch.
#![allow(clippy::cognitive_complexity)]

mod common;

use serde_json::{json, Map, Value};
use superschematic_rules::{
    Along, AlongOf, AlongRow, Behavior, Change, ConfigError, ConfigTarget, Cursor, Cx, Declaration,
    Hook, KeyedRow, Refusal, UseSpec, Walk,
};
use superschematic_rules_adapter::{
    postgres, sqlite, Action, Caller, ChangeRun, Changes, Code, Column, Command, Core, Deadline,
    DeadlineRun, Error, ExecuteOptions, Executed, Host, Layout, Live, Operation, OwnedField,
    RestoreColumns, SubTable, Table, TableChange, TypeSpec, Use, VERSION_CONFLICT,
};

use common::{p, Param};

const DAY: i64 = 86_400_000;
const TENANT_A: &str = "aaaaaaaa-0000-4000-8000-000000000000";
const TENANT_B: &str = "bbbbbbbb-0000-4000-8000-000000000000";
const DELETED_AT: &str = "2026-12-23T00:00:00.000Z";

// Nest: a delete marks every row it takes along with the key of the row the
// caller deleted and arms what purges that one; a restore brings back the
// rows so marked; a purge takes what is below, `atOnce` rows at most, the
// farthest first. Each, and a create under a parent, holds `lock`.
struct Nest;

fn text<'c>(cx: &Cx<'c, Value>, member: &str) -> &'c str {
    cx.config()
        .get(member)
        .and_then(Value::as_str)
        .unwrap_or("Nest")
}

fn below(cx: &Cx<'_, Value>, walk: Walk) -> Hook<Vec<KeyedRow>> {
    let key = cx.key().unwrap_or_default();
    let page = cx.config().get("page").and_then(Value::as_u64);
    let page = page.unwrap_or(2) as usize;
    let mut rows: Vec<KeyedRow> = Vec::new();
    loop {
        let after = rows
            .last()
            .map(|row| Cursor::new(row.depth.unwrap_or_default(), &row.key));
        let read = cx.read_below("Page", "parentId", key, 2000, page, after, walk)?;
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
            .operation("hold", true)
    }

    fn parse_config(&self, raw: &Value, _: &ConfigTarget<'_>) -> Result<Value, ConfigError> {
        Ok(raw.clone())
    }

    fn initialize(&self, cx: &Cx<'_, Value>, _: &Value) -> Hook<()> {
        let own = cx.own();
        let Some(parent) = own.get("parentId").and_then(Value::as_str) else {
            return Ok(());
        };
        cx.lock(text(cx, "lock"))?;
        if cx.read_row("Page", parent)?.is_none() {
            return Err(Refusal::new(Code::Conflict, "the parent is gone").into());
        }
        Ok(())
    }

    fn along(&self, cx: &Cx<'_, Value>, what: AlongOf) -> Hook<Along> {
        cx.lock(text(cx, "lock"))?;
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
        // Every kind of read under the lock, and a write, so a store that
        // takes no lock checks each of them in its unit.
        if name == "hold" {
            cx.lock(text(cx, "lock"))?;
            cx.arm("nag", cx.now() + 1, Value::Null)?;
        }
        let page = |after: Option<Cursor>, limit, walk| {
            cx.read_below("Page", "parentId", key, 64, limit, after, walk)
        };
        let walk = |walk| page(None, 100, walk);
        let first = page(None, 1, Walk::default())?;
        let rest = page(Some(Cursor::new(1, "p2")), 100, Walk::default())?;
        Ok(json!({
            "above": keys(&cx.read_above("Page", "parentId", key, 6, false)?.rows),
            "readableAbove": keys(&cx.read_above("Page", "parentId", key, 6, true)?.rows),
            "below": keys(&walk(Walk::default())?.rows),
            "first": [keys(&first.rows), first.more],
            "rest": [keys(&rest.rows), rest.more],
            "near": keys(&cx.read_below("Page", "parentId", key, 1, 100, None, Walk::default())?.rows),
            "readable": keys(&walk(Walk::readable())?.rows),
            "writable": keys(&walk(Walk::writable())?.rows),
            "deleted": keys(&walk(Walk::deleted())?.rows),
            "mine": cx.row_of_to_write("Page", key)?.is_some(),
            "p2Deleted": cx.row_deleted("Page", "p2")?.is_some(),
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

fn core() -> Core {
    Core::new().with(Nest)
}

fn layout(config: Value, tenants: bool) -> Layout {
    let mut config = config;
    config["lock"] = json!(common::room());
    let owned = |name: &str, field: &str, column: &str| OwnedField {
        name: name.into(),
        column: Column::new(field, column, "string"),
        value: false,
    };
    let page = Table {
        type_name: "Page".into(),
        table: "page".into(),
        key: Column::new("id", "id", "string"),
        version: "_version".into(),
        live: Some(Live {
            column: "deleted_at".into(),
        }),
        own: vec![
            Column::new("title", "title", "string"),
            Column::new("parentId", "parent_id", "string"),
        ],
        audit: Vec::new(),
        updated_at: Some("updated_at".into()),
        uses: vec![Use {
            id: "Nest".into(),
            behavior: "Nest".into(),
            member: "nest".into(),
            anchor: None,
            fields: vec![owned("takenWith", "nestTakenWith", "nest_taken_with")],
            shared: Vec::new(),
            operations: vec![
                Operation::new("note", true),
                Operation::new("see", false),
                Operation::new("hold", true),
            ],
            tables: vec![SubTable {
                name: "notes".into(),
                table: "page_nest_notes".into(),
                row: "page_id".into(),
                key: owned("name", "name", "name"),
                fields: Vec::new(),
                search_queue: None,
            }],
            view: Vec::new(),
        }],
        deadlines: Some(common::deadlines_of("Page", "page")),
        changes: Some(Changes {
            queue: "PageChange".into(),
            table: "page_change_queue".into(),
            row_key: "row_key".into(),
            write: "write".into(),
            at: "at".into(),
            before: "before".into(),
            after: "after".into(),
        }),
        events: None,
        search_queue: None,
        fences: Vec::new(),
        spec: TypeSpec::new("Page").with(UseSpec::on_type("Nest", config)),
    };
    let mut layout = Layout::new([page]);
    if tenants {
        layout.tenant_tables = [
            "page",
            "page_nest_notes",
            "page_deadline_queue",
            "page_change_queue",
        ]
        .map(str::to_owned)
        .to_vec();
    }
    layout
}

fn ddl(on_postgres: bool, tenants: bool) -> Vec<String> {
    let t = common::column_types(on_postgres);
    let (tenant, key) = if tenants {
        // The adapter binds a tenant as Postgres's UUID.
        let of = if on_postgres { "UUID" } else { "TEXT" };
        (format!("tenant_id {of} NOT NULL, "), "tenant_id, ")
    } else {
        (String::new(), "")
    };
    let mut ddl = vec![
        format!(
            "CREATE TABLE \"page\" ({tenant}id TEXT NOT NULL, title TEXT, parent_id TEXT, audience TEXT DEFAULT 'write' NOT NULL, nest_taken_with TEXT, tree_deleted_with TEXT, deleted_at {ts}, deleted_by TEXT, updated_at {ts}, updated_by TEXT, _version {version}, PRIMARY KEY ({key}id))",
            ts = t.timestamp,
            version = t.version
        ),
        format!(
            "CREATE TABLE \"page_nest_notes\" ({tenant}page_id TEXT NOT NULL, name TEXT NOT NULL, PRIMARY KEY ({key}page_id, name))"
        ),
    ];
    if on_postgres {
        ddl.extend(common::postgres_bump("page"));
    } else {
        ddl.push(common::sqlite_bump("page"));
    }
    ddl.extend(common::deadline_queue_ddl(
        on_postgres,
        "page_deadline_queue",
        "TEXT",
    ));
    ddl.extend(common::change_queue_ddl(
        on_postgres,
        "page_change_queue",
        "TEXT",
    ));
    if tenants {
        for text in &mut ddl {
            *text = text
                .replace("_queue\" (id ", &format!("_queue\" ({tenant}id "))
                .replace("(row_key, use_id", "(tenant_id, row_key, use_id");
        }
    }
    ddl
}

fn alice() -> Caller {
    Caller::new("alice", Vec::<String>::new())
}

fn soft() -> ExecuteOptions {
    ExecuteOptions {
        soft_delete: json!({"deleted_at": DELETED_AT, "deleted_by": "alice"})
            .as_object()
            .cloned(),
        restore: RestoreColumns {
            clear: vec!["deleted_by".into()],
            stamp: json!({"updated_by": "alice"})
                .as_object()
                .cloned()
                .unwrap_or_default(),
        },
        now_columns: vec!["updated_at".into()],
        ..ExecuteOptions::default()
    }
}

fn delete(key: &str) -> Action {
    Action::Delete { key: key.into() }
}

fn restore(key: &str, patch: Value) -> Action {
    Action::Restore {
        key: key.into(),
        patch: patch.as_object().cloned().unwrap_or_default(),
    }
}

fn create(key: &str, parent: Option<&str>) -> Action {
    Action::Create {
        id: Some(key.into()),
        own: json!({"title": key, "parentId": parent})
            .as_object()
            .cloned()
            .unwrap_or_default(),
        params: Map::new(),
    }
}

fn operation(key: &str, name: &str) -> Action {
    Action::Operation {
        key: key.into(),
        use_id: "Nest".into(),
        operation: name.into(),
        params: json!({}),
    }
}

/// A database of a dialect.
enum Db {
    Sqlite(rusqlite::Connection),
    Postgres(tokio_postgres::Client),
}

impl Db {
    fn is_postgres(&self) -> bool {
        matches!(self, Db::Postgres(_))
    }

    /// Runs a command in a transaction of its own, committed when it
    /// applies.
    async fn run(&mut self, host: &Host<'_>, action: Action) -> Result<Executed, Error> {
        self.run_with(host, action, &soft()).await
    }

    async fn run_with(
        &mut self,
        host: &Host<'_>,
        action: Action,
        options: &ExecuteOptions,
    ) -> Result<Executed, Error> {
        let command = Command::new(alice(), 1_000_000, action);
        match self {
            Db::Sqlite(conn) => {
                let tx = conn.transaction().expect("a transaction");
                let ran = sqlite::execute(host, &tx, "Page", command, options)?;
                tx.commit().expect("the transaction commits");
                Ok(ran)
            }
            Db::Postgres(client) => {
                let tx = client.transaction().await.expect("a transaction");
                let ran = postgres::execute(host, &tx, "Page", command, options).await?;
                tx.commit().await.expect("the transaction commits");
                Ok(ran)
            }
        }
    }

    /// Runs the deadline of a row, as a worker with no claim does.
    async fn due(&mut self, host: &Host<'_>, key: &str, name: &str) -> DeadlineRun {
        self.due_of(host, "Nest", key, name).await
    }

    async fn due_of(
        &mut self,
        host: &Host<'_>,
        use_id: &str,
        key: &str,
        name: &str,
    ) -> DeadlineRun {
        let at = self
            .text(
                "SELECT CAST(at AS TEXT) FROM page_deadline_queue WHERE row_key = %1 AND name = %2",
                &[Param::text(key), Param::text(name)],
            )
            .await;
        let deadline = Deadline {
            key: key.into(),
            use_id: use_id.into(),
            name: name.into(),
            at: at[0].parse().expect("a time"),
            payload: Value::Null,
        };
        match self {
            Db::Sqlite(conn) => {
                let tx = conn.transaction().expect("a transaction");
                let ran = sqlite::run_deadline(host, &tx, "Page", &deadline, alice(), None);
                tx.commit().expect("the transaction commits");
                ran.expect("the deadline runs")
            }
            Db::Postgres(client) => {
                let tx = client.transaction().await.expect("a transaction");
                let ran = postgres::run_deadline(host, &tx, "Page", &deadline, alice(), None).await;
                tx.commit().await.expect("the transaction commits");
                ran.expect("the deadline runs")
            }
        }
    }

    /// Runs the queued change a soft delete's trigger writes.
    async fn hear_delete(&mut self, host: &Host<'_>, key: &str) -> ChangeRun {
        let change = TableChange {
            key: key.into(),
            write: "delete".into(),
            at: 1_000_000,
            before: json!({"title": key, "parent_id": null, "nest_taken_with": null}),
            after: Value::Null,
        };
        match self {
            Db::Sqlite(conn) => sqlite::run_change(host, conn, "Page", &change, alice(), None),
            Db::Postgres(client) => {
                let tx = client.transaction().await.expect("a transaction");
                let ran = postgres::run_change(host, &tx, "Page", &change, alice(), None).await;
                tx.commit().await.expect("the transaction commits");
                ran
            }
        }
        .expect("the change runs")
    }

    async fn exec(&mut self, text: &str, values: &[Param]) {
        let text = self.dialect(text);
        match self {
            Db::Sqlite(conn) => {
                conn.execute(
                    &text,
                    rusqlite::params_from_iter(common::sqlite_params(values)),
                )
                .unwrap_or_else(|error| panic!("{text}: {error}"));
            }
            Db::Postgres(client) => {
                let texts = common::pg::texts(values);
                client
                    .execute(&text, &common::pg::refs(&texts))
                    .await
                    .unwrap_or_else(|error| panic!("{text}: {error}"));
            }
        }
    }

    fn dialect(&self, text: &str) -> String {
        (1..=3).fold(text.to_owned(), |text, n| {
            text.replace(&format!("%{n}"), &p(self.is_postgres(), n))
        })
    }

    /// The first column of a read, text, a NULL as `-`.
    async fn text(&mut self, text: &str, values: &[Param]) -> Vec<String> {
        let text = self.dialect(text);
        let cells: Vec<Option<String>> = match self {
            Db::Sqlite(conn) => {
                let mut statement = conn.prepare(&text).expect("the read prepares");
                let rows = statement
                    .query_map(
                        rusqlite::params_from_iter(common::sqlite_params(values)),
                        |row| row.get(0),
                    )
                    .expect("the read runs");
                rows.collect::<Result<_, _>>().expect("the rows read")
            }
            Db::Postgres(client) => {
                let texts = common::pg::texts(values);
                client
                    .query(&text, &common::pg::refs(&texts))
                    .await
                    .unwrap_or_else(|error| panic!("{text}: {error}"))
                    .iter()
                    .map(|row| row.get(0))
                    .collect()
            }
        };
        cells
            .into_iter()
            .map(|cell| cell.unwrap_or_else(|| "-".into()))
            .collect()
    }

    async fn live(&mut self) -> Vec<String> {
        self.text(
            "SELECT id FROM page WHERE deleted_at IS NULL ORDER BY id",
            &[],
        )
        .await
    }

    async fn trash(&mut self) -> Vec<String> {
        self.text(
            "SELECT id FROM page WHERE deleted_at IS NOT NULL ORDER BY id",
            &[],
        )
        .await
    }

    async fn armed(&mut self) -> Vec<String> {
        self.text(
            "SELECT row_key || '.' || name FROM page_deadline_queue ORDER BY 1",
            &[],
        )
        .await
    }

    async fn notes(&mut self) -> Vec<String> {
        self.text(
            "SELECT page_id || '.' || name FROM page_nest_notes ORDER BY 1",
            &[],
        )
        .await
    }

    /// p1 > p2 > p4, p1 > p3, and p9 beside them, p2 with a note and a
    /// deadline that purges nothing.
    async fn seed(&mut self, host: &Host<'_>) {
        for (key, parent) in [
            ("p1", None),
            ("p2", Some("p1")),
            ("p3", Some("p1")),
            ("p4", Some("p2")),
            ("p9", None),
        ] {
            self.run(host, create(key, parent)).await.expect("created");
        }
        // A write of p2 beside its create: its version is one past the
        // others'.
        self.run(host, operation("p2", "note"))
            .await
            .expect("noted");
    }
}

/// Runs an async case on SQLite in memory and on a Postgres schema of its
/// own.
macro_rules! on_both {
    ($tenants:expr, $case:ident) => {{
        let conn = rusqlite::Connection::open_in_memory().expect("SQLite opens");
        for text in ddl(false, $tenants) {
            conn.execute_batch(&text)
                .unwrap_or_else(|error| panic!("{text}: {error}"));
        }
        $case(Db::Sqlite(conn)).await;
        let Some(url) = common::pg::dsn("skipping the Postgres case: no database") else {
            return;
        };
        common::pg::on_schema(url, |schema| async move {
            let client = schema.client().await;
            for text in ddl(true, $tenants) {
                client
                    .batch_execute(&text)
                    .await
                    .unwrap_or_else(|error| panic!("{text}: {error}"));
            }
            $case(Db::Postgres(client)).await;
        })
        .await;
    }};
}

fn code(outcome: Result<Executed, Error>) -> Code {
    match outcome {
        Err(Error::Refused(refusal)) => refusal.code,
        other => panic!("not refused: {other:?}"),
    }
}

#[tokio::test]
async fn the_walks_answer_live_or_deleted_rows_and_end_on_a_cycle() {
    async fn case(mut db: Db) {
        let (core, layout) = (core(), layout(json!({}), false));
        let plain = Host::new(&core, &layout);
        db.seed(&plain).await;
        // p3 the caller reads and may not write; p2 it does not read.
        for (key, audience) in [("p3", "read"), ("p2", "none")] {
            db.exec(
                "UPDATE page SET audience = %1 WHERE id = %2",
                &[Param::text(audience), Param::text(key)],
            )
            .await;
        }
        let postgres = db.is_postgres();
        let host = Host::new(&core, &layout)
            .with_read_filter(move |_, offset| {
                Ok((
                    vec![format!(
                        "\"page\".\"audience\" <> {}",
                        p(postgres, offset + 1)
                    )],
                    vec![json!("none")],
                ))
            })
            .with_write_filter(move |_, offset| {
                Ok((
                    vec![format!(
                        "\"page\".\"audience\" = {}",
                        p(postgres, offset + 1)
                    )],
                    vec![json!("write")],
                ))
            });
        for name in ["see", "hold"] {
            let top = db
                .run(&host, operation("p1", name))
                .await
                .expect(name)
                .result;
            assert_eq!(top["above"], json!([]));
            assert_eq!(top["below"], json!([["p2", 1], ["p3", 1], ["p4", 2]]));
            assert_eq!(top["first"], json!([[["p2", 1]], true]));
            assert_eq!(top["rest"], json!([[["p3", 1], ["p4", 2]], false]));
            assert_eq!(top["near"], json!([["p2", 1], ["p3", 1]]));
            // The filters are the answer's: p4 is under one it hides.
            assert_eq!(top["readable"], json!([["p3", 1], ["p4", 2]]));
            assert_eq!(top["writable"], json!([["p4", 2]]));
            assert_eq!(top["deleted"], json!([]));
            let leaf = db
                .run(&host, operation("p4", name))
                .await
                .expect(name)
                .result;
            assert_eq!(leaf["above"], json!([["p2", 1], ["p1", 2]]));
            assert_eq!(leaf["readableAbove"], json!([["p1", 2]]));
            assert_eq!(leaf["mine"], json!(true));
            let read = db
                .run(&host, operation("p3", name))
                .await
                .expect(name)
                .result;
            assert_eq!(read["mine"], json!(false));
        }

        // A deleted row is out of the live walk with all below it, and the
        // deleted walk finds them.
        db.run(&plain, delete("p2")).await.expect("deleted");
        for name in ["see", "hold"] {
            let top = db
                .run(&plain, operation("p1", name))
                .await
                .expect(name)
                .result;
            assert_eq!(top["below"], json!([["p3", 1]]));
            assert_eq!(top["deleted"], json!([["p2", 1], ["p4", 2]]));
            assert_eq!(top["p2Deleted"], json!(true));
        }

        // A cycle p1 > p3 > p1: below ends and never answers its row, above
        // runs to its depth.
        db.exec("UPDATE page SET parent_id = 'p3' WHERE id = 'p1'", &[])
            .await;
        for name in ["see", "hold"] {
            let top = db
                .run(&plain, operation("p1", name))
                .await
                .expect(name)
                .result;
            assert_eq!(top["below"], json!([["p3", 1]]));
            assert_eq!(
                top["above"],
                json!([
                    ["p3", 1],
                    ["p1", 2],
                    ["p3", 3],
                    ["p1", 4],
                    ["p3", 5],
                    ["p1", 6]
                ])
            );
        }
        // A cycle that does not hold the row the walk starts from is above
        // it alone; and a host that filters reads and not writes refuses to
        // guess what may be written.
        let reads = Host::new(&core, &layout).with_read_filter(|_, _| Ok(Default::default()));
        assert_eq!(
            code(db.run(&reads, operation("p1", "see")).await),
            Code::Internal
        );
    }
    on_both!(false, case);
}

#[tokio::test]
async fn a_soft_delete_stamps_every_row_and_keeps_what_a_restore_needs() {
    async fn case(mut db: Db) {
        let (core, layout) = (core(), layout(json!({}), false));
        let host = Host::new(&core, &layout);
        db.seed(&host).await;
        db.run(&host, delete("p1")).await.expect("deleted");
        assert_eq!(db.live().await, ["p9"]);
        assert_eq!(db.trash().await, ["p1", "p2", "p3", "p4"]);
        let stamps = "SELECT id || '/' || deleted_by || '/' || COALESCE(nest_taken_with, '-') || '/' || CAST(_version AS TEXT) FROM page WHERE deleted_at IS NOT NULL ORDER BY id";
        assert_eq!(
            db.text(stamps, &[]).await,
            [
                "p1/alice/-/2",
                "p2/alice/p1/3",
                "p3/alice/p1/2",
                "p4/alice/p1/2"
            ]
        );
        assert_eq!(
            db.text(
                "SELECT DISTINCT CAST(deleted_at AS TEXT) FROM page WHERE deleted_at IS NOT NULL",
                &[]
            )
            .await
            .len(),
            1
        );
        // Its sub-table rows stay, its deadlines go but for the purge.
        assert_eq!(db.notes().await, ["p2.n1"]);
        assert_eq!(db.armed().await, ["p1.purge"]);
        // The change command that finds each row gone keeps the purge.
        for key in ["p1", "p2"] {
            assert!(db.hear_delete(&host, key).await.ran());
        }
        assert_eq!(db.armed().await, ["p1.purge"]);
        assert_eq!(db.notes().await, ["p2.n1"]);

        // No write reaches a deleted row, and a create under it is refused.
        assert_eq!(code(db.run(&host, delete("p2")).await), Code::NotFound);
        assert_eq!(
            code(db.run(&host, create("p5", Some("p2"))).await),
            Code::Conflict
        );
        assert_eq!(
            code(db.run(&host, restore("p9", json!({}))).await),
            Code::NotFound
        );

        // A restore brings back what the delete took and clears the purge,
        // and stamps an update on the row its patch changes alone.
        db.run(&host, restore("p1", json!({"title": "Again"})))
            .await
            .expect("restored");
        assert_eq!(db.live().await, ["p1", "p2", "p3", "p4", "p9"]);
        assert_eq!(db.armed().await, Vec::<String>::new());
        let rows = "SELECT id || '/' || title || '/' || COALESCE(deleted_by, '-') || '/' || COALESCE(updated_by, '-') || '/' || COALESCE(nest_taken_with, '-') || '/' || CAST(_version AS TEXT) FROM page WHERE id < 'p4' ORDER BY id";
        assert_eq!(
            db.text(rows, &[]).await,
            ["p1/Again/-/alice/-/3", "p2/p2/-/-/-/4", "p3/p3/-/-/-/3"]
        );
        assert_eq!(
            db.text(
                "SELECT id FROM page WHERE updated_at IS NOT NULL ORDER BY id",
                &[]
            )
            .await,
            ["p1", "p2"]
        );
        assert_eq!(db.notes().await, ["p2.n1"]);
    }
    on_both!(false, case);
}

#[tokio::test]
async fn a_write_that_expects_another_version_is_refused() {
    async fn case(mut db: Db) {
        let (core, layout) = (core(), layout(json!({}), false));
        let host = Host::new(&core, &layout);
        db.seed(&host).await;
        let at = |version| ExecuteOptions {
            expected_version: Some(version),
            ..soft()
        };
        // p2 is at version 2: its note moved it. The delete reads p4 too,
        // at another version, which the caller said nothing of.
        for (action, stale) in [(delete("p2"), 1), (restore("p2", json!({})), 2)] {
            match db.run_with(&host, action.clone(), &at(stale)).await {
                Err(Error::Refused(refusal)) => {
                    assert_eq!(refusal.code, Code::Conflict);
                    assert_eq!(refusal.class, VERSION_CONFLICT);
                }
                other => panic!("not refused: {other:?}"),
            }
            db.run_with(&host, action, &at(stale + 1))
                .await
                .expect("at the version expected");
        }
        assert_eq!(db.trash().await, Vec::<String>::new());
    }
    on_both!(false, case);
}

#[tokio::test]
async fn a_restore_leaves_what_went_before_it() {
    async fn case(mut db: Db) {
        let (core, layout) = (core(), layout(json!({}), false));
        let host = Host::new(&core, &layout);
        db.seed(&host).await;
        db.run(&host, delete("p4")).await.expect("deleted");
        db.run(&host, delete("p1")).await.expect("deleted");
        db.run(&host, restore("p1", json!({})))
            .await
            .expect("restored");
        assert_eq!(db.trash().await, ["p4"]);
        assert_eq!(db.armed().await, ["p4.purge"]);
        // A restore that patches nothing is no update of the row: the one
        // stamp is that of p2's own write.
        assert_eq!(
            db.text(
                "SELECT id FROM page WHERE updated_at IS NOT NULL ORDER BY id",
                &[]
            )
            .await,
            ["p2"]
        );
    }
    on_both!(false, case);
}

#[tokio::test]
async fn the_deadline_purges_the_deleted_rows_for_good_a_bound_at_a_time() {
    async fn case(mut db: Db) {
        let core = core();
        let whole = layout(json!({}), false);
        let host = Host::new(&core, &whole);
        db.seed(&host).await;
        db.run(&host, delete("p1")).await.expect("deleted");
        assert!(db.due(&host, "p1", "purge").await.ran());
        assert_eq!(db.trash().await, Vec::<String>::new());
        assert_eq!(db.live().await, ["p9"]);
        assert_eq!(db.notes().await, Vec::<String>::new());
        assert_eq!(db.armed().await, Vec::<String>::new());

        // Past its bound, the row and its deadline stay for the next.
        let some = layout(json!({"atOnce": 1}), false);
        let host = Host::new(&core, &some);
        for (key, parent) in [("p1", None), ("p2", Some("p1")), ("p3", Some("p2"))] {
            db.run(&host, create(key, parent)).await.expect("created");
        }
        db.run(&host, delete("p1")).await.expect("deleted");
        for left in [vec!["p1", "p2"], vec![]] {
            assert!(db.due(&host, "p1", "purge").await.ran());
            assert_eq!(db.trash().await, left);
        }
        assert_eq!(db.armed().await, Vec::<String>::new());

        // One armed on a row that is live again writes nothing, and its
        // message is spent.
        db.run(&host, delete("p9")).await.expect("deleted");
        db.exec("UPDATE page SET deleted_at = NULL WHERE id = 'p9'", &[])
            .await;
        db.due(&host, "p9", "purge").await;
        assert_eq!(db.live().await, ["p9"]);
        assert_eq!(db.armed().await, Vec::<String>::new());
    }
    on_both!(false, case);
}

#[tokio::test]
async fn a_thousand_rows_are_deleted_restored_and_purged_in_one_command() {
    async fn case(mut db: Db) {
        let (core, layout) = (core(), layout(json!({"page": 500}), false));
        let host = Host::new(&core, &layout);
        db.run(&host, create("top", None)).await.expect("created");
        // Four levels, each row under the one a fourth of its number.
        for n in 1..1000 {
            let parent = if n < 10 {
                "top".to_owned()
            } else {
                format!("n{:04}", n / 10)
            };
            db.exec(
                "INSERT INTO page (id, title, parent_id) VALUES (%1, 'n', %2)",
                &[Param::text(format!("n{n:04}")), Param::text(parent)],
            )
            .await;
        }
        let started = std::time::Instant::now();
        db.run(&host, delete("top")).await.expect("deleted");
        println!(
            "postgres={} delete {:?}",
            db.is_postgres(),
            started.elapsed()
        );
        assert_eq!(db.trash().await.len(), 1000);
        db.run(&host, restore("top", json!({})))
            .await
            .expect("restored");
        println!(
            "postgres={} restore {:?}",
            db.is_postgres(),
            started.elapsed()
        );
        assert_eq!(db.live().await.len(), 1000);
        db.run(&host, delete("top")).await.expect("deleted");
        assert!(db.due(&host, "top", "purge").await.ran());
        println!(
            "postgres={} purge {:?}",
            db.is_postgres(),
            started.elapsed()
        );
        assert_eq!(db.live().await.len() + db.trash().await.len(), 0);
    }
    on_both!(false, case);
}

#[tokio::test]
async fn another_tenants_rows_are_never_walked_restored_or_purged() {
    async fn case(mut db: Db) {
        let (core, layout) = (core(), layout(json!({}), true));
        let (a, b) = (
            Host::new(&core, &layout).with_tenant(TENANT_A),
            Host::new(&core, &layout).with_tenant(TENANT_B),
        );
        // The same keys in both tenants, and a row of b under a's p2 key
        // that a has no row of.
        for host in [&a, &b] {
            for (key, parent) in [("p1", None), ("p2", Some("p1"))] {
                db.run(host, create(key, parent)).await.expect("created");
            }
        }
        db.run(&b, create("only-b", Some("p2")))
            .await
            .expect("created");
        for name in ["see", "hold"] {
            let top = db.run(&a, operation("p1", name)).await.expect(name).result;
            assert_eq!(top["below"], json!([["p2", 1]]));
            let top = db.run(&b, operation("p1", name)).await.expect(name).result;
            assert_eq!(top["below"], json!([["p2", 1], ["only-b", 2]]));
            let leaf = db
                .run(&b, operation("only-b", name))
                .await
                .expect(name)
                .result;
            assert_eq!(leaf["above"], json!([["p2", 1], ["p1", 2]]));
        }
        assert_eq!(code(db.run(&a, delete("only-b")).await), Code::NotFound);
        let state = "SELECT SUBSTR(CAST(tenant_id AS TEXT), 1, 1) || '/' || id || CASE WHEN deleted_at IS NULL THEN '' ELSE ' deleted' END FROM page ORDER BY 1";
        db.run(&b, delete("p1")).await.expect("deleted");
        assert_eq!(
            db.text(state, &[]).await,
            [
                "a/p1",
                "a/p2",
                "b/only-b deleted",
                "b/p1 deleted",
                "b/p2 deleted"
            ]
        );
        assert_eq!(
            code(db.run(&a, restore("p1", json!({}))).await),
            Code::NotFound
        );
        db.run(&a, delete("p2")).await.expect("deleted");
        db.run(&b, restore("p1", json!({})))
            .await
            .expect("restored");
        assert_eq!(
            db.text(state, &[]).await,
            ["a/p1", "a/p2 deleted", "b/only-b", "b/p1", "b/p2"]
        );
        // The one purge of a p2 left is a's: b's went with its restore.
        db.run(&b, delete("only-b")).await.expect("deleted");
        assert!(db.due(&a, "p2", "purge").await.ran());
        assert_eq!(
            db.text(state, &[]).await,
            ["a/p1", "b/only-b deleted", "b/p1", "b/p2"]
        );
    }
    on_both!(true, case);
}

/// Two connections on Postgres whose commands wait for one lock: `first`
/// holds its transaction open until `second` is waiting.
async fn race(first: Action, second: Action) -> (Vec<String>, Vec<String>, Option<Code>) {
    race_over(core(), layout(json!({}), false), seeded, first, second).await
}

type Seeding<'a> = std::pin::Pin<Box<dyn std::future::Future<Output = ()> + Send + 'a>>;

fn seeded<'a>(host: &'a Host<'a>, db: &'a mut Db) -> Seeding<'a> {
    Box::pin(db.seed(host))
}

async fn race_over(
    core: Core,
    layout: Layout,
    seed: for<'a> fn(&'a Host<'a>, &'a mut Db) -> Seeding<'a>,
    first: Action,
    second: Action,
) -> (Vec<String>, Vec<String>, Option<Code>) {
    let (send, receive) = tokio::sync::oneshot::channel();
    let Some(url) = common::pg::dsn("skipping the race: no database") else {
        return Default::default();
    };
    common::pg::on_schema(url, |schema| async move {
        let mut one = schema.client().await;
        for text in ddl(true, false) {
            one.batch_execute(&text).await.expect("the tables");
        }
        let (core, layout) = (std::sync::Arc::new(core), std::sync::Arc::new(layout));
        let mut db = Db::Postgres(schema.client().await);
        seed(&Host::new(&core, &layout), &mut db).await;
        let tx = one.transaction().await.expect("a transaction");
        let host = Host::new(&core, &layout);
        let command = Command::new(alice(), 1_000_000, first);
        postgres::execute(&host, &tx, "Page", command, &soft())
            .await
            .expect("the first applies");
        let waiting = tokio::spawn({
            let (core, layout) = (core.clone(), layout.clone());
            async move {
                let outcome = db.run(&Host::new(&core, &layout), second).await;
                (db, outcome)
            }
        });
        tokio::time::sleep(std::time::Duration::from_millis(300)).await;
        assert!(!waiting.is_finished(), "the second waits for the lock");
        tx.commit().await.expect("the first commits");
        let (mut db, outcome) = waiting.await.expect("the second runs");
        let refused = match outcome {
            Ok(_) => None,
            Err(Error::Refused(refusal)) => Some(refusal.code),
            Err(other) => panic!("{other}"),
        };
        let _ = send.send((db.live().await, db.trash().await, refused));
    })
    .await;
    receive.await.expect("the race's outcome")
}

#[tokio::test]
async fn a_create_and_a_delete_above_it_leave_no_live_row_under_a_deleted_one() {
    if common::pg::dsn("skipping the race: no database").is_none() {
        return;
    }
    // The create first: the delete, whose walk began before, takes it.
    let (live, trash, refused) = race(create("p5", Some("p4")), delete("p1")).await;
    assert_eq!((live, refused), (vec!["p9".to_owned()], None));
    assert_eq!(trash, ["p1", "p2", "p3", "p4", "p5"]);
    // The delete first: the create finds its parent gone.
    let (live, trash, refused) = race(delete("p1"), create("p5", Some("p4"))).await;
    assert_eq!(
        (live, refused),
        (vec!["p9".to_owned()], Some(Code::Conflict))
    );
    assert_eq!(trash, ["p1", "p2", "p3", "p4"]);
}

#[tokio::test]
async fn two_deletes_of_one_tree_at_once_delete_each_row_once() {
    if common::pg::dsn("skipping the race: no database").is_none() {
        return;
    }
    // The inner first: the outer takes what is left, the inner's marks kept.
    let (live, trash, refused) = race(delete("p2"), delete("p1")).await;
    assert_eq!((live, refused), (vec!["p9".to_owned()], None));
    assert_eq!(trash, ["p1", "p2", "p3", "p4"]);
    // The outer first: the inner finds its row gone.
    let (_, trash, refused) = race(delete("p1"), delete("p2")).await;
    assert_eq!(refused, Some(Code::NotFound));
    assert_eq!(trash, ["p1", "p2", "p3", "p4"]);
}

// The same tables under the real behavior; last, for on_both.
#[path = "common/tree_pages.rs"]
mod tree_pages;
