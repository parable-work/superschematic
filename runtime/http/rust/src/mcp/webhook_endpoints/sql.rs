//! The webhook endpoints of a database (#821): [`WebhookEndpoints`], over
//! the tables of the API's event set ([`SqlEventSet`]) and the queue of its
//! deliveries, on Postgres and on a SQLite file.
//!
//! `expiresAt` stays the fan-out's one test, so no query of a publish knows
//! of endpoints: an active one's is the year 9999, a disabled one's the time
//! it was disabled, and no answer shows it. A write holds its endpoint's
//! row, so two requests at once do not undo each other: of two rotations,
//! the later one keeps the earlier one's secret as the previous.
//!
//! The operations read the service's clock, the event set's, for what they
//! write of an endpoint. What the queue holds is stamped with the
//! database's, which its workers claim by.

use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use base64::engine::general_purpose::STANDARD;
use base64::Engine as _;
use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};

use super::{
    CreateWebhookEndpointInput, RotateWebhookEndpointSecretInput, UpdateWebhookEndpointInput,
    WebhookDelivery, WebhookDeliveryState, WebhookEndpoint, WebhookEndpointCaller,
    WebhookEndpointDisabledReason, WebhookEndpointHandler, WebhookEndpointSecret,
    WebhookEndpointStatus, WebhookEvent, DEFAULT_WEBHOOK_SECRET_OVERLAP_SECONDS,
    MAX_WEBHOOK_SECRET_OVERLAP_SECONDS, WEBHOOK_TEST_EVENT,
};
use crate::auth::{Principal, PrincipalKind};
use crate::error::ApiError;
use crate::mcp::events::{
    decode_standard_webhook_secret, EventDefinition, EventOccurrence, EventSubscriber, WebhookBody,
    EVENT_DELIVERY_WEBHOOK,
};
use crate::mcp::events_bridge::McpEventDelivery;
use crate::mcp::events_sql::SqlEventSet;
use crate::mcp::json::canonical_object;
use crate::mcp::route::caller_of;
use crate::mcp::sql::time_of;
use crate::mcp::tasks::rfc3339_ms;
use crate::orm::store::{SqlValue, StoreClient, StoreTx};
use crate::orm::{FieldCell, FieldKeys};
use crate::page::{refused_cursor, Page, PageRequest};
use crate::queue::QueueDefinition;
use crate::sql_text::{postgres_placeholders, quote_identifier as quote};
use crate::tenancy::TenantContext;
use crate::uuid62::{parse_uuid, uuid_to_base62};
use crate::BoxError;

/// The end of an endpoint that is active: none.
const NO_END: &str = "9999-12-31T00:00:00.000Z";

/// The fewest characters a signing secret has, `events/subscribe`'s.
const MIN_SECRET_LENGTH: usize = 16;

/// The most rows a page holds, which the routes hold a request to.
const MAX_PAGE: i64 = 200;

/// The operations of an API's `@webhookEndpointOperations` set (#821) over
/// its database. Build it from the API's event set
/// ([`SqlEventSet::webhook_endpoints`]), whose definitions, tables, field
/// keys, target policy and clock it reads.
#[derive(Clone)]
pub struct WebhookEndpoints {
    set: SqlEventSet,
    keys: Arc<dyn FieldKeys>,
    names: Arc<Names>,
    /// The deliveries queue, and as a message that brings its own key, which
    /// an enqueue does not answer.
    queue: Arc<QueueDefinition>,
    keyed: Arc<QueueDefinition>,
    manage: Vec<String>,
}

impl std::fmt::Debug for WebhookEndpoints {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("WebhookEndpoints")
            .field("set", &self.set)
            .field("manage", &self.manage)
            .finish_non_exhaustive()
    }
}

/// The tables and the columns the statements name, quoted for SQL.
struct Names {
    postgres: bool,
    /// The subscriptions' class, which a sealed secret is bound to.
    type_name: &'static str,
    subscriptions: String,
    id: String,
    caller_subject: String,
    event_name: String,
    filter_json: String,
    callback_url: String,
    secret: String,
    expires_at: String,
    last_seq: String,
    created_at: String,
    updated_at: String,
    endpoint: String,
    owner: String,
    description: String,
    disabled_at: String,
    disabled_reason: String,
    previous_secret: String,
    previous_secret_until: String,
    subscription_tenant: Option<String>,
    log: String,
    log_seq: String,
    log_tenant: Option<String>,
    deliveries: String,
    delivery_subscription: String,
    delivery_event_id: String,
    delivery_event_name: String,
    delivery_payload: String,
    delivery_cursor: String,
    deliveries_tenant: bool,
}

/// The tenant's column of a queue (#923).
const QUEUE_TENANT: &str = "tenant_id";

/// How a statement writes a value whose column is no text on Postgres; on
/// SQLite each is text.
#[derive(Clone, Copy)]
enum As {
    Plain,
    Uuid,
    Json,
    Time,
}

impl Names {
    fn cast(&self, to: As) -> &'static str {
        match to {
            _ if !self.postgres => "?",
            As::Plain => "?",
            As::Uuid => "?::text::uuid",
            As::Json => "?::text::jsonb",
            As::Time => "?::text::timestamptz",
        }
    }

    /// A time as text, to the microsecond Postgres holds, which a page's
    /// cursor keeps: at the millisecond, a page that ends between two rows
    /// of one would lose the rest.
    fn time(&self, column: &str) -> String {
        if self.postgres {
            format!("to_char({column} AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.US\"Z\"')")
        } else {
            column.to_owned()
        }
    }

    fn json(&self, column: &str) -> String {
        if self.postgres {
            column.to_owned()
        } else {
            format!("json({column})")
        }
    }

    /// A row as one column of text, the JSON object of `members`, which
    /// both dialects answer alike.
    fn object(&self, members: &[(&str, String)]) -> String {
        let members: Vec<String> = members
            .iter()
            .map(|(name, expression)| format!("'{name}', {expression}"))
            .collect();
        if self.postgres {
            format!("json_build_object({})::text", members.join(", "))
        } else {
            format!("json_object({})", members.join(", "))
        }
    }

    /// The database's now, which its queues are stamped with.
    fn now(&self) -> &'static str {
        if self.postgres {
            "now()"
        } else {
            "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')"
        }
    }

    fn endpoint_row(&self) -> String {
        self.object(&[
            ("id", self.id.clone()),
            ("event", self.event_name.clone()),
            ("url", self.callback_url.clone()),
            ("filter", self.json(&self.filter_json)),
            ("description", self.description.clone()),
            ("owner", self.owner.clone()),
            ("disabledAt", self.time(&self.disabled_at)),
            ("disabledReason", self.disabled_reason.clone()),
            (
                "previousSecretUntil",
                self.time(&self.previous_secret_until),
            ),
            ("createdAt", self.time(&self.created_at)),
            ("updatedAt", self.time(&self.updated_at)),
        ])
    }

    /// A delivery's row, with the body it POSTs when `payload`.
    fn delivery_row(&self, payload: bool) -> String {
        let mut members = vec![
            ("id", "id".to_owned()),
            ("endpointId", self.delivery_subscription.clone()),
            ("event", self.delivery_event_name.clone()),
            ("eventId", self.delivery_event_id.clone()),
            ("state", "state".to_owned()),
            ("attempts", "attempts".to_owned()),
            ("dueAt", self.time("due_at")),
            ("lastError", "last_error".to_owned()),
            ("createdAt", self.time("created_at")),
            ("updatedAt", self.time("updated_at")),
        ];
        if payload {
            members.push(("payload", self.json(&self.delivery_payload)));
        }
        self.object(&members)
    }
}

/// A statement as it is written, each `?` with its value.
struct Statement {
    text: String,
    values: Vec<SqlValue>,
}

impl Statement {
    fn new(text: impl Into<String>) -> Self {
        Self {
            text: text.into(),
            values: Vec::new(),
        }
    }

    fn push(&mut self, text: &str) -> &mut Self {
        self.text.push_str(text);
        self
    }

    fn text(&mut self, value: impl Into<String>) -> &mut Self {
        self.values.push(SqlValue::Text(Some(value.into())));
        self
    }

    fn value(&mut self, value: SqlValue) -> &mut Self {
        self.values.push(value);
        self
    }

    /// The condition that the row is `tenant`'s, on a tenant's table.
    fn tenant(&mut self, names: &Names, column: Option<&str>, tenant: Tenant<'_>) -> &mut Self {
        if let (Some(column), Some(tenant)) = (column, tenant) {
            self.push(&format!(" AND {column} = {}", names.cast(As::Uuid)))
                .text(tenant.tenant_id());
        }
        self
    }

    /// The newest first past `cursor`, one row more than the page holds.
    fn page(
        &mut self,
        names: &Names,
        (created_at, id): (&str, &str),
        page: &PageRequest,
    ) -> Result<&mut Self, ApiError> {
        if let Some(cursor) = &page.cursor {
            let (at, after): (String, String) = cursor.decode()?;
            if !is_position(&at, &after) {
                return Err(refused_cursor());
            }
            self.push(&format!(
                " AND ({created_at}, {id}) < ({}, {})",
                names.cast(As::Time),
                names.cast(As::Uuid)
            ))
            .text(at)
            .text(after);
        }
        self.push(&format!(" ORDER BY {created_at} DESC, {id} DESC LIMIT ?"))
            .value(SqlValue::Int(Some(limit_of(page) + 1)));
        Ok(self)
    }

    fn sql(&self, names: &Names) -> String {
        if names.postgres {
            postgres_placeholders(&self.text)
        } else {
            self.text.clone()
        }
    }
}

/// The tenant whose rows the statements name; `None` on a deployment's
/// tables.
type Tenant<'t> = Option<&'t TenantContext>;

fn limit_of(page: &PageRequest) -> i64 {
    page.limit.clamp(1, MAX_PAGE)
}

/// Whether a cursor's key is a position of a page: a time the database
/// reads, and a row's id.
fn is_position(at: &str, id: &str) -> bool {
    at.ends_with('Z')
        && crate::civil::parse_rfc3339(at).is_some()
        // A date no calendar has reads as another one.
        && rfc3339_ms(time_of(at))[..19] == at[..19]
        && id.len() == 36
        && uuid::Uuid::parse_str(id).is_ok()
}

/// A time as an answer writes it: to the millisecond, or to the
/// microsecond for one that has more.
fn instant(text: &str) -> String {
    match text.strip_suffix("000Z") {
        Some(ms) if ms.len() == "2026-08-01T09:00:00.000".len() => format!("{ms}Z"),
        _ => text.to_owned(),
    }
}

fn failed(what: &str, err: impl std::fmt::Display) -> ApiError {
    ApiError::internal(format!("webhook endpoints: {what}: {err}"))
}

/// The 400 of a body's members, in the shape the router's own check of an
/// input has.
fn refused(members: impl IntoIterator<Item = String>, validator: &str, message: &str) -> ApiError {
    let errors: Map<String, Value> = members
        .into_iter()
        .map(|member| {
            let error = json!([{"validator": validator, "message": message}]);
            (member, error)
        })
        .collect();
    ApiError::bad_request("Request body does not match the declared input")
        .with_errors(Value::Object(errors))
}

fn no_endpoint() -> ApiError {
    ApiError::not_found("WebhookEndpoint not found")
}

fn no_delivery() -> ApiError {
    ApiError::not_found("WebhookDelivery not found")
}

fn insufficient() -> ApiError {
    ApiError::forbidden("Insufficient permissions")
}

/// A caller an endpoint can belong to.
struct Access<'a> {
    principal: &'a Principal,
    /// The caller as a subscription records it, `events/subscribe`'s.
    caller: String,
    /// `<kind>:<subject>`, by which its endpoints are its own.
    owner: String,
    manages: bool,
}

impl Access<'_> {
    /// The endpoint's `callerSubject`, as `events/subscribe` writes it, so
    /// the checks of a fan-out hold for it unchanged.
    fn recorded(&self) -> String {
        EventSubscriber::of(self.caller.as_str(), Some(self.principal)).recorded()
    }
}

/// Who may run an operation of an endpoint besides its owner.
#[derive(Clone, Copy, PartialEq, Eq)]
enum For {
    Owner,
    Manager,
}

/// An endpoint's row, but for its secrets.
#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct EndpointRow {
    id: String,
    event: String,
    url: String,
    filter: Option<Map<String, Value>>,
    description: Option<String>,
    owner: Option<String>,
    disabled_at: Option<String>,
    disabled_reason: Option<WebhookEndpointDisabledReason>,
    previous_secret_until: Option<String>,
    created_at: String,
    updated_at: String,
}

impl EndpointRow {
    fn owned_by(&self, access: &Access<'_>) -> bool {
        self.owner.as_deref() == Some(access.owner.as_str())
    }
}

/// A delivery's row.
#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct DeliveryRow {
    id: String,
    endpoint_id: String,
    event: String,
    event_id: String,
    state: String,
    attempts: i64,
    due_at: String,
    last_error: Option<String>,
    created_at: String,
    updated_at: String,
    #[serde(default)]
    payload: Option<Value>,
}

impl DeliveryRow {
    fn state(&self) -> Result<WebhookDeliveryState, ApiError> {
        WebhookDeliveryState::of_queue(&self.state)
            .ok_or_else(|| failed("read a delivery", format!("its state is {}", self.state)))
    }

    fn view(self) -> Result<WebhookDelivery, ApiError> {
        let state = self.state()?;
        Ok(WebhookDelivery {
            id: wire_id(&self.id),
            endpoint_id: wire_id(&self.endpoint_id),
            test: self.event == WEBHOOK_TEST_EVENT,
            event: self.event,
            event_id: self.event_id,
            state,
            attempts: self.attempts,
            next_attempt_at: (state == WebhookDeliveryState::Waiting)
                .then(|| instant(&self.due_at)),
            last_error: self.last_error.filter(|text| !text.is_empty()),
            created_at: instant(&self.created_at),
            updated_at: instant(&self.updated_at),
            payload: self.payload,
        })
    }
}

/// A row's id, hyphenated, as an answer writes it.
fn wire_id(id: &str) -> String {
    parse_uuid(id).map_or_else(|| id.to_owned(), uuid_to_base62)
}

/// The URL's scheme, host and port, which is all a caller who does not own
/// the endpoint reads of it: the rest may hold a token of the receiver's.
pub(in crate::mcp) fn origin_of(url: &str) -> String {
    let Some((scheme, rest)) = url.split_once("://") else {
        return String::new();
    };
    let scheme = scheme.to_ascii_lowercase();
    let end = rest.find(['/', '?', '#', '\\']).unwrap_or(rest.len());
    let authority = rest[..end].to_ascii_lowercase();
    let host = authority.rsplit('@').next().unwrap_or_default();
    let default_port = if scheme == "https" { ":443" } else { ":80" };
    let host = host.strip_suffix(default_port).unwrap_or(host);
    format!("{scheme}://{}", host.strip_suffix(':').unwrap_or(host))
}

/// The members a filter of the event may name.
fn filter_keys(definition: Option<&EventDefinition>) -> Vec<&str> {
    definition
        .and_then(|def| def.input_schema.get("properties"))
        .and_then(Value::as_object)
        .map(|properties| properties.keys().map(String::as_str).collect())
        .unwrap_or_default()
}

/// The filter a request gives, held to what the event's takes; an empty one
/// for none.
fn filter_of(
    given: Option<Value>,
    definition: Option<&EventDefinition>,
) -> Result<Map<String, Value>, ApiError> {
    let filter = match given {
        None | Some(Value::Null) => return Ok(Map::new()),
        Some(Value::Object(filter)) => filter,
        Some(_) => return Err(refused(["filter".to_owned()], "type", "must be an object")),
    };
    let takes = filter_keys(definition);
    let unknown: Vec<String> = filter
        .keys()
        .filter(|key| !takes.contains(&key.as_str()))
        .map(|key| format!("filter.{key}"))
        .collect();
    if unknown.is_empty() {
        Ok(filter)
    } else {
        Err(refused(unknown, "unknown", "unknown field"))
    }
}

/// The secret a request gives, held to what `events/subscribe` takes and
/// the signer decodes, or a new one of 32 random bytes.
fn secret_of(given: Option<String>) -> Result<String, ApiError> {
    let Some(secret) = given else {
        use aws_lc_rs::rand::{SecureRandom as _, SystemRandom};
        let mut bytes = [0_u8; 32];
        SystemRandom::new()
            .fill(&mut bytes)
            .map_err(|_| failed("make a secret", "the system gives no random bytes"))?;
        return Ok(format!("whsec_{}", STANDARD.encode(bytes)));
    };
    let refusal =
        |validator, message: &str| Err(refused(["secret".to_owned()], validator, message));
    if secret.chars().count() < MIN_SECRET_LENGTH {
        return refusal(
            "minLength",
            &format!("must be at least {MIN_SECRET_LENGTH} characters"),
        );
    }
    if decode_standard_webhook_secret(&secret).is_err() {
        return refusal("format", "whsec_ must be followed by base64");
    }
    Ok(secret)
}

/// A message of the deliveries queue that brings its own key.
#[derive(Serialize)]
struct Keyed<'a> {
    id: &'a str,
    #[serde(flatten)]
    message: McpEventDelivery,
}

impl SqlEventSet {
    /// The webhook endpoints of this set's subscriptions (#821), whose table
    /// is `@mcpEvents("subscriptions", { endpoints: true })`, over
    /// `deliveries`, the descriptor of `@queue() @mcpEvents("deliveries")`.
    pub fn webhook_endpoints(
        &self,
        deliveries: &QueueDefinition,
    ) -> Result<WebhookEndpoints, BoxError> {
        let (Some(table), Some(keys)) = (self.subscriptions_table(), self.field_keys()) else {
            return Err("mcp: webhook endpoints need the event set's subscriptions and the database's field keys, which seal their signing secrets".into());
        };
        let Some(endpoints) = table.endpoints else {
            return Err(format!(
                "mcp: {} holds no webhook endpoints: its class is @mcpEvents(\"subscriptions\", {{ endpoints: true }})",
                table.table
            )
            .into());
        };
        let field = |name: &str| {
            let found = deliveries.fields.iter().find(|field| field.name == name);
            found.ok_or_else(|| format!("mcp: the deliveries queue has no {name}"))
        };
        let subscription = field("subscriptionId")?;
        let mut key = subscription.clone();
        key.name = "id".to_owned();
        key.column = "id".to_owned();
        let mut keyed = deliveries.clone();
        keyed.fields.insert(0, key);
        let (columns, log) = (&table.columns, self.log_table());
        Ok(WebhookEndpoints {
            names: Arc::new(Names {
                postgres: self.on_postgres(),
                type_name: table.type_name,
                subscriptions: quote(table.table),
                id: quote(columns.id),
                caller_subject: quote(columns.caller_subject),
                event_name: quote(columns.event_name),
                filter_json: quote(columns.filter_json),
                callback_url: quote(columns.callback_url),
                secret: quote(columns.secret),
                expires_at: quote(columns.expires_at),
                last_seq: quote(columns.last_seq),
                created_at: quote(columns.created_at),
                updated_at: quote(columns.updated_at),
                endpoint: quote(endpoints.endpoint),
                owner: quote(endpoints.owner),
                description: quote(endpoints.description),
                disabled_at: quote(endpoints.disabled_at),
                disabled_reason: quote(endpoints.disabled_reason),
                previous_secret: quote(endpoints.previous_secret),
                previous_secret_until: quote(endpoints.previous_secret_until),
                subscription_tenant: table.tenant.map(quote),
                log: quote(log.table),
                log_seq: quote(log.columns.seq),
                log_tenant: log.tenant.map(quote),
                deliveries: deliveries.table.clone(),
                delivery_subscription: subscription.column.clone(),
                delivery_event_id: field("eventId")?.column.clone(),
                delivery_event_name: field("eventName")?.column.clone(),
                delivery_payload: field("payloadJson")?.column.clone(),
                delivery_cursor: field("cursor")?.column.clone(),
                deliveries_tenant: deliveries.tenant_scoped,
            }),
            set: self.clone(),
            keys: Arc::clone(keys),
            queue: Arc::new(deliveries.clone()),
            keyed: Arc::new(keyed),
            manage: Vec::new(),
        })
    }
}

impl WebhookEndpoints {
    /// The endpoints that a caller who holds `permission` manages: it lists
    /// everyone's, reads one and its deliveries, disables it and deletes it.
    /// Without one, an endpoint is its owner's alone.
    #[must_use]
    pub fn with_manage_permission(mut self, permission: impl Into<String>) -> Self {
        let permission = permission.into();
        self.manage = if permission.is_empty() {
            Vec::new()
        } else {
            vec![permission]
        };
        self
    }

    fn manages(&self, caller: &WebhookEndpointCaller<'_>) -> bool {
        !self.manage.is_empty() && caller.permits(&self.manage)
    }

    /// The caller as the operations know it: 401 for nobody, and 403 for a
    /// caller no endpoint can belong to.
    fn access<'a>(&self, caller: &WebhookEndpointCaller<'a>) -> Result<Access<'a>, ApiError> {
        let principal = principal_of(caller)?;
        let owns = matches!(
            principal.kind,
            PrincipalKind::User | PrincipalKind::Party | PrincipalKind::Agent
        );
        if principal.subject.is_empty() || !owns {
            return Err(ApiError::forbidden(
                "A webhook endpoint belongs to a user, a party or an agent, and this caller is none",
            ));
        }
        Ok(Access {
            principal,
            caller: caller_of(Some(&principal.subject), caller.service),
            owner: format!("{}:{}", principal.kind, principal.subject),
            manages: self.manages(caller),
        })
    }

    /// The tenant the statements name, the request's (#923): `None` on a
    /// deployment's tables, and 403 where there should be one and is none.
    fn tenant(&self) -> Result<Option<TenantContext>, ApiError> {
        let names = &self.names;
        if names.subscription_tenant.is_none()
            && names.log_tenant.is_none()
            && !names.deliveries_tenant
        {
            return Ok(None);
        }
        crate::tenancy::current_tenant()
            .map(Some)
            .ok_or_else(|| ApiError::forbidden("Tenant context is required"))
    }

    async fn client(&self) -> Result<StoreClient, ApiError> {
        self.set
            .client()
            .await
            .map_err(|err| failed("reach the database", err))
    }

    /// The rows of a read, in the tenant's transaction where row-level
    /// security asks for one. On a SQLite file a transaction would hold the
    /// file's writes.
    async fn read<T: serde::de::DeserializeOwned>(
        &self,
        tenant: Tenant<'_>,
        statement: &Statement,
    ) -> Result<Vec<T>, ApiError> {
        let mut client = self.client().await?;
        let failed = |err| failed("read", err);
        let sql = statement.sql(&self.names);
        let rows = match tenant.filter(|_| self.names.postgres) {
            Some(tenant) => {
                let tx = client.transaction_in_tenant(tenant).await.map_err(failed)?;
                let rows = tx.texts(&sql, &statement.values).await.map_err(failed)?;
                tx.commit().await.map_err(failed)?;
                rows
            }
            None => client
                .db()
                .texts(&sql, &statement.values)
                .await
                .map_err(failed)?,
        };
        parsed(&rows)
    }

    /// A transaction of a write, in the tenant.
    async fn begin<'c>(
        &self,
        client: &'c mut StoreClient,
        tenant: Tenant<'_>,
    ) -> Result<StoreTx<'c>, ApiError> {
        match tenant {
            Some(tenant) => client.transaction_in_tenant(tenant).await,
            None => client.transaction().await,
        }
        .map_err(|err| failed("begin", err))
    }

    async fn execute(&self, tx: &StoreTx<'_>, statement: &Statement) -> Result<u64, ApiError> {
        tx.execute(&statement.sql(&self.names), &statement.values)
            .await
            .map_err(|err| failed("write", err))
    }

    /// The statement that reads the endpoint `id`: no row for an MCP
    /// client's subscription, which is none here.
    fn endpoint_statement(&self, id: uuid::Uuid, tenant: Tenant<'_>) -> Statement {
        let n = &self.names;
        let mut statement = Statement::new(format!(
            "SELECT {} FROM {} WHERE {} = {} AND {}",
            n.endpoint_row(),
            n.subscriptions,
            n.id,
            n.cast(As::Uuid),
            n.endpoint
        ));
        statement
            .text(id.to_string())
            .tenant(n, n.subscription_tenant.as_deref(), tenant);
        statement
    }

    /// The endpoint `endpoint` names, for a caller who may run an operation
    /// for `whom` on it.
    async fn endpoint(
        &self,
        access: &Access<'_>,
        tenant: Tenant<'_>,
        endpoint: &str,
        whom: For,
    ) -> Result<EndpointRow, ApiError> {
        let id = parse_uuid(endpoint).ok_or_else(no_endpoint)?;
        let found = self
            .read(tenant, &self.endpoint_statement(id, tenant))
            .await?;
        allowed(access, found, whom)
    }

    /// [`Self::endpoint`] in the transaction of a write, which holds the row
    /// until it ends.
    async fn held(
        &self,
        tx: &StoreTx<'_>,
        access: &Access<'_>,
        tenant: Tenant<'_>,
        endpoint: &str,
        whom: For,
    ) -> Result<EndpointRow, ApiError> {
        let id = parse_uuid(endpoint).ok_or_else(no_endpoint)?;
        let mut statement = self.endpoint_statement(id, tenant);
        // On a SQLite file the transaction holds the file.
        if self.names.postgres {
            statement.push(" FOR UPDATE");
        }
        allowed(access, self.texts(tx, &statement).await?, whom)
    }

    async fn texts<T: serde::de::DeserializeOwned>(
        &self,
        tx: &StoreTx<'_>,
        statement: &Statement,
    ) -> Result<Vec<T>, ApiError> {
        let rows = tx
            .texts(&statement.sql(&self.names), &statement.values)
            .await
            .map_err(|err| failed("read", err))?;
        parsed(&rows)
    }

    /// Sets `set` of the endpoint `id`, and answers its row after.
    async fn change(
        &self,
        tx: &StoreTx<'_>,
        tenant: Tenant<'_>,
        id: &str,
        set: Vec<(&str, As, SqlValue)>,
    ) -> Result<EndpointRow, ApiError> {
        let n = &self.names;
        let columns: Vec<String> = set
            .iter()
            .map(|(column, to, _)| format!("{column} = {}", n.cast(*to)))
            .collect();
        let mut statement = Statement::new(format!(
            "UPDATE {} SET {} WHERE {} = {}",
            n.subscriptions,
            columns.join(", "),
            n.id,
            n.cast(As::Uuid)
        ));
        for (_, _, value) in set {
            statement.value(value);
        }
        statement
            .text(id)
            .tenant(n, n.subscription_tenant.as_deref(), tenant);
        self.execute(tx, &statement).await?;
        let id = parse_uuid(id).ok_or_else(no_endpoint)?;
        let found = self.texts(tx, &self.endpoint_statement(id, tenant)).await?;
        found.into_iter().next().ok_or_else(no_endpoint)
    }

    /// The newest `seq` of the log, the tenant's on a tenant's; 0 for an
    /// empty one.
    async fn newest(&self, tx: &StoreTx<'_>, tenant: Tenant<'_>) -> Result<i64, ApiError> {
        let n = &self.names;
        // Text, which is what a StoreTx reads.
        let mut statement = Statement::new(format!(
            "SELECT CAST(COALESCE(MAX({}), 0) AS TEXT) FROM {} WHERE 1 = 1",
            n.log_seq, n.log
        ));
        statement.tenant(n, n.log_tenant.as_deref(), tenant);
        let found: Vec<i64> = self.texts(tx, &statement).await?;
        Ok(found.first().copied().unwrap_or_default())
    }

    fn cell<'a>(&self, field: &'a str, row: &'a str) -> FieldCell<'a> {
        FieldCell {
            table: self.names.type_name,
            field,
            row,
        }
    }

    fn seal(&self, field: &str, row: &str, secret: &str) -> Result<String, ApiError> {
        self.keys
            .seal(self.cell(field, row), secret)
            .map_err(|err| failed("seal the signing secret", err))
    }

    fn check_url(&self, url: &str) -> Result<(), ApiError> {
        self.set.target_policy().check_url(url).map_err(|refusal| {
            refused(
                ["url".to_owned()],
                refusal.reason.as_str(),
                &refusal.message,
            )
        })
    }

    /// The events with the `webhook` mode the caller may see, by the checks
    /// `events/list` makes.
    fn events<'s>(
        &'s self,
        caller: &'s WebhookEndpointCaller<'_>,
        access: &'s Access<'_>,
    ) -> impl Iterator<Item = &'s EventDefinition> + 's {
        self.set.definitions().filter(move |def| {
            def.delivery_modes
                .iter()
                .any(|mode| mode == EVENT_DELIVERY_WEBHOOK)
                && caller.permits(&def.required_permissions)
                && self.set.offers(&access.caller, def)
        })
    }

    fn view(&self, row: EndpointRow, access: &Access<'_>) -> WebhookEndpoint {
        let mine = row.owned_by(access);
        let signs_until = row
            .previous_secret_until
            .filter(|until| time_of(until) > self.set.now_ms());
        WebhookEndpoint {
            id: wire_id(&row.id),
            event: row.event,
            url: if mine { row.url } else { origin_of(&row.url) },
            filter: row
                .filter
                .filter(|filter| !filter.is_empty())
                .map(Value::Object),
            description: row.description,
            owner: row.owner.unwrap_or_default(),
            mine,
            status: if row.disabled_at.is_some() {
                WebhookEndpointStatus::Disabled
            } else {
                WebhookEndpointStatus::Active
            },
            disabled_at: row.disabled_at.as_deref().map(instant),
            disabled_reason: row.disabled_reason,
            previous_secret_until: signs_until.as_deref().map(instant),
            created_at: instant(&row.created_at),
            updated_at: instant(&row.updated_at),
        }
    }

    fn delivery_statement(
        &self,
        endpoint: &str,
        delivery: uuid::Uuid,
        tenant: Tenant<'_>,
        payload: bool,
    ) -> Statement {
        let n = &self.names;
        let mut statement = Statement::new(format!(
            "SELECT {} FROM {} WHERE id = {uuid} AND {} = {uuid}",
            n.delivery_row(payload),
            n.deliveries,
            n.delivery_subscription,
            uuid = n.cast(As::Uuid),
        ));
        statement
            .text(delivery.to_string())
            .text(endpoint)
            .tenant(n, self.queue_tenant(), tenant);
        statement
    }

    fn queue_tenant(&self) -> Option<&'static str> {
        self.names.deliveries_tenant.then_some(QUEUE_TENANT)
    }

    /// The delivery of `endpoint` that `delivery` names, in a write's
    /// transaction.
    async fn sent(
        &self,
        tx: &StoreTx<'_>,
        tenant: Tenant<'_>,
        endpoint: &str,
        delivery: uuid::Uuid,
    ) -> Result<DeliveryRow, ApiError> {
        let statement = self.delivery_statement(endpoint, delivery, tenant, false);
        let found = self.texts(tx, &statement).await?;
        found.into_iter().next().ok_or_else(no_delivery)
    }

    /// Makes a dead delivery due now with no attempts, as `stack queue
    /// retry` does: whether it was dead still.
    async fn retried(
        &self,
        tx: &StoreTx<'_>,
        tenant: Tenant<'_>,
        delivery: uuid::Uuid,
    ) -> Result<bool, ApiError> {
        let n = &self.names;
        let mut statement = Statement::new(format!(
            "UPDATE {} SET state = 'ready', attempts = 0, due_at = {now}, claim_token = NULL, \
             claim_expires_at = NULL, updated_at = {now} WHERE id = {} AND state = 'dead'",
            n.deliveries,
            n.cast(As::Uuid),
            now = n.now(),
        ));
        statement
            .text(delivery.to_string())
            .tenant(n, self.queue_tenant(), tenant);
        Ok(self.execute(tx, &statement).await? > 0)
    }

    /// Copies a delivered delivery as a new one, in the database, so the
    /// body is the one that was recorded: the copy's id.
    async fn copied(
        &self,
        tx: &StoreTx<'_>,
        tenant: Tenant<'_>,
        delivery: uuid::Uuid,
    ) -> Result<uuid::Uuid, ApiError> {
        let n = &self.names;
        let copy = uuid::Uuid::new_v4();
        let mut columns = vec![
            n.delivery_subscription.as_str(),
            &n.delivery_event_id,
            &n.delivery_event_name,
            &n.delivery_payload,
            &n.delivery_cursor,
        ];
        columns.extend(self.queue_tenant());
        let columns = columns.join(", ");
        let mut statement = Statement::new(format!(
            "INSERT INTO {t} (id, {columns}) SELECT {uuid}, {columns} FROM {t} WHERE id = {uuid}",
            t = n.deliveries,
            uuid = n.cast(As::Uuid),
        ));
        statement
            .text(copy.to_string())
            .text(delivery.to_string())
            .tenant(n, self.queue_tenant(), tenant);
        self.execute(tx, &statement).await?;
        Ok(copy)
    }

    /// Tells the queue's workers of a message put on it by a statement that
    /// is no enqueue (D145).
    fn wake(&self) {
        #[cfg(feature = "postgres")]
        crate::wake::enqueued(
            &crate::wake::key(self.queue.database.as_deref(), &self.queue.name),
            Duration::ZERO,
        );
        #[cfg(not(feature = "postgres"))]
        let _ = &self.queue;
    }
}

async fn commit(tx: StoreTx<'_>) -> Result<(), ApiError> {
    tx.commit().await.map_err(|err| failed("commit", err))
}

fn principal_of<'a>(caller: &WebhookEndpointCaller<'a>) -> Result<&'a Principal, ApiError> {
    caller
        .principal
        .ok_or_else(|| ApiError::unauthorized("Authentication required"))
}

/// The one endpoint `found` holds: 404 for a caller who may not hear of it,
/// in the words of one that does not exist, and 403 for a manager's call of
/// an operation that uses it.
fn allowed(
    access: &Access<'_>,
    found: Vec<EndpointRow>,
    whom: For,
) -> Result<EndpointRow, ApiError> {
    let row = found.into_iter().next().ok_or_else(no_endpoint)?;
    if row.owned_by(access) {
        return Ok(row);
    }
    match whom {
        _ if !access.manages => Err(no_endpoint()),
        For::Owner => Err(insufficient()),
        For::Manager => Ok(row),
    }
}

/// 409 for an endpoint that is disabled, to which nothing is sent.
fn active(row: &EndpointRow) -> Result<(), ApiError> {
    if row.disabled_at.is_some() {
        return Err(ApiError::conflict("The webhook endpoint is disabled"));
    }
    Ok(())
}

fn parsed<T: serde::de::DeserializeOwned>(rows: &[String]) -> Result<Vec<T>, ApiError> {
    rows.iter()
        .map(|row| serde_json::from_str(row).map_err(|err| failed("read a row", err)))
        .collect()
}

fn text(value: impl Into<String>) -> SqlValue {
    SqlValue::Text(Some(value.into()))
}

/// An empty description is none.
fn described(description: Option<String>) -> SqlValue {
    SqlValue::Text(description.filter(|text| !text.is_empty()))
}

#[async_trait]
impl WebhookEndpointHandler for WebhookEndpoints {
    async fn list_webhook_events(
        &self,
        caller: &WebhookEndpointCaller<'_>,
    ) -> Result<Vec<WebhookEvent>, ApiError> {
        let access = self.access(caller)?;
        let events = self.events(caller, &access);
        Ok(events
            .map(|def| WebhookEvent {
                name: def.name.clone(),
                description: def.description.clone().filter(|text| !text.is_empty()),
                filter_schema: (!filter_keys(Some(def)).is_empty())
                    .then(|| def.input_schema.clone()),
                payload_schema: def.payload_schema.clone(),
            })
            .collect())
    }

    async fn create_webhook_endpoint(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        input: CreateWebhookEndpointInput,
    ) -> Result<WebhookEndpointSecret, ApiError> {
        let access = self.access(caller)?;
        let tenant = self.tenant()?;
        let tenant = tenant.as_ref();
        // The same words for an event the caller may not see as for none.
        let definition = self
            .events(caller, &access)
            .find(|def| def.name == input.event)
            .ok_or_else(|| {
                refused(
                    ["event".to_owned()],
                    "reference",
                    "names no event the caller may receive",
                )
            })?;
        self.check_url(&input.url)?;
        let filter = filter_of(input.filter, Some(definition))?;
        let secret = secret_of(input.secret)?;
        let id = uuid::Uuid::new_v4();
        let row = id.to_string();
        let sealed = self.seal("secret", &row, &secret)?;
        let now = rfc3339_ms(self.set.now_ms());
        let mut client = self.client().await?;
        let tx = self.begin(&mut client, tenant).await?;
        let newest = self.newest(&tx, tenant).await?;
        let n = &self.names;
        let mut values = vec![
            (&n.id, As::Uuid, text(&row)),
            (&n.caller_subject, As::Plain, text(access.recorded())),
            (&n.event_name, As::Plain, text(&definition.name)),
            (&n.filter_json, As::Json, text(canonical_object(&filter))),
            (&n.callback_url, As::Plain, text(input.url)),
            (&n.secret, As::Plain, text(sealed)),
            (&n.expires_at, As::Time, text(NO_END)),
            (&n.last_seq, As::Plain, SqlValue::Int(Some(newest))),
            (&n.created_at, As::Time, text(&now)),
            (&n.updated_at, As::Time, text(&now)),
            (&n.owner, As::Plain, text(&access.owner)),
            (&n.description, As::Plain, described(input.description)),
        ];
        if let (Some(column), Some(tenant)) = (&n.subscription_tenant, tenant) {
            values.push((column, As::Uuid, text(tenant.tenant_id())));
        }
        let columns: Vec<&str> = values
            .iter()
            .map(|(column, _, _)| column.as_str())
            .collect();
        let casts: Vec<&str> = values.iter().map(|(_, to, _)| n.cast(*to)).collect();
        let mut statement = Statement::new(format!(
            "INSERT INTO {} ({}, {}) VALUES ({}, {})",
            n.subscriptions,
            columns.join(", "),
            n.endpoint,
            casts.join(", "),
            if n.postgres { "true" } else { "1" },
        ));
        for (_, _, value) in values {
            statement.value(value);
        }
        self.execute(&tx, &statement).await?;
        let made = self
            .texts(&tx, &self.endpoint_statement(id, tenant))
            .await?;
        let made = allowed(&access, made, For::Owner)?;
        commit(tx).await?;
        Ok(WebhookEndpointSecret {
            endpoint: self.view(made, &access),
            secret,
        })
    }

    async fn list_webhook_endpoints(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        all: bool,
        page: PageRequest,
    ) -> Result<Page<WebhookEndpoint>, ApiError> {
        principal_of(caller)?;
        if all && !self.manages(caller) {
            return Err(insufficient());
        }
        let access = self.access(caller)?;
        let tenant = self.tenant()?;
        let tenant = tenant.as_ref();
        let n = &self.names;
        let mut statement = Statement::new(format!(
            "SELECT {} FROM {} WHERE {}",
            n.endpoint_row(),
            n.subscriptions,
            n.endpoint
        ));
        if !all {
            statement
                .push(&format!(" AND {} = ?", n.owner))
                .text(&access.owner);
        }
        statement
            .tenant(n, n.subscription_tenant.as_deref(), tenant)
            .page(n, (&n.created_at, &n.id), &page)?;
        let rows: Vec<EndpointRow> = self.read(tenant, &statement).await?;
        let page = Page::from_rows(rows, limit_of(&page), |row| {
            (row.created_at.clone(), row.id.clone())
        })?;
        Ok(page.map(|row| self.view(row, &access)))
    }

    async fn get_webhook_endpoint(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
    ) -> Result<WebhookEndpoint, ApiError> {
        let access = self.access(caller)?;
        let tenant = self.tenant()?;
        let row = self
            .endpoint(&access, tenant.as_ref(), endpoint, For::Manager)
            .await?;
        Ok(self.view(row, &access))
    }

    async fn update_webhook_endpoint(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
        input: UpdateWebhookEndpointInput,
    ) -> Result<WebhookEndpoint, ApiError> {
        let access = self.access(caller)?;
        let tenant = self.tenant()?;
        let tenant = tenant.as_ref();
        let mut client = self.client().await?;
        let tx = self.begin(&mut client, tenant).await?;
        let row = self
            .held(&tx, &access, tenant, endpoint, For::Owner)
            .await?;
        let n = &self.names;
        // The owner calls, so what the endpoint may read is what its caller
        // may now.
        let mut set = vec![
            (
                n.caller_subject.as_str(),
                As::Plain,
                text(access.recorded()),
            ),
            (
                n.updated_at.as_str(),
                As::Time,
                text(rfc3339_ms(self.set.now_ms())),
            ),
        ];
        if let Some(url) = input.url {
            let url =
                url.ok_or_else(|| refused(["url".to_owned()], "required", "required field"))?;
            self.check_url(&url)?;
            set.push((&n.callback_url, As::Plain, text(url)));
        }
        if let Some(filter) = input.filter {
            // An event the API serves no more takes no filter.
            let filter = filter_of(filter, self.set.definition(&row.event))?;
            set.push((&n.filter_json, As::Json, text(canonical_object(&filter))));
        }
        if let Some(description) = input.description {
            set.push((&n.description, As::Plain, described(description)));
        }
        let row = self.change(&tx, tenant, &row.id, set).await?;
        commit(tx).await?;
        Ok(self.view(row, &access))
    }

    async fn delete_webhook_endpoint(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
    ) -> Result<bool, ApiError> {
        let access = self.access(caller)?;
        let tenant = self.tenant()?;
        let tenant = tenant.as_ref();
        let mut client = self.client().await?;
        let tx = self.begin(&mut client, tenant).await?;
        let row = self
            .held(&tx, &access, tenant, endpoint, For::Manager)
            .await?;
        let n = &self.names;
        let mut statement = Statement::new(format!(
            "DELETE FROM {} WHERE {} = {}",
            n.subscriptions,
            n.id,
            n.cast(As::Uuid)
        ));
        statement
            .text(row.id)
            .tenant(n, n.subscription_tenant.as_deref(), tenant);
        let deleted = self.execute(&tx, &statement).await?;
        commit(tx).await?;
        Ok(deleted == 1)
    }

    async fn rotate_webhook_endpoint_secret(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
        input: RotateWebhookEndpointSecretInput,
    ) -> Result<WebhookEndpointSecret, ApiError> {
        let access = self.access(caller)?;
        let tenant = self.tenant()?;
        let tenant = tenant.as_ref();
        let mut client = self.client().await?;
        let tx = self.begin(&mut client, tenant).await?;
        let row = self
            .held(&tx, &access, tenant, endpoint, For::Owner)
            .await?;
        let secret = secret_of(input.secret)?;
        let overlap = input
            .overlap_seconds
            .map_or(DEFAULT_WEBHOOK_SECRET_OVERLAP_SECONDS, |seconds| {
                u64::try_from(seconds).unwrap_or_default()
            })
            .min(MAX_WEBHOOK_SECRET_OVERLAP_SECONDS);
        let n = &self.names;
        let now = self.set.now_ms();
        // One secret signs besides the new one: the one it follows.
        let (previous, until) = if overlap == 0 {
            (None, None)
        } else {
            let replaced = self.secret(&tx, tenant, &row.id).await?;
            (
                Some(self.seal("previousSecret", &row.id, &replaced)?),
                Some(rfc3339_ms(now + overlap * 1000)),
            )
        };
        let set = vec![
            (
                n.secret.as_str(),
                As::Plain,
                text(self.seal("secret", &row.id, &secret)?),
            ),
            (&n.previous_secret, As::Plain, SqlValue::Text(previous)),
            (&n.previous_secret_until, As::Time, SqlValue::Text(until)),
            (&n.updated_at, As::Time, text(rfc3339_ms(now))),
        ];
        let row = self.change(&tx, tenant, &row.id, set).await?;
        commit(tx).await?;
        Ok(WebhookEndpointSecret {
            endpoint: self.view(row, &access),
            secret,
        })
    }

    async fn enable_webhook_endpoint(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
    ) -> Result<WebhookEndpoint, ApiError> {
        let access = self.access(caller)?;
        let tenant = self.tenant()?;
        let tenant = tenant.as_ref();
        let mut client = self.client().await?;
        let tx = self.begin(&mut client, tenant).await?;
        let row = self
            .held(&tx, &access, tenant, endpoint, For::Owner)
            .await?;
        let n = &self.names;
        let mut set = vec![(
            n.caller_subject.as_str(),
            As::Plain,
            text(access.recorded()),
        )];
        if row.disabled_at.is_some() {
            // From the log's newest on: what happened while it was disabled
            // is not sent, and the deliveries that died before count no
            // more.
            let newest = self.newest(&tx, tenant).await?;
            set.extend([
                (n.disabled_at.as_str(), As::Time, SqlValue::Text(None)),
                (&n.disabled_reason, As::Plain, SqlValue::Text(None)),
                (&n.expires_at, As::Time, text(NO_END)),
                (&n.last_seq, As::Plain, SqlValue::Int(Some(newest))),
                (&n.updated_at, As::Time, text(rfc3339_ms(self.set.now_ms()))),
            ]);
        }
        let row = self.change(&tx, tenant, &row.id, set).await?;
        commit(tx).await?;
        Ok(self.view(row, &access))
    }

    async fn disable_webhook_endpoint(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
    ) -> Result<WebhookEndpoint, ApiError> {
        let access = self.access(caller)?;
        let tenant = self.tenant()?;
        let tenant = tenant.as_ref();
        let mut client = self.client().await?;
        let tx = self.begin(&mut client, tenant).await?;
        let mut row = self
            .held(&tx, &access, tenant, endpoint, For::Manager)
            .await?;
        // One that is disabled keeps when it was, and by whom.
        if row.disabled_at.is_none() {
            let reason = if row.owned_by(&access) {
                WebhookEndpointDisabledReason::Owner
            } else {
                WebhookEndpointDisabledReason::Manager
            };
            let n = &self.names;
            let now = rfc3339_ms(self.set.now_ms());
            let set = vec![
                (n.disabled_at.as_str(), As::Time, text(&now)),
                (&n.disabled_reason, As::Plain, text(reason.as_str())),
                (&n.expires_at, As::Time, text(&now)),
                (&n.updated_at, As::Time, text(&now)),
            ];
            row = self.change(&tx, tenant, &row.id, set).await?;
        }
        commit(tx).await?;
        Ok(self.view(row, &access))
    }

    async fn test_webhook_endpoint(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
    ) -> Result<WebhookDelivery, ApiError> {
        let access = self.access(caller)?;
        let tenant = self.tenant()?;
        let tenant = tenant.as_ref();
        let mut client = self.client().await?;
        let tx = self.begin(&mut client, tenant).await?;
        let row = self
            .held(&tx, &access, tenant, endpoint, For::Owner)
            .await?;
        active(&row)?;
        let event_id = uuid::Uuid::new_v4().to_string();
        let endpoint_id = parse_uuid(&row.id).ok_or_else(no_endpoint)?;
        let body = WebhookBody {
            subscription_id: format!("sub_{}", endpoint_id.simple()),
            occurrence: EventOccurrence {
                event_id: event_id.clone(),
                name: WEBHOOK_TEST_EVENT.to_owned(),
                timestamp: rfc3339_ms(self.set.now_ms()),
                data: json!({}),
                cursor: "0".to_owned(),
                truncated: false,
            },
        };
        let id = uuid::Uuid::new_v4();
        let message = Keyed {
            id: &id.to_string(),
            message: McpEventDelivery {
                subscription_id: row.id.clone(),
                event_id,
                event_name: WEBHOOK_TEST_EVENT.to_owned(),
                payload_json: serde_json::to_value(&body)
                    .map_err(|err| failed("write a test", err))?,
                cursor: body.occurrence.cursor.clone(),
            },
        };
        tx.db()
            .enqueue(&self.keyed, &message, Duration::ZERO)
            .await
            .map_err(|err| failed("enqueue a test", err))?;
        let sent = self.sent(&tx, tenant, &row.id, id).await?;
        commit(tx).await?;
        sent.view()
    }

    async fn list_webhook_deliveries(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
        state: Option<WebhookDeliveryState>,
        page: PageRequest,
    ) -> Result<Page<WebhookDelivery>, ApiError> {
        let access = self.access(caller)?;
        let tenant = self.tenant()?;
        let tenant = tenant.as_ref();
        let row = self
            .endpoint(&access, tenant, endpoint, For::Manager)
            .await?;
        let n = &self.names;
        let mut statement = Statement::new(format!(
            "SELECT {} FROM {} WHERE {} = {}",
            n.delivery_row(false),
            n.deliveries,
            n.delivery_subscription,
            n.cast(As::Uuid)
        ));
        statement.text(row.id);
        if let Some(state) = state {
            statement.push(" AND state = ?").text(state.queue_state());
        }
        statement
            .tenant(n, self.queue_tenant(), tenant)
            .page(n, ("created_at", "id"), &page)?;
        let rows: Vec<DeliveryRow> = self.read(tenant, &statement).await?;
        let page = Page::from_rows(rows, limit_of(&page), |row| {
            (row.created_at.clone(), row.id.clone())
        })?;
        Ok(Page {
            items: page
                .items
                .into_iter()
                .map(DeliveryRow::view)
                .collect::<Result<_, _>>()?,
            next: page.next,
        })
    }

    async fn get_webhook_delivery(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
        delivery: &str,
    ) -> Result<WebhookDelivery, ApiError> {
        let access = self.access(caller)?;
        let tenant = self.tenant()?;
        let tenant = tenant.as_ref();
        let row = self
            .endpoint(&access, tenant, endpoint, For::Manager)
            .await?;
        let id = parse_uuid(delivery).ok_or_else(no_delivery)?;
        // What a manager may not read is not read for one.
        let statement = self.delivery_statement(&row.id, id, tenant, row.owned_by(&access));
        let found: Vec<DeliveryRow> = self.read(tenant, &statement).await?;
        found.into_iter().next().ok_or_else(no_delivery)?.view()
    }

    async fn redeliver_webhook_delivery(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
        delivery: &str,
    ) -> Result<WebhookDelivery, ApiError> {
        let access = self.access(caller)?;
        let tenant = self.tenant()?;
        let tenant = tenant.as_ref();
        let mut client = self.client().await?;
        let tx = self.begin(&mut client, tenant).await?;
        let row = self
            .held(&tx, &access, tenant, endpoint, For::Owner)
            .await?;
        let id = parse_uuid(delivery).ok_or_else(no_delivery)?;
        let sent = self.sent(&tx, tenant, &row.id, id).await?;
        active(&row)?;
        let answers = match sent.state()? {
            WebhookDeliveryState::Dead if self.retried(&tx, tenant, id).await? => id,
            WebhookDeliveryState::Delivered => self.copied(&tx, tenant, id).await?,
            WebhookDeliveryState::Sending => {
                return Err(ApiError::conflict("The delivery is being sent"))
            }
            // Dead a moment ago, and made due by somebody else since.
            WebhookDeliveryState::Waiting | WebhookDeliveryState::Dead => {
                return Err(ApiError::conflict("The delivery is waiting to be sent"))
            }
        };
        let again = self.sent(&tx, tenant, &row.id, answers).await?;
        commit(tx).await?;
        self.wake();
        again.view()
    }
}

impl WebhookEndpoints {
    /// The endpoint's secret as it was given, in a rotation's transaction.
    async fn secret(
        &self,
        tx: &StoreTx<'_>,
        tenant: Tenant<'_>,
        id: &str,
    ) -> Result<String, ApiError> {
        let n = &self.names;
        let mut statement = Statement::new(format!(
            "SELECT {} FROM {} WHERE {} = {}",
            n.secret,
            n.subscriptions,
            n.id,
            n.cast(As::Uuid)
        ));
        statement
            .text(id)
            .tenant(n, n.subscription_tenant.as_deref(), tenant);
        let sealed = tx
            .texts(&statement.sql(n), &statement.values)
            .await
            .map_err(|err| failed("read", err))?;
        let sealed = sealed.first().ok_or_else(no_endpoint)?;
        self.keys
            .open(self.cell("secret", id), sealed)
            .map_err(|err| failed("open the signing secret", err))
    }
}

#[cfg(test)]
mod tests {
    use super::{instant, is_position, origin_of};

    #[test]
    fn an_origin_is_the_scheme_the_host_and_the_port_alone() {
        for (url, origin) in [
            (
                "https://Hooks.Example.com:8443/tickets?team=7#x",
                "https://hooks.example.com:8443",
            ),
            (
                "https://hooks.example.com:443/t",
                "https://hooks.example.com",
            ),
            ("HTTP://localhost:80", "http://localhost"),
            (
                "https://hooks.example.com?token=7d21",
                "https://hooks.example.com",
            ),
            ("https://[2001:db8::1]:8443/x", "https://[2001:db8::1]:8443"),
            (
                "https://a:b@hooks.example.com/x",
                "https://hooks.example.com",
            ),
            ("no url with a token", ""),
        ] {
            assert_eq!(origin_of(url), origin, "{url}");
        }
    }

    #[test]
    fn a_position_is_a_real_time_and_an_id() {
        let id = "018f0000-0000-7000-8000-0000000000a1";
        assert!(is_position("2026-08-01T09:12:00.000001Z", id));
        assert!(is_position("2026-08-01T09:12:00.000Z", id));
        for (at, id) in [
            ("2026-02-30T09:12:00Z", id),
            ("2026-08-01T09:12:00+02:00", id),
            ("yesterday", id),
            ("2026-08-01T09:12:00Z", "2wLIRxqmq3AUo6vl2OW5h"),
        ] {
            assert!(!is_position(at, id), "{at} {id}");
        }
    }

    #[test]
    fn an_instant_keeps_the_microseconds_it_has() {
        assert_eq!(
            instant("2026-08-01T09:12:00.120000Z"),
            "2026-08-01T09:12:00.120Z"
        );
        assert_eq!(
            instant("2026-08-01T09:12:00.000001Z"),
            "2026-08-01T09:12:00.000001Z"
        );
        assert_eq!(
            instant("2026-08-01T09:12:00.000Z"),
            "2026-08-01T09:12:00.000Z"
        );
    }
}
