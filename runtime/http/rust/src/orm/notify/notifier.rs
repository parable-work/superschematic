//! The notifier over a database's repositories on either dialect (D153,
//! D191, #618), the TypeScript runtime's `createNotifier`: raising, routing, delivering,
//! escalating and replies, over the notifier's tables, the channel
//! identities and the dispatch queue its database declares.

use crate::orm::values::{at_text, eq, key, many, millis, none, number, obj, string, strings};
use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::fmt;
use std::sync::{Arc, Mutex, PoisonError};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use async_trait::async_trait;
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

use super::super::parties::{grant_access, identity_lapsed_as, user_permissions, user_roles_table};
#[cfg(feature = "postgres")]
use super::super::postgres::deadpool_postgres;
use super::super::store::{
    in_task_tenant, wall_in_zone, Db, DbFuture, IntoDb, PartQueue, PgClient, PoolTransaction,
    Store, StoreRepositories,
};
use super::super::{
    AccessCaller, Caller, Definition, Error, EventDefinition, FindOptions, OrderBy, Values,
};
use super::replies::{ReplyAction, ReplyContext};
use super::{
    code_hash, default_address_kind, looks_like_code, narrowed_permissions, normalise_address,
    quiet_delay_at, read_path_recipients, read_reply, reference_in_text, reply_allows, same_id,
    split_recipient_path, step_path_relation, PathRelation, PathTable, CODE_ATTEMPTS,
    CODE_TTL_SECONDS, DEFAULT_DELIVERY_RETENTION_DAYS, DEFAULT_DELIVERY_TIMEOUT_SECONDS, DIGEST,
    HEALTH_TTL_MS, INAPP, NORMAL, RECORD, ROLE_SUBJECT, UNDO_VERB, URGENT,
};
use crate::auth::{covers, GrantReach, Principal, PrincipalKind};
use crate::providers::{
    time as wire_time, ChannelAdapter, OutboundMessage, Providers, RuntimeInterface, WebhookRequest,
};
use crate::queue::{Claim, QueueDefinition, QueueError};
use crate::share::{may_have_guests, standing_of, with_teams_now};
use crate::worker::QueueAdapter;
use crate::BoxError;

/// The refusal or failure of a notifier call.
#[derive(Debug)]
pub enum NotifierError {
    /// A call the notifier refuses: an unknown event kind, a table the
    /// database lacks, a notice that is not the caller's.
    Refused(String),
    /// A repository's read or write failed.
    Orm(Error),
    /// The dispatch queue's write failed.
    Queue(QueueError),
    /// The database or a channel failed.
    Failed(String),
}

impl fmt::Display for NotifierError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            NotifierError::Refused(message) | NotifierError::Failed(message) => {
                f.write_str(message)
            }
            NotifierError::Orm(err) => write!(f, "{err}"),
            NotifierError::Queue(err) => write!(f, "{err}"),
        }
    }
}

impl std::error::Error for NotifierError {}

impl From<Error> for NotifierError {
    fn from(err: Error) -> Self {
        NotifierError::Orm(err)
    }
}

impl From<QueueError> for NotifierError {
    fn from(err: QueueError) -> Self {
        NotifierError::Queue(err)
    }
}

#[cfg(feature = "postgres")]
impl From<deadpool_postgres::tokio_postgres::Error> for NotifierError {
    fn from(err: deadpool_postgres::tokio_postgres::Error) -> Self {
        NotifierError::Failed(crate::error::chain(&err))
    }
}

#[cfg(feature = "postgres")]
impl From<deadpool_postgres::PoolError> for NotifierError {
    fn from(err: deadpool_postgres::PoolError) -> Self {
        NotifierError::Failed(format!("the database is unreachable: {err}"))
    }
}

pub(super) fn refused(message: impl Into<String>) -> NotifierError {
    NotifierError::Refused(message.into())
}

pub(super) fn failed(err: impl fmt::Display) -> NotifierError {
    NotifierError::Failed(err.to_string())
}

pub(super) type Result<T, E = NotifierError> = std::result::Result<T, E>;

/// A principal a notice is for, as the notifier names it.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct RecipientRef {
    /// `user`, `party` or `agent`.
    pub kind: String,
    pub id: String,
    /// A party's table.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub table: Option<String>,
}

impl RecipientRef {
    /// A user, by its id.
    pub fn user(id: impl Into<String>) -> Self {
        Self {
            kind: "user".to_owned(),
            id: id.into(),
            table: None,
        }
    }

    fn principal_kind(&self) -> PrincipalKind {
        match self.kind.as_str() {
            "party" => PrincipalKind::Party,
            "agent" => PrincipalKind::Agent,
            _ => PrincipalKind::User,
        }
    }
}

/// An event as [`Notifier::raise`] takes it.
#[derive(Clone, Debug, Default)]
pub struct RaiseInput {
    /// The table whose row raised it, by its type's name; none for an
    /// event of no record (`channel.down`).
    pub table: Option<String>,
    /// The row's key.
    pub key: Option<String>,
    pub kind: String,
    /// What it says beyond the payload fields its `@event` names, which
    /// raise reads from the row.
    pub payload: Values,
    /// An urgency in place of the event's default.
    pub urgency: Option<String>,
    /// The event's id, so a retried handler raises it once; a new one
    /// unless set.
    pub id: Option<String>,
}

impl RaiseInput {
    /// The event `kind` of the row `key` of `table`.
    pub fn of(table: impl Into<String>, key: impl Into<String>, kind: impl Into<String>) -> Self {
        Self {
            table: Some(table.into()),
            key: Some(key.into()),
            kind: kind.into(),
            ..Self::default()
        }
    }
}

/// An event as it travels on the dispatch queue.
#[derive(Clone, Debug, Default, Serialize, Deserialize)]
struct RaisedEvent {
    id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    table: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    key: Option<String>,
    kind: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    urgency: Option<String>,
    #[serde(default)]
    payload: Values,
    #[serde(default)]
    at: i64,
}

/// A message of the dispatch queue: a step and what it is of.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct NoticeWork {
    /// `route`, `raise`, `deliver`, `timeout`, `escalate`, `digest` or
    /// `brief`. A raise step's event is the table, the row's key and the
    /// kind an `@event`'s raise trigger wrote (#824).
    pub step: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub event: Option<Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub notice: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub delivery: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub recipient: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub subscription: Option<String>,
}

impl NoticeWork {
    pub(super) fn step(step: &str) -> Self {
        Self {
            step: step.to_owned(),
            ..Self::default()
        }
    }
}

/// The input of [`Notifier::reply`]: a message an inbound adapter
/// received.
#[derive(Clone, Debug, Default)]
pub struct ReplyInput {
    /// The channel kind it came on: `sms`, `email`, `chat`.
    pub channel: String,
    /// The slot whose adapter received it, which the echo goes back
    /// through; the first of its kind unless set.
    pub slot: Option<String>,
    pub from: String,
    pub body: String,
    pub received_at: Option<SystemTime>,
    pub provider_message_id: Option<String>,
}

impl ReplyInput {
    /// A reply of `body` from `from` on the channel kind `channel`.
    pub fn of(
        channel: impl Into<String>,
        from: impl Into<String>,
        body: impl Into<String>,
    ) -> Self {
        Self {
            channel: channel.into(),
            from: from.into(),
            body: body.into(),
            ..Self::default()
        }
    }
}

/// What a reply came to.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct ReplyOutcome {
    /// `done`, `refused`, `unknown`, `ambiguous`, `failed` or `verified`.
    pub outcome: String,
    /// The reply's row in the replies table.
    pub reply: Option<String>,
    pub notice: Option<String>,
    pub verb: Option<String>,
    /// What was echoed back to the sender.
    pub echo: Option<String>,
    pub detail: Option<String>,
    /// The principal it ran as; none for an unknown sender, which D157's
    /// triage takes.
    pub principal: Option<RecipientRef>,
}

/// What [`Notifier::add_identity`] takes.
#[derive(Clone, Debug)]
pub struct AddIdentity {
    /// `email`, `phone` or `handle`.
    pub kind: String,
    pub address: String,
    pub principal: RecipientRef,
    /// `entered` marks it entered by hand, which resolves at the lowest
    /// trust; `unverified` (none) waits for a code.
    pub trust: Option<String>,
}

/// What [`Notifier::send_direct`] takes: a message to an address on a
/// channel kind with no notice.
#[derive(Clone, Debug, Default)]
pub struct SendDirect {
    pub channel: String,
    pub to: String,
    pub subject: Option<String>,
    pub body: String,
    pub recipient: Option<String>,
    pub purpose: Option<String>,
}

/// The health of one channel adapter, as [`Notifier::check_health`]
/// answers it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ChannelHealthOf {
    pub slot: String,
    pub kind: String,
    pub ok: bool,
    pub detail: Option<String>,
}

/// The permissions a user holds, when the app reads them itself; the
/// notifier reads the `UserRoleGrant` and UserRole tables unless given one.
#[async_trait]
pub trait PermissionsOf: Send + Sync {
    async fn permissions_of(&self, recipient: &RecipientRef) -> Result<Vec<String>, BoxError>;
}

/// The core's expansion of a recurrence rule (RulesCore.expand, D152),
/// which digests and briefs are dated by: given `{ anchor, rule, start,
/// timeZone, from, limit }`, the due instants of its occurrences, in
/// milliseconds since the epoch.
pub type Expand = Arc<dyn Fn(&Value) -> Vec<i64> + Send + Sync>;

/// What a notice says on a channel.
pub type Render = Arc<dyn Fn(&Values, &str) -> (String, String) + Send + Sync>;

/// The clock.
pub type Clock = Arc<dyn Fn() -> SystemTime + Send + Sync>;

/// The notifier's tables, by their types' names.
#[derive(Clone, Debug)]
pub(super) struct Parts {
    pub(super) inbox: String,
    pub(super) deliveries: String,
    routes: String,
    preferences: Option<String>,
    subscriptions: Option<String>,
    pub(super) trust: Option<String>,
    pub(super) replies: Option<String>,
    pub(super) identities: Option<String>,
    pub(super) push_devices: Option<String>,
}

#[derive(Clone)]
pub(super) struct Channel {
    pub(super) slot: String,
    pub(super) kind: String,
    pub(super) adapter: Arc<dyn ChannelAdapter>,
    pub(super) status: bool,
    pub(super) inbound: bool,
}

#[derive(Clone, Debug)]
struct Health {
    ok: bool,
    detail: Option<String>,
    at: SystemTime,
}

pub(super) struct Preference {
    pub(super) channels: Vec<String>,
    pub(super) quiet_start: Option<String>,
    pub(super) quiet_end: Option<String>,
    pub(super) time_zone: String,
    pub(super) digest: Option<String>,
}

/// An event the notifier routes, as a [`RoutedEvents`] hook takes it
/// (#1106): its id, its row's table (its type's name) and key, its kind,
/// its payload, and when it was raised, in Unix milliseconds.
#[derive(Clone, Debug, PartialEq)]
pub struct RoutedEvent {
    pub id: String,
    pub table: Option<String>,
    pub key: Option<String>,
    pub kind: String,
    pub payload: Values,
    pub at_ms: i64,
}

/// What a [`RoutedEvents`] hook runs in: the route's transaction, which
/// its writes commit with, and the notifier's reads of a row.
pub struct RoutedHost<'h, 't> {
    notifier: &'h Notifier,
    db: Db<'h, PoolTransaction<'t>>,
}

impl<'h, 't> RoutedHost<'h, 't> {
    /// Where the route's statements run, in its transaction.
    pub fn db(&self) -> Db<'h, PoolTransaction<'t>> {
        self.db
    }

    /// The notifier's clock.
    pub fn now(&self) -> SystemTime {
        self.notifier.now()
    }

    /// The row `key` of `table`, read as the system in the route's
    /// transaction; `None` for a row that is gone.
    pub async fn record(&self, table: &str, key: &str) -> Result<Option<Values>> {
        self.notifier.row_of(self.db, table, key).await
    }

    /// Whether `reader` reads the row `key` of `table` through its table's
    /// repository: a user by its id, a party or an agent through the
    /// grants it holds now, and the anonymous caller, `None`, as one.
    pub async fn reads(
        &self,
        reader: Option<&RecipientRef>,
        table: &str,
        key: &str,
    ) -> Result<bool> {
        self.notifier.row_read_by(self.db, reader, table, key).await
    }

    /// The permissions `reader` holds now, which a permission it recorded
    /// is narrowed to: a user's roles', where the database holds its
    /// users' roles or the app reads them ([`Notifier::with_permissions_of`]);
    /// `None` where nothing says.
    pub async fn current_permissions(&self, reader: &RecipientRef) -> Result<Option<Vec<String>>> {
        self.notifier.current_permissions(reader).await
    }
}

/// What the notifier hands each event it routes, in the route's
/// transaction, before it reads the routes (#1106): the bridge of a
/// database's events into the MCP event log ([`crate::mcp::McpEventBridge`]),
/// so an occurrence commits with the route or not at all. An error fails
/// the route, which the dispatch queue retries.
#[async_trait]
pub trait RoutedEvents: Send + Sync {
    async fn routed(&self, host: &RoutedHost<'_, '_>, event: &RoutedEvent) -> Result<(), BoxError>;
}

pub(super) struct Inner {
    tables: Store,
    queue: PartQueue<NoticeWork>,
    pub(super) definition: &'static Definition,
    pub(super) dispatch: QueueDefinition,
    pub(super) parts: Parts,
    providers: Arc<Providers>,
    replies: BTreeMap<String, BTreeMap<String, Arc<dyn ReplyAction>>>,
    default_channels: Vec<String>,
    address_kinds: BTreeMap<String, String>,
    render: Option<Render>,
    permissions_of: Option<Arc<dyn PermissionsOf>>,
    expand: Option<Expand>,
    pub(super) timeout_seconds: u64,
    retention_days: u64,
    pub(super) push_device_cap: usize,
    pub(super) push_device_failure_cap: i64,
    pub(super) zero_metadata_wake: bool,
    now: Option<Clock>,
    health: Mutex<HashMap<String, Health>>,
    pub(super) agents: Option<QueueDefinition>,
    pub(super) interpret_agent: Option<String>,
    events: Option<Arc<dyn RoutedEvents>>,
}

/// The notifier (D153). Build one with [`Notifier::new`] and its `with_`
/// methods, share it (it is cheap to clone), and run its dispatch queue's
/// worker with [`Notifier::worker_queue`] and [`Notifier::handle`].
#[derive(Clone)]
pub struct Notifier {
    pub(super) inner: Arc<Inner>,
}

impl fmt::Debug for Notifier {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Notifier")
            .field("parts", &self.inner.parts)
            .field("dispatch", &self.inner.dispatch.name)
            .finish_non_exhaustive()
    }
}

pub(super) fn text<'v>(row: &'v Values, member: &str) -> Option<&'v str> {
    row.get(member).and_then(Value::as_str)
}

pub(super) fn ordered(limit: u32, order: OrderBy) -> FindOptions {
    FindOptions {
        order_by: vec![order],
        ..many(limit)
    }
}

pub(super) fn ended(state: &str) -> bool {
    matches!(state, "failed" | "acknowledged" | "read")
}

fn state_order(state: &str) -> u8 {
    match state {
        "queued" => 0,
        "sent" => 1,
        "delivered" => 2,
        "read" => 3,
        "failed" => 4,
        _ => 5,
    }
}

pub(super) fn wire_state(state: crate::providers::DeliveryState) -> &'static str {
    use crate::providers::DeliveryState as S;
    match state {
        S::Queued | S::Sent => "sent",
        S::Delivered => "delivered",
        S::Read => "read",
        S::Failed => "failed",
    }
}

fn random_code() -> String {
    use aws_lc_rs::rand::SecureRandom as _;
    let mut bytes = [0u8; 4];
    let _ = aws_lc_rs::rand::SystemRandom::new().fill(&mut bytes);
    format!("{:06}", u32::from_be_bytes(bytes) % 1_000_000)
}

/// The id of a new event, hyphenated, as TypeScript's crypto.randomUUID.
pub(super) fn new_id() -> String {
    uuid::Uuid::new_v4().hyphenated().to_string()
}

/// A behavior's event (D104): its kind is the use's member, a dot and the
/// behavior's kind.
fn behavior_event(
    table: &str,
    member: &str,
    kind: &str,
    key: &str,
    payload: Option<&Value>,
) -> RaiseInput {
    RaiseInput {
        table: Some(table.to_owned()),
        key: Some(key.to_owned()),
        kind: format!("{member}.{kind}"),
        payload: payload.cloned().map(obj).unwrap_or_default(),
        ..RaiseInput::default()
    }
}

/// `reference.cleared` on the row that held a cleared reference (D154).
fn cleared_event(message: &Value) -> RaiseInput {
    let member = |name: &str| {
        message
            .get(name)
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_owned()
    };
    let mut payload = Values::new();
    payload.insert("targetTable".to_owned(), json!(member("targetTable")));
    payload.insert("targetKey".to_owned(), json!(member("targetKey")));
    payload.insert("role".to_owned(), json!(member("role")));
    RaiseInput {
        table: Some(member("holderTable")),
        key: Some(member("holderKey")),
        kind: "reference.cleared".to_owned(),
        payload,
        ..RaiseInput::default()
    }
}

impl Notifier {
    /// The notifier over `tables`, the database's repositories, with
    /// `dispatch`, its `@notifier("dispatch")` queue's descriptor. It
    /// refuses a database without the inbox, the deliveries or the routes.
    pub fn new(tables: impl Into<Store>, dispatch: QueueDefinition) -> Result<Self> {
        let tables: Store = tables.into();
        let definition = tables.definition()?;
        let queue = PartQueue::of(&tables, dispatch.clone())?;
        let part = |name: &str| {
            definition
                .tables
                .iter()
                .find(|table| table.notifier.as_deref() == Some(name))
                .map(|table| table.name.clone())
        };
        let required = |name: &str| {
            part(name).ok_or_else(|| {
                refused(format!(
                    "the notifier: the database has no @notifier(\"{name}\") table"
                ))
            })
        };
        let parts = Parts {
            inbox: required("inbox")?,
            deliveries: required("deliveries")?,
            routes: required("routes")?,
            preferences: part("preferences"),
            subscriptions: part("subscriptions"),
            trust: part("channelTrust"),
            replies: part("replies"),
            identities: part("channelIdentities"),
            push_devices: part("pushDevices"),
        };
        Ok(Self {
            inner: Arc::new(Inner {
                tables,
                queue,
                definition,
                dispatch,
                parts,
                providers: Arc::new(Providers::none()),
                replies: BTreeMap::new(),
                default_channels: vec![INAPP.to_owned()],
                address_kinds: BTreeMap::new(),
                render: None,
                permissions_of: None,
                expand: None,
                timeout_seconds: DEFAULT_DELIVERY_TIMEOUT_SECONDS,
                retention_days: DEFAULT_DELIVERY_RETENTION_DAYS,
                push_device_cap: super::DEFAULT_PUSH_DEVICE_CAP,
                push_device_failure_cap: super::DEFAULT_PUSH_DEVICE_FAILURE_CAP,
                zero_metadata_wake: false,
                now: None,
                health: Mutex::new(HashMap::new()),
                agents: None,
                interpret_agent: None,
                events: None,
            }),
        })
    }

    pub(super) fn edit(mut self, change: impl FnOnce(&mut Inner)) -> Self {
        if let Some(inner) = Arc::get_mut(&mut self.inner) {
            change(inner);
        }
        self
    }

    /// The notifier that hands each event it routes to `events`, in the
    /// route's transaction (#1106).
    #[must_use]
    pub fn with_routed_events(self, events: Arc<dyn RoutedEvents>) -> Self {
        self.edit(|inner| inner.events = Some(events))
    }

    /// The notifier sending on the channel slots `providers` configures
    /// (D159). Each `with_` method is for a notifier not yet cloned.
    #[must_use]
    pub fn with_providers(self, providers: Arc<Providers>) -> Self {
        self.edit(|inner| inner.providers = providers)
    }

    /// The notifier running `action` for a reply of `verb` to a notice of
    /// the event `kind` (or `*` for every kind).
    #[must_use]
    pub fn with_reply(
        self,
        kind: impl Into<String>,
        verb: impl Into<String>,
        action: Arc<dyn ReplyAction>,
    ) -> Self {
        let (kind, verb) = (kind.into(), verb.into());
        self.edit(|inner| {
            inner.replies.entry(kind).or_default().insert(verb, action);
        })
    }

    /// The channels a recipient with no preference row of any kind is
    /// sent on; `inapp` alone unless set.
    #[must_use]
    pub fn with_default_channels(self, channels: Vec<String>) -> Self {
        self.edit(|inner| inner.default_channels = channels)
    }

    /// The kind of address a channel kind sends to, beside email to email
    /// and sms to phone.
    #[must_use]
    pub fn with_address_kind(self, channel: impl Into<String>, kind: impl Into<String>) -> Self {
        let (channel, kind) = (channel.into(), kind.into());
        self.edit(|inner| {
            inner.address_kinds.insert(channel, kind);
        })
    }

    /// What a notice says on a channel: its subject and body.
    #[must_use]
    pub fn with_render(self, render: Render) -> Self {
        self.edit(|inner| inner.render = Some(render))
    }

    /// The permissions a user holds, read by the app.
    #[must_use]
    pub fn with_permissions_of(self, permissions_of: Arc<dyn PermissionsOf>) -> Self {
        self.edit(|inner| inner.permissions_of = Some(permissions_of))
    }

    /// The core's expansion of a recurrence rule, which digests and briefs
    /// are dated by.
    #[must_use]
    pub fn with_expand(self, expand: Expand) -> Self {
        self.edit(|inner| inner.expand = Some(expand))
    }

    /// How long a delivery an adapter reports on may go unreported.
    #[must_use]
    pub fn with_delivery_timeout(self, seconds: u64) -> Self {
        self.edit(|inner| inner.timeout_seconds = seconds)
    }

    /// How many days a delivery that ended is kept.
    #[must_use]
    pub fn with_delivery_retention_days(self, days: u64) -> Self {
        self.edit(|inner| inner.retention_days = days)
    }

    /// The agent dispatcher's request queue (D158, D193), its
    /// `@agents("requests")` queue's descriptor: a route's `{ agent }`
    /// recipient puts a run request about the event's record on it, in the
    /// routing transaction. Without it, such a recipient is logged and
    /// reaches no one.
    #[must_use]
    pub fn with_agents(self, requests: QueueDefinition) -> Self {
        self.edit(|inner| inner.agents = Some(requests))
    }

    /// A reply interpreter other than keywords (#602, #607, D158): a reply
    /// from a user's verified identity whose words name no verb a reply
    /// takes goes to a run of `agent`, through `with_agents`, acting for
    /// its sender; the run answers it with [`Notifier::reply_tool`], which
    /// the agent's definition lists. Keywords alone unless set.
    #[must_use]
    pub fn with_reply_interpreter(self, agent: impl Into<String>) -> Self {
        let agent = agent.into();
        self.edit(|inner| inner.interpret_agent = (!agent.is_empty()).then_some(agent))
    }

    /// The clock; the system's unless set, for a test.
    #[must_use]
    pub fn with_clock(self, now: Clock) -> Self {
        self.edit(|inner| inner.now = Some(now))
    }

    pub(super) fn now(&self) -> SystemTime {
        self.inner
            .now
            .as_ref()
            .map_or_else(SystemTime::now, |now| now())
    }

    pub(super) fn store(&self) -> &Store {
        &self.inner.tables
    }

    /// The dispatch queue's descriptor.
    pub fn dispatch(&self) -> &QueueDefinition {
        &self.inner.dispatch
    }

    /// The repositories over `client` as the system in the task's tenant
    /// (#923), with the keys of the encrypted fields.
    pub(super) fn sys<'c, C: PgClient>(
        &'c self,
        client: Db<'c, C>,
    ) -> Result<StoreRepositories<'c, C>> {
        let mut repositories = client.repositories(self.inner.definition)?.system_of_task();
        if let Some(keys) = self.inner.tables.keys() {
            repositories = repositories.with_keys(keys.as_ref());
        }
        Ok(repositories)
    }

    /// The repositories over `client` as `reader`, keeping to what it
    /// reads (D156), in the task's tenant (#923).
    pub(super) fn as_reader<'c, C: PgClient>(
        &'c self,
        client: Db<'c, C>,
        reader: &Principal,
    ) -> Result<StoreRepositories<'c, C>> {
        let mut repositories = client
            .repositories(self.inner.definition)?
            .acting(Some(reader.subject.clone()))
            .with_access(AccessCaller::of(Some(reader)))
            .in_tenant_of_task();
        if let Some(keys) = self.inner.tables.keys() {
            repositories = repositories.with_keys(keys.as_ref());
        }
        Ok(repositories)
    }

    pub(super) fn definition_of(
        &self,
        table: Option<&str>,
    ) -> Option<&'static super::super::Table> {
        let table = table?;
        self.inner
            .definition
            .tables
            .iter()
            .find(|t| t.name == table)
    }

    fn event_of(&self, table: Option<&str>, kind: &str) -> Option<&'static EventDefinition> {
        self.definition_of(table)?
            .events
            .iter()
            .find(|event| event.kind == kind)
    }

    fn address_kind_of(&self, channel: &str) -> String {
        self.inner
            .address_kinds
            .get(channel)
            .cloned()
            .unwrap_or_else(|| default_address_kind(channel).to_owned())
    }

    fn channel_kind_of_address(&self, kind: &str) -> String {
        if let Some((channel, _)) = self.inner.address_kinds.iter().find(|(_, a)| *a == kind) {
            return channel.clone();
        }
        match kind {
            "email" => "email".to_owned(),
            "phone" => "sms".to_owned(),
            other => other.to_owned(),
        }
    }

    /// The row `key` of `table`, read as the system in the task's tenant
    /// (#923): a tenant's row is gone to a task in no tenant.
    async fn row_of<C: PgClient>(
        &self,
        client: Db<'_, C>,
        table: &str,
        key: &str,
    ) -> Result<Option<Values>> {
        let def = self.inner.definition.table(table)?;
        let mut filter = Values::new();
        filter.insert(def.key.clone(), eq(key));
        match self
            .sys(client)?
            .table(table)?
            .find_one(Some(&filter), &FindOptions::default())
            .await
        {
            Err(Error::NoTenant(_)) => Ok(None),
            found => Ok(found?),
        }
    }

    // ---- channels ----

    pub(super) fn channels(&self) -> Vec<Channel> {
        let mut out = Vec::new();
        for configured in self
            .inner
            .providers
            .configured(Some(RuntimeInterface::Channel))
        {
            match self.inner.providers.channel(&configured.slot) {
                Ok(adapter) => {
                    let operations = self
                        .inner
                        .providers
                        .operations(&configured.slot)
                        .map(<[String]>::to_vec)
                        .unwrap_or_default();
                    out.push(Channel {
                        kind: adapter.kind().to_owned(),
                        slot: configured.slot.clone(),
                        adapter,
                        status: operations.iter().any(|op| op == "status"),
                        inbound: operations.iter().any(|op| op == "inbound"),
                    });
                }
                Err(err) => {
                    tracing::warn!(slot = %configured.slot, detail = %err, "a channel adapter could not be made");
                }
            }
        }
        out
    }

    async fn health_of(&self, channel: &Channel) -> Result<(bool, Option<String>)> {
        let now = self.now();
        let cached = self
            .inner
            .health
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .get(&channel.slot)
            .cloned();
        if let Some(cached) = &cached {
            let age = now.duration_since(cached.at).unwrap_or_default();
            if age < Duration::from_millis(HEALTH_TTL_MS) {
                return Ok((cached.ok, cached.detail.clone()));
            }
        }
        let (ok, detail) = match channel.adapter.health().await {
            Ok(answer) => (answer.ok, answer.detail),
            Err(err) => (false, Some(err.to_string())),
        };
        self.inner
            .health
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .insert(
                channel.slot.clone(),
                Health {
                    ok,
                    detail: detail.clone(),
                    at: now,
                },
            );
        if !ok && cached.as_ref().is_none_or(|c| c.ok) {
            self.alert_down(channel, detail.as_deref()).await?;
        }
        Ok((ok, detail))
    }

    /// A healthy channel of `kind`, preferring `slot`.
    async fn channel_of_kind(&self, kind: &str, slot: Option<&str>) -> Result<Option<Channel>> {
        let mut list: Vec<Channel> = self
            .channels()
            .into_iter()
            .filter(|c| c.kind == kind)
            .collect();
        list.sort_by_key(|c| Some(c.slot.as_str()) != slot);
        for channel in list {
            if self.health_of(&channel).await?.0 {
                return Ok(Some(channel));
            }
        }
        Ok(None)
    }

    async fn alert_down(&self, channel: &Channel, detail: Option<&str>) -> Result<()> {
        tracing::warn!(slot = %channel.slot, kind = %channel.kind, detail = detail.unwrap_or_default(), "channel down");
        // One alert while it is down: an alert of the slot not within the
        // hour stands.
        let hour_ago = self.now() - Duration::from_secs(3600);
        let mut filter = Values::new();
        filter.insert("eventKind".to_owned(), eq("channel.down"));
        filter.insert("subjectKey".to_owned(), eq(channel.slot.as_str()));
        filter.insert("createdAt".to_owned(), json!({ "gt": at_text(hour_ago) }));
        let recent = in_task_tenant!(self.store(), |db, _tenant| self
            .sys(db)?
            .table(&self.inner.parts.inbox)?
            .find_one(Some(&filter), &FindOptions::default())
            .await?);
        if recent.is_some() {
            return Ok(());
        }
        let mut payload = Values::new();
        payload.insert("slot".to_owned(), json!(channel.slot));
        payload.insert("channel".to_owned(), json!(channel.kind));
        if let Some(detail) = detail {
            payload.insert("detail".to_owned(), json!(detail));
        }
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        self.raise_in(
            tx.db(),
            RaiseInput {
                kind: "channel.down".to_owned(),
                key: Some(channel.slot.clone()),
                urgency: Some(URGENT.to_owned()),
                payload,
                ..RaiseInput::default()
            },
            false,
        )
        .await?;
        tx.commit().await?;
        Ok(())
    }

    // ---- raising ----

    /// Raises `input` in `client`'s transaction, the transaction of the
    /// change that caused it, and answers its id. A table's own event is one
    /// its `@event` declares; a kind it does not declare is refused, and the
    /// caller's transaction with it. `client` is a Postgres client or a
    /// [`Db`]; in a caller's own rusqlite transaction, use
    /// [`Notifier::raise_sqlite`].
    pub fn raise<'a, 'c: 'a>(
        &'a self,
        client: impl IntoDb<'c>,
        input: RaiseInput,
    ) -> DbFuture<'a, Result<String>> {
        let client = client.into_db();
        Box::pin(async move { self.raise_in(client, input, false).await })
    }

    /// Raises a behavior's event (D104), as its behavior worker's Workers
    /// method hands it: its kind is the use's member, a dot and the
    /// behavior's kind, which needs no declaration.
    pub fn from_behavior_event<'a, 'c: 'a>(
        &'a self,
        client: impl IntoDb<'c>,
        table: &str,
        member: &str,
        kind: &str,
        key: &str,
        payload: Option<&Value>,
    ) -> DbFuture<'a, Result<String>> {
        let client = client.into_db();
        let input = behavior_event(table, member, kind, key, payload);
        Box::pin(async move { self.raise_in(client, input, true).await })
    }

    /// Raises `reference.cleared` on the row that held a reference a
    /// target's delete cleared (D154), from the cleared queue's message:
    /// its `holderTable`, `holderKey`, `targetTable`, `targetKey` and
    /// `role`.
    pub fn cleared<'a, 'c: 'a>(
        &'a self,
        client: impl IntoDb<'c>,
        message: &Value,
    ) -> DbFuture<'a, Result<String>> {
        let client = client.into_db();
        let input = cleared_event(message);
        Box::pin(async move { self.raise_in(client, input, true).await })
    }

    /// [`Notifier::raise`] in the caller's own transaction on a SQLite
    /// file (#618): `connection` is the rusqlite transaction of the change
    /// that caused it, which the event's message commits with.
    #[cfg(feature = "sqlite")]
    pub fn raise_sqlite(
        &self,
        connection: &super::super::sqlite::rusqlite::Connection,
        input: RaiseInput,
    ) -> Result<String> {
        self.raise_on(connection, input, false)
    }

    /// [`Notifier::from_behavior_event`] in the caller's own transaction
    /// on a SQLite file: the behavior worker's, on its connection (D116).
    #[cfg(feature = "sqlite")]
    pub fn from_behavior_event_sqlite(
        &self,
        connection: &super::super::sqlite::rusqlite::Connection,
        table: &str,
        member: &str,
        kind: &str,
        key: &str,
        payload: Option<&Value>,
    ) -> Result<String> {
        self.raise_on(
            connection,
            behavior_event(table, member, kind, key, payload),
            true,
        )
    }

    /// [`Notifier::cleared`] in the caller's own transaction on a SQLite
    /// file.
    #[cfg(feature = "sqlite")]
    pub fn cleared_sqlite(
        &self,
        connection: &super::super::sqlite::rusqlite::Connection,
        message: &Value,
    ) -> Result<String> {
        self.raise_on(connection, cleared_event(message), true)
    }

    #[cfg(feature = "sqlite")]
    fn raise_on(
        &self,
        connection: &super::super::sqlite::rusqlite::Connection,
        input: RaiseInput,
        undeclared: bool,
    ) -> Result<String> {
        let row = match self.raise_row(&input, undeclared)? {
            Some((table, key)) => {
                let def = self.inner.definition.table(&table)?;
                let mut filter = Values::new();
                filter.insert(def.key.clone(), eq(key.as_str()));
                let mut repositories =
                    super::super::sqlite::Repositories::new(connection, self.inner.definition)?
                        .as_system();
                if let Some(tenant) = self.store().task_tenant()? {
                    repositories = repositories.with_tenant(tenant);
                }
                if let Some(keys) = self.inner.tables.keys() {
                    repositories = repositories.with_keys(keys.as_ref());
                }
                repositories
                    .table(&table)?
                    .find_one(Some(&filter), &FindOptions::default())?
            }
            None => None,
        };
        let (work, id) = self.raise_work(input, row)?;
        crate::queue::sqlite::enqueue_sqlite_in(
            connection,
            &self.inner.dispatch,
            &work,
            Duration::ZERO,
        )?;
        Ok(id)
    }

    pub(crate) async fn raise_in<C: PgClient>(
        &self,
        client: Db<'_, C>,
        input: RaiseInput,
        undeclared: bool,
    ) -> Result<String> {
        let row = match self.raise_row(&input, undeclared)? {
            Some((table, key)) => self.row_of(client, &table, &key).await?,
            None => None,
        };
        let (work, id) = self.raise_work(input, row)?;
        client
            .enqueue(&self.inner.dispatch, &work, Duration::ZERO)
            .await?;
        Ok(id)
    }

    /// Refuses an event of no table of the database, or one its table
    /// does not declare (unless `undeclared`), and answers the row whose
    /// members its payload reads, when it reads any.
    fn raise_row(&self, input: &RaiseInput, undeclared: bool) -> Result<Option<(String, String)>> {
        let definition = self.definition_of(input.table.as_deref());
        if let Some(table) = &input.table {
            if definition.is_none() {
                return Err(refused(format!(
                    "raise: {table} is no table of the database"
                )));
            }
        }
        let declared = self.event_of(input.table.as_deref(), &input.kind);
        if let Some(table) = &input.table {
            if declared.is_none() && !undeclared {
                return Err(refused(format!(
                    "raise: {table} declares no event {}; declare it with @event",
                    input.kind
                )));
            }
        }
        Ok(match (declared, &input.key, definition) {
            (Some(declared), Some(key), Some(def)) if !declared.payload.is_empty() => {
                Some((def.name.clone(), key.clone()))
            }
            _ => None,
        })
    }

    /// The route step of `input`, its payload's declared members read
    /// from `row`, and the event's id.
    fn raise_work(&self, input: RaiseInput, row: Option<Values>) -> Result<(NoticeWork, String)> {
        let event = self.raised_event(input, row);
        let id = same_id(&event.id);
        let mut work = NoticeWork::step("route");
        work.event = Some(serde_json::to_value(&event).map_err(failed)?);
        Ok((work, id))
    }

    /// Raises the event of a raise step (#824), which an `@event`'s raise
    /// trigger put on the dispatch queue with a new event id, the table,
    /// the row's key and the kind: as [`Notifier::raise`] would, its
    /// payload read from the row as it is now, and routed at once. Its id
    /// is the step's, so a step that runs again routes the same event,
    /// which holds one notice per recipient.
    async fn raise_step(&self, event: Option<Value>) -> Result<()> {
        let event = event.unwrap_or(Value::Null);
        let text = |member: &str| match event.get(member) {
            Some(Value::String(s)) if !s.is_empty() => Some(s.clone()),
            Some(Value::Number(n)) => Some(n.to_string()),
            _ => None,
        };
        let (Some(id), Some(table), Some(key), Some(kind)) =
            (text("id"), text("table"), text("key"), text("kind"))
        else {
            return Err(refused(format!(
                "a raise step names no id, table, key and kind: {event}"
            )));
        };
        let input = RaiseInput {
            id: Some(id),
            ..RaiseInput::of(table, same_id(&key), kind)
        };
        let row = match self.raise_row(&input, false)? {
            Some((table, key)) => {
                in_task_tenant!(self.store(), |db, _tenant| self
                    .row_of(db, &table, &key)
                    .await?)
            }
            None => None,
        };
        self.route(self.raised_event(input, row)).await
    }

    /// The event `input` raises, its payload's declared members read from
    /// `row`.
    fn raised_event(&self, input: RaiseInput, row: Option<Values>) -> RaisedEvent {
        let mut payload = Values::new();
        if let Some(declared) = self.event_of(input.table.as_deref(), &input.kind) {
            if input.key.is_some() {
                for field in &declared.payload {
                    payload.insert(
                        field.clone(),
                        row.as_ref()
                            .and_then(|row| row.get(field))
                            .cloned()
                            .unwrap_or(Value::Null),
                    );
                }
            }
        }
        payload.extend(input.payload);
        RaisedEvent {
            id: input.id.unwrap_or_else(new_id),
            table: input.table,
            key: input.key,
            kind: input.kind,
            urgency: input.urgency,
            payload,
            at: millis(self.now()),
        }
    }

    // ---- recipients ----

    fn has_table(&self, name: &str) -> bool {
        self.inner.definition.tables.iter().any(|t| t.name == name)
    }

    /// The permissions a user holds: its roles', through the
    /// `UserRoleGrant` table, in the task's tenant where they are a
    /// tenant's (#923), and none with no tenant.
    async fn permissions_of(&self, recipient: &RecipientRef) -> Result<Vec<String>> {
        if let Some(of) = &self.inner.permissions_of {
            return of.permissions_of(recipient).await.map_err(failed);
        }
        if recipient.kind != "user" || !self.has_table("UserRoleGrant") {
            return Ok(Vec::new());
        }
        Ok(in_task_tenant!(self.store(), |db, tenant| {
            let system = self.sys(db)?.system_in(tenant);
            user_permissions(&system, &recipient.id).await?
        }))
    }

    /// The principal a recipient reads as (D156): a user by its id, a
    /// party or an agent with its active grants, in the task's tenant where
    /// they are a tenant's (#923), and none with no tenant.
    pub(super) async fn reader_of(&self, recipient: &RecipientRef) -> Result<Principal> {
        let kind = recipient.principal_kind();
        if kind == PrincipalKind::User {
            return Ok(in_task_tenant!(self.store(), |db, _tenant| self
                .user_reader(db, recipient)
                .await?));
        }
        let grants = in_task_tenant!(self.store(), |db, tenant| {
            let system = self.sys(db)?.system_in(tenant);
            self.grants_as(&system, &recipient.id).await?
        });
        let mut reader = Principal::new(recipient.id.as_str(), Vec::<String>::new())
            .of_kind(kind)
            .with_grants(grants);
        // A notice for an agent run does not say whom the run acts for,
        // who may be a guest, so it reads as one (#1360).
        reader.guest = kind == PrincipalKind::Agent && may_have_guests(self.inner.definition);
        Ok(reader)
    }

    /// The principal the user `recipient` reads as, read on `client`: a
    /// guest where they are one now (#1360), who is not told of a row that
    /// is every member's.
    async fn user_reader<C: PgClient>(
        &self,
        client: Db<'_, C>,
        recipient: &RecipientRef,
    ) -> Result<Principal> {
        let mut reader = Principal::new(recipient.id.as_str(), Vec::<String>::new());
        reader.guest = standing_of(&self.sys(client)?, &recipient.id).await?.guest;
        Ok(reader)
    }

    /// The principal `recipient` acts as when it answers a notice, holding
    /// `permissions`: a guest where [`Self::reader_of`] says so (#1360).
    async fn answering(
        &self,
        recipient: &RecipientRef,
        permissions: Vec<String>,
    ) -> Result<Principal> {
        let kind = recipient.principal_kind();
        let mut principal = Principal::new(recipient.id.as_str(), permissions).of_kind(kind);
        principal.guest = match kind {
            PrincipalKind::User => in_task_tenant!(self.store(), |db, _tenant| {
                standing_of(&self.sys(db)?, &recipient.id).await?.guest
            }),
            PrincipalKind::Agent => may_have_guests(self.inner.definition),
            _ => false,
        };
        Ok(principal)
    }

    /// Whether `recipient` has left the task's tenant (#1360): whatever list
    /// still names them, they are told of none of its rows, as their own
    /// request is refused. Nobody has where the database keeps no members.
    async fn has_left<C: PgClient>(
        &self,
        client: Db<'_, C>,
        recipient: &RecipientRef,
    ) -> Result<bool> {
        Ok(recipient.principal_kind() == PrincipalKind::User
            && !standing_of(&self.sys(client)?, &recipient.id).await?.member)
    }

    /// The reach of each active grant of `holder`, read through `sys`, the
    /// system's repositories.
    async fn grants_as<C: PgClient>(
        &self,
        sys: &StoreRepositories<'_, C>,
        holder: &str,
    ) -> Result<Vec<GrantReach>> {
        match grant_access(sys, holder, None, self.now()).await {
            Err(Error::NoTenant(_)) => Ok(Vec::new()),
            found => Ok(found?.grants),
        }
    }

    /// [`Self::reader_of`] with the teams it is a member of now, on a
    /// database with `@teamMembers` (#735, #1167): read on `client`, in
    /// its transaction when it is one, as [`crate::access::TeamAuthenticator`]
    /// reads a caller's on every call, so a row whose audience names a
    /// team is read by its members, and no longer by one removed from it.
    async fn reader_in<C: PgClient>(
        &self,
        client: Db<'_, C>,
        recipient: &RecipientRef,
    ) -> Result<Principal> {
        let principal = if recipient.principal_kind() == PrincipalKind::User {
            self.user_reader(client, recipient).await?
        } else {
            self.reader_of(recipient).await?
        };
        let tenant = self.store().task_tenant()?;
        Ok(with_teams_now(client, self.inner.definition, tenant.as_ref(), principal).await?)
    }

    /// Whether `reader` reads the row `key` of `table` through its table's
    /// repository (#1106): a user by its id and the teams it is a member
    /// of now, a party or an agent through the grants it holds now, and
    /// the anonymous caller, `None`, as one. A tenant's row is read in the
    /// task's tenant (#923), and by no one with no tenant.
    pub async fn reads_row(
        &self,
        reader: Option<&RecipientRef>,
        table: &str,
        key: &str,
    ) -> Result<bool> {
        Ok(in_task_tenant!(self.store(), |db, _tenant| {
            self.row_read_by(db, reader, table, key).await?
        }))
    }

    async fn row_read_by<C: PgClient>(
        &self,
        client: Db<'_, C>,
        reader: Option<&RecipientRef>,
        table: &str,
        key: &str,
    ) -> Result<bool> {
        let Some(def) = self.definition_of(Some(table)) else {
            return Ok(false);
        };
        let repositories = match reader {
            Some(reader) => {
                if self.has_left(client, reader).await? {
                    return Ok(false);
                }
                let principal = self.reader_in(client, reader).await?;
                self.as_reader(client, &principal)?
            }
            None => {
                let mut repositories = client
                    .repositories(self.inner.definition)?
                    .with_access(AccessCaller::anonymous())
                    .in_tenant_of_task();
                if let Some(keys) = self.inner.tables.keys() {
                    repositories = repositories.with_keys(keys.as_ref());
                }
                repositories
            }
        };
        let mut filter = Values::new();
        filter.insert(def.key.clone(), eq(key));
        let found = match repositories.table(&def.name) {
            Ok(repository) => repository
                .find_one(Some(&filter), &FindOptions::default())
                .await
                .ok()
                .flatten(),
            Err(_) => None,
        };
        Ok(found.is_some())
    }

    /// The permissions `reader` holds now (#1106): the app's
    /// [`PermissionsOf`], or a user's roles' where the database holds its
    /// users' roles; `None` where nothing says.
    async fn current_permissions(&self, reader: &RecipientRef) -> Result<Option<Vec<String>>> {
        if self.inner.permissions_of.is_none()
            && (reader.kind != "user" || !self.has_table("UserRoleGrant"))
        {
            return Ok(None);
        }
        self.permissions_of(reader).await.map(Some)
    }

    /// Whether `recipient` reads the event's record, through its table's
    /// repository as the recipient.
    async fn reads<C: PgClient>(
        &self,
        client: Db<'_, C>,
        recipient: &RecipientRef,
        table: Option<&str>,
        key: Option<&str>,
    ) -> Result<bool> {
        let (Some(table), Some(key)) = (table, key) else {
            return Ok(true);
        };
        let Some(def) = self.definition_of(Some(table)) else {
            return Ok(false);
        };
        // With the teams they are in, as they read the row themselves: a
        // page shared with a team is each of its members' (#1348).
        let reader = self.reader_in(client, recipient).await?;
        let repositories = self.as_reader(client, &reader)?;
        let mut filter = Values::new();
        filter.insert(def.key.clone(), eq(key));
        let found = match repositories.table(&def.name) {
            Ok(repository) => repository
                .find_one(Some(&filter), &FindOptions::default())
                .await
                .ok()
                .flatten(),
            Err(_) => None,
        };
        Ok(found.is_some())
    }

    fn path_table_of(def: &super::super::Table) -> PathTable {
        let relations = def
            .relations
            .iter()
            .map(|r| {
                let column = def
                    .columns
                    .iter()
                    .find(|c| c.relation.is_some() && c.field == r.field)
                    .map_or_else(|| format!("{}Id", r.field), |c| c.name.clone());
                PathRelation {
                    field: r.field.clone(),
                    column,
                    target: r.target.clone(),
                }
            })
            .collect();
        PathTable {
            key: def.key.clone(),
            relations,
        }
    }

    /// The principals a path of the record names: each middle step a to-one
    /// relation, the last an own field of ids or a to-one relation named by
    /// either its field name or its key member (#808).
    async fn follow_path<C: PgClient>(
        &self,
        client: Db<'_, C>,
        event: &RaisedEvent,
        path: &str,
    ) -> Result<Vec<String>> {
        let (Some(table), Some(key)) = (&event.table, &event.key) else {
            return Ok(Vec::new());
        };
        let Some(steps) = split_recipient_path(path) else {
            return Ok(Vec::new());
        };
        let Some(mut def) = self.definition_of(Some(table)) else {
            return Ok(Vec::new());
        };
        let mut row = self.row_of(client, &def.name, key).await?;
        let target_key_of = |target: &str| {
            self.definition_of(Some(target))
                .map_or_else(|| "id".to_owned(), |t| t.key.clone())
        };
        for (i, step) in steps.iter().enumerate() {
            let Some(current) = row.take() else {
                return Ok(Vec::new());
            };
            let table_meta = Self::path_table_of(def);
            if i == steps.len() - 1 {
                return Ok(read_path_recipients(
                    &table_meta,
                    &current,
                    step,
                    target_key_of,
                ));
            }
            let Some((next_table, next_key)) =
                step_path_relation(&table_meta, &current, step, target_key_of)
            else {
                return Ok(Vec::new());
            };
            let Some(target) = self.definition_of(Some(&next_table)) else {
                return Ok(Vec::new());
            };
            def = target;
            row = self.row_of(client, &def.name, &next_key).await?;
        }
        Ok(Vec::new())
    }

    // role_holders is the users who hold the role named role.
    async fn role_holders<C: PgClient>(
        &self,
        client: Db<'_, C>,
        role: &str,
    ) -> Result<Vec<RecipientRef>> {
        let Some(roles) = user_roles_table(self.inner.definition) else {
            return Ok(Vec::new());
        };
        let tenant = self.store().task_tenant()?;
        let sys = self.sys(client)?.system_in(tenant.as_ref());
        let mut by_name = Values::new();
        by_name.insert("name".to_owned(), eq(role));
        let row = match sys
            .table(&roles.name)?
            .find_one(Some(&by_name), &FindOptions::default())
            .await
        {
            Err(Error::NoTenant(_)) => return Ok(Vec::new()),
            found => found?,
        };
        let Some(id) = row
            .as_ref()
            .and_then(|row| row.get("id"))
            .and_then(Value::as_str)
        else {
            return Ok(Vec::new());
        };
        let mut filter = Values::new();
        filter.insert("roleId".to_owned(), eq(id));
        let grants = match sys
            .table("UserRoleGrant")?
            .find_many(Some(&filter), &many(10_000))
            .await
        {
            Err(Error::NoTenant(_)) => return Ok(Vec::new()),
            found => found?,
        };
        Ok(grants
            .rows
            .iter()
            .map(|grant| RecipientRef::user(string(grant, "userId")))
            .collect())
    }

    // payload_principals is the principals a member of the event's payload
    // names (#713), a string or a list: each a user's id, and role:<name>
    // the role's holders. A Comments event's subjects.
    async fn payload_principals<C: PgClient>(
        &self,
        client: Db<'_, C>,
        event: &RaisedEvent,
        member: &str,
    ) -> Result<Vec<RecipientRef>> {
        let named: Vec<String> = match event.payload.get(member) {
            Some(Value::String(subject)) => vec![subject.clone()],
            Some(Value::Array(items)) => items
                .iter()
                .filter_map(Value::as_str)
                .map(str::to_owned)
                .collect(),
            _ => Vec::new(),
        };
        let mut out = Vec::new();
        for subject in named.iter().filter(|subject| !subject.is_empty()) {
            match subject.strip_prefix(ROLE_SUBJECT) {
                Some(role) => out.extend(self.role_holders(client, role).await?),
                None => out.push(RecipientRef::user(subject.clone())),
            }
        }
        Ok(out)
    }

    /// Whether `subject` is a user's id (#825): a UUID that keys a row of
    /// the database's User table, the `UserCredential` table's `user`
    /// relation's target, read as the system; with no User table, a UUID.
    async fn is_user<C: PgClient>(&self, client: Db<'_, C>, subject: &str) -> Result<bool> {
        if crate::uuid62::parse_uuid(subject).is_none() {
            return Ok(false);
        }
        let users = self
            .definition_of(Some(CREDENTIAL_TABLE))
            .and_then(|credentials| credentials.relation_target("user"))
            .filter(|users| self.has_table(users));
        let Some(users) = users else {
            return Ok(true);
        };
        Ok(self.row_of(client, users, subject).await?.is_some())
    }

    /// The users seated in `seat` of the event's record (#825): the
    /// subjects its table's Seats lists, through an occupant row or the
    /// seat's fromField, read through Seats' own `listSeats` as the system
    /// over the store's core. A table that implements no Seats or has no
    /// such seat reaches no one, and a subject that is no user's id is
    /// passed over; each is logged.
    async fn seat_holders<'t>(
        &self,
        client: Db<'_, PoolTransaction<'t>>,
        event: &RaisedEvent,
        seat: &str,
    ) -> Result<Vec<RecipientRef>> {
        let (Some(table), Some(key)) = (&event.table, &event.key) else {
            return Ok(Vec::new());
        };
        let has_seat = self
            .definition_of(Some(table))
            .and_then(|def| def.seats.as_ref())
            .is_some_and(|seats| seats.seats.contains_key(seat));
        if !has_seat {
            tracing::warn!(
                subject_table = %table,
                seat = %seat,
                "a route names a seat its record has none of"
            );
            return Ok(Vec::new());
        }
        let listed = self
            .sys(client)?
            .with_rules_of(self.store())
            .table(table)?
            .operation(
                SEATS_MEMBER,
                "listSeats",
                &key.as_str().into(),
                &json!({ "seat": seat }),
                &none(),
            )
            .await;
        let listed = match listed {
            Ok(listed) => listed,
            // A record deleted since it raised the event holds no one.
            Err(Error::NotFound(_)) => return Ok(Vec::new()),
            Err(err) => return Err(err.into()),
        };
        let mut out = Vec::new();
        for subject in listed
            .get("items")
            .and_then(Value::as_array)
            .into_iter()
            .flatten()
            .filter_map(|item| item.get("subject").and_then(Value::as_str))
        {
            if self.is_user(client, subject).await? {
                out.push(RecipientRef::user(subject.to_owned()));
            } else {
                tracing::warn!(
                    subject_table = %table,
                    subject_key = %key,
                    seat = %seat,
                    subject = %subject,
                    "a seated subject is no user, and is passed over"
                );
            }
        }
        Ok(out)
    }

    async fn recipients_of<'t>(
        &self,
        client: Db<'_, PoolTransaction<'t>>,
        event: &RaisedEvent,
        specs: &[Value],
    ) -> Result<Vec<RecipientRef>> {
        let mut out = Vec::new();
        for spec in specs {
            if let Some(path) = spec.get("path").and_then(Value::as_str) {
                for id in self.follow_path(client, event, path).await? {
                    out.push(RecipientRef::user(id));
                }
            } else if let Some(member) = spec.get("payload").and_then(Value::as_str) {
                out.extend(self.payload_principals(client, event, member).await?);
            } else if let Some(principal) = spec.get("principal").and_then(Value::as_str) {
                out.push(RecipientRef {
                    kind: spec
                        .get("kind")
                        .and_then(Value::as_str)
                        .unwrap_or("user")
                        .to_owned(),
                    id: principal.to_owned(),
                    table: None,
                });
            } else if let Some(role) = spec.get("role").and_then(Value::as_str) {
                out.extend(self.role_holders(client, role).await?);
            } else if let Some(party) = spec.get("party") {
                out.push(RecipientRef {
                    kind: "party".to_owned(),
                    id: party
                        .get("key")
                        .and_then(Value::as_str)
                        .unwrap_or_default()
                        .to_owned(),
                    table: party
                        .get("table")
                        .and_then(Value::as_str)
                        .map(str::to_owned),
                });
            } else if let Some(seat) = spec.get("seat").and_then(Value::as_str) {
                out.extend(self.seat_holders(client, event, seat).await?);
            }
        }
        let mut seen = BTreeSet::new();
        out.retain(|r| seen.insert(format!("{}:{}", r.kind, same_id(&r.id))));
        Ok(out)
    }

    // ---- preferences ----

    pub(super) async fn preference_of<C: PgClient>(
        &self,
        client: Db<'_, C>,
        recipient: &RecipientRef,
        kind: &str,
        urgency: &str,
    ) -> Result<Preference> {
        // A delivery retry, push wake or digest reads current preferences.
        self.preference_with(client, recipient, kind, urgency, &mut None)
            .await
    }

    async fn preference_with<C: PgClient>(
        &self,
        client: Db<'_, C>,
        recipient: &RecipientRef,
        kind: &str,
        urgency: &str,
        everyone: &mut Option<Vec<Values>>,
    ) -> Result<Preference> {
        let fallback = Preference {
            channels: self.inner.default_channels.clone(),
            quiet_start: None,
            quiet_end: None,
            time_zone: "UTC".to_owned(),
            digest: None,
        };
        let Some(preferences) = &self.inner.parts.preferences else {
            return Ok(fallback);
        };
        let sys = self.sys(client)?;
        let prefs = sys.table(preferences)?;
        let mut own = Values::new();
        own.insert("principal".to_owned(), eq(recipient.id.as_str()));
        let rows = prefs.find_many(Some(&own), &many(100)).await?.rows;
        let shared = match everyone {
            Some(rows) => rows,
            None => {
                let filter = obj(json!({"principal": {"isNull": true}}));
                everyone.insert(prefs.find_many(Some(&filter), &many(100)).await?.rows)
            }
        };
        let score = |row: &Values| -> i64 {
            let principal = if row.get("principal").is_some_and(|p| !p.is_null()) {
                4
            } else {
                0
            };
            let event = match text(row, "eventKind") {
                Some(k) if k == kind => 2,
                Some("*") => 0,
                _ => -100,
            };
            let urgent = match text(row, "urgency") {
                Some(u) if u == urgency => 1,
                Some("*") => 0,
                _ => -100,
            };
            principal + event + urgent
        };
        // The most specific row wins; of rows alike, the first read.
        let mut best: Option<(i64, &Values)> = None;
        for row in rows.iter().chain(shared.iter()) {
            let s = score(row);
            if s >= 0 && best.is_none_or(|(b, _)| s > b) {
                best = Some((s, row));
            }
        }
        let Some((_, best)) = best else {
            return Ok(fallback);
        };
        Ok(Preference {
            channels: strings(best.get("channels")).unwrap_or(fallback.channels),
            quiet_start: text(best, "quietStart").map(str::to_owned),
            quiet_end: text(best, "quietEnd").map(str::to_owned),
            time_zone: text(best, "timeZone").unwrap_or("UTC").to_owned(),
            digest: text(best, "digest").map(str::to_owned),
        })
    }

    /// The channels a notice goes out on: its preference's, the in-app
    /// inbox left out, since every notice reaches it.
    fn outward(list: &[String]) -> Vec<String> {
        list.iter().filter(|c| *c != INAPP).cloned().collect()
    }

    // ---- notices and deliveries ----

    fn render(&self, notice: &Values, channel: &str) -> (String, String) {
        if let Some(render) = &self.inner.render {
            return render(notice, channel);
        }
        let reference = number(notice, "reference");
        let title = string(notice, "title");
        let ask = if text(notice, "urgency") == Some(URGENT) {
            format!(" Reply ACK {reference} to acknowledge.")
        } else {
            String::new()
        };
        let body = match text(notice, "body") {
            Some(body) if !body.is_empty() => format!(" {body}"),
            _ => String::new(),
        };
        let text = if channel == "email" {
            format!("{title}{body}\n\nReference {reference}.{ask}")
        } else {
            format!("#{reference} {title}{body}{ask}")
        };
        (title, text)
    }

    async fn notice_title<C: PgClient>(
        &self,
        client: Db<'_, C>,
        event: &RaisedEvent,
    ) -> Result<String> {
        let mut title = match &event.key {
            Some(key) => format!("{} {key}", event.kind),
            None => event.kind.clone(),
        };
        if let (Some(declared), Some(table), Some(key)) = (
            self.event_of(event.table.as_deref(), &event.kind),
            &event.table,
            &event.key,
        ) {
            if let Some(field) = &declared.title {
                if let Some(row) = self.row_of(client, table, key).await? {
                    match row.get(field) {
                        None | Some(Value::Null) => {}
                        Some(Value::String(s)) => title = s.clone(),
                        Some(other) => title = other.to_string(),
                    }
                }
            }
        }
        Ok(title)
    }

    async fn create_notice<C: PgClient>(
        &self,
        client: Db<'_, C>,
        recipient: &RecipientRef,
        event: &RaisedEvent,
        urgency: &str,
        route: &str,
        cached_title: &mut Option<String>,
    ) -> Result<Option<Values>> {
        let inbox = &self.inner.parts.inbox;
        let mut existing = Values::new();
        existing.insert("eventId".to_owned(), eq(event.id.as_str()));
        existing.insert("recipient".to_owned(), eq(recipient.id.as_str()));
        if self
            .sys(client)?
            .table(inbox)?
            .find_one(Some(&existing), &FindOptions::default())
            .await?
            .is_some()
        {
            return Ok(None);
        }
        let title = match cached_title {
            Some(title) => title,
            None => cached_title.insert(self.notice_title(client, event).await?),
        };
        let mut attempt = 0;
        loop {
            // The reference is the recipient's next: a concurrent notice of
            // theirs that took it first is met by the unique index, and the
            // notice tries the next one, in a savepoint so the caller's
            // transaction holds.
            client.batch_execute("SAVEPOINT notifier_notice").await?;
            let created = async {
                let sys = self.sys(client)?;
                let box_ = sys.table(inbox)?;
                let mut mine = Values::new();
                mine.insert("recipient".to_owned(), eq(recipient.id.as_str()));
                let last = box_
                    .find_one(Some(&mine), &ordered(1, OrderBy::desc("reference")))
                    .await?;
                let reference = last.as_ref().map_or(0, |l| number(l, "reference")) + 1;
                let input = obj(json!({
                    "recipient": recipient.id,
                    "recipientKind": recipient.kind,
                    "reference": reference,
                    "eventId": event.id,
                    "eventKind": event.kind,
                    "urgency": urgency,
                    "subjectTable": event.table,
                    "subjectKey": event.key,
                    "title": title,
                    "payload": Value::Object(event.payload.clone()),
                    "route": route,
                    "state": if urgency == RECORD { "read" } else { "unread" },
                }));
                Ok::<_, NotifierError>(box_.create_one(&input).await?)
            }
            .await;
            match created {
                Ok(row) => {
                    client
                        .batch_execute("RELEASE SAVEPOINT notifier_notice")
                        .await?;
                    return Ok(Some(row));
                }
                Err(err) => {
                    client
                        .batch_execute("ROLLBACK TO SAVEPOINT notifier_notice")
                        .await?;
                    attempt += 1;
                    if attempt >= 5 {
                        return Err(err);
                    }
                }
            }
        }
    }

    async fn queue_delivery<C: PgClient>(
        &self,
        client: Db<'_, C>,
        notice: &Values,
        recipient: &RecipientRef,
        channel: &str,
        attempt: i64,
        delay: u64,
    ) -> Result<()> {
        let due = self.now() + Duration::from_secs(delay);
        let input = obj(json!({
            "notice": notice.get("id"),
            "purpose": "notice",
            "recipient": recipient.id,
            "channelKind": channel,
            "attempt": attempt,
            "state": "queued",
            "dueAt": at_text(due),
        }));
        let delivery = self
            .sys(client)?
            .table(&self.inner.parts.deliveries)?
            .create_one(&input)
            .await?;
        let mut work = NoticeWork::step("deliver");
        work.delivery = Some(string(&delivery, "id"));
        client
            .enqueue(&self.inner.dispatch, &work, Duration::from_secs(delay))
            .await?;
        Ok(())
    }

    fn next_digest_at(&self, preference: &Preference) -> Result<Option<i64>> {
        let (Some(rule), Some(expand)) = (&preference.digest, &self.inner.expand) else {
            return Ok(None);
        };
        let at = self.now();
        let (_, _, date) = wall_in_zone(at, &preference.time_zone)?;
        let input = json!({
            "anchor": "calendar",
            "rule": rule,
            "start": format!("{date}T00:00"),
            "timeZone": preference.time_zone,
            "from": millis(at),
            "limit": 1,
        });
        Ok(expand(&input).first().copied())
    }

    /// Sends `notice` to `recipient` as its urgency says: now, after quiet
    /// hours, in the next digest, or not at all.
    async fn dispatch_notice<C: PgClient>(
        &self,
        client: Db<'_, C>,
        notice: &Values,
        recipient: &RecipientRef,
        urgency: &str,
        everyone: &mut Option<Vec<Values>>,
    ) -> Result<()> {
        if urgency == RECORD {
            return Ok(());
        }
        let preference = self
            .preference_with(
                client,
                recipient,
                text(notice, "eventKind").unwrap_or_default(),
                urgency,
                everyone,
            )
            .await?;
        let list = Self::outward(&preference.channels);
        if urgency == DIGEST {
            if let Some(at) = self.next_digest_at(&preference)? {
                let mut waiting = Values::new();
                waiting.insert("recipient".to_owned(), eq(recipient.id.as_str()));
                waiting.insert("urgency".to_owned(), eq(DIGEST));
                waiting.insert("digestedAt".to_owned(), json!({ "isNull": true }));
                waiting.insert("id".to_owned(), json!({ "ne": notice.get("id") }));
                let others = self
                    .sys(client)?
                    .table(&self.inner.parts.inbox)?
                    .find_many(Some(&waiting), &many(1))
                    .await?;
                if others.rows.is_empty() {
                    let delay = u64::try_from((at - millis(self.now())).max(0)).unwrap_or(0);
                    let mut work = NoticeWork::step("digest");
                    work.recipient = Some(recipient.id.clone());
                    client
                        .enqueue(
                            &self.inner.dispatch,
                            &work,
                            Duration::from_secs(delay.div_ceil(1000)),
                        )
                        .await?;
                }
                return Ok(());
            }
        }
        let Some(first) = list.first() else {
            return Ok(());
        };
        let delay = if urgency == URGENT {
            0
        } else {
            quiet_delay_at(
                self.now(),
                &preference.time_zone,
                preference.quiet_start.as_deref(),
                preference.quiet_end.as_deref(),
            )?
        };
        self.queue_delivery(client, notice, recipient, first, 1, delay)
            .await
    }

    async fn route(&self, event: RaisedEvent) -> Result<()> {
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        if let Some(events) = &self.inner.events {
            let host = RoutedHost {
                notifier: self,
                db: tx.db(),
            };
            let routed = RoutedEvent {
                id: event.id.clone(),
                table: event.table.clone(),
                key: event.key.clone(),
                kind: event.kind.clone(),
                payload: event.payload.clone(),
                at_ms: event.at,
            };
            events
                .routed(&host, &routed)
                .await
                .map_err(|err| failed(format!("the routed event {}: {err}", event.kind)))?;
        }
        let mut filter = Values::new();
        filter.insert("enabled".to_owned(), eq(true));
        filter.insert("eventKind".to_owned(), json!({ "in": [event.kind, "*"] }));
        let candidates = self
            .sys(tx.db())?
            .table(&self.inner.parts.routes)?
            .find_many(Some(&filter), &many(1000))
            .await?
            .rows;
        for row in candidates {
            if self.route_matches(tx.db(), &event, &row).await? {
                self.route_by(tx.db(), &event, &row).await?;
            }
        }
        tx.commit().await?;
        Ok(())
    }

    /// Whether a route's table and filter match the event's record.
    async fn route_matches<C: PgClient>(
        &self,
        client: Db<'_, C>,
        event: &RaisedEvent,
        row: &Values,
    ) -> Result<bool> {
        if let Some(table) = text(row, "subjectTable") {
            if Some(table) != event.table.as_deref() {
                return Ok(false);
            }
        }
        let (Some(Value::Object(route_filter)), Some(table), Some(key)) =
            (row.get("filter"), &event.table, &event.key)
        else {
            return Ok(true);
        };
        let def = self.inner.definition.table(table)?;
        let mut matching = route_filter.clone();
        matching.insert(def.key.clone(), eq(key.as_str()));
        match self
            .sys(client)?
            .table(table)?
            .find_one(Some(&matching), &FindOptions::default())
            .await
        {
            // A tenant's record is gone to a task in no tenant.
            Err(Error::NoTenant(_)) => Ok(false),
            found => Ok(found?.is_some()),
        }
    }

    /// A route and an escalation each read the title and the everyone
    /// preferences at most once. Keep both local to this fan-out and
    /// lazy: unreadable or duplicate notices need neither, and a record
    /// never needs preferences.
    async fn fan_out<C: PgClient>(
        &self,
        client: Db<'_, C>,
        event: &RaisedEvent,
        route_id: &str,
        urgency: &str,
        recipients: &[RecipientRef],
    ) -> Result<()> {
        let mut title = None;
        let mut everyone = None;
        for recipient in recipients {
            if !self
                .reads(
                    client,
                    recipient,
                    event.table.as_deref(),
                    event.key.as_deref(),
                )
                .await?
            {
                continue;
            }
            if let Some(notice) = self
                .create_notice(client, recipient, event, urgency, route_id, &mut title)
                .await?
            {
                self.dispatch_notice(client, &notice, recipient, urgency, &mut everyone)
                    .await?;
            }
        }
        Ok(())
    }

    /// Routes the event by one route: a notice for each recipient who reads
    /// the record, sent as its urgency says, and the first step of the
    /// route's escalation of an urgent one.
    async fn route_by<'t>(
        &self,
        client: Db<'_, PoolTransaction<'t>>,
        event: &RaisedEvent,
        row: &Values,
    ) -> Result<()> {
        let declared = self.event_of(event.table.as_deref(), &event.kind);
        let urgency = text(row, "urgency")
            .map(str::to_owned)
            .or_else(|| event.urgency.clone())
            .or_else(|| declared.map(|d| d.urgency.clone()))
            .unwrap_or_else(|| NORMAL.to_owned());
        let route_id = string(row, "id");
        let specs: Vec<Value> = row
            .get("recipients")
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        let agents_requested = self
            .request_route_agents(client, event, &route_id, &specs)
            .await?;
        let recipients = self.recipients_of(client, event, &specs).await?;
        if recipients.is_empty() && agents_requested == 0 {
            warn_no_recipients(row, &route_id, event, &specs);
        }
        self.fan_out(client, event, &route_id, &urgency, &recipients)
            .await?;
        let escalation: Vec<Value> = row
            .get("escalation")
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        if urgency != URGENT || escalation.is_empty() || recipients.is_empty() {
            return Ok(());
        }
        let mut of_route = Values::new();
        of_route.insert("eventId".to_owned(), eq(event.id.as_str()));
        of_route.insert("route".to_owned(), eq(route_id.as_str()));
        let notices = self
            .sys(client)?
            .table(&self.inner.parts.inbox)?
            .find_many(Some(&of_route), &many(1000))
            .await?
            .rows;
        let after = escalation[0]
            .get("afterSeconds")
            .and_then(Value::as_u64)
            .unwrap_or(0);
        for notice in notices {
            let mut work = NoticeWork::step("escalate");
            work.notice = Some(string(&notice, "id"));
            client
                .enqueue(&self.inner.dispatch, &work, Duration::from_secs(after))
                .await?;
        }
        Ok(())
    }

    /// Enqueues agent runs for any `{ "agent": ... }` recipient specs on a route
    /// (D158) and returns how many were dispatched.
    async fn request_route_agents<C: PgClient>(
        &self,
        client: Db<'_, C>,
        event: &RaisedEvent,
        route_id: &str,
        specs: &[Value],
    ) -> Result<usize> {
        let mut requested = 0usize;
        for spec in specs {
            let Some(agent) = spec.get("agent").and_then(Value::as_str) else {
                continue;
            };
            let Some(requests) = &self.inner.agents else {
                tracing::warn!(route = %route_id, agent = %agent, "a route names an agent, and the notifier has no agent dispatcher");
                continue;
            };
            let mut request = obj(json!({
                "step": "start",
                "trigger": "route",
                "agent": agent,
                "subjectTable": event.table,
                "subjectKey": event.key,
                "event": { "id": event.id, "kind": event.kind, "payload": event.payload },
                "requestedBy": { "kind": "route", "subject": route_id },
            }));
            if let Some(task) = spec.get("task").and_then(Value::as_str) {
                request.insert("input".to_owned(), json!({ "task": task }));
            }
            client
                .enqueue(requests, &Value::Object(request), Duration::ZERO)
                .await?;
            requested += 1;
        }
        Ok(requested)
    }

    fn recipient_of_notice(notice: &Values) -> RecipientRef {
        RecipientRef {
            kind: text(notice, "recipientKind").unwrap_or("user").to_owned(),
            id: string(notice, "recipient"),
            table: None,
        }
    }

    async fn address_of<C: PgClient>(
        &self,
        client: Db<'_, C>,
        recipient: &RecipientRef,
        channel: &str,
    ) -> Result<Option<String>> {
        let Some(identities) = &self.inner.parts.identities else {
            return Ok(None);
        };
        // An address that opted out is sent nothing, and a party's identity
        // whose grants have all ended since it was verified may be someone
        // else's now (D157).
        let filter = obj(json!({
            "principal": { "eq": recipient.id },
            "kind": { "eq": self.address_kind_of(channel) },
            "trust": { "in": ["verified", "entered"] },
            "revokedAt": { "isNull": true },
            "optedOutAt": { "isNull": true },
        }));
        let sys = self.sys(client)?;
        let rows = sys
            .table(identities)?
            .find_many(Some(&filter), &many(10))
            .await?
            .rows;
        for row in rows {
            if !identity_lapsed_as(&sys, &row, self.now()).await? {
                return Ok(Some(string(&row, "address")));
            }
        }
        Ok(None)
    }

    /// Falls through from a delivery that failed to the recipient's next
    /// channel.
    async fn fall_through<C: PgClient>(
        &self,
        client: Db<'_, C>,
        delivery: &Values,
        detail: &str,
    ) -> Result<()> {
        let sys = self.sys(client)?;
        let deliveries = sys.table(&self.inner.parts.deliveries)?;
        let now = at_text(self.now());
        let mut update =
            obj(json!({ "state": "failed", "detail": detail, "failedAt": now, "endedAt": now }));
        if let Some(slot) = delivery.get("slot").filter(|s| !s.is_null()) {
            update.insert("slot".to_owned(), slot.clone());
        }
        deliveries
            .update_one(&key(&string(delivery, "id")), &update, &none())
            .await?;
        let Some(notice_id) = text(delivery, "notice") else {
            return Ok(());
        };
        if text(delivery, "purpose") != Some("notice") {
            return Ok(());
        }
        let Some(notice) = self.notice_by_id(client, notice_id).await? else {
            return Ok(());
        };
        if matches!(text(&notice, "state"), Some("acknowledged" | "done")) {
            return Ok(());
        }
        let recipient = Self::recipient_of_notice(&notice);
        let preference = self
            .preference_of(
                client,
                &recipient,
                text(&notice, "eventKind").unwrap_or_default(),
                text(&notice, "urgency").unwrap_or(NORMAL),
            )
            .await?;
        let list = Self::outward(&preference.channels);
        let mut of_notice = Values::new();
        of_notice.insert("notice".to_owned(), eq(notice_id));
        let tried: BTreeSet<String> = deliveries
            .find_many(Some(&of_notice), &many(100))
            .await?
            .rows
            .iter()
            .map(|d| string(d, "channelKind"))
            .collect();
        if let Some(next) = list.iter().find(|c| !tried.contains(*c)) {
            let attempt = number(delivery, "attempt").max(1) + 1;
            self.queue_delivery(client, &notice, &recipient, next, attempt, 0)
                .await?;
        }
        Ok(())
    }

    async fn notice_by_id<C: PgClient>(
        &self,
        client: Db<'_, C>,
        id: &str,
    ) -> Result<Option<Values>> {
        let mut filter = Values::new();
        filter.insert("id".to_owned(), eq(id));
        Ok(self
            .sys(client)?
            .table(&self.inner.parts.inbox)?
            .find_one(Some(&filter), &FindOptions::default())
            .await?)
    }

    async fn delivery_by_id<C: PgClient>(
        &self,
        client: Db<'_, C>,
        id: &str,
    ) -> Result<Option<Values>> {
        let mut filter = Values::new();
        filter.insert("id".to_owned(), eq(id));
        Ok(self
            .sys(client)?
            .table(&self.inner.parts.deliveries)?
            .find_one(Some(&filter), &FindOptions::default())
            .await?)
    }

    async fn notice_in_tenant(&self, id: &str) -> Result<Option<Values>> {
        Ok(in_task_tenant!(self.store(), |db, _tenant| self
            .notice_by_id(db, id)
            .await?))
    }

    async fn delivery_in_tenant(&self, id: &str) -> Result<Option<Values>> {
        Ok(in_task_tenant!(self.store(), |db, _tenant| self
            .delivery_by_id(db, id)
            .await?))
    }

    async fn address_in_tenant(
        &self,
        recipient: &RecipientRef,
        channel: &str,
    ) -> Result<Option<String>> {
        Ok(in_task_tenant!(self.store(), |db, _tenant| self
            .address_of(db, recipient, channel)
            .await?))
    }

    async fn update_delivery_on<C: PgClient>(
        &self,
        db: Db<'_, C>,
        id: &str,
        update: &Values,
    ) -> Result<()> {
        self.sys(db)?
            .table(&self.inner.parts.deliveries)?
            .update_one(&key(id), update, &none())
            .await?;
        Ok(())
    }

    pub(super) async fn update_delivery(&self, id: &str, update: Values) -> Result<()> {
        in_task_tenant!(self.store(), |db, _tenant| self
            .update_delivery_on(db, id, &update)
            .await?);
        Ok(())
    }

    // A delivery is deferred or awaiting a status only if its next step
    // commits with it. Leave the original job retryable if the queue fails.
    pub(super) async fn schedule_delivery(
        &self,
        id: &str,
        update: Values,
        step: &str,
        delay: Duration,
    ) -> Result<()> {
        let tenant = self.store().task_tenant()?;
        let mut client = self.store().client().await?;
        let tx = match tenant.as_ref() {
            Some(tenant) => client.transaction_in_tenant(tenant).await?,
            None => client.transaction().await?,
        };
        self.update_delivery_on(tx.db(), id, &update).await?;
        let mut work = NoticeWork::step(step);
        work.delivery = Some(id.to_owned());
        tx.db().enqueue(&self.inner.dispatch, &work, delay).await?;
        tx.commit().await?;
        Ok(())
    }

    // Both a wake and a message wait for a report only when the adapter
    // reports status and did not already confirm delivery.
    pub(super) async fn sent_delivery(
        &self,
        id: &str,
        channel: &Channel,
        state: &str,
        mut update: Values,
    ) -> Result<()> {
        let at = at_text(self.now());
        update.insert("state".to_owned(), json!(state));
        update.insert("slot".to_owned(), json!(channel.slot));
        update.insert("sentAt".to_owned(), at.clone());
        if state == "delivered" {
            update.insert("deliveredAt".to_owned(), at.clone());
        }
        if !channel.status {
            update.insert("endedAt".to_owned(), at);
        } else if !matches!(state, "delivered" | "read") {
            return self
                .schedule_delivery(
                    id,
                    update,
                    "timeout",
                    Duration::from_secs(self.inner.timeout_seconds),
                )
                .await;
        }
        self.update_delivery(id, update).await
    }

    pub(super) async fn fall_through_alone(&self, delivery: &Values, detail: &str) -> Result<()> {
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        self.fall_through(tx.db(), delivery, detail).await?;
        tx.commit().await?;
        Ok(())
    }

    async fn deliver(&self, id: &str) -> Result<()> {
        let Some(delivery) = self.delivery_in_tenant(id).await? else {
            return Ok(());
        };
        if text(&delivery, "state") != Some("queued") {
            return Ok(());
        }
        let notice = match text(&delivery, "notice") {
            Some(notice) => self.notice_in_tenant(notice).await?,
            None => None,
        };
        let now = at_text(self.now());
        if let Some(notice) = &notice {
            if matches!(text(notice, "state"), Some("acknowledged" | "done")) {
                return self
                    .update_delivery(id, obj(json!({ "state": "acknowledged", "acknowledgedAt": now, "endedAt": now })))
                    .await;
            }
        }
        let kind = string(&delivery, "channelKind");
        let Some(channel) = self.channel_of_kind(&kind, text(&delivery, "slot")).await? else {
            return self
                .fall_through_alone(&delivery, &format!("no {kind} channel is up"))
                .await;
        };
        let recipient = notice.as_ref().map(Self::recipient_of_notice);
        // A notice's recipient is held to its record again at send time:
        // one who lost the record since the event reaches nothing.
        if let (Some(notice), Some(recipient)) = (&notice, &recipient) {
            if let (Some(table), Some(subject)) =
                (text(notice, "subjectTable"), text(notice, "subjectKey"))
            {
                if !in_task_tenant!(self.store(), |db, _tenant| self
                    .reads(db, recipient, Some(table), Some(subject))
                    .await?)
                {
                    return self
                        .update_delivery(id, obj(json!({ "state": "failed", "detail": "withheld", "failedAt": now, "endedAt": now })))
                        .await;
                }
            }
        }
        if super::push_devices::is_wake_channel(&channel) {
            return self
                .deliver_wake(&delivery, notice.as_ref(), recipient.as_ref(), &channel)
                .await;
        }
        let address = match (text(&delivery, "address"), &recipient) {
            (Some(address), _) => Some(address.to_owned()),
            (None, Some(recipient)) => self.address_in_tenant(recipient, &kind).await?,
            (None, None) => None,
        };
        let Some(address) = address else {
            let detail = format!(
                "the recipient has no verified {} address",
                self.address_kind_of(&kind)
            );
            return self.fall_through_alone(&delivery, &detail).await;
        };
        self.send_notice(&delivery, notice.as_ref(), &channel, &address)
            .await
    }

    /// Sends a delivery of a notice through `channel` to `address`, and
    /// waits on its report from an adapter that reports, or falls through
    /// when the send fails.
    async fn send_notice(
        &self,
        delivery: &Values,
        notice: Option<&Values>,
        channel: &Channel,
        address: &str,
    ) -> Result<()> {
        let id = string(delivery, "id");
        let id = id.as_str();
        let kind = string(delivery, "channelKind");
        let (subject, body) = match notice {
            Some(notice) => self.render(notice, &kind),
            None => {
                let detail = string(delivery, "detail");
                (detail.clone(), detail)
            }
        };
        let message = OutboundMessage {
            to: address.to_owned(),
            subject: Some(subject),
            body,
            reference: notice.map(|n| number(n, "reference").to_string()),
            idempotency_key: Some(id.to_owned()),
            ..OutboundMessage::default()
        };
        match channel.adapter.send(&message).await {
            Ok(sent) => {
                let update = obj(json!({
                    "address": address,
                    "providerMessageId": sent.provider_message_id,
                }));
                self.sent_delivery(id, channel, wire_state(sent.state), update)
                    .await
            }
            Err(err) => {
                let detail = err.to_string();
                tracing::warn!(slot = %channel.slot, delivery = %id, detail = %detail, "send failed");
                let mut failed_one = delivery.clone();
                failed_one.insert("slot".to_owned(), json!(channel.slot));
                self.fall_through_alone(&failed_one, &detail).await
            }
        }
    }

    /// Delivers a notice's delivery, or one of no notice (a digest, an
    /// echo, a code) to the address it holds or its recipient's.
    async fn deliver_any(&self, id: &str) -> Result<()> {
        let Some(delivery) = self.delivery_in_tenant(id).await? else {
            return Ok(());
        };
        if text(&delivery, "notice").is_some() {
            return self.deliver(id).await;
        }
        if text(&delivery, "state") != Some("queued") {
            return Ok(());
        }
        let kind = string(&delivery, "channelKind");
        let channel = self.channel_of_kind(&kind, text(&delivery, "slot")).await?;
        let address = match (text(&delivery, "address"), text(&delivery, "recipient")) {
            (Some(address), _) => Some(address.to_owned()),
            (None, Some(recipient)) => {
                self.address_in_tenant(&RecipientRef::user(recipient), &kind)
                    .await?
            }
            (None, None) => None,
        };
        let now = at_text(self.now());
        let (Some(channel), Some(address)) = (channel.clone(), address) else {
            let detail = if channel.is_none() {
                format!("no {kind} channel is up")
            } else {
                "no address".to_owned()
            };
            return self
                .update_delivery(id, obj(json!({ "state": "failed", "detail": detail, "failedAt": now, "endedAt": now })))
                .await;
        };
        if super::push_devices::is_wake_channel(&channel) {
            let detail = format!("wake channel {kind} cannot carry plaintext content (#932)");
            return self
                .update_delivery(
                    id,
                    obj(json!({ "state": "failed", "slot": channel.slot, "detail": detail, "failedAt": now, "endedAt": now })),
                )
                .await;
        }
        let detail = string(&delivery, "detail");
        let (subject, body) = match detail.split_once('\n') {
            Some((subject, rest)) => (subject.to_owned(), rest.to_owned()),
            None => (detail.clone(), detail.clone()),
        };
        let message = OutboundMessage {
            to: address.clone(),
            subject: Some(subject),
            body,
            idempotency_key: Some(id.to_owned()),
            ..OutboundMessage::default()
        };
        let update = match channel.adapter.send(&message).await {
            Ok(sent) => obj(json!({
                "state": wire_state(sent.state),
                "slot": channel.slot,
                "address": address,
                "providerMessageId": sent.provider_message_id,
                "sentAt": now,
                "endedAt": now,
            })),
            Err(err) => obj(json!({
                "state": "failed",
                "slot": channel.slot,
                "address": address,
                "detail": err.to_string(),
                "failedAt": now,
                "endedAt": now,
            })),
        };
        self.update_delivery(id, update).await
    }

    async fn timeout(&self, id: &str) -> Result<()> {
        let Some(delivery) = self.delivery_in_tenant(id).await? else {
            return Ok(());
        };
        if text(&delivery, "state") != Some("sent") {
            return Ok(());
        }
        let detail = format!("not delivered within {} s", self.inner.timeout_seconds);
        self.fall_through_alone(&delivery, &detail).await
    }

    async fn escalate(&self, notice_id: &str) -> Result<()> {
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        let Some(notice) = self.notice_by_id(tx.db(), notice_id).await? else {
            return Ok(());
        };
        if matches!(text(&notice, "state"), Some("acknowledged" | "done")) {
            return Ok(());
        }
        let Some(route_id) = text(&notice, "route").map(str::to_owned) else {
            return Ok(());
        };
        let mut by_id = Values::new();
        by_id.insert("id".to_owned(), eq(route_id.as_str()));
        let route = self
            .sys(tx.db())?
            .table(&self.inner.parts.routes)?
            .find_one(Some(&by_id), &FindOptions::default())
            .await?;
        let steps: Vec<Value> = route
            .as_ref()
            .and_then(|r| r.get("escalation"))
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        let index = usize::try_from(number(&notice, "escalation")).unwrap_or(0);
        let Some(step) = steps.get(index) else {
            return Ok(());
        };
        let notice_key = string(&notice, "id");
        self.sys(tx.db())?
            .table(&self.inner.parts.inbox)?
            .update_one(
                &key(&notice_key),
                &obj(json!({ "escalation": index + 1 })),
                &none(),
            )
            .await?;
        let recipient = Self::recipient_of_notice(&notice);
        let mut of_notice = Values::new();
        of_notice.insert("notice".to_owned(), eq(notice_key.as_str()));
        let tried = self
            .sys(tx.db())?
            .table(&self.inner.parts.deliveries)?
            .find_many(Some(&of_notice), &many(100))
            .await?
            .rows
            .len();
        let tried = i64::try_from(tried).unwrap_or(0);
        for channel in strings(step.get("channels")).unwrap_or_default() {
            self.queue_delivery(tx.db(), &notice, &recipient, &channel, tried + 1, 0)
                .await?;
        }
        if let Some(more) = step.get("recipients").and_then(Value::as_array) {
            if !more.is_empty() {
                let event = RaisedEvent {
                    id: string(&notice, "eventId"),
                    table: text(&notice, "subjectTable").map(str::to_owned),
                    key: text(&notice, "subjectKey").map(str::to_owned),
                    kind: string(&notice, "eventKind"),
                    urgency: None,
                    payload: notice.get("payload").cloned().map(obj).unwrap_or_default(),
                    at: millis(self.now()),
                };
                let recipients = self.recipients_of(tx.db(), &event, more).await?;
                self.fan_out(tx.db(), &event, &route_id, URGENT, &recipients)
                    .await?;
            }
        }
        if let Some(next) = steps.get(index + 1) {
            let after = next
                .get("afterSeconds")
                .and_then(Value::as_u64)
                .unwrap_or(0);
            let mut work = NoticeWork::step("escalate");
            work.notice = Some(notice_key);
            tx.db()
                .enqueue(&self.inner.dispatch, &work, Duration::from_secs(after))
                .await?;
        }
        tx.commit().await?;
        Ok(())
    }

    async fn digest(&self, recipient_id: &str) -> Result<()> {
        let waiting = {
            let filter = obj(json!({
                "recipient": { "eq": recipient_id },
                "urgency": { "eq": DIGEST },
                "digestedAt": { "isNull": true },
            }));
            in_task_tenant!(self.store(), |db, _tenant| self
                .sys(db)?
                .table(&self.inner.parts.inbox)?
                .find_many(Some(&filter), &ordered(200, OrderBy::asc("reference")))
                .await?
                .rows)
        };
        let Some(first) = waiting.first() else {
            return Ok(());
        };
        let recipient = Self::recipient_of_notice(first);
        let preference = in_task_tenant!(self.store(), |db, _tenant| self
            .preference_of(db, &recipient, "*", DIGEST)
            .await?);
        let channel = Self::outward(&preference.channels).into_iter().next();
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        let now = at_text(self.now());
        for notice in &waiting {
            self.sys(tx.db())?
                .table(&self.inner.parts.inbox)?
                .update_one(
                    &key(&string(notice, "id")),
                    &obj(json!({ "digestedAt": now })),
                    &none(),
                )
                .await?;
        }
        if let Some(channel) = channel {
            let lines: Vec<String> = waiting
                .iter()
                .map(|n| format!("#{} {}", number(n, "reference"), string(n, "title")))
                .collect();
            let input = obj(json!({
                "purpose": "digest",
                "recipient": recipient.id,
                "channelKind": channel,
                "attempt": 1,
                "state": "queued",
                "detail": format!("Your digest\n{}", lines.join("\n")),
            }));
            let delivery = self
                .sys(tx.db())?
                .table(&self.inner.parts.deliveries)?
                .create_one(&input)
                .await?;
            let mut work = NoticeWork::step("deliver");
            work.delivery = Some(string(&delivery, "id"));
            tx.db()
                .enqueue(&self.inner.dispatch, &work, Duration::ZERO)
                .await?;
        }
        tx.commit().await?;
        Ok(())
    }

    /// Starts a subscription's brief at its next time, in `client`'s
    /// transaction.
    pub async fn schedule_subscription<C: PgClient>(
        &self,
        client: Db<'_, C>,
        id: &str,
    ) -> Result<()> {
        let (Some(subscriptions), Some(expand)) =
            (&self.inner.parts.subscriptions, &self.inner.expand)
        else {
            return Err(refused(
                "schedule_subscription: the database declares no @notifier(\"subscriptions\"), or the notifier has no expand",
            ));
        };
        let mut by_id = Values::new();
        by_id.insert("id".to_owned(), eq(id));
        let sys = self.sys(client)?;
        let Some(row) = sys
            .table(subscriptions)?
            .find_one(Some(&by_id), &FindOptions::default())
            .await?
        else {
            return Ok(());
        };
        if row.get("enabled") != Some(&Value::Bool(true)) {
            return Ok(());
        }
        let input = json!({
            "anchor": "calendar",
            "rule": row.get("rule"),
            "start": row.get("start"),
            "timeZone": row.get("timeZone"),
            "from": millis(self.now()) + 1000,
            "limit": 1,
        });
        let Some(at) = expand(&input).first().copied() else {
            return Ok(());
        };
        let next = UNIX_EPOCH + Duration::from_millis(u64::try_from(at).unwrap_or(0));
        sys.table(subscriptions)?
            .update_one(&key(id), &obj(json!({ "nextAt": at_text(next) })), &none())
            .await?;
        let delay = u64::try_from((at - millis(self.now())).max(0)).unwrap_or(0);
        let mut work = NoticeWork::step("brief");
        work.subscription = Some(id.to_owned());
        client
            .enqueue(
                &self.inner.dispatch,
                &work,
                Duration::from_secs(delay.div_ceil(1000)),
            )
            .await?;
        Ok(())
    }

    /// The titles of the rows a subscription's saved query answers. It runs
    /// as its recipient: a row they cannot read is not in their brief.
    async fn brief_lines(&self, row: &Values, recipient: &RecipientRef) -> Result<Vec<String>> {
        let Some(def) = self.definition_of(text(row, "subjectTable")) else {
            return Ok(Vec::new());
        };
        let reader = self.reader_of(recipient).await?;
        let filter = row.get("filter").cloned().map(obj).unwrap_or_default();
        let rows = in_task_tenant!(self.store(), |db, _tenant| self
            .as_reader(db, &reader)?
            .table(&def.name)?
            .find_many(Some(&filter), &many(50))
            .await?
            .rows);
        let field = text(row, "titleField").unwrap_or(&def.key).to_owned();
        Ok(rows
            .iter()
            .map(|r| match r.get(&field) {
                Some(Value::String(s)) => s.clone(),
                Some(v) if !v.is_null() => v.to_string(),
                _ => string(r, &def.key),
            })
            .collect())
    }

    async fn brief(&self, id: &str) -> Result<()> {
        let Some(subscriptions) = self.inner.parts.subscriptions.clone() else {
            return Ok(());
        };
        let mut by_id = Values::new();
        by_id.insert("id".to_owned(), eq(id));
        let Some(row) = in_task_tenant!(self.store(), |db, _tenant| self
            .sys(db)?
            .table(&subscriptions)?
            .find_one(Some(&by_id), &FindOptions::default())
            .await?)
        else {
            return Ok(());
        };
        if row.get("enabled") != Some(&Value::Bool(true)) {
            return Ok(());
        }
        let recipient = RecipientRef::user(string(&row, "principal"));
        if in_task_tenant!(self.store(), |db, _tenant| self
            .has_left(db, &recipient)
            .await?)
        {
            return Ok(());
        }
        let lines = self.brief_lines(&row, &recipient).await?;
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        for channel in Self::outward(&strings(row.get("channels")).unwrap_or_default()) {
            let address = self.address_of(tx.db(), &recipient, &channel).await?;
            let body = if lines.is_empty() {
                "Nothing to report.".to_owned()
            } else {
                lines.join("\n")
            };
            let input = obj(json!({
                "purpose": "digest",
                "recipient": recipient.id,
                "channelKind": channel,
                "address": address,
                "attempt": 1,
                "state": "queued",
                "detail": format!("{}\n{body}", string(&row, "name")),
            }));
            let delivery = self
                .sys(tx.db())?
                .table(&self.inner.parts.deliveries)?
                .create_one(&input)
                .await?;
            let mut work = NoticeWork::step("deliver");
            work.delivery = Some(string(&delivery, "id"));
            tx.db()
                .enqueue(&self.inner.dispatch, &work, Duration::ZERO)
                .await?;
        }
        self.sys(tx.db())?
            .table(&subscriptions)?
            .update_one(
                &key(id),
                &obj(json!({ "lastSentAt": at_text(self.now()) })),
                &none(),
            )
            .await?;
        self.schedule_subscription(tx.db(), id).await?;
        tx.commit().await?;
        Ok(())
    }

    /// Handles a message of the dispatch queue: the queue's worker calls
    /// it with each message it claims.
    pub async fn handle(&self, message: NoticeWork) -> Result<()> {
        let of = |value: &Option<String>| value.clone().unwrap_or_default();
        match message.step.as_str() {
            "route" => {
                let event: RaisedEvent =
                    serde_json::from_value(message.event.unwrap_or(Value::Null))
                        .map_err(|err| failed(format!("the route step's event: {err}")))?;
                self.route(event).await
            }
            "raise" => self.raise_step(message.event).await,
            "deliver" => self.deliver_any(&of(&message.delivery)).await,
            "timeout" => self.timeout(&of(&message.delivery)).await,
            "escalate" => self.escalate(&of(&message.notice)).await,
            "digest" => self.digest(&of(&message.recipient)).await,
            "brief" => self.brief(&of(&message.subscription)).await,
            other => Err(refused(format!(
                "the dispatch queue holds a step the notifier does not take: {other}"
            ))),
        }
    }

    /// The dispatch queue as a worker claims it, whose prune deletes the
    /// deliveries past their retention with the queue's done messages:
    /// what `run_worker` runs with [`Notifier::handle`].
    pub fn worker_queue(&self) -> NotifierQueue {
        NotifierQueue {
            queue: self.inner.queue.clone(),
            notifier: self.clone(),
        }
    }

    /// Deletes up to `limit` deliveries that ended past their retention,
    /// and answers how many: the task's tenant's, where they are a
    /// tenant's (#923). With no tenant, row-level security shows a
    /// Postgres client none of them.
    pub async fn prune(&self, limit: u32) -> Result<u64> {
        let before = self.now() - Duration::from_secs(self.inner.retention_days * 86_400);
        let filter = obj(json!({ "endedAt": { "lt": at_text(before) } }));
        Ok(in_task_tenant!(self.store(), |db, tenant| {
            let sys = match tenant {
                Some(_) => self.sys(db)?,
                None => self.sys(db)?.as_system(),
            };
            let deliveries = sys.table(&self.inner.parts.deliveries)?;
            let old = deliveries
                .find_many(Some(&filter), &many(limit))
                .await?
                .rows;
            for row in &old {
                deliveries
                    .delete_one(&key(&string(row, "id")), &none())
                    .await?;
            }
            old.len() as u64
        }))
    }

    // ---- the inbox ----

    /// The recipient's notices, newest first, of `states` (every one when
    /// empty), at most `limit` (50 unless set).
    pub async fn inbox(
        &self,
        recipient: &RecipientRef,
        states: &[&str],
        limit: Option<u32>,
    ) -> Result<Vec<Values>> {
        let mut filter = Values::new();
        filter.insert("recipient".to_owned(), eq(recipient.id.as_str()));
        if !states.is_empty() {
            filter.insert("state".to_owned(), json!({ "in": states }));
        }
        Ok(in_task_tenant!(self.store(), |db, _tenant| self
            .sys(db)?
            .table(&self.inner.parts.inbox)?
            .find_many(
                Some(&filter),
                &ordered(limit.unwrap_or(50), OrderBy::desc("reference")),
            )
            .await?)
        .rows)
    }

    async fn own_notice(&self, recipient: &RecipientRef, id: &str) -> Result<Values> {
        match self.notice_in_tenant(id).await? {
            Some(notice) if same_id(&string(&notice, "recipient")) == same_id(&recipient.id) => {
                Ok(notice)
            }
            _ => Err(refused("no such notice of the caller")),
        }
    }

    /// Marks a notice of the recipient's read.
    pub async fn mark_read(&self, recipient: &RecipientRef, id: &str) -> Result<()> {
        let notice = self.own_notice(recipient, id).await?;
        if text(&notice, "state") == Some("unread") {
            in_task_tenant!(self.store(), |db, _tenant| self
                .sys(db)?
                .table(&self.inner.parts.inbox)?
                .update_one(
                    &key(&string(&notice, "id")),
                    &obj(json!({ "state": "read", "readAt": at_text(self.now()) })),
                    &none(),
                )
                .await?);
        }
        Ok(())
    }

    /// Acknowledges a notice of the recipient's, `via` a channel kind
    /// (`inapp` unless set), which stops its escalation.
    pub async fn acknowledge(
        &self,
        recipient: &RecipientRef,
        id: &str,
        via: Option<&str>,
    ) -> Result<()> {
        let notice = self.own_notice(recipient, id).await?;
        if matches!(text(&notice, "state"), Some("acknowledged" | "done")) {
            return Ok(());
        }
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        self.acknowledge_in(tx.db(), &notice, via.unwrap_or(INAPP))
            .await?;
        tx.commit().await?;
        Ok(())
    }

    pub(super) async fn acknowledge_in<C: PgClient>(
        &self,
        client: Db<'_, C>,
        notice: &Values,
        via: &str,
    ) -> Result<()> {
        let now = at_text(self.now());
        let notice_key = string(notice, "id");
        let sys = self.sys(client)?;
        sys.table(&self.inner.parts.inbox)?
            .update_one(&key(&notice_key), &obj(json!({ "state": "acknowledged", "acknowledgedAt": now, "acknowledgedVia": via })), &none())
            .await?;
        self.end_deliveries(client, &notice_key, |state| {
            matches!(state, "queued" | "sent" | "delivered")
        })
        .await
    }

    pub(super) async fn end_deliveries<C: PgClient>(
        &self,
        client: Db<'_, C>,
        notice: &str,
        open: impl Fn(&str) -> bool,
    ) -> Result<()> {
        let now = at_text(self.now());
        let sys = self.sys(client)?;
        let deliveries = sys.table(&self.inner.parts.deliveries)?;
        let mut of_notice = Values::new();
        of_notice.insert("notice".to_owned(), eq(notice));
        for d in deliveries
            .find_many(Some(&of_notice), &many(100))
            .await?
            .rows
        {
            if open(text(&d, "state").unwrap_or_default()) {
                deliveries
                    .update_one(&key(&string(&d, "id")), &obj(json!({ "state": "acknowledged", "acknowledgedAt": now, "endedAt": now })), &none())
                    .await?;
            }
        }
        Ok(())
    }

    // ---- identities ----

    fn identities(&self) -> Result<&str> {
        self.inner
            .parts
            .identities
            .as_deref()
            .ok_or_else(|| refused("the database declares no @channelIdentities table"))
    }

    /// Adds an address of a principal; unverified until it replies with the
    /// code [`Notifier::start_verification`] sends, or entered by hand.
    pub async fn add_identity(&self, input: AddIdentity) -> Result<Values> {
        let identities = self.identities()?;
        let trust = input.trust.unwrap_or_else(|| "unverified".to_owned());
        let mut row = obj(json!({
            "kind": input.kind,
            "address": normalise_address(&input.kind, &input.address),
            "principalKind": input.principal.kind,
            "principalTable": input.principal.table,
            "principal": input.principal.id,
            "trust": trust,
        }));
        if trust == "entered" {
            row.insert("verifiedAt".to_owned(), at_text(self.now()));
        }
        Ok(in_task_tenant!(self.store(), |db, _tenant| self
            .sys(db)?
            .table(identities)?
            .create_one(&row)
            .await?))
    }

    /// The identities a sender's address resolves through: verified or
    /// entered, not revoked.
    pub async fn resolve_sender(&self, kind: &str, address: &str) -> Result<Vec<Values>> {
        let identities = self.identities()?;
        let filter = obj(json!({
            "kind": { "eq": kind },
            "address": { "eq": normalise_address(kind, address) },
            "trust": { "in": ["verified", "entered"] },
            "revokedAt": { "isNull": true },
        }));
        Ok(in_task_tenant!(self.store(), |db, _tenant| self
            .sys(db)?
            .table(identities)?
            .find_many(Some(&filter), &many(10))
            .await?)
        .rows)
    }

    /// Sends a message to an address on a channel kind with no notice: a
    /// code, a reset link. It answers the delivery's id, and refuses when no
    /// channel of the kind is up, or the send fails.
    pub async fn send_direct(&self, input: SendDirect) -> Result<String> {
        let channel = self.channel_of_kind(&input.channel, None).await?;
        let row = in_task_tenant!(self.store(), |db, _tenant| self
            .sys(db)?
            .table(&self.inner.parts.deliveries)?
            .create_one(&obj(json!({
                "purpose": input.purpose.as_deref().unwrap_or("code"),
                "recipient": input.recipient,
                "channelKind": input.channel,
                "address": input.to,
                "attempt": 1,
                "state": "queued",
            })))
            .await?);
        let id = string(&row, "id");
        let now = at_text(self.now());
        let Some(channel) = channel else {
            let detail = format!("no {} channel is up", input.channel);
            self.update_delivery(
                &id,
                obj(
                    json!({ "state": "failed", "detail": detail, "failedAt": now, "endedAt": now }),
                ),
            )
            .await?;
            return Err(refused(detail));
        };
        if super::push_devices::is_wake_channel(&channel) {
            let detail = format!(
                "wake channel {} cannot carry plaintext content (#932)",
                input.channel
            );
            self.update_delivery(
                &id,
                obj(
                    json!({ "state": "failed", "slot": channel.slot, "detail": detail, "failedAt": now, "endedAt": now }),
                ),
            )
            .await?;
            return Err(refused(detail));
        }
        let message = OutboundMessage {
            to: input.to.clone(),
            subject: Some(input.subject.unwrap_or_default()),
            body: input.body,
            idempotency_key: Some(id.clone()),
            ..OutboundMessage::default()
        };
        match channel.adapter.send(&message).await {
            Ok(sent) => {
                self.update_delivery(
                    &id,
                    obj(json!({
                        "state": wire_state(sent.state),
                        "slot": channel.slot,
                        "providerMessageId": sent.provider_message_id,
                        "sentAt": now,
                        "endedAt": now,
                    })),
                )
                .await?;
                Ok(id)
            }
            Err(err) => {
                let detail = err.to_string();
                self.update_delivery(&id, obj(json!({ "state": "failed", "slot": channel.slot, "detail": detail, "failedAt": now, "endedAt": now })))
                    .await?;
                Err(failed(detail))
            }
        }
    }

    /// Sends a code to an identity's address, which a reply on that
    /// channel, or [`Notifier::confirm_identity`], answers: `verify`, or
    /// `reset` for a password reset (D81).
    pub async fn start_verification(&self, id: &str, purpose: &str) -> Result<()> {
        let identities = self.identities()?;
        let mut by_id = Values::new();
        by_id.insert("id".to_owned(), eq(id));
        let code = random_code();
        let expires = self.now() + Duration::from_secs(CODE_TTL_SECONDS);
        let pending = obj(json!({
            "codeHash": code_hash(&code),
            "codePurpose": purpose,
            "codeExpiresAt": at_text(expires),
            "codeAttempts": 0,
        }));
        let identity = in_task_tenant!(self.store(), |db, _tenant| {
            let sys = self.sys(db)?;
            let identity = sys
                .table(identities)?
                .find_one(Some(&by_id), &FindOptions::default())
                .await?
                .ok_or_else(|| refused("no such channel identity"))?;
            sys.table(identities)?
                .update_one(&key(id), &pending, &none())
                .await?;
            identity
        });
        let reset = purpose == "reset";
        self.send_direct(SendDirect {
            channel: self.channel_kind_of_address(&string(&identity, "kind")),
            to: string(&identity, "address"),
            subject: Some(
                if reset {
                    "Your password reset code"
                } else {
                    "Your verification code"
                }
                .to_owned(),
            ),
            body: if reset {
                format!(
                    "Your password reset code is {code}. It expires in {} minutes.",
                    CODE_TTL_SECONDS / 60
                )
            } else {
                format!("Your code is {code}. Reply with it to confirm this address.")
            },
            recipient: Some(string(&identity, "principal")),
            purpose: Some("code".to_owned()),
        })
        .await?;
        Ok(())
    }

    /// Checks `code` against an identity's pending code of `purpose`; a
    /// wrong one counts, and the last attempt spends it. A code answered
    /// verifies the address.
    async fn check_code(&self, identity: &Values, code: &str, purpose: &str) -> Result<bool> {
        let identities = self.identities()?;
        if text(identity, "codePurpose") != Some(purpose) {
            return Ok(false);
        }
        let (Some(hash), Some(expires)) =
            (text(identity, "codeHash"), text(identity, "codeExpiresAt"))
        else {
            return Ok(false);
        };
        if wire_time::parse(expires).is_none_or(|at| at < self.now()) {
            return Ok(false);
        }
        let id = key(&string(identity, "id"));
        let right = hash == code_hash(code);
        let attempts = number(identity, "codeAttempts") + 1;
        let update = obj(if right {
            json!({
                "codeHash": null, "codePurpose": null, "codeExpiresAt": null, "codeAttempts": 0,
                "trust": "verified", "verifiedAt": at_text(self.now()),
            })
        } else if attempts >= CODE_ATTEMPTS {
            json!({ "codeHash": null, "codePurpose": null, "codeExpiresAt": null, "codeAttempts": attempts })
        } else {
            json!({ "codeAttempts": attempts })
        });
        in_task_tenant!(self.store(), |db, _tenant| self
            .sys(db)?
            .table(identities)?
            .update_one(&id, &update, &none())
            .await?);
        Ok(right)
    }

    /// Checks a code given in the app; answers whether it verified.
    pub async fn confirm_identity(&self, id: &str, code: &str) -> Result<bool> {
        let identities = self.identities()?;
        let mut by_id = Values::new();
        by_id.insert("id".to_owned(), eq(id));
        let identity = in_task_tenant!(self.store(), |db, _tenant| self
            .sys(db)?
            .table(identities)?
            .find_one(Some(&by_id), &FindOptions::default())
            .await?);
        match identity {
            Some(identity) => self.check_code(&identity, code, "verify").await,
            None => Ok(false),
        }
    }

    // ---- replies ----

    async fn trust_of(&self, channel: &str) -> Result<(String, Option<Vec<String>>)> {
        Ok(in_task_tenant!(self.store(), |db, _tenant| self
            .trust_of_on(db, channel)
            .await?))
    }

    pub(super) async fn trust_of_on<C: PgClient>(
        &self,
        client: Db<'_, C>,
        channel: &str,
    ) -> Result<(String, Option<Vec<String>>)> {
        let Some(trust) = &self.inner.parts.trust else {
            return Ok(("low".to_owned(), Some(Vec::new())));
        };
        let mut filter = Values::new();
        filter.insert("channelKind".to_owned(), eq(channel));
        let row = self
            .sys(client)?
            .table(trust)?
            .find_one(Some(&filter), &FindOptions::default())
            .await?;
        // A channel kind with no row of its own is low: a reply on it
        // acknowledges and runs nothing else.
        Ok(match row {
            None => ("low".to_owned(), Some(Vec::new())),
            Some(row) => (string(&row, "level"), strings(row.get("permissions"))),
        })
    }

    pub(super) async fn record<C: PgClient>(
        &self,
        client: Db<'_, C>,
        values: &Values,
    ) -> Result<Option<String>> {
        let Some(replies) = &self.inner.parts.replies else {
            return Ok(None);
        };
        let row = self.sys(client)?.table(replies)?.create_one(values).await?;
        Ok(Some(string(&row, "id")))
    }

    async fn record_alone(&self, values: Values) -> Result<Option<String>> {
        Ok(in_task_tenant!(self.store(), |db, _tenant| self
            .record(db, &values)
            .await?))
    }

    pub(super) async fn echo(
        &self,
        input: &ReplyInput,
        address: &str,
        text: &str,
        recipient: Option<&str>,
    ) {
        let sent = async {
            let Some(channel) = self
                .channel_of_kind(&input.channel, input.slot.as_deref())
                .await?
            else {
                return Ok::<_, NotifierError>(());
            };
            if super::push_devices::is_wake_channel(&channel) {
                return Ok::<_, NotifierError>(());
            }
            let row = {
                in_task_tenant!(self.store(), |db, _tenant| self
                    .sys(db)?
                    .table(&self.inner.parts.deliveries)?
                    .create_one(&obj(json!({
                        "purpose": "echo",
                        "recipient": recipient,
                        "channelKind": input.channel,
                        "slot": channel.slot,
                        "address": address,
                        "attempt": 1,
                        "state": "queued",
                    })))
                    .await?)
            };
            let id = string(&row, "id");
            let message = OutboundMessage {
                to: address.to_owned(),
                body: text.to_owned(),
                idempotency_key: Some(id.clone()),
                ..OutboundMessage::default()
            };
            let answer = channel.adapter.send(&message).await.map_err(failed)?;
            let now = at_text(self.now());
            self.update_delivery(
                &id,
                obj(json!({
                    "state": wire_state(answer.state),
                    "providerMessageId": answer.provider_message_id,
                    "sentAt": now,
                    "endedAt": now,
                })),
            )
            .await
        }
        .await;
        if let Err(err) = sent {
            tracing::warn!(detail = %err, "echo failed");
        }
    }

    pub(super) async fn echo_on<C: PgClient>(
        &self,
        client: Db<'_, C>,
        input: &ReplyInput,
        address: &str,
        text: &str,
        recipient: Option<&str>,
    ) {
        let sent = async {
            let Some(channel) = self
                .channel_of_kind(&input.channel, input.slot.as_deref())
                .await?
            else {
                return Ok::<_, NotifierError>(());
            };
            if super::push_devices::is_wake_channel(&channel) {
                return Ok::<_, NotifierError>(());
            }
            let row = self
                .sys(client)?
                .table(&self.inner.parts.deliveries)?
                .create_one(&obj(json!({
                    "purpose": "echo",
                    "recipient": recipient,
                    "channelKind": input.channel,
                    "slot": channel.slot,
                    "address": address,
                    "attempt": 1,
                    "state": "queued",
                })))
                .await?;
            let id = string(&row, "id");
            let message = OutboundMessage {
                to: address.to_owned(),
                body: text.to_owned(),
                idempotency_key: Some(id.clone()),
                ..OutboundMessage::default()
            };
            let answer = channel.adapter.send(&message).await.map_err(failed)?;
            let now = at_text(self.now());
            self.sys(client)?
                .table(&self.inner.parts.deliveries)?
                .update_one(
                    &key(&id),
                    &obj(json!({
                        "state": wire_state(answer.state),
                        "providerMessageId": answer.provider_message_id,
                        "sentAt": now,
                        "endedAt": now,
                    })),
                    &none(),
                )
                .await?;
            Ok(())
        }
        .await;
        if let Err(err) = sent {
            tracing::warn!(detail = %err, "echo failed");
        }
    }

    pub(super) fn action_of(&self, kind: &str, verb: &str) -> Option<Arc<dyn ReplyAction>> {
        self.inner
            .replies
            .get(kind)
            .and_then(|verbs| verbs.get(verb))
            .or_else(|| {
                self.inner
                    .replies
                    .get("*")
                    .and_then(|verbs| verbs.get(verb))
            })
            .cloned()
    }

    fn keyword_verb(&self, verb: &str) -> bool {
        self.inner
            .replies
            .values()
            .any(|verbs| verbs.contains_key(verb))
    }

    /// The repositories of `tx` acting as `principal`, for a reply's
    /// action: its reads and writes keep to what it sees, and its
    /// behaviors' commands run with its permissions, as having come over
    /// `channel`, the reply's channel kind (D157, #606), which Comments
    /// records as a message's via.
    pub(super) fn acting<'c, 't>(
        &'c self,
        tx: Db<'c, PoolTransaction<'t>>,
        principal: &Principal,
        channel: &str,
    ) -> Result<StoreRepositories<'c, PoolTransaction<'t>>> {
        let mut repositories = tx
            .repositories(self.inner.definition)?
            .acting(super::super::routes::acting(Some(principal)))
            .with_access(AccessCaller::of(Some(principal)))
            .in_tenant_of_task()
            .with_caller(Caller {
                channel: (!channel.is_empty()).then(|| channel.to_owned()),
                ..Caller::of(Some(principal))
            });
        if let Some(keys) = self.inner.tables.keys() {
            repositories = repositories.with_keys(keys.as_ref());
        }
        repositories = repositories.with_rules_of(&self.inner.tables);
        Ok(repositories)
    }

    /// The entry point of an inbound message (D153, D157): a reply, a
    /// verification code, or a sender the notifier does not know.
    pub async fn reply(&self, input: ReplyInput) -> Result<ReplyOutcome> {
        if self.has_wake_channel_of_kind(&input.channel) {
            return Err(refused(format!(
                "wake channel {:?} does not accept replies (#932)",
                input.channel
            )));
        }
        let address_kind = self.address_kind_of(&input.channel);
        let address = normalise_address(&address_kind, &input.from);
        let body_text = input.body.trim().to_owned();
        let mut base = obj(json!({
            "receivedAt": at_text(input.received_at.unwrap_or_else(|| self.now())),
            "channelKind": input.channel,
            "slot": input.slot,
            "address": address,
            "providerMessageId": input.provider_message_id,
            "body": input.body,
            "interpreter": "keyword",
        }));
        let identities = if self.inner.parts.identities.is_some() {
            self.resolve_sender(&address_kind, &address).await?
        } else {
            Vec::new()
        };
        if identities.is_empty() {
            return self
                .reply_of_no_one(&input, &address, &address_kind, &body_text, &base)
                .await;
        }
        let principals: BTreeSet<String> = identities
            .iter()
            .map(|i| {
                format!(
                    "{}:{}",
                    string(i, "principalKind"),
                    same_id(&string(i, "principal"))
                )
            })
            .collect();
        if principals.len() != 1 {
            let detail = "the address resolves to more than one principal";
            let mut values = base.clone();
            values.insert("outcome".to_owned(), json!("ambiguous"));
            values.insert("detail".to_owned(), json!(detail));
            let reply = self.record_alone(values).await?;
            return Ok(ReplyOutcome {
                outcome: "ambiguous".to_owned(),
                reply,
                detail: Some(detail.to_owned()),
                ..ReplyOutcome::default()
            });
        }
        let identity = &identities[0];
        let recipient = RecipientRef {
            kind: string(identity, "principalKind"),
            id: string(identity, "principal"),
            table: text(identity, "principalTable").map(str::to_owned),
        };
        base.insert(
            "identity".to_owned(),
            identity.get("id").cloned().unwrap_or(Value::Null),
        );
        base.insert(
            "principal".to_owned(),
            identity.get("principal").cloned().unwrap_or(Value::Null),
        );
        let read = read_reply(&body_text);
        let verb = read.verb.clone();
        // A reply no keyword reads may name its notice anywhere, as #142,
        // when an agent run would interpret it (#602, #607).
        let interpretable = !read.acknowledges()
            && !read.undoes()
            && !self.keyword_verb(&verb)
            && self.can_interpret(identity, &recipient);
        let reference = read.reference.or_else(|| {
            interpretable
                .then(|| reference_in_text(&body_text))
                .flatten()
        });
        let ctx = Replying {
            notifier: self,
            input: &input,
            address: &address,
            recipient: &recipient,
            base: &base,
            verb: &verb,
            reference,
        };

        if read.undoes() {
            return self.reply_undo(&ctx).await;
        }
        let notice = match self.answered_notice(&ctx).await? {
            Ok(notice) => notice,
            Err(refusal) => return Ok(refusal),
        };
        let notice_key = string(&notice, "id");
        let notice_ref = number(&notice, "reference");
        let title = string(&notice, "title");

        let (level, permissions) = self.trust_of(&input.channel).await?;
        // An identity entered by hand runs at the lowest trust: it
        // acknowledges and runs nothing else.
        let entered = text(identity, "trust") == Some("entered");
        let cap = if entered {
            Some(Vec::new())
        } else {
            permissions
        };
        let held = self.permissions_of(&recipient).await?;
        let principal = self
            .answering(&recipient, narrowed_permissions(&held, cap.as_deref()))
            .await?;

        if read.acknowledges() {
            return self.reply_ack(&ctx, &notice).await;
        }

        let kind = string(&notice, "eventKind");
        let action = self.action_of(&kind, &verb);
        // Words no keyword reads, from a verified user identity, about a
        // notice of a record: an agent run interprets them (#602).
        if action.is_none()
            && interpretable
            && self.can_interpret_notice(identity, &recipient, &notice)
        {
            return self.hand_to_interpreter(&ctx, &notice, &body_text).await;
        }
        let Some(action) = action else {
            return ctx
                .refuse(
                    "refused",
                    &format!("\"{verb}\" is no reply {notice_ref} takes."),
                    Some(&notice_key),
                )
                .await;
        };
        if let Some(need) = action.permission() {
            if !reply_allows(&held, cap.as_deref(), need) {
                let detail = if held.iter().any(|h| covers(h, need)) {
                    format!(
                        "A reply by {} may not {verb}: its trust is {}. Use the app.",
                        input.channel,
                        if entered { "entered by hand" } else { &level }
                    )
                } else {
                    format!("You may not {verb} {notice_ref}.")
                };
                return ctx.refuse("refused", &detail, Some(&notice_key)).await;
            }
        }
        let ran: Result<Option<String>> = async {
            let mut client = self.store().client().await?;
            let tx = client.transaction().await?;
            let reply = {
                let acting = self.acting(tx.db(), &principal, &input.channel)?;
                let context = ReplyContext {
                    repositories: &acting,
                    notice: &notice,
                    principal: &principal,
                    args: &read.args,
                    channel: &input.channel,
                    now: self.now(),
                };
                let data = action.run(&context).await.map_err(failed)?;
                let now = at_text(self.now());
                let acknowledged_at = notice
                    .get("acknowledgedAt")
                    .filter(|v| !v.is_null())
                    .cloned()
                    .unwrap_or_else(|| now.clone());
                self.sys(tx.db())?
                    .table(&self.inner.parts.inbox)?
                    .update_one(&key(&notice_key), &obj(json!({ "state": "done", "acknowledgedAt": acknowledged_at, "acknowledgedVia": input.channel })), &none())
                    .await?;
                self.end_deliveries(tx.db(), &notice_key, |state| !ended(state)).await?;
                let mut values = base.clone();
                values.extend(obj(json!({
                    "verb": verb,
                    "notice": notice_key,
                    "reference": notice_ref,
                    "outcome": "done",
                    "undo": if action.undoable() { json!({ "data": data, "previous": notice.get("state") }) } else { Value::Null },
                })));
                self.record(tx.db(), &values).await?
            };
            tx.commit().await?;
            Ok(reply)
        }
        .await;
        let reply = match ran {
            Ok(reply) => reply,
            Err(err) => {
                return ctx
                    .refuse(
                        "failed",
                        &format!("{verb} {notice_ref} failed: {err}"),
                        Some(&notice_key),
                    )
                    .await;
            }
        };
        let describe = action
            .describe()
            .map_or_else(|| format!("Done: {verb}"), str::to_owned);
        let undo = if action.undoable() {
            format!(" Reply UNDO {notice_ref} to undo.")
        } else {
            " This cannot be undone here.".to_owned()
        };
        let said = format!("{describe} {notice_ref}: {title}.{undo}");
        self.echo(&input, &address, &said, Some(&recipient.id))
            .await;
        Ok(ReplyOutcome {
            outcome: "done".to_owned(),
            reply,
            notice: Some(notice_key),
            verb: Some(verb),
            echo: Some(said),
            principal: Some(recipient.clone()),
            ..ReplyOutcome::default()
        })
    }

    /// A reply from an address no verified identity holds: the code an
    /// address with one pending answers, or `unknown`, which D157's triage
    /// takes.
    async fn reply_of_no_one(
        &self,
        input: &ReplyInput,
        address: &str,
        address_kind: &str,
        body: &str,
        base: &Values,
    ) -> Result<ReplyOutcome> {
        // An address with a code pending verifies by replying with it.
        if let (Some(table), true) = (&self.inner.parts.identities, looks_like_code(body)) {
            let pending = {
                let filter = obj(json!({
                    "kind": { "eq": address_kind },
                    "address": { "eq": address },
                    "codePurpose": { "eq": "verify" },
                    "revokedAt": { "isNull": true },
                }));
                in_task_tenant!(self.store(), |db, _tenant| self
                    .sys(db)?
                    .table(table)?
                    .find_many(Some(&filter), &many(10))
                    .await?)
                .rows
            };
            for identity in pending {
                if !self.check_code(&identity, body, "verify").await? {
                    continue;
                }
                let mut values = base.clone();
                values.insert(
                    "identity".to_owned(),
                    identity.get("id").cloned().unwrap_or(Value::Null),
                );
                values.insert(
                    "principal".to_owned(),
                    identity.get("principal").cloned().unwrap_or(Value::Null),
                );
                values.insert("verb".to_owned(), json!("verify"));
                values.insert("outcome".to_owned(), json!("done"));
                let reply = self.record_alone(values).await?;
                let principal = string(&identity, "principal");
                self.echo(
                    input,
                    address,
                    "This address is confirmed.",
                    Some(&principal),
                )
                .await;
                return Ok(ReplyOutcome {
                    outcome: "verified".to_owned(),
                    reply,
                    verb: Some("verify".to_owned()),
                    principal: Some(RecipientRef {
                        kind: string(&identity, "principalKind"),
                        id: principal,
                        table: Some(string(&identity, "principalTable"))
                            .filter(|table| !table.is_empty()),
                    }),
                    ..ReplyOutcome::default()
                });
            }
        }
        let mut values = base.clone();
        values.insert("outcome".to_owned(), json!("unknown"));
        values.insert(
            "detail".to_owned(),
            json!("no verified identity holds the address"),
        );
        let reply = self.record_alone(values).await?;
        Ok(ReplyOutcome {
            outcome: "unknown".to_owned(),
            reply,
            ..ReplyOutcome::default()
        })
    }

    /// `undo <reference>`: undoes the latest action of the sender's on the
    /// notice.
    async fn reply_undo(&self, ctx: &Replying<'_>) -> Result<ReplyOutcome> {
        let (Some(reference), Some(replies)) = (ctx.reference, self.inner.parts.replies.clone())
        else {
            return ctx
                .refuse("ambiguous", "Reply UNDO and the reference number.", None)
                .await;
        };
        let Some(notice) = self.notice_of(ctx.recipient, reference).await? else {
            return ctx
                .refuse("refused", &format!("No notice {reference} is yours."), None)
                .await;
        };
        let notice_key = string(&notice, "id");
        let done = {
            let filter = obj(json!({
                "notice": { "eq": notice_key },
                "principal": { "eq": ctx.recipient.id },
                "outcome": { "eq": "done" },
                "undoneAt": { "isNull": true },
            }));
            in_task_tenant!(self.store(), |db, _tenant| self
                .sys(db)?
                .table(&replies)?
                .find_many(Some(&filter), &ordered(1, OrderBy::desc("receivedAt")))
                .await?)
            .rows
            .into_iter()
            .next()
        };
        let Some(done) = done else {
            return ctx
                .refuse(
                    "refused",
                    &format!("Nothing to undo on {reference}."),
                    Some(&notice_key),
                )
                .await;
        };
        self.run_undo(ctx, &notice, &done).await
    }

    /// Which notice a reply answers: the one its reference names, or the
    /// one notice of the sender's that waits on the channel and address; a
    /// refusal for none, or for more than one.
    async fn answered_notice(
        &self,
        ctx: &Replying<'_>,
    ) -> Result<std::result::Result<Values, ReplyOutcome>> {
        if let Some(reference) = ctx.reference {
            return Ok(match self.notice_of(ctx.recipient, reference).await? {
                Some(notice) => Ok(notice),
                None => Err(ctx
                    .refuse("refused", &format!("No notice {reference} is yours."), None)
                    .await?),
            });
        }
        let mut waiting = Vec::new();
        {
            let filter = obj(
                json!({ "recipient": { "eq": ctx.recipient.id }, "state": { "in": ["unread", "read"] } }),
            );
            in_task_tenant!(self.store(), |db, _tenant| {
                let sys = self.sys(db)?;
                let open = sys
                    .table(&self.inner.parts.inbox)?
                    .find_many(Some(&filter), &ordered(50, OrderBy::desc("reference")))
                    .await?
                    .rows;
                for candidate in open {
                    let sent = obj(json!({
                        "notice": { "eq": candidate.get("id") },
                        "channelKind": { "eq": ctx.input.channel },
                        "address": { "eq": ctx.address },
                    }));
                    if sys
                        .table(&self.inner.parts.deliveries)?
                        .find_one(Some(&sent), &FindOptions::default())
                        .await?
                        .is_some()
                    {
                        waiting.push(candidate);
                    }
                }
            });
        }
        if waiting.len() == 1 {
            return Ok(Ok(waiting.remove(0)));
        }
        let detail = if waiting.is_empty() {
            "Nothing is waiting on you here.".to_owned()
        } else {
            let names: Vec<String> = waiting
                .iter()
                .map(|n| format!("#{}", number(n, "reference")))
                .collect();
            format!("Name the reference: {}.", names.join(", "))
        };
        Ok(Err(ctx.refuse("ambiguous", &detail, None).await?))
    }

    /// `ack`: acknowledges the notice, which stops its escalation.
    async fn reply_ack(&self, ctx: &Replying<'_>, notice: &Values) -> Result<ReplyOutcome> {
        let notice_key = string(notice, "id");
        let notice_ref = number(notice, "reference");
        if matches!(text(notice, "state"), Some("acknowledged" | "done")) {
            return ctx
                .refuse(
                    "refused",
                    &format!("{notice_ref} is acknowledged already."),
                    Some(&notice_key),
                )
                .await;
        }
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        self.acknowledge_in(tx.db(), notice, &ctx.input.channel)
            .await?;
        let mut values = ctx.base.clone();
        values.extend(obj(json!({
            "verb": "ack",
            "notice": notice_key,
            "reference": notice_ref,
            "outcome": "done",
            "undo": { "previous": notice.get("state") },
        })));
        let reply = self.record(tx.db(), &values).await?;
        tx.commit().await?;
        drop(client);
        let title = string(notice, "title");
        let said = format!("Acknowledged {notice_ref}: {title}. Reply UNDO {notice_ref} to undo.");
        self.echo(ctx.input, ctx.address, &said, Some(&ctx.recipient.id))
            .await;
        Ok(ReplyOutcome {
            outcome: "done".to_owned(),
            reply,
            notice: Some(notice_key),
            verb: Some("ack".to_owned()),
            echo: Some(said),
            principal: Some(ctx.recipient.clone()),
            ..ReplyOutcome::default()
        })
    }

    async fn notice_of(&self, recipient: &RecipientRef, reference: i64) -> Result<Option<Values>> {
        let filter =
            obj(json!({ "recipient": { "eq": recipient.id }, "reference": { "eq": reference } }));
        Ok(in_task_tenant!(self.store(), |db, _tenant| self
            .sys(db)?
            .table(&self.inner.parts.inbox)?
            .find_one(Some(&filter), &FindOptions::default())
            .await?))
    }

    async fn run_undo(
        &self,
        ctx: &Replying<'_>,
        notice: &Values,
        done: &Values,
    ) -> Result<ReplyOutcome> {
        let undo = done.get("undo").filter(|u| !u.is_null()).cloned();
        let held = self.permissions_of(ctx.recipient).await?;
        let (_, cap) = self.trust_of(&ctx.input.channel).await?;
        let principal = self
            .answering(ctx.recipient, narrowed_permissions(&held, cap.as_deref()))
            .await?;
        let verb = string(done, "verb");
        let notice_key = string(notice, "id");
        let notice_ref = number(notice, "reference");
        let action = if verb == "ack" {
            None
        } else {
            self.action_of(&string(notice, "eventKind"), &verb)
        };
        let Some(undo) =
            undo.filter(|_| verb == "ack" || action.as_ref().is_some_and(|a| a.undoable()))
        else {
            let mut values = ctx.base.clone();
            values.extend(obj(json!({
                "verb": UNDO_VERB,
                "notice": notice_key,
                "reference": notice_ref,
                "outcome": "refused",
                "detail": format!("{verb} cannot be undone here"),
            })));
            let reply = self.record_alone(values).await?;
            return Ok(ReplyOutcome {
                outcome: "refused".to_owned(),
                reply,
                notice: Some(notice_key),
                verb: Some(UNDO_VERB.to_owned()),
                principal: Some(ctx.recipient.clone()),
                ..ReplyOutcome::default()
            });
        };
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        if let Some(action) = &action {
            let acting = self.acting(tx.db(), &principal, &ctx.input.channel)?;
            let no_args: Vec<String> = Vec::new();
            let context = ReplyContext {
                repositories: &acting,
                notice,
                principal: &principal,
                args: &no_args,
                channel: &ctx.input.channel,
                now: self.now(),
            };
            action
                .undo(&context, undo.get("data").unwrap_or(&Value::Null))
                .await
                .map_err(failed)?;
        }
        let previous = undo
            .get("previous")
            .and_then(Value::as_str)
            .unwrap_or("read");
        self.sys(tx.db())?
            .table(&self.inner.parts.inbox)?
            .update_one(
                &key(&notice_key),
                &obj(json!({ "state": previous, "acknowledgedAt": null, "acknowledgedVia": null })),
                &none(),
            )
            .await?;
        if let Some(replies) = &self.inner.parts.replies {
            self.sys(tx.db())?
                .table(replies)?
                .update_one(
                    &key(&string(done, "id")),
                    &obj(json!({ "undoneAt": at_text(self.now()) })),
                    &none(),
                )
                .await?;
        }
        let mut values = ctx.base.clone();
        values.extend(obj(json!({ "verb": UNDO_VERB, "notice": notice_key, "reference": notice_ref, "outcome": "done" })));
        let reply = self.record(tx.db(), &values).await?;
        tx.commit().await?;
        drop(client);
        let said = format!("Undone: {verb} {notice_ref}.");
        self.echo(ctx.input, ctx.address, &said, Some(&ctx.recipient.id))
            .await;
        Ok(ReplyOutcome {
            outcome: "done".to_owned(),
            reply,
            notice: Some(notice_key),
            verb: Some(UNDO_VERB.to_owned()),
            echo: Some(said),
            principal: Some(ctx.recipient.clone()),
            ..ReplyOutcome::default()
        })
    }

    fn slot_channel(&self, slot: &str) -> Result<Channel> {
        self.channels()
            .into_iter()
            .find(|c| c.slot == slot)
            .ok_or_else(|| refused(format!("slot {slot} is no channel of this environment")))
    }

    /// The replies an adapter's `@webhook` request carries, each through
    /// [`Notifier::reply`]; none for an adapter that reads no inbound
    /// messages.
    pub async fn inbound(&self, slot: &str, request: &WebhookRequest) -> Result<Vec<ReplyOutcome>> {
        let channel = self.slot_channel(slot)?;
        if super::push_devices::is_wake_channel(&channel) {
            return Err(refused(format!(
                "wake channel {:?} does not accept inbound replies (#932)",
                channel.kind
            )));
        }
        if !channel.inbound {
            return Ok(Vec::new());
        }
        let messages = channel.adapter.inbound(request).await.map_err(failed)?;
        let mut out = Vec::new();
        for message in messages {
            out.push(
                self.reply(ReplyInput {
                    channel: channel.kind.clone(),
                    slot: Some(slot.to_owned()),
                    from: message.from,
                    body: message.body,
                    received_at: Some(message.received_at),
                    provider_message_id: Some(message.provider_message_id),
                })
                .await?,
            );
        }
        Ok(out)
    }

    /// The delivery statuses an adapter's `@webhook` request carries,
    /// applied to the deliveries they name; answers how many moved.
    pub async fn statuses(&self, slot: &str, request: &WebhookRequest) -> Result<u64> {
        let channel = self.slot_channel(slot)?;
        if !channel.status {
            return Ok(0);
        }
        let mut moved = 0;
        for status in channel.adapter.status(request).await.map_err(failed)? {
            let delivery = {
                let mut filter = Values::new();
                filter.insert(
                    "providerMessageId".to_owned(),
                    eq(status.provider_message_id.as_str()),
                );
                in_task_tenant!(self.store(), |db, _tenant| self
                    .sys(db)?
                    .table(&self.inner.parts.deliveries)?
                    .find_one(Some(&filter), &FindOptions::default())
                    .await?)
            };
            let Some(delivery) = delivery else { continue };
            let current = string(&delivery, "state");
            let state = match status.state {
                crate::providers::DeliveryState::Queued => "queued",
                crate::providers::DeliveryState::Sent => "sent",
                crate::providers::DeliveryState::Delivered => "delivered",
                crate::providers::DeliveryState::Read => "read",
                crate::providers::DeliveryState::Failed => "failed",
            };
            if ended(&current) || state_order(state) <= state_order(&current) {
                continue;
            }
            if state == "failed" {
                let detail = status
                    .detail
                    .clone()
                    .unwrap_or_else(|| "the service reported a failure".to_owned());
                self.fall_through_alone(&delivery, &detail).await?;
            } else {
                let at = at_text(status.at);
                let mut update = obj(json!({ "state": state }));
                if state == "delivered" {
                    update.insert("deliveredAt".to_owned(), at.clone());
                }
                if state == "read" {
                    update.insert("readAt".to_owned(), at.clone());
                    update.insert("endedAt".to_owned(), at);
                }
                self.update_delivery(&string(&delivery, "id"), update)
                    .await?;
            }
            moved += 1;
        }
        Ok(moved)
    }

    /// The health of every channel adapter, each asked afresh; one that
    /// fails raises `channel.down` once while it stays down.
    pub async fn check_health(&self) -> Result<Vec<ChannelHealthOf>> {
        let mut out = Vec::new();
        for channel in self.channels() {
            self.inner
                .health
                .lock()
                .unwrap_or_else(PoisonError::into_inner)
                .remove(&channel.slot);
            let (ok, detail) = self.health_of(&channel).await?;
            out.push(ChannelHealthOf {
                slot: channel.slot.clone(),
                kind: channel.kind.clone(),
                ok,
                detail,
            });
        }
        Ok(out)
    }
}

/// What a reply's refusals share.
pub(super) struct Replying<'a> {
    notifier: &'a Notifier,
    pub(super) input: &'a ReplyInput,
    address: &'a str,
    pub(super) recipient: &'a RecipientRef,
    pub(super) base: &'a Values,
    verb: &'a str,
    reference: Option<i64>,
}

impl Replying<'_> {
    async fn refuse(
        &self,
        outcome: &str,
        detail: &str,
        notice: Option<&str>,
    ) -> Result<ReplyOutcome> {
        let mut values = self.base.clone();
        values.insert("verb".to_owned(), json!(self.verb));
        if let Some(reference) = self.reference {
            values.insert("reference".to_owned(), json!(reference));
        }
        values.insert("outcome".to_owned(), json!(outcome));
        values.insert("detail".to_owned(), json!(detail));
        if let Some(notice) = notice {
            values.insert("notice".to_owned(), json!(notice));
        }
        let reply = self.notifier.record_alone(values).await?;
        self.notifier
            .echo(self.input, self.address, detail, Some(&self.recipient.id))
            .await;
        Ok(ReplyOutcome {
            outcome: outcome.to_owned(),
            reply,
            notice: notice.map(str::to_owned),
            verb: Some(self.verb.to_owned()),
            echo: Some(detail.to_owned()),
            detail: Some(detail.to_owned()),
            principal: Some(self.recipient.clone()),
        })
    }
}

/// The dispatch queue as a worker claims it (D80): the queue's claims,
/// whose prune deletes the deliveries past their retention too.
pub struct NotifierQueue {
    queue: PartQueue<NoticeWork>,
    notifier: Notifier,
}

impl NotifierQueue {
    /// The queue's claims.
    pub fn queue(&self) -> &PartQueue<NoticeWork> {
        &self.queue
    }
}

impl QueueAdapter for NotifierQueue {
    type Inner = PartQueue<NoticeWork>;
    type Output = NoticeWork;

    fn inner(&self) -> &Self::Inner {
        &self.queue
    }

    fn map_claim(&self, claim: Claim<NoticeWork>) -> Claim<Self::Output> {
        claim
    }

    async fn prune_extra(&self, limit: usize) -> Result<u64, QueueError> {
        self.notifier
            .prune(u32::try_from(limit).unwrap_or(u32::MAX))
            .await
            .map_err(|err| QueueError::Failed(err.to_string()))
    }
}

/// What [`PasswordReset`] needs of the identity service (D81): the user a
/// login names, and the write of a new password, which ends every session.
#[async_trait]
pub trait ResetIdentity: Send + Sync {
    /// The id of the user `login` names, or none.
    async fn user_of_login(&self, login: &str) -> Option<String>;
    /// Sets the user's password.
    async fn reset_password(&self, user: &str, password: &str) -> Result<(), BoxError>;
    /// Refuses for a service that takes no passwords, which has nothing to
    /// reset.
    fn require_passwords(&self) -> Result<(), BoxError> {
        Ok(())
    }
}

#[cfg(feature = "identity")]
#[async_trait]
impl ResetIdentity for crate::identity::Service {
    async fn user_of_login(&self, login: &str) -> Option<String> {
        self.store()
            .find_login(login)
            .await
            .ok()
            .map(|record| record.user.id)
    }

    async fn reset_password(&self, user: &str, password: &str) -> Result<(), BoxError> {
        crate::identity::Service::reset_password(self, user, password)
            .await
            .map_err(|err| -> BoxError { err.to_string().into() })
    }

    fn require_passwords(&self) -> Result<(), BoxError> {
        crate::identity::Service::require_passwords(self)
            .map_err(|err| -> BoxError { err.to_string().into() })
    }
}

/// Password reset over a channel (D81, D153): `request` sends a code to
/// the email address the login names, through the email adapter, held on
/// the user's email channel identity; `complete` checks it and writes the
/// new password, which ends every session of the user, and marks the
/// address verified, since its owner proved they read it. `request`
/// answers alike for a login that does not exist. Over an identity service
/// without passwords both fail, and `request` sends no code. The TypeScript
/// runtime's `passwordReset`.
pub struct PasswordReset {
    notifier: Notifier,
    identity: Arc<dyn ResetIdentity>,
}

impl PasswordReset {
    /// Password reset through `notifier` over `identity`.
    pub fn new(notifier: Notifier, identity: Arc<dyn ResetIdentity>) -> Self {
        Self { notifier, identity }
    }

    async fn identity_of(&self, login: &str) -> Result<Option<Values>> {
        let Some(user) = self.identity.user_of_login(login).await else {
            return Ok(None);
        };
        let identities = self.notifier.identities()?.to_owned();
        let address = normalise_address("email", login);
        let filter = obj(json!({
            "kind": { "eq": "email" },
            "address": { "eq": address },
            "principal": { "eq": user },
            "revokedAt": { "isNull": true },
        }));
        Ok(in_task_tenant!(self.notifier.store(), |db, _tenant| {
            let sys = self.notifier.sys(db)?;
            let existing = sys
                .table(&identities)?
                .find_one(Some(&filter), &FindOptions::default())
                .await?;
            if existing.is_none() && address.contains('@') {
                Some(
                    sys.table(&identities)?
                        .create_one(&obj(json!({
                            "kind": "email",
                            "address": address,
                            "principalKind": "user",
                            "principal": user,
                            "trust": "unverified",
                        })))
                        .await?,
                )
            } else {
                existing
            }
        }))
    }

    /// Sends a reset code to the login's address; nothing for a login that
    /// does not exist, alike.
    pub async fn request(&self, login: &str) -> Result<()> {
        self.identity.require_passwords().map_err(failed)?;
        let Some(identity) = self.identity_of(login).await? else {
            return Ok(());
        };
        self.notifier
            .start_verification(&string(&identity, "id"), "reset")
            .await
    }

    /// Checks the code and sets the password; answers whether it did.
    pub async fn complete(&self, login: &str, code: &str, password: &str) -> Result<bool> {
        self.identity.require_passwords().map_err(failed)?;
        let Some(identity) = self.identity_of(login).await? else {
            return Ok(false);
        };
        let identities = self.notifier.identities()?.to_owned();
        if text(&identity, "codePurpose") != Some("reset") {
            return Ok(false);
        }
        let (Some(hash), Some(expires)) = (
            text(&identity, "codeHash"),
            text(&identity, "codeExpiresAt"),
        ) else {
            return Ok(false);
        };
        if wire_time::parse(expires).is_none_or(|at| at < SystemTime::now()) {
            return Ok(false);
        }
        let id = key(&string(&identity, "id"));
        if hash != code_hash(code) {
            let attempts = number(&identity, "codeAttempts") + 1;
            let update = if attempts >= CODE_ATTEMPTS {
                obj(
                    json!({ "codeHash": null, "codePurpose": null, "codeExpiresAt": null, "codeAttempts": attempts }),
                )
            } else {
                obj(json!({ "codeAttempts": attempts }))
            };
            in_task_tenant!(self.notifier.store(), |db, _tenant| self
                .notifier
                .sys(db)?
                .table(&identities)?
                .update_one(&id, &update, &none())
                .await?);
            return Ok(false);
        }
        self.identity
            .reset_password(&string(&identity, "principal"), password)
            .await
            .map_err(failed)?;
        in_task_tenant!(self.notifier.store(), |db, _tenant| self
            .notifier
            .sys(db)?
            .table(&identities)?
            .update_one(
                &id,
                &obj(json!({
                    "codeHash": null, "codePurpose": null, "codeExpiresAt": null, "codeAttempts": 0,
                    "trust": "verified", "verifiedAt": at_text(SystemTime::now()),
                })),
                &none(),
            )
            .await?);
        Ok(true)
    }
}

/// The table of a user's password, whose `user` relation names the
/// database's User table (#825).
const CREDENTIAL_TABLE: &str = "UserCredential";

/// The repositories' member a table's Seats operations sit under: the
/// behavior's storage key, as for any use on the type (D103).
const SEATS_MEMBER: &str = "seats";

fn warn_no_recipients(row: &Values, route_id: &str, event: &RaisedEvent, specs: &[Value]) {
    let route_name = text(row, "name")
        .filter(|name| !name.is_empty())
        .unwrap_or(route_id);
    let mut seen = BTreeSet::new();
    let mut paths = Vec::new();
    for spec in specs {
        if let Some(path) = spec.get("path").and_then(Value::as_str) {
            if seen.insert(path) {
                paths.push(path);
            }
        }
    }
    let paths_joined = paths.join(", ");
    tracing::warn!(
        route = %route_name,
        route_id = %route_id,
        event_kind = %event.kind,
        subject_table = event.table.as_deref().unwrap_or(""),
        paths = %paths_joined,
        "route resolved no recipients"
    );
}

#[cfg(all(test, feature = "sqlite"))]
mod tests {
    use std::path::PathBuf;
    use std::sync::atomic::{AtomicU64, Ordering};
    use std::sync::OnceLock;

    use tracing::field::{Field, Visit};
    use tracing::{Event, Id, Level, Metadata, Subscriber};

    use super::super::super::sqlite;
    use super::*;

    struct TempFile(PathBuf);

    impl Drop for TempFile {
        fn drop(&mut self) {
            let _ = std::fs::remove_file(&self.0);
            let _ = std::fs::remove_file(format!("{}-wal", self.0.display()));
            let _ = std::fs::remove_file(format!("{}-shm", self.0.display()));
        }
    }

    #[derive(Default)]
    struct FieldRecorder(BTreeMap<String, String>);

    impl Visit for FieldRecorder {
        fn record_str(&mut self, field: &Field, value: &str) {
            self.0.insert(field.name().to_owned(), value.to_owned());
        }

        fn record_debug(&mut self, field: &Field, value: &dyn fmt::Debug) {
            self.0.insert(field.name().to_owned(), format!("{value:?}"));
        }
    }

    #[derive(Clone, Default)]
    struct WarnCapture {
        events: Arc<Mutex<Vec<BTreeMap<String, String>>>>,
    }

    impl Subscriber for WarnCapture {
        fn enabled(&self, metadata: &Metadata<'_>) -> bool {
            *metadata.level() <= Level::WARN
        }

        fn new_span(&self, _span: &tracing::span::Attributes<'_>) -> Id {
            Id::from_u64(1)
        }

        fn record(&self, _span: &Id, _values: &tracing::span::Record<'_>) {}

        fn record_follows_from(&self, _span: &Id, _follows: &Id) {}

        fn event(&self, event: &Event<'_>) {
            if *event.metadata().level() == Level::WARN {
                let mut recorder = FieldRecorder::default();
                event.record(&mut recorder);
                self.events.lock().unwrap().push(recorder.0);
            }
        }

        fn enter(&self, _span: &Id) {}

        fn exit(&self, _span: &Id) {}
    }

    const SQLITE_TEST_DEF: &str = r#"{
  "dialect": "sqlite",
  "clauses": {
    "eq": "%s = ?%d", "ne": "%s IS DISTINCT FROM ?%d", "gt": "%s > ?%d", "gte": "%s >= ?%d",
    "lt": "%s < ?%d", "lte": "%s <= ?%d", "ilike": "%s LIKE ?%d ESCAPE '\\'", "in": "%s IN (%s)",
    "noneOf": "(%s IN (%s)) IS NOT TRUE", "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
    "search": "%s LIKE ?%d ESCAPE '\\'", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
    "set": "%s = ?%d", "setNull": "%s = NULL", "pageKey": "page_key.%s", "placeholder": "?%d",
    "default": "", "or": " OR ", "group": "(%s)", "where": " WHERE ", "and": " AND ",
    "orderBy": " ORDER BY ", "orderTerm": "%s %s", "limit": " LIMIT %d", "offset": " OFFSET %d",
    "changed": "(%s) IS DISTINCT FROM (%s)", "never": "FALSE", "null": "NULL"
  },
  "defaultLimit": 100,
  "tables": [
    {
      "name": "Account",
      "table": "account",
      "key": "id",
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "account.id", "key": true, "required": true, "filter": ["eq", "in"]}
      ],
      "statements": {
        "columns": "\"id\"",
        "qualifiedColumns": "account.id",
        "getOne": "SELECT \"id\" FROM account WHERE id = ?1",
        "findOne": "SELECT %s FROM account%s%s LIMIT 1",
        "findMany": "SELECT %s FROM account%s%s%s",
        "count": "SELECT COUNT(*) FROM account%s",
        "insert": "INSERT INTO account (%s) VALUES (%s) RETURNING %s",
        "update": "UPDATE account SET %s WHERE id = ?%d",
        "returning": " RETURNING \"id\"",
        "updateMany": "UPDATE account SET %s%s",
        "updatedAt": "",
        "updatedBy": "",
        "delete": "DELETE FROM account WHERE id = ?1"
      }
    },
    {
      "name": "Project",
      "table": "project",
      "key": "id",
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "project.id", "key": true, "required": true, "filter": ["eq", "in"]},
        {"name": "leadId", "column": "lead_id", "field": "lead", "qualified": "project.lead_id", "relation": "Account", "filter": ["eq", "isNull"]}
      ],
      "relations": [
        {"field": "lead", "target": "Account", "probe": ""}
      ],
      "statements": {
        "columns": "\"id\", \"lead_id\"",
        "qualifiedColumns": "project.id, project.lead_id",
        "getOne": "SELECT \"id\", \"lead_id\" FROM project WHERE id = ?1",
        "findOne": "SELECT %s FROM project%s%s LIMIT 1",
        "findMany": "SELECT %s FROM project%s%s%s",
        "count": "SELECT COUNT(*) FROM project%s",
        "insert": "INSERT INTO project (%s) VALUES (%s) RETURNING %s",
        "update": "UPDATE project SET %s WHERE id = ?%d",
        "returning": " RETURNING \"id\", \"lead_id\"",
        "updateMany": "UPDATE project SET %s%s",
        "updatedAt": "",
        "updatedBy": "",
        "delete": "DELETE FROM project WHERE id = ?1"
      }
    },
    {
      "name": "Ticket",
      "table": "ticket",
      "key": "id",
      "events": [
        {"kind": "ticket.assigned", "title": "title", "urgency": "normal"}
      ],
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "ticket.id", "key": true, "required": true, "filter": ["eq", "in"]},
        {"name": "title", "column": "title", "field": "title", "qualified": "ticket.title", "required": true, "filter": ["eq"]},
        {"name": "assigneeId", "column": "assignee_id", "field": "assignee", "qualified": "ticket.assignee_id", "relation": "Account", "filter": ["eq", "isNull"]},
        {"name": "projectId", "column": "project_id", "field": "project", "qualified": "ticket.project_id", "relation": "Project", "filter": ["eq", "isNull"]}
      ],
      "relations": [
        {"field": "assignee", "target": "Account", "probe": ""},
        {"field": "project", "target": "Project", "probe": ""}
      ],
      "statements": {
        "columns": "\"id\", \"title\", \"assignee_id\", \"project_id\"",
        "qualifiedColumns": "ticket.id, ticket.title, ticket.assignee_id, ticket.project_id",
        "getOne": "SELECT \"id\", \"title\", \"assignee_id\", \"project_id\" FROM ticket WHERE id = ?1",
        "findOne": "SELECT %s FROM ticket%s%s LIMIT 1",
        "findMany": "SELECT %s FROM ticket%s%s%s",
        "count": "SELECT COUNT(*) FROM ticket%s",
        "insert": "INSERT INTO ticket (%s) VALUES (%s) RETURNING %s",
        "update": "UPDATE ticket SET %s WHERE id = ?%d",
        "returning": " RETURNING \"id\", \"title\", \"assignee_id\", \"project_id\"",
        "updateMany": "UPDATE ticket SET %s%s",
        "updatedAt": "",
        "updatedBy": "",
        "delete": "DELETE FROM ticket WHERE id = ?1"
      }
    },
    {
      "name": "Notice",
      "table": "notice",
      "key": "id",
      "notifier": "inbox",
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "notice.id", "key": true, "auto": true, "required": true, "filter": ["eq", "in"]},
        {"name": "recipient", "column": "recipient", "field": "recipient", "qualified": "notice.recipient", "required": true, "filter": ["eq", "in"]},
        {"name": "recipientKind", "column": "recipient_kind", "field": "recipientKind", "qualified": "notice.recipient_kind", "required": true, "filter": ["eq"]},
        {"name": "reference", "column": "reference", "field": "reference", "qualified": "notice.reference", "required": true, "filter": ["eq"], "sortable": true},
        {"name": "eventId", "column": "event_id", "field": "eventId", "qualified": "notice.event_id", "required": true, "filter": ["eq"]},
        {"name": "eventKind", "column": "event_kind", "field": "eventKind", "qualified": "notice.event_kind", "required": true, "filter": ["eq"]},
        {"name": "urgency", "column": "urgency", "field": "urgency", "qualified": "notice.urgency", "required": true, "filter": ["eq"]},
        {"name": "subjectTable", "column": "subject_table", "field": "subjectTable", "qualified": "notice.subject_table", "filter": ["eq"]},
        {"name": "subjectKey", "column": "subject_key", "field": "subjectKey", "qualified": "notice.subject_key", "filter": ["eq"]},
        {"name": "title", "column": "title", "field": "title", "qualified": "notice.title", "required": true, "filter": ["eq"]},
        {"name": "payload", "column": "payload", "field": "payload", "qualified": "notice.payload", "json": true},
        {"name": "route", "column": "route", "field": "route", "qualified": "notice.route", "filter": ["eq"]},
        {"name": "state", "column": "state", "field": "state", "qualified": "notice.state", "required": true, "filter": ["eq", "in"]}
      ],
      "statements": {
        "columns": "\"id\", \"recipient\", \"recipient_kind\", \"reference\", \"event_id\", \"event_kind\", \"urgency\", \"subject_table\", \"subject_key\", \"title\", \"payload\", \"route\", \"state\"",
        "qualifiedColumns": "notice.id, notice.recipient, notice.recipient_kind, notice.reference, notice.event_id, notice.event_kind, notice.urgency, notice.subject_table, notice.subject_key, notice.title, notice.payload, notice.route, notice.state",
        "getOne": "SELECT \"id\", \"recipient\", \"recipient_kind\", \"reference\", \"event_id\", \"event_kind\", \"urgency\", \"subject_table\", \"subject_key\", \"title\", \"payload\", \"route\", \"state\" FROM notice WHERE id = ?1",
        "findOne": "SELECT %s FROM notice%s%s LIMIT 1",
        "findMany": "SELECT %s FROM notice%s%s%s",
        "count": "SELECT COUNT(*) FROM notice%s",
        "insert": "INSERT INTO notice (%s) VALUES (%s) RETURNING %s",
        "update": "UPDATE notice SET %s WHERE id = ?%d",
        "returning": " RETURNING \"id\", \"recipient\", \"recipient_kind\", \"reference\", \"event_id\", \"event_kind\", \"urgency\", \"subject_table\", \"subject_key\", \"title\", \"payload\", \"route\", \"state\"",
        "updateMany": "UPDATE notice SET %s%s",
        "updatedAt": "",
        "updatedBy": "",
        "delete": "DELETE FROM notice WHERE id = ?1"
      }
    },
    {
      "name": "Delivery",
      "table": "delivery",
      "key": "id",
      "notifier": "deliveries",
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "delivery.id", "key": true, "auto": true, "required": true, "filter": ["eq"]}
      ],
      "statements": {
        "columns": "\"id\"",
        "qualifiedColumns": "delivery.id",
        "getOne": "SELECT \"id\" FROM delivery WHERE id = ?1",
        "findOne": "SELECT %s FROM delivery%s%s LIMIT 1",
        "findMany": "SELECT %s FROM delivery%s%s%s",
        "count": "SELECT COUNT(*) FROM delivery%s",
        "insert": "INSERT INTO delivery (%s) VALUES (%s) RETURNING %s",
        "update": "UPDATE delivery SET %s WHERE id = ?%d",
        "returning": " RETURNING \"id\"",
        "updateMany": "UPDATE delivery SET %s%s",
        "updatedAt": "",
        "updatedBy": "",
        "delete": "DELETE FROM delivery WHERE id = ?1"
      }
    },
    {
      "name": "NoticeRoute",
      "table": "notice_route",
      "key": "id",
      "notifier": "routes",
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "notice_route.id", "key": true, "required": true, "filter": ["eq"]},
        {"name": "name", "column": "name", "field": "name", "qualified": "notice_route.name", "required": true, "filter": ["eq"]},
        {"name": "eventKind", "column": "event_kind", "field": "eventKind", "qualified": "notice_route.event_kind", "required": true, "filter": ["eq", "in"]},
        {"name": "subjectTable", "column": "subject_table", "field": "subjectTable", "qualified": "notice_route.subject_table", "filter": ["eq"]},
        {"name": "filter", "column": "filter", "field": "filter", "qualified": "notice_route.filter", "json": true},
        {"name": "recipients", "column": "recipients", "field": "recipients", "qualified": "notice_route.recipients", "json": true, "required": true},
        {"name": "urgency", "column": "urgency", "field": "urgency", "qualified": "notice_route.urgency", "filter": ["eq"]},
        {"name": "escalation", "column": "escalation", "field": "escalation", "qualified": "notice_route.escalation", "json": true},
        {"name": "enabled", "column": "enabled", "field": "enabled", "qualified": "notice_route.enabled", "boolean": true, "required": true, "filter": ["eq"]}
      ],
      "statements": {
        "columns": "\"id\", \"name\", \"event_kind\", \"subject_table\", \"filter\", \"recipients\", \"urgency\", \"escalation\", \"enabled\"",
        "qualifiedColumns": "notice_route.id, notice_route.name, notice_route.event_kind, notice_route.subject_table, notice_route.filter, notice_route.recipients, notice_route.urgency, notice_route.escalation, notice_route.enabled",
        "getOne": "SELECT \"id\", \"name\", \"event_kind\", \"subject_table\", \"filter\", \"recipients\", \"urgency\", \"escalation\", \"enabled\" FROM notice_route WHERE id = ?1",
        "findOne": "SELECT %s FROM notice_route%s%s LIMIT 1",
        "findMany": "SELECT %s FROM notice_route%s%s%s",
        "count": "SELECT COUNT(*) FROM notice_route%s",
        "insert": "INSERT INTO notice_route (%s) VALUES (%s) RETURNING %s",
        "update": "UPDATE notice_route SET %s WHERE id = ?%d",
        "returning": " RETURNING \"id\", \"name\", \"event_kind\", \"subject_table\", \"filter\", \"recipients\", \"urgency\", \"escalation\", \"enabled\"",
        "updateMany": "UPDATE notice_route SET %s%s",
        "updatedAt": "",
        "updatedBy": "",
        "delete": "DELETE FROM notice_route WHERE id = ?1"
      }
    }
  ]
}"#;

    const SQLITE_TEST_DDL: &str = "
        CREATE TABLE account (id TEXT PRIMARY KEY);
        CREATE TABLE project (id TEXT PRIMARY KEY, lead_id TEXT);
        CREATE TABLE ticket (id TEXT PRIMARY KEY, title TEXT NOT NULL, assignee_id TEXT, project_id TEXT);
        CREATE TABLE notice (
            id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
            recipient TEXT NOT NULL,
            recipient_kind TEXT NOT NULL DEFAULT 'user',
            reference INTEGER NOT NULL,
            event_id TEXT NOT NULL,
            event_kind TEXT NOT NULL,
            urgency TEXT NOT NULL,
            subject_table TEXT,
            subject_key TEXT,
            title TEXT NOT NULL,
            payload TEXT,
            route TEXT,
            state TEXT NOT NULL DEFAULT 'unread'
        );
        CREATE TABLE delivery (id TEXT PRIMARY KEY);
        CREATE TABLE notice_route (
            id TEXT PRIMARY KEY,
            name TEXT NOT NULL,
            event_kind TEXT NOT NULL,
            subject_table TEXT,
            filter TEXT,
            recipients TEXT NOT NULL,
            urgency TEXT,
            escalation TEXT,
            enabled INTEGER NOT NULL DEFAULT 1
        );
    ";

    const TEST_DISPATCH_QUEUE: &str = r#"{
      "name": "NoticeWork",
      "database": "test",
      "table": "notice_work_queue",
      "retries": 5,
      "backoffSeconds": 30,
      "maxBackoffSeconds": 3600,
      "leaseSeconds": 60,
      "retainSeconds": 604800,
      "fields": [{"name": "step", "column": "step"}],
      "statements": {
        "insert": "INSERT INTO notice_work_queue",
        "dueIn": "now()",
        "expire": "UPDATE notice_work_queue SET state = 'dead'",
        "claim": "SELECT 1",
        "complete": "UPDATE notice_work_queue SET state = 'done'",
        "fail": "UPDATE notice_work_queue SET state = 'ready'",
        "extend": "UPDATE notice_work_queue SET state = 'claimed'",
        "release": "UPDATE notice_work_queue SET state = 'ready'",
        "prune": "DELETE FROM notice_work_queue",
        "slot": "SELECT true",
        "nextDue": "SELECT NULL"
      },
      "sqliteStatements": {
        "insert": "INSERT INTO notice_work_queue",
        "dueIn": "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')",
        "expire": "UPDATE notice_work_queue SET state = 'dead'",
        "claim": "SELECT 1",
        "complete": "UPDATE notice_work_queue SET state = 'done'",
        "fail": "UPDATE notice_work_queue SET state = 'ready'",
        "extend": "UPDATE notice_work_queue SET state = 'claimed'",
        "release": "UPDATE notice_work_queue SET state = 'ready'",
        "prune": "DELETE FROM notice_work_queue",
        "due": "SELECT 1"
      }
    }"#;

    fn test_definition() -> std::result::Result<&'static Definition, Error> {
        static DEF: OnceLock<Definition> = OnceLock::new();
        Ok(DEF.get_or_init(|| Definition::parse(SQLITE_TEST_DEF).expect("parse test definition")))
    }

    fn open_test_notifier() -> (TempFile, Store, Notifier) {
        open_with_definition(test_definition)
    }

    fn open_with_definition(
        definition: fn() -> Result<&'static Definition, Error>,
    ) -> (TempFile, Store, Notifier) {
        static SEQ: AtomicU64 = AtomicU64::new(0);
        let path = std::env::temp_dir().join(format!(
            "notify_path_test_{}_{}.sqlite",
            std::process::id(),
            SEQ.fetch_add(1, Ordering::Relaxed)
        ));
        {
            let conn = sqlite::rusqlite::Connection::open(&path).expect("open sqlite file");
            conn.execute_batch(SQLITE_TEST_DDL).expect("apply ddl");
        }
        let db = Arc::new(sqlite::Database::open(&path).expect("open sqlite database"));
        let store = Store::Sqlite(sqlite::Tables::new(db, definition));
        let dispatch = QueueDefinition::parse(TEST_DISPATCH_QUEUE).expect("dispatch queue");
        let notifier = Notifier::new(store.clone(), dispatch).expect("new notifier");
        (TempFile(path), store, notifier)
    }

    #[test]
    fn route_resolves_relation_by_field_name_and_key_member() {
        let (_guard, store, notifier) = open_test_notifier();
        let capture = WarnCapture::default();
        let events = capture.events.clone();
        let rt = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        crate::test_log::with_default(capture, || {
            rt.block_on(async {
                let mut client = store.client().await.unwrap();
                let tx = client.transaction().await.unwrap();
                let sys = tx.db().repositories(test_definition().unwrap()).unwrap();
                sys.table("Account").unwrap().create_one(&obj(json!({ "id": "u-ben" }))).await.unwrap();
                sys.table("Account").unwrap().create_one(&obj(json!({ "id": "u-cal" }))).await.unwrap();
                sys.table("Project").unwrap().create_one(&obj(json!({ "id": "p-1", "leadId": "u-cal" }))).await.unwrap();
                sys.table("Ticket").unwrap().create_one(&obj(json!({ "id": "t-1", "title": "Fix valve", "assigneeId": "u-ben", "projectId": "p-1" }))).await.unwrap();
                for (id, name, path) in [
                    ("r-1", "By field", "assignee"),
                    ("r-2", "By key", "assigneeId"),
                    ("r-3", "Multi-hop field", "project.lead"),
                    ("r-4", "Multi-hop key", "project.leadId"),
                ] {
                    sys.table("NoticeRoute").unwrap().create_one(&obj(json!({
                        "id": id,
                        "name": name,
                        "eventKind": "ticket.assigned",
                        "subjectTable": "Ticket",
                        "recipients": [{ "path": path }],
                        "enabled": true,
                    }))).await.unwrap();
                }
                tx.commit().await.unwrap();

                let mut work = NoticeWork::step("route");
                work.event = Some(json!({
                    "id": "ev-1",
                    "table": "Ticket",
                    "key": "t-1",
                    "kind": "ticket.assigned",
                    "payload": {},
                    "at": 0,
                }));
                notifier.handle(work).await.unwrap();

                let mut ben = notifier.inbox(&RecipientRef::user("u-ben"), &[], None).await.unwrap();
                let mut cal = notifier.inbox(&RecipientRef::user("u-cal"), &[], None).await.unwrap();
                assert_eq!(ben.len(), 1);
                assert_eq!(cal.len(), 1);
                assert_eq!(ben.pop().unwrap()["title"], json!("Fix valve"));
                assert_eq!(cal.pop().unwrap()["title"], json!("Fix valve"));
            });
        });
        assert!(
            events.lock().unwrap().is_empty(),
            "unexpected warnings: {:?}",
            events.lock().unwrap()
        );
    }

    /// A table of the test definition, its statements the repositories'
    /// own over `columns`, each `(field, column, json)`.
    fn team_table(name: &str, table: &str, columns: &[(&str, &str, bool)], extra: Value) -> Value {
        let quoted: Vec<String> = columns.iter().map(|(_, c, _)| format!("\"{c}\"")).collect();
        let qualified: Vec<String> = columns
            .iter()
            .map(|(_, c, _)| format!("{table}.{c}"))
            .collect();
        let quoted = quoted.join(", ");
        let mut def = json!({
            "name": name,
            "table": table,
            "key": "id",
            "columns": columns.iter().map(|(field, column, json)| json!({
                "name": field, "column": column, "field": field,
                "qualified": format!("{table}.{column}"), "key": *field == "id",
                "required": *field == "id", "json": json, "filter": ["eq", "in"],
            })).collect::<Vec<_>>(),
            "statements": {
                "columns": quoted,
                "qualifiedColumns": qualified.join(", "),
                "getOne": format!("SELECT {quoted} FROM {table} WHERE id = ?1"),
                "findOne": format!("SELECT %s FROM {table}%s%s LIMIT 1"),
                "findMany": format!("SELECT %s FROM {table}%s%s%s"),
                "count": format!("SELECT COUNT(*) FROM {table}%s"),
                "insert": format!("INSERT INTO {table} (%s) VALUES (%s) RETURNING %s"),
                "update": format!("UPDATE {table} SET %s WHERE id = ?%d"),
                "returning": format!(" RETURNING {quoted}"),
                "updateMany": format!("UPDATE {table} SET %s%s"),
                "updatedAt": "",
                "updatedBy": "",
                "delete": format!("DELETE FROM {table} WHERE id = ?1"),
            }
        });
        if let (Value::Object(def), Value::Object(extra)) = (&mut def, extra) {
            def.extend(extra);
        }
        def
    }

    fn fan_out_definition() -> Result<&'static Definition, Error> {
        static DEF: OnceLock<Definition> = OnceLock::new();
        Ok(DEF.get_or_init(|| {
            let mut def: Value = serde_json::from_str(SQLITE_TEST_DEF).unwrap();
            let mut preferences = team_table(
                "NoticePreference",
                "pref",
                &[
                    ("id", "id", false),
                    ("principal", "principal", false),
                    ("eventKind", "kind", false),
                    ("urgency", "urgency", false),
                    ("digest", "digest", false),
                    ("timeZone", "zone", false),
                ],
                json!({"notifier":"preferences"}),
            );
            preferences["columns"][1]["filter"] = json!(["eq", "isNull"]);
            def["tables"].as_array_mut().unwrap().push(preferences);
            Definition::parse(&def.to_string()).unwrap()
        }))
    }

    fn ticket_event() -> RaisedEvent {
        RaisedEvent {
            id: "ev-1".into(),
            table: Some("Ticket".into()),
            key: Some("t-1".into()),
            kind: "ticket.assigned".into(),
            ..RaisedEvent::default()
        }
    }

    #[tokio::test]
    async fn fan_out_reuses_shared_reads_but_checks_each_reader_and_their_preferences() {
        let (_guard, store, notifier) = open_with_definition(fan_out_definition);
        let expansions = Arc::new(Mutex::new(Vec::new()));
        let calls = expansions.clone();
        // 23:30 UTC is already the next day in Paris.
        let notifier = notifier
            .with_clock(Arc::new(|| UNIX_EPOCH + Duration::from_secs(1_804_721_400)))
            .with_expand(Arc::new(move |input| {
                calls
                    .lock()
                    .unwrap()
                    .push(json!([input["rule"], input["start"]]));
                Vec::new()
            }));
        let mut client = store.client().await.unwrap();
        let tx = client.transaction().await.unwrap();
        // Change the source rows between inserts. A repeated title or
        // everyone read would observe the change within the first route.
        tx.db().batch_execute("
            INSERT INTO ticket (id, title) VALUES ('t-1', 'Original');
            CREATE TABLE pref (id TEXT PRIMARY KEY, principal TEXT, kind TEXT, urgency TEXT, digest TEXT, zone TEXT);
            INSERT INTO pref VALUES
                ('shared', NULL, 'ticket.assigned', 'digest', 'daily', 'Europe/Paris'),
                ('own', 'bob', '*', '*', 'weekly', 'UTC');
            CREATE TRIGGER between_notices AFTER INSERT ON notice BEGIN
                UPDATE ticket SET title = 'Updated' WHERE NEW.recipient = 'alice';
                UPDATE pref SET digest = 'monthly' WHERE principal IS NULL AND NEW.recipient = 'bob';
                DELETE FROM ticket WHERE NEW.recipient = 'dana';
            END;
        ").await.unwrap();

        let event = ticket_event();
        for (id, names) in [
            ("one", &["alice", "bob", "chris"][..]),
            ("two", &["dana", "eli"][..]),
        ] {
            let recipients: Vec<_> = names.iter().map(|name| json!({"principal":name})).collect();
            let route = obj(json!({"id":id, "urgency":DIGEST, "recipients":recipients}));
            notifier.route_by(tx.db(), &event, &route).await.unwrap();
        }
        let notices = notifier
            .sys(tx.db())
            .unwrap()
            .table("Notice")
            .unwrap()
            .find_many(None, &many(10))
            .await
            .unwrap()
            .rows;
        let titles: BTreeMap<_, _> = notices
            .iter()
            .map(|notice| (string(notice, "recipient"), string(notice, "title")))
            .collect();
        assert_eq!(
            json!(titles),
            json!({
                "alice":"Original", "bob":"Original", "chris":"Original", "dana":"Updated"
            })
        );
        assert_eq!(
            json!(*expansions.lock().unwrap()),
            json!([
                ["daily", "2027-03-11T00:00"],
                ["weekly", "2027-03-10T00:00"],
                ["daily", "2027-03-11T00:00"],
                ["monthly", "2027-03-11T00:00"]
            ])
        );
        tx.commit().await.unwrap();
    }

    #[tokio::test]
    async fn fan_out_defers_shared_reads_until_a_new_notice_needs_them() {
        // The definition names a preferences table that does not exist.
        let (_guard, store, notifier) = open_with_definition(fan_out_definition);
        let mut client = store.client().await.unwrap();
        let tx = client.transaction().await.unwrap();
        tx.db()
            .batch_execute("INSERT INTO ticket (id, title) VALUES ('t-1', 'Original')")
            .await
            .unwrap();
        let mut event = ticket_event();
        let route = obj(json!({"id":"one", "recipients":[{"principal":"alice"}]}));
        event.urgency = Some(RECORD.into());
        notifier.route_by(tx.db(), &event, &route).await.unwrap();
        // The duplicate must skip delivery even with normal urgency.
        event.urgency = Some(NORMAL.into());
        notifier.route_by(tx.db(), &event, &route).await.unwrap();

        // The access check fails closed, so even a system title read
        // (which would fail on the missing table) must be skipped.
        tx.db().batch_execute("DROP TABLE ticket").await.unwrap();
        event.id = "ev-2".into();
        notifier.route_by(tx.db(), &event, &route).await.unwrap();
        let notices = notifier
            .sys(tx.db())
            .unwrap()
            .table("Notice")
            .unwrap()
            .find_many(None, &many(10))
            .await
            .unwrap()
            .rows;
        assert_eq!(notices.len(), 1);
        assert_eq!(text(&notices[0], "urgency"), Some(RECORD));
        tx.commit().await.unwrap();
    }

    /// The test definition with teams (#735): `Team`, its `@teamMembers`
    /// `TeamMember`, and `Memo`, whose rows' audience may name a team.
    fn teams_definition() -> &'static Definition {
        static DEF: OnceLock<Definition> = OnceLock::new();
        DEF.get_or_init(|| {
            let mut def: Value = serde_json::from_str(SQLITE_TEST_DEF).expect("the test definition");
            let tables = def["tables"].as_array_mut().expect("its tables");
            tables.push(team_table("Team", "team", &[("id", "id", false)], json!({})));
            tables.push(team_table(
                "TeamMember",
                "team_member",
                &[("id", "id", false), ("team", "team", false), ("member", "member", false)],
                json!({
                    "access": "teamMembers",
                    "teams": "WITH RECURSIVE teams(id) AS (SELECT m.\"team\" FROM \"team_member\" AS m WHERE m.\"member\" IN (SELECT value FROM json_each(?1)) UNION SELECT m.\"team\" FROM \"team_member\" AS m JOIN teams ON m.\"member\" = teams.id) SELECT id FROM teams",
                }),
            ));
            tables.push(team_table(
                "Memo",
                "memo",
                &[
                    ("id", "id", false),
                    ("title", "title", false),
                    ("effectiveAudience", "effective_audience", true),
                    ("agentAccess", "agent_access", false),
                ],
                json!({"audience": {"effective": "memo.effective_audience", "agents": "memo.agent_access"}}),
            ));
            Definition::parse(&def.to_string()).expect("parse the teams definition")
        })
    }

    // A subscriber's teams are read when its read of a row is checked, at
    // a fan-out in the route's transaction and at a poll (#1167): a member
    // of a team reads a row whose audience names the team, one outside it
    // does not, and one removed from it no longer does.
    #[test]
    fn a_reader_reads_a_row_named_for_its_team_while_it_is_a_member() {
        const TEAM: &str = "5c0f7b1e-8d2a-4e3b-9c4d-1a2b3c4d5e6f";
        const MEMBER: &str = "7e2a9c4b-1f3d-4b5e-8a6c-2b3c4d5e6f70";
        const OTHER: &str = "8f3b0d5c-2a4e-4c6f-9b7d-3c4d5e6f7081";
        const MEMO: &str = "9a4c1e6d-3b5f-4d70-8c8e-4d5e6f708192";
        static SEQ: AtomicU64 = AtomicU64::new(0);
        let path = std::env::temp_dir().join(format!(
            "notify_teams_test_{}_{}.sqlite",
            std::process::id(),
            SEQ.fetch_add(1, Ordering::Relaxed)
        ));
        let _guard = TempFile(path.clone());
        {
            let conn = sqlite::rusqlite::Connection::open(&path).expect("open sqlite file");
            conn.execute_batch(SQLITE_TEST_DDL).expect("apply ddl");
            conn.execute_batch(&format!(
                "CREATE TABLE team (id TEXT PRIMARY KEY);
                 CREATE TABLE team_member (id TEXT PRIMARY KEY, team TEXT NOT NULL, member TEXT NOT NULL);
                 CREATE TABLE memo (id TEXT PRIMARY KEY, title TEXT, effective_audience TEXT, agent_access TEXT NOT NULL DEFAULT 'followRole');
                 INSERT INTO team (id) VALUES ('{TEAM}');
                 INSERT INTO team_member (id, team, member) VALUES ('m1', '{TEAM}', '{MEMBER}');
                 INSERT INTO memo (id, title, effective_audience) VALUES ('{MEMO}', 'Plan', '[\"{TEAM}\"]');"
            ))
            .expect("the teams");
        }
        let db = Arc::new(sqlite::Database::open(&path).expect("open sqlite database"));
        let store = Store::Sqlite(sqlite::Tables::new(Arc::clone(&db), || {
            Ok(teams_definition())
        }));
        let dispatch = QueueDefinition::parse(TEST_DISPATCH_QUEUE).expect("dispatch queue");
        let notifier = Notifier::new(store.clone(), dispatch).expect("new notifier");
        let rt = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        rt.block_on(async {
            let (member, other) = (RecipientRef::user(MEMBER), RecipientRef::user(OTHER));
            // A poll's check, on a connection of its own.
            assert!(
                notifier
                    .reads_row(Some(&member), "Memo", MEMO)
                    .await
                    .unwrap(),
                "a member reads the team's row"
            );
            assert!(
                !notifier
                    .reads_row(Some(&other), "Memo", MEMO)
                    .await
                    .unwrap(),
                "one outside the team does not"
            );
            // A fan-out's, in the route's transaction.
            let mut client = store.client().await.unwrap();
            let tx = client.transaction().await.unwrap();
            assert!(notifier
                .row_read_by(tx.db(), Some(&member), "Memo", MEMO)
                .await
                .unwrap());
            assert!(!notifier
                .row_read_by(tx.db(), Some(&other), "Memo", MEMO)
                .await
                .unwrap());
            tx.commit().await.unwrap();
            drop(client);
            db.write(|connection| {
                connection
                    .execute("DELETE FROM team_member WHERE id = 'm1'", [])
                    .map_err(|err| Error::Database(err.to_string()))
            })
            .unwrap();
            assert!(
                !notifier
                    .reads_row(Some(&member), "Memo", MEMO)
                    .await
                    .unwrap(),
                "a member removed from the team no longer reads its row"
            );
        });
    }

    #[test]
    fn route_zero_recipients_logs_warning_and_completes() {
        let (_guard, store, notifier) = open_test_notifier();
        let capture = WarnCapture::default();
        let events = capture.events.clone();
        let rt = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        crate::test_log::with_default(capture, || {
            rt.block_on(async {
                let mut client = store.client().await.unwrap();
                let tx = client.transaction().await.unwrap();
                let sys = tx.db().repositories(test_definition().unwrap()).unwrap();
                sys.table("Ticket").unwrap().create_one(&obj(json!({ "id": "t-1", "title": "Fix valve", "assigneeId": null, "projectId": null }))).await.unwrap();
                sys.table("NoticeRoute").unwrap().create_one(&obj(json!({
                    "id": "r-missing",
                    "name": "Broken route",
                    "eventKind": "ticket.assigned",
                    "subjectTable": "Ticket",
                    "recipients": [{ "path": "nonexistent" }],
                    "enabled": true,
                }))).await.unwrap();
                sys.table("NoticeRoute").unwrap().create_one(&obj(json!({
                    "id": "r-null",
                    "name": "Unassigned route",
                    "eventKind": "ticket.assigned",
                    "subjectTable": "Ticket",
                    "recipients": [{ "path": "assignee" }],
                    "enabled": true,
                }))).await.unwrap();
                tx.commit().await.unwrap();

                let mut work = NoticeWork::step("route");
                work.event = Some(json!({
                    "id": "ev-2",
                    "table": "Ticket",
                    "key": "t-1",
                    "kind": "ticket.assigned",
                    "payload": {},
                    "at": 0,
                }));
                notifier.handle(work).await.unwrap();

                let client = store.client().await.unwrap();
                let notices = client
                    .db()
                    .repositories(test_definition().unwrap())
                    .unwrap()
                    .table("Notice")
                    .unwrap()
                    .find_many(None, &many(10))
                    .await
                    .unwrap();
                assert!(notices.rows.is_empty());
            });
        });
        let captured = events.lock().unwrap();
        assert_eq!(captured.len(), 2, "captured warnings: {captured:?}");
        assert_eq!(
            captured[0].get("message").map(String::as_str),
            Some("route resolved no recipients")
        );
        assert_eq!(
            captured[0].get("route").map(String::as_str),
            Some("Broken route")
        );
        assert_eq!(
            captured[0].get("paths").map(String::as_str),
            Some("nonexistent")
        );
        assert_eq!(
            captured[1].get("message").map(String::as_str),
            Some("route resolved no recipients")
        );
        assert_eq!(
            captured[1].get("route").map(String::as_str),
            Some("Unassigned route")
        );
        assert_eq!(
            captured[1].get("paths").map(String::as_str),
            Some("assignee")
        );
    }

    fn role_definition() -> Definition {
        let mut def: Value = serde_json::from_str(SQLITE_TEST_DEF).unwrap();
        let tables = def["tables"].as_array_mut().unwrap();
        for part in ["definitions", "runs", "policies", "approvals", "controls"] {
            tables.push(team_table(
                part,
                part,
                &[("id", "id", false)],
                json!({"agents": part}),
            ));
        }
        tables.push(team_table("UserRoleGrant", "user_grant",
            &[("id", "id", false), ("userId", "user_id", false), ("roleId", "role_id", false)],
            json!({"tenantScoped": true, "relations": [{"field":"role","target":"Job","probe":""}]})));
        tables.push(team_table(
            "Job",
            "job",
            &[
                ("id", "id", false),
                ("name", "name", false),
                ("permissions", "permissions", true),
                ("reaches", "reaches", true),
            ],
            json!({}),
        ));
        let mut grants = team_table(
            "Grant",
            "active_grant",
            &[
                ("id", "id", false),
                ("holder", "holder", false),
                ("role", "role", false),
                ("targetType", "target_type", false),
                ("targetId", "target_id", false),
                ("startsAt", "start", false),
                ("endsAt", "end_time", false),
                ("revokedAt", "revoked", false),
            ],
            json!({"access":"grants"}),
        );
        for column in grants["columns"].as_array_mut().unwrap() {
            column["filter"] = json!(["eq", "lte", "gt", "isNull"]);
        }
        tables.push(grants);
        Definition::parse(&def.to_string()).unwrap()
    }

    fn open_roles(
        definition: fn() -> Result<&'static Definition, Error>,
    ) -> (TempFile, Notifier, crate::orm::agents::Agents) {
        let file =
            TempFile(std::env::temp_dir().join(format!("roles_{}.sqlite", uuid::Uuid::new_v4())));
        sqlite::rusqlite::Connection::open(&file.0).unwrap().execute_batch(r#"
            CREATE TABLE job (id TEXT PRIMARY KEY, name TEXT UNIQUE, permissions TEXT, reaches TEXT, tenant_id TEXT);
            INSERT INTO job VALUES
                ('a','reader','["read","shared"]','["Ticket:team"]','alpha'),
                ('z','writer','["write","shared","write"]','["Ticket:project"]','alpha'),
                ('b','owner','["admin"]','["Ticket:secret"]','beta');
            CREATE TABLE user_grant (id TEXT PRIMARY KEY, user_id TEXT, role_id TEXT, tenant_id TEXT);
            INSERT INTO user_grant VALUES
                ('1','u','z','alpha'), ('2','u','a','alpha'), ('3','u','z','alpha'),
                ('4','u','removed','alpha'), ('5','u',NULL,'alpha'), ('6','u','b','beta');
            CREATE TABLE active_grant (id TEXT PRIMARY KEY, holder TEXT, role TEXT, target_type TEXT,
                                       target_id TEXT, start TEXT, end_time TEXT, revoked TEXT);
            INSERT INTO active_grant VALUES
                ('g1','p','writer','Project','x','2000-01-01T00:00:00Z',NULL,NULL),
                ('g2','p','writer','Project','y','2000-01-01T00:00:00Z',NULL,NULL),
                ('g3','p','reader','Team','t','2000-01-01T00:00:00Z',NULL,NULL),
                ('g4','p','removed','Team','u','2000-01-01T00:00:00Z',NULL,NULL),
                ('g5','p','owner','Team','v','2000-01-01T00:00:00Z',NULL,'2001-01-01T00:00:00Z');
        "#).unwrap();
        let db = Arc::new(sqlite::Database::open(&file.0).unwrap());
        let store = Store::Sqlite(sqlite::Tables::new(db, definition));
        let queue = QueueDefinition::parse(TEST_DISPATCH_QUEUE).unwrap();
        let notifier = Notifier::new(store.clone(), queue.clone()).unwrap();
        let agents =
            crate::orm::agents::Agents::new(store, queue, "https://example.test/agents").unwrap();
        (file, notifier, agents)
    }

    #[tokio::test]
    async fn user_roles_without_access_grants_agree_and_stay_in_tenant() {
        use crate::tenancy::{scope_tenant, TenantContext};
        let (file, notifier, agents) = open_roles(|| {
            static DEF: OnceLock<Definition> = OnceLock::new();
            Ok(DEF.get_or_init(|| {
                let mut def = role_definition();
                def.tables.retain(|t| t.name != "Grant");
                def
            }))
        });
        let user = RecipientRef::user("u");
        let client = notifier.store().client().await.unwrap();
        assert_eq!(
            notifier.current_permissions(&user).await.unwrap(),
            Some(vec![])
        );
        assert!(agents
            .permissions_of("user", "u", None, None)
            .await
            .unwrap()
            .is_empty());
        assert!(notifier
            .role_holders(client.db(), "writer")
            .await
            .unwrap()
            .is_empty());
        for (tenant, expected) in [
            ("alpha", vec!["write", "shared", "read"]),
            ("beta", vec!["admin"]),
        ] {
            scope_tenant(TenantContext::for_test(tenant, None), async {
                let held = notifier.current_permissions(&user).await.unwrap().unwrap();
                assert_eq!(held, expected);
                assert_eq!(
                    agents
                        .permissions_of("user", "u", None, None)
                        .await
                        .unwrap(),
                    held
                );
                let writers = notifier.role_holders(client.db(), "writer").await.unwrap();
                assert_eq!(writers.is_empty(), tenant != "alpha");
            })
            .await;
        }
        sqlite::rusqlite::Connection::open(&file.0)
            .unwrap()
            .execute_batch("DROP TABLE job")
            .unwrap();
        scope_tenant(TenantContext::for_test("alpha", None), async {
            assert!(notifier.current_permissions(&user).await.is_err());
            assert!(agents
                .permissions_of("user", "u", None, None)
                .await
                .is_err());
            assert!(agents
                .permissions_of("user", "absent", None, None)
                .await
                .unwrap()
                .is_empty());
        })
        .await;
    }

    #[tokio::test]
    async fn conflicting_user_roles_do_not_preserve_old_permissions() {
        let (_file, notifier, agents) = open_roles(|| {
            static DEF: OnceLock<Definition> = OnceLock::new();
            Ok(DEF.get_or_init(|| {
                let mut def = role_definition();
                for table in &mut def.tables {
                    match table.name.as_str() {
                        "UserRoleGrant" => table.tenant_scoped = false,
                        "Account" => table.access = Some("roles".into()),
                        _ => {}
                    }
                }
                def
            }))
        });
        let user = RecipientRef::user("u");
        assert_eq!(
            notifier.current_permissions(&user).await.unwrap(),
            Some(vec![])
        );
        assert!(agents
            .permissions_of("user", "u", None, None)
            .await
            .unwrap()
            .is_empty());
    }

    #[tokio::test]
    async fn access_roles_are_batched_by_name_and_fall_back_by_id_for_users() {
        use crate::tenancy::{scope_tenant, TenantContext};
        let (_file, notifier, agents) = open_roles(|| {
            static DEF: OnceLock<Definition> = OnceLock::new();
            Ok(DEF.get_or_init(|| {
                let mut def = role_definition();
                for table in &mut def.tables {
                    match table.name.as_str() {
                        "UserRoleGrant" => {
                            table.tenant_scoped = false;
                            table.relations.clear();
                        }
                        "Job" => {
                            table.access = Some("roles".into());
                            table.tenant_scoped = true;
                            // No per-grant find_one may be needed for ids or names.
                            table.statements.find_one = "invalid singleton lookup".to_owned();
                        }
                        _ => {}
                    }
                }
                def
            }))
        });
        let user = RecipientRef::user("u");
        assert_eq!(
            notifier.current_permissions(&user).await.unwrap(),
            Some(vec![])
        );
        assert!(agents
            .permissions_of("user", "u", None, None)
            .await
            .unwrap()
            .is_empty());
        scope_tenant(TenantContext::for_test("alpha", None), async {
            let held = notifier.current_permissions(&user).await.unwrap().unwrap();
            assert_eq!(held, ["write", "shared", "read"]);
            assert_eq!(
                agents
                    .permissions_of("user", "u", None, None)
                    .await
                    .unwrap(),
                held
            );
            let party = RecipientRef {
                kind: "party".into(),
                id: "p".into(),
                table: Some("Company".into()),
            };
            let reader = notifier.reader_of(&party).await.unwrap();
            let grants = reader.grants.unwrap();
            assert_eq!(grants.len(), 4);
            assert_eq!(grants[0].reaches["Ticket"], ["project"]);
            assert_eq!(grants[1].target_id, "y");
            assert_eq!(grants[2].reaches["Ticket"], ["team"]);
            assert!(grants[3].reaches.is_empty());
            let permissions = |grant| agents.permissions_of("party", "p", Some("Company"), grant);
            assert_eq!(permissions(None).await.unwrap(), held);
            assert_eq!(permissions(Some("g3")).await.unwrap(), ["read", "shared"]);
            assert!(permissions(Some("g5")).await.unwrap().is_empty());
        })
        .await;
    }
}
