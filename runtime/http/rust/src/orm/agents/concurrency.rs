//! Concurrent external hooks and steering on one Postgres run (#1485).

use std::future::Future;
use std::sync::{Arc, OnceLock};
use std::time::Duration;

use serde_json::{json, Value};
use tokio::time::timeout;

use super::dispatcher::{Agents, SteeringMessage};
use crate::orm::postgres::{deadpool_postgres, Tables};
use crate::orm::{Definition, Error, Values};
use crate::queue::QueueDefinition;

use deadpool_postgres::{tokio_postgres, Pool};

fn definition() -> Result<&'static Definition, Error> {
    static DEFINITION: OnceLock<Definition> = OnceLock::new();
    Ok(DEFINITION.get_or_init(|| {
        let columns = "id, reads, untrusted_calls, transcript, input, transcript_object";
        let mut tables = vec![json!({
            "name": "AgentRun", "agents": "runs", "table": "agent_run", "key": "id",
            "columns": [
                {"name":"id","column":"id","qualified":"agent_run.id","key":true,"filter":["eq"]},
                {"name":"reads","column":"reads"},
                {"name":"untrustedCalls","column":"untrusted_calls","json":true},
                {"name":"transcript","column":"transcript","json":true},
                {"name":"input","column":"input","json":true},
                {"name":"transcriptObject","column":"transcript_object"}
            ],
            "statements": {
                "columns": columns,
                "findOne": "SELECT %s FROM agent_run%s%s LIMIT 1",
                "getOne": format!("SELECT {columns} FROM agent_run WHERE id = $1"),
                "update": "UPDATE agent_run SET %s WHERE id = $%d",
                "returning": format!(" RETURNING {columns}")
            }
        })];
        for column in tables[0]["columns"].as_array_mut().unwrap() {
            column["qualified"] =
                json!(format!("agent_run.{}", column["column"].as_str().unwrap()));
        }
        // The dispatcher requires descriptors for its other parts, but these
        // hook calls touch only the run table.
        for part in ["definitions", "controls", "policies", "approvals"] {
            tables.push(json!({
                "name":part, "agents":part, "table":part, "key":"id",
                "columns":[{"name":"id","column":"id","key":true}], "statements":{}
            }));
        }
        Definition::parse(
            &json!({
                "dialect": "postgres", "defaultLimit": 100, "tables": tables,
                "clauses": {
                    "eq":"%s = $%d", "ne":"", "gt":"", "gte":"", "lt":"", "lte":"",
                    "ilike":"", "in":"", "noneOf":"", "isNull":"", "isNotNull":"",
                    "search":"", "exists":"", "notExists":"", "set":"%s = $%d",
                    "setNull":"%s = NULL", "pageKey":"", "placeholder":"$%d", "or":" OR ",
                    "group":"(%s)", "where":" WHERE ", "and":" AND ", "orderBy":"",
                    "orderTerm":"", "limit":"", "offset":"", "changed":"", "never":"", "null":""
                }
            })
            .to_string(),
        )
        .unwrap()
    }))
}

fn requests() -> QueueDefinition {
    QueueDefinition::parse(&json!({
        "name":"AgentRunRequest", "table":"requests", "fields":[],
        "retries":1, "backoffSeconds":1, "maxBackoffSeconds":1, "leaseSeconds":1, "retainSeconds":0,
        "statements":{
            "insert":"SELECT 1", "expire":"SELECT 1", "claim":"SELECT 1", "complete":"SELECT 1",
            "fail":"SELECT 1", "extend":"SELECT 1", "release":"SELECT 1", "prune":"SELECT 1"
        }
    }).to_string()).unwrap()
}

// Hold the row until two *other* sessions have reached their locking
// statement. An unlocked SELECT would let both compute from the old value
// and reach UPDATE before either can write. No timing assumptions.
async fn contend<A: Future, B: Future>(pool: &Pool, a: A, b: B) -> (A::Output, B::Output) {
    let mut client = pool.get().await.unwrap();
    let tx = client.transaction().await.unwrap();
    tx.query_one("SELECT id FROM agent_run FOR UPDATE", &[])
        .await
        .unwrap();
    let release = async {
        timeout(Duration::from_secs(10), async {
            loop {
                let count: i64 = tx
                    .query_one(
                        "SELECT count(DISTINCT pid) FROM pg_locks
                     WHERE relation = 'agent_run'::regclass AND pid <> pg_backend_pid()
                       AND mode IN ('RowShareLock', 'RowExclusiveLock') AND granted",
                        &[],
                    )
                    .await
                    .unwrap()
                    .get(0);
                if count == 2 {
                    break;
                }
                tokio::task::yield_now().await;
            }
        })
        .await
        .expect("two sessions contending for the run");
        tx.commit().await.unwrap();
    };
    let (a, b, ()) = tokio::join!(a, b, release);
    (a, b)
}

#[tokio::test]
async fn concurrent_run_updates_keep_counters_entries_and_steering() {
    concurrent_updates(false).await;
}

#[tokio::test]
async fn competing_spills_keep_every_winner_and_discard_private_losing_segments() {
    concurrent_updates(true).await;
}

async fn concurrent_updates(spill: bool) {
    let Some(url) = std::env::var("SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL")
        .ok()
        .filter(|url| !url.is_empty())
    else {
        eprintln!("skipped: SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL is unset");
        return;
    };
    let schema = format!("agents_{}", uuid::Uuid::new_v4().simple());
    let mut config: tokio_postgres::Config = url.parse().unwrap();
    config.options(format!("-c search_path={schema}"));
    let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
    let pool = Pool::builder(manager).max_size(4).build().unwrap();
    pool.get()
        .await
        .unwrap()
        .batch_execute(&format!(
            "CREATE SCHEMA {schema};
         CREATE TABLE agent_run (id text PRIMARY KEY, reads bigint, untrusted_calls jsonb,
                                 transcript jsonb, input jsonb, transcript_object text);
         INSERT INTO agent_run VALUES ('one', 7, '[]', '[]', '{{\"keep\":true}}', NULL);"
        ))
        .await
        .unwrap();
    let agents = Agents::new(
        Tables::new(pool.clone(), definition),
        requests(),
        "https://example.test/agents",
    )
    .unwrap();
    let bucket = Arc::new(crate::bucket::InMemoryBucket::default());
    let agents = if spill {
        agents
            .with_transcript_bucket(bucket.clone())
            .with_live_transcript_threshold(2)
    } else {
        agents
    };
    let args = Values::new();
    let call = |id| {
        agents.record_call(
            "one",
            "read",
            &args,
            "done",
            Some(id),
            &[("reads", 1)],
            true,
            false,
        )
    };
    let (a, b) = contend(&pool, call("a"), call("b")).await;
    a.unwrap();
    b.unwrap();
    let note = |text: &str| agents.append("one", vec![json!({"kind":"note","content":text})]);
    let (a, b) = contend(&pool, note("left"), note("right")).await;
    a.unwrap();
    b.unwrap();
    let steer = |message: &str| {
        agents.append_steering(
            "one",
            SteeringMessage {
                message: message.to_owned(),
                ..SteeringMessage::default()
            },
        )
    };
    let (a, b) = contend(&pool, steer("first"), steer("second")).await;
    let row = agents.run_row("one").await.unwrap().unwrap();
    let head = agents.run_head("one").await.unwrap().unwrap();
    assert_eq!(head["reads"], 9);
    assert!(!head.contains_key("transcript"));
    let entries = agents.load_transcript("one").await.unwrap();
    pool.get()
        .await
        .unwrap()
        .batch_execute(&format!("DROP SCHEMA {schema} CASCADE"))
        .await
        .unwrap();

    assert_eq!(row["reads"], 9);
    assert_eq!(row["untrustedCalls"], json!(["a", "b"]));
    check_entries(&row, &entries, spill, &bucket);
    assert_eq!(row["input"]["keep"], Value::Bool(true));
    let mut sent = [a.unwrap(), b.unwrap()];
    sent.sort_by_key(|m| m.seq);
    assert_eq!([sent[0].seq, sent[1].seq], [1, 2]);
    assert_eq!(Agents::steering_of(&row), sent);
}

fn check_entries(
    row: &Values,
    entries: &[Value],
    spill: bool,
    bucket: &crate::bucket::InMemoryBucket,
) {
    if spill {
        assert!(row.get("transcript").is_none_or(Value::is_null));
        let objects = bucket.raw_names();
        assert_eq!(
            objects.len(),
            5,
            "two inline entries spill as one, then four more"
        );
        assert!(objects
            .iter()
            .all(|k| k.starts_with("agent-runs/one/live/")));
    } else {
        assert_eq!(row["transcript"], json!(entries));
    }
    assert_eq!(entries.len(), 6);
    for id in ["a", "b"] {
        assert!(entries.iter().any(|e| e["ref"] == id));
    }
    for text in ["left", "right"] {
        assert!(entries.iter().any(|e| e["content"] == text));
    }
}
