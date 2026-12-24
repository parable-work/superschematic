//! fixture-pt-tree-db's Page, a Tree with an order, an audience its parent
//! gives it and a trash (#1360), through the generated repositories of both
//! dialects: moves, a delete that takes the pages below along, the list of
//! deleted pages, a restore whole, in part and under another parent, the
//! purge its deadline runs, and what a caller may not write. On Postgres,
//! with SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL set, also moves two
//! connections make at once.

use db::orm::postgres::{deadpool_postgres, tokio_postgres};
use db::orm::sqlite::rusqlite;
use db::orm::*;
use serde_json::{json, Value};
use superschematic_http_runtime::{orm::AccessCaller, PrincipalKind};

const ALICE: &str = "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90";
const BOB: &str = "6a1d4b63-9b6f-4d2c-8e2f-3a7a2c8d9e02";

macro_rules! at_once {
    ($call:expr) => {
        $call
    };
}

macro_rules! awaited {
    ($call:expr) => {
        $call.await
    };
}

fn values(value: Value) -> Values {
    match value {
        Value::Object(members) => members,
        other => panic!("{other} is no object"),
    }
}

fn user(subject: &str) -> AccessCaller {
    AccessCaller {
        subject: Some(subject.to_owned()),
        kind: PrincipalKind::User,
        ..AccessCaller::default()
    }
}

/// What a write answered: a veto's own code, or the refusal's or error's.
fn said<T>(answered: Result<T, Error>) -> String {
    match answered {
        Ok(_) => "done".to_owned(),
        Err(Error::Refused(refusal)) => {
            let details = json!(refusal.details);
            let veto = details["vetoCode"].as_str();
            veto.map_or_else(|| refusal.code.to_string(), str::to_owned)
        }
        Err(Error::NotFound(_)) => "not_found".to_owned(),
        Err(Error::ParentNotFound { .. }) => "parent not found".to_owned(),
        Err(Error::AccessRefused { .. }) => "refused".to_owned(),
        Err(other) => format!("{other:?}"),
    }
}

fn titles(rows: &[Values]) -> Vec<&str> {
    rows.iter().map(|row| row["title"].as_str().expect("a title")).collect()
}

/// The titles `subtree` or `ancestors` answered, in their order.
fn labels(result: &Value, member: &str) -> Vec<String> {
    let rows = result[member].as_array().expect("rows");
    rows.iter().map(|row| row["label"].as_str().expect("a label").to_owned()).collect()
}

/// `$open!(alice)` and `$open!(bob)` open the repositories for a caller,
/// `$open!(worker)` as a deadline's worker does; `$run` runs a call and
/// `$armed` answers the armed purges as (the page's title, at).
macro_rules! cases {
    ($open:ident, $run:ident, $armed:ident) => {{
        let none = WriteOptions::default();
        let bin = FindOptions { deleted_only: true, order_by: vec![OrderBy::asc("title")], ..FindOptions::default() };
        let live = FindOptions { order_by: vec![OrderBy::asc("title")], ..FindOptions::default() };
        macro_rules! pages {
            ($who:ident) => { $open!($who).page().unwrap().untyped() };
        }
        let workspace = $run!($open!(alice).workspace().unwrap().untyped().create_one(&values(json!({"name": "Docs"})))).expect("a workspace")["id"].clone();
        macro_rules! page {
            ($title:expr, $parent:expr, $more:tt) => {{
                let mut row = values(json!($more));
                row.insert("title".to_owned(), json!($title));
                row.insert("owner".to_owned(), json!(ALICE));
                row.insert("workspaceId".to_owned(), workspace.clone());
                row.insert("parentId".to_owned(), $parent);
                $run!(pages!(alice).create_one(&row)).expect("a page")["id"].clone()
            }};
        }
        macro_rules! call {
            ($who:ident, $name:expr, $key:expr, $params:tt) => {
                $run!(pages!($who).operation("tree", $name, $key, &json!($params), &none))
            };
        }
        macro_rules! restore {
            ($who:ident, $key:expr, $patch:tt) => {
                $run!(pages!($who).restore($key, &values(json!($patch)), &none))
            };
        }
        macro_rules! delete {
            ($who:ident, $key:expr) => { $run!(pages!($who).delete_one($key, &none)) };
        }
        macro_rules! listed {
            ($options:expr) => {{
                let found = $run!(pages!(alice).find_many(None, $options)).expect("the pages");
                titles(&found.rows).join(" ")
            }};
        }

        // a > b > d, a > c, and z beside them.
        let a = page!("a", Value::Null, {"audience": "named", "audienceNamed": [BOB]});
        let b = page!("b", a.clone(), {});
        let c = page!("c", a.clone(), {});
        let d = page!("d", b.clone(), {});
        let z = page!("z", Value::Null, {"audience": "private"});

        // Moves: beside a page, last, and what no move does.
        call!(alice, "moveTo", &d, {"parent": a, "before": c}).expect("between b and c");
        assert_eq!(labels(&call!(alice, "subtree", &a, {}).unwrap(), "rows").len(), 3);
        let filter = values(json!({"parentId": {"eq": a}}));
        let ordered = $run!(pages!(alice).find_page(Some(&filter), &PageOptions::default())).expect("a's pages");
        assert_eq!(titles(&ordered.rows), ["b", "d", "c"]);
        assert_eq!(said(call!(alice, "moveTo", &a, {"parent": d})), "cycle");
        let under = WriteOptions::default();
        assert_eq!(said($run!(pages!(alice).update_one(&a, &values(json!({"parentId": d})), &under))), "cycle");
        call!(alice, "moveTo", &d, {"parent": b}).expect("back under b");
        assert_eq!(labels(&call!(alice, "ancestors", &d, {}).unwrap(), "ancestors"), ["a", "b"]);

        // c is in the trash before a's delete takes the rest along.
        delete!(alice, &c).expect("delete c");
        delete!(alice, &a).expect("delete a");
        assert_eq!((listed!(&live), listed!(&bin)), ("z".to_owned(), "a c".to_owned()), "one entry for one delete");
        // b and d were deleted with a, in one stamp.
        let every = FindOptions { include_deleted: true, ..live.clone() };
        let pages = $run!(pages!(alice).find_many(None, &every)).unwrap().rows;
        let stamp = |at: usize| pages[at]["deletedAt"].clone();
        assert_eq!(titles(&pages), ["a", "b", "c", "d", "z"]);
        assert!(!pages[0]["deletedAt"].is_null() && pages[4]["deletedAt"].is_null());
        assert_eq!((stamp(1), stamp(3)), (stamp(0), stamp(0)));
        assert_eq!($armed!().iter().map(|(title, _)| title.as_str()).collect::<Vec<_>>(), ["a", "c"]);

        // One taken along comes back at the top while a is deleted, with
        // what is below it; a comes back alone then, and c where it says.
        assert_eq!(said(restore!(alice, &b, {"parentId": a})), "parent_deleted");
        let back = restore!(alice, &b, {}).expect("restore b");
        assert!(back["parentId"].is_null(), "{back:?}");
        assert_eq!((listed!(&live), listed!(&bin)), ("b d z".to_owned(), "a c".to_owned()));
        let back = restore!(alice, &c, {"parentId": z, "title": "c2"}).expect("restore c under z");
        assert_eq!((&back["parentId"], &back["title"]), (&z, &json!("c2")));
        restore!(alice, &a, {}).expect("restore a");
        call!(alice, "moveTo", &b, {"parent": a}).expect("b under a again");
        // Whole.
        delete!(alice, &a).expect("delete a");
        restore!(alice, &a, {}).expect("restore a");
        assert_eq!((listed!(&live), listed!(&bin)), ("a b c2 d z".to_owned(), String::new()));
        assert_eq!(labels(&call!(alice, "subtree", &a, {}).unwrap(), "rows"), ["b", "d"]);
        assert_eq!(said(restore!(alice, &a, {})), "not_found");
        assert!($armed!().is_empty());

        // Bob may write a, b and d, and does not see a page alice keeps to
        // herself below them.
        let kept = page!("e", d.clone(), {"audience": "private"});
        for key in [&a, &d] {
            assert_eq!(said(delete!(bob, key)), "out_of_reach");
        }
        assert_eq!(said(call!(bob, "moveTo", &b, {"parent": z})), "not_found");
        assert_eq!(labels(&call!(bob, "subtree", &a, {}).unwrap(), "rows"), ["b", "d"]);
        delete!(alice, &kept).expect("delete e");
        delete!(bob, &b).expect("bob deletes b");
        assert_eq!(said(restore!(bob, &kept, {})), "not_found");
        restore!(bob, &b, {}).expect("bob restores b");

        // The purge of a takes e too, which was deleted before.
        delete!(alice, &a).expect("delete a");
        assert_eq!(listed!(&bin), "a e");
        let armed = $armed!();
        let (_, at) = armed.iter().find(|(title, _)| title == "a").expect("a's purge").clone();
        let due = json!({"rowKey": a, "useId": "Tree", "name": "purge", "at": at});
        assert!(matches!($run!(pages!(worker).run_deadline(&due, None)), Ok(DeadlineRun::Ran)));
        assert_eq!((listed!(&live), listed!(&bin)), ("c2 z".to_owned(), String::new()));
        assert!($armed!().is_empty(), "e's own purge went with it");
        let again = $run!(pages!(worker).run_deadline(&due, None)).map(|run| matches!(run, DeadlineRun::Ran));
        assert_eq!(said(again), "not_found", "the message is spent");
    }};
}

const ARMED: &str = "SELECT p.title, CAST(q.at AS TEXT) FROM page_deadline_queue q JOIN page p ON p.id = q.row_key ORDER BY 1";

#[test]
fn a_tree_of_pages_on_sqlite() {
    let mut connection = rusqlite::Connection::open_in_memory().expect("open");
    connection.execute_batch(include_str!("../create.sql")).expect("the SQLite DDL");
    let transaction = connection
        .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
        .expect("begin");
    macro_rules! open {
        (alice) => { open!(ALICE) };
        (bob) => { open!(BOB) };
        (worker) => { sqlite::Repositories::new(&transaction).expect("the repositories").as_system() };
        ($who:ident) => {
            sqlite::Repositories::new(&transaction)
                .expect("the repositories")
                .acting(Some($who.to_owned()))
                .with_access(user($who))
        };
    }
    macro_rules! armed {
        () => {{
            let mut statement = transaction.prepare(ARMED).expect("the read");
            let rows = statement
                .query_map([], |row| Ok((row.get::<_, String>(0)?, row.get::<_, String>(1)?)))
                .expect("the purges");
            rows.collect::<Result<Vec<_>, _>>().expect("the purges")
        }};
    }
    cases!(open, at_once, armed);
    transaction.commit().expect("commit");
    println!("the repositories ran on SQLite");
}

#[tokio::test]
async fn a_tree_of_pages_on_postgres() {
    let Ok(dsn) = std::env::var("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") else {
        return;
    };
    let schema = format!("orm_tree_rules_rust_{}", std::process::id());
    let mut config: tokio_postgres::Config = dsn.parse().expect("the database's URL");
    let (admin, connection) = config.connect(tokio_postgres::NoTls).await.expect("connect");
    tokio::spawn(connection);
    admin.batch_execute(&format!("CREATE SCHEMA {schema}")).await.expect("create the schema");
    config.options(format!("-c search_path={schema},public"));
    let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
    let pool = deadpool_postgres::Pool::builder(manager).max_size(2).build().expect("the pool");
    let ran = async {
        on_postgres(&pool).await?;
        moves_at_once(&pool).await
    }
    .await;
    drop(pool);
    admin.batch_execute(&format!("DROP SCHEMA {schema} CASCADE")).await.expect("drop the schema");
    ran.expect("the cases on Postgres");
    println!("the repositories ran on Postgres");
}

async fn on_postgres(pool: &deadpool_postgres::Pool) -> Result<(), Box<dyn std::error::Error>> {
    let mut client = pool.get().await?;
    client.batch_execute(include_str!("../postgres/create.sql")).await?;
    let transaction = client.transaction().await?;
    macro_rules! open {
        (alice) => { open!(ALICE) };
        (bob) => { open!(BOB) };
        (worker) => { postgres::Repositories::new(&transaction).expect("the repositories").as_system() };
        ($who:ident) => {
            postgres::Repositories::new(&transaction)
                .expect("the repositories")
                .acting(Some($who.to_owned()))
                .with_access(user($who))
        };
    }
    macro_rules! armed {
        () => {{
            let rows = transaction.query(ARMED, &[]).await.expect("the purges");
            rows.iter().map(|row| (row.get::<_, String>(0), row.get::<_, String>(1))).collect::<Vec<_>>()
        }};
    }
    cases!(open, awaited, armed);
    transaction.commit().await?;
    Ok(())
}

/// Two connections each move a page under the other's: the second waits for
/// the first's lock, and then finds the cycle the two would close.
async fn moves_at_once(pool: &deadpool_postgres::Pool) -> Result<(), Box<dyn std::error::Error>> {
    let (mut one, mut other) = (pool.get().await?, pool.get().await?);
    let none = WriteOptions::default();
    let seeds = one.transaction().await?;
    let orm = postgres::Repositories::new(&seeds)?.acting(Some(ALICE.to_owned()));
    let workspace = orm.workspace()?.untyped().create_one(&values(json!({"name": "Race"}))).await?["id"].clone();
    let mut keys = Vec::new();
    for title in ["x", "y"] {
        let row = values(json!({"title": title, "owner": ALICE, "workspaceId": workspace, "parentId": null}));
        keys.push(orm.page()?.untyped().create_one(&row).await?["id"].clone());
    }
    seeds.commit().await?;
    let first = one.transaction().await?;
    let second = other.transaction().await?;
    let (ones, others) = (
        postgres::Repositories::new(&first)?.acting(Some(ALICE.to_owned())),
        postgres::Repositories::new(&second)?.acting(Some(ALICE.to_owned())),
    );
    let under = |key: &Value| json!({"parent": key});
    ones.page()?.untyped().operation("tree", "moveTo", &keys[0], &under(&keys[1]), &none).await?;
    let (page, params) = (others.page()?, under(&keys[0]));
    let waiting = async { said(page.untyped().operation("tree", "moveTo", &keys[1], &params, &none).await) };
    let commit = async {
        tokio::time::sleep(std::time::Duration::from_millis(300)).await;
        first.commit().await
    };
    let (refused, committed) = tokio::join!(waiting, commit);
    committed?;
    assert_eq!(refused, "cycle");
    second.rollback().await?;
    Ok(())
}
