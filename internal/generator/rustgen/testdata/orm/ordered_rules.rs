//! fixture-ordered-db's tables through the generated repositories (#1316):
//! a create lands at the end of its sheet, a move and an arrange place a
//! row through the behaviors' core, and a page that names no sort reads
//! the rows in the order a person set, as a list with no sort reads in
//! development and runtime mode: by what within holds, then by position,
//! then by key, a row with no value of a term after those that hold one.
//! On a SQLite file and, with SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL set,
//! on Postgres, through `$run`.

use db::orm::postgres::{deadpool_postgres, tokio_postgres};
use db::orm::sqlite::rusqlite;
use db::orm::*;
use db::*;
use serde_json::{json, Value};

/// A call of a SQLite repository, which answers at once.
macro_rules! at_once {
    ($call:expr) => {
        $call
    };
}

/// A call of a Postgres repository, which is awaited.
macro_rules! awaited {
    ($call:expr) => {
        $call.await
    };
}

/// A map of members.
fn values(value: Value) -> Values {
    match value {
        Value::Object(members) => members,
        other => panic!("{other} is no object"),
    }
}

/// A member of each row, its text.
fn member(rows: &[Values], name: &str) -> Vec<String> {
    rows.iter()
        .map(|row| row[name].as_str().unwrap_or_default().to_owned())
        .collect()
}

/// A row's key.
fn key_of(row: &Values) -> IdentityUUID {
    serde_json::from_value(row["id"].clone()).expect("the row's key")
}

/// A row's key, its text.
fn id_of(row: &Values) -> String {
    row["id"].as_str().expect("the row's key").to_owned()
}

/// A UUID's number from its base62 wire form, which orders as its bytes
/// do.
fn number(key: &str) -> u128 {
    key.bytes().fold(0, |n, c| {
        let digit = match c {
            b'0'..=b'9' => c - b'0',
            b'A'..=b'Z' => c - b'A' + 10,
            b'a'..=b'z' => c - b'a' + 36,
            other => panic!("{other} is no base62 digit of {key}"),
        };
        n * 62 + u128::from(digit)
    })
}

/// A UUID's hyphenated text from its base62 wire form, as its column holds
/// it.
fn uuid_text(key: &str) -> String {
    let hex = format!("{:032x}", number(key));
    format!(
        "{}-{}-{}-{}-{}",
        &hex[..8],
        &hex[8..12],
        &hex[12..16],
        &hex[16..20],
        &hex[20..]
    )
}

/// The handler's order of a table whose order is within the sheet `group`
/// names (ordered_sort and Order::compare): the sheet's key, then the
/// position, a row with none after those that hold one, then the row's
/// key.
fn in_the_tables_order(rows: &mut [Values], group: &str) {
    let term = |row: &Values, name: &str| {
        let value = row.get(name).and_then(Value::as_str).map(str::to_owned);
        (value.is_none(), value)
    };
    let key = |row: &Values, name: &str| number(row[name].as_str().expect("a key"));
    rows.sort_by_key(|row| (key(row, group), term(row, "rank"), key(row, "id")));
}

/// Every row `$filter` finds through `$repository`, read `$limit` at a
/// time with no sort named.
macro_rules! paged {
    ($run:ident, $repository:expr, $filter:expr, $limit:expr) => {{
        let mut rows: Vec<Values> = Vec::new();
        let mut after = None;
        for _ in 0..50 {
            let page = $run!($repository.find_page(
                $filter,
                &PageOptions {
                    after: after.take(),
                    limit: Some($limit),
                    ..Default::default()
                },
            ))
            .expect("a page in the table's order");
            assert!(page.rows.len() <= $limit as usize, "{:?}", page.rows);
            rows.extend(page.rows);
            match page.next {
                Some(next) => after = Some(next),
                None => break,
            }
        }
        rows
    }};
}

/// The cases every dialect's repositories are held to, over `$orm`, whose
/// transaction `$exec` writes past the repositories in.
macro_rules! cases {
    ($orm:expr, $run:ident, $exec:ident) => {{
        let orm = $orm;
        let sheets = orm.sheet().unwrap();
        let rows = orm.row().unwrap();
        let rows = rows.untyped();
        let rank = orm.row_rank().unwrap();
        let no_options = WriteOptions::default();

        let one = $run!(sheets.untyped().create_one(&values(json!({"name": "One"}))))
            .expect("create a sheet");
        let two = $run!(sheets.untyped().create_one(&values(json!({"name": "Two"}))))
            .expect("create a sheet");
        let of_one = values(json!({"sheetId": {"eq": one["id"]}}));
        let of_two = values(json!({"sheetId": {"eq": two["id"]}}));

        // A create lands at the end of its sheet.
        let mut created = Vec::new();
        for (sheet, title) in [(&one, "a1"), (&two, "b1"), (&one, "a2"), (&two, "b2"), (&one, "a3")] {
            let row = $run!(rows.create_one(&values(json!({"sheetId": sheet["id"], "title": title}))))
                .expect("create a row");
            assert!(row["rank"].is_string(), "{title} was created with no position: {row:?}");
            created.push(row);
        }
        let (a1, a2, a3) = (&created[0], &created[2], &created[4]);
        assert_eq!(member(&paged!($run, rows, Some(&of_one), 2), "title"), ["a1", "a2", "a3"]);
        assert_eq!(member(&paged!($run, rows, Some(&of_two), 2), "title"), ["b1", "b2"]);

        // A move and an arrange place a row through the repository.
        $run!(rank.move_before(&key_of(a3), &RowRankMoveBeforeParams { id: id_of(a1) }, &no_options))
            .expect("moveBefore");
        assert_eq!(member(&paged!($run, rows, Some(&of_one), 2), "title"), ["a3", "a1", "a2"]);
        $run!(rank.move_after(&key_of(a3), &RowRankMoveAfterParams { id: id_of(a2) }, &no_options))
            .expect("moveAfter");
        assert_eq!(member(&paged!($run, rows, Some(&of_one), 2), "title"), ["a1", "a2", "a3"]);
        $run!(rank.move_to_start(&key_of(a2), &RowRankMoveToStartParams {}, &no_options))
            .expect("moveToStart");
        assert_eq!(member(&paged!($run, rows, Some(&of_one), 2), "title"), ["a2", "a1", "a3"]);
        $run!(rank.move_to_end(&key_of(a2), &RowRankMoveToEndParams {}, &no_options))
            .expect("moveToEnd");
        assert_eq!(member(&paged!($run, rows, Some(&of_one), 2), "title"), ["a1", "a3", "a2"]);
        let arranged = $run!(rank.arrange(&RowRankArrangeParams {
            ids: vec![id_of(a2), id_of(a1), id_of(a3)],
            within: Some(one["id"].clone()),
        }))
        .expect("arrange");
        assert_eq!(arranged.moved.len(), 1, "{arranged:?}");
        assert_eq!(arranged.moved[0].id, id_of(a2));
        assert_eq!(member(&paged!($run, rows, Some(&of_one), 2), "title"), ["a2", "a1", "a3"]);
        assert_eq!(member(&paged!($run, rows, Some(&of_two), 2), "title"), ["b1", "b2"]);

        // A list with no sort pages through both sheets in the order set.
        // Two rows of a sheet with no position, made before the table
        // composed Ordered, read after the sheet's placed rows, by key
        // among themselves.
        for (id, sheet, title) in [
            ("00000000-0000-4000-8000-000000000002", &one, "a-old"),
            ("00000000-0000-4000-8000-000000000001", &one, "a-older"),
            ("00000000-0000-4000-8000-000000000003", &two, "b-old"),
        ] {
            $exec!(format!(
                "INSERT INTO \"row\" (id, sheet_id, title) VALUES ('{id}', '{}', '{title}')",
                uuid_text(&id_of(sheet)),
            ));
        }
        let mut all = $run!(rows.find_many(None, &FindOptions { limit: Some(100), ..Default::default() }))
            .expect("read every row")
            .rows;
        in_the_tables_order(&mut all, "sheetId");
        let (first, second) = (["a2", "a1", "a3", "a-older", "a-old"], ["b1", "b2", "b-old"]);
        let want: Vec<&str> = if number(&id_of(&one)) < number(&id_of(&two)) {
            first.iter().chain(&second).copied().collect()
        } else {
            second.iter().chain(&first).copied().collect()
        };
        assert_eq!(member(&all, "title"), want);
        for limit in [1u32, 2, 3, 100] {
            let got = paged!($run, rows, None, limit);
            assert_eq!(member(&got, "id"), member(&all, "id"), "pages of {limit}: {:?}", member(&got, "title"));
        }
        // Descending with no field named is the same order from its other
        // end, a row with no position still after those with one.
        let descending = $run!(rows.find_page(Some(&of_one), &PageOptions { desc: true, ..Default::default() }))
            .expect("the table's order, descending");
        assert_eq!(member(&descending.rows, "title"), ["a3", "a1", "a2", "a-old", "a-older"]);

        // A list with a sort reads as it did.
        let by_title = $run!(rows.find_page(None, &PageOptions { sort: Some("title".to_owned()), ..Default::default() }))
            .expect("sort by title");
        let mut sorted = member(&by_title.rows, "title");
        sorted.sort();
        assert_eq!(member(&by_title.rows, "title"), sorted);
        assert_eq!(sorted.len(), 8);
        let by_key = $run!(rows.find_page(None, &PageOptions { sort: Some("id".to_owned()), limit: Some(3), ..Default::default() }))
            .expect("sort by id");
        let next = $run!(rows.find_page(None, &PageOptions { sort: Some("id".to_owned()), limit: Some(100), after: by_key.next.clone(), ..Default::default() }))
            .expect("sort by id, the next page");
        let mut keys = member(&by_key.rows, "id");
        keys.extend(member(&next.rows, "id"));
        let keys: Vec<u128> = keys.iter().map(|key| number(key)).collect();
        assert_eq!(keys.len(), 8);
        assert!(keys.windows(2).all(|pair| pair[0] < pair[1]), "{keys:?}");

        // A page key whose row is gone names no place in the table's order.
        let three = $run!(sheets.untyped().create_one(&values(json!({"name": "Three"}))))
            .expect("create a sheet");
        let gone = $run!(rows.create_one(&values(json!({"sheetId": three["id"], "title": "c1"}))))
            .expect("create a row");
        $run!(rows.create_one(&values(json!({"sheetId": three["id"], "title": "c2"}))))
            .expect("create a row");
        $run!(rows.delete_one(&gone["id"], &no_options)).expect("delete");
        let of_three = values(json!({"sheetId": {"eq": three["id"]}}));
        let after_gone = $run!(rows.find_page(Some(&of_three), &PageOptions { after: Some(gone["id"].clone()), ..Default::default() }));
        assert!(matches!(after_gone, Err(Error::PageKey(_))), "{after_gone:?}");

        // Tasks page by their lane, bytewise, those of no lane last: code
        // points order B before a and b, where a language's collation
        // orders a first.
        let tasks = orm.task().unwrap();
        let tasks = tasks.untyped();
        for (title, lane) in [("t1", "b"), ("t2", ""), ("t3", "B"), ("t4", "b"), ("t5", "a"), ("t6", ""), ("t7", "B")] {
            let mut task = values(json!({"title": title}));
            if !lane.is_empty() {
                task.insert("lane".to_owned(), Value::from(lane));
            }
            let task = $run!(tasks.create_one(&task)).expect("create a task");
            assert!(task["rank"].is_string(), "{title} was created with no position: {task:?}");
        }
        for limit in [2u32, 3, 100] {
            assert_eq!(
                member(&paged!($run, tasks, None, limit), "title"),
                ["t3", "t7", "t5", "t1", "t4", "t2", "t6"],
                "pages of {limit}",
            );
        }

        // Views page in the one order of the table, those with no position
        // last.
        let views = orm.view().unwrap();
        let views = views.untyped();
        let mut made = Vec::new();
        for name in ["v1", "v2", "v3"] {
            made.push($run!(views.create_one(&values(json!({"name": name})))).expect("create a view"));
        }
        // The behaviors' code makes a view's key, of the version the schema
        // names.
        let ids = member(&made, "id");
        assert!(ids.iter().all(|id| (number(id) >> 76) & 0xf == 7), "{ids:?}");
        $exec!("INSERT INTO \"view\" (id, \"name\") VALUES ('00000000-0000-4000-8000-000000000004', 'v-old')".to_owned());
        $run!(orm.view_rank().unwrap().move_to_start(&key_of(&made[2]), &ViewRankMoveToStartParams {}, &no_options))
            .expect("moveToStart");
        for limit in [1u32, 2, 100] {
            assert_eq!(
                member(&paged!($run, views, None, limit), "name"),
                ["v3", "v1", "v2", "v-old"],
                "pages of {limit}",
            );
        }
    }};
}

#[test]
fn a_page_with_no_sort_reads_in_the_tables_order_on_sqlite() {
    let mut connection = rusqlite::Connection::open_in_memory().expect("open");
    connection
        .execute_batch(include_str!("../create.sql"))
        .expect("create the tables");
    let transaction = connection
        .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
        .expect("begin");
    macro_rules! exec {
        ($sql:expr) => {
            transaction
                .execute_batch(&$sql)
                .expect("write past the repositories")
        };
    }
    cases!(sqlite::Repositories::new(&transaction).unwrap(), at_once, exec);
    transaction.commit().expect("commit");
}

#[tokio::test]
async fn a_page_with_no_sort_reads_in_the_tables_order_on_postgres() {
    let Ok(dsn) = std::env::var("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") else {
        return;
    };
    let schema = format!("orm_ordered_rules_rust_{}", std::process::id());
    let mut config: tokio_postgres::Config = dsn.parse().expect("the database's URL");
    let (admin, connection) = config
        .connect(tokio_postgres::NoTls)
        .await
        .expect("connect");
    tokio::spawn(connection);
    admin
        .batch_execute(&format!("CREATE SCHEMA {schema}"))
        .await
        .expect("create the schema");
    config.options(format!("-c search_path={schema},public"));
    let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
    let pool = deadpool_postgres::Pool::builder(manager)
        .max_size(2)
        .build()
        .expect("the pool");
    let ran = on_postgres(&pool).await;
    drop(pool);
    admin
        .batch_execute(&format!("DROP SCHEMA {schema} CASCADE"))
        .await
        .expect("drop the schema");
    ran.expect("the cases on Postgres");
    println!("the repositories ran on Postgres");
}

async fn on_postgres(pool: &deadpool_postgres::Pool) -> Result<(), Box<dyn std::error::Error>> {
    let mut client = pool.get().await?;
    client
        .batch_execute(include_str!("../postgres/create.sql"))
        .await?;
    // A lane compares as a language does where the database can: a before
    // B, which the table's order must not follow. The column's own
    // collation is then not the bytewise one the page compares it under.
    let icu: bool = client
        .query_one(
            "SELECT EXISTS (SELECT 1 FROM pg_collation WHERE collname = 'en-US-x-icu')",
            &[],
        )
        .await?
        .get(0);
    if icu {
        client
            .batch_execute("ALTER TABLE task ALTER COLUMN lane TYPE TEXT COLLATE \"en-US-x-icu\"")
            .await?;
    } else {
        println!("the database has no en-US-x-icu collation: a lane keeps the database's own");
    }
    let transaction = client.transaction().await?;
    macro_rules! exec {
        ($sql:expr) => {
            transaction
                .batch_execute(&$sql)
                .await
                .expect("write past the repositories")
        };
    }
    cases!(postgres::Repositories::new(&transaction).unwrap(), awaited, exec);
    transaction.commit().await?;
    Ok(())
}
