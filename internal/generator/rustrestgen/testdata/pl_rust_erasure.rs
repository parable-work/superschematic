//! Run by TestPlRustErasesInvitations: the erasure executor over the tables
//! and the plan of fixture-share-db, whose Person is an @erasureRoot there.

mod plan;

use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

use superschematic_http_runtime::erasure::postgres::PostgresErasureStore;
use superschematic_http_runtime::erasure::{ErasureApproval, ErasureExecutor, ErasureStage, RootConfig, RootRef};
use superschematic_http_runtime::postgres::{deadpool_postgres, tokio_postgres, Pool};

fn id(kind: usize, n: usize) -> String {
    format!("{kind}0000000-0000-4000-8000-{n:012}")
}

/// Runs statements, and answers the first column of the rows of the last.
async fn left(pool: &Pool, sql: &str) -> Vec<String> {
    let rows = pool.get().await.unwrap().query(sql, &[]).await.unwrap();
    rows.iter().map(|row| row.get(0)).collect()
}

async fn erased(pool: Pool) {
    let tenant = id(1, 1);
    let (ada, bob, cyd) = (id(2, 1), id(2, 2), id(2, 3));
    let mention = |person: &str| format!(r#"{{"type":"mention","attrs":{{"table":"Person","key":"{person}"}}}}"#);
    let body = format!(r#"{{"type":"doc","content":[{{"type":"paragraph","content":[{},{}]}}]}}"#, mention(&bob), mention(&cyd));
    let mut seed = format!("INSERT INTO workspace (id, host) VALUES ('{tenant}', 'a.example');");
    for (n, person) in [&ada, &bob, &cyd].into_iter().enumerate() {
        seed += &format!("INSERT INTO person (id, email, name) VALUES ('{person}', 'p{n}@example.com', 'P');");
    }
    seed += &format!(
        "INSERT INTO page (tenant_id, id, title, rank, created_by, audience, body) VALUES ('{tenant}', '{}', 'T', 'a', '{ada}', 'private', '{body}');",
        id(5, 1)
    );
    for (n, email, by, accepted) in [
        (1, "p1@example.com", &ada, None),
        (2, "P1@Example.com", &ada, None),
        (3, "old@example.com", &ada, Some(&bob)),
        (4, "p2@example.com", &ada, Some(&cyd)),
        (5, "p9@example.com", &bob, None),
    ] {
        let accepted = accepted.map_or("NULL".to_owned(), |person| format!("'{person}'"));
        seed += &format!(
            "INSERT INTO invitation (tenant_id, id, email, target_type, target_id, level, invited_by, accepted_by) \
             VALUES ('{tenant}', '{}', '{email}', 'Page', '{}', 'read', '{by}', {accepted});",
            id(7, n),
            id(6, n)
        );
    }
    pool.get().await.unwrap().batch_execute(&seed).await.unwrap();

    let store = Arc::new(PostgresErasureStore::new(pool.clone(), &plan::tables()));
    let root = RootConfig {
        root_type: "Person".to_owned(),
        approval: ErasureApproval::Required,
        settle_delay_seconds: 0,
        tenant: false,
        tables: plan::plan(),
        reference_tables: Vec::new(),
        max_chunk_size: 100,
    };
    let executor = ErasureExecutor::new(store, vec![root]);
    let person = RootRef { root_type: "Person".to_owned(), root_id: bob };
    let request = executor.submit("", &person, None, None).await.unwrap().0.id;
    let inventoried = executor.advance_all(&request).await.unwrap().request;
    executor.approve(&request, &inventoried.inventory_digest.unwrap(), None).await.unwrap();
    assert_eq!(executor.advance_all(&request).await.unwrap().request.stage, ErasureStage::Deleted);

    // The one another person accepted, and the one the person sent.
    assert_eq!(left(&pool, "SELECT id::text FROM invitation ORDER BY 1").await, [id(7, 4), id(7, 5)]);
    assert_eq!(left(&pool, "SELECT person::text FROM page_mentioned_people").await, [cyd.clone()]);
    assert_eq!(left(&pool, "SELECT id::text FROM person ORDER BY 1").await, [ada, cyd]);
}

#[tokio::test(flavor = "multi_thread")]
async fn erasing_a_person_deletes_what_names_them_and_nobody_else_s() {
    let mut config: tokio_postgres::Config = std::env::var("ERASURE_DATABASE_URL").unwrap().parse().unwrap();
    let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
    let schema = format!("pl_rust_erasure_{nanos}");
    let (admin, connection) = config.connect(tokio_postgres::NoTls).await.unwrap();
    tokio::spawn(connection);
    admin.batch_execute(&format!("CREATE SCHEMA {schema}")).await.unwrap();
    config.options(format!("-c search_path={schema},public"));
    let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
    let pool = Pool::builder(manager).max_size(4).build().unwrap();
    let made = pool.get().await.unwrap().batch_execute(include_str!("../create.sql")).await;
    let ran = match made {
        Ok(()) => tokio::spawn(erased(pool.clone())).await.map_err(|failed| failed.to_string()),
        Err(failed) => Err(format!("{failed:?}")),
    };
    pool.close();
    admin.batch_execute(&format!("DROP SCHEMA {schema} CASCADE")).await.unwrap();
    ran.unwrap();
}
