//! `runtime/http/testdata/webhook_endpoints_parity.json`, which holds this
//! runtime to the Go and the TypeScript one (#821), on a SQLite file and,
//! with SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL, on Postgres, whose
//! tenant's tables row-level security guards. The file says what each of its
//! steps and values means.
//!
//! An event's id is this runtime's own on the wire, a hyphenated UUID, which
//! running projects have seen since #1106. So each `evt_<32 hex digits>` of
//! the file, `$event` and `$sub` stand for that UUID here, by [`own_ids`],
//! never for any id: a wrong one still fails.

use std::collections::{BTreeMap, HashMap, HashSet};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;

use async_trait::async_trait;
use serde::Deserialize;
use serde_json::{json, Map, Value};

use super::{
    CreateWebhookEndpointInput, RotateWebhookEndpointSecretInput, UpdateWebhookEndpointInput,
    WebhookEndpointCaller, WebhookEndpointHandler, WebhookEndpoints,
};
use crate::auth::{has_any_permission, Principal, PrincipalKind};
use crate::error::ApiError;
use crate::mcp::events::{
    sign_standard_webhook_with, verify_standard_webhook, EventDefinition, EventSet as _,
    EventSubscribeRequest, EventSubscriber, StandardWebhookHeaders,
};
use crate::mcp::events_bridge::Audience;
use crate::mcp::events_sql::{
    LogRow, McpEventLogTable, McpEventSubscriptionTable, McpWebhookEndpointColumns, SqlEventSet,
};
use crate::mcp::route::caller_of;
use crate::mcp::tasks_sql::time_of;
use crate::orm::notify::RecipientRef;
use crate::orm::store::{SqlValue, StoreClient, StoreTx};
use crate::orm::{FieldCell, FieldKeyring};
use crate::page::PageRequest;
use crate::queue::QueueDefinition;
use crate::sql_text::postgres_placeholders;
use crate::tenancy::{scope_tenant, TenantContext};
use crate::uuid62::{parse_uuid, uuid_to_base62};
use crate::BoxError;

const FILE: &str = include_str!("../../../../testdata/webhook_endpoints_parity.json");
const QUEUE: &str = include_str!("../../../tests/testdata/mcp/webhook_endpoints_queue.json");
const TABLES: [&str; 3] = [
    "mcp_event_log",
    "mcp_event_subscription",
    "mcp_event_delivery_queue",
];

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct File {
    patterns: BTreeMap<String, String>,
    requires: Vec<String>,
    manage_permission: String,
    #[cfg_attr(not(feature = "http-client"), allow(dead_code))]
    retries: u32,
    #[cfg_attr(not(feature = "http-client"), allow(dead_code))]
    disable_after: u64,
    principals: HashMap<String, FilePrincipal>,
    events: Vec<Value>,
    scenarios: Vec<Scenario>,
    signatures: Vec<Signature>,
    #[cfg_attr(not(feature = "http-client"), allow(dead_code))]
    deliveries: Vec<Value>,
}

#[derive(Deserialize)]
struct FilePrincipal {
    subject: String,
    kind: String,
    permissions: Vec<String>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Scenario {
    name: String,
    #[serde(default)]
    tenant_scoped: bool,
    steps: Vec<Map<String, Value>>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Signature {
    name: String,
    secrets: Vec<String>,
    webhook_id: String,
    timestamp: i64,
    body: String,
    want: String,
}

fn file() -> File {
    serde_json::from_str(FILE).expect("the parity file")
}

fn definitions(file: &File) -> Vec<EventDefinition> {
    let named = file.events.iter().map(|event| {
        let mut event = event.clone();
        let members = event.as_object_mut().expect("an event");
        let permissions = members.remove("permissions").expect("its permissions");
        members.insert("requiredPermissions".to_owned(), permissions);
        serde_json::from_value(event).expect("an event's definition")
    });
    named.collect()
}

fn keys() -> Arc<FieldKeyring> {
    use base64::Engine as _;
    let secret = base64::engine::general_purpose::STANDARD.encode([7_u8; 32]);
    Arc::new(FieldKeyring::parse(&secret).expect("the field keys"))
}

/// Where a test's tables are.
#[derive(Clone)]
enum Place {
    #[cfg(feature = "sqlite")]
    Sqlite(Arc<crate::orm::sqlite::Database>, std::path::PathBuf),
    #[cfg(feature = "postgres")]
    Postgres {
        pool: crate::postgres::Pool,
        admin: crate::postgres::Pool,
        name: String,
    },
}

/// New tables, a tenant's when `tenant_scoped`, and what runs over them,
/// whose clock reads what the test sets.
struct World {
    place: Place,
    tenant_scoped: bool,
    now: Arc<AtomicU64>,
    keys: Arc<FieldKeyring>,
    set: SqlEventSet,
    queue: QueueDefinition,
}

impl World {
    #[cfg(feature = "sqlite")]
    fn sqlite(file: &File, tenant_scoped: bool) -> Self {
        let dir = std::env::temp_dir().join(format!(
            "webhook-endpoints-{}",
            uuid::Uuid::new_v4().simple()
        ));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("mcp.sqlite");
        let connection = rusqlite::Connection::open(&path).unwrap();
        connection
            .execute_batch(include_str!(
                "../../../tests/testdata/mcp/webhook_endpoints_create_sqlite.sql"
            ))
            .unwrap();
        if tenant_scoped {
            for table in TABLES {
                connection
                    .execute_batch(&format!("ALTER TABLE {table} ADD COLUMN tenant_id TEXT"))
                    .unwrap();
            }
        }
        drop(connection);
        let db = Arc::new(crate::orm::sqlite::Database::open(&path).unwrap());
        Self::over(file, Place::Sqlite(db, dir), tenant_scoped)
    }

    /// In a schema of its own, as a role of its own that owns no table, so
    /// a tenant's rows are what row-level security lets it read.
    #[cfg(feature = "postgres")]
    async fn postgres(file: &File, tenant_scoped: bool, url: &str) -> Self {
        use crate::stackconfig::Database;
        let suffix = uuid::Uuid::new_v4().simple().to_string();
        let name = format!("webhook_endpoints_{suffix}");
        let admin = crate::postgres::connect(&Database::Url(url.to_owned())).unwrap();
        let mut ddl = format!(
            "CREATE SCHEMA {name}; SET search_path TO {name}, public;\n{}\n\
             CREATE ROLE {name} LOGIN PASSWORD '{suffix}'; GRANT USAGE ON SCHEMA {name} TO {name};\n",
            include_str!("../../../tests/testdata/mcp/webhook_endpoints_create.sql")
        );
        let policy = "current_setting('app.tenant_bypass', true) = 'on' OR \"tenant_id\" = NULLIF(current_setting('app.tenant_id', true), '')::uuid";
        for table in TABLES.iter().filter(|_| tenant_scoped) {
            ddl.push_str(&format!(
                "ALTER TABLE {table} ADD COLUMN tenant_id UUID NOT NULL;
                 ALTER TABLE {table} ENABLE ROW LEVEL SECURITY;
                 ALTER TABLE {table} FORCE ROW LEVEL SECURITY;
                 CREATE POLICY {table}_tenant_isolation ON {table} USING ({policy}) WITH CHECK ({policy});\n"
            ));
        }
        ddl.push_str(&format!(
            "GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA {name} TO {name}; RESET search_path;"
        ));
        let client = admin.get().await.unwrap();
        client.batch_execute(&ddl).await.unwrap();
        drop(client);
        let (scheme, rest) = url.split_once("://").unwrap();
        let host = &rest[rest.rfind('@').map_or(0, |at| at + 1)..];
        let separator = if host.contains('?') { '&' } else { '?' };
        let own = format!(
            "{scheme}://{name}:{suffix}@{host}{separator}options=-csearch_path%3D{name}%2Cpublic"
        );
        let pool = crate::postgres::connect(&Database::Url(own)).unwrap();
        Self::over(file, Place::Postgres { pool, admin, name }, tenant_scoped)
    }

    fn over(file: &File, place: Place, tenant_scoped: bool) -> Self {
        let tenant = tenant_scoped.then_some("tenant_id");
        let log = McpEventLogTable {
            tenant,
            ..McpEventLogTable::DEFAULT
        };
        let subscriptions = McpEventSubscriptionTable {
            tenant,
            endpoints: Some(McpWebhookEndpointColumns::DEFAULT),
            ..McpEventSubscriptionTable::DEFAULT
        };
        let (keys, now) = (keys(), Arc::new(AtomicU64::new(0)));
        let set = match &place {
            #[cfg(feature = "sqlite")]
            Place::Sqlite(db, _) => SqlEventSet::sqlite(Arc::clone(db), &log, definitions(file)),
            #[cfg(feature = "postgres")]
            Place::Postgres { pool, .. } => {
                SqlEventSet::postgres(pool.clone(), &log, definitions(file))
            }
        };
        let clock = Arc::clone(&now);
        let set = set
            .with_subscriptions(&subscriptions, keys.clone())
            .with_clock(Arc::new(move || clock.load(Ordering::SeqCst)));
        let mut queue: Value = serde_json::from_str(QUEUE).expect("the deliveries queue");
        queue["tenantScoped"] = json!(tenant_scoped);
        Self {
            place,
            tenant_scoped,
            now,
            keys,
            set,
            queue: QueueDefinition::parse(&queue.to_string()).expect("the deliveries queue"),
        }
    }

    fn at(&self, at: &str) {
        self.now.store(time_of(at), Ordering::SeqCst);
    }

    async fn client(&self) -> StoreClient {
        self.set.client().await.expect("a connection")
    }

    /// `sql`, whose `{uuid}`, `{json}` and `{time}` are a parameter of the
    /// type, in the dialect.
    fn sql(&self, sql: &str) -> String {
        let postgres = self.set.on_postgres();
        let as_type = |of: &str| match (postgres, of) {
            (true, "uuid") => "?::text::uuid",
            (true, "json") => "?::text::jsonb",
            (true, _) => "?::text::timestamptz",
            (false, _) => "?",
        };
        let mut text = sql.to_owned();
        for of in ["uuid", "json", "time"] {
            text = text.replace(&format!("{{{of}}}"), as_type(of));
        }
        if postgres {
            postgres_placeholders(&text)
        } else {
            text
        }
    }

    async fn insert(&self, table: &str, tenant: Option<&str>, row: Vec<(&str, &str, SqlValue)>) {
        let mut row = row;
        if let Some(tenant) = tenant.filter(|_| self.tenant_scoped) {
            row.push(("tenant_id", "{uuid}", text(tenant)));
        }
        let columns: Vec<&str> = row.iter().map(|(column, _, _)| *column).collect();
        let casts: Vec<&str> = row.iter().map(|(_, cast, _)| *cast).collect();
        let statement = self.sql(&format!(
            "INSERT INTO {table} ({}) VALUES ({})",
            columns.join(", "),
            casts.join(", ")
        ));
        let values: Vec<SqlValue> = row.into_iter().map(|(_, _, value)| value).collect();
        let mut client = self.client().await;
        let tx = begin(&mut client).await;
        tx.execute(&statement, &values).await.expect("insert");
        tx.commit().await.expect("commit");
    }

    /// The rows of `table`, each an object by its columns' names.
    async fn rows(&self, table: &str, filter: &str, values: &[SqlValue]) -> Vec<Value> {
        let row = if self.set.on_postgres() {
            "row_to_json(t)::text".to_owned()
        } else {
            let columns = self
                .texts(
                    &format!("SELECT name FROM pragma_table_info('{table}')"),
                    &[],
                )
                .await;
            let members: Vec<String> = columns
                .iter()
                .map(|column| format!("'{column}', t.\"{column}\""))
                .collect();
            format!("json_object({})", members.join(", "))
        };
        let sql = self.sql(&format!("SELECT {row} FROM {table} AS t WHERE {filter}"));
        let rows = self.texts(&sql, values).await;
        rows.iter()
            .map(|row| serde_json::from_str(row).expect("a row"))
            .collect()
    }

    async fn texts(&self, sql: &str, values: &[SqlValue]) -> Vec<String> {
        let mut client = self.client().await;
        let tx = begin(&mut client).await;
        let rows = tx.texts(sql, values).await.expect("read");
        tx.commit().await.expect("commit");
        rows
    }

    /// How many messages wait for each subscription, by its id in base62.
    async fn sent(&self) -> BTreeMap<String, usize> {
        let mut sent = BTreeMap::new();
        for row in self.rows("mcp_event_delivery_queue", "1 = 1", &[]).await {
            let id = row["subscription_id"].as_str().expect("its subscription");
            *sent.entry(base62(id)).or_default() += 1;
        }
        sent
    }

    async fn close(self) {
        match self.place {
            #[cfg(feature = "sqlite")]
            Place::Sqlite(db, dir) => {
                drop((self.set, db));
                let _ = std::fs::remove_dir_all(dir);
            }
            #[cfg(feature = "postgres")]
            Place::Postgres { pool, admin, name } => {
                pool.close();
                let client = admin.get().await.unwrap();
                client
                    .batch_execute(&format!("DROP SCHEMA {name} CASCADE; DROP ROLE {name};"))
                    .await
                    .unwrap();
            }
        }
    }
}

/// A transaction that sees every tenant's rows.
async fn begin(client: &mut StoreClient) -> StoreTx<'_> {
    let tx = client.transaction().await.expect("begin");
    tx.apply_system_bypass().await.expect("bypass");
    tx
}

fn text(value: impl Into<String>) -> SqlValue {
    SqlValue::Text(Some(value.into()))
}

fn base62(id: &str) -> String {
    uuid_to_base62(parse_uuid(id).unwrap_or_else(|| panic!("{id:?} is no id")))
}

fn hyphenated(id: &str) -> String {
    let parsed = parse_uuid(id).unwrap_or_else(|| panic!("{id:?} is no id"));
    parsed.to_string()
}

/// The text of an id of the file as this runtime writes it.
fn own_id(text: &str) -> Option<String> {
    let hex = text.strip_prefix("evt_").filter(|hex| hex.len() == 32)?;
    let id = uuid::Uuid::parse_str(hex).ok()?;
    Some(id.hyphenated().to_string())
}

/// `value` with each event id of the file in this runtime's form, but for
/// the payload of a delivery whose event is in `given`, which `rows` put in
/// the table and an answer holds as it is.
fn own_ids(value: &Value, given: &HashSet<String>) -> Value {
    match value {
        Value::String(text) => json!(own_id(text).as_ref().unwrap_or(text)),
        Value::Array(items) => items.iter().map(|item| own_ids(item, given)).collect(),
        Value::Object(members) => {
            let kept = |name: &str, member: &Value| {
                let event = member.get("eventId").and_then(Value::as_str);
                name == "payload" && event.is_some_and(|event| given.contains(event))
            };
            let members = members.iter().map(|(name, member)| {
                let own = if kept(name, member) {
                    member.clone()
                } else {
                    own_ids(member, given)
                };
                (name.clone(), own)
            });
            Value::Object(members.collect())
        }
        other => other.clone(),
    }
}

/// The texts a scenario kept, by `$kind:name`, and what each kind matches.
struct Kept {
    patterns: HashMap<String, regex::Regex>,
    texts: HashMap<String, String>,
}

impl Kept {
    fn new(file: &File) -> Self {
        let patterns = file.patterns.iter().map(|(kind, pattern)| {
            // This runtime's own form of an event's id.
            let pattern = if kind == "event" {
                "^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"
            } else {
                pattern
            };
            (kind.clone(), regex::Regex::new(pattern).expect("a pattern"))
        });
        Self {
            patterns: patterns.collect(),
            texts: HashMap::new(),
        }
    }

    /// `$sub:name`, computed from the `$id:name` that was kept.
    fn subscription(&self, text: &str) -> Option<String> {
        let name = text.strip_prefix("$sub:")?;
        let id = self.texts.get(&format!("$id:{name}"));
        let id = id.unwrap_or_else(|| panic!("{text} before $id:{name}"));
        Some(format!("sub_{}", parse_uuid(id).expect("an id").simple()))
    }

    /// An input with the kept texts it names.
    fn filled(&self, value: &Value) -> Value {
        match value {
            Value::String(text) => self
                .subscription(text)
                .or_else(|| self.texts.get(text).cloned())
                .map_or_else(|| value.clone(), Value::String),
            Value::Array(items) => items.iter().map(|item| self.filled(item)).collect(),
            Value::Object(members) => Value::Object(
                members
                    .iter()
                    .map(|(name, member)| (name.clone(), self.filled(member)))
                    .collect(),
            ),
            other => other.clone(),
        }
    }

    /// Where `got` is not `want`, the first place found.
    fn differs(&mut self, at: &str, got: &Value, want: &Value) -> Option<String> {
        let wrong = |why: &str| Some(format!("{at}: {why}: got {got}, want {want}"));
        match (got, want) {
            (Value::String(got_text), Value::String(want_text)) => {
                if let Some(id) = self.subscription(want_text) {
                    return (*got_text != id).then(|| wrong(&format!("not {id}")).unwrap());
                }
                let Some(kind) = want_text.strip_prefix('$') else {
                    let same = got_text == want_text
                        || is_time(want_text)
                            && is_time(got_text)
                            && time_of(got_text) == time_of(want_text);
                    return (!same).then(|| wrong("another text").unwrap());
                };
                if let Some(kept) = self.texts.get(want_text) {
                    return (kept != got_text).then(|| wrong(&format!("not {kept}")).unwrap());
                }
                let (kind, name) = kind.split_once(':').unwrap_or((kind, ""));
                if !self.patterns[kind].is_match(got_text) {
                    return wrong("no match");
                }
                if !name.is_empty() {
                    self.texts.insert(want_text.clone(), got_text.clone());
                }
                None
            }
            (Value::Array(got_items), Value::Array(want_items)) => {
                if got_items.len() != want_items.len() {
                    return wrong("another length");
                }
                let pairs = got_items.iter().zip(want_items).enumerate();
                pairs
                    .filter_map(|(i, (got, want))| self.differs(&format!("{at}[{i}]"), got, want))
                    .next()
            }
            (Value::Object(got_members), Value::Object(want_members)) => {
                if let Some(extra) = got_members.keys().find(|k| !want_members.contains_key(*k)) {
                    return wrong(&format!("has {extra}"));
                }
                for (name, want) in want_members {
                    let Some(got) = got_members.get(name) else {
                        return wrong(&format!("has no {name}"));
                    };
                    if let Some(found) = self.differs(&format!("{at}.{name}"), got, want) {
                        return Some(found);
                    }
                }
                None
            }
            _ => (got != want).then(|| wrong("another value").unwrap()),
        }
    }
}

fn is_time(text: &str) -> bool {
    crate::civil::parse_rfc3339(text).is_some()
}

/// The readers of a test's rows, which are everyone, and what the database
/// says of a user's permissions, which is nothing.
struct Everyone;

#[async_trait]
impl Audience for Everyone {
    async fn current_permissions(&self, _: &RecipientRef) -> Result<Option<Vec<String>>, BoxError> {
        Ok(None)
    }

    async fn reads(&self, _: Option<&RecipientRef>, _: &str, _: &str) -> Result<bool, BoxError> {
        Ok(true)
    }
}

/// A scenario as it runs.
struct Run<'f> {
    file: &'f File,
    world: World,
    service: WebhookEndpoints,
    kept: Kept,
    /// The events whose payload `rows` put in the table.
    given: HashSet<String>,
}

impl Run<'_> {
    fn principal(&self, step: &Map<String, Value>) -> Option<Principal> {
        let name = step["as"].as_str()?;
        let of = &self.file.principals[name];
        let kinds = [
            PrincipalKind::User,
            PrincipalKind::Party,
            PrincipalKind::Agent,
        ];
        Some(Principal {
            subject: of.subject.clone(),
            permissions: of.permissions.clone(),
            kind: kinds
                .into_iter()
                .find(|kind| kind.as_str() == of.kind)
                .expect("a kind"),
            ..Principal::default()
        })
    }

    /// What the route does before the service, and the operation.
    async fn call(&self, step: &Map<String, Value>) -> Result<Value, ApiError> {
        let principal = self.principal(step);
        let Some(principal) = &principal else {
            return Err(ApiError::unauthorized("Authentication required"));
        };
        if !has_any_permission(&principal.permissions, &self.file.requires) {
            return Err(ApiError::forbidden("Insufficient permissions"));
        }
        let caller = WebhookEndpointCaller {
            principal: Some(principal),
            ..WebhookEndpointCaller::default()
        };
        let input = own_ids(&self.kept.filled(&step["input"]), &self.given);
        let endpoint = input["endpointId"].as_str().unwrap_or_default();
        let delivery = input["deliveryId"].as_str().unwrap_or_default();
        let page = PageRequest {
            cursor: input["cursor"]
                .as_str()
                .map(|cursor| serde_json::from_value(json!(cursor)).expect("a cursor")),
            ..PageRequest::first(input["limit"].as_i64().unwrap_or(50))
        };
        let service = &self.service;
        let answer = |value: serde_json::Result<Value>| Ok(value.expect("an answer"));
        match step["op"].as_str().expect("an operation") {
            "listWebhookEvents" => answer(serde_json::to_value(
                service.list_webhook_events(&caller).await?,
            )),
            "createWebhookEndpoint" => {
                let input: CreateWebhookEndpointInput = serde_json::from_value(input).unwrap();
                answer(serde_json::to_value(
                    service.create_webhook_endpoint(&caller, input).await?,
                ))
            }
            "listWebhookEndpoints" => {
                let all = input["all"].as_bool().unwrap_or_default();
                answer(serde_json::to_value(
                    service.list_webhook_endpoints(&caller, all, page).await?,
                ))
            }
            "getWebhookEndpoint" => answer(serde_json::to_value(
                service.get_webhook_endpoint(&caller, endpoint).await?,
            )),
            "updateWebhookEndpoint" => {
                let change = UpdateWebhookEndpointInput::of(Some(&input));
                answer(serde_json::to_value(
                    service
                        .update_webhook_endpoint(&caller, endpoint, change)
                        .await?,
                ))
            }
            "deleteWebhookEndpoint" => answer(serde_json::to_value(
                service.delete_webhook_endpoint(&caller, endpoint).await?,
            )),
            "rotateWebhookEndpointSecret" => {
                let change: RotateWebhookEndpointSecretInput =
                    serde_json::from_value(input.clone()).unwrap();
                answer(serde_json::to_value(
                    service
                        .rotate_webhook_endpoint_secret(&caller, endpoint, change)
                        .await?,
                ))
            }
            "enableWebhookEndpoint" => answer(serde_json::to_value(
                service.enable_webhook_endpoint(&caller, endpoint).await?,
            )),
            "disableWebhookEndpoint" => answer(serde_json::to_value(
                service.disable_webhook_endpoint(&caller, endpoint).await?,
            )),
            "testWebhookEndpoint" => answer(serde_json::to_value(
                service.test_webhook_endpoint(&caller, endpoint).await?,
            )),
            "listWebhookDeliveries" => {
                let state = serde_json::from_value(input["state"].clone()).unwrap();
                answer(serde_json::to_value(
                    service
                        .list_webhook_deliveries(&caller, endpoint, state, page)
                        .await?,
                ))
            }
            "getWebhookDelivery" => answer(serde_json::to_value(
                service
                    .get_webhook_delivery(&caller, endpoint, delivery)
                    .await?,
            )),
            "redeliverWebhookDelivery" => answer(serde_json::to_value(
                service
                    .redeliver_webhook_delivery(&caller, endpoint, delivery)
                    .await?,
            )),
            other => panic!("the file has an operation {other}"),
        }
    }

    async fn operation(&mut self, step: &Map<String, Value>) -> Option<String> {
        match (self.call(step).await, step.get("want"), step.get("refused")) {
            (Ok(got), Some(want), None) => {
                let want = own_ids(want, &self.given);
                self.kept.differs("answer", &got, &want)
            }
            (Err(err), None, Some(want)) => {
                let mut got = json!({
                    "status": err.status.as_u16(),
                    "code": err.code,
                    "detail": err.message,
                });
                if let Some(errors) = &err.errors {
                    got["errors"] = Value::clone(errors);
                }
                self.kept.differs("refusal", &got, want)
            }
            (Ok(got), _, _) => Some(format!("answered {got}")),
            (Err(err), _, _) => Some(format!("refused: {err:?}")),
        }
    }

    async fn publish(&mut self, step: &Map<String, Value>) -> Option<String> {
        let tenant = step.get("tenant").and_then(Value::as_str);
        let data = step["data"].clone();
        let given = step.get("eventId").and_then(Value::as_str);
        let event_id = given.map_or_else(
            || uuid::Uuid::new_v4().to_string(),
            |id| own_id(id).expect("an event's id"),
        );
        let now = self.world.now.load(Ordering::SeqCst);
        let row = LogRow {
            seq: 0,
            event_id,
            name: step["publish"].as_str().expect("an event").to_owned(),
            subject_table: "Ticket".to_owned(),
            subject_key: data["id"].as_str().expect("its row").to_owned(),
            payload: Some(data.to_string()),
            created_at_ms: now,
        };
        let before = self.world.sent().await;
        let bridge = self.world.set.bridge();
        let bridge = bridge.with_deliveries(self.world.queue.clone());
        let mut client = self.world.client().await;
        let tx = client.transaction().await.expect("begin");
        if let Some(tenant) = tenant {
            let tenant = TenantContext::for_test(tenant, None);
            tx.apply_tenant(&tenant).await.expect("the tenant");
        }
        bridge
            .occur(tx.db(), &Everyone, row, data, now, tenant)
            .await
            .expect("publish");
        tx.commit().await.expect("commit");
        let mut got: Vec<String> = Vec::new();
        for (id, count) in self.world.sent().await {
            let new = count - before.get(&id).copied().unwrap_or_default();
            got.extend(std::iter::repeat_n(id, new));
        }
        let to = self.kept.filled(&step["to"]);
        let mut want: Vec<String> = serde_json::from_value(to).expect("to");
        want.sort();
        (got != want).then(|| format!("sent to {got:?}, want {want:?}"))
    }

    async fn subscribe(&mut self, step: &Map<String, Value>) -> Option<String> {
        let subscriber = self.subscriber(step);
        let input = &step["input"];
        let member = |name: &str| input[name].as_str().expect("a member").to_owned();
        let made = self.world.set.subscribe_as(
            &subscriber,
            EventSubscribeRequest {
                name: member("name"),
                arguments: input["arguments"].as_object().cloned().unwrap_or_default(),
                callback_url: member("callbackUrl"),
                secret: member("secret"),
                ttl_seconds: input["ttlSeconds"].as_u64(),
            },
        );
        let made = made.await.expect("subscribe");
        let hex = made.subscription_id.strip_prefix("sub_").expect("sub_");
        self.kept.texts.insert(
            format!("$id:{}", step["subscribe"].as_str().expect("a name")),
            uuid_to_base62(uuid::Uuid::parse_str(hex).expect("an id")),
        );
        None
    }

    fn subscriber(&self, step: &Map<String, Value>) -> EventSubscriber {
        let principal = self.principal(step).expect("a principal");
        EventSubscriber::of(caller_of(Some(&principal.subject), None), Some(&principal))
    }

    async fn unsubscribe(&mut self, step: &Map<String, Value>) -> Option<String> {
        let id = self.kept.filled(&step["unsubscribe"]);
        let caller = self.subscriber(step).caller;
        let done = self.world.set.unsubscribe(&caller, id.as_str().unwrap());
        let got = serde_json::to_value(done.await.expect("unsubscribe")).unwrap();
        self.kept.differs("answer", &got, &step["want"])
    }

    async fn put_rows(&mut self, step: &Map<String, Value>) {
        for row in step["rows"].as_array().expect("rows") {
            let row = self.kept.filled(row);
            let member = |name: &str| row[name].as_str().map(str::to_owned);
            let event = member("eventId").expect("its event");
            self.world
                .insert(
                    "mcp_event_delivery_queue",
                    step.get("tenant").and_then(Value::as_str),
                    vec![
                        ("id", "{uuid}", text(hyphenated(&member("id").unwrap()))),
                        (
                            "subscription_id",
                            "{uuid}",
                            text(hyphenated(&member("endpointId").unwrap())),
                        ),
                        ("event_id", "{uuid}", text(own_id(&event).unwrap())),
                        ("event_name", "?", SqlValue::Text(member("eventName"))),
                        ("payload_json", "{json}", text(row["payload"].to_string())),
                        ("cursor", "?", SqlValue::Text(member("cursor"))),
                        ("state", "?", SqlValue::Text(member("state"))),
                        ("last_error", "?", SqlValue::Text(member("lastError"))),
                        ("due_at", "{time}", SqlValue::Text(member("dueAt"))),
                        ("created_at", "{time}", SqlValue::Text(member("createdAt"))),
                        ("updated_at", "{time}", SqlValue::Text(member("updatedAt"))),
                        attempts(&row["attempts"]),
                    ],
                )
                .await;
            self.given.insert(event);
        }
    }

    async fn row(&mut self, step: &Map<String, Value>) -> Option<String> {
        let id = self.kept.filled(&step["row"]);
        let id = hyphenated(id.as_str().expect("an id"));
        let got = subscription_row(&self.world, &id).await;
        let want = &step["want"];
        // A step names some of the columns.
        let got = match (got, want.as_object()) {
            (Some(got), Some(want)) => {
                let named = want
                    .keys()
                    .map(|name| (name.clone(), got.get(name).cloned().expect("a column")));
                Value::Object(named.collect())
            }
            (got, _) => got.map_or(Value::Null, Value::Object),
        };
        self.kept.differs("row", &got, want)
    }

    async fn step(&mut self, step: &Map<String, Value>) -> Option<String> {
        if let Some(at) = step.get("at").and_then(Value::as_str) {
            self.world.at(at);
        }
        for kind in ["op", "publish", "subscribe", "unsubscribe", "rows", "row"] {
            if !step.contains_key(kind) {
                continue;
            }
            return match kind {
                "op" => self.operation(step).await,
                "publish" => self.publish(step).await,
                "subscribe" => self.subscribe(step).await,
                "unsubscribe" => self.unsubscribe(step).await,
                "rows" => {
                    self.put_rows(step).await;
                    None
                }
                _ => self.row(step).await,
            };
        }
        Some("a step of no kind".to_owned())
    }
}

fn attempts(value: &Value) -> (&'static str, &'static str, SqlValue) {
    // The column is an INTEGER on Postgres, a parameter a BIGINT.
    (
        "attempts",
        "CAST(? AS BIGINT)",
        SqlValue::Int(value.as_i64()),
    )
}

/// The subscriptions row `id`, hyphenated, by its fields' names: its secrets
/// as they open, its JSON parsed, its times as text.
async fn subscription_row(world: &World, id: &str) -> Option<Map<String, Value>> {
    let rows = world
        .rows("mcp_event_subscription", "t.id = {uuid}", &[text(id)])
        .await;
    let row = rows.first()?.as_object().expect("a row");
    let mut fields = Map::new();
    for (column, value) in row {
        let mut name = String::new();
        for part in column.split('_') {
            match name.is_empty() {
                true => name.push_str(part),
                false => {
                    name.push_str(&part[..1].to_uppercase());
                    name.push_str(&part[1..]);
                }
            }
        }
        let value = match (name.as_str(), value) {
            ("secret" | "previousSecret", Value::String(sealed)) => {
                let cell = FieldCell {
                    table: McpEventSubscriptionTable::DEFAULT.type_name,
                    field: &name,
                    row: id,
                };
                json!(world.keys.open(cell, sealed).expect("a sealed secret"))
            }
            ("callerSubject" | "filterJson", Value::String(text)) => {
                serde_json::from_str(text).expect("JSON")
            }
            ("endpoint", Value::Number(number)) => json!(number.as_i64() == Some(1)),
            (_, value) => value.clone(),
        };
        fields.insert(name, value);
    }
    Some(fields)
}

/// Every scenario of the file on the tables `world` makes, with each step
/// that is not as the file has it.
async fn scenarios<F, W>(world: F)
where
    F: Fn(bool) -> W,
    W: std::future::Future<Output = World>,
{
    let file = file();
    let mut failures = Vec::new();
    for scenario in &file.scenarios {
        let world = world(scenario.tenant_scoped).await;
        let service = world
            .set
            .webhook_endpoints(&world.queue)
            .expect("the service")
            .with_manage_permission(file.manage_permission.as_str());
        let mut run = Run {
            file: &file,
            service,
            world,
            kept: Kept::new(&file),
            given: HashSet::new(),
        };
        for (i, step) in scenario.steps.iter().enumerate() {
            let failed = match step.get("tenant").and_then(Value::as_str) {
                Some(tenant) => {
                    scope_tenant(TenantContext::for_test(tenant, None), run.step(step)).await
                }
                None => run.step(step).await,
            };
            if let Some(failed) = failed {
                let name = step.get("name").and_then(Value::as_str).unwrap_or_default();
                failures.push(format!("{} [{i}] {name}: {failed}", scenario.name));
            }
        }
        run.world.close().await;
    }
    assert!(failures.is_empty(), "\n{}", failures.join("\n"));
}

/// Whether a receiver that holds `secret` takes the request, at `now` in
/// Unix seconds.
fn verifies(secret: &str, headers: &StandardWebhookHeaders, body: &[u8], now: i64) -> bool {
    let headers = HashMap::from([
        ("webhook-id".to_owned(), headers.webhook_id.clone()),
        (
            "webhook-timestamp".to_owned(),
            headers.webhook_timestamp.clone(),
        ),
        (
            "webhook-signature".to_owned(),
            headers.webhook_signature.clone(),
        ),
    ]);
    verify_standard_webhook(secret, &headers, body, now, 300)
}

#[test]
fn the_signatures_are_the_files() {
    for case in file().signatures {
        let secrets: Vec<&str> = case.secrets.iter().map(String::as_str).collect();
        let headers = sign_standard_webhook_with(
            &secrets,
            &case.webhook_id,
            case.timestamp,
            case.body.as_bytes(),
        )
        .unwrap();
        assert_eq!(headers.webhook_signature, case.want, "{}", case.name);
        // A receiver that holds any one of the secrets takes it.
        for secret in &case.secrets {
            let taken = verifies(secret, &headers, case.body.as_bytes(), case.timestamp);
            assert!(taken, "{}", case.name);
        }
    }
}

#[test]
fn an_id_of_the_file_is_this_runtimes_by_its_uuid_alone() {
    let given = HashSet::from(["evt_018f00000000700080000000000000d1".to_owned()]);
    let own = own_ids(
        &json!({
            "eventId": "evt_018f00000000700080000000000000d1",
            "payload": {"eventId": "evt_018f00000000700080000000000000d1"},
            "other": {"payload": {"eventId": "evt_018f000000007000800000000000e003"}},
        }),
        &given,
    );
    assert_eq!(
        own,
        json!({
            "eventId": "018f0000-0000-7000-8000-0000000000d1",
            "payload": {"eventId": "evt_018f00000000700080000000000000d1"},
            "other": {"payload": {"eventId": "018f0000-0000-7000-8000-00000000e003"}},
        })
    );
    let mut kept = Kept::new(&file());
    let id = json!("018f0000-0000-7000-8000-0000000000d1");
    assert!(kept.differs("id", &id, &own["eventId"]).is_none());
    assert!(kept
        .differs(
            "id",
            &json!("018f0000-0000-7000-8000-0000000000d2"),
            &own["eventId"]
        )
        .is_some());
    assert!(kept.differs("id", &id, &json!("$event:one")).is_none());
    assert!(kept
        .differs(
            "id",
            &json!("018f0000-0000-7000-8000-0000000000d2"),
            &json!("$event:one")
        )
        .is_some());
    assert!(kept
        .differs(
            "id",
            &json!("evt_018f00000000700080000000000000d1"),
            &json!("$event")
        )
        .is_some());
}

#[cfg(feature = "sqlite")]
#[tokio::test(flavor = "multi_thread")]
async fn the_scenarios_on_sqlite() {
    let file = file();
    scenarios(|tenant_scoped| {
        let world = World::sqlite(&file, tenant_scoped);
        async move { world }
    })
    .await;
}

#[cfg(feature = "postgres")]
fn postgres_url() -> Option<String> {
    let url = std::env::var("SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL").ok();
    let url = url.filter(|url| !url.is_empty());
    if url.is_none() {
        eprintln!("skipped: SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL is unset");
    }
    url
}

#[cfg(feature = "postgres")]
#[tokio::test(flavor = "multi_thread")]
async fn the_scenarios_on_postgres() {
    let Some(url) = postgres_url() else { return };
    let file = &file();
    let url = &url;
    scenarios(|tenant_scoped| World::postgres(file, tenant_scoped, url)).await;
}

#[cfg(feature = "http-client")]
mod deliveries;
