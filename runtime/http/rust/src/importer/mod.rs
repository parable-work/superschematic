//! A declared importer (#820): the start and cancel routes of an
//! `@importer` class, and the worker of its queue.
//!
//! A start reads its multipart body as it arrives. The file's records are
//! kept in the bucket a part at a time (the `file` module), and once the
//! file is whole one transaction marks the import queued and writes the
//! first part's message. A file that is refused, for its form, its columns
//! or its size, leaves nothing. A start under an `Idempotency-Key` keeps the
//! key on the import: a repeat of it by the same person, with the same file
//! and options, answers the import the first one started, and starts none.
//!
//! The worker settles a part's lines in order, each in a transaction of its
//! own that also records the line's result and moves the import past it. So
//! a line is settled once, however often its message is delivered, and two
//! deliveries at once settle different lines. A line runs as the person who
//! started the import, with what they may do when it runs, narrowed to what
//! they held when they started it: [`PersonOf`] looks them up before each
//! line, and an import of a person who is gone, disabled or no longer
//! allowed fails, and says why.
//!
//! A line finds its row by the importer's key, read as the person. A row it
//! finds is changed by the table's update, or left as it is; for a key it
//! finds no row under it runs the table's create, whose own conflict is
//! what a line gets that names a row the person may not read. Each is the
//! table's own handler ([`crate::orm::routes`]), with its checks, its rules
//! and its events. A line refused is recorded with what its route would
//! have answered, less any words that repeat the line's own values, and the
//! lines after it go on. Any other failure is no line's: the message fails
//! and is tried again, and an import whose message is out of tries fails.
//!
//! The TypeScript runtime's `importer.ts` and the Go runtime's `importer`
//! package do the same.

use std::collections::{BTreeMap, HashMap};
use std::future::Future;
use std::sync::Arc;
use std::time::{Duration, SystemTime};

use aws_lc_rs::digest;
use http::header::{CONTENT_TYPE, RETRY_AFTER};
use http::{HeaderMap, HeaderName, HeaderValue, StatusCode};
use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};
use tracing::instrument::WithSubscriber;
use tracing::subscriber::NoSubscriber;
use uuid::Uuid;

use crate::access::teams::TeamReader;
use crate::auth::{has_any_permission, Authenticator, CredentialKind, Principal, PrincipalKind};
use crate::batch::{is_database_busy, ATTEMPTS};
use crate::bucket::{Body, Bucket, BucketError, Bytes, PutOptions};
use crate::idempotency;
use crate::moderation::RestrictionReader;
use crate::orm::routes::{TableOperation, TableRequest};
use crate::orm::store::{SqlValue, Store, StoreClient, StoreTx};
use crate::orm::{wire, Error};
use crate::queue::{QueueDefinition, QueueError};
use crate::tenancy::{current_tenant, scope_tenant, TenantContext};
use crate::uuid62::{parse_uuid, uuid_to_base62};
use crate::{operation_bytes_response, ApiError, RequestContext};

mod file;
mod line;
mod multipart;
mod person;
mod work;

pub use work::{ClaimedPart, ImportQueue};

use file::{format_of, part_of, quoted, FileLimits, FileParts, FileReader, Format, KeptAs};
use line::{refusal_of, refused_input, required, FieldError, FieldErrors, Line, Outcome};
#[cfg(feature = "server")]
pub use multipart::body_stream;
use multipart::Multipart;
pub use multipart::{whole_body, BodyStream};
#[cfg(feature = "identity")]
pub use person::IdentityPerson;
pub use person::{Caller, Person, PersonOf, Stop};

/// The statements of one dialect (`internal/generator/importplan`, which
/// says what each takes).
#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Statements {
    begin: String,
    repeat: String,
    upload: String,
    queue: String,
    discard: String,
    load: String,
    lock: String,
    run: String,
    line: String,
    settle: String,
    next_part: String,
    finish: String,
    fail: String,
    cancel: String,
    kept: String,
    stalled: String,
    ended: String,
    forget: String,
    prune: String,
}

/// A member a file may set.
#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Field {
    name: String,
    kind: String,
    #[serde(default)]
    nullable: bool,
    #[serde(default)]
    default: bool,
    #[serde(default)]
    create_only: bool,
}

/// What an importer takes (`importplan.Importer`).
#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct ImporterPlan {
    name: String,
    bucket: String,
    #[serde(default)]
    permissions: Vec<String>,
    key: Vec<String>,
    fields: Vec<Field>,
    retention_seconds: i64,
    #[serde(flatten)]
    limits: FileLimits,
}

impl ImporterPlan {
    fn is_key(&self, name: &str) -> bool {
        self.key.iter().any(|key| key == name)
    }
}

/// The plan of an API's importers, as `importplan` writes it.
#[derive(Debug, Deserialize)]
struct Plan {
    #[serde(default)]
    tenant: bool,
    postgres: Option<Statements>,
    sqlite: Option<Statements>,
    importers: Vec<ImporterPlan>,
}

/// Reads a body as its route does: the input its type parses, or the
/// route's refusal.
pub type ReadBody = fn(&Value) -> Result<Value, ApiError>;

/// An importer's operations: the read its routes answer with, and those its
/// worker runs for a line, which no route serves.
pub struct Operations {
    /// Reads a start's data part as the input's type.
    pub check: fn(Value) -> Result<(), ApiError>,
    /// Reads an import as its route answers it.
    pub get: &'static TableOperation,
    /// Reads a row of the table.
    pub read: TableOperation,
    /// Reads the members of the key.
    pub read_key: ReadBody,
    pub create: TableOperation,
    pub read_create: ReadBody,
    /// Changes a row; none for a table whose every member is the key's or
    /// set on a new row only.
    pub update: Option<(TableOperation, ReadBody)>,
}

/// What an API's importers are built from.
pub struct Options {
    /// The plan of the API's importers, a JSON document.
    pub plan: &'static str,
    pub store: Store,
    /// The descriptor of the queue of an import's parts.
    pub queue: &'static str,
    /// The buckets the importers name, by their service.
    pub buckets: HashMap<&'static str, Arc<dyn Bucket>>,
    /// Each importer's operations, by its name.
    pub operations: HashMap<&'static str, Operations>,
    /// Looks the person up. Without it no import starts.
    pub person_of: Option<Arc<dyn PersonOf>>,
    /// Decides what a person's permissions allow; without it they allow
    /// what [`has_any_permission`] says.
    pub authenticator: Option<Arc<dyn Authenticator>>,
    /// Reads the teams a person is in; none for a database that keeps none.
    pub teams: Option<Arc<dyn TeamReader>>,
    /// Reads what holds a person back; none for a database that keeps none.
    pub restrictions: Option<Arc<dyn RestrictionReader>>,
}

/// What an API's routes and its worker run of its importers.
#[derive(Clone)]
pub struct Imports(Arc<Inner>);

impl std::fmt::Debug for Imports {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Imports").finish_non_exhaustive()
    }
}

struct Inner {
    options: Options,
    plan: Plan,
    queue: QueueDefinition,
}

/// An import as its statements read it.
#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Run {
    id: Uuid,
    importer: String,
    state: String,
    existing: String,
    dry_run: bool,
    columns: Option<BTreeMap<String, String>>,
    started_by: String,
    caller: Caller,
    part_count: i64,
    next_part: i64,
    next_line: i64,
    files_kept: bool,
    request_digest: Option<String>,
}

/// An import that ended, as a sweep reads it.
#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Ended {
    id: Uuid,
    importer: String,
    part_count: i64,
}

const CREATED: &str = "created";
const UPDATED: &str = "updated";
const SKIPPED: &str = "skipped";
const REFUSED: &str = "refused";

const UPLOADING: &str = "uploading";
const RUNNING: &str = "running";

const FILE_PART: &str = "file";
const DATA_PART: &str = "data";

const MAX_DATA_BYTES: usize = 1 << 20;
/// What a start's body may hold beside its file and its data part.
const MAX_FRAMING_BYTES: u64 = 1 << 20;
/// How long an import may stand still before a sweep ends it.
const STALLED_SECONDS: i64 = 24 * 60 * 60;
/// How much of a body is read for records at a time.
const CHUNK: usize = 64 << 10;

/// What a start asks for beside its file.
#[derive(Default, Deserialize)]
#[serde(rename_all = "camelCase", default)]
struct Asked {
    /// A column named as null sets no field, as one named as "" does.
    columns: Option<BTreeMap<String, Option<String>>>,
    existing: Option<String>,
    dry_run: Option<bool>,
}

/// A start's body, read.
struct Sent {
    file_name: String,
    existing: String,
    dry_run: bool,
    columns: BTreeMap<String, String>,
    ignored: Vec<String>,
    lines: usize,
    digest: String,
}

/// Why a part was not settled.
enum Failure {
    /// The import was cancelled, or ended, between two lines.
    Ended,
    /// The person it acts as may not go on.
    Stopped(Stop),
    /// The database refused a statement.
    Database(Error),
    /// An operation's failure that is no line's, or another of the
    /// worker's.
    Failed(ApiError),
}

impl From<Error> for Failure {
    fn from(err: Error) -> Self {
        Self::Database(err)
    }
}

impl From<ApiError> for Failure {
    fn from(err: ApiError) -> Self {
        Self::Failed(err)
    }
}

impl Failure {
    /// Whether the database ended the transaction so another could go on.
    fn busy(&self) -> bool {
        match self {
            Self::Database(err) => matches!(err, Error::Busy(_)),
            Self::Failed(err) => is_database_busy(err),
            Self::Ended | Self::Stopped(_) => false,
        }
    }

    /// What kind of failure it is, by names that hold no value of a line.
    fn kind(&self) -> String {
        match self {
            Self::Ended => "the import ended".to_owned(),
            Self::Stopped(stop) => stop.code.clone(),
            Self::Database(Error::Busy(_)) => "the database is busy".to_owned(),
            Self::Database(Error::Constraint(broken)) => {
                format!("the database refused it ({:?})", broken.kind)
            }
            Self::Database(_) => "the database refused it".to_owned(),
            Self::Failed(err) => format!("it was answered {}", err.status.as_u16()),
        }
    }
}

/// Why the worker of an import's queue failed a message.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ImportError(String);

impl std::fmt::Display for ImportError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(&self.0)
    }
}

impl std::error::Error for ImportError {}

fn bucket_failed(err: BucketError) -> ApiError {
    ApiError::internal(format!("importer: {err}"))
}

fn queue_failed(err: QueueError) -> ApiError {
    ApiError::internal(format!("importer: {err}"))
}

fn unread(err: serde_json::Error) -> ApiError {
    ApiError::internal(format!("importer: read an import: {err}"))
}

/// Runs `work` in `tenant`, when there is one.
async fn in_tenant<F: Future>(tenant: Option<TenantContext>, work: F) -> F::Output {
    match tenant {
        Some(tenant) => scope_tenant(tenant, work).await,
        None => work.await,
    }
}

fn text(value: impl Into<String>) -> SqlValue {
    SqlValue::Text(Some(value.into()))
}

fn part_name(id: Uuid, part: usize) -> String {
    format!("imports/{id}/{part}")
}

async fn delete_parts(files: &dyn Bucket, id: Uuid, parts: usize) -> Result<(), ApiError> {
    for part in 0..parts {
        match files.delete(&part_name(id, part)).await {
            Err(err) if !err.is_not_found() => return Err(bucket_failed(err)),
            _ => {}
        }
    }
    Ok(())
}

/// The key of a row as an import's result holds it, the view's first member.
fn key_text(operation: &TableOperation, view: &Value) -> String {
    match operation.view.first().and_then(|key| view.get(key)) {
        Some(Value::String(text)) => text.clone(),
        Some(other) => other.to_string(),
        None => String::new(),
    }
}

/// The permissions both lists allow.
fn narrowed(started: &[String], now: &[String]) -> Vec<String> {
    let mut out: Vec<String> = Vec::new();
    for (held, by) in [(started, now), (now, started)] {
        for permission in held {
            if has_any_permission(by, std::slice::from_ref(permission)) && !out.contains(permission)
            {
                out.push(permission.clone());
            }
        }
    }
    out
}

impl Imports {
    /// Builds an API's importers.
    ///
    /// # Errors
    ///
    /// For a plan that holds no statements for the database's dialect, an
    /// importer with no operations, and one whose bucket is not among the
    /// options'.
    pub fn new(options: Options) -> Result<Self, Error> {
        let definition = |message: String| Error::Definition(message);
        let plan: Plan = serde_json::from_str(options.plan)
            .map_err(|err| definition(format!("the plan of the importers: {err}")))?;
        let queue = QueueDefinition::parse(options.queue)
            .map_err(|err| definition(format!("the queue of the importers: {err}")))?;
        let (statements, dialect) = if options.store.is_sqlite() {
            (&plan.sqlite, "sqlite")
        } else {
            (&plan.postgres, "postgres")
        };
        if statements.is_none() {
            return Err(definition(format!(
                "the plan of the importers holds no statements for {dialect}; add the dialect to the DB service's outputs.sql.dialects"
            )));
        }
        for importer in &plan.importers {
            if !options.operations.contains_key(importer.name.as_str()) {
                return Err(definition(format!("{} has no operations", importer.name)));
            }
            if !options.buckets.contains_key(importer.bucket.as_str()) {
                return Err(definition(format!(
                    "{} keeps its files in the bucket {}, which is not open",
                    importer.name, importer.bucket
                )));
            }
        }
        Ok(Self(Arc::new(Inner {
            options,
            plan,
            queue,
        })))
    }

    /// Starts an import of the importer `name`: the route's whole answer.
    /// `body` is the request's, as it arrives, and `limit` what a
    /// `@bodyLimit` holds it to.
    pub async fn start(
        &self,
        name: &str,
        ctx: &RequestContext,
        headers: &HeaderMap,
        body: BodyStream,
        limit: Option<usize>,
        request_id: Option<&str>,
    ) -> http::Response<Bytes> {
        let work = async {
            let (id, replayed) = self.0.start(self, name, ctx, headers, body, limit).await?;
            Ok((self.0.view(name, ctx, id).await?, replayed))
        };
        let (answer, replayed) = match in_tenant(ctx.tenant.clone(), work).await {
            Ok((view, replayed)) => (Ok(view), replayed),
            Err(err) => (Err(err), false),
        };
        let mut response = operation_bytes_response::<Value>(answer, request_id);
        if replayed {
            if let Ok(header) = HeaderName::from_bytes(idempotency::REPLAY_HEADER.as_bytes()) {
                response
                    .headers_mut()
                    .insert(header, HeaderValue::from_static("true"));
            }
        }
        response
    }

    /// Cancels the import `id`, the path's, and answers it.
    pub async fn cancel<I: Serialize + ?Sized>(
        &self,
        name: &str,
        ctx: &RequestContext,
        id: &I,
    ) -> Result<Value, ApiError> {
        let id = uuid_of(id)?;
        let inner = &self.0;
        in_tenant(ctx.tenant.clone(), async {
            // Who may read it may cancel it, and for anyone else it is not
            // there.
            inner.view(name, ctx, id).await?;
            inner
                .execute(&inner.sql()?.cancel, vec![text(id), text(name)])
                .await?;
            inner.view(name, ctx, id).await
        })
        .await
    }

    /// Settles the lines of a part. `last` says the queue tries the message
    /// no more.
    pub async fn handle<I: Serialize + ?Sized>(
        &self,
        id: &I,
        part: f64,
        last: bool,
    ) -> Result<(), ImportError> {
        let id = uuid_of(id).map_err(|err| ImportError(err.message))?;
        self.0.handle(id, part as i64, last).await
    }

    /// Ends imports that stand still, deletes the parts of the ones that
    /// ended, and prunes those past their retention, `limit` of each at
    /// most. Answers how many it pruned.
    pub async fn prune(&self, limit: usize) -> Result<u64, ApiError> {
        self.0.prune(limit).await
    }
}

fn uuid_of<I: Serialize + ?Sized>(id: &I) -> Result<Uuid, ApiError> {
    let wired = wire(id)?;
    wired
        .as_str()
        .and_then(parse_uuid)
        .ok_or_else(|| ApiError::internal("importer: an import's id is no UUID"))
}

/// An import whose file is being read. Dropped before it is queued, as a
/// request is whose client left or whose time ran out, it is discarded.
struct Upload {
    imports: Imports,
    bucket: String,
    id: Uuid,
    /// The parts it may have kept.
    parts: usize,
    open: bool,
}

impl Upload {
    async fn discard(&mut self) {
        self.open = false;
        self.imports
            .0
            .discard(&self.bucket, self.id, self.parts)
            .await;
    }
}

impl Drop for Upload {
    fn drop(&mut self) {
        if !self.open {
            return;
        }
        // With no runtime to go on in, a sweep discards it once it stood
        // still.
        if let Ok(runtime) = tokio::runtime::Handle::try_current() {
            let (imports, bucket) = (self.imports.clone(), std::mem::take(&mut self.bucket));
            let (id, parts) = (self.id, self.parts);
            runtime.spawn(in_tenant(current_tenant(), async move {
                imports.0.discard(&bucket, id, parts).await;
            }));
        }
    }
}

fn interrupted() -> ApiError {
    ApiError::new(
        StatusCode::SERVICE_UNAVAILABLE,
        "import_interrupted",
        "The import was ended while its file was read; send it again",
    )
}

fn refused_start() -> ApiError {
    ApiError::new(
        StatusCode::FORBIDDEN,
        "import_caller",
        "An import is started by a person, signed in or with their API key",
    )
}

/// The 400 of a start's file.
fn refused_file(validator: &str, message: impl Into<String>) -> ApiError {
    let broken = FieldError::new(validator, message);
    refused_input(&FieldErrors::from([(FILE_PART.to_owned(), vec![broken])]))
}

impl Inner {
    fn sql(&self) -> Result<&Statements, ApiError> {
        let statements = if self.options.store.is_sqlite() {
            &self.plan.sqlite
        } else {
            &self.plan.postgres
        };
        statements
            .as_ref()
            .ok_or_else(|| ApiError::internal("importer: no statements"))
    }

    fn importer(
        &self,
        name: &str,
    ) -> Result<(&ImporterPlan, &Operations, &Arc<dyn Bucket>), ApiError> {
        self.plan
            .importers
            .iter()
            .find(|importer| importer.name == name)
            .and_then(|importer| {
                Some((
                    importer,
                    self.options.operations.get(name)?,
                    self.options.buckets.get(importer.bucket.as_str())?,
                ))
            })
            .ok_or_else(|| {
                ApiError::internal(format!(
                    "importer: this API has no importer {name}; another API's import is on its queue"
                ))
            })
    }

    /// A transaction of the database, in the tenant this runs in.
    async fn begin<'c>(&self, client: &'c mut StoreClient) -> Result<StoreTx<'c>, Error> {
        match current_tenant() {
            Some(tenant) => client.transaction_in_tenant(&tenant).await,
            None => client.transaction().await,
        }
    }

    /// A statement's values, the tenant's key after them on a tenant's
    /// tables.
    fn values(&self, mut values: Vec<SqlValue>) -> Result<Vec<SqlValue>, Error> {
        if self.plan.tenant {
            let tenant = current_tenant().ok_or_else(|| {
                Error::NoTenant("the import tables are tenant-scoped and need a tenant".to_owned())
            })?;
            let key = tenant.tenant_id();
            values.push(text(
                parse_uuid(key).map_or_else(|| key.to_owned(), |id| id.to_string()),
            ));
        }
        Ok(values)
    }

    async fn execute_in(
        &self,
        tx: &StoreTx<'_>,
        sql: &str,
        values: Vec<SqlValue>,
    ) -> Result<u64, Error> {
        tx.execute(sql, &self.values(values)?).await
    }

    /// Runs one statement in a transaction of its own, and answers how many
    /// rows it changed.
    async fn execute(&self, sql: &str, values: Vec<SqlValue>) -> Result<u64, Error> {
        let mut client = self.options.store.client().await?;
        let tx = self.begin(&mut client).await?;
        let changed = self.execute_in(&tx, sql, values).await?;
        tx.commit().await?;
        Ok(changed)
    }

    async fn read_in(
        &self,
        tx: &StoreTx<'_>,
        sql: &str,
        values: Vec<SqlValue>,
    ) -> Result<Option<Run>, ApiError> {
        let rows = tx.texts(sql, &self.values(values)?).await?;
        rows.first()
            .map(|row| serde_json::from_str(row).map_err(unread))
            .transpose()
    }

    async fn read(&self, sql: &str, values: Vec<SqlValue>) -> Result<Option<Run>, ApiError> {
        let mut client = self.options.store.client().await?;
        let tx = self.begin(&mut client).await?;
        let run = self.read_in(&tx, sql, values).await?;
        tx.commit().await?;
        Ok(run)
    }

    /// The import `id` as its route answers it to the request's caller.
    async fn view(&self, name: &str, ctx: &RequestContext, id: Uuid) -> Result<Value, ApiError> {
        let (_, operations, _) = self.importer(name)?;
        let get = operations.get;
        let mut request = TableRequest {
            service_caller: ctx.service_caller.clone(),
            tenant: current_tenant(),
            ..TableRequest::default()
        };
        request.path_arg(get.key.as_deref().unwrap_or("id"), &uuid_to_base62(id))?;
        self.options
            .store
            .serve(get, ctx.principal.clone(), request)
            .await?
            .row()
    }

    // Starting.

    async fn start(
        &self,
        imports: &Imports,
        name: &str,
        ctx: &RequestContext,
        headers: &HeaderMap,
        body: BodyStream,
        limit: Option<usize>,
    ) -> Result<(Uuid, bool), ApiError> {
        let (importer, operations, files) = self.importer(name)?;
        let caller = self.starter(importer, ctx.principal.as_ref()).await?;
        let key = match headers.get(idempotency::KEY_HEADER) {
            None => None,
            Some(value) => match value.to_str() {
                Ok(key) if idempotency::is_key(key) => Some(key.to_owned()),
                _ => {
                    return Err(ApiError::new(
                        StatusCode::BAD_REQUEST,
                        idempotency::CODE_INVALID,
                        format!(
                            "{} is 1 to 255 printable ASCII characters",
                            idempotency::KEY_HEADER
                        ),
                    ))
                }
            },
        };
        let whole = importer.limits.max_bytes + MAX_DATA_BYTES as u64 + MAX_FRAMING_BYTES;
        let limit = limit.map_or(whole, |limit| whole.min(limit as u64));
        let content_type = headers
            .get(CONTENT_TYPE)
            .and_then(|value| value.to_str().ok())
            .unwrap_or_default();
        let mut body = Multipart::new(content_type, body, limit)?;

        let id = Uuid::new_v4();
        let begun = self
            .execute(
                &self.sql()?.begin,
                vec![
                    text(id),
                    text(name),
                    text("update"),
                    SqlValue::Int(Some(0)),
                    text(""),
                    text(&caller.subject),
                    text(json!(caller).to_string()),
                    SqlValue::Text(key.clone()),
                ],
            )
            .await?;
        if begun == 0 {
            let key = key.unwrap_or_default();
            let id = self
                .repeat(importer, operations, body, &caller, &key)
                .await?;
            return Ok((id, true));
        }

        let mut upload = Upload {
            imports: imports.clone(),
            bucket: importer.bucket.clone(),
            id,
            parts: 1,
            open: true,
        };
        let keep = Keep {
            inner: self,
            files: files.as_ref(),
            upload: &mut upload,
        };
        match self
            .receive_and_queue(importer, operations, &mut body, keep, id)
            .await
        {
            Ok(()) => {
                upload.open = false;
                Ok((id, false))
            }
            Err(err) => {
                upload.discard().await;
                Err(err)
            }
        }
    }

    async fn receive_and_queue(
        &self,
        importer: &ImporterPlan,
        operations: &Operations,
        body: &mut Multipart,
        keep: Keep<'_>,
        id: Uuid,
    ) -> Result<(), ApiError> {
        let sent = receive(importer, operations, body, Some(keep)).await?;
        let mut client = self.options.store.client().await?;
        let tx = self.begin(&mut client).await?;
        let queued = self
            .execute_in(
                &tx,
                &self.sql()?.queue,
                vec![
                    text(sent.file_name),
                    text(sent.existing),
                    SqlValue::Int(Some(i64::from(sent.dry_run))),
                    text(json!(sent.columns).to_string()),
                    text(json!(sent.ignored).to_string()),
                    SqlValue::Int(Some(sent.lines as i64)),
                    text(sent.digest),
                    text(id),
                ],
            )
            .await?;
        if queued != 1 {
            return Err(interrupted());
        }
        self.enqueue(&tx, id, 0).await?;
        tx.commit().await?;
        Ok(())
    }

    async fn enqueue(&self, tx: &StoreTx<'_>, id: Uuid, part: i64) -> Result<(), ApiError> {
        let message = json!({"importId": uuid_to_base62(id), "part": part});
        match current_tenant() {
            Some(tenant) if self.queue.tenant_scoped => {
                tx.db()
                    .enqueue_in_tenant(&self.queue, &message, Duration::ZERO, &tenant)
                    .await
            }
            _ => tx.db().enqueue(&self.queue, &message, Duration::ZERO).await,
        }
        .map_err(queue_failed)
    }

    /// Who an import the request starts acts as: a user, by their session or
    /// their API key, whom `person_of` finds and who may start one. A
    /// service, a party, an agent run, and a user another acts for or an app
    /// they granted calls as, are refused: the worker could not say later
    /// what they may do.
    async fn starter(
        &self,
        importer: &ImporterPlan,
        principal: Option<&Principal>,
    ) -> Result<Caller, ApiError> {
        let principal = principal
            .filter(|principal| {
                !principal.subject.is_empty()
                    && principal.kind == PrincipalKind::User
                    && principal.acting_for.is_none()
                    && principal.grants.is_none()
            })
            .ok_or_else(refused_start)?;
        let api_key_id = match &principal.credential {
            None => None,
            Some(credential) if credential.kind == CredentialKind::ApiKey => {
                Some(credential.id.clone())
            }
            Some(_) => return Err(refused_start()),
        };
        let caller = Caller {
            subject: principal.subject.clone(),
            permissions: principal.permissions.clone(),
            api_key_id,
            guest: principal.guest,
        };
        match self.person(importer, &caller).await {
            Ok(_) => Ok(caller),
            Err(Failure::Failed(err)) => Err(err),
            Err(Failure::Database(err)) => Err(err.into()),
            Err(Failure::Stopped(_) | Failure::Ended) => Err(refused_start()),
        }
    }

    /// The principal of the person `caller` names, as they are now, or the
    /// stop of one who may not go on.
    async fn person(&self, importer: &ImporterPlan, caller: &Caller) -> Result<Principal, Failure> {
        let stopped = |code, detail| Err(Failure::Stopped(Stop::new(code, detail)));
        let now = match &self.options.person_of {
            Some(person_of) => person_of.person(caller).await?,
            None => Person::Unknown,
        };
        let now = match now {
            Person::Holds(permissions) => permissions,
            Person::Unknown => {
                return stopped(
                    "person_unknown",
                    "The person who started the import cannot be looked up",
                )
            }
            Person::Stopped(stop) => return Err(Failure::Stopped(stop)),
        };
        let permissions = narrowed(&caller.permissions, &now);
        let permitted = match &self.options.authenticator {
            _ if importer.permissions.is_empty() => true,
            Some(authenticator) => authenticator.permits(&permissions, &importer.permissions),
            None => has_any_permission(&permissions, &importer.permissions),
        };
        if !permitted {
            return stopped(
                "permission_lost",
                "The person who started the import may no longer import",
            );
        }
        let tenant = current_tenant();
        let subject = std::slice::from_ref(&caller.subject);
        if let Some(restrictions) = &self.options.restrictions {
            let restriction = restrictions
                .active_restriction_in(tenant.as_ref(), subject, "", SystemTime::now())
                .await?;
            if restriction.is_some() {
                return stopped(
                    "person_restricted",
                    "The person who started the import is under a restriction",
                );
            }
        }
        let mut principal = Principal::new(&caller.subject, permissions);
        principal.guest = caller.guest
            || match &self.options.person_of {
                Some(person_of) => person_of.guest(caller).await?,
                None => true,
            };
        if let (Some(teams), Some(id)) = (&self.options.teams, parse_uuid(&caller.subject)) {
            let teams = teams.teams_in(tenant.as_ref(), vec![id]).await?;
            principal.teams = Some(teams).filter(|teams| !teams.is_empty());
        }
        Ok(principal)
    }

    /// Answers a start whose key the person has used: the import it
    /// started.
    async fn repeat(
        &self,
        importer: &ImporterPlan,
        operations: &Operations,
        mut body: Multipart,
        caller: &Caller,
        key: &str,
    ) -> Result<Uuid, ApiError> {
        let first = self
            .read(
                &self.sql()?.repeat,
                vec![text(&importer.name), text(&caller.subject), text(key)],
            )
            .await?;
        let Some(first) = first.filter(|run| run.state != UPLOADING) else {
            return Err(ApiError::new(
                StatusCode::CONFLICT,
                idempotency::CODE_IN_FLIGHT,
                format!(
                    "The first request under this {} is still running",
                    idempotency::KEY_HEADER
                ),
            )
            .with_details(json!({"retryAfterSeconds": 5}))
            .with_header(RETRY_AFTER, HeaderValue::from_static("5")));
        };
        let sent = receive(importer, operations, &mut body, None).await?;
        if first.request_digest.as_deref() != Some(&sent.digest) {
            return Err(ApiError::new(
                StatusCode::UNPROCESSABLE_ENTITY,
                idempotency::CODE_REUSED,
                format!(
                    "This {} was used for another request",
                    idempotency::KEY_HEADER
                ),
            ));
        }
        Ok(first.id)
    }

    /// Discards an import whose file was refused or cut short. One that was
    /// queued after all is kept, and one this cannot discard is a sweep's
    /// once it stood still.
    async fn discard(&self, bucket: &str, id: Uuid, parts: usize) {
        let Some(files) = self.options.buckets.get(bucket) else {
            return;
        };
        let Ok(sql) = self.sql() else { return };
        let held = self.read(&sql.lock, vec![text(id)]).await;
        if !matches!(&held, Ok(Some(run)) if run.state == UPLOADING) {
            return;
        }
        if delete_parts(files.as_ref(), id, parts).await.is_ok() {
            let _ = self.execute(&sql.discard, vec![text(id)]).await;
        }
    }

    // Settling.

    async fn handle(&self, id: Uuid, part: i64, last: bool) -> Result<(), ImportError> {
        let failed = |err: ApiError| {
            let kind = Failure::from(err).kind();
            ImportError(format!(
                "import {id}: part {part} could not be settled: {kind}"
            ))
        };
        let Some(run) = self.running(id).await.map_err(failed)? else {
            return Ok(());
        };
        // A part another delivery settled.
        if run.state == RUNNING && run.next_part != part {
            return Ok(());
        }
        let (importer, _, files) = self.importer(&run.importer).map_err(failed)?;
        let sql = self.sql().map_err(failed)?;
        if run.state == RUNNING {
            let mut at = format!("part {part}");
            match self.settle_part(&run, part, &mut at).await {
                Ok(()) | Err(Failure::Ended) => {}
                Err(Failure::Stopped(stop)) => {
                    self.fail(id, stop).await.map_err(failed)?;
                }
                Err(failure) => {
                    if last {
                        let detail =
                            format!("The import stopped at {at}, which could not be settled");
                        self.fail(id, Stop::new("failed", detail))
                            .await
                            .map_err(failed)?;
                    }
                    // The database's own words may repeat a value of the
                    // line.
                    return Err(ImportError(format!(
                        "import {id}: {at} could not be settled: {}",
                        failure.kind()
                    )));
                }
            }
        }
        let after = self.read(&sql.load, vec![text(id)]).await.map_err(failed)?;
        let over = after.filter(|run| {
            run.files_kept && !matches!(run.state.as_str(), UPLOADING | "queued" | RUNNING)
        });
        if let Some(run) = over {
            tracing::debug!(importer = %importer.name, import = %id, "the import ended");
            delete_parts(files.as_ref(), id, run.part_count as usize)
                .await
                .map_err(failed)?;
            self.execute(&sql.kept, vec![text(id)])
                .await
                .map_err(|err| failed(err.into()))?;
        }
        Ok(())
    }

    /// The import `id`, running if it was queued; none for one the
    /// retention took.
    async fn running(&self, id: Uuid) -> Result<Option<Run>, ApiError> {
        let sql = self.sql()?;
        let mut client = self.options.store.client().await?;
        let tx = self.begin(&mut client).await?;
        self.execute_in(&tx, &sql.run, vec![text(id)]).await?;
        let run = self.read_in(&tx, &sql.load, vec![text(id)]).await?;
        tx.commit().await?;
        Ok(run)
    }

    async fn fail(&self, id: Uuid, stop: Stop) -> Result<(), ApiError> {
        let values = vec![text(stop.code), text(stop.detail), text(id)];
        self.execute(&self.sql()?.fail, values).await?;
        Ok(())
    }

    async fn settle_part(&self, run: &Run, part: i64, at: &mut String) -> Result<(), Failure> {
        let (importer, operations, files) = self.importer(&run.importer)?;
        if part < run.part_count {
            let whole = at.clone();
            let kept = files
                .get(&part_name(run.id, part as usize))
                .await
                .map_err(bucket_failed)?
                .bytes()
                .await
                .map_err(bucket_failed)?;
            let (header, records) = part_of(&kept)
                .map_err(|_| ApiError::internal("importer: a part cannot be read"))?;
            for record in records {
                let n = record.n as i64;
                if n < run.next_line {
                    continue;
                }
                *at = format!("line {n}");
                // Looked up outside the line's transaction, as a request's
                // caller is.
                let person = self.person(importer, &run.caller).await?;
                let line = Settling {
                    run,
                    importer,
                    operations,
                    person: &person,
                    header: &header,
                    n,
                    held: &record.held,
                };
                self.settle_line(&line).await?;
            }
            *at = whole;
        }
        let sql = self.sql()?;
        let mut client = self.options.store.client().await?;
        let tx = self.begin(&mut client).await?;
        let int = |n: i64| SqlValue::Int(Some(n));
        let moved = self
            .execute_in(
                &tx,
                &sql.next_part,
                vec![int(part + 1), text(run.id), int(part)],
            )
            .await?;
        if moved == 1 {
            if part + 1 < run.part_count {
                self.enqueue(&tx, run.id, part + 1).await?;
            } else {
                self.execute_in(&tx, &sql.finish, vec![text(run.id)])
                    .await?;
            }
        }
        tx.commit().await?;
        Ok(())
    }

    async fn settle_line(&self, line: &Settling<'_>) -> Result<(), Failure> {
        let mut attempt = 1;
        loop {
            // A refusal's log would hold the line's values.
            let settled = self
                .settle_once(line)
                .with_subscriber(NoSubscriber::default())
                .await;
            match settled {
                Err(failure) if failure.busy() && attempt < ATTEMPTS => {}
                settled => return settled,
            }
            let most = 25_u64 << attempt;
            let wait = Uuid::new_v4().as_u64_pair().1 % most;
            tokio::time::sleep(Duration::from_millis(wait)).await;
            attempt += 1;
        }
    }

    async fn settle_once(&self, line: &Settling<'_>) -> Result<(), Failure> {
        let sql = self.sql()?;
        let run = line.run;
        let mut client = self.options.store.client().await?;
        let tx = self.begin(&mut client).await?;
        let now = self.read_in(&tx, &sql.lock, vec![text(run.id)]).await?;
        let Some(now) = now.filter(|now| now.state == RUNNING) else {
            return Err(Failure::Ended);
        };
        if now.next_line > line.n {
            return Ok(());
        }
        let came = self.tried(&tx, line).await?;
        let count = |outcome: &str| SqlValue::Int(Some(i64::from(came.outcome == outcome)));
        let counts = [CREATED, UPDATED, SKIPPED, REFUSED].map(count);
        self.execute_in(
            &tx,
            &sql.line,
            vec![
                text(Uuid::new_v4()),
                text(run.id),
                text(&run.importer),
                text(&run.started_by),
                SqlValue::Int(Some(line.n)),
                text(came.outcome),
                SqlValue::Text(came.row_id),
                SqlValue::Int(came.status.map(i64::from)),
                SqlValue::Text(came.code),
                SqlValue::Text(came.detail),
                SqlValue::Text(came.errors),
            ],
        )
        .await?;
        let mut values = vec![SqlValue::Int(Some(line.n + 1))];
        values.extend(counts);
        values.push(text(run.id));
        self.execute_in(&tx, &sql.settle, values).await?;
        tx.commit().await?;
        Ok(())
    }

    /// What comes of a line, whose writes a dry run takes back.
    async fn tried(&self, tx: &StoreTx<'_>, line: &Settling<'_>) -> Result<Outcome, Failure> {
        if let KeptAs::Refused(why) = line.held {
            return Ok(Outcome::refused(400, "invalid_line", why));
        }
        let none = BTreeMap::new();
        let columns = line.run.columns.as_ref().unwrap_or(&none);
        let given = Line::of(line.importer, columns, line.header, line.held);
        if !line.run.dry_run {
            return self.settled(tx, line, &given).await;
        }
        tx.db().batch_execute("SAVEPOINT import_try").await?;
        let mut came = self.settled(tx, line, &given).await?;
        tx.db()
            .batch_execute("ROLLBACK TO SAVEPOINT import_try; RELEASE SAVEPOINT import_try")
            .await?;
        if came.outcome == CREATED {
            // The row a line would have made is gone with its savepoint.
            came.row_id = None;
        }
        Ok(came)
    }

    async fn settled(
        &self,
        tx: &StoreTx<'_>,
        line: &Settling<'_>,
        given: &Line,
    ) -> Result<Outcome, Failure> {
        match self.write(tx, line, given).await {
            Ok(came) => Ok(came),
            Err(err) => Ok(refusal_of(err, given)?),
        }
    }

    /// Runs an operation of the line's as the person.
    async fn operate(
        &self,
        tx: &StoreTx<'_>,
        line: &Settling<'_>,
        operation: &TableOperation,
        path: Map<String, Value>,
        input: Option<Value>,
    ) -> Result<Value, ApiError> {
        let request = TableRequest {
            path,
            input,
            tenant: current_tenant(),
            ..TableRequest::default()
        };
        tx.serve(&self.options.store, operation, Some(line.person), &request)
            .await?
            .row()
    }

    async fn write(
        &self,
        tx: &StoreTx<'_>,
        line: &Settling<'_>,
        given: &Line,
    ) -> Result<Outcome, ApiError> {
        if !given.errors.is_empty() {
            return Err(refused_input(&given.errors));
        }
        let keys: Vec<&str> = line.importer.key.iter().map(String::as_str).collect();
        let missing: Vec<&str> = keys
            .iter()
            .copied()
            .filter(|name| given.values.get(*name).is_none_or(Value::is_null))
            .collect();
        required(&missing)?;
        let mut key = match (line.operations.read_key)(&given.body(keys.iter().copied()))? {
            Value::Object(members) => members,
            _ => Map::new(),
        };
        // The row the whole key names: the first member as the path's, and
        // the others as the members it must hold.
        let mut find = line.operations.read.clone();
        let mut path = Map::new();
        if let Some((first, rest)) = keys.split_first() {
            path.extend(key.remove(*first).map(|value| ((*first).to_owned(), value)));
            find.key = Some((*first).to_owned());
            for name in rest {
                let value = key.remove(*name).unwrap_or(Value::Null);
                find.fixed.insert((*name).to_owned(), value);
            }
        }
        let mut again = false;
        loop {
            let row = match self.operate(tx, line, &find, path.clone(), None).await {
                Ok(row) => Some(row),
                Err(err) if err.status == StatusCode::NOT_FOUND => None,
                Err(err) => return Err(err),
            };
            match self.write_row(tx, line, given, row.as_ref()).await {
                // Another import, or a person, wrote the row meanwhile: it
                // is read once more, and a conflict that stays is the
                // line's.
                Err(err)
                    if !again
                        && (err.status == StatusCode::CONFLICT
                            || (err.status == StatusCode::NOT_FOUND && row.is_some())) => {}
                came => return came,
            }
            again = true;
        }
    }

    async fn write_row(
        &self,
        tx: &StoreTx<'_>,
        line: &Settling<'_>,
        given: &Line,
        row: Option<&Value>,
    ) -> Result<Outcome, ApiError> {
        let (importer, operations) = (line.importer, line.operations);
        let sets = |field: &Field| given.values.contains_key(&field.name);
        let Some(row) = row else {
            let blank: Vec<&str> = importer
                .fields
                .iter()
                .filter(|field| !field.default && !sets(field) && !importer.is_key(&field.name))
                .map(|field| field.name.as_str())
                .collect();
            required(&blank)?;
            let body = given.body(importer.fields.iter().map(|field| field.name.as_str()));
            let input = (operations.read_create)(&body)?;
            let made = self
                .operate(tx, line, &operations.create, Map::new(), Some(input))
                .await?;
            return Ok(Outcome::new(CREATED, key_text(&operations.create, &made)));
        };
        let mut out = Outcome::new(SKIPPED, key_text(&operations.read, row));
        if line.run.existing == "skip" {
            return Ok(out);
        }
        let (mut blank, mut left, mut changes) = (Vec::new(), Vec::new(), Vec::new());
        for field in &importer.fields {
            let name = field.name.as_str();
            if importer.is_key(name) {
                continue;
            }
            if field.create_only {
                if sets(field) {
                    left.push(name);
                }
            } else if given.blank.contains(name) {
                // An empty cell cannot empty a column that is never null:
                // leaving it out would answer that a change was made.
                blank.push(name);
            } else if sets(field) {
                changes.push(name);
            }
        }
        required(&blank)?;
        if !left.is_empty() {
            out.detail = Some(format!(
                "{} is set on a new row only, and was left as it is",
                left.join(", ")
            ));
        }
        let Some((update, read_update)) = &operations.update else {
            return Ok(out);
        };
        if changes.is_empty() {
            return Ok(out);
        }
        let input = read_update(&given.body(changes))?;
        let key = operations.read.key.as_deref().unwrap_or_default();
        let mut path = Map::new();
        path.insert(
            update.key.clone().unwrap_or_default(),
            row.get(key).cloned().unwrap_or(Value::Null),
        );
        self.operate(tx, line, update, path, Some(input)).await?;
        out.outcome = UPDATED;
        Ok(out)
    }

    // Sweeping.

    async fn prune(&self, limit: usize) -> Result<u64, ApiError> {
        let sql = self.sql()?;
        let limit = SqlValue::Int(Some(i64::try_from(limit).unwrap_or(i64::MAX)));
        self.sweep(
            &sql.stalled,
            &[
                text("stalled"),
                text("The import stood still for a day"),
                SqlValue::Int(Some(STALLED_SECONDS)),
            ],
        )
        .await?;
        let mut client = self.options.store.client().await?;
        let ended = {
            let tx = client.transaction().await?;
            tx.apply_system_bypass().await?;
            let ended = tx.texts(&sql.ended, std::slice::from_ref(&limit)).await?;
            tx.commit().await?;
            ended
        };
        drop(client);
        for row in ended {
            let run: Ended = serde_json::from_str(&row).map_err(unread)?;
            // Another API's are its own worker's.
            if let Ok((_, _, files)) = self.importer(&run.importer) {
                delete_parts(files.as_ref(), run.id, run.part_count as usize).await?;
                self.sweep(&sql.forget, &[text(run.id)]).await?;
            }
        }
        let mut pruned = 0;
        for importer in &self.plan.importers {
            let values = [
                text(&importer.name),
                SqlValue::Int(Some(importer.retention_seconds)),
                limit.clone(),
            ];
            pruned += self.sweep(&sql.prune, &values).await?;
        }
        Ok(pruned)
    }

    /// Runs a statement across every tenant.
    async fn sweep(&self, sql: &str, values: &[SqlValue]) -> Result<u64, Error> {
        let mut client = self.options.store.client().await?;
        let tx = client.transaction().await?;
        tx.apply_system_bypass().await?;
        let changed = tx.execute(sql, values).await?;
        tx.commit().await?;
        Ok(changed)
    }
}

/// A line a worker settles.
struct Settling<'a> {
    run: &'a Run,
    importer: &'a ImporterPlan,
    operations: &'a Operations,
    person: &'a Principal,
    header: &'a [String],
    n: i64,
    held: &'a KeptAs,
}

/// Keeps the parts of a file as it is read.
struct Keep<'a> {
    inner: &'a Inner,
    files: &'a dyn Bucket,
    upload: &'a mut Upload,
}

impl Keep<'_> {
    async fn part(&mut self, part: String) -> Result<(), ApiError> {
        let (kept, id) = (self.upload.parts - 1, self.upload.id);
        // The count is written before the part, so a sweep finds every one.
        let count = SqlValue::Int(Some(kept as i64 + 1));
        let counted = self
            .inner
            .execute(&self.inner.sql()?.upload, vec![count, text(id)])
            .await?;
        if counted != 1 {
            return Err(interrupted());
        }
        self.files
            .put(
                &part_name(id, kept),
                Body::full(part),
                PutOptions::content_type("application/x-ndjson"),
            )
            .await
            .map_err(bucket_failed)?;
        self.upload.parts += 1;
        Ok(())
    }
}

/// Reads a start's body, keeping each part of its file with `keep`.
async fn receive(
    importer: &ImporterPlan,
    operations: &Operations,
    body: &mut Multipart,
    mut keep: Option<Keep<'_>>,
) -> Result<Sent, ApiError> {
    let mut hash = digest::Context::new(&digest::SHA256);
    let mut asked: Option<Asked> = None;
    let mut file: Option<(String, FileReader)> = None;
    while let Some(part) = body.part().await? {
        match (part.name.as_str(), part.filename) {
            (DATA_PART, None) if asked.is_none() => {
                let mut raw = Vec::new();
                while let Some(chunk) = body.chunk().await? {
                    raw.extend_from_slice(&chunk);
                    if raw.len() > MAX_DATA_BYTES {
                        return Err(ApiError::bad_request(format!(
                            "The {DATA_PART} part is over the {MAX_DATA_BYTES} bytes allowed"
                        )));
                    }
                }
                asked = Some(asked_of(operations, &raw)?);
            }
            (FILE_PART, Some(name)) if file.is_none() => {
                let format = format_of(&name).ok_or_else(|| {
                    refused_file(
                        "uploadExtension",
                        "file name does not end in .csv, .ndjson, .jsonl",
                    )
                })?;
                let mut reader = FileReader::new(format, importer.limits);
                receive_file(&mut reader, body, &mut hash, keep.as_mut()).await?;
                file = Some((name, reader));
            }
            _ => {}
        }
    }
    let (file_name, file) = file.ok_or_else(|| refused_file("required", "required file"))?;
    let asked = match asked {
        Some(asked) => asked,
        None => asked_of(operations, b"")?,
    };
    let named: BTreeMap<String, String> = asked
        .columns
        .unwrap_or_default()
        .into_iter()
        .map(|(column, field)| (column, field.unwrap_or_default()))
        .collect();
    let (columns, ignored) = columns_of(importer, &file, &named)?;
    let existing = asked.existing.unwrap_or_else(|| "update".to_owned());
    let dry_run = asked.dry_run.unwrap_or(false);
    let lines: Vec<String> = named
        .iter()
        .map(|(column, field)| format!("[{},{}]", quoted(column), quoted(field)))
        .collect();
    hash.update(format!("\n{existing}\n{dry_run}\n{}", lines.join("\n")).as_bytes());
    let digest = hash.finish();
    Ok(Sent {
        file_name,
        existing,
        dry_run,
        columns,
        ignored,
        lines: file.lines,
        digest: digest.as_ref().iter().map(|b| format!("{b:02x}")).collect(),
    })
}

async fn receive_file(
    file: &mut FileReader,
    body: &mut Multipart,
    hash: &mut digest::Context,
    mut keep: Option<&mut Keep<'_>>,
) -> Result<(), ApiError> {
    let mut parts = FileParts::default();
    let mut records = Vec::new();
    let mut over = false;
    while !over {
        let chunk = body.chunk().await?;
        over = chunk.is_none();
        let chunk = chunk.unwrap_or_default();
        hash.update(&chunk);
        let mut pieces = chunk.chunks(CHUNK);
        loop {
            let piece = pieces.next();
            match piece {
                Some(piece) => file.read(piece, &mut records),
                None if over => file.close(&mut records),
                None => break,
            }
            .map_err(|err| refused_file(err.validator, err.message))?;
            for record in records.drain(..) {
                let header: &[String] = match file.format {
                    Format::Csv => &file.columns,
                    Format::Ndjson => &[],
                };
                let full = parts.add(&record, header);
                if let (Some(full), Some(keep)) = (full, keep.as_mut()) {
                    keep.part(full).await?;
                }
            }
            if piece.is_none() {
                break;
            }
        }
    }
    if let (Some(rest), Some(keep)) = (parts.take(), keep.as_mut()) {
        keep.part(rest).await?;
    }
    Ok(())
}

/// What the data part asks for.
fn asked_of(operations: &Operations, raw: &[u8]) -> Result<Asked, ApiError> {
    let not_json = |_| ApiError::bad_request("Request body is not valid JSON");
    let value: Value = if raw.is_empty() {
        json!({})
    } else {
        serde_json::from_slice(raw).map_err(not_json)?
    };
    (operations.check)(value.clone())?;
    serde_json::from_value(value).map_err(not_json)
}

/// The field each column of the file sets, and the columns that set none.
fn columns_of(
    importer: &ImporterPlan,
    file: &FileReader,
    asked: &BTreeMap<String, String>,
) -> Result<(BTreeMap<String, String>, Vec<String>), ApiError> {
    let mut errors: Vec<FieldError> = Vec::new();
    let mut refuse = |message: String| errors.push(FieldError::new("importColumns", message));
    let fields: Vec<&str> = importer
        .fields
        .iter()
        .map(|field| field.name.as_str())
        .collect();
    // An NDJSON file with no rows names no column, and there is none to
    // miss.
    let empty = file.format == Format::Ndjson && file.lines == 0;
    for (column, to) in asked {
        if !empty && !file.columns.contains(column) {
            refuse(format!("the file has no column {}", quoted(column)));
        }
        if !to.is_empty() && !fields.contains(&to.as_str()) {
            refuse(format!(
                "{} is no field a file sets: {}",
                quoted(to),
                fields.join(", ")
            ));
        }
    }
    let (mut columns, mut ignored) = (BTreeMap::new(), Vec::new());
    let mut set_by: HashMap<&str, &str> = HashMap::new();
    for column in &file.columns {
        let to = asked.get(column).unwrap_or(column);
        if !fields.contains(&to.as_str()) {
            ignored.push(column.clone());
            continue;
        }
        if let Some(other) = set_by.insert(to, column) {
            refuse(format!(
                "{} and {} both set {to}",
                quoted(other),
                quoted(column)
            ));
        }
        columns.insert(column.clone(), to.clone());
    }
    for name in &importer.key {
        if !empty && !set_by.contains_key(name.as_str()) {
            refuse(format!(
                "no column of the file sets {name}, which a line's row is found by"
            ));
        }
    }
    if errors.is_empty() {
        return Ok((columns, ignored));
    }
    Err(refused_input(&FieldErrors::from([(
        "columns".to_owned(),
        errors,
    )])))
}

/// `raw` as `parse`, an input type's generated parser, reads a body, in the
/// form a table's operation takes it.
pub fn read_body<T: Serialize>(
    raw: &Value,
    parse: crate::operation::InputParse<T>,
) -> Result<Value, ApiError> {
    let parsed = crate::operation::required_input(Some(raw.clone()), parse)?;
    crate::orm::routes::input_of(&parsed, Some(raw))
}
