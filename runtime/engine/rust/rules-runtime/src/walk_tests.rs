//! A delete, a restore and a purge of more than one row in runtime mode
//! (#1360), and the walks they read, through the handler and the store on a
//! real database of each dialect. A toy behavior keeps `Page`'s rows in a
//! tree by their own `parentId`, as the reference host's tests do
//! (`rules-testkit/tests/soft_deletes.rs`), so the tables and the record are
//! written by hand as a publish leaves them: the compiler lays out no
//! behavior it does not register. The Postgres cases are skipped, saying so,
//! without `SUPERSCHEMATIC_RULES_TEST_DATABASE_URL`.

// A case tells one tree's story on both databases; an assertion of it counts
// as a branch.
#![allow(clippy::cognitive_complexity)]

use std::collections::BTreeMap;

use serde_json::{json, Map, Value};
use superschematic_rules::{
    Along, AlongOf, AlongRow, Behavior, Change, ConfigError, ConfigTarget, Cursor, Cx, Declaration,
    Hook, KeyedRow, Row, SubRow, TableDecl, Walk,
};
use superschematic_rules_handler::values::base62;
use superschematic_rules_handler::{serve, Context, StoreAnswer, StoreRead};

use super::*;

const DAY: i64 = 86_400_000;

/// Nest: a delete marks every row it takes along with the key of the row the
/// caller deleted and arms what purges that one; a restore brings back the
/// rows so marked; a purge takes what is below. A page of a walk is
/// `config.page` rows.
struct Nest;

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
            .computed("noteKeys")
            .sub_table(TableDecl::new("notes", "name", ["body"]))
            .arms_deadlines()
            .hears_changes()
            .purges("purge")
            .operation("note", true)
            .operation("see", false)
    }

    fn read_fields(
        &self,
        _: &Value,
        _: &Row,
        tables: &BTreeMap<String, Vec<SubRow>>,
    ) -> Map<String, Value> {
        let keys: Vec<_> = tables["notes"].iter().map(|row| &row.key).collect();
        Map::from_iter([("noteKeys".into(), json!(keys))])
    }

    fn parse_config(&self, raw: &Value, _: &ConfigTarget<'_>) -> Result<Value, ConfigError> {
        Ok(raw.clone())
    }

    fn initialize(&self, cx: &Cx<'_, Value>, _: &Value) -> Hook<()> {
        if let Some(parent) = cx.own().get("parentId").and_then(Value::as_str) {
            if cx.read_row("Page", parent)?.is_none() {
                return Err(Refusal::new(Code::Conflict, "the parent is gone").into());
            }
        }
        Ok(())
    }

    fn along(&self, cx: &Cx<'_, Value>, what: AlongOf) -> Hook<Along> {
        cx.lock("Nest")?;
        let key = cx.key().unwrap_or_default();
        let rows = match what {
            AlongOf::Delete => below(cx, Walk::default())?
                .into_iter()
                .map(|row| AlongRow::new(row.key, row.row).with("takenWith", key))
                .collect(),
            AlongOf::Restore => below(cx, Walk::deleted())?
                .into_iter()
                .filter(|row| row.row.owned("Nest", "takenWith") == Some(&json!(key)))
                .map(|row| AlongRow::new(row.key, row.row).with("takenWith", Value::Null))
                .collect(),
            AlongOf::Purge => below(cx, Walk::deleted())?
                .into_iter()
                .map(|row| AlongRow::new(row.key, row.row))
                .collect(),
            _ => Vec::new(),
        };
        Ok(Along {
            rows,
            ..Along::default()
        })
    }

    fn operation(&self, cx: &Cx<'_, Value>, name: &str, _: &Value) -> Hook<Value> {
        let key = cx.key().unwrap_or_default();
        if name == "note" {
            cx.insert_row("notes", "n1", Map::new())?;
            return Ok(Value::Null);
        }
        let keys = |rows: &[KeyedRow]| {
            rows.iter()
                .map(|row| json!([row.row.own.get("title"), row.depth]))
                .collect::<Vec<_>>()
        };
        let walk =
            |after, limit, walk| cx.read_below("Page", "parentId", key, 64, limit, after, walk);
        let first = walk(None, 1, Walk::default())?;
        let after = first
            .rows
            .first()
            .map(|row| Cursor::new(row.depth.unwrap_or_default(), &row.key));
        let rest = walk(after, 100, Walk::default())?;
        Ok(json!({
            "above": keys(&cx.read_above("Page", "parentId", key, 6, false)?.rows),
            "readableAbove": keys(&cx.read_above("Page", "parentId", key, 6, true)?.rows),
            "first": [keys(&first.rows), first.more],
            "rest": [keys(&rest.rows), rest.more],
            "readable": keys(&walk(None, 100, Walk::readable())?.rows),
            "writable": keys(&walk(None, 100, Walk::writable())?.rows),
            "deleted": keys(&walk(None, 100, Walk::deleted())?.rows),
            "mine": cx.row_of_to_write("Page", key)?.is_some(),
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

/// Nest as its declaration file would say it.
fn declarations() -> Declarations {
    let nest = json!({
        "name": "Nest", "description": "A tree of rows.",
        "fields": [{"name": "takenWith", "type": "string", "optional": true}, {"name": "noteKeys"}],
        "tables": [{"name": "notes", "key": "name", "fields": [
            {"name": "name", "type": "string"}, {"name": "body", "type": "string", "optional": true}]}],
        "operations": [
            {"name": "note", "writes": true, "paramsSchema": {"type": "object"}},
            {"name": "see", "paramsSchema": {"type": "object"}}
        ],
        "armsDeadlines": true, "hearsChanges": true
    });
    Declarations::from_files([nest.to_string().as_str()]).expect("the declaration reads")
}

const UUID: &str = "Identity.UUID";
const TIME: &str = "Temporal.DateTime";

/// The own fields of `Page` beside its key, with their columns and types;
/// `[]` after a type for a list. The audience's are the ones the loader
/// adds.
const COLUMNS: [(&str, &str, &str); 16] = [
    ("title", "title", "string"),
    ("parentId", "parent_id", UUID),
    ("createdBy", "created_by", UUID),
    ("deletedAt", "deleted_at", TIME),
    ("deletedBy", "deleted_by", UUID),
    ("audience", "audience", "string"),
    ("audienceNamed", "audience_named", "Identity.UUID[]"),
    ("agentAccess", "agent_access", "string"),
    ("effectiveAudience", "effective_audience", "Identity.UUID[]"),
    ("effectiveAgents", "effective_agents", "string"),
    ("audienceEveryone", "audience_everyone", "string"),
    ("audienceEdit", "audience_edit", "Identity.UUID[]"),
    ("effectiveEdit", "effective_edit", "Identity.UUID[]"),
    ("rank", "rank", "Generic.Int64"),
    ("note", "note", "string"),
    ("slug", "slug", "string"),
];

fn record(page: u64) -> Record {
    let field = |name: &str, of: &str| json!({"name": name, "typeRef": {"name": of}});
    let config = json!({"page": page});
    let mut document = json!({
        "name": "pages-db", "kind": "DB",
        "scalars": {
            "Generic.Int64": {"name": "Generic.Int64", "languagePrimitive": "number", "typeMappings": {"sql": "BIGINT"}},
            UUID: {"name": UUID, "languagePrimitive": "string", "typeMappings": {"sql": "UUID"}},
            TIME: {"name": TIME, "languagePrimitive": "string", "typeMappings": {"sql": "TIMESTAMPTZ"}}
        },
        "types": {"Page": {"name": "Page", "role": "DBTable",
            "behaviors": [{"name": "Nest", "implements": true, "config": config}],
            "audience": {"owner": "createdBy", "levels": ["read", "edit"], "default": "everyone"},
            "fields": [
                {"name": "id", "typeRef": {"name": UUID}, "required": true, "key": true, "autoGenerated": true},
                field("title", "string"),
                {"name": "parent", "typeRef": {"name": "Page"}, "relation": {"type": "Page"}},
                field("createdBy", UUID), field("deletedAt", TIME), field("deletedBy", UUID),
                field("rank", "Generic.Int64"), field("note", "string"),
                {"name": "slug", "typeRef": {"name": "string"}, "unique": true}
            ]}}
    });
    // The words of the audience are the loader's to add.
    document["types"]["Page"]["description"] = json!("A page.");
    let column = |field: &str, column: &str, of: &str| {
        let list = of.ends_with("[]");
        let mut out = json!({"field": field, "column": column, "type": of.trim_end_matches("[]")});
        if list {
            out["list"] = json!(true);
        }
        out
    };
    let own: Vec<Value> = COLUMNS
        .iter()
        .map(|(field, name, of)| column(field, name, of))
        .collect();
    let queue = |name: &str, table: &str, columns: &[&str]| {
        let mut out = json!({"queue": name, "table": table});
        for column in columns {
            let member = match *column {
                "row_key" => "rowKey",
                "use_id" => "use",
                other => other,
            };
            out[member] = json!(column);
        }
        out
    };
    let layout = json!({"database": "pages-db", "types": {"Page": {
        "type": "Page", "table": "page",
        "key": column("id", "id", UUID),
        "version": "_version",
        "live": {"column": "deleted_at"},
        "own": own,
        "uses": [{
            "id": "Nest", "behavior": "Nest", "member": "nest",
            "fields": [{"name": "takenWith", "field": "nestTakenWith", "column": "nest_taken_with", "type": "string"}],
            "operations": [{"name": "note", "writes": true}, {"name": "see", "writes": false}],
            "tables": [{"name": "notes", "table": "page_nest_notes", "row": "page_id",
                "key": {"name": "name", "field": "name", "column": "name", "type": "string"},
                "fields": [{"name": "body", "field": "body", "column": "body", "type": "string"}]}]
        }],
        "deadlines": queue("PageDeadline", "page_deadline_queue", &["row_key", "use_id", "name", "at", "payload"]),
        "changes": queue("PageChange", "page_change_queue", &["row_key", "write", "at", "before", "after"]),
        "spec": {"name": "Page", "fields": [
            {"name": "title", "type": "string"}, {"name": "parentId", "type": UUID}],
            "uses": [{"behavior": "Nest", "config": config}]}
    }}});
    Record {
        service: "pages-db".into(),
        model_hash: "m1".into(),
        documents: vec![document],
        layout: serde_json::from_value(layout).expect("the layout reads"),
        versions: BTreeMap::from([("Page".to_owned(), 1)]),
    }
}

/// The tables a publish of the record would leave: the page's, its
/// sub-table, its queues, the trigger that hears a soft delete and a restore
/// (each an `update`, as sqlgen's does), and the runner's state.
fn ddl(postgres: bool) -> Vec<String> {
    let (uuid, uuids, time, json_type, now, message) = if postgres {
        (
            "UUID",
            "UUID[]",
            "TIMESTAMPTZ",
            "JSONB",
            "now()",
            "UUID DEFAULT gen_random_uuid()",
        )
    } else {
        (
            "TEXT",
            "TEXT",
            "TEXT",
            "TEXT",
            "(strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))",
            "TEXT DEFAULT (lower(hex(randomblob(16))))",
        )
    };
    let own: Vec<String> = COLUMNS
        .iter()
        .map(|(_, column, of)| {
            let of = match *of {
                UUID => uuid,
                TIME => time,
                "Identity.UUID[]" => uuids,
                "Generic.Int64" => "BIGINT",
                _ => "TEXT",
            };
            format!("\"{column}\" {of}")
        })
        .collect();
    let queue = |table: &str, columns: &str| {
        format!(
            "CREATE TABLE \"{table}\" (id {message} NOT NULL PRIMARY KEY, row_key {uuid} NOT NULL, {columns}, state TEXT DEFAULT 'ready' NOT NULL, attempts INTEGER DEFAULT 0 NOT NULL, due_at {time} DEFAULT {now} NOT NULL, claim_expires_at {time}, claim_token {uuid}, last_error TEXT, created_at {time} DEFAULT {now} NOT NULL, updated_at {time} DEFAULT {now} NOT NULL)"
        )
    };
    let mut ddl = vec![
        format!(
            "CREATE TABLE page (id {uuid} NOT NULL PRIMARY KEY, {}, nest_taken_with TEXT, _version BIGINT DEFAULT 1 NOT NULL)",
            own.join(", ")
        ),
        format!("CREATE TABLE page_nest_notes (page_id {uuid} NOT NULL, name TEXT NOT NULL, body TEXT, PRIMARY KEY (page_id, name))"),
        queue(
            "page_deadline_queue",
            &format!("use_id TEXT NOT NULL, name TEXT NOT NULL, at BIGINT NOT NULL, payload {json_type}"),
        ),
        "CREATE UNIQUE INDEX page_deadline_live ON page_deadline_queue (row_key, use_id, name) WHERE state IN ('ready', 'claimed')".to_owned(),
        queue(
            "page_change_queue",
            &format!("\"write\" TEXT NOT NULL, at BIGINT NOT NULL, \"before\" {json_type}, \"after\" {json_type}"),
        ),
        "CREATE TABLE superschematic_schema_state (service TEXT PRIMARY KEY, model_hash TEXT NOT NULL, plan_hash TEXT NOT NULL DEFAULT '')".to_owned(),
        format!("CREATE TABLE IF NOT EXISTS {RECORD_TABLE} (service TEXT PRIMARY KEY, model_hash TEXT NOT NULL, documents TEXT NOT NULL, layout TEXT NOT NULL, versions TEXT NOT NULL)"),
    ];
    if postgres {
        ddl.push("CREATE FUNCTION page_changes() RETURNS trigger AS $$ BEGIN IF (OLD.deleted_at IS NULL) <> (NEW.deleted_at IS NULL) THEN INSERT INTO page_change_queue (row_key, \"write\", at, \"before\", \"after\") VALUES (NEW.id, 'update', 1, jsonb_build_object('title', OLD.title), jsonb_build_object('title', NEW.title)); END IF; RETURN NULL; END; $$ LANGUAGE plpgsql".to_owned());
        ddl.push("CREATE TRIGGER trg_page_changes AFTER UPDATE ON page FOR EACH ROW EXECUTE FUNCTION page_changes()".to_owned());
    } else {
        ddl.push("CREATE TRIGGER trg_page_changes AFTER UPDATE ON page FOR EACH ROW WHEN (OLD.deleted_at IS NULL) <> (NEW.deleted_at IS NULL) BEGIN INSERT INTO page_change_queue (row_key, \"write\", at, \"before\", \"after\") VALUES (NEW.id, 'update', 1, json_object('title', OLD.title), json_object('title', NEW.title)); END".to_owned());
    }
    ddl
}

/// A page's key by its number, in its wire form, in the order of the
/// numbers.
fn id(n: u128) -> String {
    base62((0x4000_u128 << 64) | (0x8000_u128 << 48) | n)
}

/// A page's key as its column's text holds it.
fn column(n: u128) -> String {
    uuid::Uuid::from_u128((0x4000_u128 << 64) | (0x8000_u128 << 48) | n).to_string()
}

fn alice() -> Caller {
    Caller::new(id(0xa), Vec::<String>::new())
}

fn bob() -> Caller {
    Caller::new(id(0xb), Vec::<String>::new())
}

/// The host over a database the record's tables are written to, whose clock
/// the case moves.
struct Pages {
    runtime: Runtime,
    clock: Arc<std::sync::atomic::AtomicI64>,
}

impl Pages {
    fn over(runtime: Runtime, page: u64) -> Pages {
        let clock = Arc::new(std::sync::atomic::AtomicI64::new(1_000_000));
        let read = clock.clone();
        let mut runtime =
            runtime.with_clock(move || read.load(std::sync::atomic::Ordering::SeqCst));
        runtime.core = Arc::new(Core::new().with(Nest));
        runtime.declarations = Arc::new(declarations());
        runtime.store.core = runtime.core.clone();
        runtime.store.declarations = runtime.declarations.clone();
        let mut pages = Pages { runtime, clock };
        for text in ddl(pages.postgres()) {
            pages.exec(&text, &[]);
        }
        let record = record(page);
        let text = |value: Value| Value::String(value.to_string());
        pages.exec(
            "INSERT INTO superschematic_schema_state (service, model_hash) VALUES (%1, %2)",
            &[json!(record.service), json!(record.model_hash)],
        );
        pages.exec(
            &format!("INSERT INTO {RECORD_TABLE} (service, model_hash, documents, layout, versions) VALUES (%1, %2, %3, %4, %5)"),
            &[
                json!(record.service),
                json!(record.model_hash),
                text(json!(record.documents)),
                text(json!(record.layout)),
                text(json!(record.versions)),
            ],
        );
        pages
    }

    fn postgres(&self) -> bool {
        self.runtime.dialect() == Dialect::Postgres
    }

    fn dialect(&self, text: &str) -> String {
        (1..=5).fold(text.to_owned(), |text, n| {
            text.replace(
                &format!("%{n}"),
                &db::placeholder(self.runtime.dialect(), n),
            )
        })
    }

    fn exec(&mut self, text: &str, params: &[Value]) {
        let text = self.dialect(text);
        self.runtime
            .store
            .db
            .execute(&text, params)
            .unwrap_or_else(|error| panic!("{text}: {error:?}"));
    }

    /// The first column of a read, as text.
    fn text(&mut self, text: &str) -> Vec<String> {
        self.runtime
            .store
            .db
            .query(text, &[])
            .unwrap_or_else(|error| panic!("{text}: {error:?}"))
            .iter()
            .map(|row| match row.values().next() {
                Some(Value::String(text)) => text.clone(),
                other => other.unwrap_or(&Value::Null).to_string(),
            })
            .collect()
    }

    fn ask(&mut self, caller: &Caller, request: Value) -> Result<Value, Refusal> {
        self.runtime.answer(caller, &request)
    }

    fn ok(&mut self, request: Value) -> Value {
        self.ask(&alice(), request.clone())
            .unwrap_or_else(|refusal| panic!("{request}: {refusal:?}"))
    }

    fn create(&mut self, n: u128, parent: Option<u128>) -> Result<Value, Refusal> {
        self.ask(
            &alice(),
            json!({"kind": "create", "type": "Page", "data": {
                "id": id(n), "title": format!("p{n}"), "parentId": parent.map(id)}}),
        )
    }

    fn write(&mut self, kind: &str, n: u128) -> Value {
        self.ok(json!({"kind": kind, "type": "Page", "id": id(n)}))
    }

    fn see(&mut self, caller: &Caller, n: u128) -> Value {
        self.ask(
            caller,
            json!({"kind": "operation", "type": "Page", "id": id(n), "use": "Nest",
                "operation": "see", "params": {}}),
        )
        .expect("seen")
    }

    fn live(&mut self) -> Vec<String> {
        self.text("SELECT title FROM page WHERE deleted_at IS NULL ORDER BY title")
    }

    fn trash(&mut self) -> Vec<String> {
        self.text("SELECT title FROM page WHERE deleted_at IS NOT NULL ORDER BY title")
    }

    fn armed(&mut self) -> Vec<String> {
        self.text("SELECT page.title AS t FROM page_deadline_queue JOIN page ON page.id = row_key WHERE state = 'ready' ORDER BY 1")
    }

    fn notes(&mut self) -> usize {
        self.text("SELECT name FROM page_nest_notes").len()
    }

    /// The titles a list of the caller's answers, in its order.
    fn listed(&mut self, caller: &Caller, more: Value) -> Vec<String> {
        let mut request = json!({"kind": "list", "type": "Page"});
        for (member, value) in more.as_object().expect("members") {
            request[member] = value.clone();
        }
        let page = self.ask(caller, request).expect("listed");
        page["items"]
            .as_array()
            .expect("items")
            .iter()
            .map(|item| item["title"].as_str().expect("a title").to_owned())
            .collect()
    }

    /// p1 > p2 > p4, p1 > p3, and p9 beside them, p2 with a note.
    fn seed(&mut self) {
        for (n, parent) in [
            (1, None),
            (2, Some(1)),
            (3, Some(1)),
            (4, Some(2)),
            (9, None),
        ] {
            self.create(n, parent).expect("created");
        }
        self.ok(
            json!({"kind": "operation", "type": "Page", "id": id(2), "use": "Nest",
            "operation": "note", "params": {}}),
        );
    }

    /// Whom a page is resolved to be shared with, as its table's triggers
    /// would write it.
    fn share(&mut self, n: u128, read: Option<&[u128]>, edit: Option<&[u128]>, agents: &str) {
        let postgres = self.postgres();
        let list = |ids: Option<&[u128]>| match ids {
            None => "NULL".to_owned(),
            Some(ids) => {
                let ids: Vec<String> = ids.iter().map(|n| column(*n)).collect();
                if postgres {
                    format!("'{{{}}}'::uuid[]", ids.join(","))
                } else {
                    format!("'{}'", json!(ids))
                }
            }
        };
        let text = format!(
            "UPDATE page SET effective_audience = {}, effective_edit = {}, effective_agents = '{agents}' WHERE id = '{}'",
            list(read),
            list(edit),
            column(n)
        );
        self.exec(&text, &[]);
    }
}

/// Runs a case on SQLite in memory and on a Postgres database of its own.
fn on_both(name: &str, page: u64, case: fn(&mut Pages)) {
    let runtime = Runtime::open(":memory:").expect("SQLite opens");
    case(&mut Pages::over(runtime, page));
    #[cfg(not(feature = "postgres"))]
    println!("{name} runs on SQLite alone without the postgres feature");
    #[cfg(feature = "postgres")]
    {
        let Ok(admin) = std::env::var("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL") else {
            println!("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run {name} on Postgres");
            return;
        };
        let database = format!("rules_runtime_walk_{name}_{}", std::process::id());
        let drop = format!("DROP DATABASE IF EXISTS {database} WITH (FORCE)");
        let mut server = conn::PgConn::open(&admin).expect("the test server");
        let mut run = |text: &str| {
            server
                .client()
                .batch_execute(text)
                .unwrap_or_else(|error| panic!("{text}: {error}"));
        };
        run(&drop);
        run(&format!("CREATE DATABASE {database}"));
        let (base, query) = admin.split_once('?').unwrap_or((&admin, ""));
        let at = base.rfind('/').expect("a path");
        let url = format!("{}/{database}?{query}", &base[..at]);
        let ran = std::panic::catch_unwind(|| {
            let runtime = Runtime::postgres(&url).expect("the database opens");
            case(&mut Pages::over(runtime, page));
        });
        run(&drop);
        if let Err(panic) = ran {
            std::panic::resume_unwind(panic);
        }
    }
}

#[test]
fn the_walks_answer_live_or_deleted_rows_and_end_on_a_cycle() {
    on_both("walks", 2, |pages| {
        pages.seed();
        let top = pages.see(&alice(), 1);
        assert_eq!(top["above"], json!([]));
        assert_eq!(top["first"], json!([[["p2", 1]], true]));
        assert_eq!(top["rest"], json!([[["p3", 1], ["p4", 2]], false]));
        assert_eq!(
            pages.see(&alice(), 4)["above"],
            json!([["p2", 1], ["p1", 2]])
        );

        // bob reads p3 and may not write it, and does not read p2: p4, under
        // the one it does not read, is its to read and to write.
        pages.share(2, Some(&[0xa]), Some(&[0xa]), "followRole");
        pages.share(3, None, Some(&[0xa]), "followRole");
        let top = pages.see(&bob(), 1);
        assert_eq!(top["readable"], json!([["p3", 1], ["p4", 2]]));
        assert_eq!(top["writable"], json!([["p4", 2]]));
        assert_eq!(top["rest"], json!([[["p3", 1], ["p4", 2]], false]));
        let leaf = pages.see(&bob(), 4);
        assert_eq!(leaf["above"], json!([["p2", 1], ["p1", 2]]));
        assert_eq!(leaf["readableAbove"], json!([["p1", 2]]));
        assert_eq!(leaf["mine"], json!(true));
        assert_eq!(pages.see(&bob(), 3)["mine"], json!(false));
        let refused = pages
            .ask(
                &bob(),
                json!({"kind": "delete", "type": "Page", "id": id(3)}),
            )
            .expect_err("bob may not write it");
        assert_eq!(refused.code, Code::Forbidden);
        for n in [2, 3] {
            pages.share(n, None, None, "followRole");
        }

        pages.write("delete", 2);
        let top = pages.see(&alice(), 1);
        assert_eq!(top["readable"], json!([["p3", 1]]));
        assert_eq!(top["deleted"], json!([["p2", 1], ["p4", 2]]));

        // A cycle p1 > p3 > p1.
        let cycle = format!(
            "UPDATE page SET parent_id = '{}' WHERE id = '{}'",
            column(3),
            column(1)
        );
        pages.exec(&cycle, &[]);
        let top = pages.see(&alice(), 1);
        assert_eq!(top["readable"], json!([["p3", 1]]));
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
    });
}

#[test]
fn a_delete_takes_its_rows_and_a_restore_brings_them_back() {
    on_both("restore", 2, |pages| {
        pages.seed();
        let deleted = pages.write("delete", 1);
        assert_eq!(
            deleted["deleted"].as_array().map(Vec::len),
            Some(4),
            "{deleted}"
        );
        assert_eq!(pages.live(), ["p9"]);
        assert_eq!(pages.trash(), ["p1", "p2", "p3", "p4"]);
        assert_eq!(
            pages
                .text("SELECT DISTINCT CAST(deleted_at AS TEXT) AS at FROM page WHERE deleted_at IS NOT NULL")
                .len(),
            1,
            "one delete, one time"
        );
        // The queue has run what heard each row go: the purge stays.
        assert_eq!(pages.armed(), ["p1"]);
        assert_eq!(pages.notes(), 1);
        assert_eq!(
            pages
                .create(5, Some(2))
                .expect_err("its parent is gone")
                .code,
            Code::InvalidInstance
        );
        let refused = pages
            .ask(
                &alice(),
                json!({"kind": "restore", "type": "Page", "id": id(9)}),
            )
            .expect_err("a live row is no deleted one");
        assert_eq!(refused.code, Code::NotFound);

        // A list of the deleted rows, whoever asks held to what it reads.
        assert_eq!(
            pages.listed(
                &alice(),
                json!({"deleted": true, "sort": [{"field": "title"}]})
            ),
            ["p1", "p2", "p3", "p4"]
        );
        pages.share(3, Some(&[0xa]), Some(&[0xa]), "followRole");
        pages.share(1, None, Some(&[0xa]), "followRole");
        assert_eq!(
            pages.listed(
                &bob(),
                json!({"deleted": true, "limit": 2, "sort": [{"field": "title"}]})
            ),
            ["p1", "p2"]
        );
        assert_eq!(pages.listed(&bob(), json!({})), ["p9"]);
        // bob reads p1 and may not write it; p3 is no row to it.
        for (n, code) in [(1, Code::Forbidden), (3, Code::NotFound)] {
            let refused = pages
                .ask(
                    &bob(),
                    json!({"kind": "restore", "type": "Page", "id": id(n)}),
                )
                .expect_err("not bob's to restore");
            assert_eq!(refused.code, code);
        }

        let version = "SELECT CAST(_version AS TEXT) AS v FROM page WHERE title = 'p1'";
        let before: i64 = pages.text(version)[0].parse().expect("a version");
        let stale = pages
            .ask(
                &alice(),
                json!({"kind": "restore", "type": "Page", "id": id(1), "expectedVersion": before - 1}),
            )
            .expect_err("another version");
        assert_eq!(stale.code, Code::Conflict);
        let back = pages.ok(json!({"kind": "restore", "type": "Page", "id": id(1),
            "patch": {"note": "again"}, "expectedVersion": before}));
        assert_eq!(back["note"], "again", "{back}");
        assert_eq!(back["title"], "p1");
        assert_eq!(pages.live(), ["p1", "p2", "p3", "p4", "p9"]);
        assert_eq!(pages.armed(), Vec::<String>::new());
        assert_eq!(pages.notes(), 1);
        assert_eq!(
            pages.text("SELECT title FROM page WHERE nest_taken_with IS NOT NULL OR deleted_by IS NOT NULL"),
            Vec::<String>::new()
        );
        let after: i64 = pages.text(version)[0].parse().expect("a version");
        assert_eq!(after, before + 1);

        // What went before a delete is not that delete's to bring back.
        pages.write("delete", 4);
        pages.write("delete", 1);
        pages.write("restore", 1);
        assert_eq!(pages.trash(), ["p4"]);
        assert_eq!(pages.armed(), ["p4"]);
    });
}

#[test]
fn a_restore_meets_a_value_another_row_took_and_a_batch_restores() {
    on_both("batch", 2, |pages| {
        pages.seed();
        pages.ok(json!({"kind": "update", "type": "Page", "id": id(9), "patch": {"slug": "home"}}));
        pages.write("delete", 9);
        pages.ok(json!({"kind": "update", "type": "Page", "id": id(3), "patch": {"slug": "home"}}));
        let taken = pages
            .ask(
                &alice(),
                json!({"kind": "restore", "type": "Page", "id": id(9)}),
            )
            .expect_err("the slug is p3's");
        assert_eq!(taken.code, Code::Conflict);
        let bad = pages
            .ask(
                &alice(),
                json!({"kind": "restore", "type": "Page", "id": id(9), "patch": {"deletedAt": null}}),
            )
            .expect_err("the stamp is no caller's");
        assert_eq!(bad.code, Code::InvalidInstance);
        assert_eq!(pages.trash(), ["p9"]);
        pages.ok(json!({"kind": "batch", "items": [
            {"kind": "restore", "type": "Page", "id": id(9), "patch": {"slug": "home-2"}},
            {"kind": "delete", "type": "Page", "id": id(2)}
        ]}));
        assert_eq!(pages.live(), ["p1", "p3", "p9"]);
        assert_eq!(pages.trash(), ["p2", "p4"]);
    });
}

#[test]
fn the_deadline_purges_a_deleted_row_with_what_it_took() {
    on_both("purge", 2, |pages| {
        pages.seed();
        pages.write("delete", 1);
        pages.runtime.run_due().expect("nothing is due");
        assert_eq!(pages.trash().len(), 4);
        pages
            .clock
            .fetch_add(DAY + 1, std::sync::atomic::Ordering::SeqCst);
        pages.runtime.run_due().expect("the purge runs");
        assert_eq!(pages.trash(), Vec::<String>::new());
        assert_eq!(pages.live(), ["p9"]);
        assert_eq!(pages.notes(), 0);
        assert_eq!(
            pages.text("SELECT name FROM page_deadline_queue"),
            Vec::<String>::new()
        );

        // One left armed on a row that is live again writes nothing and is
        // spent.
        pages.write("delete", 9);
        pages.exec("UPDATE page SET deleted_at = NULL", &[]);
        pages
            .clock
            .fetch_add(DAY + 1, std::sync::atomic::Ordering::SeqCst);
        pages.runtime.run_due().expect("the purge finds a live row");
        assert_eq!(pages.live(), ["p9"]);
        assert_eq!(
            pages.text("SELECT name FROM page_deadline_queue"),
            Vec::<String>::new()
        );
    });
}

#[test]
fn a_thousand_rows_are_deleted_restored_and_purged_in_one_command() {
    on_both("thousand", 500, |pages| {
        // What hears each row's write is a run of its own, not this case's.
        pages.runtime.drain = Drain::WhenAsked;
        pages.create(1, None).expect("created");
        // Four levels, each row under the one a fourth of its number.
        for n in 1..1000_u128 {
            let parent = if n < 10 { 1 } else { 1000 + n / 10 };
            let text = format!(
                "INSERT INTO page (id, title, parent_id, effective_agents) VALUES ('{}', 'n', '{}', 'followRole')",
                column(1000 + n),
                column(parent)
            );
            pages.exec(&text, &[]);
        }
        let started = std::time::Instant::now();
        pages.write("delete", 1);
        println!("delete {:?}", started.elapsed());
        assert_eq!(pages.trash().len(), 1000);
        pages.write("restore", 1);
        println!("restore {:?}", started.elapsed());
        assert_eq!(pages.live().len(), 1000);
        pages.write("delete", 1);
        pages.exec("DELETE FROM page_change_queue", &[]);
        pages
            .clock
            .fetch_add(DAY + 1, std::sync::atomic::Ordering::SeqCst);
        pages.runtime.run_due().expect("the purge runs");
        println!("purge {:?}", started.elapsed());
        assert_eq!(pages.live().len() + pages.trash().len(), 0);
    });
}

#[test]
fn the_routes_and_the_tools_restore_and_list_what_a_delete_kept() {
    on_both("routes", 2, |pages| {
        pages.seed();
        pages.write("delete", 2);
        let mut call = |method: &str, path: String, query: &str, body: Option<Value>| {
            let request = superschematic_rules_handler::http::HttpRequest {
                method: method.into(),
                path: format!("/namespaces/default{path}"),
                query: query.into(),
                headers: vec![("Content-Type".into(), "application/json".into())],
                body: body.map(|body| body.to_string().into_bytes()),
            };
            match pages.runtime.http(Some(&alice()), &request, "req-1") {
                http::Served::Response(response) => (
                    response.status,
                    serde_json::from_slice::<Value>(&response.body).expect("JSON"),
                ),
                other => panic!("{method} {path} served {other:?}"),
            }
        };
        // Without a sort, a list of deleted rows leaves none out: only
        // Tree's own mark stands a row for the ones it took.
        let rows = "/schemas/Page/instances".to_owned();
        let (status, page) = call("GET", rows.clone(), "deleted=true", None);
        assert_eq!(status, 200, "{page}");
        assert!(page.to_string().contains("p2") && page.to_string().contains("p4"));
        assert_eq!(call("GET", rows.clone(), "deleted=perhaps", None).0, 400);
        let restore = |n| format!("{rows}/{}/restore", id(n));
        let (status, back) = call("POST", restore(2), "", Some(json!({"note": "back"})));
        assert_eq!(
            (status, &back["data"]["note"]),
            (200, &json!("back")),
            "{back}"
        );
        assert_eq!(call("POST", restore(2), "", None).0, 404);
        assert_eq!(call("DELETE", format!("{rows}/{}", id(9)), "", None).0, 200);
        assert_eq!(call("POST", restore(9), "", None).0, 200);
        assert_eq!(pages.live().len(), 5);

        let tools = pages.ok(json!({"kind": "tools"})).to_string();
        assert!(tools.contains("page_restore_deleted"), "{tools}");
    });
}

/// A page of a sub-table (#1360) is read in the key's code-point order
/// either way, past a key and cut at a limit in SQL, with no column it
/// leaves out; a test of a condition the store does not know leaves the
/// limit out with it, for the core to test.
#[test]
fn a_page_of_a_sub_table_reads_the_rows_it_asks_for() {
    on_both("sub_row_page", 2, |pages| {
        pages.create(1, None).expect("created");
        pages.create(2, None).expect("created");
        for (page, name, body) in [
            (1, "a", "'one'"),
            (1, "B", "NULL"),
            (1, "c", "'three'"),
            (1, "Z", "'four'"),
            (1, "é", "NULL"),
            (2, "b", "'another row'"),
        ] {
            let page = column(page);
            pages.exec(
                &format!(
                    "INSERT INTO page_nest_notes (page_id, name, body) VALUES ('{page}', '{name}', {body})"
                ),
                &[],
            );
        }
        let mut read = |page: Value| {
            let mut read = json!({"kind": "subRows", "type": "Page", "id": id(1),
                "useId": "Nest", "table": "notes"});
            for (member, value) in page.as_object().expect("a page") {
                read[member] = value.clone();
            }
            let read: StoreRead = serde_json::from_value(read).expect("a read");
            pages.runtime.store.begin().expect("begun");
            let answer = pages.runtime.store.read(&read).expect("read");
            pages.runtime.store.rollback().expect("rolled back");
            match answer {
                StoreAnswer::SubRows(rows) => rows,
                other => panic!("{other:?}"),
            }
        };
        for (page, want) in [
            (json!({}), "BZacé"),
            (json!({"descending": true, "limit": 2}), "éc"),
            (json!({"after": "Z", "limit": 2}), "ac"),
            (json!({"after": "Z", "descending": true}), "B"),
            (
                json!({"where": {"body": {"isNull": false}}, "limit": 2}),
                "Za",
            ),
            (json!({"where": {"name": {"eq": "c"}}, "limit": 1}), "c"),
            // Tests the store leaves to the core.
            (
                json!({"where": {"body": {"eq": "one"}}, "after": "Z", "limit": 1}),
                "acé",
            ),
        ] {
            let keys: Vec<_> = read(page.clone()).into_iter().map(|row| row.key).collect();
            assert_eq!(keys.join(""), want, "{page}");
        }
        let bare = read(json!({"after": "Z", "limit": 1, "without": ["body"]}));
        assert_eq!(json!(bare), json!([{"key": "a", "values": {}}]));
    });
}

// Count actual SQL calls in the store, including any point reads the
// bridge requested when computing a view.
struct Counted<'a> {
    db: &'a mut conn::Conn,
    points_and_pages: usize,
    notes: Vec<Vec<Value>>,
}

impl db::Db for Counted<'_> {
    fn dialect(&self) -> Dialect {
        self.db.dialect()
    }

    fn batch(&mut self, sql: &str) -> Result<(), Refusal> {
        self.db.batch(sql)
    }

    fn query(&mut self, sql: &str, params: &[Value]) -> Result<Vec<Map<String, Value>>, Refusal> {
        if sql.contains(r#"FROM "page""#) {
            self.points_and_pages += 1;
        }
        if sql.contains(r#"FROM "page_nest_notes""#) {
            self.notes.push(params.to_vec());
        }
        self.db.query(sql, params)
    }

    fn cells(&mut self, sql: &str, params: &[Value]) -> Result<Vec<Vec<Value>>, Refusal> {
        self.db.cells(sql, params)
    }

    fn execute(&mut self, sql: &str, params: &[Value]) -> Result<u64, Refusal> {
        self.db.execute(sql, params)
    }

    fn begin(&mut self) -> Result<(), Refusal> {
        self.db.begin()
    }

    fn commit(&mut self) -> Result<(), Refusal> {
        self.db.commit()
    }

    fn rollback(&mut self) -> Result<(), Refusal> {
        self.db.rollback()
    }

    fn has_table(&mut self, table: &str) -> Result<bool, Refusal> {
        self.db.has_table(table)
    }
}

#[test]
fn a_list_computes_the_shown_rows_with_one_page_and_one_sub_table_read() {
    on_both("computed", 2, |pages| {
        pages.seed();
        pages.share(1, Some(&[0xa]), Some(&[0xa]), "followRole");
        for (n, key) in [
            (1, "hidden"),
            (2, "Z"),
            (2, "B"),
            (3, "filtered"),
            (9, "past"),
        ] {
            pages.exec(
                "INSERT INTO page_nest_notes (page_id, name) VALUES (%1, %2)",
                &[json!(column(n)), json!(key)],
            );
        }

        let runtime = &mut pages.runtime;
        let handler = Handler::new(&runtime.core, &runtime.declarations)
            .with_policy(&runtime.policy)
            .with_reading(Reading::Queries);
        let db = Counted {
            db: &mut runtime.store.db,
            points_and_pages: 0,
            notes: Vec::new(),
        };
        let mut store = RuntimeStore::new(db, runtime.core.clone(), runtime.declarations.clone())
            .expect("store");
        let request = serde_json::from_value(json!({
            "kind":"list", "type":"Page", "filter":{"title":{"ne":"p3"}},
            "sort":[{"field":"title"}], "limit":2
        }))
        .expect("request");
        let context = Context::new(bob(), 1_000_000, "list", 1);
        let answer = serve(&handler, &mut store, &request, &context).expect("list");
        let items = &answer["items"];
        assert_eq!(items[0]["title"], "p2", "{answer}");
        assert_eq!(items[0]["nestNoteKeys"], json!(["B", "Z", "n1"]));
        assert_eq!(items[1]["title"], "p4");
        assert_eq!(items[1]["nestNoteKeys"], json!([]));
        assert!(answer["next"].is_string());
        assert_eq!(store.db.points_and_pages, 1);
        // Neither the invisible nor filtered row nor the extra one fetched
        // to determine the next page belongs in the notes query.
        assert_eq!(store.db.notes, [vec![json!(column(2)), json!(column(4))]]);

        // A host may ask twice for the same parent. Its second lookup
        // must not replace the first answer with an empty row set.
        let read = StoreRead::sub_rows("Page", id(2), "Nest", "notes");
        let mut answers = superschematic_rules_handler::StoreAnswers::new();
        store
            .read_page(vec![read.clone(), read.clone()], &mut answers)
            .unwrap();
        assert_eq!(answers.get(&read), Some(&store.read(&read).unwrap()));
    });
}

#[test]
fn one_publish_fence_per_request_and_its_idle_drain() {
    on_both("follow", 2, |pages| {
        pages.create(1, None).expect("first row");
        let state_reads = |queries: &[String]| {
            queries
                .iter()
                .filter(|q| q.contains("superschematic_schema_state") || q.contains(RECORD_TABLE))
                .count()
        };
        let queries = conn::capture_queries(|| {
            pages.write("get", 1);
        });
        assert_eq!(state_reads(&queries), 1, "{queries:?}");
        assert!(queries
            .iter()
            .any(|sql| sql.contains("LEFT JOIN superschematic_schema_state")));
        let explicit = conn::capture_queries(|| {
            pages.runtime.run_due().expect("explicit drain");
        });
        assert_eq!(state_reads(&explicit), 1, "{explicit:?}");
        let added = conn::capture_queries(|| {
            pages.create(2, None).expect("second row");
        });
        assert!(
            added
                .iter()
                .any(|sql| sql.starts_with("SELECT 1 AS present") && sql.ends_with("LIMIT 1")),
            "{added:?}"
        );

        // Same timestamp and model, new configuration. A process that
        // already served the previous snapshot must follow this publish.
        let before = pages.runtime.store.types();
        pages.exec(
            &format!("UPDATE {RECORD_TABLE} SET versions = %1"),
            &[json!("{\"Page\":9}")],
        );
        pages.write("get", 1);
        let after = pages.runtime.store.types();
        assert!(!Arc::ptr_eq(&before, &after));
        assert_eq!(
            after
                .live
                .iter()
                .find(|v| v.type_name == "Page")
                .unwrap()
                .version,
            9
        );
        pages.exec(
            "UPDATE superschematic_schema_state SET plan_hash='running'",
            &[],
        );
        let refused = pages
            .ask(&alice(), json!({"kind":"get","type":"Page","id":id(1)}))
            .unwrap_err();
        assert_eq!(refused.code, Code::Busy);
        pages.exec("UPDATE superschematic_schema_state SET plan_hash=''", &[]);
        pages.write("get", 1);
    });
}

#[test]
fn queue_reads_stop_at_the_current_turn() {
    on_both("turn", 2, |pages| {
        pages.runtime.store.refresh().unwrap();
        // A malformed message on a later page must not stop this turn.
        for (at, write) in [(3, "bad"), (2, "update"), (1, "insert")] {
            pages.exec(
                r#"INSERT INTO page_change_queue (row_key, "write", at) VALUES (%1, %2, %3)"#,
                &[json!(column(1)), json!(write), json!(at)],
            );
        }
        let changes = pages.runtime.store.queued_batch(2).unwrap();
        assert_eq!(
            changes.iter().map(|c| c.change.at).collect::<Vec<_>>(),
            [1, 2]
        );
        assert!(pages.runtime.store.queued().is_err());
    });
}

#[test]
fn named_tools_follow_the_model_and_check_each_caller() {
    on_both("lookup", 2, |pages| {
        let runtime = &mut pages.runtime;
        let ns = runtime.primary_namespace.clone();
        let entry = |runtime: &mut Runtime, caller: &Caller, name: &str| {
            runtime.tool_in(&ns, caller, name).expect("tool")
        };
        let tools = runtime.tools(&alice()).expect("list");
        for tool in &tools {
            let name = tool["tool"]["name"].as_str().unwrap();
            assert_eq!(
                entry(runtime, &alice(), name).as_ref(),
                Some(tool),
                "{name}"
            );
        }
        assert!(entry(runtime, &alice(), "define_schema").is_none());
        let queries = conn::capture_queries(|| {
            assert!(entry(runtime, &alice(), "page_get").is_some());
        });
        assert_eq!(queries.len(), 1, "{queries:?}");
        runtime.policy = Policy::Permission;
        let reader = Caller::new(id(0xa), vec!["Page.read".to_owned()]);
        assert!(entry(runtime, &reader, "page_get").is_some());
        assert!(entry(runtime, &reader, "page_create").is_none());
        assert!(entry(runtime, &alice(), "page_get").is_none());
        assert!(entry(runtime, &reader, "page_get").is_some());
        assert!(runtime
            .tool_in(&ns, &Caller::default(), "page_get")
            .is_err());
        pages.exec(&format!("DELETE FROM {RECORD_TABLE}"), &[]);
        assert!(entry(&mut pages.runtime, &reader, "page_get").is_none());
    });
}

#[test]
fn live_pages_and_owned_neighbors_keep_their_reader_and_bind_order() {
    on_both("filtered_key_page", 2, |pages| {
        pages.create(1, None).expect("parent");
        for child in 2..=6 {
            pages.create(child, Some(1)).expect("child");
        }
        pages.share(3, Some(&[0xa]), Some(&[0xa]), "followRole");
        pages.write("delete", 4);
        pages.exec(
            "UPDATE page SET nest_taken_with = 'marker' WHERE parent_id IS NOT NULL",
            &[],
        );

        let mut keys = |mut json: Value| {
            json["type"] = json!("Page");
            json["reader"] = json!(superschematic_rules_handler::audience::Reader::of(&bob()));
            let read: StoreRead = serde_json::from_value(json).expect("a page read");
            pages.runtime.store.begin().expect("begun");
            let answer = pages.runtime.store.read(&read).expect("read");
            pages.runtime.store.rollback().expect("rolled back");
            let StoreAnswer::Rows(rows) = answer else {
                panic!("expected rows");
            };
            rows.into_iter().map(|row| row.id).collect::<Vec<_>>()
        };
        // Child 2 is at the cursor, 3 hidden, 4 deleted and 6 past the limit.
        for mut read in [
            json!({"kind":"linked", "field":"parentId", "key":id(1)}),
            json!({"kind":"holding", "useId":"Nest", "field":"takenWith", "value":"marker"}),
            json!({"kind":"matching", "equal":{"parentId": id(1)}}),
        ] {
            read["after"] = json!(id(2));
            read["limit"] = json!(1);
            assert_eq!(keys(read.clone()), [id(5)]);
            read["after"] = json!("?");
            assert!(keys(read).is_empty());
        }
        let mut neighbor = json!({
            "kind":"neighbor", "useId":"Nest", "field":"takenWith", "value":"a",
            "side":"after", "equal":{"parentId": id(1)}, "except":[id(2)],
        });
        assert_eq!(keys(neighbor.clone()), [id(5)]);
        for invalid in [Value::Null, json!(123)] {
            neighbor["value"] = invalid.clone();
            assert!(keys(neighbor.clone()).is_empty());
            assert!(keys(
                json!({"kind":"holding", "useId":"Nest", "field":"takenWith",
                "value":invalid, "limit":1})
            )
            .is_empty());
        }
    });
}
