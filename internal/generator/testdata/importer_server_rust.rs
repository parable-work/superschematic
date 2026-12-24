//! The generated Rust server of fixture-importer-api (#820) as
//! internal/importtest drives it: the API's routes, and the routes under
//! /test its cases reach behind them with. CREATE_SQL is the database's
//! create.sql, and DATABASE_URL a Postgres database, or SQLITE_FILE a file.

mod database;

use std::collections::HashMap;
use std::sync::{Arc, Mutex};

use api::runtime::bucket::{Bucket, ListOptions, LocalBucket};
use api::runtime::importer::{Caller, Imports, Person, PersonOf, Stop};
use api::runtime::worker::WorkerQueue;
use api::runtime::{
    ActingFor, ApiError, Authenticator, BoxError, Credential, Principal, PrincipalKind,
};
use api::{build_router, Deps, Handlers, Implementations};
use async_trait::async_trait;
use axum::extract::Path;
use axum::routing::post;
use axum::Json;
use database::Database;
use http::StatusCode;
use serde_json::{json, Value};

/// What a person holds now in place of what their header says: a list of
/// permissions, null for one no one can look up, a text for the code of one
/// who may not go on.
#[derive(Clone, Default)]
struct People(Arc<Mutex<HashMap<String, Value>>>);

#[async_trait]
impl PersonOf for People {
    async fn person(&self, caller: &Caller) -> Result<Person, ApiError> {
        let now = self.0.lock().unwrap().get(&caller.subject).cloned();
        Ok(match now {
            None => Person::Holds(caller.permissions.clone()),
            Some(Value::Array(held)) => {
                Person::Holds(held.iter().map(|held| held.as_str().unwrap().to_owned()).collect())
            }
            Some(Value::String(code)) => {
                Person::Stopped(Stop::new(code, "The person who started the import may not go on"))
            }
            Some(_) => Person::Unknown,
        })
    }
}

struct Callers;

#[async_trait]
impl Authenticator for Callers {
    async fn authenticate(
        &self,
        request: &http::request::Parts,
    ) -> Result<Option<Principal>, ApiError> {
        let header = |name| request.headers.get(name).and_then(|value| value.to_str().ok());
        let Some(token) = header("authorization").and_then(|value| value.strip_prefix("Test ")) else {
            return Ok(None);
        };
        let (subject, held) = token.split_once(':').unwrap_or((token, ""));
        let mut principal = Principal::new(subject, held.split(',').filter(|held| !held.is_empty()));
        if let Some(extra) = header("x-test-principal") {
            let extra: Value = serde_json::from_str(extra).unwrap();
            // A service is no principal of this runtime's; it calls as the
            // kind that acts for itself.
            principal.kind = match extra["kind"].as_str() {
                None => PrincipalKind::User,
                Some("party") => PrincipalKind::Party,
                Some("agentRun") => PrincipalKind::Agent,
                Some(_) => PrincipalKind::Extension,
            };
            principal.acting_for = extra["actingFor"]["subject"].as_str().map(ActingFor::user);
            principal.credential = extra
                .get("credential")
                .map(|credential| serde_json::from_value::<Credential>(credential.clone()).unwrap());
        }
        Ok(Some(principal))
    }
}

/// Settles every message that is due, `workers` of them at a time, and says
/// what those that failed were logged with.
async fn drain(imports: &Imports, workers: u64) -> Result<Value, BoxError> {
    let mut each = tokio::task::JoinSet::new();
    for _ in 0..workers.max(1) {
        let imports = imports.clone();
        each.spawn(async move {
            let queue = imports.queue()?;
            let mut failed = Vec::new();
            while let Some(claim) = queue.claim(1, queue.lease()).await?.pop() {
                let part = &claim.message;
                match imports.handle(&part.import_id, part.part, part.last).await {
                    Ok(()) => queue.complete(&claim.id, &claim.token).await?,
                    Err(err) => {
                        failed.push(err.to_string());
                        queue.fail(&claim.id, &claim.token, &err.to_string()).await?;
                    }
                }
            }
            Ok::<_, BoxError>(failed)
        });
    }
    let mut failed = Vec::new();
    for errors in each.join_all().await {
        failed.extend(errors?);
    }
    Ok(json!({"errors": failed}))
}

#[derive(Clone)]
struct Behind {
    database: Database,
    files: Arc<dyn Bucket>,
    imports: Imports,
    people: People,
}

impl Behind {
    async fn run(&self, route: &str, body: Value) -> Result<Value, BoxError> {
        Ok(match route {
            "sql" => self.database.sql(body["text"].as_str().unwrap()).await?,
            "person" => {
                let subject = body["subject"].as_str().unwrap().to_owned();
                let mut people = self.people.0.lock().unwrap();
                match body.get("now") {
                    Some(now) => people.insert(subject, now.clone()),
                    None => people.remove(&subject),
                };
                json!({})
            }
            "objects" => {
                let page = self.files.list(ListOptions::default()).await?;
                page.objects.into_iter().map(|held| held.name).collect()
            }
            "prune" => json!({"pruned": self.imports.prune(100).await?}),
            "handle" => {
                let message = &body["message"];
                let part = message["part"].as_f64().unwrap();
                let last = body["last"].as_bool().unwrap_or(false);
                match self.imports.handle(&message["importId"], part, last).await {
                    Ok(()) => json!({}),
                    Err(err) => json!({"error": err.to_string()}),
                }
            }
            "drain" => drain(&self.imports, body["workers"].as_u64().unwrap_or(1)).await?,
            _ => return Err(format!("no route /test/{route}").into()),
        })
    }
}

#[tokio::main]
async fn main() -> Result<(), BoxError> {
    let create = std::fs::read_to_string(std::env::var("CREATE_SQL")?)?;
    let database = Database::open(&create).await?;
    let files: Arc<dyn Bucket> = Arc::new(LocalBucket::new("files", std::env::var("FILES_DIR")?)?);
    let people = People::default();
    let deps = Deps {
        config: api::config::load_env_config()?,
        db: database.db(),
        fixture_importer_files: Arc::clone(&files),
        span: tracing::Span::none(),
    };
    let handlers = Handlers {
        authenticator: Arc::new(Callers),
        import_person: Some(Arc::new(people.clone())),
    };
    let imports = api::importers::importers(&deps, &handlers)?;
    let opened = database.clone();
    let behind = Behind { database, files, imports: imports.clone(), people };
    let router = build_router(Implementations::new(handlers, deps.db, imports)).route(
        "/test/{route}",
        post(move |Path(route): Path<String>, Json(body): Json<Value>| async move {
            match behind.run(&route, body).await {
                Ok(body) => (StatusCode::OK, Json(body)),
                Err(err) => {
                    let body = json!({"error": err.to_string()});
                    (StatusCode::INTERNAL_SERVER_ERROR, Json(body))
                }
            }
        }),
    );
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await?;
    println!("LISTENING {}", listener.local_addr()?.port());
    let mut stop = tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate())?;
    axum::serve(listener, router)
        .with_graceful_shutdown(async move {
            stop.recv().await;
        })
        .await?;
    opened.close().await
}
