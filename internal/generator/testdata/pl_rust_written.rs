//! Pages written together that tell the people they mention (#1348), end to
//! end in the Rust server of fixture-pl-rust-written-api, run by
//! TestPlRustWrittenEndToEnd and TestPlRustWrittenEndToEndOnSQLite over the
//! database the store module opens: what an edit answers its writer, and
//! whom the generated workers tell.

// Each test file uses a part of it.
#[allow(dead_code)]
mod store;

use std::future::Future;
use std::sync::Arc;
use std::time::Duration;

use api::runtime::stackconfig::{Cors, Database as DatabaseConfig};
use api::runtime::tenancy::{TenancyMode, TenantError, TenantHostLookup, TenantResolutionConfig};
use api::runtime::worker::{Drain, Options};
use api::runtime::access::grant_token_hash;
use api::runtime::subscribe::SubscriptionHub;
use api::runtime::{bearer_token, ApiError, Authenticator, Principal, RouterOptions, Shutdown};
use api::wiring::{Wire, Wired, WiringDeps};
use api::{build_router_with, Handlers};
use async_trait::async_trait;
use axum::body::Body;
use axum::Router;
use http::{Request, StatusCode};
use http_body_util::BodyExt;
use serde_json::{json, Value};
use store::Store;
use tower::ServiceExt;

const OWNER: usize = 1;
/// A member the page's list names.
const READER: usize = 2;
/// A member no list names.
const STRANGER: usize = 3;
/// Whom the list names still, and whose membership ended.
const LEFT: usize = 4;
/// A guest the list names.
const GUEST: usize = 5;
/// Whom the list names, and who may not sign in.
const DISABLED: usize = 6;
/// Whom the list names, a member of another tenant alone.
const OUTSIDER: usize = 7;
/// A second member no list names.
const LATE: usize = 8;
/// An id of nobody.
const NOBODY: usize = 99;

const NAMED: [usize; 5] = [READER, LEFT, GUEST, DISABLED, OUTSIDER];

fn id(kind: &str, n: usize) -> String {
    format!("{kind}0000000-0000-4000-8000-{n:012}")
}

/// A UUID in the form an answer holds it, base62.
fn wire(id: &str) -> String {
    const DIGITS: &[u8; 62] = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
    let mut number = u128::from_str_radix(&id.replace('-', ""), 16).unwrap();
    let mut digits = Vec::new();
    while number > 0 {
        digits.push(DIGITS[(number % 62) as usize]);
        number /= 62;
    }
    digits.reverse();
    String::from_utf8(digits).unwrap()
}

/// People's ids as an answer names them, in order.
fn people(of: &[usize]) -> Vec<String> {
    let mut ids: Vec<String> = of.iter().map(|n| wire(&id("a", *n))).collect();
    ids.sort();
    ids
}

/// A bearer token is the caller's number, `g` before a guest's.
struct Callers;

#[async_trait]
impl Authenticator for Callers {
    async fn authenticate(&self, request: &http::request::Parts) -> Result<Option<Principal>, ApiError> {
        Ok(bearer_token(&request.headers).map(|token| {
            let n: usize = token.parse().unwrap();
            let principal = Principal::new(id("a", n), Vec::<String>::new());
            if n == GUEST { principal.as_guest() } else { principal }
        }))
    }
}

struct Hosts;

#[async_trait]
impl TenantHostLookup for Hosts {
    async fn resolve_host(&self, host: &str) -> Result<Option<String>, TenantError> {
        Ok((host == "one.test").then(|| id("0", 1)))
    }
}

struct Defaults;
impl Wire for Defaults {}

struct World {
    store: Arc<Store>,
    router: Router,
    wired: Wired,
    hub: SubscriptionHub,
}

fn token(n: usize) -> String {
    format!("link_{n:0>43}")
}

fn paragraph(of: &[usize]) -> Value {
    let mut content = vec![json!({ "type": "text", "text": "ask " })];
    content.extend(of.iter().map(|n| json!({ "type": "mention", "attrs": { "table": "Person", "key": wire(&id("a", *n)) } })));
    json!({ "type": "paragraph", "content": content })
}

fn edit(of: &[usize]) -> Value {
    json!({ "field": "body", "edits": [{ "insert": paragraph(of), "at": "end" }] })
}

/// Whom an answer says may not read the row: none when it says nothing.
fn unread(answer: &Value) -> Option<Vec<String>> {
    let mut ids: Vec<String> = serde_json::from_value(answer.get("mentionsUnread")?.clone()).unwrap();
    ids.sort();
    Some(ids)
}

impl World {
    async fn open() -> Self {
        let store = Arc::new(Store::open().await);
        let mut seed = String::new();
        for n in 1..=2 {
            seed += &format!("INSERT INTO workspace (id, host) VALUES ('{}', 't{n}.test');", id("0", n));
        }
        for n in 1..=LATE {
            let person = id("a", n);
            seed += &format!("INSERT INTO person (id, email, name) VALUES ('{person}', 'p{n}@example.test', 'P{n}');");
            let tenant = id("0", if n == OUTSIDER { 2 } else { 1 });
            let ended = if n == LEFT { "CURRENT_TIMESTAMP" } else { "NULL" };
            let guest = if n == GUEST { "CAST(1 AS BOOLEAN)" } else { "CAST(0 AS BOOLEAN)" };
            seed += &format!("INSERT INTO member (tenant_id, user_id, guest, revoked_at) VALUES ('{tenant}', '{person}', {guest}, {ended});");
        }
        seed += &format!("INSERT INTO user_credential (user_id, password_hash, disabled_at) VALUES ('{}', 'x', CURRENT_TIMESTAMP);", id("a", DISABLED));
        for table in ["page", "memo"] {
            seed += &format!(
                "INSERT INTO notice_route (tenant_id, name, event_kind, recipients) VALUES ('{}', '{table}', '{table}.mentioned', '[{{\"payload\": \"subjects\"}}]');",
                id("0", 1)
            );
        }
        store.exec(&seed).await;
        let config = api::config::EnvConfig {
            fixture_pl_rust_written_db_database: DatabaseConfig::Url("unused".into()),
            fixture_pl_rust_written_api_cors: Cors { origins: Vec::new() },
        };
        let wired = Wired::new(&WiringDeps { db: store.db.clone(), config }, Arc::new(Defaults)).unwrap();
        let handlers = wired.handlers(Handlers { authenticator: Arc::new(Callers) }).unwrap();
        let tenancy = TenantResolutionConfig::new(TenancyMode::Host).with_host_lookup(Arc::new(Hosts));
        let hub = SubscriptionHub::new();
        let options = RouterOptions { subscriptions: hub.clone(), ..RouterOptions::default() };
        let router = build_router_with(store.implementations(handlers, tenancy), options);
        Self { store, router, wired, hub }
    }

    async fn ask(&self, who: usize, path: &str, body: Option<Value>) -> (StatusCode, Value) {
        let method = if body.is_some() { "POST" } else { "GET" };
        let request = Request::builder()
            .method(method)
            .uri(format!("/api/{path}"))
            .header("host", "one.test")
            .header("authorization", format!("Bearer {who}"))
            .header("content-type", "application/json")
            .body(body.map_or_else(Body::empty, |body| Body::from(body.to_string())));
        let response = self.router.clone().oneshot(request.unwrap()).await.unwrap();
        let status = response.status();
        let bytes = response.into_body().collect().await.unwrap().to_bytes();
        (status, serde_json::from_slice(&bytes).unwrap_or(Value::Null))
    }

    /// The answer of an operation the owner runs, which must succeed.
    async fn done(&self, path: &str, body: Value) -> Value {
        let (status, answer) = self.ask(OWNER, path, Some(body)).await;
        assert_eq!(status, StatusCode::OK, "{path}: {answer}");
        answer["data"].clone()
    }

    /// Makes the row `n` of a table, the owner's, for `audience`.
    async fn row(&self, table: &str, n: usize, audience: &str, named: &[usize]) -> String {
        let key = id("5", n);
        let named: Vec<String> = named.iter().map(|n| id("a", *n)).collect();
        self.store
            .exec(&format!(
                "INSERT INTO {table} (id, tenant_id, title, created_by, audience, audience_named) \
                 VALUES ('{key}', '{}', 'a row', '{}', '{audience}', {})",
                id("0", 1),
                id("a", OWNER),
                Store::list(&named)
            ))
            .await;
        key
    }

    /// Makes the link `n`, of the level read, to a page that lists it.
    async fn link(&self, n: usize, page: &str) {
        let link = id("b", n);
        let of = [id("0", 1), page.to_owned(), grant_token_hash(&token(n)), id("a", OWNER)];
        self.store
            .exec(&format!(
                "INSERT INTO share_link (id, tenant_id, target_type, target_id, level, token_hash, created_by) \
                 VALUES ('{link}', '{}', 'Page', '{}', 'read', '{}', '{}'); \
                 UPDATE page SET audience_named = {} WHERE id = '{page}'",
                of[0],
                of[1],
                of[2],
                of[3],
                Store::list(std::slice::from_ref(&link))
            ))
            .await;
    }

    /// The answer to a request that carries a link, and a caller's number
    /// beside it.
    async fn with_link(&self, n: usize, who: Option<usize>, request: http::request::Builder, body: Body) -> http::Response<Body> {
        let mut request = request.header("host", "one.test").header("share-link", token(n));
        if let Some(who) = who {
            request = request.header("authorization", format!("Bearer {who}"));
        }
        self.router.clone().oneshot(request.body(body).unwrap()).await.unwrap()
    }

    /// What the MCP endpoint answers a method called with a link alone.
    async fn tool_call(&self, n: usize, method: &str, params: Value) -> Value {
        let request = Request::builder()
            .method("POST")
            .uri("/api/mcp")
            .header("content-type", "application/json")
            .header("accept", "application/json, text/event-stream");
        let message = json!({ "jsonrpc": "2.0", "id": 1, "method": method, "params": params });
        let response = self.with_link(n, None, request, Body::from(message.to_string())).await;
        let text = String::from_utf8(response.into_body().collect().await.unwrap().to_bytes().to_vec()).unwrap();
        let start = text.find('{').unwrap_or_else(|| panic!("{method}: {text}"));
        serde_json::Deserializer::from_str(&text[start..]).into_iter().next().unwrap().unwrap()
    }

    async fn page(&self, n: usize) -> String {
        self.row("page", n, "named", &NAMED).await
    }

    async fn edited(&self, page: &str, of: &[usize]) -> Value {
        self.done(&format!("page/{page}/collaborative/edit-document"), edit(of)).await
    }

    /// Runs the generated workers until nothing waits.
    async fn work(&self) {
        let options = || Options {
            idle: Duration::from_millis(20),
            drain: Some(Drain { idle: Duration::from_millis(60), horizon: Duration::from_millis(1), ..Drain::default() }),
            ..Options::default()
        };
        let mut left = Vec::new();
        // A message may be due a moment after a worker looked for one.
        for _ in 0..20 {
            self.wired.run_page_mentions(options(), Shutdown::new()).await.unwrap();
            self.wired.run_memo_mentions(options(), Shutdown::new()).await.unwrap();
            self.wired.run_notice_work(options(), Shutdown::new()).await.unwrap();
            left.clear();
            for queue in ["page_mentions_queue", "memo_mentions_queue", "notice_work_queue"] {
                left.extend(self.store.rows(&format!("SELECT '{queue}', CAST(state AS TEXT), CAST(last_error AS TEXT) FROM {queue} WHERE state <> 'done'")).await);
            }
            if left.is_empty() {
                return;
            }
        }
        panic!("messages wait still: {left:?}");
    }

    /// Who holds a notice of a row, once for each they hold.
    async fn told(&self, row: &str) -> Vec<String> {
        let rows = self.store.rows("SELECT CAST(recipient AS TEXT), CAST(subject_key AS TEXT), CAST(event_kind AS TEXT), CAST(payload AS TEXT) FROM notice").await;
        let mut told = Vec::new();
        for held in rows {
            let [Some(who), Some(key), Some(kind), Some(payload)] = &held[..] else { panic!("{held:?}") };
            let bare = |id: &str| if id.len() == 36 { wire(id) } else { id.to_owned() };
            if bare(key) != wire(row) {
                continue;
            }
            assert!(kind.ends_with(".mentioned"), "{kind}");
            let payload: Value = serde_json::from_str(payload).unwrap();
            assert_eq!(payload["author"], json!(wire(&id("a", OWNER))));
            assert_eq!(payload["subjects"], json!([bare(who)]));
            told.push(bare(who));
        }
        told.sort();
        told
    }

    /// Has a queue's messages handled again, as after a worker that died
    /// before it said that it had handled them.
    async fn again(&self, queue: &str) {
        self.store
            .exec(&format!("UPDATE {queue} SET state = 'ready', claim_token = NULL, claim_expires_at = NULL, due_at = created_at"))
            .await;
    }
}

/// Runs a test over a database of its own, which goes whatever becomes of
/// the test.
async fn over<F: Future<Output = ()> + Send + 'static>(test: impl FnOnce(Arc<World>) -> F) {
    let world = Arc::new(World::open().await);
    let ran = tokio::spawn(test(Arc::clone(&world))).await;
    world.store.close().await;
    if let Err(failed) = ran {
        std::panic::resume_unwind(failed.into_panic());
    }
}

const EVERYONE: [usize; 9] = [OWNER, READER, STRANGER, LEFT, GUEST, DISABLED, OUTSIDER, LATE, NOBODY];

#[tokio::test(flavor = "multi_thread")]
async fn an_edit_says_whom_it_mentions_that_may_not_read_the_page() {
    over(|world| async move {
        let page = world.page(1).await;
        let quiet = world.edited(&page, &[]).await;
        assert_eq!((quiet["committed"].clone(), unread(&quiet)), (json!(true), None), "{quiet}");
        let said = world.edited(&page, &EVERYONE).await;
        assert_eq!(unread(&said), Some(people(&[STRANGER, LEFT, DISABLED, OUTSIDER, LATE])), "{said}");
        assert_eq!(unread(&world.edited(&page, &[STRANGER, LATE]).await), None, "an edit that adds nobody");

        let second = world.page(2).await;
        assert_eq!(unread(&world.edited(&second, &[READER, GUEST]).await), Some(vec![]), "each of them reads it");
        assert_eq!(unread(&world.edited(&second, &[STRANGER]).await), Some(people(&[STRANGER])));

        // Everyone is the members who are no guests, and a public page is
        // read by whoever may sign in to the tenant.
        let members = world.row("page", 3, "everyone", &[]).await;
        assert_eq!(unread(&world.edited(&members, &[STRANGER, GUEST]).await), Some(people(&[GUEST])));
        let public = world.row("page", 4, "public", &[]).await;
        assert_eq!(unread(&world.edited(&public, &[STRANGER, GUEST, LEFT, DISABLED]).await), Some(people(&[LEFT, DISABLED])));

        // Another client's update of the whole draft says the same, once.
        let draft = world.done(&format!("page/{page}/collaborative/read-draft"), json!({})).await;
        let third = world.page(5).await;
        let path = format!("page/{third}/collaborative/apply-update");
        let update = json!({ "update": draft["snapshot"] });
        assert_eq!(unread(&world.done(&path, update.clone()).await), Some(people(&[STRANGER, LEFT, DISABLED, OUTSIDER, LATE])));
        assert_eq!(unread(&world.done(&path, update).await), None);

        // A batch says it of each row.
        let (fourth, fifth) = (world.page(6).await, world.row("page", 7, "everyone", &[]).await);
        let batch = json!({ "ids": [fourth, fifth], "input": edit(&[STRANGER, READER]), "onError": "abort" });
        let (status, answer) = world.ask(OWNER, "page/collaborative/batch-edit-document", Some(batch)).await;
        assert_eq!(status, StatusCode::OK, "{answer}");
        let found: Vec<Option<Vec<String>>> =
            answer["data"]["results"].as_array().unwrap().iter().map(|row| unread(&row["value"])).collect();
        assert_eq!(found, [Some(people(&[STRANGER])), Some(vec![])], "{answer}");
    })
    .await;
}

#[tokio::test(flavor = "multi_thread")]
async fn whoever_may_read_the_page_is_told_once() {
    over(|world| async move {
        let page = world.page(1).await;
        world.edited(&page, &EVERYONE).await;
        world.work().await;
        // The writer is told nothing of their own mention.
        let told = people(&[READER, GUEST]);
        assert_eq!(world.told(&page).await, told);

        // Handled twice, by either worker, the message tells nobody again.
        world.again("page_mentions_queue").await;
        world.work().await;
        world.again("notice_work_queue").await;
        world.work().await;
        assert_eq!(world.told(&page).await, told);

        // Nor does sharing the page tell whom an edit mentioned before it.
        world.store.exec(&format!("UPDATE page SET audience = 'everyone' WHERE id = '{page}'")).await;
        world.edited(&page, &[STRANGER]).await;
        world.work().await;
        assert_eq!(world.told(&page).await, told);

        // A memo's worker, and a table whose operations take preconditions.
        let memo = world.row("memo", 9, "named", &[READER]).await;
        let said = world.done(&format!("memo/{memo}/collaborative/edit-document"), edit(&[READER, LATE])).await;
        assert_eq!(unread(&said), Some(people(&[LATE])), "{said}");
        world.work().await;
        assert_eq!(world.told(&memo).await, people(&[READER]));
    })
    .await;
}

#[tokio::test(flavor = "multi_thread")]
async fn a_worker_asks_again_who_may_read_the_page() {
    over(|world| async move {
        // Between the edit and the worker one leaves the tenant, one is
        // taken off the list, one becomes a guest whom "everyone" leaves
        // out, and one mention is taken out.
        let page = world.row("page", 1, "named", &[READER, STRANGER, LATE]).await;
        assert_eq!(unread(&world.edited(&page, &[READER, STRANGER, LATE]).await), Some(vec![]));
        world.store.exec(&format!("UPDATE member SET revoked_at = CURRENT_TIMESTAMP WHERE user_id = '{}'", id("a", READER))).await;
        world.store.exec(&format!("UPDATE page SET audience_named = {} WHERE id = '{page}'", Store::list(&[id("a", READER), id("a", LATE)]))).await;

        let open = world.row("page", 2, "everyone", &[]).await;
        assert_eq!(unread(&world.edited(&open, &[LATE]).await), Some(vec![]));
        world.store.exec(&format!("UPDATE member SET guest = CAST(1 AS BOOLEAN) WHERE user_id = '{}'", id("a", LATE))).await;

        let quiet = world.row("page", 3, "public", &[]).await;
        assert_eq!(unread(&world.edited(&quiet, &[STRANGER]).await), Some(vec![]));
        world.store.exec(&format!("UPDATE page SET body = NULL WHERE id = '{quiet}'")).await;

        let gone = world.row("page", 4, "public", &[]).await;
        world.edited(&gone, &[STRANGER]).await;
        world.store.exec(&format!("DELETE FROM page WHERE id = '{gone}'")).await;

        world.work().await;
        // A guest the list names is told still.
        assert_eq!(world.told(&page).await, people(&[LATE]));
        for row in [&open, &quiet, &gone] {
            assert_eq!(world.told(row).await, people(&[]));
        }
    })
    .await;
}

#[tokio::test(flavor = "multi_thread")]
async fn whoever_edits_the_page_lists_whom_it_mentions() {
    over(|world| async move {
        let page = world.page(1).await;
        world.edited(&page, &EVERYONE).await;
        let (status, answer) = world.ask(OWNER, &format!("page/{page}/mentions"), None).await;
        assert_eq!(status, StatusCode::OK, "{answer}");
        let reads = |reads: bool| -> Vec<String> {
            let mut ids: Vec<String> = answer["data"]
                .as_array()
                .unwrap()
                .iter()
                .filter(|row| row["reads"] == reads)
                .map(|row| row["id"].as_str().unwrap().to_owned())
                .collect();
            ids.sort();
            ids
        };
        assert_eq!(reads(false), people(&[STRANGER, LEFT, DISABLED, OUTSIDER, LATE]));
        let mut told = reads(true);
        told.retain(|id| *id != wire(&self::id("a", OWNER)));
        assert_eq!(told, people(&[READER, GUEST]));
        for (who, status) in [(READER, StatusCode::FORBIDDEN), (GUEST, StatusCode::FORBIDDEN), (STRANGER, StatusCode::NOT_FOUND)] {
            assert_eq!(world.ask(who, &format!("page/{page}/mentions"), None).await.0, status, "{who}");
        }
    })
    .await;
}

/// Reads a stream until `text` comes, and answers what came before it too.
async fn until(body: &mut Body, text: &str) -> String {
    let mut read = String::new();
    while !read.contains(text) {
        let frame = tokio::time::timeout(Duration::from_secs(20), body.frame()).await.unwrap_or_else(|_| panic!("no {text} in {read}"));
        let Some(frame) = frame else { panic!("the stream ended with no {text}: {read}") };
        if let Ok(data) = frame.unwrap().into_data() {
            read.push_str(std::str::from_utf8(&data).unwrap());
        }
    }
    read
}

#[tokio::test(flavor = "multi_thread")]
async fn a_links_stream_ends_with_the_link() {
    over(|world| async move {
        // The bearer of a link alone, and a member who holds one.
        for (n, who) in [(1, None), (2, Some(STRANGER))] {
            let page = world.row("page", n, "named", &[]).await;
            world.link(n, &page).await;
            let request = Request::builder().uri(format!("/api/pages/{page}")).header("accept", "text/event-stream");
            let response = world.with_link(n, who, request, Body::empty()).await;
            assert_eq!(response.status(), StatusCode::OK);
            let mut body = response.into_body();
            until(&mut body, "a row").await;

            world.store.exec(&format!("UPDATE page SET title = 'renamed' WHERE id = '{page}'")).await;
            world.hub.notify_table("page", page.clone());
            until(&mut body, "renamed").await;

            world.store.exec(&format!("UPDATE share_link SET revoked_at = CURRENT_TIMESTAMP WHERE id = '{}'", id("b", n))).await;
            world.store.exec(&format!("UPDATE page SET title = 'secret' WHERE id = '{page}'")).await;
            world.hub.notify_table("page", page.clone());
            let last = until(&mut body, "link_ended").await;
            assert!(!last.contains("secret"), "{last}");
            while let Some(frame) = tokio::time::timeout(Duration::from_secs(20), body.frame()).await.expect("the stream ends") {
                let data = frame.unwrap().into_data().unwrap_or_default();
                assert!(!String::from_utf8(data.to_vec()).unwrap().contains("secret"));
            }
        }
    })
    .await;
}

#[tokio::test(flavor = "multi_thread")]
async fn a_link_alone_is_offered_the_tools_it_may_call() {
    over(|world| async move {
        let page = world.row("page", 1, "named", &[]).await;
        let other = world.row("page", 2, "everyone", &[]).await;
        world.edited(&page, &[]).await;
        world.link(1, &page).await;
        let listed = world.tool_call(1, "tools/list", json!({})).await;
        let mut tools: Vec<String> =
            listed["result"]["tools"].as_array().unwrap_or_else(|| panic!("{listed}")).iter().map(|tool| tool["name"].as_str().unwrap().to_owned()).collect();
        tools.sort();
        assert_eq!(tools, OPEN_TOOLS, "{listed}");

        let get = |key: &str| json!({ "name": "get_page", "arguments": { "id": key } });
        let read = world.tool_call(1, "tools/call", get(&page)).await;
        assert!(read.to_string().contains("a row"), "{read}");
        let hidden = world.tool_call(1, "tools/call", get(&other)).await;
        assert!(!hidden.to_string().contains("a row"), "{hidden}");
        for tool in ["page_collaborative_edit_document", "page_mentions", "memo_collaborative_edit_document"] {
            let mut arguments = edit(&[STRANGER]);
            arguments["id"] = json!(page);
            let refused = world.tool_call(1, "tools/call", json!({ "name": tool, "arguments": arguments })).await;
            assert!(refused.get("error").is_some() || refused["result"]["isError"] == json!(true), "{tool}: {refused}");
        }
        assert_eq!(world.told(&page).await, people(&[]));
    })
    .await;
}

/// The tools of the operations a link alone reaches.
const OPEN_TOOLS: [&str; 6] = [
    "get_page",
    "page_access",
    "page_collaborative_draft",
    "page_collaborative_list_history",
    "page_collaborative_read_document",
    "page_collaborative_read_draft",
];
