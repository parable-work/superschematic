//! The deliveries worker of webhook subscriptions (#1106), Go's
//! `WebhookDeliveries`: it claims each delivery the bridge enqueued on
//! `@queue() @mcpEvents("deliveries")` ([`super::McpEventBridge`]), reads its
//! subscription's callback URL and signing secret, which it opens with the
//! database's field keys, and POSTs the delivery's body, the occurrence and
//! its `subscriptionId` ([`super::WebhookBody`]), signed as Standard
//! Webhooks sign it (`webhook-id` is the occurrence's event id), through
//! [`super::webhook_http_client`] under the policy it is given, after
//! [`WebhookPolicy::check_url`], since reqwest connects to an address
//! literal without asking the resolver.
//!
//! A 2xx delivers it. A network error, 408, 429 or 5xx fails it, and the
//! queue retries it after its backoff, and marks it dead once its retries
//! are spent. Any other answer, a refused target or a secret it cannot sign
//! with marks it dead at once. A secret the keys cannot open is retried. A
//! subscription whose deliveries died [`DEFAULT_WEBHOOK_DISABLE_AFTER`] times
//! since it last took one, or since it was made, is disabled: it expires
//! now, so nothing more fans out to it. A delivery whose subscription is
//! gone or expired is dropped. Each POST, connecting included, has
//! [`DEFAULT_WEBHOOK_TIMEOUT`].

use std::collections::HashMap;
use std::sync::{Arc, Mutex, PoisonError};
use std::time::Duration;

use async_trait::async_trait;
use serde_json::Value;

use super::events::sign_standard_webhook;
use super::events_bridge::McpEventDelivery;
#[cfg(feature = "sqlite")]
use super::events_sql::lite::Failed;
use super::events_sql::SqlEventSet;
#[cfg(feature = "sqlite")]
use super::tasks::rfc3339_ms;
use super::tasks_sql::Dialect;
use super::webhook_policy::{webhook_http_client, WebhookPolicy, WebhookRefusal};
use crate::orm::{FieldCell, FieldKeys};
use crate::queue::{Claim, QueueDefinition, QueueError, Slot};
use crate::worker::{Claimed, WorkerQueue};
use crate::BoxError;

/// How long a delivery's POST may take, connecting included.
pub const DEFAULT_WEBHOOK_TIMEOUT: Duration = Duration::from_secs(10);

/// How many deliveries of a subscription die since it last took one before
/// it is disabled.
pub const DEFAULT_WEBHOOK_DISABLE_AFTER: u64 = 3;

/// A delivery's failure. A permanent one is dead at once; another the
/// queue retries.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct WebhookDeliveryError {
    pub permanent: bool,
    /// The callback's status, 0 when it answered none.
    pub status: u16,
    pub message: String,
}

impl std::fmt::Display for WebhookDeliveryError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(&self.message)
    }
}

impl std::error::Error for WebhookDeliveryError {}

/// A delivery the handler took, until its worker records the outcome: its
/// subscription, and whether it failed for good.
#[derive(Clone, Debug, Default)]
struct Handled {
    subscription: String,
    permanent: bool,
    /// The delivery's tenant, on a tenant's queue (#1166).
    tenant: Option<String>,
}

/// The statements of the deliveries worker, with the dialect's
/// placeholders. On a tenant's subscriptions or deliveries (#1166) each
/// WHERE of the table names the tenant too, its value the WHERE's last.
struct DeliveryStatements {
    /// A subscription's callback URL, sealed secret and expiry: id
    /// (tenant).
    subscription: String,
    /// Records a delivery the subscription took: seq, seq, now, id
    /// (tenant).
    delivered: String,
    /// Marks a claimed delivery dead: cause, now, id, token (tenant).
    dead: String,
    /// How many of a subscription's deliveries died since it last took
    /// one: subscription (tenant), subscription (tenant).
    dead_count: String,
    /// Expires a subscription now: now, now, id, now (tenant).
    disable: String,
    /// Whether the subscriptions are a tenant's.
    subscription_tenant: bool,
    /// Whether the deliveries queue is a tenant's.
    queue_tenant: bool,
}

/// The handler of the deliveries worker of `@queue() @mcpEvents("deliveries")`
/// and what it records of each delivery's outcome. Build it from the event
/// set ([`SqlEventSet::webhook_deliveries`]), whose subscriptions and field
/// keys it reads, and run it with [`McpWebhookDeliveries::worker_queue`] and
/// [`McpWebhookDeliveries::deliver`].
#[derive(Clone)]
pub struct McpWebhookDeliveries {
    set: SqlEventSet,
    keys: Arc<dyn FieldKeys>,
    type_name: &'static str,
    sql: Arc<DeliveryStatements>,
    policy: Arc<WebhookPolicy>,
    client: reqwest::Client,
    disable_after: u64,
    handled: Arc<Mutex<HashMap<String, Handled>>>,
}

impl std::fmt::Debug for McpWebhookDeliveries {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("McpWebhookDeliveries")
            .field("policy", &self.policy)
            .finish_non_exhaustive()
    }
}

fn quote(identifier: &str) -> String {
    format!("\"{}\"", identifier.replace('"', "\"\""))
}

impl SqlEventSet {
    /// The deliveries worker's handler of the webhook subscriptions this set
    /// keeps (#1106), over `deliveries`, the descriptor of
    /// `@queue() @mcpEvents("deliveries")`: it checks each callback, and
    /// every address it connects to, against `policy`, and bounds each POST
    /// by [`DEFAULT_WEBHOOK_TIMEOUT`].
    pub fn webhook_deliveries(
        &self,
        deliveries: &QueueDefinition,
        policy: WebhookPolicy,
    ) -> Result<McpWebhookDeliveries, BoxError> {
        let (Some(table), Some(keys)) = (self.subscriptions_table(), self.field_keys()) else {
            return Err("mcp: webhook deliveries need the event set's subscriptions and the database's field keys, which open their signing secrets".into());
        };
        let subscription_column = deliveries
            .fields
            .iter()
            .find(|field| field.name == "subscriptionId")
            .map(|field| field.column.clone())
            .ok_or("mcp: the deliveries queue has no subscriptionId")?;
        let d = Dialect {
            postgres: self.on_postgres(),
        };
        let (uuid, time) = (d.write_uuid(), d.write_time());
        let s = quote(table.table);
        let sc = &table.columns;
        let q = &deliveries.table;
        let s_and = table
            .tenant
            .map(|column| format!(" AND {} = {uuid}", quote(column)))
            .unwrap_or_default();
        // A tenant's queue holds its tenant in tenant_id (#923).
        let q_and = if deliveries.tenant_scoped {
            format!(" AND tenant_id = {uuid}")
        } else {
            String::new()
        };
        let sql = DeliveryStatements {
            subscription: d.bind(format!(
                "SELECT {}, {}, {} FROM {s} WHERE {} = {uuid}{s_and}",
                quote(sc.callback_url),
                quote(sc.secret),
                d.read_time(&quote(sc.expires_at)),
                quote(sc.id),
            )),
            delivered: d.bind(format!(
                "UPDATE {s} SET {last} = CASE WHEN {last} < ? THEN ? ELSE {last} END, {} = {time} WHERE {} = {uuid}{s_and}",
                quote(sc.updated_at),
                quote(sc.id),
                last = quote(sc.last_seq),
            )),
            dead: d.bind(format!(
                "UPDATE {q} SET state = 'dead', last_error = ?, claim_token = NULL, claim_expires_at = NULL, updated_at = {time} \
                 WHERE id = {uuid} AND claim_token = {uuid} AND state = 'claimed'{q_and}"
            )),
            dead_count: d.bind(format!(
                "SELECT COUNT(*) FROM {q} WHERE {subscription_column} = {uuid} AND state = 'dead'{q_and} \
                 AND updated_at >= (SELECT {} FROM {s} WHERE {} = {uuid}{s_and})",
                quote(sc.updated_at),
                quote(sc.id),
            )),
            disable: d.bind(format!(
                "UPDATE {s} SET {expires} = {time}, {} = {time} WHERE {} = {uuid} AND {expires} > {time}{s_and}",
                quote(sc.updated_at),
                quote(sc.id),
                expires = quote(sc.expires_at),
            )),
            subscription_tenant: table.tenant.is_some(),
            queue_tenant: deliveries.tenant_scoped,
        };
        Ok(McpWebhookDeliveries {
            set: self.clone(),
            keys: Arc::clone(keys),
            type_name: table.type_name,
            sql: Arc::new(sql),
            client: webhook_http_client(policy.clone(), DEFAULT_WEBHOOK_TIMEOUT)?,
            policy: Arc::new(policy),
            disable_after: DEFAULT_WEBHOOK_DISABLE_AFTER,
            handled: Arc::new(Mutex::new(HashMap::new())),
        })
    }
}

/// A subscription as a delivery reads it.
struct Target {
    callback_url: String,
    sealed: String,
    expires_at_ms: u64,
}

impl McpWebhookDeliveries {
    /// The handler that posts through `client`, a client of the caller's,
    /// such as a test's, in place of the one over the policy.
    #[must_use]
    pub fn with_client(mut self, client: reqwest::Client) -> Self {
        self.client = client;
        self
    }

    /// The handler that disables a subscription once `count` of its
    /// deliveries died since it last took one.
    #[must_use]
    pub fn with_disable_after(mut self, count: u64) -> Self {
        if count > 0 {
            self.disable_after = count;
        }
        self
    }

    /// `queue`, the deliveries queue as its worker claims it, each message
    /// handed to [`McpWebhookDeliveries::deliver`] with its id, and its
    /// outcomes recorded as a delivery's: a permanent failure marks the
    /// delivery dead at once, and a delivery that dies, of that or of its
    /// retries, may disable its subscription.
    pub fn worker_queue<Q>(&self, queue: Q) -> WebhookDeliveryQueue<Q>
    where
        Q: WorkerQueue<Message = McpEventDelivery>,
    {
        WebhookDeliveryQueue {
            queue,
            deliveries: self.clone(),
        }
    }

    fn record(&self, id: &str, handled: Handled) {
        self.handled
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .insert(id.to_owned(), handled);
    }

    fn take(&self, id: &str) -> Handled {
        self.handled
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .remove(id)
            .unwrap_or_default()
    }

    fn permanent(
        &self,
        id: &str,
        subscription: &str,
        tenant: Option<&str>,
        status: u16,
        message: String,
    ) -> BoxError {
        self.record(
            id,
            Handled {
                subscription: subscription.to_owned(),
                permanent: true,
                tenant: tenant.map(str::to_owned),
            },
        );
        Box::new(WebhookDeliveryError {
            permanent: true,
            status,
            message,
        })
    }

    fn transient(status: u16, message: String) -> BoxError {
        Box::new(WebhookDeliveryError {
            permanent: false,
            status,
            message,
        })
    }

    /// POSTs the claimed delivery: `Ok` when it was delivered, or there is
    /// nothing to deliver to; a [`WebhookDeliveryError`] when it failed.
    ///
    /// On a tenant's subscriptions (#1166) the delivery reads and records
    /// its subscription in its own tenant, the one the bridge stamped it
    /// with, and a delivery of none is refused.
    pub async fn deliver(&self, claimed: Claimed<McpEventDelivery>) -> Result<(), BoxError> {
        let id = claimed.id;
        let delivery = claimed.message;
        let tenant = claimed.tenant_id;
        let Some(subscription) =
            crate::uuid62::parse_uuid(&delivery.subscription_id).map(|key| key.to_string())
        else {
            return Ok(());
        };
        if self.sql.subscription_tenant && tenant.is_none() {
            return Err(format!(
                "mcp: deliver {id}: no tenant context: the webhook subscriptions are a tenant's"
            )
            .into());
        }
        self.record(
            &id,
            Handled {
                subscription: subscription.clone(),
                permanent: false,
                tenant: tenant.clone(),
            },
        );
        let tenant = tenant.as_deref();
        let Some(target) = self.target(&subscription, tenant).await? else {
            return Ok(());
        };
        let now_ms = self.set.now_ms();
        if target.expires_at_ms <= now_ms {
            // Unsubscribed, expired or disabled: nothing to deliver to.
            return Ok(());
        }
        let body = match &delivery.payload_json {
            Value::String(text) => text.clone().into_bytes(),
            other => serde_json::to_vec(other)?,
        };
        if let Err(refusal) = self.policy.check_url(&target.callback_url) {
            return Err(self.permanent(
                &id,
                &subscription,
                tenant,
                0,
                format!("the callback URL is refused: {refusal}"),
            ));
        }
        let secret = self
            .keys
            .open(
                FieldCell {
                    table: self.type_name,
                    field: "secret",
                    row: &subscription,
                },
                &target.sealed,
            )
            .map_err(|err| format!("mcp: open the webhook's signing secret: {err}"))?;
        let webhook_id = delivery
            .payload_json
            .get("eventId")
            .and_then(Value::as_str)
            .unwrap_or(&delivery.event_id)
            .to_owned();
        let timestamp = i64::try_from(now_ms / 1000).unwrap_or(i64::MAX);
        let headers = match sign_standard_webhook(&secret, &webhook_id, timestamp, &body) {
            Ok(headers) => headers,
            Err(err) => {
                return Err(self.permanent(
                    &id,
                    &subscription,
                    tenant,
                    0,
                    format!("the webhook's signing secret: {err}"),
                ))
            }
        };
        let sent = self
            .client
            .post(&target.callback_url)
            .header("content-type", "application/json")
            .header("webhook-id", headers.webhook_id)
            .header("webhook-timestamp", headers.webhook_timestamp)
            .header("webhook-signature", headers.webhook_signature)
            .body(body)
            .send()
            .await;
        let response = match sent {
            Ok(response) => response,
            Err(err) => {
                if let Some(refusal) = refusal_of(&err) {
                    return Err(self.permanent(
                        &id,
                        &subscription,
                        tenant,
                        0,
                        format!("the callback's address is refused: {refusal}"),
                    ));
                }
                return Err(Self::transient(
                    0,
                    format!("the POST to the callback failed: {}", chain(&err)),
                ));
            }
        };
        let status = response.status().as_u16();
        drop(response);
        match status {
            200..=299 => {
                let seq = delivery.cursor.parse::<u64>().unwrap_or(0);
                self.delivered(&subscription, seq, now_ms, tenant).await
            }
            408 | 429 | 500.. => Err(Self::transient(
                status,
                format!("the callback answered {status}"),
            )),
            _ => Err(self.permanent(
                &id,
                &subscription,
                tenant,
                status,
                format!("the callback answered {status}"),
            )),
        }
    }

    /// The subscription `subscription` of `tenant`, on a tenant's
    /// subscriptions.
    async fn target(
        &self,
        subscription: &str,
        tenant: Option<&str>,
    ) -> Result<Option<Target>, BoxError> {
        let sql = Arc::clone(&self.sql);
        let named = self.sql.subscription_tenant.then_some(tenant).flatten();
        let params = scoped(vec![Param::Text(subscription.to_owned())], named);
        #[cfg(feature = "postgres")]
        if let Some(pool) = self.set.pool() {
            let mut client = pool.get().await?;
            let tx = client.transaction().await?;
            super::events_sql::pg::set_tenant(&tx, tenant).await?;
            let values = params.postgres();
            let row = tx
                .query_opt(sql.subscription.as_str(), &refs(&values))
                .await?;
            tx.commit().await?;
            return Ok(row.map(|row| Target {
                callback_url: row.get(0),
                sealed: row.get(1),
                expires_at_ms: u64::try_from(row.get::<_, i64>(2)).unwrap_or(0),
            }));
        }
        #[cfg(feature = "sqlite")]
        if let Some(file) = self.set.file() {
            use rusqlite::OptionalExtension as _;
            return file
                .read_async(move |connection| {
                    Ok::<_, Failed>(
                        connection
                            .query_row(
                                &sql.subscription,
                                rusqlite::params_from_iter(params.sqlite()),
                                |row| {
                                    Ok(Target {
                                        callback_url: row.get(0)?,
                                        sealed: row.get(1)?,
                                        expires_at_ms: super::tasks_sql::time_of(
                                            &row.get::<_, String>(2)?,
                                        ),
                                    })
                                },
                            )
                            .optional()?,
                    )
                })
                .await
                .map_err(|Failed(err)| err.into());
        }
        let _ = (sql, params);
        Err(NO_DATABASE.into())
    }

    /// Runs `statement` with its parameters `pg` on Postgres or `lite` on
    /// SQLite, in `tenant` for row-level security when there is one: how
    /// many rows it changed.
    async fn execute(
        &self,
        statement: fn(&DeliveryStatements) -> &str,
        params: Params,
        tenant: Option<&str>,
    ) -> Result<u64, BoxError> {
        let sql = Arc::clone(&self.sql);
        #[cfg(feature = "postgres")]
        if let Some(pool) = self.set.pool() {
            let mut client = pool.get().await?;
            let tx = client.transaction().await?;
            super::events_sql::pg::set_tenant(&tx, tenant).await?;
            let values = params.postgres();
            let changed = tx.execute(statement(&sql), &refs(&values)).await?;
            tx.commit().await?;
            return Ok(changed);
        }
        #[cfg(feature = "sqlite")]
        if let Some(file) = self.set.file() {
            return file
                .write_async(move |connection| {
                    let values = params.sqlite();
                    Ok::<_, Failed>(
                        connection.execute(statement(&sql), rusqlite::params_from_iter(values))?
                            as u64,
                    )
                })
                .await
                .map_err(|Failed(err)| err.into());
        }
        let _ = (sql, statement, params, tenant);
        Err(NO_DATABASE.into())
    }

    /// Records that the subscription took the occurrence at `seq`: its
    /// `lastSeq`, and its `updatedAt`, which its dead deliveries count from.
    async fn delivered(
        &self,
        subscription: &str,
        seq: u64,
        now_ms: u64,
        tenant: Option<&str>,
    ) -> Result<(), BoxError> {
        let seq = i64::try_from(seq).unwrap_or(i64::MAX);
        self.execute(
            |sql| &sql.delivered,
            scoped(
                vec![
                    Param::Int(seq),
                    Param::Int(seq),
                    Param::Time(now_ms),
                    Param::Text(subscription.to_owned()),
                ],
                self.sql.subscription_tenant.then_some(tenant).flatten(),
            ),
            tenant,
        )
        .await
        .map(|_| ())
    }

    /// Marks the delivery `id`, which `token` claims, dead, with `cause`.
    async fn dead_letter(
        &self,
        id: &str,
        token: &str,
        cause: &str,
        tenant: Option<&str>,
    ) -> Result<(), QueueError> {
        let changed = self
            .execute(
                |sql| &sql.dead,
                scoped(
                    vec![
                        Param::Text(cause.to_owned()),
                        Param::Time(self.set.now_ms()),
                        Param::Text(id.to_owned()),
                        Param::Text(token.to_owned()),
                    ],
                    self.sql.queue_tenant.then_some(tenant).flatten(),
                ),
                tenant,
            )
            .await
            .map_err(|err| {
                QueueError::Failed(format!("mcp: mark the webhook delivery {id} dead: {err}"))
            })?;
        if changed == 0 {
            return Err(QueueError::ClaimLost(format!(
                "mcp: mark the webhook delivery {id} dead: its claim is lost"
            )));
        }
        Ok(())
    }

    /// How many of the subscription's deliveries died since it last took
    /// one, or since it was made.
    async fn dead_since_delivered(
        &self,
        subscription: &str,
        tenant: Option<&str>,
    ) -> Result<u64, BoxError> {
        let sql = Arc::clone(&self.sql);
        let mut params = scoped(
            vec![Param::Text(subscription.to_owned())],
            self.sql.queue_tenant.then_some(tenant).flatten(),
        );
        params.extend(scoped(
            vec![Param::Text(subscription.to_owned())],
            self.sql.subscription_tenant.then_some(tenant).flatten(),
        ));
        #[cfg(feature = "postgres")]
        if let Some(pool) = self.set.pool() {
            let mut client = pool.get().await?;
            let tx = client.transaction().await?;
            super::events_sql::pg::set_tenant(&tx, tenant).await?;
            let values = params.postgres();
            let row = tx
                .query_one(sql.dead_count.as_str(), &refs(&values))
                .await?;
            tx.commit().await?;
            return Ok(u64::try_from(row.get::<_, i64>(0)).unwrap_or(0));
        }
        #[cfg(feature = "sqlite")]
        if let Some(file) = self.set.file() {
            return file
                .read_async(move |connection| {
                    Ok::<_, Failed>(connection.query_row(
                        &sql.dead_count,
                        rusqlite::params_from_iter(params.sqlite()),
                        |row| row.get::<_, i64>(0),
                    )?)
                })
                .await
                .map(|count| u64::try_from(count).unwrap_or(0))
                .map_err(|Failed(err)| err.into());
        }
        let _ = (sql, params);
        Err(NO_DATABASE.into())
    }

    /// Expires the subscription when [`DEFAULT_WEBHOOK_DISABLE_AFTER`] of
    /// its deliveries died since it last took one, or since it was made.
    async fn disable_if_repeated(
        &self,
        subscription: &str,
        tenant: Option<&str>,
    ) -> Result<(), BoxError> {
        if self.dead_since_delivered(subscription, tenant).await? < self.disable_after {
            return Ok(());
        }
        let now_ms = self.set.now_ms();
        self.execute(
            |sql| &sql.disable,
            scoped(
                vec![
                    Param::Time(now_ms),
                    Param::Time(now_ms),
                    Param::Text(subscription.to_owned()),
                    Param::Time(now_ms),
                ],
                self.sql.subscription_tenant.then_some(tenant).flatten(),
            ),
            tenant,
        )
        .await
        .map(|_| ())
    }
}

/// `params` and, last, `tenant`, when a statement names one.
fn scoped(mut params: Params, tenant: Option<&str>) -> Params {
    if let Some(tenant) = tenant {
        params.push(Param::Text(tenant.to_owned()));
    }
    params
}

/// The values a Postgres statement binds, by reference.
#[cfg(feature = "postgres")]
fn refs(
    values: &[Box<dyn tokio_postgres::types::ToSql + Sync + Send>],
) -> Vec<&(dyn tokio_postgres::types::ToSql + Sync)> {
    values
        .iter()
        .map(|value| value.as_ref() as &(dyn tokio_postgres::types::ToSql + Sync))
        .collect()
}

const NO_DATABASE: &str = "mcp: the webhook deliveries have no database";

/// A statement's parameter, which each dialect binds as its column takes
/// it.
#[derive(Clone, Debug)]
enum Param {
    Text(String),
    Int(i64),
    /// A time, in Unix milliseconds.
    Time(u64),
}

type Params = Vec<Param>;

trait Bind {
    #[cfg(feature = "postgres")]
    fn postgres(&self) -> Vec<Box<dyn tokio_postgres::types::ToSql + Sync + Send>>;
    #[cfg(feature = "sqlite")]
    fn sqlite(&self) -> Vec<rusqlite::types::Value>;
}

impl Bind for Params {
    #[cfg(feature = "postgres")]
    fn postgres(&self) -> Vec<Box<dyn tokio_postgres::types::ToSql + Sync + Send>> {
        self.iter()
            .map(
                |param| -> Box<dyn tokio_postgres::types::ToSql + Sync + Send> {
                    match param {
                        Param::Text(text) => Box::new(text.clone()),
                        Param::Int(n) => Box::new(*n),
                        Param::Time(ms) => Box::new(super::events_sql::pg::ms(*ms)),
                    }
                },
            )
            .collect()
    }

    #[cfg(feature = "sqlite")]
    fn sqlite(&self) -> Vec<rusqlite::types::Value> {
        self.iter()
            .map(|param| match param {
                Param::Text(text) => rusqlite::types::Value::Text(text.clone()),
                Param::Int(n) => rusqlite::types::Value::Integer(*n),
                Param::Time(ms) => rusqlite::types::Value::Text(rfc3339_ms(*ms)),
            })
            .collect()
    }
}

/// The policy's refusal among `err`'s causes: the resolver's, of an
/// address the policy refuses.
fn refusal_of<'a>(err: &'a (dyn std::error::Error + 'static)) -> Option<&'a WebhookRefusal> {
    let mut cause: Option<&(dyn std::error::Error + 'static)> = Some(err);
    while let Some(current) = cause {
        if let Some(refusal) = current.downcast_ref::<WebhookRefusal>() {
            return Some(refusal);
        }
        cause = current.source();
    }
    None
}

/// An error and its causes, as one line.
fn chain(err: &(dyn std::error::Error + 'static)) -> String {
    let mut text = err.to_string();
    let mut cause = err.source();
    while let Some(next) = cause {
        text.push_str(": ");
        text.push_str(&next.to_string());
        cause = next.source();
    }
    text
}

/// The deliveries queue as its worker claims it
/// ([`McpWebhookDeliveries::worker_queue`]): each message is a
/// [`Claimed`] delivery, and a failure is recorded as the delivery's
/// handler said.
#[derive(Clone, Debug)]
pub struct WebhookDeliveryQueue<Q> {
    queue: Q,
    deliveries: McpWebhookDeliveries,
}

#[async_trait]
impl<Q> WorkerQueue for WebhookDeliveryQueue<Q>
where
    Q: WorkerQueue<Message = McpEventDelivery>,
{
    type Message = Claimed<McpEventDelivery>;

    fn name(&self) -> &str {
        self.queue.name()
    }

    fn lease(&self) -> Duration {
        self.queue.lease()
    }

    async fn claim(
        &self,
        n: usize,
        lease: Duration,
    ) -> Result<Vec<Claim<Self::Message>>, QueueError> {
        let claims = self.queue.claim(n, lease).await?;
        Ok(claims
            .into_iter()
            .map(|claim| Claim {
                message: Claimed {
                    id: claim.id.clone(),
                    token: claim.token.clone(),
                    tenant_id: claim.tenant_id.clone(),
                    message: claim.message,
                },
                id: claim.id,
                token: claim.token,
                attempt: claim.attempt,
                traceparent: claim.traceparent,
                tenant_id: claim.tenant_id,
            })
            .collect())
    }

    async fn extend(&self, id: &str, token: &str, lease: Duration) -> Result<(), QueueError> {
        self.queue.extend(id, token, lease).await
    }

    async fn complete(&self, id: &str, token: &str) -> Result<(), QueueError> {
        self.deliveries.take(id);
        self.queue.complete(id, token).await
    }

    async fn fail(&self, id: &str, token: &str, cause: &str) -> Result<bool, QueueError> {
        let handled = self.deliveries.take(id);
        let tenant = handled.tenant.as_deref();
        let dead = if handled.permanent {
            self.deliveries
                .dead_letter(id, token, cause, tenant)
                .await?;
            true
        } else {
            self.queue.fail(id, token, cause).await?
        };
        if dead && !handled.subscription.is_empty() {
            self.deliveries
                .disable_if_repeated(&handled.subscription, tenant)
                .await
                .map_err(|err| {
                    QueueError::Failed(format!("mcp: disable the webhook subscription: {err}"))
                })?;
        }
        Ok(dead)
    }

    async fn release(&self, id: &str, token: &str) -> Result<(), QueueError> {
        self.deliveries.take(id);
        self.queue.release(id, token).await
    }

    async fn prune(&self, limit: usize) -> Result<u64, QueueError> {
        self.queue.prune(limit).await
    }

    async fn slot(&self, slots: usize) -> Result<Option<Slot>, QueueError> {
        self.queue.slot(slots).await
    }

    async fn next_due(&self) -> Result<Option<Duration>, QueueError> {
        self.queue.next_due().await
    }
}

/// A delivery of a tenant's subscriptions (#1166) reads its subscription
/// in its own tenant: another tenant's is not there, and a delivery of no
/// tenant is refused.
#[cfg(all(test, feature = "sqlite"))]
mod tenant_tests {
    use std::sync::Arc;

    use serde_json::{json, Map, Value};

    use super::super::events::{EventDefinition, EventSet as _, EventSubscribeRequest};
    use super::super::events_bridge::McpEventDelivery;
    use super::super::events_sql::{McpEventLogTable, McpEventSubscriptionTable, SqlEventSet};
    use super::super::webhook_policy::WebhookPolicy;
    use crate::orm::FieldKeyring;
    use crate::queue::QueueDefinition;
    use crate::tenancy::{scope_tenant, TenantContext};
    use crate::worker::Claimed;

    const A: &str = "0a7c3d4e-1b2f-4c5d-8e9f-0a1b2c3d4e5f";
    const B: &str = "1b8d4e5f-2c3a-4d6e-9f0a-1b2c3d4e5f60";

    #[tokio::test(flavor = "multi_thread")]
    async fn a_delivery_reads_its_subscription_in_its_own_tenant() {
        let dir = std::env::temp_dir().join(format!(
            "mcp-deliveries-tenants-{}",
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
        let defs: Vec<EventDefinition> = serde_json::from_value(json!([{"name": "item.changed",
            "inputSchema": {}, "payloadSchema": {}, "deliveryModes": ["webhook"]}]))
        .unwrap();
        let keys = {
            use base64::Engine as _;
            let secret = base64::engine::general_purpose::STANDARD.encode([7_u8; 32]);
            Arc::new(FieldKeyring::parse(&secret).unwrap())
        };
        let set = SqlEventSet::sqlite(
            db,
            &McpEventLogTable {
                tenant: Some("tenant_id"),
                ..McpEventLogTable::DEFAULT
            },
            defs,
        )
        .with_subscriptions(
            &McpEventSubscriptionTable {
                tenant: Some("tenant_id"),
                ..McpEventSubscriptionTable::DEFAULT
            },
            keys,
        );
        let req = EventSubscribeRequest {
            name: "item.changed".to_owned(),
            arguments: Map::new(),
            callback_url: "https://hooks.example.com/items".to_owned(),
            secret: "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw".to_owned(),
            ttl_seconds: None,
        };
        let made = scope_tenant(
            TenantContext::for_test(A, None),
            set.subscribe("user:dana", req),
        )
        .await
        .unwrap();
        let subscription =
            uuid::Uuid::parse_str(made.subscription_id.strip_prefix("sub_").unwrap())
                .unwrap()
                .to_string();
        let mut queue: Value =
            serde_json::from_str(include_str!("../../tests/testdata/mcp/mcp_task_work.json"))
                .unwrap();
        queue["table"] = json!("mcp_event_delivery_queue");
        queue["fields"] =
            json!([{"name": "subscriptionId", "column": "subscription_id", "uuid": true}]);
        queue["tenantScoped"] = json!(true);
        let queue = QueueDefinition::parse(&queue.to_string()).unwrap();
        let deliveries = set
            .webhook_deliveries(&queue, WebhookPolicy::default())
            .unwrap();
        assert!(deliveries.sql.subscription_tenant && deliveries.sql.queue_tenant);
        assert!(deliveries
            .target(&subscription, Some(A))
            .await
            .unwrap()
            .is_some());
        assert!(
            deliveries
                .target(&subscription, Some(B))
                .await
                .unwrap()
                .is_none(),
            "another tenant's subscription is not there"
        );
        let claimed = Claimed {
            id: "d1".to_owned(),
            token: "t1".to_owned(),
            tenant_id: None,
            message: McpEventDelivery {
                subscription_id: subscription,
                event_id: uuid::Uuid::new_v4().to_string(),
                event_name: "item.changed".to_owned(),
                payload_json: json!({}),
                cursor: "1".to_owned(),
            },
        };
        let refused = deliveries.deliver(claimed).await.unwrap_err();
        assert!(
            refused.to_string().contains("no tenant context"),
            "{refused}"
        );
        let _ = std::fs::remove_dir_all(dir);
    }
}
