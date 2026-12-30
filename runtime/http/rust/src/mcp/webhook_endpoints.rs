//! Webhook endpoints over REST (#821): the thirteen operations of an API's
//! `@webhookEndpointOperations` set, with which another system that speaks
//! no MCP registers a URL for one of the API's events, keeps it with no
//! renewal, rotates its signing secret, and reads what was sent to it. Go's
//! `mcp.WebhookEndpoints` and TypeScript's `WebhookEndpoints` answer alike:
//! `runtime/http/testdata/webhook_endpoints_parity.json` holds the three to
//! it.
//!
//! An endpoint is a row of the `@mcpEvents("subscriptions", { endpoints:
//! true })` table, so what follows its registration is what an MCP client's
//! subscription has already: an event fans out to it under the same checks
//! ([`super::McpEventBridge`]), its deliveries are messages of the
//! `@mcpEvents("deliveries")` queue, and the queue's worker signs and sends
//! them ([`super::McpWebhookDeliveries`]).
//!
//! This module holds what a generated router needs of the operations, with
//! no driver, so that a hostless build stays free of one: the service as it
//! calls it ([`WebhookEndpointHandler`]), its caller, and what is answered.
//! [`WebhookEndpoints`] is the service over a database.

use async_trait::async_trait;
use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::auth::{has_any_permission, Authenticator, Principal};
use crate::error::ApiError;
use crate::page::{Page, PageRequest};

#[cfg(all(test, any(feature = "postgres", feature = "sqlite")))]
mod parity;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod sql;

#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub use sql::WebhookEndpoints;

/// The event of the delivery `testWebhookEndpoint` puts on the queue. No
/// event of an API has the name.
pub const WEBHOOK_TEST_EVENT: &str = "webhook.test";

/// How long a rotated secret still signs beside the new one when the
/// request does not say: a day, in seconds.
pub const DEFAULT_WEBHOOK_SECRET_OVERLAP_SECONDS: u64 = 86_400;

/// The longest a rotated secret may sign beside the new one: seven days, in
/// seconds.
pub const MAX_WEBHOOK_SECRET_OVERLAP_SECONDS: u64 = 604_800;

/// An event an endpoint may be registered for, as its caller sees it.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct WebhookEvent {
    pub name: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
    /// The JSON Schema of the filter an endpoint may give; `None` for an
    /// event that takes none.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub filter_schema: Option<Value>,
    pub payload_schema: Value,
}

/// What `createWebhookEndpoint` takes.
#[derive(Clone, Default, PartialEq, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct CreateWebhookEndpointInput {
    pub event: String,
    pub url: String,
    #[serde(default)]
    pub filter: Option<Value>,
    #[serde(default)]
    pub description: Option<String>,
    #[serde(default)]
    pub secret: Option<String>,
}

// A derived Debug would print the secret (#821).
impl std::fmt::Debug for CreateWebhookEndpointInput {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("CreateWebhookEndpointInput")
            .field("event", &self.event)
            .finish_non_exhaustive()
    }
}

/// What `updateWebhookEndpoint` changes. The outer `None` is a member the
/// request left out, which stays as it is; the inner one a member it sent as
/// null, which clears a filter or a description.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct UpdateWebhookEndpointInput {
    pub url: Option<Option<String>>,
    pub filter: Option<Option<Value>>,
    pub description: Option<Option<String>>,
}

impl UpdateWebhookEndpointInput {
    /// The update of a request's `body` as it was sent, which alone tells
    /// null from absent: the input's own type reads both as none.
    pub fn of(body: Option<&Value>) -> Self {
        let member = |name: &str| body.and_then(|body| body.get(name));
        let text = |name: &str| member(name).map(|value| value.as_str().map(str::to_owned));
        Self {
            url: text("url"),
            filter: member("filter").map(|value| (!value.is_null()).then(|| value.clone())),
            description: text("description"),
        }
    }
}

/// What `rotateWebhookEndpointSecret` takes.
#[derive(Clone, Default, PartialEq, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct RotateWebhookEndpointSecretInput {
    #[serde(default)]
    pub secret: Option<String>,
    #[serde(default)]
    pub overlap_seconds: Option<i64>,
}

impl std::fmt::Debug for RotateWebhookEndpointSecretInput {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("RotateWebhookEndpointSecretInput")
            .field("overlap_seconds", &self.overlap_seconds)
            .finish_non_exhaustive()
    }
}

/// Whether an endpoint is sent its events.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum WebhookEndpointStatus {
    Active,
    Disabled,
}

/// Who disabled an endpoint: its owner, a caller who manages them, or the
/// deliverer, once too many deliveries died.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum WebhookEndpointDisabledReason {
    Owner,
    Manager,
    Failures,
}

impl WebhookEndpointDisabledReason {
    /// The reason as its column holds it and an answer writes it.
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Owner => "owner",
            Self::Manager => "manager",
            Self::Failures => "failures",
        }
    }
}

/// An endpoint as an operation answers it. No answer holds its secret but
/// [`WebhookEndpointSecret`].
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct WebhookEndpoint {
    /// Its id, a UUID in base62.
    pub id: String,
    pub event: String,
    /// Its URL, of which a caller who does not own it reads the origin
    /// alone.
    pub url: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub filter: Option<Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
    /// `<kind>:<subject>` of the principal that registered it.
    pub owner: String,
    /// Whether the caller owns it.
    pub mine: bool,
    pub status: WebhookEndpointStatus,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub disabled_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub disabled_reason: Option<WebhookEndpointDisabledReason>,
    /// Until when the secret before the last rotation signs too.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub previous_secret_until: Option<String>,
    pub created_at: String,
    pub updated_at: String,
}

/// The answer of a create and of a rotation, the only two that hold a
/// secret.
#[derive(Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct WebhookEndpointSecret {
    pub endpoint: WebhookEndpoint,
    pub secret: String,
}

impl std::fmt::Debug for WebhookEndpointSecret {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("WebhookEndpointSecret")
            .field("endpoint", &self.endpoint)
            .finish_non_exhaustive()
    }
}

/// Where a delivery is.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum WebhookDeliveryState {
    Waiting,
    Sending,
    Delivered,
    Dead,
}

impl WebhookDeliveryState {
    /// The queue's state of a delivery in this one.
    pub fn queue_state(self) -> &'static str {
        match self {
            Self::Waiting => "ready",
            Self::Sending => "claimed",
            Self::Delivered => "done",
            Self::Dead => "dead",
        }
    }

    /// The state of a delivery whose message is in the queue's `state`.
    pub fn of_queue(state: &str) -> Option<Self> {
        [Self::Waiting, Self::Sending, Self::Delivered, Self::Dead]
            .into_iter()
            .find(|each| each.queue_state() == state)
    }
}

/// A delivery to an endpoint: a message of the deliveries queue.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct WebhookDelivery {
    /// Its id, a UUID in base62.
    pub id: String,
    pub endpoint_id: String,
    pub event: String,
    /// The event's id, the same text in the `webhook-id` header and in the
    /// body, each time the event is sent.
    pub event_id: String,
    pub state: WebhookDeliveryState,
    pub attempts: i64,
    /// When a waiting one is tried next.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub next_attempt_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_error: Option<String>,
    /// Whether it is a test, which never counts toward disabling.
    pub test: bool,
    pub created_at: String,
    pub updated_at: String,
    /// The body it POSTs, which `getWebhookDelivery` alone answers, to the
    /// endpoint's owner alone.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub payload: Option<Value>,
}

/// Who calls an operation.
#[derive(Clone, Copy, Default)]
pub struct WebhookEndpointCaller<'a> {
    /// The request's principal; none is answered 401.
    pub principal: Option<&'a Principal>,
    /// The calling service's deployable, when a service calls (D37), which
    /// an endpoint records beside its owner as `events/subscribe` does.
    pub service: Option<&'a str>,
    /// Whose [`Authenticator::permits`] says whether the caller holds an
    /// event's permissions and the one to manage endpoints, as it says for a
    /// route's; [`has_any_permission`] without one.
    pub authenticator: Option<&'a dyn Authenticator>,
}

impl std::fmt::Debug for WebhookEndpointCaller<'_> {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("WebhookEndpointCaller")
            .field("subject", &self.principal.map(|p| p.subject.as_str()))
            .field("service", &self.service)
            .finish_non_exhaustive()
    }
}

impl WebhookEndpointCaller<'_> {
    /// Whether the caller holds one of `required`; anyone does when it is
    /// empty.
    pub fn permits(&self, required: &[String]) -> bool {
        let held = self.principal.map_or(&[][..], |p| p.permissions.as_slice());
        required.is_empty()
            || match self.authenticator {
                Some(authenticator) => authenticator.permits(held, required),
                None => has_any_permission(held, required),
            }
    }
}

/// The operations of a `@webhookEndpointOperations` set, each by its name,
/// as a generated router calls them: [`WebhookEndpoints`], or a project's
/// own. An id is a UUID in base62 or hyphenated.
#[async_trait]
pub trait WebhookEndpointHandler: Send + Sync {
    /// The events with the `webhook` mode that the caller may see, in the
    /// API's order.
    async fn list_webhook_events(
        &self,
        caller: &WebhookEndpointCaller<'_>,
    ) -> Result<Vec<WebhookEvent>, ApiError>;

    /// Registers an endpoint for the caller, which is sent what happens
    /// from now on, and answers its secret, once.
    async fn create_webhook_endpoint(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        input: CreateWebhookEndpointInput,
    ) -> Result<WebhookEndpointSecret, ApiError>;

    /// The caller's endpoints, newest first; with `all`, for a caller who
    /// manages them, everyone's of its tenant.
    async fn list_webhook_endpoints(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        all: bool,
        page: PageRequest,
    ) -> Result<Page<WebhookEndpoint>, ApiError>;

    /// One endpoint, for its owner or a manager.
    async fn get_webhook_endpoint(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
    ) -> Result<WebhookEndpoint, ApiError>;

    /// Changes what `input` names, for the owner, whose permissions of now
    /// the endpoint reads with from then on.
    async fn update_webhook_endpoint(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
        input: UpdateWebhookEndpointInput,
    ) -> Result<WebhookEndpoint, ApiError>;

    /// Deletes an endpoint, for its owner or a manager. What waits to be
    /// sent to it is dropped.
    async fn delete_webhook_endpoint(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
    ) -> Result<bool, ApiError>;

    /// Gives the endpoint a new secret, for its owner, and answers it once.
    /// The one before signs too until the overlap is over.
    async fn rotate_webhook_endpoint_secret(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
        input: RotateWebhookEndpointSecretInput,
    ) -> Result<WebhookEndpointSecret, ApiError>;

    /// Sends a disabled endpoint what happens from now on, for its owner.
    async fn enable_webhook_endpoint(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
    ) -> Result<WebhookEndpoint, ApiError>;

    /// Sends the endpoint nothing more, for its owner or a manager.
    async fn disable_webhook_endpoint(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
    ) -> Result<WebhookEndpoint, ApiError>;

    /// Puts one delivery of [`WEBHOOK_TEST_EVENT`] on the queue, for the
    /// owner.
    async fn test_webhook_endpoint(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
    ) -> Result<WebhookDelivery, ApiError>;

    /// What was, or is to be, sent to the endpoint, newest first, for its
    /// owner or a manager.
    async fn list_webhook_deliveries(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
        state: Option<WebhookDeliveryState>,
        page: PageRequest,
    ) -> Result<Page<WebhookDelivery>, ApiError>;

    /// One delivery, for the endpoint's owner, who reads its payload, or a
    /// manager, who does not.
    async fn get_webhook_delivery(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
        delivery: &str,
    ) -> Result<WebhookDelivery, ApiError>;

    /// Sends a delivery again as it was recorded, for the owner: a dead one
    /// is due at once with its attempts at zero, a delivered one is copied
    /// as a new delivery of the same event.
    async fn redeliver_webhook_delivery(
        &self,
        caller: &WebhookEndpointCaller<'_>,
        endpoint: &str,
        delivery: &str,
    ) -> Result<WebhookDelivery, ApiError>;
}

/// The operations as a generated router's handlers run them: the arguments
/// and the answers in the generated API's types, which are this module's by
/// their JSON.
pub struct Operations<'a> {
    handler: Option<&'a dyn WebhookEndpointHandler>,
    caller: WebhookEndpointCaller<'a>,
}

impl std::fmt::Debug for Operations<'_> {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Operations")
            .field("caller", &self.caller)
            .finish_non_exhaustive()
    }
}

impl<'a> Operations<'a> {
    /// The operations of `handler`, the router's
    /// [`webhook_endpoints`](crate::RouterOptions::webhook_endpoints), as
    /// `caller`. A router that was given none answers each with a 500 that
    /// says so in the log.
    pub fn new(
        handler: Option<&'a dyn WebhookEndpointHandler>,
        caller: WebhookEndpointCaller<'a>,
    ) -> Self {
        Self { handler, caller }
    }

    fn handler(&self) -> Result<&'a dyn WebhookEndpointHandler, ApiError> {
        self.handler.ok_or_else(|| {
            ApiError::internal(
                "webhook endpoints: the router has no service for them; set RouterOptions.webhook_endpoints",
            )
        })
    }

    pub async fn list_events<T: DeserializeOwned>(&self) -> Result<Vec<T>, ApiError> {
        let events = self.handler()?.list_webhook_events(&self.caller).await?;
        events.iter().map(recode).collect()
    }

    pub async fn create<T: DeserializeOwned>(&self, input: &impl Serialize) -> Result<T, ApiError> {
        let input = recode(input)?;
        let made = self.handler()?.create_webhook_endpoint(&self.caller, input);
        recode(&made.await?)
    }

    pub async fn list<T: DeserializeOwned>(
        &self,
        all: Option<bool>,
        page: PageRequest,
    ) -> Result<Page<T>, ApiError> {
        let all = all.unwrap_or_default();
        let found = self
            .handler()?
            .list_webhook_endpoints(&self.caller, all, page);
        recode_page(&found.await?)
    }

    pub async fn get<T: DeserializeOwned>(&self, endpoint: &impl Serialize) -> Result<T, ApiError> {
        let endpoint = text(endpoint)?;
        let found = self
            .handler()?
            .get_webhook_endpoint(&self.caller, &endpoint);
        recode(&found.await?)
    }

    /// `body` is the request's as it was sent, which tells a null member
    /// from one left out.
    pub async fn update<T: DeserializeOwned>(
        &self,
        endpoint: &impl Serialize,
        body: Option<&Value>,
    ) -> Result<T, ApiError> {
        let endpoint = text(endpoint)?;
        let input = UpdateWebhookEndpointInput::of(body);
        let updated = self
            .handler()?
            .update_webhook_endpoint(&self.caller, &endpoint, input);
        recode(&updated.await?)
    }

    pub async fn delete(&self, endpoint: &impl Serialize) -> Result<bool, ApiError> {
        let endpoint = text(endpoint)?;
        self.handler()?
            .delete_webhook_endpoint(&self.caller, &endpoint)
            .await
    }

    pub async fn rotate_secret<T: DeserializeOwned>(
        &self,
        endpoint: &impl Serialize,
        input: &impl Serialize,
    ) -> Result<T, ApiError> {
        let (endpoint, input) = (text(endpoint)?, recode(input)?);
        let rotated =
            self.handler()?
                .rotate_webhook_endpoint_secret(&self.caller, &endpoint, input);
        recode(&rotated.await?)
    }

    pub async fn enable<T: DeserializeOwned>(
        &self,
        endpoint: &impl Serialize,
    ) -> Result<T, ApiError> {
        let endpoint = text(endpoint)?;
        let enabled = self
            .handler()?
            .enable_webhook_endpoint(&self.caller, &endpoint);
        recode(&enabled.await?)
    }

    pub async fn disable<T: DeserializeOwned>(
        &self,
        endpoint: &impl Serialize,
    ) -> Result<T, ApiError> {
        let endpoint = text(endpoint)?;
        let disabled = self
            .handler()?
            .disable_webhook_endpoint(&self.caller, &endpoint);
        recode(&disabled.await?)
    }

    pub async fn test<T: DeserializeOwned>(
        &self,
        endpoint: &impl Serialize,
    ) -> Result<T, ApiError> {
        let endpoint = text(endpoint)?;
        let sent = self
            .handler()?
            .test_webhook_endpoint(&self.caller, &endpoint);
        recode(&sent.await?)
    }

    pub async fn deliveries<T: DeserializeOwned>(
        &self,
        endpoint: &impl Serialize,
        state: &impl Serialize,
        page: PageRequest,
    ) -> Result<Page<T>, ApiError> {
        let (endpoint, state) = (text(endpoint)?, recode(state)?);
        let found = self
            .handler()?
            .list_webhook_deliveries(&self.caller, &endpoint, state, page);
        recode_page(&found.await?)
    }

    pub async fn delivery<T: DeserializeOwned>(
        &self,
        endpoint: &impl Serialize,
        delivery: &impl Serialize,
    ) -> Result<T, ApiError> {
        let (endpoint, delivery) = (text(endpoint)?, text(delivery)?);
        let found = self
            .handler()?
            .get_webhook_delivery(&self.caller, &endpoint, &delivery);
        recode(&found.await?)
    }

    pub async fn redeliver<T: DeserializeOwned>(
        &self,
        endpoint: &impl Serialize,
        delivery: &impl Serialize,
    ) -> Result<T, ApiError> {
        let (endpoint, delivery) = (text(endpoint)?, text(delivery)?);
        let sent = self
            .handler()?
            .redeliver_webhook_delivery(&self.caller, &endpoint, &delivery);
        recode(&sent.await?)
    }
}

/// A path argument as text: a UUID in base62.
fn text(value: &impl Serialize) -> Result<String, ApiError> {
    recode(value)
}

/// `value` in another type of the same JSON. The error names no value, which
/// may hold a secret (#821): serde's own quotes the one it could not read.
fn recode<T: DeserializeOwned>(value: &impl Serialize) -> Result<T, ApiError> {
    serde_json::to_value(value)
        .and_then(serde_json::from_value)
        .map_err(|_| {
            ApiError::internal(format!(
                "webhook endpoints: a value is no {}",
                std::any::type_name::<T>()
            ))
        })
}

fn recode_page<S: Serialize, T: DeserializeOwned>(page: &Page<S>) -> Result<Page<T>, ApiError> {
    Ok(Page {
        items: page.items.iter().map(recode).collect::<Result<_, _>>()?,
        next: page.next.clone(),
    })
}
