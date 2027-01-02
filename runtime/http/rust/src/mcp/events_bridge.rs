//! The bridge of a database's `@event` into the MCP event log (#1106), Go's
//! `EventBridge`: an MCP event an `@mcpEvents(Table)` set declares with
//! `@mcpEvent({ event })` is an occurrence of the table's `@event` of that
//! kind. The notifier routes every event a write raises from its dispatch
//! queue, the outbox the write enqueued it on in its own transaction, and in
//! the route's transaction hands it to [`McpEventBridge`]
//! ([`crate::orm::notify::Notifier::with_routed_events`]). The bridge reads
//! the event's row as the system, projects it into each MCP event's data,
//! and appends an occurrence of each to the log whose subject is the row, so
//! a reader sees it only while it reads the row
//! ([`NotifierSubjectAuthorizer`]). A route that runs again, after a
//! failure, appends nothing twice: each occurrence's event id is named by
//! the event's id and the MCP event's name
//! (`event_row_id(id + "/" + name)`). On Postgres the append notifies every
//! replica's streams; on SQLite the route's commit wakes them.
//!
//! An event that offers webhook delivery fans out in the same transaction:
//! each subscription to it that has not expired, whose subscriber may see
//! the event and reads its row, and whose filter the data matches, gets a
//! delivery on `@queue() @mcpEvents("deliveries")`, whose payload is the
//! [`WebhookBody`] the deliveries worker POSTs
//! ([`super::McpWebhookDeliveries`]). A subscriber's permissions are those
//! it subscribed with, narrowed to the roles a user holds now where the
//! database holds them.
//!
//! An `@subscribable({ mode: "delta", mcpEvent })` row change is not
//! bridged: its occurrence needs a durable id and a payload per caller,
//! which are undecided.

use std::collections::{HashMap, HashSet};
use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};

use super::events::{
    event_row_id, EventDefinition, EventOccurrence, EventSubscriber, WebhookBody,
    EVENT_DELIVERY_WEBHOOK,
};
use super::events_sql::{
    current_tenant_id, EventSubjectAuthorizer, LogRow, SqlEventSet, Statements,
};
use super::tasks::rfc3339_ms;
use super::tasks_sql::narrow_task_permissions;
use crate::orm::notify::{Notifier, RecipientRef, RoutedEvent, RoutedEvents, RoutedHost};
use crate::orm::store::{Db, PoolTransaction};
use crate::orm::Values;
use crate::queue::QueueDefinition;
use crate::BoxError;

/// How a bridged event's row becomes an occurrence's data: the row as the
/// system reads it, by its fields' names, to the event's payload.
pub type EventProjection = Arc<dyn Fn(&Values) -> Result<Value, BoxError> + Send + Sync>;

/// A database `@event` an MCP event bridges: the MCP event's name, the
/// event's table (its type's name) and kind, and the projection of the
/// table's row into the MCP event's data, the row itself unless set, with
/// the secret fields `mask` names cleared.
#[derive(Clone)]
pub struct EventSource {
    pub name: String,
    pub table: String,
    pub kind: String,
    pub project: Option<EventProjection>,
    pub mask: Option<Arc<SecretMask>>,
}

impl std::fmt::Debug for EventSource {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("EventSource")
            .field("name", &self.name)
            .field("table", &self.table)
            .field("kind", &self.kind)
            .finish_non_exhaustive()
    }
}

impl EventSource {
    /// The MCP event `name` of the `@event` `kind` of `table`.
    pub fn new(name: impl Into<String>, table: impl Into<String>, kind: impl Into<String>) -> Self {
        Self {
            name: name.into(),
            table: table.into(),
            kind: kind.into(),
            project: None,
            mask: None,
        }
    }

    /// The source whose data has the secret fields `mask` names cleared,
    /// as the view's mask helper clears them in Go (`MaskSecrets`) and
    /// TypeScript (`maskSecrets<View>`): a bridged occurrence carries no
    /// `Secret<T>` or `Encrypted<T>` value into the log or a webhook.
    #[must_use]
    pub fn masking(mut self, mask: SecretMask) -> Self {
        self.mask = Some(Arc::new(mask));
        self
    }

    /// The occurrence's data of `row`: projected, then masked.
    fn data_of(&self, row: &Values) -> Result<Value, BoxError> {
        let mut data = match &self.project {
            Some(project) => project(row)?,
            None => Value::Object(row.clone()),
        };
        if let Some(mask) = &self.mask {
            mask.apply(&mut data);
        }
        Ok(data)
    }

    /// The source whose row is projected into its data as the view `V`
    /// reads and writes it: the row's fields `V` declares, by their names.
    #[must_use]
    pub fn viewed_as<V>(self) -> Self
    where
        V: serde::de::DeserializeOwned + Serialize + 'static,
    {
        self.projected(Arc::new(|row: &Values| {
            let view: V = serde_json::from_value(Value::Object(row.clone()))?;
            Ok(serde_json::to_value(view)?)
        }))
    }

    /// The source whose row is projected into its data by `project`.
    #[must_use]
    pub fn projected(mut self, project: EventProjection) -> Self {
        self.project = Some(project);
        self
    }
}

/// The secret fields of a view, by their JSON names, and of the generated
/// types its fields hold (#1106). Its JSON, which a generated crate writes,
/// maps each field to `{"clear": value}`, the value a secret field is
/// cleared to, or to `{"nested": {"mask": {...}, "map": bool}}`, the mask
/// of the type the field holds (in a list, a list of lists, or a map's
/// values when `map`).
#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(transparent)]
pub struct SecretMask(std::collections::BTreeMap<String, SecretRule>);

/// What a [`SecretMask`] does to one field.
#[derive(Clone, Debug, PartialEq, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum SecretRule {
    /// The field is secret: its value becomes this one, `null` for an
    /// optional field, `[]` for a list, or the zero of its type.
    Clear(Value),
    /// The field holds a generated type with secret fields of its own.
    Nested {
        mask: SecretMask,
        #[serde(default)]
        map: bool,
    },
}

impl SecretMask {
    /// The mask its JSON describes.
    pub fn parse(json: &str) -> Result<Self, BoxError> {
        serde_json::from_str(json).map_err(|err| format!("mcp: a secret mask: {err}").into())
    }

    /// Clears the secret fields of `value`, an object of the masked type.
    pub fn apply(&self, value: &mut Value) {
        let Value::Object(fields) = value else {
            return;
        };
        for (name, rule) in &self.0 {
            match rule {
                SecretRule::Clear(cleared) => {
                    fields.insert(name.clone(), cleared.clone());
                }
                SecretRule::Nested { mask, map } => {
                    if let Some(held) = fields.get_mut(name) {
                        mask.apply_held(held, *map);
                    }
                }
            }
        }
    }

    /// Masks what a field holds: an object of the type, a list of them at
    /// any depth, or, when `map`, a map's values.
    fn apply_held(&self, held: &mut Value, map: bool) {
        match held {
            Value::Array(items) => {
                for item in items {
                    self.apply_held(item, map);
                }
            }
            Value::Object(entries) if map => {
                for item in entries.values_mut() {
                    self.apply_held(item, false);
                }
            }
            Value::Object(_) => self.apply(held),
            _ => {}
        }
    }
}

/// A message of `@queue() @mcpEvents("deliveries")`: the subscription it is
/// delivered to, the occurrence's event id and name, the body a delivery
/// POSTs ([`WebhookBody`]) and its cursor, the occurrence's `seq`.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct McpEventDelivery {
    pub subscription_id: String,
    pub event_id: String,
    pub event_name: String,
    pub payload_json: Value,
    pub cursor: String,
}

/// The bridge of a database's `@event` into its MCP event log, which the
/// notifier runs in each route's transaction. Build it from the event set
/// ([`SqlEventSet::bridge`]), whose log, retention, definitions and
/// subscriptions it writes and reads.
#[derive(Clone)]
pub struct McpEventBridge {
    set: SqlEventSet,
    sql: Arc<Statements>,
    sources: Arc<HashMap<(String, String), Vec<EventSource>>>,
    requires_auth: Arc<HashSet<String>>,
    deliveries: Option<QueueDefinition>,
}

impl std::fmt::Debug for McpEventBridge {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("McpEventBridge")
            .field("sources", &self.sources)
            .finish_non_exhaustive()
    }
}

impl SqlEventSet {
    /// The bridge of the database's `@event` into this set's log (#1106),
    /// with no source yet.
    pub fn bridge(&self) -> McpEventBridge {
        McpEventBridge {
            set: self.clone(),
            sql: self.statements(),
            sources: Arc::new(HashMap::new()),
            requires_auth: Arc::new(HashSet::new()),
            deliveries: None,
        }
    }
}

impl McpEventBridge {
    /// The bridge with `source`, whose MCP event the set must define.
    pub fn with_source(mut self, source: EventSource) -> Result<Self, BoxError> {
        if self.set.definition(&source.name).is_none() {
            return Err(format!(
                "mcp: the event bridge's source {} names no event",
                source.name
            )
            .into());
        }
        let mut sources = (*self.sources).clone();
        sources
            .entry((source.table.clone(), source.kind.clone()))
            .or_default()
            .push(source);
        self.sources = Arc::new(sources);
        Ok(self)
    }

    /// The bridge whose events named in `names` reach only an authenticated
    /// subscriber, as their routes do; an event that requires a permission
    /// does anyway.
    #[must_use]
    pub fn requiring_auth<'a>(mut self, names: impl IntoIterator<Item = &'a str>) -> Self {
        let mut requires = (*self.requires_auth).clone();
        requires.extend(names.into_iter().map(str::to_owned));
        self.requires_auth = Arc::new(requires);
        self
    }

    /// The bridge that fans an event offering webhooks out to its
    /// subscriptions, a delivery each on `deliveries`, the descriptor of
    /// `@queue() @mcpEvents("deliveries")`. Without it, or without the
    /// set's subscriptions, nothing fans out.
    #[must_use]
    pub fn with_deliveries(mut self, deliveries: QueueDefinition) -> Self {
        self.deliveries = Some(deliveries);
        self
    }

    /// Whether the bridge takes events of `kind` on `table`.
    pub fn bridges(&self, table: &str, kind: &str) -> bool {
        self.sources
            .contains_key(&(table.to_owned(), kind.to_owned()))
    }

    /// Whether `subscriber` may see `def`'s event: the permissions it
    /// subscribed with, narrowed to those a user holds now where the
    /// database says, cover one the event requires.
    async fn permits(
        &self,
        audience: &impl Audience,
        def: &EventDefinition,
        subscriber: &EventSubscriber,
    ) -> Result<bool, BoxError> {
        let required = &def.required_permissions;
        let requires_auth = !required.is_empty() || self.requires_auth.contains(&def.name);
        if requires_auth && subscriber.subject.is_empty() {
            return Ok(false);
        }
        if required.is_empty() {
            return Ok(true);
        }
        let mut held = subscriber.permissions.clone();
        if subscriber.kind.is_empty() || subscriber.kind == "user" {
            let user = RecipientRef::user(subscriber.subject.as_str());
            if let Some(current) = audience.current_permissions(&user).await? {
                held = narrow_task_permissions(&held, &current);
            }
        }
        Ok(crate::auth::has_any_permission(&held, required))
    }

    /// Enqueues a delivery of `occurrence` to each live subscription to
    /// `def`'s event whose subscriber may see it and reads its row, and
    /// whose filter its data matches.
    #[allow(clippy::too_many_arguments)]
    async fn fan_out(
        &self,
        db: Db<'_, PoolTransaction<'_>>,
        audience: &impl Audience,
        deliveries: &QueueDefinition,
        def: &EventDefinition,
        row: &LogRow,
        occurrence: &EventOccurrence,
        now_ms: u64,
        tenant: Option<&str>,
    ) -> Result<(), BoxError> {
        for (id, recorded, filter) in
            live_subscriptions(db, &self.sql, &def.name, now_ms, tenant).await?
        {
            let subscriber = EventSubscriber::parse(&recorded);
            if !self.permits(audience, def, &subscriber).await? {
                continue;
            }
            let reader = recipient_of(&subscriber);
            if !audience
                .reads(reader.as_ref(), &row.subject_table, &row.subject_key)
                .await?
            {
                continue;
            }
            let arguments: Map<String, Value> = filter
                .as_deref()
                .and_then(|text| serde_json::from_str(text).ok())
                .unwrap_or_default();
            if !(self.set.filter_matcher())(&arguments, &occurrence.data) {
                continue;
            }
            let Ok(key) = uuid::Uuid::parse_str(&id) else {
                continue;
            };
            let body = WebhookBody {
                subscription_id: format!("sub_{}", key.simple()),
                occurrence: occurrence.clone(),
            };
            let message = McpEventDelivery {
                subscription_id: key.to_string(),
                event_id: row.event_id.clone(),
                event_name: def.name.clone(),
                payload_json: serde_json::to_value(&body)?,
                cursor: occurrence.cursor.clone(),
            };
            // A tenant's deliveries queue stamps the delivery with the
            // task's tenant, the occurrence's (#923).
            db.enqueue(deliveries, &message, Duration::ZERO)
                .await
                .map_err(|err| format!("mcp: enqueue a webhook delivery: {err}"))?;
        }
        Ok(())
    }

    /// Appends the occurrence `row`, whose payload is `data`, through `db`
    /// in its transaction, in `tenant`, and fans it out to its webhook
    /// subscriptions among `audience`: nothing when the log has it already.
    pub(super) async fn occur(
        &self,
        db: Db<'_, PoolTransaction<'_>>,
        audience: &impl Audience,
        row: LogRow,
        data: Value,
        now: u64,
        tenant: Option<&str>,
    ) -> Result<(), BoxError> {
        let append = self.set.append_of(&row.name, now);
        let (seq, appended) = append_on(db, &self.sql, &row, &append, tenant).await?;
        if !appended {
            return Ok(());
        }
        let (Some(deliveries), Some(def)) =
            (self.deliveries.as_ref(), self.set.definition(&row.name))
        else {
            return Ok(());
        };
        if self.sql.live.is_none()
            || !def
                .delivery_modes
                .iter()
                .any(|mode| mode == EVENT_DELIVERY_WEBHOOK)
        {
            return Ok(());
        }
        let row = LogRow { seq, ..row };
        let occurrence = EventOccurrence {
            data,
            ..row.occurrence()
        };
        debug_assert_eq!(occurrence.timestamp, rfc3339_ms(row.created_at_ms));
        self.fan_out(
            db,
            audience,
            deliveries,
            def,
            &row,
            &occurrence,
            now,
            tenant,
        )
        .await
    }
}

/// Who a fan-out reaches, as the database knows them: what a user may do
/// now, and whether a reader reads a row.
#[async_trait]
pub(super) trait Audience: Sync {
    /// The permissions `user` holds now, or `None` where the database says
    /// nothing of them.
    async fn current_permissions(
        &self,
        user: &RecipientRef,
    ) -> Result<Option<Vec<String>>, BoxError>;

    /// Whether `reader`, or the anonymous caller, reads the row `key` of
    /// `table`.
    async fn reads(
        &self,
        reader: Option<&RecipientRef>,
        table: &str,
        key: &str,
    ) -> Result<bool, BoxError>;
}

#[async_trait]
impl Audience for RoutedHost<'_, '_> {
    async fn current_permissions(
        &self,
        user: &RecipientRef,
    ) -> Result<Option<Vec<String>>, BoxError> {
        Ok(RoutedHost::current_permissions(self, user).await?)
    }

    async fn reads(
        &self,
        reader: Option<&RecipientRef>,
        table: &str,
        key: &str,
    ) -> Result<bool, BoxError> {
        Ok(RoutedHost::reads(self, reader, table, key).await?)
    }
}

#[async_trait]
impl RoutedEvents for McpEventBridge {
    /// Appends the event to the log as each MCP event of its table and
    /// kind, in the route's transaction, and fans each out to its webhook
    /// subscriptions. An event of no MCP event's, or whose row is gone, is
    /// none. On a tenant's log or subscriptions (#1166) the occurrence is
    /// the tenant's the route runs as, the worker's of the event's
    /// dispatch message, which its statements name and, on Postgres, the
    /// transaction's row-level security reads until they are done.
    async fn routed(&self, host: &RoutedHost<'_, '_>, event: &RoutedEvent) -> Result<(), BoxError> {
        let (Some(table), Some(key)) = (event.table.as_deref(), event.key.as_deref()) else {
            return Ok(());
        };
        let Some(sources) = self.sources.get(&(table.to_owned(), event.kind.clone())) else {
            return Ok(());
        };
        if key.is_empty() {
            return Ok(());
        }
        let Some(record) = host.record(table, key).await? else {
            return Ok(());
        };
        let tenant =
            if self.sql.log_tenant.is_some() || self.sql.subscription_tenant.is_some() {
                Some(current_tenant_id().ok_or(
                    "mcp: bridge an event: no tenant context: the event log is a tenant's",
                )?)
            } else {
                None
            };
        let previous = enter_tenant(host.db(), tenant.as_deref()).await?;
        self.append(host, event, table, key, sources, &record, tenant.as_deref())
            .await?;
        leave_tenant(host.db(), previous).await
    }
}

impl McpEventBridge {
    /// [`RoutedEvents::routed`]'s appends and fan-outs, of the event's row
    /// `record`, in `tenant`.
    #[allow(clippy::too_many_arguments)]
    async fn append(
        &self,
        host: &RoutedHost<'_, '_>,
        event: &RoutedEvent,
        table: &str,
        key: &str,
        sources: &[EventSource],
        record: &Values,
        tenant: Option<&str>,
    ) -> Result<(), BoxError> {
        let now = self.set.now_ms();
        let at = u64::try_from(event.at_ms)
            .ok()
            .filter(|at| *at > 0)
            .unwrap_or(now);
        for source in sources {
            let data = source
                .data_of(record)
                .map_err(|err| format!("mcp: the data of event {}: {err}", source.name))?;
            // One occurrence of each MCP event per database event, whose id
            // names both.
            let row = LogRow {
                seq: 0,
                event_id: event_row_id(&format!("{}/{}", event.id, source.name)),
                name: source.name.clone(),
                subject_table: table.to_owned(),
                subject_key: key.to_owned(),
                payload: Some(data.to_string()),
                created_at_ms: at,
            };
            self.occur(host.db(), host, row, data, now, tenant).await?;
        }
        Ok(())
    }
}

/// The principal a subscriber reads a row as: a user, party or agent by its
/// subject, or the anonymous caller, `None`.
fn recipient_of(subscriber: &EventSubscriber) -> Option<RecipientRef> {
    if subscriber.subject.is_empty() {
        return None;
    }
    let mut recipient = RecipientRef::user(subscriber.subject.as_str());
    if !subscriber.kind.is_empty() {
        recipient.kind.clone_from(&subscriber.kind);
    }
    Some(recipient)
}

/// Sets the transaction's tenant for row-level security to `tenant`, on
/// Postgres: the value it held before, which [`leave_tenant`] sets again;
/// `None` when there is nothing to set again.
#[cfg_attr(not(feature = "postgres"), allow(clippy::unused_async))]
async fn enter_tenant(
    db: Db<'_, PoolTransaction<'_>>,
    tenant: Option<&str>,
) -> Result<Option<String>, BoxError> {
    #[cfg(feature = "postgres")]
    if let (Some(client), Some(tenant)) = (db.postgres_client(), tenant) {
        use crate::postgres::deadpool_postgres::GenericClient as _;
        let failed = |err: tokio_postgres::Error| format!("mcp: set the event's tenant: {err}");
        let previous: Option<String> = client
            .query_one("SELECT current_setting('app.tenant_id', true)", &[])
            .await
            .map_err(failed)?
            .get(0);
        super::events_sql::pg::set_tenant(client, Some(tenant))
            .await
            .map_err(failed)?;
        return Ok(Some(previous.unwrap_or_default()));
    }
    let _ = (db, tenant);
    Ok(None)
}

/// Sets the transaction's tenant back to what [`enter_tenant`] found.
#[cfg_attr(not(feature = "postgres"), allow(clippy::unused_async))]
async fn leave_tenant(
    db: Db<'_, PoolTransaction<'_>>,
    previous: Option<String>,
) -> Result<(), BoxError> {
    #[cfg(feature = "postgres")]
    if let (Some(client), Some(previous)) = (db.postgres_client(), previous.as_deref()) {
        use crate::postgres::deadpool_postgres::GenericClient as _;
        client
            .execute("SELECT set_config('app.tenant_id', $1, true)", &[&previous])
            .await
            .map_err(|err| format!("mcp: set the route's tenant again: {err}"))?;
        return Ok(());
    }
    let _ = (db, previous);
    Ok(())
}

/// Appends `row` to the log through `db`, in its transaction, `tenant`'s
/// on a tenant's log.
async fn append_on(
    db: Db<'_, PoolTransaction<'_>>,
    sql: &Statements,
    row: &LogRow,
    append: &super::events_sql::Append,
    tenant: Option<&str>,
) -> Result<(u64, bool), BoxError> {
    #[cfg(feature = "postgres")]
    if let Some(client) = db.postgres_client() {
        return super::events_sql::pg::append_in(client, sql, row, append, tenant)
            .await
            .map_err(|err| format!("mcp: append to the event log: {err}").into());
    }
    #[cfg(feature = "sqlite")]
    if let Some(appended) = db
        .sqlite_write(|connection| {
            super::events_sql::lite::append_in(connection, sql, row, append, tenant)
        })
        .await
    {
        return appended.map_err(|super::events_sql::lite::Failed(err)| {
            format!("mcp: append to the event log: {err}").into()
        });
    }
    let _ = (db, sql, row, append, tenant);
    Err("mcp: the event log has no database".into())
}

/// The live subscriptions to `name` at `now_ms` through `db`, `tenant`'s on
/// a tenant's subscriptions: each one's id, hyphenated, its
/// `callerSubject` and its filter's JSON.
async fn live_subscriptions(
    db: Db<'_, PoolTransaction<'_>>,
    sql: &Statements,
    name: &str,
    now_ms: u64,
    tenant: Option<&str>,
) -> Result<Vec<(String, String, Option<String>)>, BoxError> {
    let Some(live) = sql.live.as_deref() else {
        return Ok(Vec::new());
    };
    if sql.subscription_tenant.is_some() && tenant.is_none() {
        return Err(
            "mcp: read the webhook subscriptions: no tenant context: they are a tenant's".into(),
        );
    }
    let tenant = sql.subscription_tenant.and(tenant);
    #[cfg(feature = "postgres")]
    if let Some(client) = db.postgres_client() {
        use crate::postgres::deadpool_postgres::GenericClient as _;
        let now = super::events_sql::pg::ms(now_ms);
        let rows = client
            .query(
                live,
                &super::events_sql::pg::with_tenant(vec![&name, &now], &tenant),
            )
            .await
            .map_err(|err| format!("mcp: read the webhook subscriptions: {err}"))?;
        return Ok(rows
            .iter()
            .map(|row| (row.get(0), row.get(1), row.get(2)))
            .collect());
    }
    #[cfg(feature = "sqlite")]
    if let Some(rows) = db
        .sqlite_write(|connection| {
            let mut statement = connection
                .prepare(live)
                .map_err(|err| super::events_sql::lite::Failed(err.to_string()))?;
            let now = rfc3339_ms(now_ms);
            let params = super::events_sql::lite::with_tenant(vec![&name, &now], &tenant);
            let found = statement
                .query_map(rusqlite::params_from_iter(params), |row| {
                    Ok((row.get(0)?, row.get(1)?, row.get(2)?))
                })
                .map_err(|err| super::events_sql::lite::Failed(err.to_string()))?;
            found
                .collect::<Result<Vec<_>, _>>()
                .map_err(|err| super::events_sql::lite::Failed(err.to_string()))
        })
        .await
    {
        return rows.map_err(|super::events_sql::lite::Failed(err)| {
            format!("mcp: read the webhook subscriptions: {err}").into()
        });
    }
    let _ = (db, name, now_ms, live, tenant);
    Err("mcp: the webhook subscriptions have no database".into())
}

/// The subject check of an event set whose occurrences the notifier
/// bridged (#1106), Go's `AuthorizeSubjectsIn`: a reader sees an
/// occurrence about a row while it reads the row through its table's
/// repository, as any read of theirs does (D156): a user by its subject, a
/// party or an agent through the grants it holds now, and a caller with no
/// principal as the anonymous one.
#[derive(Clone, Debug)]
pub struct NotifierSubjectAuthorizer {
    notifier: Notifier,
}

impl NotifierSubjectAuthorizer {
    /// The check over `notifier`'s database.
    pub fn new(notifier: Notifier) -> Self {
        Self { notifier }
    }
}

#[async_trait]
impl EventSubjectAuthorizer for NotifierSubjectAuthorizer {
    async fn allows(&self, caller: &str, subject_table: &str, subject_key: &str) -> bool {
        self.allows_reader(
            &EventSubscriber::caller_only(caller),
            subject_table,
            subject_key,
        )
        .await
    }

    async fn allows_reader(
        &self,
        reader: &EventSubscriber,
        subject_table: &str,
        subject_key: &str,
    ) -> bool {
        if subject_key.is_empty() {
            return false;
        }
        self.notifier
            .reads_row(recipient_of(reader).as_ref(), subject_table, subject_key)
            .await
            .unwrap_or(false)
    }
}

#[cfg(test)]
mod tests {
    use super::{EventSource, SecretMask};
    use serde_json::json;

    #[derive(serde::Deserialize, serde::Serialize)]
    #[serde(rename_all = "camelCase")]
    struct Note {
        text: String,
        pin: Option<String>,
    }

    #[derive(serde::Deserialize, serde::Serialize)]
    #[serde(rename_all = "camelCase")]
    struct View {
        id: String,
        token: String,
        recovery: Option<String>,
        codes: Vec<String>,
        notes: Vec<Note>,
        by_name: std::collections::BTreeMap<String, Note>,
    }

    #[test]
    fn a_bridged_view_carries_no_secret_value() {
        let mask = SecretMask::parse(
            r#"{
                "token": {"clear": ""},
                "recovery": {"clear": null},
                "codes": {"clear": []},
                "notes": {"nested": {"mask": {"pin": {"clear": null}}}},
                "byName": {"nested": {"mask": {"pin": {"clear": null}}, "map": true}}
            }"#,
        )
        .expect("the mask");
        let source = EventSource::new("ticket.changed", "Ticket", "ticket.changed")
            .viewed_as::<View>()
            .masking(mask);
        let row = json!({
            "id": "t1", "token": "tok-SECRET", "recovery": "rec-SECRET", "codes": ["code-SECRET"],
            "notes": [{"text": "hello", "pin": "pin-SECRET"}],
            "byName": {"a": {"text": "hi", "pin": "pin2-SECRET"}},
            "hidden": "not in the view"
        });
        let data = source
            .data_of(row.as_object().expect("an object"))
            .expect("the data");
        let text = data.to_string();
        assert!(!text.contains("SECRET"), "{text}");
        assert!(!text.contains("hidden"), "{text}");
        assert_eq!(data["id"], json!("t1"));
        assert_eq!(data["token"], json!(""));
        assert_eq!(data["recovery"], json!(null));
        assert_eq!(data["codes"], json!([]));
        assert_eq!(data["notes"][0]["text"], json!("hello"));
        assert_eq!(data["byName"]["a"]["text"], json!("hi"));
    }
}

/// The bridge's statements on a tenant's log and subscriptions (#1166): an
/// occurrence takes its tenant's next seq, a fan-out reads its tenant's
/// subscriptions alone, and one of no tenant is refused; on Postgres the
/// route's transaction reads them under row-level security, and holds the
/// tenant it held before when the bridge is done.
#[cfg(all(test, feature = "sqlite"))]
mod tenant_tests {
    use std::sync::Arc;

    use serde_json::{json, Map};

    use super::super::events::{EventDefinition, EventSet as _, EventSubscribeRequest};
    use super::super::events_sql::{McpEventLogTable, McpEventSubscriptionTable, SqlEventSet};
    use super::{append_on, enter_tenant, leave_tenant, live_subscriptions, LogRow};
    use crate::orm::store::StoreClient;
    use crate::orm::FieldKeyring;
    use crate::tenancy::{scope_tenant, TenantContext};

    const A: &str = "0a7c3d4e-1b2f-4c5d-8e9f-0a1b2c3d4e5f";
    const B: &str = "1b8d4e5f-2c3a-4d6e-9f0a-1b2c3d4e5f60";
    const LOG: McpEventLogTable = McpEventLogTable {
        tenant: Some("tenant_id"),
        ..McpEventLogTable::DEFAULT
    };
    const SUBSCRIPTIONS: McpEventSubscriptionTable = McpEventSubscriptionTable {
        tenant: Some("tenant_id"),
        ..McpEventSubscriptionTable::DEFAULT
    };

    fn defs() -> Vec<EventDefinition> {
        serde_json::from_value(json!([{"name": "item.changed", "inputSchema": {},
            "payloadSchema": {}, "deliveryModes": ["poll", "webhook"]}]))
        .unwrap()
    }

    fn keys() -> Arc<FieldKeyring> {
        use base64::Engine as _;
        let secret = base64::engine::general_purpose::STANDARD.encode([7_u8; 32]);
        Arc::new(FieldKeyring::parse(&secret).unwrap())
    }

    /// A subscription to the event at `tenant`, by its row's id.
    async fn subscribe(set: &SqlEventSet, tenant: &str) -> String {
        let req = EventSubscribeRequest {
            name: "item.changed".to_owned(),
            arguments: Map::new(),
            callback_url: "https://hooks.example.com/items".to_owned(),
            secret: "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw".to_owned(),
            ttl_seconds: None,
        };
        let made = scope_tenant(
            TenantContext::for_test(tenant, None),
            set.subscribe("user:dana", req),
        )
        .await
        .unwrap();
        let hex = made.subscription_id.strip_prefix("sub_").unwrap();
        uuid::Uuid::parse_str(hex).unwrap().to_string()
    }

    fn row(name: &str) -> LogRow {
        LogRow {
            seq: 0,
            event_id: uuid::Uuid::new_v4().to_string(),
            name: name.to_owned(),
            subject_table: "Item".to_owned(),
            subject_key: "i1".to_owned(),
            payload: Some("{}".to_owned()),
            created_at_ms: 1_785_196_800_000,
        }
    }

    /// The bridge's appends and fan-out reads in one transaction of
    /// `client`, whose set is `set`.
    async fn bridged(set: &SqlEventSet, mut client: StoreClient) {
        let (at_a, at_b) = (subscribe(set, A).await, subscribe(set, B).await);
        let sql = set.statements();
        let now = set.now_ms();
        let append = set.append_of("item.changed", now);
        let tx = client.transaction().await.unwrap();
        for (tenant, seq, subscription) in [(A, 1, &at_a), (B, 1, &at_b), (A, 2, &at_a)] {
            let previous = enter_tenant(tx.db(), Some(tenant)).await.unwrap();
            let appended = append_on(tx.db(), &sql, &row("item.changed"), &append, Some(tenant))
                .await
                .unwrap();
            assert_eq!(appended, (seq, true), "{tenant}'s seq");
            let live = live_subscriptions(tx.db(), &sql, "item.changed", now, Some(tenant))
                .await
                .unwrap();
            let ids: Vec<&str> = live.iter().map(|(id, _, _)| id.as_str()).collect();
            assert_eq!(ids, [subscription.as_str()], "{tenant}'s subscriptions");
            leave_tenant(tx.db(), previous).await.unwrap();
        }
        let refused = append_on(tx.db(), &sql, &row("item.changed"), &append, None)
            .await
            .unwrap_err();
        assert!(
            refused.to_string().contains("no tenant context"),
            "{refused}"
        );
        assert!(live_subscriptions(tx.db(), &sql, "item.changed", now, None)
            .await
            .is_err());
        tx.commit().await.unwrap();
    }

    #[tokio::test(flavor = "multi_thread")]
    async fn a_tenants_occurrence_fans_out_to_its_own_subscriptions_on_sqlite() {
        let dir = std::env::temp_dir().join(format!(
            "mcp-bridge-tenants-{}",
            uuid::Uuid::new_v4().simple()
        ));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("mcp.sqlite");
        let connection = rusqlite::Connection::open(&path).unwrap();
        connection
            .execute_batch(include_str!(
                "../../tests/testdata/mcp/sql_create_sqlite.sql"
            ))
            .unwrap();
        connection
            .execute_batch(
                "ALTER TABLE mcp_event_log ADD COLUMN tenant_id TEXT;
                 ALTER TABLE mcp_event_subscription ADD COLUMN tenant_id TEXT;",
            )
            .unwrap();
        drop(connection);
        let db = Arc::new(crate::orm::sqlite::Database::open(&path).unwrap());
        let set = SqlEventSet::sqlite(Arc::clone(&db), &LOG, defs())
            .with_subscriptions(&SUBSCRIPTIONS, keys());
        bridged(&set, StoreClient::Sqlite(db)).await;
        let _ = std::fs::remove_dir_all(dir);
    }

    #[cfg(feature = "postgres")]
    #[tokio::test(flavor = "multi_thread")]
    async fn a_tenants_occurrence_fans_out_to_its_own_subscriptions_under_row_level_security() {
        use crate::stackconfig::Database;
        let Some(url) = std::env::var("SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL")
            .ok()
            .filter(|url| !url.is_empty())
        else {
            eprintln!("skipped: SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL is unset");
            return;
        };
        let suffix = uuid::Uuid::new_v4().simple().to_string();
        let (schema, role) = (
            format!("mcp_bridge_{suffix}"),
            format!("mcp_bridge_{suffix}"),
        );
        let admin = crate::postgres::connect(&Database::Url(url.clone())).unwrap();
        let policy = "current_setting('app.tenant_bypass', true) = 'on' OR \"tenant_id\" = NULLIF(current_setting('app.tenant_id', true), '')::uuid";
        let mut ddl = format!(
            "CREATE SCHEMA {schema}; SET search_path TO {schema}, public;\n{}\n\
             CREATE ROLE {role} LOGIN PASSWORD '{suffix}'; GRANT USAGE ON SCHEMA {schema} TO {role};\n",
            include_str!("../../tests/testdata/mcp/sql_create.sql")
                .lines()
                .filter(|line| !line.starts_with("CREATE EXTENSION"))
                .collect::<Vec<_>>()
                .join("\n")
        );
        for table in ["mcp_event_log", "mcp_event_subscription"] {
            ddl.push_str(&format!(
                "ALTER TABLE {table} ADD COLUMN tenant_id UUID NOT NULL;
                 ALTER TABLE {table} ENABLE ROW LEVEL SECURITY;
                 ALTER TABLE {table} FORCE ROW LEVEL SECURITY;
                 CREATE POLICY {table}_tenant_isolation ON {table} USING ({policy}) WITH CHECK ({policy});\n"
            ));
        }
        ddl.push_str(&format!(
            "GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA {schema} TO {role};"
        ));
        admin
            .get()
            .await
            .unwrap()
            .batch_execute(&ddl)
            .await
            .unwrap();
        let (scheme, rest) = url.split_once("://").unwrap();
        let host = &rest[rest.rfind('@').map_or(0, |at| at + 1)..];
        let separator = if host.contains('?') { '&' } else { '?' };
        let scoped = format!(
            "{scheme}://{role}:{suffix}@{host}{separator}options=-csearch_path%3D{schema}%2Cpublic"
        );
        let pool = crate::postgres::connect(&Database::Url(scoped)).unwrap();
        let set = SqlEventSet::postgres(pool.clone(), &LOG, defs())
            .with_subscriptions(&SUBSCRIPTIONS, keys());
        {
            let mut client = StoreClient::Postgres(pool.get().await.unwrap());
            // The bridge sets the tenant back to the route's.
            let tx = client.transaction().await.unwrap();
            if let crate::orm::store::StoreTx::Postgres(pg) = &tx {
                pg.execute("SELECT set_config('app.tenant_id', $1, true)", &[&B])
                    .await
                    .unwrap();
            }
            let previous = enter_tenant(tx.db(), Some(A)).await.unwrap();
            assert_eq!(previous.as_deref(), Some(B));
            leave_tenant(tx.db(), previous).await.unwrap();
            if let crate::orm::store::StoreTx::Postgres(pg) = &tx {
                let now: String = pg
                    .query_one("SELECT current_setting('app.tenant_id', true)", &[])
                    .await
                    .unwrap()
                    .get(0);
                assert_eq!(now, B);
            }
            tx.commit().await.unwrap();
        }
        bridged(&set, StoreClient::Postgres(pool.get().await.unwrap())).await;
        pool.close();
        admin
            .get()
            .await
            .unwrap()
            .batch_execute(&format!("DROP SCHEMA {schema} CASCADE; DROP ROLE {role};"))
            .await
            .unwrap();
    }
}
