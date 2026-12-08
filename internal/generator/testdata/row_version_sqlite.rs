//! The generated Rust server of fixture-optimistic-api over a SQLite file
//! (#1054): a view that lists `_version` carries the row's version, on a
//! create, a read, an update and a list.

use std::sync::Arc;

use api::runtime::orm::sqlite::{rusqlite, Database};
use api::runtime::{ApiError, Authenticator, Principal, RequestContext};
use api::{build_router, Handlers, Implementations, ShelvesImplementation, ShelvesShelfLabelArgs};
use async_trait::async_trait;
use axum::body::Body;
use axum::Router;
use http::{Method, Request, StatusCode};
use http_body_util::BodyExt;
use serde_json::{json, Value};
use tower::ServiceExt;

const ADA: &str = "11111111-1111-4111-8111-111111111111";

/// Authorization: Bearer <subject> is that subject; no header, no caller.
struct Bearer;

#[async_trait]
impl Authenticator for Bearer {
    async fn authenticate(&self, request: &http::request::Parts) -> Result<Option<Principal>, ApiError> {
        let token = request
            .headers
            .get(http::header::AUTHORIZATION)
            .and_then(|value| value.to_str().ok())
            .and_then(|value| value.strip_prefix("Bearer "))
            .filter(|token| !token.is_empty());
        Ok(token.map(|token| Principal::new(token, Vec::<&str>::new())))
    }
}

/// The project's implementation of shelfLabel, the one operation no
/// generated handler serves, which this test does not call.
struct Shelves;

#[async_trait]
impl ShelvesImplementation for Shelves {
    async fn shelf_label(
        &self,
        _ctx: RequestContext,
        _args: ShelvesShelfLabelArgs,
    ) -> Result<api::types::ShelfLabel, ApiError> {
        unimplemented!("the test calls no shelfLabel")
    }
}

/// The router over a file of the test's own, holding the build's SQLite
/// DDL, and the directory that holds the file.
fn server() -> (Router, std::path::PathBuf) {
    let dir = std::env::temp_dir().join(format!(
        "optimistic-sqlite-{}-{:?}",
        std::process::id(),
        std::thread::current().id()
    ));
    let _ = std::fs::remove_dir_all(&dir);
    std::fs::create_dir_all(&dir).expect("create the directory");
    let path = dir.join("pantry.sqlite");
    rusqlite::Connection::open(&path)
        .and_then(|connection| connection.execute_batch(include_str!("../create.sql")))
        .expect("create the tables");
    let db = Arc::new(Database::open(&path).expect("open the file"));
    let handlers = Handlers {
        shelves: Arc::new(Shelves),
        authenticator: Arc::new(Bearer),
    };
    (build_router(Implementations::new(handlers, db)), dir)
}

/// The data of a call that succeeds, as ada.
async fn ok(router: &Router, method: Method, path: &str, body: Option<Value>) -> Value {
    let mut request = Request::builder()
        .method(method)
        .uri(format!("/api{path}"))
        .header(http::header::AUTHORIZATION, format!("Bearer {ADA}"));
    let body = match body {
        Some(body) => {
            request = request.header(http::header::CONTENT_TYPE, "application/json");
            Body::from(body.to_string())
        }
        None => Body::empty(),
    };
    let response = router
        .clone()
        .oneshot(request.body(body).expect("a request"))
        .await
        .expect("the router answers");
    let status = response.status();
    let bytes = response.into_body().collect().await.expect("a body").to_bytes();
    let body: Value = serde_json::from_slice(&bytes).expect("a JSON body");
    assert_eq!(status, StatusCode::OK, "{body}");
    body["data"].clone()
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_view_carries_the_rows_version() {
    let (router, dir) = server();

    let created = ok(&router, Method::POST, "/shelves", Some(json!({"label": "Top"}))).await;
    let id = created["id"].as_str().expect("the shelf's id").to_owned();
    let version = created["_version"].as_i64().expect("a create answers the row's version");
    assert_eq!(created["label"], "Top");

    let read = ok(&router, Method::GET, &format!("/shelves/{id}"), None).await;
    assert_eq!(read, created);

    // An update bumps the version, and its answer carries the next.
    let moved = ok(&router, Method::PATCH, &format!("/shelves/{id}"), Some(json!({"label": "Moved"}))).await;
    assert_eq!(moved["label"], "Moved");
    assert_eq!(moved["_version"].as_i64(), Some(version + 1));

    let listed = ok(&router, Method::GET, "/shelves", None).await;
    let items = listed["items"].as_array().expect("a page's items");
    assert_eq!(items.len(), 1);
    assert_eq!(items[0], moved);

    let _ = std::fs::remove_dir_all(dir);
}
