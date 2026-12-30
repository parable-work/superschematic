//! The parity file's deliveries: what the worker of
//! `@queue() @mcpEvents("deliveries")` does with one message, over HTTP to a
//! receiver of the test's.

use std::sync::{Arc, Mutex};
use std::time::Duration;

use serde_json::{json, Map, Value};
use tokio::io::{AsyncReadExt as _, AsyncWriteExt as _};
use tokio::net::TcpListener;

use super::{attempts, file, hyphenated, subscription_row, text, verifies, File, Kept, World};
use crate::mcp::events::{sign_standard_webhook, StandardWebhookHeaders};
use crate::mcp::events_bridge::McpEventDelivery;
use crate::mcp::tasks::rfc3339_ms;
use crate::mcp::tasks_sql::time_of;
use crate::mcp::webhook_policy::WebhookPolicy;
use crate::orm::store::SqlValue;
use crate::orm::FieldCell;
use crate::worker::WorkerQueue;

/// A POST as the receiver took it.
#[derive(Clone, Debug)]
struct Post {
    path: String,
    headers: StandardWebhookHeaders,
    body: Vec<u8>,
}

/// A receiver on a port of its own that answers each POST with one status.
struct Receiver {
    origin: String,
    posts: Arc<Mutex<Vec<Post>>>,
}

impl Receiver {
    /// The receiver that answers `status`, or, for none, one that takes no
    /// connection.
    async fn start(status: Option<u16>) -> Self {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let origin = format!("http://{}", listener.local_addr().unwrap());
        let posts = Arc::new(Mutex::new(Vec::new()));
        if let Some(status) = status {
            let taken = Arc::clone(&posts);
            tokio::spawn(async move {
                while let Ok((mut stream, _)) = listener.accept().await {
                    if let Some(post) = read_post(&mut stream).await {
                        taken.lock().unwrap().push(post);
                    }
                    let answer = format!(
                        "HTTP/1.1 {status} Answer\r\ncontent-length: 0\r\nconnection: close\r\n\r\n"
                    );
                    let _ = stream.write_all(answer.as_bytes()).await;
                }
            });
        }
        Self { origin, posts }
    }
}

async fn read_post(stream: &mut tokio::net::TcpStream) -> Option<Post> {
    let mut taken = Vec::new();
    let mut chunk = [0_u8; 4096];
    let (head, length) = loop {
        let read = stream.read(&mut chunk).await.ok().filter(|n| *n > 0)?;
        taken.extend_from_slice(&chunk[..read]);
        let Some(end) = taken.windows(4).position(|four| four == b"\r\n\r\n") else {
            continue;
        };
        let head = String::from_utf8_lossy(&taken[..end]).into_owned();
        let length = header(&head, "content-length").parse::<usize>().ok()?;
        break (head, end + 4 + length);
    };
    while taken.len() < length {
        let read = stream.read(&mut chunk).await.ok().filter(|n| *n > 0)?;
        taken.extend_from_slice(&chunk[..read]);
    }
    let body = taken[head.len() + 4..length].to_vec();
    Some(Post {
        path: head.split(' ').nth(1)?.to_owned(),
        headers: StandardWebhookHeaders {
            webhook_id: header(&head, "webhook-id"),
            webhook_timestamp: header(&head, "webhook-timestamp"),
            webhook_signature: header(&head, "webhook-signature"),
        },
        body,
    })
}

fn header(head: &str, name: &str) -> String {
    head.lines()
        .filter_map(|line| line.split_once(':'))
        .find(|(each, _)| each.eq_ignore_ascii_case(name))
        .map(|(_, value)| value.trim().to_owned())
        .unwrap_or_default()
}

/// Puts the message `row` of the subscription on the queue, last touched
/// `at`, or, for one that is due, by the database's own clock: its id and
/// its body.
async fn put_message(
    world: &World,
    subscription: &str,
    row: &Value,
    at: Option<u64>,
) -> (String, Value) {
    let (id, event_id) = (
        uuid::Uuid::new_v4().to_string(),
        uuid::Uuid::new_v4().to_string(),
    );
    let member = |name: &str| row[name].as_str().map(str::to_owned);
    let body = json!({
        "subscriptionId": format!("sub_{}", subscription.replace('-', "")),
        "eventId": event_id,
        "name": row["eventName"],
        "timestamp": "2026-08-01T11:59:00.000Z",
        "data": {"id": "t1", "status": "open"},
        "cursor": row["cursor"],
    });
    let mut columns = vec![
        ("id", "{uuid}", text(&id)),
        ("subscription_id", "{uuid}", text(subscription)),
        ("event_id", "{uuid}", text(&event_id)),
        ("event_name", "?", SqlValue::Text(member("eventName"))),
        ("payload_json", "{json}", text(body.to_string())),
        ("cursor", "?", SqlValue::Text(member("cursor"))),
        ("state", "?", SqlValue::Text(member("state"))),
        attempts(&row["attempts"]),
    ];
    if let Some(at) = at {
        columns.push(("updated_at", "{time}", text(rfc3339_ms(at))));
    }
    world
        .insert("mcp_event_delivery_queue", None, columns)
        .await;
    (id, body)
}

/// Puts the subscriptions row of a case in the table, last touched two hours
/// before the case is: its id.
async fn put_endpoint(world: &World, row: &Value, origin: &str) -> String {
    let id = uuid::Uuid::new_v4().to_string();
    let member = |name: &str| row[name].as_str().map(str::to_owned);
    let sealed = |field: &str| {
        let secret = row[field].as_str()?;
        let cell = FieldCell {
            table: "McpEventSubscription",
            field,
            row: &id,
        };
        Some(world.keys.seal(cell, secret).expect("seal"))
    };
    let made = rfc3339_ms(time_of("2026-08-01T10:00:00Z"));
    let endpoint = row["endpoint"].as_bool().expect("endpoint");
    let flag = match (world.set.on_postgres(), endpoint) {
        (true, true) => "'true'::boolean",
        (true, false) => "'false'::boolean",
        (false, true) => "1",
        (false, false) => "0",
    };
    world
        .insert(
            "mcp_event_subscription",
            None,
            vec![
                ("id", "{uuid}", text(&id)),
                ("caller_subject", "?", text("[\"ada\",null]")),
                ("event_name", "?", text("ticket.changed")),
                (
                    "callback_url",
                    "?",
                    text(format!("{origin}{}", row["callbackPath"].as_str().unwrap())),
                ),
                ("secret", "?", SqlValue::Text(sealed("secret"))),
                ("expires_at", "{time}", SqlValue::Text(member("expiresAt"))),
                ("last_seq", "?", SqlValue::Int(row["lastSeq"].as_i64())),
                ("created_at", "{time}", text(&made)),
                ("updated_at", "{time}", text(&made)),
                (
                    "disabled_at",
                    "{time}",
                    SqlValue::Text(member("disabledAt")),
                ),
                (
                    "disabled_reason",
                    "?",
                    SqlValue::Text(member("disabledReason")),
                ),
                (
                    "previous_secret",
                    "?",
                    SqlValue::Text(sealed("previousSecret")),
                ),
                (
                    "previous_secret_until",
                    "{time}",
                    SqlValue::Text(member("previousSecretUntil")),
                ),
            ],
        )
        .await;
    let sql = world.sql(&format!(
        "UPDATE mcp_event_subscription SET endpoint = {flag} WHERE id = {{uuid}}"
    ));
    let mut client = world.client().await;
    let tx = super::begin(&mut client).await;
    assert_eq!(tx.execute(&sql, &[text(&id)]).await.unwrap(), 1);
    tx.commit().await.unwrap();
    id
}

/// The worker's one take of the queue's due message, as `run_worker` takes
/// it: whether it was there.
async fn take_one<Q>(queue: &Q, deliveries: &crate::mcp::McpWebhookDeliveries, id: &str)
where
    Q: WorkerQueue<Message = McpEventDelivery> + Clone,
{
    let queue = deliveries.worker_queue(queue.clone());
    let claims = queue.claim(5, Duration::from_secs(60)).await.unwrap();
    let [claim] = &claims[..] else {
        panic!("claimed {} messages", claims.len());
    };
    assert_eq!(claim.id, id, "the message that is due");
    match deliveries.deliver(claim.message.clone()).await {
        Ok(()) => queue.complete(&claim.id, &claim.token).await.unwrap(),
        Err(cause) => {
            let cause = cause.to_string();
            queue.fail(&claim.id, &claim.token, &cause).await.unwrap();
        }
    }
}

/// Runs `case` on `world`: how the message, the row and the POST are not as
/// it has them.
async fn delivery(file: &File, world: &World, case: &Value) -> Vec<String> {
    let at = time_of(case["at"].as_str().expect("at"));
    world.at(case["at"].as_str().expect("at"));
    let answer = &case["answer"];
    let status = answer["status"].as_u64().map(|s| u16::try_from(s).unwrap());
    // One that is sent no POST has a receiver that would take it.
    let refuses = answer["refuses"].as_bool().unwrap_or_default();
    let receiver = Receiver::start((!refuses).then(|| status.unwrap_or(204))).await;
    let endpoint = match &case["endpoint"] {
        Value::Null => uuid::Uuid::new_v4().to_string(),
        row => put_endpoint(world, row, &receiver.origin).await,
    };
    for other in case["others"].as_array().into_iter().flatten() {
        put_message(world, &endpoint, other, Some(at - 3_600_000)).await;
    }
    let (id, body) = put_message(world, &endpoint, &case["delivery"], None).await;
    let mut queue = world.queue.clone();
    queue.retries = file.retries;
    let policy = WebhookPolicy {
        allow_insecure_localhost: true,
        ..WebhookPolicy::default()
    };
    let deliveries = world.set.webhook_deliveries(&queue, policy).unwrap();
    let deliveries = deliveries.with_disable_after(file.disable_after);
    match &world.place {
        #[cfg(feature = "sqlite")]
        super::Place::Sqlite(_, dir) => {
            let queue =
                crate::queue::SqliteQueue::<McpEventDelivery>::open(dir.join("mcp.sqlite"), queue)
                    .unwrap();
            take_one(&queue, &deliveries, &id).await;
        }
        #[cfg(feature = "postgres")]
        super::Place::Postgres { pool, .. } => {
            let queue = crate::queue::PostgresQueue::<McpEventDelivery>::new(pool.clone(), queue);
            take_one(&queue, &deliveries, &id).await;
        }
    }

    let mut failures = Vec::new();
    let signed: Vec<&str> = case["signedWith"]
        .as_array()
        .expect("signedWith")
        .iter()
        .map(|secret| secret.as_str().unwrap())
        .collect();
    let posts = receiver.posts.lock().unwrap().clone();
    if posts.len() != usize::from(!signed.is_empty()) {
        failures.push(format!("{} POSTs were made", posts.len()));
    }
    for post in &posts {
        assert_eq!(post.path, case["endpoint"]["callbackPath"]);
        assert_eq!(serde_json::from_slice::<Value>(&post.body).unwrap(), body);
        assert_eq!(post.headers.webhook_id, body["eventId"], "the webhook-id");
        let seconds = i64::try_from(at / 1000).unwrap();
        assert_eq!(post.headers.webhook_timestamp, seconds.to_string());
        let each: Vec<String> = signed
            .iter()
            .map(|secret| {
                let id = &post.headers.webhook_id;
                assert!(
                    verifies(secret, &post.headers, &post.body, seconds),
                    "a receiver with the secret takes it"
                );
                sign_standard_webhook(secret, id, seconds, &post.body)
                    .unwrap()
                    .webhook_signature
            })
            .collect();
        if post.headers.webhook_signature != each.join(" ") {
            failures.push(format!("signed {}", post.headers.webhook_signature));
        }
    }

    let mut kept = Kept::new(file);
    let row = world
        .rows("mcp_event_delivery_queue", "t.id = {uuid}", &[text(&id)])
        .await;
    let row = &row[0];
    let mut got = json!({"state": row["state"], "attempts": row["attempts"]});
    if !row["last_error"].is_null() {
        got["lastError"] = row["last_error"].clone();
    }
    let mut want = case["want"]["delivery"].clone();
    let omits = want.as_object_mut().unwrap().remove("lastErrorOmits");
    for text in omits.iter().flat_map(|omits| omits.as_array().unwrap()) {
        let error = row["last_error"].as_str().unwrap_or_default();
        if error.contains(text.as_str().unwrap()) {
            failures.push(format!("lastError holds {text}: {error}"));
        }
    }
    failures.extend(kept.differs("delivery", &got, &want));
    let want = &case["want"]["endpoint"];
    let got = subscription_row(world, &hyphenated(&endpoint)).await;
    let got = got.map_or(Value::Null, |row| {
        let named = want.as_object().into_iter().flat_map(Map::keys);
        Value::Object(
            named
                .map(|name| (name.clone(), row[name].clone()))
                .collect(),
        )
    });
    failures.extend(kept.differs("endpoint", &got, want));
    failures
}

/// One sent again after a later one was delivered (#821): the endpoint's
/// `lastSeq` never goes back, and its `updatedAt`, which no case of the file
/// names, stays when its owner last changed it.
fn older_than_the_last() -> Value {
    json!({
        "name": "an older one sent again leaves lastSeq where it was",
        "at": "2026-08-01T12:00:00Z",
        "endpoint": {
            "endpoint": true, "callbackPath": "/tickets",
            "secret": "whsec_bmV3LXNlY3JldC1uZXctc2VjcmV0",
            "expiresAt": "9999-12-31T00:00:00Z", "lastSeq": 5,
        },
        "delivery": {"eventName": "ticket.changed", "cursor": "4", "state": "ready", "attempts": 0},
        "answer": {"status": 204},
        "signedWith": ["whsec_bmV3LXNlY3JldC1uZXctc2VjcmV0"],
        "want": {
            "delivery": {"state": "done", "attempts": 1},
            "endpoint": {
                "expiresAt": "9999-12-31T00:00:00Z", "disabledAt": null, "disabledReason": null, "lastSeq": 5,
                // An endpoint's updatedAt is when it was changed, not sent to.
                "updatedAt": "2026-08-01T10:00:00Z",
            },
        },
    })
}

/// Two deaths past the endpoint's `lastSeq` and one at it, which enabling an
/// endpoint leaves behind: the one at it counts no more (#821).
fn one_dead_at_the_last(file: &File) -> Value {
    let named = |case: &&Value| {
        let name = case["name"].as_str().unwrap();
        name.starts_with("a delivered one between them")
    };
    let mut case = file.deliveries.iter().find(named).unwrap().clone();
    case["name"] = json!("one that died at lastSeq counts no more");
    case["endpoint"]["lastSeq"] = json!(6);
    case["want"]["endpoint"]["lastSeq"] = json!(6);
    case
}

async fn deliveries<F, W>(world: F)
where
    F: Fn() -> W,
    W: std::future::Future<Output = World>,
{
    let mut file = file();
    let own = [older_than_the_last(), one_dead_at_the_last(&file)];
    file.deliveries.extend(own);
    let mut failures = Vec::new();
    for case in &file.deliveries {
        let world = world().await;
        for failed in delivery(&file, &world, case).await {
            failures.push(format!("{}: {failed}", case["name"]));
        }
        world.close().await;
    }
    assert!(failures.is_empty(), "\n{}", failures.join("\n"));
}

#[cfg(feature = "sqlite")]
#[tokio::test(flavor = "multi_thread")]
async fn the_deliveries_on_sqlite() {
    let file = file();
    deliveries(|| {
        let world = World::sqlite(&file, false);
        async move { world }
    })
    .await;
}

#[cfg(feature = "postgres")]
#[tokio::test(flavor = "multi_thread")]
async fn the_deliveries_on_postgres() {
    let Some(url) = super::postgres_url() else {
        return;
    };
    let file = &file();
    let url = &url;
    deliveries(|| World::postgres(file, false, url)).await;
}
