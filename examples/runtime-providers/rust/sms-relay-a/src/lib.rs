//! A channel adapter for an SMS relay that takes JSON (D159, D185): the
//! Rust port of `providers/sms-relay-a`. It sends a POST to
//! `<URL>/v1/messages` with a Bearer token, and reads the relay's
//! callbacks, delivery statuses and inbound messages, from the request a
//! `@webhook` route received, after checking the relay's HMAC-SHA256
//! signature of the body with the same token; STOP and START it reads as
//! an opt-out and an opt-in (D157).
//!
//! The relay is reached through a [`Relay`]: [`definition`], which a
//! server links, sends through the process's [`outbox`], a stub of the
//! relay that answers each send and keeps the requests it was sent, since
//! this is an example; [`definition_with`] takes any other.

use std::collections::BTreeMap;
use std::sync::{Arc, LazyLock};

use async_trait::async_trait;
use serde_json::{json, Value};
use superschematic_http_runtime::providers::{
    callback_time, verify_hmac_sha256_hex, ChannelAdapter, ChannelHealth, DeliveryState,
    DeliveryStatus, InboundMessage, OptOut, OutboundMessage, ProviderDefinition, ProviderInstance,
    ProviderSettingSpec, RuntimeInterface, SecretValue, SendResult, WebhookRequest, CALLER_KEY,
};
pub use superschematic_http_runtime::providers::{HttpRequest as Request, HttpTransport as Relay};
use superschematic_http_runtime::providers::{HttpResponder, RecordingHttp};
use superschematic_http_runtime::BoxError;

/// The local service used by [`definition`] unless the host supplies HTTP.
pub type Outbox = RecordingHttp<Replies>;

#[derive(Default)]
pub struct Replies;

impl HttpResponder for Replies {
    fn reply(&self, request: &Request, sequence: usize) -> (u16, Value) {
        if request.method == "GET" {
            return (200, json!({ "ok": true }));
        }
        (
            200,
            json!({ "id": format!("a-{sequence}"), "status": "accepted" }),
        )
    }
}

/// The process's recording stub, used by default.
pub fn outbox() -> Arc<Outbox> {
    static OUTBOX: LazyLock<Arc<Outbox>> = LazyLock::new(Arc::default);
    OUTBOX.clone()
}

/// The keywords SMS carriers treat as opting out of, and back into, a
/// sender's messages (D157).
const OPT_OUT: [&str; 6] = ["STOP", "STOPALL", "UNSUBSCRIBE", "CANCEL", "END", "QUIT"];
const OPT_IN: [&str; 2] = ["START", "UNSTOP"];

/// The relay's states, as a delivery state.
fn state(status: &str) -> DeliveryState {
    match status {
        "sent" => DeliveryState::Sent,
        "delivered" => DeliveryState::Delivered,
        "undelivered" | "failed" => DeliveryState::Failed,
        _ => DeliveryState::Queued,
    }
}

/// The relay's signature of a callback's body: its HMAC-SHA256 under the
/// token, in hex.
pub fn signature(token: &str, body: &str) -> String {
    let key = aws_lc_rs::hmac::Key::new(aws_lc_rs::hmac::HMAC_SHA256, token.as_bytes());
    aws_lc_rs::hmac::sign(&key, body.as_bytes())
        .as_ref()
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect()
}

struct Adapter {
    base: String,
    token: SecretValue,
    sender: Option<String>,
    relay: Arc<dyn Relay>,
}

impl Adapter {
    fn verified(&self, request: &WebhookRequest) -> Result<Value, BoxError> {
        let signed = request
            .headers
            .get("x-relay-signature")
            .map_or("", String::as_str);
        if !verify_hmac_sha256_hex(self.token.reveal(), &request.body, signed) {
            return Err("sms-relay-a: the callback is not signed with the relay token".into());
        }
        Ok(serde_json::from_str(&request.body)?)
    }

    fn bearer(&self) -> (String, String) {
        (
            "authorization".to_owned(),
            format!("Bearer {}", self.token.reveal()),
        )
    }
}

fn text(value: &Value) -> String {
    value.as_str().unwrap_or_default().to_owned()
}

#[async_trait]
impl ChannelAdapter for Adapter {
    fn kind(&self) -> &str {
        "sms"
    }

    async fn send(&self, message: &OutboundMessage) -> Result<SendResult, BoxError> {
        let mut body = json!({ "to": message.to, "text": message.body });
        if let Some(sender) = &self.sender {
            body["from"] = json!(sender);
        }
        if let Some(reference) = &message.reference {
            body["reference"] = json!(reference);
        }
        let mut headers = BTreeMap::from([
            self.bearer(),
            ("content-type".to_owned(), "application/json".to_owned()),
        ]);
        if let Some(key) = &message.idempotency_key {
            headers.insert("idempotency-key".into(), key.clone());
        }
        let request = Request {
            method: "POST".into(),
            url: format!("{}/v1/messages", self.base),
            headers,
            body: body.to_string(),
        };
        let sent = self.relay.send(request, "sms-relay-a: the relay").await?;
        Ok(SendResult {
            provider_message_id: text(&sent["id"]),
            state: state(&text(&sent["status"])),
        })
    }

    async fn health(&self) -> Result<ChannelHealth, BoxError> {
        let request = Request {
            method: "GET".into(),
            url: format!("{}/v1/health", self.base),
            headers: BTreeMap::from([self.bearer()]),
            body: String::new(),
        };
        self.relay.health(request, "the relay").await
    }

    async fn status(&self, request: &WebhookRequest) -> Result<Vec<DeliveryStatus>, BoxError> {
        let body = self.verified(request)?;
        body["events"]
            .as_array()
            .into_iter()
            .flatten()
            .map(|event| {
                Ok(DeliveryStatus {
                    provider_message_id: text(&event["id"]),
                    state: state(&text(&event["status"])),
                    at: callback_time(&event["at"])?,
                    detail: event["error"].as_str().map(str::to_owned),
                })
            })
            .collect()
    }

    async fn inbound(&self, request: &WebhookRequest) -> Result<Vec<InboundMessage>, BoxError> {
        let body = self.verified(request)?;
        body["messages"]
            .as_array()
            .into_iter()
            .flatten()
            .map(|message| {
                let said = text(&message["text"]);
                let keyword = said.trim().to_uppercase();
                // The opt-out and opt-in keywords of SMS are the adapter's
                // to read; the core records them.
                let opt_out = if OPT_OUT.contains(&keyword.as_str()) {
                    Some(OptOut::Out)
                } else if OPT_IN.contains(&keyword.as_str()) {
                    Some(OptOut::In)
                } else {
                    None
                };
                Ok(InboundMessage {
                    from: text(&message["from"]),
                    body: said,
                    received_at: callback_time(&message["at"])?,
                    provider_message_id: text(&message["id"]),
                    in_reply_to: message["replyTo"].as_str().map(str::to_owned),
                    message_id: None,
                    references: Vec::new(),
                    to: Vec::new(),
                    subject: None,
                    authentication: None,
                    attachments: Vec::new(),
                    opt_out,
                    thread_id: message["threadId"].as_str().map(str::to_owned),
                    is_group: message["isGroup"].as_bool().unwrap_or(false),
                })
            })
            .collect()
    }
}

/// Use an explicit relay, independent of the registry default.
pub fn definition_with(relay: Arc<dyn Relay>) -> ProviderDefinition {
    make_definition(Some(relay))
}

/// The definition a server links. An explicit host transport opts in to
/// that service. Unconfigured examples keep using [`outbox`].
pub fn definition() -> ProviderDefinition {
    make_definition(None)
}

fn make_definition(relay: Option<Arc<dyn Relay>>) -> ProviderDefinition {
    ProviderDefinition::new(
        "sms-relay-a",
        RuntimeInterface::Channel,
        move |settings, context| {
            Ok(ProviderInstance::Channel(Arc::new(Adapter {
                base: settings.text("URL")?.trim_end_matches('/').to_owned(),
                token: settings.secret("TOKEN")?,
                sender: settings.optional_text("SENDER")?.map(str::to_owned),
                relay: relay
                    .clone()
                    .or_else(|| context.http_override.clone())
                    .unwrap_or_else(|| outbox()),
            })))
        },
    )
    .with_channel_kind("sms")
    .with_setting("URL", ProviderSettingSpec::plain())
    .with_setting("TOKEN", ProviderSettingSpec::secret())
    .with_setting("SENDER", ProviderSettingSpec::plain().optional())
    .with_setting(CALLER_KEY, ProviderSettingSpec::secret().optional())
    .with_role(["messages.relay"])
    .with_operations(["status", "inbound"])
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::{Duration, UNIX_EPOCH};
    use superschematic_http_runtime::providers::{
        providers_from, ConfigValue, HttpStatusError, Providers, ProvidersOptions,
    };

    fn providers() -> Providers {
        providers_from(ProvidersOptions {
            slots: BTreeMap::from([("SMS".into(), "channel".into())]),
            config: BTreeMap::from([
                ("SMS".into(), ConfigValue::Text("sms-relay-a".into())),
                (
                    "SMS_TOKEN".into(),
                    ConfigValue::Secret(SecretValue::new("relay-token")),
                ),
                (
                    "SMS_URL".into(),
                    ConfigValue::Text("https://relay.test/".into()),
                ),
            ]),
            definitions: vec![definition()],
            ..Default::default()
        })
        .unwrap()
    }

    #[tokio::test]
    async fn explicit_transport_handles_success_and_failure_without_touching_default_outbox() {
        let http = Arc::new(RecordingHttp::new(|_, n| match n {
            1 => (202, json!({"id":"scheduled", "status":"accepted"})),
            2 => (204, Value::Null),
            _ => (429, Value::Null),
        }));
        let registry = providers();
        let default = registry.channel("SMS").unwrap();
        assert!(default.health().await.unwrap().ok);
        let before = outbox().sent();
        let message = OutboundMessage {
            to: "+15550100".into(),
            body: "hello".into(),
            idempotency_key: Some("one".into()),
            ..Default::default()
        };
        let channel = registry.with_http(http.clone()).channel("SMS").unwrap();
        let sent = channel.send(&message).await.unwrap();
        assert_eq!(sent.provider_message_id, "scheduled");
        assert_eq!(sent.state, DeliveryState::Queued);
        assert!(channel.health().await.unwrap().ok);
        let error = channel.send(&message).await.unwrap_err();
        assert_eq!(error.downcast_ref::<HttpStatusError>().unwrap().status, 429);
        assert_eq!(error.to_string(), "sms-relay-a: the relay answered 429");
        assert!(!channel.health().await.unwrap().ok);
        let requests = http.sent();
        assert_eq!(requests[0].url, "https://relay.test/v1/messages");
        assert_eq!(requests[0].headers["idempotency-key"], "one");
        assert_eq!(requests[1].url, "https://relay.test/v1/health");
        assert_eq!(outbox().sent(), before);
    }

    #[tokio::test]
    async fn signed_callbacks_read_replies_and_statuses_at_the_reported_times() {
        let channel = providers().channel("SMS").unwrap();
        let body = r#"{"messages":[{"id":"in-1","from":"+15550100","text":"done 142","at":"2026-11-25T12:00:00Z","replyTo":"a-msg-1"}],"events":[{"id":"a-msg-1","status":"delivered","at":"2026-11-25T13:00:00.123456+01:00"}]}"#;
        let mut callback = WebhookRequest {
            headers: BTreeMap::from([("x-relay-signature".into(), signature("relay-token", body))]),
            body: body.to_owned(),
        };
        let noon = UNIX_EPOCH + Duration::from_secs(1_795_608_000);
        let messages = channel.inbound(&callback).await.unwrap();
        assert_eq!(messages[0].received_at, noon);
        assert_eq!(messages[0].in_reply_to.as_deref(), Some("a-msg-1"));
        let events = channel.status(&callback).await.unwrap();
        assert_eq!(events[0].at, noon + Duration::from_micros(123456));
        assert_eq!(events[0].state, DeliveryState::Delivered);
        callback.body.push(' ');
        assert!(channel.status(&callback).await.is_err());
        assert!(channel.inbound(&callback).await.is_err());
    }
}
