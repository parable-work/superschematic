//! The levels of an @audience end to end in the Rust server (#1324), run by
//! TestRustAudienceLevelsEndToEnd and TestRustAudienceLevelsEndToEndOnSQLite:
//! fixture-audience-levels-api's generated router over
//! fixture-audience-levels-db's Rust repositories, on the database the
//! store module opens. The cases are the TypeScript server's (tsrestgen's
//! audience_levels_runtime.test.ts), and the first and the last three the
//! Rust server's.
//!
//! A request names its caller in its Authorization header:
//! `<subject>:<permissions>` is a user holding those permissions, and
//! `agent=<subject>/<for>:<permissions>` an agent run acting for the user
//! <for>.

mod store;

use std::collections::BTreeMap;
use std::sync::Arc;

use api::runtime::bucket::{Bucket, InMemoryBucket, PutOptions};
use api::runtime::orm::{Error, Values};
use api::runtime::{bearer_token, covers, ActingFor, ApiError, Authenticator, Principal, PrincipalKind};
use api::{build_router, Handlers};
use async_trait::async_trait;
use axum::body::Body;
use axum::Router;
use http::{Method, Request};
use http_body_util::BodyExt;
use serde_json::{json, Value};
use store::Store;
use tower::ServiceExt;

const BASE62: &[u8; 62] = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";

/// The UUID 00000000-0000-4000-8000-<n> in its wire form, base62.
fn uuid(n: u128) -> String {
    let mut number = (0x4000u128 << 64) | (0x8000u128 << 48) | n;
    let mut digits = Vec::new();
    while number > 0 {
        digits.push(BASE62[(number % 62) as usize]);
        number /= 62;
    }
    digits.reverse();
    String::from_utf8(digits).unwrap()
}

/// The user or the agent run the credential names; none without one. With
/// `root`, a rule of the project's own decides what a caller holds: the
/// permission `root` holds every one, and any other itself alone.
struct Callers {
    root: bool,
}

#[async_trait]
impl Authenticator for Callers {
    async fn authenticate(&self, request: &http::request::Parts) -> Result<Option<Principal>, ApiError> {
        let Some(token) = bearer_token(&request.headers) else {
            return Ok(None);
        };
        let (who, permissions) = token.split_once(':').unwrap_or((token, ""));
        let granted: Vec<&str> = permissions.split(',').filter(|p| !p.is_empty()).collect();
        if let Some(agent) = who.strip_prefix("agent=") {
            let (subject, for_whom) = agent.split_once('/').unwrap();
            return Ok(Some(
                Principal::new(subject, granted)
                    .of_kind(PrincipalKind::Agent)
                    .acting_for(ActingFor::user(for_whom)),
            ));
        }
        Ok(Some(Principal::new(who, granted)))
    }

    fn permits(&self, held: &[String], required: &[String]) -> bool {
        required.is_empty()
            || required.iter().any(|need| {
                held.iter()
                    .any(|have| if self.root { have == "root" || have == need } else { covers(have, need) })
            })
    }

    fn has_own_matcher(&self) -> bool {
        self.root
    }
}

/// Whom a repository's call runs as.
#[derive(Clone, Copy)]
pub enum Who<'w> {
    /// The system, whose session keeps to no caller.
    System,
    /// No caller: repositories a service opens for work of its own, which
    /// record a user as who writes and keep to none.
    Unkept(&'w str),
    /// A user who holds no permission.
    User(&'w str),
}

/// A call of a repository.
pub enum Act {
    Create(&'static str, Values),
    Update(&'static str, String, Values),
    /// The rows whose title is the text.
    UpdateMany(&'static str, String, Values),
    /// The key of the row a comment is posted on.
    Comment(&'static str, String),
    Titles(&'static str),
}

/// An answer: its status and its body.
#[derive(Debug)]
struct Answer {
    status: u16,
    body: Value,
}

impl Answer {
    /// All it says but its request's id, with `key` read as `other`.
    fn said(&self, key: &str, other: &str) -> String {
        let mut body = self.body.clone();
        if let Some(members) = body.as_object_mut() {
            members.remove("requestId");
        }
        format!("{} {body}", self.status).replace(key, other)
    }
}

struct App {
    router: Router,
    bucket: Arc<InMemoryBucket>,
    store: Store,
}

impl App {
    async fn call(&self, method: Method, path: &str, as_: &str, body: Option<Value>) -> Answer {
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
        let body = if bytes.is_empty() { Value::Null } else { serde_json::from_slice(&bytes).unwrap() };
        Answer { status, body }
    }

    /// The data of a call that succeeds.
    async fn ok(&self, method: Method, path: &str, as_: &str, body: Option<Value>) -> Value {
        let answer = self.call(method.clone(), path, as_, body).await;
        assert_eq!(answer.status, 200, "{method} {path} answered {}", answer.body);
        answer.body["data"].clone()
    }

    async fn post(&self, path: &str, as_: &str, body: Value) -> Value {
        self.ok(Method::POST, path, as_, Some(body)).await
    }

    async fn patch(&self, path: &str, as_: &str, body: Value) -> Value {
        self.ok(Method::PATCH, path, as_, Some(body)).await
    }

    /// What a call is refused with: its status, its code and what the
    /// caller lacks.
    async fn refused(&self, method: Method, path: &str, as_: &str, body: Option<Value>) -> (u16, String, Option<String>) {
        let answer = self.call(method, path, as_, body).await;
        (
            answer.status,
            answer.body["code"].as_str().unwrap_or_default().to_owned(),
            answer.body["details"]["needs"].as_str().map(str::to_owned),
        )
    }

    /// Holds a post to the refusal of a caller who reads the row and lacks
    /// `needs` on it.
    async fn post_lacks(&self, needs: &str, path: &str, as_: &str, body: Value) {
        assert_eq!(self.refused(Method::POST, path, as_, Some(body)).await, lacks(needs), "POST {path}");
    }

    async fn patch_lacks(&self, needs: &str, path: &str, as_: &str, body: Value) {
        assert_eq!(self.refused(Method::PATCH, path, as_, Some(body)).await, lacks(needs), "PATCH {path}");
    }

    /// A document `owner` writes in the folder whose key is `folder`.
    async fn document(&self, owner: &str, folder: &str, title: &str) -> String {
        key(&self.post("documents", owner, json!({"folderId": folder, "title": title})).await)
    }

    async fn system(&self, act: Act) -> Value {
        self.store.run(Who::System, act).await.unwrap()
    }
}

fn lacks(needs: &str) -> (u16, String, Option<String>) {
    (403, "forbidden".to_owned(), Some(needs.to_owned()))
}

fn absent() -> (u16, String, Option<String>) {
    (404, "not_found".to_owned(), None)
}

fn key(row: &Value) -> String {
    row["id"].as_str().unwrap().to_owned()
}

/// An operation of a behavior of a document.
fn act(document: &str, operation: &str) -> String {
    format!("document/{document}/{operation}")
}

fn values(value: Value) -> Values {
    match value {
        Value::Object(members) => members,
        other => panic!("{other} is no object"),
    }
}

/// What a repository's call that is refused says the caller lacks.
fn needs(result: Result<Value, Error>) -> &'static str {
    match result {
        Ok(_) => "nothing",
        Err(Error::AccessRefused { needs: Some(needs), .. }) => needs,
        Err(err) => panic!("{err:?}"),
    }
}

/// The SHA-256 of no bytes, which every file here holds.
const EMPTY: &str = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855";

/// References and files are a row's own: a caller who reads it reads them,
/// and one who may write it changes them.
async fn references_and_files(app: &App, folder: &str) {
    let (owner, reader, commenter, editor, stranger) = (uuid(0xa1), uuid(0xa2), uuid(0xa3), uuid(0xa4), uuid(0xa5));
    let document = app.document(&owner, folder, "With files").await;
    let other = app.document(&owner, folder, "Referred to").await;
    let own = key(&app.post("documents", &reader, json!({"title": "Its own", "audience": "private"})).await);
    let to = |key: &str| json!({"table": "Document", "key": key});
    let begin = json!({"name": "notes.txt", "mediaType": "text/plain", "size": 0, "sha256": EMPTY});
    // A file begun on a row, its bytes in the bucket as its upload leaves
    // them.
    let upload = |row: String, as_: String| {
        let begin = begin.clone();
        async move {
            let begun = app.post(&format!("document/{row}/files"), &as_, begin).await;
            let name = begun["attachment"]["objectKey"].as_str().unwrap();
            app.bucket.put(name, "".into(), PutOptions::default()).await.unwrap();
            format!("document/{row}/files/{}", key(&begun["attachment"]))
        }
    };
    let at = format!("document/{document}");
    let (references, files) = (format!("{at}/references"), format!("{at}/files"));
    let file = upload(document.clone(), editor.clone()).await;
    app.ok(Method::POST, &format!("{file}/complete"), &editor, None).await;
    let pending = upload(document.clone(), editor.clone()).await;
    app.post(&references, &editor, json!({"to": to(&other)})).await;
    let writes = [
        (Method::POST, references.clone(), Some(json!({"to": to(&other), "role": "about"}))),
        (Method::POST, format!("{references}/remove"), Some(json!({"to": to(&other)}))),
        (Method::POST, files.clone(), Some(begin.clone())),
        (Method::POST, format!("{pending}/complete"), None),
        (Method::PATCH, format!("{file}/caption"), Some(json!({"caption": "Mine"}))),
        (Method::POST, format!("{file}/file"), Some(json!({"to": to(&own)}))),
        (Method::POST, format!("{file}/file"), Some(json!({"to": to(&own), "move": true}))),
        (Method::DELETE, file.clone(), None),
    ];
    for as_ in [&reader, &commenter] {
        for held in [&references, &files] {
            assert_eq!(app.ok(Method::GET, held, as_, None).await.as_array().unwrap().len(), 1, "{held}");
        }
        app.ok(Method::GET, &file, as_, None).await;
        for (method, path, body) in &writes {
            assert_eq!(app.refused(method.clone(), path, as_, body.clone()).await, lacks("edit"), "{method} {path} {body:?}");
        }
    }
    for (method, path, body) in &writes {
        assert_eq!(app.refused(method.clone(), path, &stranger, body.clone()).await, absent(), "{method} {path} {body:?}");
    }
    // A row its caller may write points at one it reads, and files nothing
    // onto it.
    app.post(&format!("document/{own}/references"), &reader, json!({"to": to(&document)})).await;
    let mine = upload(own.clone(), reader.clone()).await;
    app.ok(Method::POST, &format!("{mine}/complete"), &reader, None).await;
    app.post_lacks("edit", &format!("{mine}/file"), &reader, json!({"to": to(&document)})).await;
    // An agent run writes no more than the row lets one.
    app.system(Act::Update("Document", document.clone(), values(json!({"agentAccess": "readOnly"})))).await;
    let caption = format!("{file}/caption");
    app.patch_lacks("edit", &caption, &format!("agent={}/{editor}", uuid(0xb1)), json!({"caption": "Mine"})).await;
    assert_eq!(app.ok(Method::GET, &references, &editor, None).await.as_array().unwrap().len(), 1);
    let held = app.ok(Method::GET, &files, &editor, None).await;
    assert_eq!((held.as_array().unwrap().len(), &held[0]["caption"]), (1, &Value::Null));
    assert_eq!(app.patch(&caption, &editor, json!({"caption": "Theirs"})).await["caption"], "Theirs");
    app.ok(Method::POST, &format!("{pending}/complete"), &editor, None).await;
    app.post(&format!("{file}/file"), &editor, json!({"to": to(&other)})).await;
    app.post(&format!("{references}/remove"), &editor, json!({"to": to(&other)})).await;
    app.ok(Method::DELETE, &file, &editor, None).await;
}

fn case(name: &str) {
    println!("case: {name}");
}

/// Text with each `$name` read as the value of it a step names, the
/// longest name first.
fn named(text: &str, names: &BTreeMap<String, String>) -> String {
    let mut names: Vec<(&String, &String)> = names.iter().collect();
    names.sort_by_key(|(name, _)| std::cmp::Reverse(name.len()));
    names.iter().fold(text.to_owned(), |text, (name, value)| text.replace(&format!("${name}"), value))
}

/// The steps of audience_parity.json, whose answers runtime mode's handler
/// gives too (rules-runtime's tests/common/audience.rs).
async fn parity(app: &App) {
    let table: Value = serde_json::from_str(include_str!("audience_parity.json")).unwrap();
    let mut names = BTreeMap::new();
    for (name, n) in table["callers"].as_object().unwrap() {
        names.insert(name.clone(), uuid(u128::from_str_radix(n.as_str().unwrap(), 16).unwrap()));
    }
    let nowhere = uuid(0xff);
    for step in table["steps"].as_array().unwrap() {
        let Some(call) = step["call"].as_str() else {
            continue;
        };
        let (who, permissions) = step["as"].as_str().unwrap().split_once(':').unwrap_or((step["as"].as_str().unwrap(), ""));
        let who = match who.strip_prefix("agent=").and_then(|agent| agent.split_once('/')) {
            Some((run, for_whom)) => format!("agent={}/{}", names[run], names[for_whom]),
            None => names[who].clone(),
        };
        let as_ = format!("{who}:{permissions}");
        let (method, path) = call.split_once(' ').unwrap();
        let method: Method = method.parse().unwrap();
        let ask = |names: &BTreeMap<String, String>| {
            let body = step.get("body").map(|body| serde_json::from_str(&named(&body.to_string(), names)).unwrap());
            (named(path, names), body)
        };
        let (at, body) = ask(&names);
        if let Some(titles) = step.get("titles") {
            let (mut pages, mut listed, mut cursor) = (Vec::new(), Vec::new(), String::new());
            loop {
                let page = app.ok(Method::GET, &format!("{at}?limit={}{cursor}", step["limit"]), &as_, None).await;
                let items = page["items"].as_array().unwrap();
                pages.push(items.len());
                listed.extend(items.iter().map(|row| row["title"].as_str().unwrap().to_owned()));
                match page["next"].as_str() {
                    Some(next) => cursor = format!("&cursor={next}"),
                    None => break,
                }
            }
            listed.sort();
            assert_eq!((json!(pages), json!(listed)), (step["pages"].clone(), titles.clone()), "{step}");
            continue;
        }
        let answer = app.call(method.clone(), &at, &as_, body).await;
        if let Some(needs) = step["lacks"].as_str() {
            assert_eq!((answer.status, answer.body["details"]["needs"].as_str()), (403, Some(needs)), "{step}: {answer:?}");
        } else if let Some(hidden) = step["alike"].as_str() {
            assert!(step["absent"] != true || answer.status == 404, "{step}: {answer:?}");
            assert!((400..500).contains(&answer.status), "{step}: {answer:?}");
            let mut elsewhere = names.clone();
            let hidden = hidden.trim_start_matches('$');
            let row = elsewhere.insert(hidden.to_owned(), nowhere.clone()).unwrap();
            let (path, body) = ask(&elsewhere);
            let missing = app.call(method, &path, &as_, body).await;
            assert_eq!(answer.said(&row, &nowhere), missing.said(&row, &nowhere), "{step}");
        } else {
            assert_eq!(answer.status, 200, "{step}: {answer:?}");
            for (name, shown) in step["shows"].as_object().into_iter().flatten() {
                let shown: Value = serde_json::from_str(&named(&shown.to_string(), &names)).unwrap();
                assert_eq!(answer.body["data"][name], shown, "{step}: {answer:?}");
            }
            if let Some(name) = step["save"].as_str() {
                names.insert(name.to_owned(), key(&answer.body["data"]));
            }
        }
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn levels() {
    let store = Store::open().await;
    let bucket = Arc::new(InMemoryBucket::new("reference-files"));
    let router = |root: bool| {
        build_router(store.implementations(Handlers { authenticator: Arc::new(Callers { root }) }, bucket.clone()))
    };
    let (router, own) = (router(false), router(true));
    let app = App { router, bucket: bucket.clone(), store };
    let (owner, reader, commenter, editor, stranger, run) =
        (uuid(0xa1), uuid(0xa2), uuid(0xa3), uuid(0xa4), uuid(0xa5), uuid(0xb1));
    // A key no row holds.
    let nowhere = uuid(0xff);
    // First, over an empty store and callers of its own, since a list is
    // compared whole.
    parity(&app).await;
    case("the answers runtime mode gives for the same rows and callers");

    // The folder every case shares, whose documents inherit what it holds.
    let folder = key(&app
        .post(
            "folders",
            &owner,
            json!({
                "name": "Shared",
                "audience": "named",
                "audienceNamed": [reader],
                "audienceComment": [commenter],
                "audienceEdit": [editor],
            }),
        )
        .await);

    let document = app.document(&owner, &folder, "Read").await;
    let at = format!("documents/{document}");
    assert_eq!(app.ok(Method::GET, &at, &reader, None).await["title"], "Read");
    app.post(&act(&document, "comments/post"), &owner, json!({"body": "Hello"})).await;
    let messages = app.post(&act(&document, "comments/list-messages"), &reader, json!({})).await;
    assert_eq!(messages["items"].as_array().unwrap().len(), 1);
    // Its own state on the row, which asks no more than reading it.
    app.post(&act(&document, "comments/mark-read"), &reader, json!({"upTo": 1})).await;
    app.post_lacks("comment", &act(&document, "comments/post"), &reader, json!({"body": "Mine"})).await;
    app.post_lacks("comment", &act(&document, "revisions/propose"), &reader, json!({"patch": {"title": "Mine"}})).await;
    app.patch_lacks("edit", &at, &reader, json!({"title": "Mine"})).await;
    assert_eq!(app.refused(Method::DELETE, &at, &reader, None).await, lacks("edit"));
    assert_eq!(app.ok(Method::GET, &at, &reader, None).await["title"], "Read");
    case("a reader reads the row and its conversation, and is refused each write with the level it lacks");

    let document = app.document(&owner, &folder, "Comment").await;
    let at = format!("documents/{document}");
    let resolver = format!("{commenter}:library.resolve");
    app.post(&act(&document, "comments/post"), &owner, json!({"body": "Thread"})).await;
    app.post(&act(&document, "comments/post"), &commenter, json!({"body": "A thought"})).await;
    app.post(&act(&document, "comments/resolve"), &commenter, json!({"thread": 2})).await;
    // Comments' own rule stands beside the level: another's thread is
    // resolved by a holder of its resolvePermission.
    let refused = app.call(Method::POST, &act(&document, "comments/resolve"), &commenter, Some(json!({"thread": 1}))).await;
    assert_eq!(refused.status, 409, "{refused:?}");
    app.post(&act(&document, "comments/resolve"), &resolver, json!({"thread": 1})).await;
    app.post_lacks("comment", &act(&document, "comments/reopen"), &format!("{reader}:library.resolve"), json!({"thread": 1})).await;
    app.post(&act(&document, "revisions/propose"), &commenter, json!({"patch": {"title": "Better"}})).await;
    assert_eq!(app.ok(Method::GET, &at, &commenter, None).await["title"], "Comment");
    app.patch_lacks("edit", &at, &commenter, json!({"title": "Mine"})).await;
    assert_eq!(app.refused(Method::DELETE, &at, &commenter, None).await, lacks("edit"));
    // operationLevels raises pin, whose declaration asks for comment.
    app.post_lacks("edit", &act(&document, "comments/pin"), &commenter, json!({"message": 1})).await;
    app.post(&act(&document, "comments/pin"), &editor, json!({"message": 1})).await;
    case("a commenter comments, resolves a thread and proposes a change, and may not change the row");

    let document = app.document(&owner, &folder, "Edit").await;
    let at = format!("documents/{document}");
    let shared = format!("folders/{folder}");
    assert_eq!(app.patch(&at, &editor, json!({"title": "Edited"})).await["title"], "Edited");
    app.ok(Method::DELETE, &at, &editor, None).await;
    assert_eq!(app.refused(Method::GET, &at, &owner, None).await, absent());
    app.patch_lacks("share", &shared, &editor, json!({"audience": "everyone"})).await;
    app.patch_lacks("share", &shared, &editor, json!({"audienceEdit": [editor, stranger]})).await;
    app.patch_lacks("share", &shared, &editor, json!({"audienceEdit": null})).await;
    app.patch_lacks("share", &shared, &editor, json!({"audienceEveryone": "edit"})).await;
    // A value the row holds already is no change, so an editor may write
    // back the row it read.
    let same = json!({"name": "Shared by name", "audience": "named", "audienceEveryone": "read", "audienceEdit": [editor]});
    assert_eq!(app.patch(&shared, &editor, same).await["name"], "Shared by name");
    case("an editor changes and deletes the row, and may not change whom it is shared with");

    let own_folder = key(&app
        .post("folders", &owner, json!({"name": "Own", "audience": "named", "audienceEdit": [editor]}))
        .await);
    let at = format!("folders/{own_folder}");
    assert_eq!(app.refused(Method::PATCH, &at, &reader, Some(json!({"name": "Mine"}))).await, absent());
    app.patch(&at, &owner, json!({"audienceNamed": [reader]})).await;
    app.patch_lacks("edit", &at, &reader, json!({"name": "Mine"})).await;
    app.patch(&at, &format!("{editor}:library.share"), json!({"audienceNamed": [reader], "audienceComment": [commenter]})).await;
    app.patch_lacks("edit", &at, &commenter, json!({"name": "Mine"})).await;
    // The permission changes nothing of what a caller may do with the row.
    app.patch_lacks("edit", &at, &format!("{commenter}:library.share"), json!({"audienceEdit": [commenter]})).await;
    case("its owner shares the row, and so does an editor who holds the permission to");

    let document = app.document(&owner, &folder, "Hidden").await;
    let at = format!("documents/{document}");
    let listed = app.ok(Method::GET, "documents?limit=100", &stranger, None).await;
    assert!(!listed["items"].as_array().unwrap().iter().any(|row| row["title"] == "Hidden"));
    for (method, path, body) in [
        (Method::GET, at.clone(), None),
        (Method::PATCH, at.clone(), Some(json!({"title": "Mine"}))),
        (Method::DELETE, at.clone(), None),
        (Method::POST, act(&document, "comments/post"), Some(json!({"body": "Mine"}))),
        (Method::POST, act(&document, "comments/list-messages"), Some(json!({}))),
        (Method::POST, act(&document, "revisions/propose"), Some(json!({"patch": {"title": "Mine"}}))),
    ] {
        let kept = app.call(method.clone(), &path, &stranger, body.clone()).await;
        let missing = app.call(method, &path.replace(&document, &nowhere), &stranger, body).await;
        assert_eq!(kept.status, 404, "{path}");
        assert_eq!(kept.said(&document, &nowhere), missing.said(&document, &nowhere));
    }
    case("a row its caller does not read is not there, whatever the call");

    let open = key(&app.post("documents", &owner, json!({"title": "Open", "audience": "everyone"})).await);
    let at = format!("documents/{open}");
    let set = |change: Value| Act::Update("Document", open.clone(), values(change));
    app.ok(Method::GET, &at, &stranger, None).await;
    app.post_lacks("comment", &act(&open, "comments/post"), &stranger, json!({"body": "Hi"})).await;
    app.system(set(json!({"audienceEveryone": "comment"}))).await;
    app.post(&act(&open, "comments/post"), &stranger, json!({"body": "Hi"})).await;
    app.patch_lacks("edit", &at, &stranger, json!({"title": "Mine"})).await;
    app.system(set(json!({"audienceEdit": [editor]}))).await;
    app.patch(&at, &editor, json!({"title": "Open to editors"})).await;
    app.system(set(json!({"audienceEveryone": "edit"}))).await;
    app.patch(&at, &stranger, json!({"title": "Open to all"})).await;
    case("a row everyone sees gives everyone the level it names, and the later ones to those it lists");

    let outer = key(&app
        .post("folders", &owner, json!({"name": "Outer", "audience": "named", "audienceNamed": [reader]}))
        .await);
    let inner = key(&app.post("folders", &owner, json!({"name": "Inner", "parentId": outer, "audience": "inherit"})).await);
    let document = app.document(&owner, &inner, "Deep").await;
    let (at, outer) = (format!("documents/{document}"), format!("folders/{outer}"));
    app.patch_lacks("edit", &at, &reader, json!({"title": "Mine"})).await;
    // Only a later level changes: who reads the row stays as it was.
    app.patch(&outer, &owner, json!({"audienceComment": [reader]})).await;
    app.post(&act(&document, "comments/post"), &reader, json!({"body": "Now I may"})).await;
    app.patch(&outer, &owner, json!({"audienceComment": [], "audienceEdit": [reader]})).await;
    app.patch(&at, &reader, json!({"title": "Deeper"})).await;
    app.patch(&outer, &owner, json!({"audienceEdit": []})).await;
    app.patch_lacks("edit", &at, &reader, json!({"title": "Mine"})).await;
    app.patch(&outer, &owner, json!({"audienceNamed": []})).await;
    assert_eq!(app.refused(Method::GET, &at, &reader, None).await, absent());
    case("a row that inherits holds its parent's levels, and follows them through every folder between");

    let below = format!("folders/{folder}/documents");
    let made = app.post("documents", &editor, json!({"folderId": folder, "title": "By an editor"})).await;
    assert_eq!(made["folderId"], folder.as_str());
    let made = app.post(&below, &editor, json!({"title": "By an editor, by the path"})).await;
    assert_eq!(made["folderId"], folder.as_str());
    for as_ in [&reader, &commenter] {
        app.post_lacks("edit", "documents", as_, json!({"folderId": folder, "title": "Mine"})).await;
        app.post_lacks("edit", &below, as_, json!({"title": "Mine"})).await;
    }
    // A folder its caller does not see is answered as one that is not
    // there.
    let title = Some(json!({"title": "Mine"}));
    let kept = app.call(Method::POST, &below, &stranger, title.clone()).await;
    let missing = app.call(Method::POST, &format!("folders/{nowhere}/documents"), &stranger, title).await;
    assert_eq!((kept.status, &kept.body["detail"]), (404, &json!("Folder not found")), "{kept:?}");
    assert_eq!(kept.said(&folder, &nowhere), missing.said(&folder, &nowhere));
    let named = |folder: &str| Some(json!({"folderId": folder, "title": "Mine"}));
    let kept = app.call(Method::POST, "documents", &stranger, named(&folder)).await;
    let missing = app.call(Method::POST, "documents", &stranger, named(&nowhere)).await;
    assert_eq!(kept.status, 400, "{kept:?}");
    assert_eq!(kept.said(&folder, &nowhere), missing.said(&folder, &nowhere));
    // As it is for a caller the database alone answers, whose foreign key
    // no folder holds.
    let violated = app.call(Method::POST, "documents", &owner, named(&nowhere)).await;
    assert_eq!(missing.said(&folder, &nowhere), violated.said(&folder, &nowhere));
    let mine = key(&app.post("documents", &reader, json!({"title": "A reader's own", "audience": "private"})).await);
    app.patch_lacks("edit", &format!("documents/{mine}"), &reader, json!({"folderId": folder})).await;
    let theirs = key(&app.post("documents", &editor, json!({"title": "An editor's own", "audience": "private"})).await);
    let moved = app.patch(&format!("documents/{theirs}"), &editor, json!({"folderId": folder})).await;
    assert_eq!(moved["folderId"], folder.as_str());
    let titles = app.system(Act::Titles("Document")).await;
    assert!(!titles.as_array().unwrap().contains(&json!("Mine")), "{titles}");
    case("a create under a row, and a move there, needs its caller to be able to write that row");

    let document = app.document(&owner, &folder, "Proposed").await;
    let propose = act(&document, "revisions/propose");
    app.post_lacks("share", &propose, &commenter, json!({"patch": {"audience": "everyone"}})).await;
    let elsewhere = key(&app
        .post("folders", &owner, json!({"name": "Elsewhere", "audience": "named", "audienceNamed": [commenter]}))
        .await);
    app.post_lacks("edit", &propose, &commenter, json!({"patch": {"folderId": elsewhere}})).await;
    app.post(&propose, &owner, json!({"patch": {"audience": "private"}})).await;
    case("a proposal asks for what its fields would ask of an update");

    let document = app.document(&owner, &folder, "For agents").await;
    let at = format!("documents/{document}");
    let for_commenter = format!("agent={run}/{commenter}");
    let for_editor = format!("agent={run}/{editor}");
    app.post(&act(&document, "comments/post"), &for_commenter, json!({"body": "On behalf"})).await;
    app.patch_lacks("edit", &at, &for_commenter, json!({"title": "Mine"})).await;
    app.patch(&at, &for_editor, json!({"title": "By an agent"})).await;
    app.system(Act::Update("Document", document.clone(), values(json!({"agentAccess": "readOnly"})))).await;
    app.ok(Method::GET, &at, &for_editor, None).await;
    app.patch_lacks("edit", &at, &for_editor, json!({"title": "Again"})).await;
    app.post_lacks("comment", &act(&document, "comments/post"), &for_editor, json!({"body": "Again"})).await;
    case("an agent run holds the level of whom it acts for, and reads alone where the row says so");

    references_and_files(&app, &folder).await;
    case("a reader reads the row's references and files, and an editor changes them");

    let sheet = json!({"owner": owner, "title": "Sheet", "audience": "named", "audienceNamed": [reader], "audienceEdit": [editor]});
    let sheet = key(&app.store.run(Who::User(&owner), Act::Create("Sheet", values(sheet))).await.unwrap());
    let update = |change: Value| Act::Update("Sheet", sheet.clone(), values(change));
    let of_all = || Act::UpdateMany("Sheet", "Sheet".to_owned(), values(json!({"audience": "everyone"})));
    let comment = || Act::Comment("Sheet", sheet.clone());
    assert_eq!(needs(app.store.run(Who::User(&reader), comment()).await), "edit");
    assert_eq!(needs(app.store.run(Who::User(&editor), comment()).await), "nothing");
    assert_eq!(needs(app.store.run(Who::User(&editor), update(json!({"owner": editor}))).await), "share");
    assert_eq!(needs(app.store.run(Who::User(&editor), of_all()).await), "share");
    let given = json!({"owner": editor, "audienceNamed": [reader, owner]});
    assert_eq!(needs(app.store.run(Who::User(&owner), update(given)).await), "nothing");
    case("a table with read and edit alone asks edit for a comment, and keeps its owner to its owner");

    let private = key(&app.post("folders", &owner, json!({"name": "Private", "audience": "private"})).await);
    let document = app.document(&owner, &folder, "Placed").await;
    let propose = act(&document, "revisions/propose");
    let to = |folder: &str| Some(json!({"patch": {"folderId": folder}}));
    let kept = app.call(Method::POST, &propose, &commenter, to(&private)).await;
    let missing = app.call(Method::POST, &propose, &commenter, to(&nowhere)).await;
    assert_eq!((kept.status, &kept.body["detail"]), (404, &json!("Folder not found")), "{kept:?}");
    assert_eq!(kept.said(&private, &nowhere), missing.said(&private, &nowhere));
    case("a proposal under a row that is not there for its caller is answered alike whether one holds the key");

    for who in [Who::System, Who::Unkept(&stranger)] {
        let below = json!({"folderId": private, "title": "Kept to no caller", "createdBy": owner});
        app.store.run(who, Act::Create("Document", values(below))).await.unwrap();
        app.store.run(who, update(json!({"audience": "private", "owner": reader}))).await.unwrap();
        app.store.run(who, comment()).await.unwrap();
        assert_eq!(app.store.run(who, of_all()).await.unwrap(), json!(1));
    }
    case("repositories opened for no caller, and the system's, are held to no level");

    // Under an authenticator whose rule is the project's own, that rule
    // says who holds the permission to share.
    let app = App { router: own, bucket, store: app.store };
    let document = app.document(&owner, &folder, "Matched").await;
    let propose = act(&document, "revisions/propose");
    let wide = json!({"patch": {"audience": "everyone"}});
    app.post_lacks("share", &propose, &format!("{commenter}:library"), wide.clone()).await;
    app.post(&propose, &format!("{commenter}:root"), wide).await;
    case("a proposal asks the project's own rule who holds the permission to share");
    app.store.close().await;
}
