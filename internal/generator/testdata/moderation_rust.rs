//! The routes @moderationOperations generates (#931) end to end in the Rust
//! server, run by TestRustModerationEndToEndOnSQLite: the generated router
//! of fixture-moderation-api over fixture-moderation-db's repositories, on a
//! SQLite file. The cases are the TypeScript server's (tsrestgen's
//! moderation_runtime.test.ts), and testdata/moderation_go.go's.
//!
//! A request names its caller in its Authorization header, a user as
//! `<subject>:<permissions>`.

use std::collections::BTreeMap;
use std::path::PathBuf;
use std::sync::{Arc, Mutex};
use std::time::{SystemTime, UNIX_EPOCH};

use api::runtime::moderation::sqlite::{SqliteModerationService, SqliteServiceOptions};
use api::runtime::moderation::{AuthenticatorOptions, ModerationAuthenticator, TargetConfig};
use api::runtime::orm::sqlite::{rusqlite, Database};
use api::runtime::{bearer_token, ApiError, Authenticator, Principal};
use api::{build_router, Handlers, Implementations};
use async_trait::async_trait;
use axum::body::Body;
use axum::Router;
use http::{Method, Request};
use http_body_util::BodyExt;
use rusqlite::Connection;
use serde_json::{json, Value};
use tower::ServiceExt;

const BASE62: &[u8; 62] = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";

/// A hyphenated UUID in its wire form, base62.
fn wire(id: &str) -> String {
    let mut number = u128::from_str_radix(&id.replace('-', ""), 16).unwrap();
    let mut digits = Vec::new();
    while number > 0 {
        digits.push(BASE62[(number % 62) as usize]);
        number /= 62;
    }
    digits.reverse();
    String::from_utf8(digits).unwrap()
}

fn hyphenated(n: u32) -> String {
    format!("00000000-0000-4000-8000-{n:012x}")
}

fn uuid(n: u32) -> String {
    wire(&hyphenated(n))
}

/// Reads a token's caller.
struct Callers;

#[async_trait]
impl Authenticator for Callers {
    async fn authenticate(&self, request: &http::request::Parts) -> Result<Option<Principal>, ApiError> {
        Ok(bearer_token(&request.headers).map(|token| {
            let (who, held) = token.split_once(':').unwrap_or((token, ""));
            Principal::new(who, held.split(',').filter(|permission| !permission.is_empty()))
        }))
    }
}

fn target(name: &str, key: &str, reasons: &[&str], tombstone: &str) -> (String, TargetConfig) {
    let config = TargetConfig {
        table: name.to_owned(),
        sql_table: name.to_lowercase(),
        key_column: key.to_owned(),
        reasons: reasons.iter().map(|reason| (*reason).to_owned()).collect(),
        moderator_permission: "moderation.act".to_owned(),
        escalate_permission: Some("moderation.escalate".to_owned()),
        owner_permission: Some("moderation.owner".to_owned()),
        tombstone_field: tombstone.to_owned(),
        author_field: "createdBy".to_owned(),
        author_column: "created_by".to_owned(),
    };
    (name.to_owned(), config)
}

struct App {
    router: Router,
    connection: Arc<Mutex<Connection>>,
    dir: PathBuf,
    reader: String,
    other: String,
    moderator: String,
}

impl Drop for App {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.dir);
    }
}

impl App {
    fn open() -> Self {
        let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
        let dir = std::env::temp_dir().join(format!("moderation-rust-{nanos}"));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("moderation.sqlite");
        let connection = Connection::open(&path).unwrap();
        connection.execute_batch(include_str!("../create.sql")).unwrap();
        let connection = Arc::new(Mutex::new(connection));
        let service = SqliteModerationService::new(SqliteServiceOptions {
            connection: Arc::clone(&connection),
            reports_table: "moderation_report".to_owned(),
            restrictions_table: "moderation_restriction".to_owned(),
            audit_table: "moderation_decision".to_owned(),
            escalations_table: Some("platform_escalation_queue".to_owned()),
            targets: BTreeMap::from([
                target("Post", "id", &["spam", "harassment"], "body"),
                target("Topic", "slug", &["spam"], "about"),
            ]),
            read_target: None,
            permissions_of: None,
            memory_store: None,
            notifier: None,
            clock: None,
            on_best_effort_err: None,
        });
        let authenticator = Arc::new(ModerationAuthenticator::new(service.reader(), Arc::new(Callers), AuthenticatorOptions::default()));
        let database = Arc::new(Database::open(&path).unwrap());
        let implementations = Implementations::new(Handlers { authenticator }, database, Arc::new(service));
        Self {
            router: build_router(implementations),
            connection,
            dir,
            reader: uuid(0xb1),
            other: uuid(0xb2),
            moderator: format!("{}:moderation.act,moderation.escalate", uuid(0xc1)),
        }
    }

    async fn call(&self, method: Method, path: &str, as_: &str, body: Option<Value>) -> (u16, Value) {
        let mut request = Request::builder()
            .method(method)
            .uri(format!("/api/{path}"))
            .header(http::header::AUTHORIZATION, format!("Bearer {as_}"));
        let body = match body {
            Some(body) => {
                request = request.header(http::header::CONTENT_TYPE, "application/json");
                Body::from(body.to_string())
            }
            None => Body::empty(),
        };
        let response = self.router.clone().oneshot(request.body(body).unwrap()).await.unwrap();
        let status = response.status().as_u16();
        let bytes = response.into_body().collect().await.unwrap().to_bytes();
        (status, serde_json::from_slice(&bytes).unwrap())
    }

    async fn refused(&self, method: Method, path: &str, as_: &str, body: Option<Value>) -> (u16, Value) {
        let (status, body) = self.call(method, path, as_, body).await;
        (status, body["code"].clone())
    }

    /// The data of a call that succeeds.
    async fn ok(&self, method: Method, path: &str, as_: &str, body: Option<Value>) -> Value {
        let (status, body) = self.call(method.clone(), path, as_, body).await;
        assert_eq!(status, 200, "{method} {path} answered {body}");
        body["data"].clone()
    }

    async fn get(&self, path: &str, as_: &str) -> Value {
        self.ok(Method::GET, path, as_, None).await
    }

    async fn post(&self, author: u32) -> String {
        let row = self.ok(Method::POST, "posts", &uuid(author), Some(json!({"body": "hello"}))).await;
        text(&row["id"])
    }

    async fn report(&self, id: &str, as_: &str, body: Value) -> String {
        let receipt = self.ok(Method::POST, &format!("post/{id}/report"), as_, Some(body)).await;
        text(&receipt["reportId"])
    }

    /// A moderator's decision about a post, or what `body` says.
    async fn act(&self, body: Value) -> Value {
        let mut full = json!({"targetType": "Post", "sanitizedReason": "rules"});
        for (name, value) in body.as_object().unwrap() {
            full[name] = value.clone();
        }
        self.ok(Method::POST, "moderation/act", &self.moderator, Some(full)).await
    }

    async fn queue(&self, query: &str) -> Vec<Value> {
        let page = self.get(&format!("moderation/queue?limit=100{query}"), &self.moderator).await;
        page["items"].as_array().unwrap().clone()
    }

    /// The queue's item of a target, or null.
    async fn queued(&self, id: &str) -> Value {
        self.queue("").await.into_iter().find(|item| item["targetId"] == id).unwrap_or_default()
    }

    /// The columns of the first row `sql` reads, each a text.
    fn row(&self, sql: &str) -> Vec<String> {
        let connection = self.connection.lock().unwrap();
        let mut statement = connection.prepare(sql).unwrap();
        let columns = statement.column_count();
        statement.query_row([], |row| (0..columns).map(|i| row.get(i)).collect()).unwrap()
    }
}

fn text(value: &Value) -> String {
    value.as_str().unwrap_or_else(|| panic!("{value} is no text")).to_owned()
}

/// Removes a member a test cannot foretell.
fn taken(from: &mut Value, name: &str) -> String {
    text(&from.as_object_mut().unwrap().remove(name).unwrap_or_default())
}

fn is_wire(id: &str) -> bool {
    (20..=22).contains(&id.len()) && id.bytes().all(|digit| BASE62.contains(&digit))
}

fn is_time(text: &str) -> bool {
    text.len() >= 20 && text.as_bytes()[10] == b'T' && text.ends_with('Z')
}

fn case(name: &str) {
    println!("case: {name}");
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn moderation() {
    let app = App::open();
    let (reader, other, moderator) = (&app.reader, &app.other, &app.moderator);
    let spam = || json!({"reason": "spam"});

    let id = app.post(0xa1).await;
    let path = format!("post/{id}/report");
    let mut receipt = app.ok(Method::POST, &path, reader, Some(json!({"reason": "spam", "note": "look"}))).await;
    assert!(is_wire(&taken(&mut receipt, "reportId")));
    assert_eq!(receipt, json!({"status": "open"}));
    assert_eq!(app.refused(Method::POST, &path, reader, Some(spam())).await, (409, json!("duplicate_report")));
    let nowhere = format!("post/{}/report", uuid(0xff));
    assert_eq!(app.refused(Method::POST, &nowhere, reader, Some(spam())).await.0, 404);
    case("a post is reported by the id its route carries");

    let id = app.post(0xa2).await;
    let first = app.report(&id, reader, json!({"reason": "spam", "note": "look"})).await;
    let second = app.report(&id, other, json!({"reason": "harassment"})).await;
    let mut page = app.get("moderation/queue?targetType=Post&limit=100", moderator).await;
    assert_eq!(page.as_object().unwrap().keys().collect::<Vec<_>>(), ["items", "next"]);
    let items = page["items"].as_array_mut().unwrap();
    let item = items.iter_mut().find(|item| item["targetId"] == id.as_str()).unwrap();
    let reports = item["reports"].as_array_mut().unwrap();
    reports.sort_by_key(|report| std::cmp::Reverse(text(&report["reason"])));
    for report in reports {
        assert!(is_time(&taken(report, "createdAt")));
    }
    assert!(is_time(&taken(item, "latestReportedAt")));
    assert_eq!(taken(item, "targetAuthorId"), hyphenated(0xa2));
    assert_eq!(
        *item,
        json!({
            "targetType": "Post",
            "targetId": id,
            "reportCount": 2,
            "reasons": ["harassment", "spam"],
            "reports": [
                {"id": first, "reporterId": reader, "reason": "spam", "note": "look"},
                {"id": second, "reporterId": other, "reason": "harassment"},
            ],
            "authorHistory": {"priorRestrictionsCount": 0},
        })
    );
    assert_eq!(app.queue("&targetType=Topic").await, Vec::<Value>::new());
    assert_eq!(app.refused(Method::GET, "moderation/queue", reader, None).await.0, 403);
    case("the queue lists a reported post as it is declared");

    let id = app.post(0xa3).await;
    let report = app.report(&id, reader, spam()).await;
    let mut decision = app.act(json!({"targetId": id, "action": "ban"})).await;
    assert!(is_wire(&taken(&mut decision, "decisionId")));
    assert!(is_wire(&taken(&mut decision, "restrictionId")));
    assert_eq!(decision, json!({"action": "ban", "targetType": "Post", "targetId": id, "resolvedReportIds": [report]}));
    assert_eq!(app.refused(Method::GET, &format!("posts/{id}"), &uuid(0xa3), None).await, (403, json!("account_banned")));
    assert_eq!(app.queued(&id).await, Value::Null);
    assert_eq!(app.row(&format!("SELECT status FROM moderation_report WHERE target_id = '{id}'")), ["resolved"]);
    assert_eq!(app.row("SELECT principal_id FROM moderation_restriction WHERE kind = 'ban'"), [hyphenated(0xa3)]);
    case("a ban by the post's id holds its author");

    let id = app.post(0xa4).await;
    app.report(&id, reader, spam()).await;
    app.act(json!({"targetId": id, "action": "remove"})).await;
    let seen = app.get(&format!("posts/{id}"), reader).await;
    assert_eq!(seen["body"], Value::Null, "{seen}");
    assert!(is_time(&text(&seen["moderationRemovedAt"])));
    assert_eq!(app.get(&format!("posts/{id}"), moderator).await["body"], "hello");
    case("a removal by the post's id masks it to its readers");

    let id = app.post(0xa5).await;
    app.report(&id, reader, spam()).await;
    app.report(&id, other, json!({"reason": "harassment"})).await;
    let item = app.queued(&id).await;
    let named = item["reports"].as_array().unwrap().iter().find(|report| report["reporterId"] == other.as_str()).unwrap();
    let decision = app.act(json!({"targetId": id, "action": "dismiss", "reportIds": [named["id"]]})).await;
    assert_eq!(decision["resolvedReportIds"], json!([named["id"]]));
    let item = app.queued(&id).await;
    let left: Vec<&Value> = item["reports"].as_array().unwrap().iter().map(|report| &report["reporterId"]).collect();
    assert_eq!(left, [reader]);
    case("a decision resolves the reports it names, by the ids the queue carries");

    let id = app.post(0xa6).await;
    let report = app.report(&id, reader, spam()).await;
    let held = app.row(&format!("SELECT id FROM post WHERE created_by = '{}'", hyphenated(0xa6))).remove(0);
    assert_eq!(wire(&held), id);
    let update = format!("UPDATE moderation_report SET target_id = '{held}' WHERE target_id = '{id}'");
    app.connection.lock().unwrap().execute_batch(&update).unwrap();
    assert_eq!(app.act(json!({"targetId": id, "action": "dismiss"})).await["resolvedReportIds"], json!([report]));
    case("a decision resolves a report that holds the post's id hyphenated");

    let id = app.post(0xa7).await;
    app.report(&id, reader, spam()).await;
    let escalated = app.act(json!({"targetId": id, "action": "escalate", "internalNote": "urgent"})).await;
    let mut message = app.row("SELECT id, state, target_id, escalated_by, reason, internal_note, target_snapshot FROM platform_escalation_queue");
    let snapshot: Value = serde_json::from_str(&message.pop().unwrap()).unwrap();
    assert_eq!(snapshot["body"], "hello");
    message[0] = wire(&message[0]);
    assert_eq!(json!(message), json!([escalated["escalationId"], "ready", id, uuid(0xc1), "rules", "urgent"]));
    let mut timeout = app.act(json!({"targetId": id, "action": "timeout", "durationSeconds": 3600})).await;
    assert!(is_time(&taken(&mut timeout, "expiresAt")));
    let again = app.refused(Method::POST, "posts", &uuid(0xa7), Some(json!({"body": "again"}))).await;
    assert_eq!(again, (403, json!("account_timed_out")));
    app.report(&id, other, spam()).await;
    let mut history = app.queued(&id).await["authorHistory"].clone();
    assert!(is_time(&taken(&mut history, "activeRestrictionExpiresAt")));
    assert_eq!(history, json!({"priorRestrictionsCount": 1, "activeRestrictionKind": "timeout"}));
    case("a timeout says when it ends, and an escalation names its message");

    // Both are shaped as one base62 UUID.
    for slug in ["7", "007"] {
        app.ok(Method::POST, "topics", &uuid(0xa8), Some(json!({"slug": slug, "about": slug}))).await;
    }
    app.ok(Method::POST, "topic/007/report", reader, Some(spam())).await;
    assert_eq!(app.refused(Method::POST, "topic/07/report", reader, Some(spam())).await.0, 404);
    assert_eq!(app.queued("007").await["targetType"], "Topic");
    let dismissed = app.act(json!({"targetType": "Topic", "targetId": "7", "action": "dismiss"})).await;
    assert_eq!(dismissed["resolvedReportIds"], json!([]));
    let removed = app.act(json!({"targetType": "Topic", "targetId": "007", "action": "remove"})).await;
    assert_eq!(removed["resolvedReportIds"].as_array().unwrap().len(), 1);
    assert_eq!(app.get("topics/7", reader).await["about"], "7");
    assert_eq!(app.get("topics/007", reader).await["about"], Value::Null);
    case("a topic keyed by a text is reported, listed and removed by it");

    let mut ids = Vec::new();
    for _ in 0..3 {
        let id = app.post(0xa9).await;
        app.report(&id, reader, spam()).await;
        ids.insert(0, id);
        // A report's time is to the millisecond.
        tokio::time::sleep(std::time::Duration::from_millis(5)).await;
    }
    let all: Vec<String> = app.queue("").await.iter().map(|item| text(&item["targetId"])).collect();
    assert_eq!(all[..3], ids);
    let (mut paged, mut query) = (Vec::new(), String::new());
    loop {
        let page = app.get(&format!("moderation/queue?limit=1{query}"), moderator).await;
        let items = page["items"].as_array().unwrap();
        assert_eq!(items.len(), 1);
        paged.push(text(&items[0]["targetId"]));
        let Some(next) = page["next"].as_str() else { break };
        query = format!("&cursor={next}");
    }
    assert_eq!(paged, all);
    assert_eq!(app.refused(Method::GET, "moderation/queue?cursor=nope", moderator, None).await.0, 400);
    case("the queue is read a page at a time");
}
