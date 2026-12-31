//! Documents follow a merge (D147, #1348), through fixture-merge-doc-db's
//! Rust repositories: after merge_into, a document that named the row merged
//! away names the row that stays, on a table a repository writes and on one
//! whose editors write it together. TestMergeDocInRust runs the cases on a
//! SQLite file the build's DDL is applied to, and, with
//! RECURRENCE_TEST_DATABASE_URL, on Postgres in a schema of the test's own.

use std::time::{SystemTime, UNIX_EPOCH};

use runtime::orm::postgres::{deadpool_postgres, tokio_postgres};
use runtime::orm::sqlite::{query_rows, rusqlite, Database};
use runtime::orm::{AccessCaller, Caller, Error, Values, WriteOptions};
use runtime::Principal;
use serde_json::{json, Value};
use types::orm::{postgres, sqlite};

const ALICE: &str = "TKbHsHDO6x9RCjbs5c2u4";
const BOB: &str = "1JwchoUsfFfo9IGmolouwH";

/// One thing a case does to a database.
enum Step<'a> {
    Create(&'a str, Value),
    Get(&'a str, &'a str),
    Delete(&'a str, &'a str),
    Restore(&'a str, &'a str),
    /// An operation of a board's behaviors: its member, its name and its
    /// parameters.
    Board(&'a str, &'a str, &'a str, Value),
    Merge(&'a str, &'a str, &'a str),
    /// A merge whose transaction then rolls back.
    MergeThenFail(&'a str, &'a str, &'a str),
}

/// Runs a step on a dialect's untyped repositories, `$wait` being await on
/// Postgres.
macro_rules! run {
    ($repositories:expr, $step:expr $(, $wait:tt)?) => {{
        let options = WriteOptions::default();
        let table = |name: &str| $repositories.untyped().table(name);
        let row = |row: Values| Value::Object(row);
        let counted = |merged: runtime::orm::MergeResult| json!({ "repointed": merged.repointed, "deleted": merged.deleted });
        match $step {
            Step::Create(name, values) => table(name)?.create_one(values.as_object().unwrap())$(.$wait)?.map(row),
            Step::Get(name, key) => table(name)?.get_one(&json!(key))$(.$wait)?.map(row),
            Step::Delete(name, key) => table(name)?.delete_one(&json!(key), &options)$(.$wait)?.map(|_| Value::Null),
            Step::Restore(name, key) => table(name)?.restore(&json!(key), &Values::new(), &options)$(.$wait)?.map(row),
            Step::Board(key, member, operation, params) => {
                table("Board")?.operation(member, operation, &json!(key), &params, &options)$(.$wait)?
            }
            Step::Merge(name, from, into) => table(name)?.merge_into(&json!(from), &json!(into))$(.$wait)?.map(counted),
            Step::MergeThenFail(name, from, into) => {
                table(name)?.merge_into(&json!(from), &json!(into))$(.$wait)??;
                Err(Error::Invalid("no".to_owned()))
            }
        }
    }};
}

enum Db {
    Sqlite {
        database: Database,
        dir: std::path::PathBuf,
    },
    Postgres {
        runtime: tokio::runtime::Runtime,
        pool: deadpool_postgres::Pool,
        admin: tokio_postgres::Client,
        schema: String,
    },
}

impl Db {
    fn name() -> String {
        format!("merge_doc_rust_{}", SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos())
    }

    fn sqlite() -> Self {
        let dir = std::env::temp_dir().join(Self::name());
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("pages.db");
        let connection = rusqlite::Connection::open(&path).unwrap();
        connection.execute_batch(include_str!("../create.sql")).unwrap();
        drop(connection);
        Self::Sqlite { database: Database::open(&path).unwrap(), dir }
    }

    fn postgres(url: &str) -> Self {
        let runtime = tokio::runtime::Builder::new_multi_thread().worker_threads(2).enable_all().build().unwrap();
        let config: tokio_postgres::Config = url.parse().unwrap();
        let schema = Self::name();
        let (admin, pool) = runtime.block_on(async {
            let (admin, connection) = config.connect(tokio_postgres::NoTls).await.unwrap();
            tokio::spawn(connection);
            admin.batch_execute(&format!("CREATE SCHEMA {schema}")).await.unwrap();
            let mut scoped = config.clone();
            scoped.options(format!("-c search_path={schema},public"));
            let (client, connection) = scoped.connect(tokio_postgres::NoTls).await.unwrap();
            tokio::spawn(connection);
            client.batch_execute(include_str!("../create.pg.sql")).await.unwrap();
            let manager = deadpool_postgres::Manager::new(scoped, tokio_postgres::NoTls);
            (admin, deadpool_postgres::Pool::builder(manager).max_size(4).build().unwrap())
        });
        Self::Postgres { runtime, pool, admin, schema }
    }

    /// Runs a step in a transaction of its own, as `who`, or as nobody, who
    /// may write every row.
    fn step(&self, who: Option<&str>, step: Step<'_>) -> Result<Value, Error> {
        let subject = who.unwrap_or(ALICE);
        let caller = Caller { subject: subject.to_owned(), ..Caller::default() };
        let access = who.map(|who| AccessCaller::of(Some(&Principal::new(who, Vec::<String>::new()))));
        match self {
            Self::Sqlite { database, .. } => database.write(|connection| {
                let mut repositories = sqlite::Repositories::new(connection)?.acting(Some(subject.to_owned())).with_caller(caller);
                if let Some(access) = access {
                    repositories = repositories.with_access(access);
                }
                run!(repositories, step)
            }),
            Self::Postgres { runtime, pool, .. } => runtime.block_on(async {
                let mut client = pool.get().await.unwrap();
                let tx = client.transaction().await.unwrap();
                let mut repositories = postgres::Repositories::new(&tx)?.acting(Some(subject.to_owned())).with_caller(caller);
                if let Some(access) = access {
                    repositories = repositories.with_access(access);
                }
                let out = run!(repositories, step, await)?;
                drop(repositories);
                tx.commit().await.unwrap();
                Ok(out)
            }),
        }
    }

    /// The texts a statement answers, one per row.
    fn texts(&self, sql: &str) -> Vec<String> {
        match self {
            Self::Sqlite { database, .. } => database
                .write(|connection| query_rows(connection, sql, &[]))
                .unwrap()
                .into_iter()
                .map(|row| row[0].as_str().unwrap().to_owned())
                .collect(),
            Self::Postgres { runtime, pool, .. } => runtime.block_on(async {
                let client = pool.get().await.unwrap();
                client.query(sql, &[]).await.unwrap().iter().map(|row| row.get(0)).collect()
            }),
        }
    }

    fn ok(&self, step: Step<'_>) -> Value {
        self.step(Some(ALICE), step).unwrap()
    }

    fn create(&self, table: &str, values: Value) -> String {
        let made = self.step(None, Step::Create(table, values)).unwrap();
        made["id"].as_str().unwrap().to_owned()
    }

    fn topic(&self, title: &str) -> String {
        self.create("Topic", json!({ "title": title }))
    }

    fn page(&self, body: Value) -> String {
        self.create("Page", json!({ "title": "Page", "owner": ALICE, "body": body }))
    }

    fn board(&self, body: Value) -> String {
        self.create("Board", json!({ "title": "Board", "owner": ALICE, "body": body }))
    }

    /// The hyphenated form of a table's key.
    fn long(&self, table: &str, key: &str) -> String {
        let mut bits = key.bytes().fold(0_u128, |bits, digit| {
            let value = match digit {
                b'0'..=b'9' => digit - b'0',
                b'A'..=b'Z' => digit - b'A' + 10,
                _ => digit - b'a' + 36,
            };
            bits * 62 + u128::from(value)
        });
        let mut hex = [0_u8; 32];
        for at in hex.iter_mut().rev() {
            *at = b"0123456789abcdef"[(bits & 15) as usize];
            bits >>= 4;
        }
        let hex = std::str::from_utf8(&hex).unwrap();
        let long = format!("{}-{}-{}-{}-{}", &hex[..8], &hex[8..12], &hex[12..16], &hex[16..20], &hex[20..]);
        assert_eq!(self.texts(&format!("SELECT CAST(id AS TEXT) FROM {table} WHERE id = '{long}'")), std::slice::from_ref(&long));
        long
    }

    fn merge(&self, table: &str, from: &str, into: &str) -> Value {
        self.ok(Step::Merge(table, from, into))
    }

    /// Runs one of Collaborative's operations on a board.
    fn drafts(&self, board: &str, operation: &str, params: Value) -> Value {
        self.ok(Step::Board(board, "collaborative", operation, params))
    }

    fn edit(&self, board: &str, block: Value) -> Value {
        self.drafts(board, "editDocument", json!({ "field": "body", "edits": [{ "insert": block, "at": "end" }] }))
    }

    fn draft(&self, board: &str, field: &str) -> Value {
        self.drafts(board, "readDocument", json!({ "field": field }))
    }

    fn move_to(&self, board: &str, to: &str) {
        self.ok(Step::Board(board, "status", "transition", json!({ "to": to })));
    }

    /// The rows a field's documents name.
    fn body(&self, table: &str, key: &str, field: &str) -> Vec<String> {
        named(&self.ok(Step::Get(table, key))[field])
    }

    /// The keys of the document references of a page or a board.
    fn references(&self, table: &str, key: &str) -> Vec<String> {
        let long = self.long(table, key);
        self.texts(&format!(
            "SELECT target_table || ' ' || target_key FROM {table}_references WHERE {table}_id = '{long}' AND role = '@document' ORDER BY 1"
        ))
    }
}

impl Drop for Db {
    fn drop(&mut self) {
        match self {
            Self::Sqlite { dir, .. } => {
                let _ = std::fs::remove_dir_all(dir);
            }
            Self::Postgres { runtime, admin, schema, .. } => {
                let _ = runtime.block_on(admin.batch_execute(&format!("DROP SCHEMA IF EXISTS {schema} CASCADE")));
            }
        }
    }
}

fn doc(blocks: Value) -> Value {
    json!({ "type": "doc", "content": blocks })
}

fn paragraph(nodes: Value) -> Value {
    json!({ "type": "paragraph", "content": nodes })
}

fn text(words: &str) -> Value {
    json!({ "type": "text", "text": words })
}

fn link(table: &str, key: &str) -> Value {
    json!({ "type": "text", "text": "a link", "marks": [{ "type": "rowLink", "attrs": { "table": table, "key": key } }] })
}

fn mention(table: &str, key: &str) -> Value {
    json!({ "type": "mention", "attrs": { "table": table, "key": key } })
}

fn card(topic: &str, beside: &str) -> Value {
    json!({ "type": "TopicCard", "attrs": { "topic": topic, "beside": beside } })
}

/// A document of one paragraph that links to a topic.
fn linking(topic: &str) -> Value {
    doc(json!([paragraph(json!([link("Topic", topic)]))]))
}

/// Each row a document names, in document order, and the words it has
/// without a link.
fn named(node: &Value) -> Vec<String> {
    let text = |value: &Value| value.as_str().unwrap_or_default().to_owned();
    let row = |attrs: &Value| format!("{} {}", text(&attrs["table"]), text(&attrs["key"]));
    let mut out: Vec<String> = node["marks"]
        .as_array()
        .into_iter()
        .flatten()
        .filter(|mark| mark["type"] == "rowLink")
        .map(|mark| row(&mark["attrs"]))
        .collect();
    match node["type"].as_str() {
        Some("mention") => out.push(row(&node["attrs"])),
        Some("TopicCard") => out.push(format!("card {} {}", text(&node["attrs"]["topic"]), text(&node["attrs"]["beside"]))),
        Some("text") if out.is_empty() => out.push(text(&node["text"])),
        _ => {}
    }
    out.extend(node["content"].as_array().into_iter().flatten().flat_map(named));
    out
}

fn refused(result: Result<Value, Error>, expected: &str) {
    assert!(matches!(&result, Err(Error::Merge { code, .. }) if *code == expected), "{result:?}");
}

fn cases(db: &Db, dialect: &str) {
    let case = |name: &str| println!("case: {name}, on {dialect}");
    let topics = || (db.topic("from"), db.topic("into"));

    {
        let ((from, into), other) = (topics(), db.topic("other"));
        let (long_from, long_into) = (db.long("topic", &from), db.long("topic", &into));
        let body = doc(json!([
            paragraph(json!([link("Topic", &from), text(&long_from), mention("Topic", &long_from)])),
            card(&from, &long_from),
            paragraph(json!([link("Topic", &other)])),
        ]));
        let page = db.create("Page", json!({ "title": "Page", "owner": ALICE, "body": body, "aside": linking(&from) }));
        assert_eq!(db.merge("Topic", &from, &into), json!({ "repointed": { "Page": 1 }, "deleted": {} }));
        assert_eq!(
            db.body("Page", &page, "body"),
            [format!("Topic {into}"), long_from, format!("Topic {long_into}"), format!("card {into} {long_into}"), format!("Topic {other}")]
        );
        assert_eq!(db.body("Page", &page, "aside"), [format!("Topic {into}")]);
        let mut both = [format!("Topic {long_into}"), format!("Topic {}", db.long("topic", &other))];
        both.sort();
        assert_eq!(db.references("page", &page), both);
    }
    case("a table's documents name the row that stays");

    {
        for slug in ["alpha", "beta"] {
            db.step(None, Step::Create("Term", json!({ "slug": slug, "title": slug }))).unwrap();
        }
        let page = db.page(doc(json!([paragraph(json!([link("Term", "alpha"), link("Term", "alphabet")]))])));
        let board = db.board(doc(json!([paragraph(json!([mention("Term", "alpha")]))])));
        assert_eq!(db.merge("Term", "alpha", "beta")["repointed"], json!({ "Page": 1, "Board": 1 }));
        assert_eq!(db.body("Page", &page, "body"), ["Term beta", "Term alphabet"]);
        assert_eq!(db.body("Board", &board, "body"), ["Term beta"]);
    }
    case("a key that is a text");

    {
        let (from, into) = topics();
        let (long_from, long_into) = (db.long("topic", &from), db.long("topic", &into));
        let board = db.create(
            "Board",
            json!({
                "title": "Board",
                "owner": ALICE,
                "body": doc(json!([paragraph(json!([link("Topic", &from), text("words")])), card(&long_from, &from)])),
                "plan": doc(json!([paragraph(json!([mention("Topic", &long_from)]))])),
                "notes": linking(&from),
            }),
        );
        // Its drafted documents are one write of the row, and its notes,
        // which no draft has, another.
        assert_eq!(db.merge("Topic", &from, &into)["repointed"], json!({ "Board": 2 }));
        let mut body = vec![format!("Topic {into}"), "words".to_owned(), format!("card {long_into} {into}")];
        assert_eq!(db.body("Board", &board, "body"), body);
        assert_eq!(db.body("Board", &board, "plan"), [format!("Topic {long_into}")]);
        assert_eq!(db.body("Board", &board, "notes"), [format!("Topic {into}")]);
        let draft = db.draft(&board, "body");
        assert_eq!(named(&draft["document"]), body);
        assert_eq!((&draft["pending"], &draft["draftSeq"]), (&json!(false), &json!(1)));
        assert_eq!(db.references("board", &board), [format!("Topic {long_into}")]);
        assert_eq!(db.edit(&board, paragraph(json!([text("more")])))["committed"], true);
        body.push("more".to_owned());
        assert_eq!(db.body("Board", &board, "body"), body);
        assert_eq!(db.references("board", &board), [format!("Topic {long_into}")]);
    }
    case("documents people edit together name it, in the row and in the draft");

    {
        let (from, into) = topics();
        let board = db.board(linking(&from));
        db.move_to(&board, "archived");
        // A frozen row's edit waits in the draft, and so does the merge's.
        assert_eq!(db.edit(&board, paragraph(json!([text("late")])))["pending"], true);
        db.merge("Topic", &from, &into);
        assert_eq!(db.body("Board", &board, "body"), [format!("Topic {from}")]);
        let draft = db.draft(&board, "body");
        assert_eq!(named(&draft["document"]), [format!("Topic {into}"), "late".to_owned()]);
        assert_eq!(draft["pending"], true);
        assert_eq!(db.references("board", &board), [format!("Topic {}", db.long("topic", &into))]);
        db.move_to(&board, "open");
        assert_eq!(db.drafts(&board, "commit", json!({}))["committed"], true);
        assert_eq!(db.body("Board", &board, "body"), [format!("Topic {into}"), "late".to_owned()]);
    }
    case("a board whose documents are frozen refuses no merge, and its draft waits");

    {
        let person = |email: &str| db.create("Person", json!({ "email": email, "name": email }));
        let (from, into) = (person("one@example.test"), person("two@example.test"));
        let page = db.page(doc(json!([paragraph(json!([mention("Person", &from), mention("Person", &into)]))])));
        let board = db.board(doc(json!([paragraph(json!([mention("Person", &from)]))])));
        let told = || {
            ["page_mentions_queue", "board_mentions_queue"].map(|queue| db.texts(&format!("DELETE FROM {queue} RETURNING 'told'")).len())
        };
        assert_eq!(told(), [1, 1]);
        db.step(None, Step::Merge("Person", &from, &into)).unwrap();
        let mentioned = format!("Person {into}");
        assert_eq!(db.body("Page", &page, "body"), [mentioned.clone(), mentioned.clone()]);
        assert_eq!(db.body("Board", &board, "body"), std::slice::from_ref(&mentioned));
        assert_eq!(named(&db.draft(&board, "body")["document"]), [mentioned]);
        assert_eq!(told(), [0, 0]);
    }
    case("a person whose accounts merge is not told again");

    {
        let (from, into) = topics();
        let (page, board) = (db.page(linking(&from)), db.board(linking(&from)));
        let same = || {
            assert_eq!(db.body("Page", &page, "body"), [format!("Topic {from}")]);
            assert_eq!(db.body("Board", &board, "body"), [format!("Topic {from}")]);
            let draft = db.draft(&board, "body");
            assert_eq!(named(&draft["document"]), [format!("Topic {from}")]);
            assert_eq!((&draft["pending"], &draft["draftSeq"]), (&json!(false), &json!(0)));
            assert_eq!(db.references("board", &board), [format!("Topic {}", db.long("topic", &from))]);
        };
        refused(db.step(Some(BOB), Step::Merge("Topic", &from, &into)), "out_of_reach");
        same();
        // Refused at Topic's own step, after the documents'.
        let under = db.create("Topic", json!({ "title": "under", "parentId": from }));
        refused(db.step(Some(ALICE), Step::Merge("Topic", &from, &under)), "self_reference");
        same();
        assert!(db.step(Some(ALICE), Step::MergeThenFail("Topic", &from, &into)).is_err());
        same();
    }
    case("a merge that is refused or fails leaves documents and drafts as they were");

    {
        let (from, into) = topics();
        let (page, board) = (db.page(linking(&from)), db.board(linking(&from)));
        db.ok(Step::Delete("Page", &page));
        db.ok(Step::Delete("Board", &board));
        let merged = db.step(None, Step::Merge("Topic", &from, &into)).unwrap();
        assert_eq!(merged["repointed"], json!({ "Page": 1, "BoardReferences": 1 }));
        db.step(None, Step::Restore("Page", &page)).unwrap();
        db.step(None, Step::Restore("Board", &board)).unwrap();
        assert_eq!(db.body("Page", &page, "body"), [format!("Topic {into}")]);
        assert_eq!(db.body("Board", &board, "body"), [format!("Topic {from}")]);
    }
    case("a deleted page has its documents written, and a deleted board keeps its own");
}

#[test]
fn documents_follow_a_merge() {
    cases(&Db::sqlite(), "sqlite");
    match std::env::var("RECURRENCE_TEST_DATABASE_URL") {
        Ok(url) => cases(&Db::postgres(&url), "postgres"),
        Err(_) => println!("set RECURRENCE_TEST_DATABASE_URL to run the same cases on Postgres"),
    }
}
