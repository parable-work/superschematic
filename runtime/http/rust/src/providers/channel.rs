//! The channel adapter (D159): what notifications (D153) send through. An
//! adapter sends a message and reports its health. One whose service
//! posts delivery statuses and inbound messages back reads them from the
//! request a `@webhook` route received (`status`, `inbound`): the route is
//! the app's, so the service's callback runs through the same operation,
//! permissions and audit as any other caller.

use async_trait::async_trait;
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
use std::time::SystemTime;

use crate::BoxError;

/// Where a delivery stands, as the adapter's service reports it.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum DeliveryState {
    Queued,
    Sent,
    Delivered,
    Read,
    Failed,
}

/// A message to send.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct OutboundMessage {
    /// The recipient's address on the channel: a phone number, an email
    /// address, a chat handle.
    pub to: String,
    pub body: String,
    /// A subject, for a channel that shows one.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub subject: Option<String>,
    /// The reference number a reply names to say what it answers (D153).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reference: Option<String>,
    /// A key the adapter passes to its service so a retried send sends
    /// once.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub idempotency_key: Option<String>,
    /// The message's id in the channel's threads (D157): an email's
    /// Message-ID.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub message_id: Option<String>,
    /// The id of the message it answers: an email's In-Reply-To.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub in_reply_to: Option<String>,
    /// The ids of the messages of its thread before it: an email's
    /// References.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub references: Vec<String>,
    /// Where a reply goes: the deployment's inbound address, for email.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reply_to: Option<String>,
    /// Group or threaded chat identifier (e.g. BlueBubbles iMessage `chatGuid`).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub thread_id: Option<String>,
    /// Whether this outbound message targets a group chat thread.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub is_group: bool,
}

/// What `send` answers.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SendResult {
    /// The service's id of the message, which its statuses and replies
    /// name.
    pub provider_message_id: String,
    pub state: DeliveryState,
}

/// One delivery status a service reported.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct DeliveryStatus {
    pub provider_message_id: String,
    pub state: DeliveryState,
    #[serde(with = "super::time")]
    pub at: SystemTime,
    /// Why a delivery failed, in the service's words.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub detail: Option<String>,
}

/// An opt-out or opt-in keyword of the channel the adapter read (D157):
/// `out` for STOP and its kin, `in` for START.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum OptOut {
    Out,
    In,
}

/// An email's authentication results, as an inbound adapter's service
/// reports them (D157): each pass, fail, softfail, neutral, none,
/// temperror or permerror.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct InboundAuthentication {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub spf: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub dkim: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub dmarc: Option<String>,
}

/// A file an inbound message came with, its bytes fetched by the adapter.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct InboundAttachment {
    pub name: String,
    pub media_type: String,
    pub bytes: Vec<u8>,
}

/// One message a service received for the app.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct InboundMessage {
    /// The sender's address on the channel.
    pub from: String,
    pub body: String,
    pub received_at: SystemTime,
    pub provider_message_id: String,
    /// The id of the message it replies to, when the service threads
    /// replies.
    pub in_reply_to: Option<String>,
    /// The message's own id in the channel's threads (D157).
    pub message_id: Option<String>,
    /// The ids of the messages of its thread before it.
    pub references: Vec<String>,
    /// The addresses it was sent to.
    pub to: Vec<String>,
    /// Its subject, for a channel that has one.
    pub subject: Option<String>,
    /// What the service found of an email's authentication (D157); the
    /// adapter reports, the core decides.
    pub authentication: Option<InboundAuthentication>,
    /// The files it came with.
    pub attachments: Vec<InboundAttachment>,
    /// An opt-out or opt-in keyword it carried (D157).
    pub opt_out: Option<OptOut>,
    /// Group or threaded chat identifier (e.g. BlueBubbles iMessage `chatGuid`).
    pub thread_id: Option<String>,
    /// Whether this message arrived in a group chat thread.
    pub is_group: bool,
}

/// A request a `@webhook` route received from the adapter's service, as
/// the route read it.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct WebhookRequest {
    /// The request's headers, names in lower case.
    pub headers: BTreeMap<String, String>,
    /// The raw body, which a signature covers.
    pub body: String,
}

/// What `health` answers. An adapter that is not ok is skipped, and the
/// others carry the alert that it is down.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ChannelHealth {
    pub ok: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub detail: Option<String>,
}

/// How a channel adapter carries notices (D159, #932): `content` (default)
/// carries rendered text; `wake` carries an opaque zero-plaintext signal alone.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum ChannelDeliveryMode {
    #[default]
    Content,
    Wake,
}

/// The push service a wake device targets (#932).
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum PushPlatform {
    Apns,
    Fcm,
    Webpush,
}

impl PushPlatform {
    pub fn as_str(self) -> &'static str {
        match self {
            PushPlatform::Apns => "apns",
            PushPlatform::Fcm => "fcm",
            PushPlatform::Webpush => "webpush",
        }
    }

    pub fn parse(value: &str) -> Option<Self> {
        match value {
            "apns" => Some(PushPlatform::Apns),
            "fcm" => Some(PushPlatform::Fcm),
            "webpush" => Some(PushPlatform::Webpush),
            _ => None,
        }
    }
}

/// Coarse wake priority hint; never an event kind, table, or title (#932).
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum WakePriority {
    Normal,
    Urgent,
}

/// A blind wake signal (#932). Structurally carries zero plaintext notice
/// fields (no title, body, subject, table, eventKind, or recordKey).
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct OutboundWake {
    /// Opaque device routing handle.
    pub device_handle: String,
    /// Platform target (`apns`, `fcm`, `webpush`).
    pub platform: PushPlatform,
    /// Opaque wake nonce/cursor so the client knows a new notice arrived.
    pub wake_id: String,
    /// Coarse priority hint only (`urgent` or `normal`).
    pub priority: WakePriority,
    /// Optional unread badge integer (omitted in zero-metadata mode).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub badge: Option<u32>,
    /// Idempotency key for deduplicating retries.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub idempotency_key: Option<String>,
}

/// What `send_wake` answers (#932).
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct WakeSendResult {
    pub provider_message_id: String,
    pub state: DeliveryState,
    /// True when the push service reported the device token unregistered/dead.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub token_invalid: bool,
}

/// A channel adapter. `status`, `inbound`, and `send_wake` are optional:
/// an adapter that implements one says so in its definition's `operations`
/// and its manifest's, and one that does not answers
/// [`Unsupported`](super::Unsupported).
#[async_trait]
pub trait ChannelAdapter: Send + Sync {
    /// The kind of channel it sends on: `sms`, `email`, `chat`, `push`. A
    /// channel kind's trust level is data (D153).
    fn kind(&self) -> &str;

    /// How the adapter carries notices: `Content` (default) or `Wake` (#932).
    fn delivery_mode(&self) -> ChannelDeliveryMode {
        ChannelDeliveryMode::Content
    }

    async fn send(&self, message: &OutboundMessage) -> Result<SendResult, BoxError> {
        let _ = message;
        Err(super::unsupported("channel adapter", "send"))
    }

    /// Required when `delivery_mode() == ChannelDeliveryMode::Wake` (#932).
    /// Receives zero plaintext title, body, subject, table, or eventKind.
    async fn send_wake(&self, wake: &OutboundWake) -> Result<WakeSendResult, BoxError> {
        let _ = wake;
        Err(super::unsupported("channel adapter", "sendWake"))
    }

    async fn health(&self) -> Result<ChannelHealth, BoxError>;

    /// The delivery statuses a callback request carries.
    async fn status(&self, request: &WebhookRequest) -> Result<Vec<DeliveryStatus>, BoxError> {
        let _ = request;
        Err(super::unsupported("channel adapter", "status"))
    }

    /// The messages an inbound request carries.
    async fn inbound(&self, request: &WebhookRequest) -> Result<Vec<InboundMessage>, BoxError> {
        let _ = request;
        Err(super::unsupported("channel adapter", "inbound"))
    }
}
