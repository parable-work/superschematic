//! The batches (#819) and the export (#820) of fixture-batch-op-api end to
//! end in the Rust server, run by TestRustBatchOpEndToEnd and
//! TestRustBatchOpEndToEndOnSQLite: its generated router over
//! fixture-batch-op-db's repositories, on the database the store module
//! opens. The cases are the TypeScript server's (tsrestgen's
//! batch_op_runtime.test.ts), and testdata/batch_op_go.go's.
//!
//! A request names its caller in its Authorization header, a user as
//! `<subject>:<permissions>`.

mod store;

use std::collections::HashMap;
use std::sync::{Arc, Mutex};

use api::runtime::{bearer_token, ApiError, Authenticator, Principal};
use api::{build_router, Handlers};
use async_trait::async_trait;
use axum::body::Body;
use axum::Router;
use http::{HeaderMap, Method, Request, Response};
use http_body_util::BodyExt;
use serde_json::{json, Value};
use store::Store;
use tower::ServiceExt;

const BASE62: &[u8; 62] = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";

/// A UUID in its wire form, base62.
fn wire(mut number: u128) -> String {
    let mut digits = Vec::new();
    while number > 0 {
        digits.push(BASE62[(number % 62) as usize]);
        number /= 62;
    }
    digits.reverse();
    String::from_utf8(digits).unwrap()
}

/// The UUID of the wire form `text`, hyphenated.
fn hyphenated(text: &str) -> String {
    let number = text.bytes().fold(0u128, |number, digit| {
        number * 62 + BASE62.iter().position(|known| *known == digit).unwrap() as u128
    });
    let hex = format!("{number:032x}");
    [&hex[..8], &hex[8..12], &hex[12..16], &hex[16..20], &hex[20..]].join("-")
}

/// The UUID 00000000-0000-4000-8000-<n> in its wire form.
fn uuid(n: u128) -> String {
    wire((0x4000u128 << 64) | (0x8000u128 << 48) | n)
}

/// Reads a token's caller, with the permissions `changed` holds for its
/// subject now: none is a subject that is signed out.
#[derive(Clone, Default)]
struct Callers {
    changed: Arc<Mutex<HashMap<String, Option<&'static str>>>>,
}

#[async_trait]
impl Authenticator for Callers {
    async fn authenticate(&self, request: &http::request::Parts) -> Result<Option<Principal>, ApiError> {
        Ok(bearer_token(&request.headers).and_then(|token| {
            let (who, held) = token.split_once(':').unwrap_or((token, ""));
            let held = self.changed.lock().unwrap().get(who).copied().unwrap_or(Some(held))?;
            Some(Principal::new(who, held.split(',').filter(|permission| !permission.is_empty())))
        }))
    }
}

#[derive(Debug)]
struct Answer {
    status: u16,
    headers: HeaderMap,
    body: Value,
}

struct App {
    router: Router,
    store: Store,
    owner: String,
    guest: String,
}

/// What a task everyone edits, one everyone reads and only its owner edits,
/// and one only its owner reads are shared with.
fn shared() -> Value {
    json!({"audience": "everyone", "audienceEveryone": "edit"})
}

fn read_only() -> Value {
    json!({"audience": "everyone", "audienceEveryone": "read"})
}

fn unshared() -> Value {
    json!({"audience": "named", "audienceNamed": []})
}

const BATCH_UPDATE: &str = "tasks/batch-update-task";

impl App {
    async fn send(&self, method: Method, path: &str, as_: &str, body: Option<&Value>, key: Option<&str>) -> Response<Body> {
        let mut request = Request::builder()
            .method(method)
            .uri(format!("/api/{path}"))
            .header(http::header::AUTHORIZATION, format!("Bearer {as_}"));
        if let Some(key) = key {
            request = request.header("Idempotency-Key", key);
        }
        let body = match body {
            Some(body) => {
                request = request.header(http::header::CONTENT_TYPE, "application/json");
                Body::from(body.to_string())
            }
            None => Body::empty(),
        };
        self.router.clone().oneshot(request.body(body).unwrap()).await.unwrap()
    }

    async fn keyed(&self, method: Method, path: &str, as_: &str, body: Option<&Value>, key: Option<&str>) -> Answer {
        let response = self.send(method, path, as_, body, key).await;
        let (status, headers) = (response.status().as_u16(), response.headers().clone());
        let bytes = response.into_body().collect().await.unwrap().to_bytes();
        let body = serde_json::from_slice(&bytes).unwrap();
        Answer { status, headers, body }
    }

    async fn call(&self, method: Method, path: &str, as_: &str, body: Option<Value>) -> Answer {
        self.keyed(method, path, as_, body.as_ref(), None).await
    }

    async fn post(&self, path: &str, as_: &str, body: Value) -> Answer {
        self.call(Method::POST, path, as_, Some(body)).await
    }

    /// The data of a call that succeeds.
    async fn ok(&self, method: Method, path: &str, as_: &str, body: Option<Value>) -> Value {
        let answer = self.call(method.clone(), path, as_, body).await;
        assert_eq!(answer.status, 200, "{method} {path} answered {}", answer.body);
        answer.body["data"].clone()
    }

    /// The result of an MCP request its owner makes.
    async fn mcp(&self, method: &str, params: Value) -> Value {
        let message = json!({"jsonrpc": "2.0", "id": 1, "method": method, "params": params});
        let request = Request::post("/api/mcp")
            .header(http::header::AUTHORIZATION, format!("Bearer {}", self.owner))
            .header(http::header::CONTENT_TYPE, "application/json")
            .header(http::header::ACCEPT, "application/json, text/event-stream")
            .body(Body::from(message.to_string()))
            .unwrap();
        let response = self.router.clone().oneshot(request).await.unwrap();
        let bytes = response.into_body().collect().await.unwrap().to_bytes();
        let text = String::from_utf8(bytes.to_vec()).unwrap();
        let answer = text.find('{').and_then(|start| text[start..].lines().next()).unwrap_or(&text);
        let answer: Value = serde_json::from_str(answer).unwrap_or_else(|_| panic!("{method}: {text}"));
        assert!(answer["result"].is_object(), "{method}: {answer}");
        answer["result"].clone()
    }

    async fn board(&self) -> String {
        key(&self.ok(Method::POST, "boards", &self.owner, Some(json!({"name": "Board"}))).await)
    }

    /// A task of `board`, shared as `sharing` says.
    async fn task(&self, board: &str, title: &str, sharing: Value) -> String {
        let mut body = json!({"title": title});
        for (name, value) in sharing.as_object().unwrap() {
            body[name] = value.clone();
        }
        key(&self.ok(Method::POST, &format!("boards/{board}/tasks"), &self.owner, Some(body)).await)
    }

    /// Tasks of `board` its owner alone holds.
    async fn tasks(&self, board: &str, titles: &[&str]) -> Vec<String> {
        let mut keys = Vec::new();
        for title in titles {
            keys.push(self.task(board, title, json!({})).await);
        }
        keys
    }

    async fn field(&self, name: &str, tasks: &[&String]) -> Value {
        let mut values = Vec::new();
        for task in tasks {
            values.push(self.ok(Method::GET, &format!("tasks/{task}"), &self.owner, None).await[name].clone());
        }
        Value::Array(values)
    }

    async fn export(&self, board: &str, query: &str, as_: &str) -> Response<Body> {
        self.send(Method::GET, &format!("boards/{board}/tasks/export-tasks{query}"), as_, None, None).await
    }
}

fn key(row: &Value) -> String {
    row["id"].as_str().unwrap().to_owned()
}

/// What a problem says of the row, without its request.
fn said(problem: &Value) -> Value {
    let mut problem = problem.clone();
    let members = problem.as_object_mut().unwrap();
    members.retain(|name, _| !["type", "requestId", "instance"].contains(&name.as_str()));
    problem
}

fn oks(data: &Value) -> Vec<bool> {
    data["results"].as_array().unwrap().iter().map(|row| row["ok"].as_bool().unwrap()).collect()
}

async fn lines(response: Response<Body>) -> Vec<Value> {
    let bytes = response.into_body().collect().await.unwrap().to_bytes();
    let text = String::from_utf8(bytes.to_vec()).unwrap();
    assert!(text.ends_with('\n'), "{text}");
    text.lines().map(|line| serde_json::from_str(line).unwrap()).collect()
}

/// The next lines of an export, as its server sends them; none at its end.
async fn chunk(body: &mut Body) -> Option<String> {
    let frame = body.frame().await?.unwrap();
    Some(String::from_utf8(frame.into_data().unwrap().to_vec()).unwrap())
}

fn titles(rows: &[Value]) -> Vec<&str> {
    rows.iter().filter_map(|row| row["title"].as_str()).collect()
}

fn case(name: &str) {
    println!("case: {name}");
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn batches_and_an_export() {
    let store = Store::open().await;
    let callers = Callers::default();
    let router = build_router(store.implementations(Handlers { authenticator: Arc::new(callers.clone()) }));
    let guest_id = uuid(0xa2);
    let app = App {
        router,
        store,
        owner: format!("{}:tasks.read,tasks.write", uuid(0xa1)),
        guest: format!("{guest_id}:tasks.read,tasks.write"),
    };
    let (owner, guest) = (&app.owner, &app.guest);
    // A key no row holds.
    let nowhere = uuid(0xff);

    let board = app.board().await;
    let [a, b, c] = &app.tasks(&board, &["a", "b", "c"]).await[..] else { unreachable!() };
    let data = app.ok(Method::POST, BATCH_UPDATE, owner, Some(json!({"ids": [c, a, b], "input": {"note": "all"}}))).await;
    let rows: Vec<Value> = data["results"]
        .as_array()
        .unwrap()
        .iter()
        .map(|row| json!([row["id"], row["ok"], row["value"]["title"], row["value"]["note"], row.get("problem")]))
        .collect();
    assert_eq!(json!(rows), json!([[c, true, "c", "all", null], [a, true, "a", "all", null], [b, true, "b", "all", null]]));
    case("a batch writes each row, and answers each in the order asked");

    let (a, b, c) = (app.task(&board, "a", shared()).await, app.task(&board, "b", read_only()).await, app.task(&board, "c", shared()).await);
    let alone = app.call(Method::PATCH, &format!("tasks/{b}"), guest, Some(json!({"title": "x"}))).await;
    assert_eq!(alone.status, 403);
    let got = app.post(BATCH_UPDATE, guest, json!({"ids": [a, b, c], "input": {"title": "x"}})).await;
    let mut want = said(&alone.body);
    want["details"]["batch"] = json!({"id": b, "index": 1});
    assert_eq!((got.status, said(&got.body)), (403, want));
    assert_eq!(got.headers.get("content-type"), alone.headers.get("content-type"));
    assert_eq!(app.field("title", &[&a, &b, &c]).await, json!(["a", "b", "c"]));
    case("a row the caller may not edit rolls an aborting batch back, and is named");

    let hidden = app.task(&board, "hidden", unshared()).await;
    let data = app
        .ok(Method::POST, BATCH_UPDATE, guest, Some(json!({"ids": [a, b, hidden, c], "input": {"title": "x"}, "onError": "continue"})))
        .await;
    assert_eq!(oks(&data), [true, false, false, true]);
    // The problem of each is what its own request answers, and a row the
    // caller may not see is no row.
    for (at, task) in [(1, &b), (2, &hidden), (2, &nowhere)] {
        let alone = app.call(Method::PATCH, &format!("tasks/{task}"), guest, Some(json!({"title": "x"}))).await;
        assert_eq!(data["results"][at]["problem"], said(&alone.body));
    }
    assert_eq!(data["results"][1].get("value"), None);
    assert_eq!(app.field("title", &[&a, &b, &hidden, &c]).await, json!(["x", "b", "hidden", "x"]));
    case("a batch that continues writes the rows it may, and says why not the others");

    let (board, other) = (app.board().await, app.board().await);
    let (a, elsewhere) = (app.task(&board, "a", shared()).await, app.task(&other, "elsewhere", shared()).await);
    let one = json!({"ids": [a], "input": {"title": "mine"}});
    let reader = format!("{}:tasks.read", uuid(0xa1));
    assert_eq!(app.post(BATCH_UPDATE, &reader, one.clone()).await.status, 403);
    assert_eq!(app.post("mine/tasks/batch-update-own-task", guest, one.clone()).await.status, 404);
    app.ok(Method::POST, "mine/tasks/batch-update-own-task", owner, Some(one)).await;
    assert_eq!(app.field("title", &[&a]).await, json!(["mine"]));
    let delete = format!("boards/{board}/tasks/batch-delete-task");
    let refused = app.post(&delete, owner, json!({"ids": [a, elsewhere]})).await;
    assert_eq!((refused.status, &refused.body["details"]["batch"]), (404, &json!({"id": elsewhere, "index": 1})));
    let data = app.ok(Method::POST, &delete, owner, Some(json!({"ids": [a, elsewhere], "onError": "continue"}))).await;
    assert_eq!(oks(&data), [true, false]);
    assert_eq!(app.call(Method::GET, &format!("tasks/{a}"), owner, None).await.status, 404);
    assert_eq!(app.field("title", &[&elsewhere]).await, json!(["elsewhere"]));
    case("a batch keeps the operation's permission, its by, and the parents its path names");

    let [a, b, c] = &app.tasks(&board, &["a", "b", "c"]).await[..] else { unreachable!() };
    let transition = format!("task/{b}/status/transition");
    app.ok(Method::POST, &transition, owner, Some(json!({"to": "done"}))).await;
    let alone = app.post(&transition, owner, json!({"to": "dropped"})).await;
    let refused = app.post("task/status/batch-transition", owner, json!({"ids": [a, b, c], "input": {"to": "dropped"}})).await;
    let mut want = said(&alone.body);
    want["details"]["batch"] = json!({"id": b, "index": 1});
    assert_eq!((refused.status, said(&refused.body)), (alone.status, want));
    assert_eq!(app.field("status", &[a, b, c]).await, json!(["open", "done", "open"]));
    let data = app
        .ok(Method::POST, "task/status/batch-transition", owner, Some(json!({"ids": [a, b, c], "input": {"to": "dropped"}, "onError": "continue"})))
        .await;
    assert_eq!(oks(&data), [true, false, true]);
    assert_eq!(data["results"][1]["problem"], said(&alone.body));
    assert_eq!(app.field("status", &[a, b, c]).await, json!(["dropped", "done", "dropped"]));
    // A row's value is what its own request answers.
    let d = app.task(&board, "d", json!({})).await;
    let alone = app.ok(Method::POST, &format!("task/{d}/status/transition"), owner, Some(json!({"to": "dropped"}))).await;
    assert_eq!(
        data["results"][0]["value"].as_object().unwrap().keys().collect::<Vec<_>>(),
        alone.as_object().unwrap().keys().collect::<Vec<_>>()
    );
    case("a batch of a behavior's operation runs the behaviors' core for each row");

    let mut remarks = Vec::new();
    for body in ["a", "b", "c"] {
        remarks.push(key(&app.ok(Method::POST, "remarks", owner, Some(json!({"body": body}))).await));
    }
    let events = || async {
        let mut keys: Vec<String> = app
            .store
            .texts("SELECT CAST(row_key AS TEXT) FROM remark_event_queue")
            .await
            .iter()
            .map(|key| u128::from_str_radix(&key.replace('-', ""), 16).map_or_else(|_| key.clone(), wire))
            .collect();
        keys.sort();
        keys
    };
    app.ok(Method::POST, &format!("remark/{}/moderation/report", remarks[1]), guest, Some(json!({"reason": "spam"}))).await;
    assert_eq!(events().await, [remarks[1].clone()]);
    // b is reported already: the batch is refused, and a's event with it.
    let refused = app.post("remark/moderation/batch-report", guest, json!({"ids": remarks, "input": {"reason": "spam"}})).await;
    assert_eq!((refused.status, refused.body["code"].as_str()), (409, Some("vetoed")));
    assert_eq!(events().await, [remarks[1].clone()]);
    let data = app
        .ok(Method::POST, "remark/moderation/batch-report", guest, Some(json!({"ids": remarks, "input": {"reason": "spam"}, "onError": "continue"})))
        .await;
    assert_eq!(oks(&data), [true, false, true]);
    remarks.sort();
    assert_eq!(events().await, remarks);
    case("each row written leaves its own event, and a row rolled back leaves none");

    let a = &app.task(&board, "a", json!({})).await;
    let twice = app.post(BATCH_UPDATE, owner, json!({"ids": [a, nowhere, a, a], "input": {"title": "x"}})).await;
    let first = json!([{"validator": "unique", "message": "names the row ids[0] names"}]);
    assert_eq!((twice.status, &twice.body["errors"]), (400, &json!({"ids[2]": first, "ids[3]": first})));
    for body in [
        json!({"ids": [], "input": {"title": "x"}}),
        json!({"ids": [uuid(1), uuid(2), uuid(3), uuid(4), uuid(5)], "input": {"title": "x"}}),
        json!({"ids": ["no uuid"], "input": {"title": "x"}}),
        json!({"ids": [a]}),
        json!({"ids": [a], "input": {"title": ""}}),
        json!({"ids": [a], "input": {"title": "x"}, "onError": "skip"}),
    ] {
        assert_eq!(app.post(BATCH_UPDATE, owner, body.clone()).await.status, 400, "{body}");
    }
    assert_eq!(app.field("title", &[a]).await, json!(["a"]));
    case("a batch refuses an id twice, none, and more than its limit");

    // Text that would be one number in base62 is as many keys.
    let slugs = ["a1", "0a1", "07", "007"];
    for code in slugs {
        app.ok(Method::POST, "labels", owner, Some(json!({"code": code, "title": code}))).await;
    }
    let named = |data: &Value| -> Vec<Value> { data["results"].as_array().unwrap().iter().map(|row| json!([row["id"], row["ok"]])).collect() };
    let labels = "labels/batch-update-label";
    let data = app.ok(Method::POST, labels, owner, Some(json!({"ids": slugs, "input": {"title": "x"}, "onError": "continue"}))).await;
    assert_eq!(json!(named(&data)), json!([["a1", true], ["0a1", true], ["07", true], ["007", true]]));
    let twice = app.post(labels, owner, json!({"ids": ["a1", "0a1", "a1"], "input": {"title": "x"}})).await;
    assert_eq!((twice.status, &twice.body["errors"]), (400, &json!({"ids[2]": first})));
    let hyphenated = hyphenated(a);
    let spelled = [a.clone(), hyphenated.clone(), hyphenated.to_uppercase()];
    let twice = app.post(BATCH_UPDATE, owner, json!({"ids": spelled, "input": {"note": "x"}})).await;
    assert_eq!((twice.status, &twice.body["errors"]), (400, &json!({"ids[1]": first, "ids[2]": first})));
    // The answer names each row as every answer does, in base62.
    for spelling in &spelled {
        let body = json!({"ids": [spelling, nowhere], "input": {"note": spelling}, "onError": "continue"});
        let data = app.ok(Method::POST, BATCH_UPDATE, owner, Some(body)).await;
        assert_eq!(json!(named(&data)), json!([[a, true], [nowhere, false]]), "{spelling}");
    }
    let refused = app.post(BATCH_UPDATE, guest, json!({"ids": [spelled[2]], "input": {"note": "x"}})).await;
    assert_eq!(refused.body["details"]["batch"], json!({"id": a, "index": 0}));
    case("two ids are one row's as the key's type compares them");

    let [a, b] = &app.tasks(&board, &["a", "b"]).await[..] else { unreachable!() };
    let body = json!({"ids": [a, b], "input": {"title": "once"}});
    let first = app.keyed(Method::POST, BATCH_UPDATE, owner, Some(&body), Some("batch-1")).await;
    assert_eq!(first.status, 200, "{first:?}");
    app.ok(Method::PATCH, &format!("tasks/{a}"), owner, Some(json!({"title": "since"}))).await;
    let again = app.keyed(Method::POST, BATCH_UPDATE, owner, Some(&body), Some("batch-1")).await;
    assert_eq!(again.headers.get("idempotent-replay").unwrap(), "true");
    assert_eq!(again.body["data"], first.body["data"]);
    assert_eq!(app.field("title", &[a]).await, json!(["since"]));
    let body = json!({"ids": [a], "input": {"title": "once"}});
    assert_eq!(app.keyed(Method::POST, BATCH_UPDATE, owner, Some(&body), Some("batch-1")).await.status, 422);
    case("one Idempotency-Key covers a batch");

    let tools = app.mcp("tools/list", json!({})).await;
    let tools: Vec<&str> = tools["tools"].as_array().unwrap().iter().map(|tool| tool["name"].as_str().unwrap()).collect();
    for tool in ["update_task", "batch_update_task", "batch_delete_task", "batch_task_status_transition"] {
        assert!(tools.contains(&tool), "{tool} is no tool: {tools:?}");
    }
    assert!(!tools.iter().any(|tool| tool.contains("export")), "{tools:?}");
    let ids = app.tasks(&board, &["a", "b"]).await;
    let arguments = json!({"ids": [ids[0], nowhere, ids[1]], "input": {"title": "by tool"}, "onError": "continue"});
    let called = app.mcp("tools/call", json!({"name": "batch_update_task", "arguments": arguments})).await;
    assert_eq!(oks(&called["structuredContent"]), [true, false, true], "{called}");
    assert_eq!(app.field("title", &[&ids[0], &ids[1]]).await, json!(["by tool", "by tool"]));
    case("a batch is a tool where its operation is one, and an export is none");

    let ids = app.tasks(&board, &["a", "b", "c", "d"]).await;
    let back: Vec<&String> = ids.iter().rev().collect();
    for round in 0..3 {
        let (one, two) = tokio::join!(
            app.post(BATCH_UPDATE, owner, json!({"ids": ids, "input": {"title": format!("{round}.0")}})),
            app.post(BATCH_UPDATE, owner, json!({"ids": back, "input": {"title": format!("{round}.1")}})),
        );
        // A row another batch wrote since this one read it is 409, as it is
        // to a request for that row alone.
        let got = [one.status, two.status];
        assert!(got.contains(&200) && got.iter().all(|status| [200, 409].contains(status)), "{one:?} {two:?}");
        let now = app.field("title", &ids.iter().collect::<Vec<_>>()).await;
        assert!(now.as_array().unwrap().iter().all(|title| *title == now[0]), "round {round} left {now}");
    }
    case("batches over the same rows in opposite orders end, and none is half done");

    let board = app.board().await;
    let named = json!({"audience": "named", "audienceNamed": [guest_id]});
    for (title, sharing) in [
        ("g", shared()),
        ("b", read_only()),
        ("e", unshared()),
        ("a", shared()),
        ("f", named),
        ("c", shared()),
        ("d", shared()),
        ("z", shared()),
    ] {
        app.task(&board, title, sharing).await;
    }
    let response = app.export(&board, "?sort=-title&filter%5Btitle%5D%5Bne%5D=z&limit=x", guest).await;
    assert_eq!(response.status(), 200);
    assert_eq!(response.headers()["content-type"], "application/x-ndjson");
    let rows = lines(response).await;
    assert_eq!(rows.last().unwrap(), &json!({"$end": {"rows": 6}}));
    assert_eq!(titles(&rows), ["g", "f", "d", "c", "b", "a"]);
    // A line is the list's row.
    let listed = app.ok(Method::GET, &format!("boards/{board}/tasks?filter%5Btitle%5D=g"), guest, None).await;
    assert_eq!(rows[0], listed["items"][0]);
    let none = app.board().await;
    assert_eq!(lines(app.export(&none, "", guest).await).await, [json!({"$end": {"rows": 0}})]);
    case("an export streams the rows its caller reads, filtered and in order, and says it is whole");

    for (query, as_, status) in [("", uuid(0xa2), 403), ("?sort=note", owner.clone(), 400), ("?filter%5Bnote%5D=x", owner.clone(), 400)] {
        let answer = app.call(Method::GET, &format!("boards/{board}/tasks/export-tasks{query}"), &as_, None).await;
        assert_eq!((answer.status, answer.body["status"].as_u64()), (status, Some(status.into())), "{query}");
    }
    case("an export refused before its first row answers the list's problem");

    let board = app.board().await;
    for n in 0..12 {
        app.task(&board, &format!("m{n:02}"), json!({})).await;
    }
    let mut body = app.export(&board, "?sort=title", owner).await.into_body();
    let mut text = chunk(&mut body).await.unwrap();
    app.task(&board, "a", json!({})).await;
    app.task(&board, "z", json!({})).await;
    while let Some(more) = chunk(&mut body).await {
        text.push_str(&more);
    }
    let rows: Vec<Value> = text.lines().map(|line| serde_json::from_str(line).unwrap()).collect();
    assert_eq!(rows.last().unwrap(), &json!({"$end": {"rows": 13}}));
    let mut want: Vec<String> = (0..12).map(|n| format!("m{n:02}")).collect();
    want.push("z".to_owned());
    assert_eq!(titles(&rows), want);
    case("a row written behind the cursor is not sent, one written before it is, and none is sent twice");

    let mut body = app.export(&board, "?sort=title", owner).await.into_body();
    let mut text = chunk(&mut body).await.unwrap();
    app.store.execute("ALTER TABLE task RENAME TO task_away").await;
    while let Some(more) = chunk(&mut body).await {
        text.push_str(&more);
    }
    app.store.execute("ALTER TABLE task_away RENAME TO task").await;
    let last: Value = serde_json::from_str(text.lines().last().unwrap()).unwrap();
    assert_eq!(last["$error"]["status"], 500, "{last}");
    assert!(!text.contains("$end") && !text.contains("relation") && !text.contains("no such"), "{text}");
    case("an export that fails under way ends with its problem, and never looks whole");

    let owner_id = owner.split_once(':').unwrap().0;
    for (now, status) in [(Some("tasks.write"), 403), (None, 401)] {
        let mut body = app.export(&board, "?sort=title", owner).await.into_body();
        let first = chunk(&mut body).await.unwrap();
        callers.changed.lock().unwrap().insert(owner_id.to_owned(), now);
        let mut rest = String::new();
        while let Some(more) = chunk(&mut body).await {
            rest.push_str(&more);
        }
        let refused = app.call(Method::GET, &format!("boards/{board}/tasks"), owner, None).await;
        callers.changed.lock().unwrap().clear();
        assert!(!first.contains('$'), "{first}");
        // One line, which is what the list answers the caller now.
        let last: Value = serde_json::from_str(rest.trim_end()).unwrap_or_else(|_| panic!("{rest}"));
        assert_eq!((refused.status, said(&last["$error"])), (status, said(&refused.body)));
    }
    case("an export whose caller may no longer read ends with the refusal");

    store::cases(&app, &board).await;
    app.store.close().await;
}
