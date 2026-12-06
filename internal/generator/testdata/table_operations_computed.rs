//! The generated Rust server of fixture-steps-view-api (#812): its router,
//! with no socket under it, serving views whose members hold values the
//! behaviors of fixture-steps-db's tables compute at a read. BatchView's
//! progress is @computed("rollups.values"), the values of the Rollups Batch
//! implements, counted at each read from the steps that point at the batch;
//! StepView's blocked is @computed("dependencies.blocked"). A read, a list,
//! a create and a delete fill each from its use's view, read through the
//! behaviors' core as the caller, and BatchActions' route of the rollups'
//! view answers the same values (#1008). The cases are the TypeScript server's
//! (computed_view_runtime.test.ts), on a SQLite file with the crate's
//! `sqlite` feature and on Postgres without it.

use std::sync::Arc;

use api::database_types::orm::{Caller, Error, WriteOptions};
use api::runtime::{ApiError, Authenticator, Principal};
use api::{build_router, Handlers, Implementations};
use async_trait::async_trait;
use axum::body::Body;
use axum::Router;
use http::{Method, Request, StatusCode};
use http_body_util::BodyExt;
use serde_json::{json, Value};
use tower::ServiceExt;

/// The scenario's authenticator: Authorization: Bearer <subject> is that
/// subject, holding no permission; no header, no caller.
struct Bearer;

#[async_trait]
impl Authenticator for Bearer {
    async fn authenticate(&self, request: &http::request::Parts) -> Result<Option<Principal>, ApiError> {
        let subject = request
            .headers
            .get(http::header::AUTHORIZATION)
            .and_then(|value| value.to_str().ok())
            .and_then(|value| value.strip_prefix("Bearer "))
            .filter(|subject| !subject.is_empty());
        Ok(subject.map(|subject| Principal::new(subject, Vec::<String>::new())))
    }
}

/// Who moves a step and adds its blockers.
fn sam() -> Caller {
    Caller {
        subject: "sam".to_owned(),
        permissions: Vec::new(),
        stands_in: false,
        ..Default::default()
    }
}

/// The database on a SQLite file of the test's own, holding the build's
/// SQLite DDL.
#[cfg(feature = "sqlite")]
mod store {
    use super::*;
    use api::database_types::orm::sqlite::Repositories;
    use api::runtime::orm::sqlite::{rusqlite, Database};

    pub type Db = Arc<Database>;

    pub async fn open() -> Db {
        let dir = std::env::temp_dir().join(format!("computed-view-sqlite-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).expect("create the directory");
        let path = dir.join("steps.sqlite");
        rusqlite::Connection::open(&path)
            .and_then(|connection| connection.execute_batch(include_str!("../create.sql")))
            .expect("create the tables");
        Arc::new(Database::open(&path).expect("open the file"))
    }

    pub async fn close(db: Db) {
        let dir = db.path().parent().map(std::path::Path::to_path_buf);
        drop(db);
        if let Some(dir) = dir {
            let _ = std::fs::remove_dir_all(dir);
        }
    }

    /// Runs an operation of a step's use as sam.
    pub async fn operate(db: &Db, key: Value, member: &'static str, operation: &'static str, params: Value) -> Result<Value, Error> {
        db.write_async(move |connection| {
            let orm = Repositories::new(connection)?.with_caller(sam());
            orm.step()?
                .untyped()
                .operation(member, operation, &key, &params, &WriteOptions::default())
        })
        .await
    }
}

/// The database in a schema of the test's own on the Postgres
/// SUPERSCHEMATIC_RULES_TEST_DATABASE_URL names, holding the build's
/// Postgres DDL.
#[cfg(not(feature = "sqlite"))]
mod store {
    use super::*;
    use api::database_types::orm::postgres::Repositories;
    use api::runtime::postgres::{self, Pool};
    use api::runtime::stackconfig::Database;

    pub struct Db {
        pub pool: Pool,
        admin: Pool,
        schema: String,
    }

    pub async fn open() -> Db {
        let url = std::env::var("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL").expect("the database's URL");
        let schema = format!("computed_view_rust_{}", std::process::id());
        let admin = postgres::connect(&Database::Url(url.clone())).expect("the admin pool");
        let client = admin.get().await.expect("connect");
        client
            .batch_execute(&format!("CREATE SCHEMA {schema}"))
            .await
            .expect("create the schema");
        let separator = if url.contains('?') { '&' } else { '?' };
        let scoped = format!("{url}{separator}options=-c%20search_path%3D{schema}%2Cpublic");
        let pool = postgres::connect(&Database::Url(scoped)).expect("the pool");
        pool.get()
            .await
            .expect("connect")
            .batch_execute(include_str!("../create.sql"))
            .await
            .expect("create the tables");
        Db { pool, admin, schema }
    }

    pub async fn close(db: Db) {
        let client = db.admin.get().await.expect("connect");
        drop(db.pool);
        client
            .batch_execute(&format!("DROP SCHEMA {} CASCADE", db.schema))
            .await
            .expect("drop the schema");
    }

    /// Runs an operation of a step's use as sam.
    pub async fn operate(db: &Db, key: Value, member: &'static str, operation: &'static str, params: Value) -> Result<Value, Error> {
        let mut client = db.pool.get().await.expect("connect");
        let transaction = client.transaction().await.expect("begin");
        let answer = {
            let orm = Repositories::new(&transaction)?.with_caller(sam());
            orm.step()?
                .untyped()
                .operation(member, operation, &key, &params, &WriteOptions::default())
                .await?
        };
        transaction.commit().await.expect("commit");
        Ok(answer)
    }
}

struct Reply {
    status: StatusCode,
    body: Value,
}

async fn call(router: &Router, method: Method, path: &str, body: Option<Value>) -> Reply {
    let mut request = Request::builder()
        .method(method)
        .uri(format!("/api{path}"))
        .header(http::header::AUTHORIZATION, "Bearer sam");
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
    let body = if bytes.is_empty() {
        Value::Null
    } else {
        serde_json::from_slice(&bytes).expect("a JSON body")
    };
    Reply { status, body }
}

/// A new batch of a title, as the API answers it.
async fn batch(router: &Router, title: &str) -> Value {
    let created = call(router, Method::POST, "/batches", Some(json!({"title": title}))).await;
    assert_eq!(created.status, StatusCode::OK, "{}", created.body);
    created.body["data"].clone()
}

/// A new step of the batch, as the API answers it.
async fn step(router: &Router, batch: &Value, title: &str, estimate: Option<i64>) -> Value {
    let id = batch["id"].as_str().expect("the batch's key");
    let created = call(router, Method::POST, &format!("/batches/{id}/steps"), Some(json!({"title": title, "estimate": estimate}))).await;
    assert_eq!(created.status, StatusCode::OK, "{}", created.body);
    created.body["data"].clone()
}

#[tokio::test(flavor = "multi_thread")]
async fn a_view_member_a_behavior_computes_at_a_read() {
    let db = Arc::new(store::open().await);
    let handlers = Handlers {
        authenticator: Arc::new(Bearer),
    };
    #[cfg(feature = "sqlite")]
    let router = build_router(Implementations::new(handlers, Arc::clone(&*db)));
    #[cfg(not(feature = "sqlite"))]
    let router = build_router(Implementations::new(handlers, db.pool.clone()));
    let mv = |key: &Value, to: &str| store::operate(&db, key.clone(), "status", "transition", json!({"to": to}));

    // A read fills a batch's progress from its rollups, counted at the
    // read.
    let made = batch(&router, "Read").await;
    let a = step(&router, &made, "a", Some(3)).await;
    step(&router, &made, "b", Some(5)).await;
    mv(&a["id"], "doing").await.expect("start a");
    mv(&a["id"], "done").await.expect("finish a");
    let id = made["id"].as_str().expect("the batch's key");
    let read = call(&router, Method::GET, &format!("/batches/{id}"), None).await;
    assert_eq!(read.status, StatusCode::OK, "{}", read.body);
    let data = read.body["data"].as_object().expect("the batch's view");
    let mut members: Vec<&str> = data.keys().map(String::as_str).collect();
    members.sort_unstable();
    assert_eq!(members, ["id", "progress", "status", "title"]);
    assert_eq!(data["status"], "running");
    assert_eq!(
        data["progress"],
        json!({"steps": 2, "byStatus": {"done": 1, "todo": 1}, "estimate": 8, "done": false, "anyFailed": false})
    );
    let missing = call(&router, Method::GET, "/batches/00000000-0000-4000-8000-000000000000", None).await;
    assert_eq!(missing.status, StatusCode::NOT_FOUND, "{}", missing.body);

    // The view a @behaviorOperations set serves for a use that computes a
    // value at a read (#1008): a batch's rollups view answers the values
    // its progress holds.
    let viewed = call(&router, Method::GET, &format!("/batch/{id}/rollups/view"), None).await;
    assert_eq!(viewed.status, StatusCode::OK, "{}", viewed.body);
    assert_eq!(viewed.body["data"], json!({"values": read.body["data"]["progress"]}), "{}", viewed.body);
    let missing = call(&router, Method::GET, "/batch/00000000-0000-4000-8000-000000000000/rollups/view", None).await;
    assert_eq!(missing.status, StatusCode::NOT_FOUND, "{}", missing.body);

    // A list reads each row's progress.
    let first = batch(&router, "Listed one").await;
    let second = batch(&router, "Listed two").await;
    step(&router, &second, "only", None).await;
    let listed = call(&router, Method::GET, "/batches?limit=100", None).await;
    assert_eq!(listed.status, StatusCode::OK, "{}", listed.body);
    let items = listed.body["data"]["items"].as_array().expect("a page");
    let of = |batch: &Value| {
        items
            .iter()
            .find(|item| item["id"] == batch["id"])
            .map(|item| item["progress"].clone())
            .unwrap_or(Value::Null)
    };
    assert_eq!(of(&first)["steps"], 0, "{}", listed.body);
    assert_eq!(of(&second)["steps"], 1, "{}", listed.body);
    assert_eq!(of(&second)["byStatus"], json!({"todo": 1}), "{}", listed.body);

    // A create and a delete answer the progress of the row as it is and as
    // it was.
    let short = batch(&router, "Short-lived").await;
    assert_eq!(short["progress"]["steps"], 0, "{short}");
    assert_eq!(short["progress"]["done"], true, "{short}");
    let short_id = short["id"].as_str().expect("the batch's key");
    let deleted = call(&router, Method::DELETE, &format!("/batches/{short_id}"), None).await;
    assert_eq!(deleted.status, StatusCode::OK, "{}", deleted.body);
    assert_eq!(deleted.body["data"]["progress"]["steps"], 0, "{}", deleted.body);
    assert_eq!(call(&router, Method::GET, &format!("/batches/{short_id}"), None).await.status, StatusCode::NOT_FOUND);

    // A step's blocked is its Dependencies' view.
    let blocked = batch(&router, "Blocked").await;
    let before = step(&router, &blocked, "first", None).await;
    let after = step(&router, &blocked, "second", None).await;
    assert_eq!(after["blocked"], false, "{after}");
    store::operate(&db, after["id"].clone(), "dependencies", "addBlocker", json!({"id": before["id"]}))
        .await
        .expect("add the blocker");
    let after_id = after["id"].as_str().expect("the step's key");
    let read = call(&router, Method::GET, &format!("/steps/{after_id}"), None).await;
    assert_eq!(read.status, StatusCode::OK, "{}", read.body);
    assert_eq!(read.body["data"]["blocked"], true, "{}", read.body);
    assert_eq!(read.body["data"]["batchId"], blocked["id"], "{}", read.body);
    mv(&before["id"], "doing").await.expect("start the blocker");
    mv(&before["id"], "done").await.expect("finish the blocker");
    let read = call(&router, Method::GET, &format!("/steps/{after_id}"), None).await;
    assert_eq!(read.body["data"]["blocked"], false, "{}", read.body);

    drop(router);
    if let Ok(db) = Arc::try_unwrap(db) {
        store::close(db).await;
    }
}
