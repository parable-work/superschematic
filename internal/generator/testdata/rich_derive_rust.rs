//! What the database keeps of a RichText document (#1348), through
//! fixture-rich-derive-db's Rust repositories: a page's links as references
//! of the page, and its words in the search index. TestRichDeriveInRust
//! runs the cases on a SQLite file the build's DDL is applied to, and, with
//! RECURRENCE_TEST_DATABASE_URL, on Postgres in a schema of the test's own.

use std::time::{SystemTime, UNIX_EPOCH};

use runtime::orm::postgres::{deadpool_postgres, tokio_postgres};
use runtime::orm::rowfeatures::{RowRef, DOCUMENT_ROLE};
use runtime::orm::search_tables::{SearchIndexing, SearchOptions, SearchRequest};
use runtime::orm::sqlite::{query_rows, rusqlite, Database};
use runtime::orm::{AccessCaller, Caller, Error, Values, WriteOptions};
use runtime::Principal;
use serde_json::{json, Value};
use types::orm::{postgres, sqlite};

const ALICE: &str = "TKbHsHDO6x9RCjbs5c2u4";
const BOB: &str = "1JwchoUsfFfo9IGmolouwH";
const DRAIN: &str = "DELETE FROM search_indexing_queue RETURNING source_table, source_key";

fn values(value: Value) -> Values {
    value.as_object().cloned().unwrap()
}

fn principal(subject: &str) -> Principal {
    Principal::new(subject, Vec::<String>::new())
}

fn caller(subject: &str) -> Caller {
    Caller { subject: subject.to_owned(), ..Caller::default() }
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

fn search_for(q: &str) -> SearchRequest {
    SearchRequest { q: q.to_owned(), limit: Some(100), ..SearchRequest::default() }
}

/// What a case reaches either database through. Every write is a user's,
/// Alice's unless the method says whose, and every read keeps to its
/// caller.
trait Db {
    fn name(&self) -> &'static str;
    fn create(&self, who: &str, table: &str, row: Value) -> Values;
    fn update(&self, table: &str, key: &str, patch: Value);
    fn delete(&self, table: &str, key: &str);
    /// Runs Collaborative's editDocument on a board.
    fn edit(&self, board: &str, params: Value) -> Value;
    fn add(&self, from: &RowRef, to: &RowRef, role: &str) -> Result<(), Error>;
    fn remove(&self, from: &RowRef, to: &RowRef, role: Option<&str>) -> Result<u64, Error>;
    /// The rows that point at a row as `who` sees them, each as its table,
    /// key and role.
    fn backlinks(&self, who: &str, row: &RowRef) -> Vec<String>;
    /// Indexes every row the queue names, as its worker does, and answers
    /// how many.
    fn index(&self) -> usize;
    fn reindex(&self);
    fn found(&self, who: &str, q: &str) -> Vec<String>;
}

struct Sqlite {
    database: Database,
    dir: std::path::PathBuf,
}

impl Sqlite {
    fn new() -> Self {
        let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
        let dir = std::env::temp_dir().join(format!("rich-derive-rust-{nanos}"));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("pages.db");
        let connection = rusqlite::Connection::open(&path).unwrap();
        connection.execute_batch(include_str!("../create.sql")).unwrap();
        drop(connection);
        Self { database: Database::open(&path).unwrap(), dir }
    }

    fn tx<T>(&self, who: &str, work: impl FnOnce(&sqlite::Repositories<'_>) -> Result<T, Error>) -> Result<T, Error> {
        self.database.write(|connection| {
            let repositories = sqlite::Repositories::new(connection)?
                .acting(Some(who.to_owned()))
                .with_caller(caller(who))
                .with_access(AccessCaller::of(Some(&principal(who))));
            work(&repositories)
        })
    }
}

impl Drop for Sqlite {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.dir);
    }
}

impl Db for Sqlite {
    fn name(&self) -> &'static str {
        "sqlite"
    }

    fn create(&self, who: &str, table: &str, row: Value) -> Values {
        self.tx(who, |r| r.untyped().table(table)?.create_one(&values(row))).unwrap()
    }

    fn update(&self, table: &str, key: &str, patch: Value) {
        self.tx(ALICE, |r| r.untyped().table(table)?.update_one(&json!(key), &values(patch), &WriteOptions::default())).unwrap();
    }

    fn delete(&self, table: &str, key: &str) {
        self.tx(ALICE, |r| r.untyped().table(table)?.delete_one(&json!(key), &WriteOptions::default())).unwrap();
    }

    fn edit(&self, board: &str, params: Value) -> Value {
        self.tx(ALICE, |r| r.untyped().table("Board")?.operation("collaborative", "editDocument", &json!(board), &params, &WriteOptions::default()))
            .unwrap()
    }

    fn add(&self, from: &RowRef, to: &RowRef, role: &str) -> Result<(), Error> {
        self.tx(ALICE, |r| r.references()?.add(from, to, role).map(|_| ()))
    }

    fn remove(&self, from: &RowRef, to: &RowRef, role: Option<&str>) -> Result<u64, Error> {
        self.tx(ALICE, |r| r.references()?.remove(from, to, role))
    }

    fn backlinks(&self, who: &str, row: &RowRef) -> Vec<String> {
        listed(self.tx(who, |r| r.references()?.referenced_by(row, None)).unwrap())
    }

    fn index(&self) -> usize {
        self.database
            .write(|connection| {
                let rows = query_rows(connection, DRAIN, &[])?;
                for row in &rows {
                    let message = SearchIndexing { source_table: row[0].as_str().unwrap().to_owned(), source_key: row[1].as_str().unwrap().to_owned() };
                    runtime::orm::search_tables::sqlite::index_search(connection, types::orm::sqlite_definition()?, &message, &SearchOptions::default())?;
                }
                Ok::<_, Error>(rows.len())
            })
            .unwrap()
    }

    fn reindex(&self) {
        let tables = ["Page".to_owned()];
        self.database
            .write(|connection| {
                runtime::orm::search_tables::sqlite::reindex_search(connection, types::orm::sqlite_definition()?, Some(&tables), None, &SearchOptions::default())
            })
            .unwrap();
    }

    fn found(&self, who: &str, q: &str) -> Vec<String> {
        let result = self
            .database
            .read(|connection| {
                runtime::orm::search_tables::sqlite::search_tables(
                    sqlite::Repositories::new(connection)?.untyped(),
                    Some(&principal(who)),
                    &search_for(q),
                    &SearchOptions::default(),
                )
            })
            .unwrap();
        sorted(result.items.into_iter().map(|hit| hit.key).collect())
    }
}

struct Postgres {
    runtime: tokio::runtime::Runtime,
    pool: deadpool_postgres::Pool,
    admin: tokio_postgres::Client,
    schema: String,
}

type Repos<'a> = postgres::Repositories<'a, deadpool_postgres::Transaction<'a>>;

impl Postgres {
    fn new(url: &str) -> Self {
        let runtime = tokio::runtime::Builder::new_multi_thread().worker_threads(2).enable_all().build().unwrap();
        let config: tokio_postgres::Config = url.parse().unwrap();
        let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
        let schema = format!("rich_derive_rust_{nanos}");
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
        Self { runtime, pool, admin, schema }
    }

    fn tx<T>(&self, who: &str, work: impl AsyncFnOnce(&Repos<'_>) -> Result<T, Error>) -> Result<T, Error> {
        self.runtime.block_on(async {
            let mut client = self.pool.get().await.unwrap();
            let tx = client.transaction().await.unwrap();
            let repositories = postgres::Repositories::new(&tx)?
                .acting(Some(who.to_owned()))
                .with_caller(caller(who))
                .with_access(AccessCaller::of(Some(&principal(who))));
            let out = work(&repositories).await?;
            drop(repositories);
            tx.commit().await.unwrap();
            Ok(out)
        })
    }
}

impl Drop for Postgres {
    fn drop(&mut self) {
        let sql = format!("DROP SCHEMA IF EXISTS {} CASCADE", self.schema);
        let _ = self.runtime.block_on(self.admin.batch_execute(&sql));
    }
}

impl Db for Postgres {
    fn name(&self) -> &'static str {
        "postgres"
    }

    fn create(&self, who: &str, table: &str, row: Value) -> Values {
        self.tx(who, async |r| r.untyped().table(table)?.create_one(&values(row)).await).unwrap()
    }

    fn update(&self, table: &str, key: &str, patch: Value) {
        self.tx(ALICE, async |r| r.untyped().table(table)?.update_one(&json!(key), &values(patch), &WriteOptions::default()).await.map(|_| ()))
            .unwrap();
    }

    fn delete(&self, table: &str, key: &str) {
        self.tx(ALICE, async |r| r.untyped().table(table)?.delete_one(&json!(key), &WriteOptions::default()).await.map(|_| ())).unwrap();
    }

    fn edit(&self, board: &str, params: Value) -> Value {
        self.tx(ALICE, async |r| {
            r.untyped().table("Board")?.operation("collaborative", "editDocument", &json!(board), &params, &WriteOptions::default()).await
        })
        .unwrap()
    }

    fn add(&self, from: &RowRef, to: &RowRef, role: &str) -> Result<(), Error> {
        self.tx(ALICE, async |r| r.references()?.add(from, to, role).await.map(|_| ()))
    }

    fn remove(&self, from: &RowRef, to: &RowRef, role: Option<&str>) -> Result<u64, Error> {
        self.tx(ALICE, async |r| r.references()?.remove(from, to, role).await)
    }

    fn backlinks(&self, who: &str, row: &RowRef) -> Vec<String> {
        listed(self.tx(who, async |r| r.references()?.referenced_by(row, None).await).unwrap())
    }

    fn index(&self) -> usize {
        self.runtime.block_on(async {
            let mut client = self.pool.get().await.unwrap();
            let rows = client.query(DRAIN, &[]).await.unwrap();
            for row in &rows {
                let message = SearchIndexing { source_table: row.get(0), source_key: row.get(1) };
                runtime::orm::search_tables::index_search(&mut client, types::orm::postgres_definition().unwrap(), &message, &SearchOptions::default())
                    .await
                    .unwrap();
            }
            rows.len()
        })
    }

    fn reindex(&self) {
        let tables = ["Page".to_owned()];
        self.runtime.block_on(async {
            let mut client = self.pool.get().await.unwrap();
            runtime::orm::search_tables::reindex_search(&mut client, types::orm::postgres_definition().unwrap(), Some(&tables), None, &SearchOptions::default())
                .await
                .unwrap();
        });
    }

    fn found(&self, who: &str, q: &str) -> Vec<String> {
        let result = self.runtime.block_on(async {
            let client = self.pool.get().await.unwrap();
            let repositories = postgres::Repositories::new(&client).unwrap();
            runtime::orm::search_tables::search_tables(repositories.untyped(), Some(&principal(who)), &search_for(q), &SearchOptions::default())
                .await
                .unwrap()
        });
        sorted(result.items.into_iter().map(|hit| hit.key).collect())
    }
}

fn sorted(mut items: Vec<String>) -> Vec<String> {
    items.sort();
    items
}

fn listed(backlinks: runtime::orm::rowfeatures::Backlinks) -> Vec<String> {
    sorted(backlinks.items.into_iter().map(|b| held(&b.table, &b.key, &b.role.unwrap_or_default())).collect())
}

fn held(table: &str, key: &str, role: &str) -> String {
    format!("{table} {key} {role}")
}

fn refused<T: std::fmt::Debug>(result: Result<T, Error>, code: &str) {
    assert!(matches!(&result, Err(Error::Refused(refusal)) if refusal.code == code), "{result:?}");
}

fn cases(db: &dyn Db) {
    let none: Vec<String> = Vec::new();
    let case = |name: &str| println!("case: {name}, on {}", db.name());
    let page_of = |who: &str, title: &str, audience: &str, body: Value| -> String {
        let row = db.create(who, "Page", json!({ "title": title, "owner": who, "audience": audience, "body": body }));
        row["id"].as_str().unwrap().to_owned()
    };
    let page = |title: &str, body: Value| page_of(ALICE, title, "everyone", body);
    let row = |table: &str, key: &str| RowRef::new(table, key);

    {
        let plan = page("Plan", Value::Null);
        let notes = page("Notes", doc(json!([paragraph(json!([text("See "), link("Page", &plan)]))])));
        assert_eq!(db.backlinks(ALICE, &row("Page", &plan)), [held("Page", &notes, DOCUMENT_ROLE)]);
        db.create(ALICE, "Topic", json!({ "slug": "intro", "title": "Intro" }));
        db.update("Page", &notes, json!({ "body": doc(json!([paragraph(json!([link("Page", &plan), mention("Topic", "intro")]))])) }));
        assert_eq!(db.backlinks(ALICE, &row("Page", &plan)), [held("Page", &notes, DOCUMENT_ROLE)]);
        assert_eq!(db.backlinks(ALICE, &row("Topic", "intro")), [held("Page", &notes, DOCUMENT_ROLE)]);
        db.update("Page", &notes, json!({ "body": doc(json!([paragraph(json!([mention("Topic", "intro")]))])) }));
        assert_eq!(db.backlinks(ALICE, &row("Page", &plan)), none);
        // The topic's delete takes the reference with it, and a topic of
        // its key made again is found at the page's next write.
        db.delete("Topic", "intro");
        db.create(ALICE, "Topic", json!({ "slug": "intro", "title": "Intro again" }));
        assert_eq!(db.backlinks(ALICE, &row("Topic", "intro")), none);
        db.update("Page", &notes, json!({ "body": doc(json!([paragraph(json!([mention("Topic", "intro"), text(".")]))])) }));
        assert_eq!(db.backlinks(ALICE, &row("Topic", "intro")), [held("Page", &notes, DOCUMENT_ROLE)]);
    }
    case("a page that links to another is in its backlinks until the link goes");

    {
        let plan = page("Plan", Value::Null);
        let linking = || doc(json!([paragraph(json!([link("Page", &plan)]))]));
        let notes = page("Notes", linking());
        let (from, to) = (row("Page", &notes), row("Page", &plan));
        db.add(&from, &to, "source").unwrap();
        let source = held("Page", &notes, "source");
        assert_eq!(db.backlinks(ALICE, &to), [held("Page", &notes, DOCUMENT_ROLE), source.clone()]);
        refused(db.add(&from, &to, DOCUMENT_ROLE), "invalid");
        refused(db.remove(&from, &to, Some(DOCUMENT_ROLE)), "invalid");
        db.update("Page", &notes, json!({ "body": doc(json!([paragraph(json!([text("No link.")]))])) }));
        assert_eq!(db.backlinks(ALICE, &to), [source]);
        db.update("Page", &notes, json!({ "body": linking() }));
        assert_eq!(db.remove(&from, &to, None).unwrap(), 1);
        assert_eq!(db.backlinks(ALICE, &to), [held("Page", &notes, DOCUMENT_ROLE)]);
        // maxPerRow (3) counts the app's references, not the document's.
        for n in 0..3 {
            db.add(&from, &row("Page", &page(&format!("Target {n}"), Value::Null)), "").unwrap();
        }
        assert!(db.add(&from, &row("Page", &page("Target 3", Value::Null)), "").is_err());
    }
    case("an app's references and a document's do not touch one another");

    {
        let plan = page("Plan", Value::Null);
        let linking = || doc(json!([paragraph(json!([link("Page", &plan)]))]));
        let open = page("Open", linking());
        let secret = page_of(BOB, "Secret", "private", linking());
        let both = sorted(vec![held("Page", &open, DOCUMENT_ROLE), held("Page", &secret, DOCUMENT_ROLE)]);
        assert_eq!(db.backlinks(BOB, &row("Page", &plan)), both);
        assert_eq!(db.backlinks(ALICE, &row("Page", &plan)), [held("Page", &open, DOCUMENT_ROLE)]);
        db.delete("Page", &open);
        assert_eq!(db.backlinks(ALICE, &row("Page", &plan)), none);
    }
    case("a backlink from a page its reader may not see stays hidden");

    {
        let plan = page("Plan", Value::Null);
        let board = db.create(ALICE, "Board", json!({ "title": "Board", "body": doc(json!([paragraph(json!([text("Hello.")]))])) }));
        let board = board["id"].as_str().unwrap();
        db.edit(board, json!({ "field": "body", "edits": [{ "insert": paragraph(json!([link("Page", &plan)])), "at": "end" }] }));
        assert_eq!(db.backlinks(ALICE, &row("Page", &plan)), [held("Board", board, DOCUMENT_ROLE)]);
        db.edit(board, json!({ "field": "body", "edits": [{ "setDocument": doc(json!([paragraph(json!([text("Bye.")]))])) }] }));
        assert_eq!(db.backlinks(ALICE, &row("Page", &plan)), none);
    }
    case("a Collaborative commit keeps the references of the document it commits");

    {
        db.index();
        let body = || {
            doc(json!([
                paragraph(json!([text("Wal"), { "type": "text", "text": "nut", "marks": [{ "type": "bold" }] }])),
                { "type": "image", "attrs": { "src": "https://files.example.test/hidden.png", "alt": "A sycamore" } },
            ]))
        };
        let open = page("Open", body());
        let secret = page_of(BOB, "Secret", "private", body());
        assert_eq!(db.index(), 2);
        assert_eq!(db.found(BOB, "walnut"), sorted(vec![open.clone(), secret]));
        assert_eq!(db.found(ALICE, "walnut"), std::slice::from_ref(&open));
        assert_eq!(db.found(ALICE, "sycamore"), std::slice::from_ref(&open));
        for word in ["paragraph", "content", "attrs", "bold", "src", "hidden"] {
            assert_eq!(db.found(BOB, word), none, "{word}");
        }
        db.update("Page", &open, json!({ "body": doc(json!([paragraph(json!([text("Juniper")]))])) }));
        assert_eq!(db.index(), 1);
        assert_eq!(db.found(ALICE, "walnut"), none);
        db.reindex();
        assert_eq!(db.found(ALICE, "juniper"), [open]);
    }
    case("search finds the words of a document its reader may see, and not its JSON's");
}

#[test]
fn a_documents_links_and_words() {
    cases(&Sqlite::new());
    match std::env::var("RECURRENCE_TEST_DATABASE_URL") {
        Ok(url) => cases(&Postgres::new(&url)),
        Err(_) => println!("set RECURRENCE_TEST_DATABASE_URL to run the same cases on Postgres"),
    }
}
