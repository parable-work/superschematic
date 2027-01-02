//! A channel adapter for a messaging network whose inbound side is a bridge
//! (D159, D185, #606): the Rust port of `providers/chat-bridge`. It sends a
//! POST to `<URL>/v1/messages` with a Bearer token, and accepts inbound
//! messages relayed to `/webhooks/<slot>/inbound` bearing the slot's
//! `CALLER_KEY` (checked in constant time; role `messages.relay`, #744).
//!
//! The network is reached through a [`Relay`]: [`definition`], which a server
//! links, sends through the process's [`outbox`], a stub of the network that
//! answers each send and keeps the requests it was sent; [`definition_with`]
//! takes any other.

use std::collections::BTreeMap;
use std::sync::{Arc, LazyLock};

use async_trait::async_trait;
use serde_json::{json, Value};
use superschematic_http_runtime::providers::{
    callback_time, ChannelAdapter, ChannelHealth, DeliveryState, HttpStatusError, InboundMessage,
    OutboundMessage, ProviderDefinition, ProviderInstance, ProviderSettingSpec, RuntimeInterface,
    SecretValue, SendResult, WebhookRequest, CALLER_KEY,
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
        (200, json!({ "id": format!("chat-{sequence}") }))
    }
}

/// The process's recording stub, used by default.
pub fn outbox() -> Arc<Outbox> {
    static OUTBOX: LazyLock<Arc<Outbox>> = LazyLock::new(Arc::default);
    OUTBOX.clone()
}

/// One message the network received, as the bridge relays it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct RelayedMessage {
    pub id: String,
    pub from: String,
    pub text: String,
    pub at: String,
    pub reply_to: Option<String>,
}

fn text(value: &Value) -> String {
    value.as_str().unwrap_or_default().to_owned()
}

struct Adapter {
    base: String,
    token: SecretValue,
    relay_key: SecretValue,
    relay: Arc<dyn Relay>,
}

impl Adapter {
    fn bearer(&self) -> (String, String) {
        (
            "authorization".to_owned(),
            format!("Bearer {}", self.token.reveal()),
        )
    }

    fn relayed(&self, request: &WebhookRequest) -> Result<Value, BoxError> {
        let header = request
            .headers
            .get("authorization")
            .or_else(|| request.headers.get("Authorization"))
            .map_or("", String::as_str);
        let Some(supplied) = header.strip_prefix("Bearer ") else {
            return Err("chat-bridge: the request does not bear the relay key".into());
        };
        if !self.relay_key.matches(supplied) {
            return Err("chat-bridge: the request does not bear the relay key".into());
        }
        Ok(serde_json::from_str(&request.body)?)
    }
}

#[async_trait]
impl ChannelAdapter for Adapter {
    fn kind(&self) -> &str {
        "chat"
    }

    async fn send(&self, message: &OutboundMessage) -> Result<SendResult, BoxError> {
        let mut body = json!({ "to": message.to, "text": message.body });
        if let Some(reply_to) = &message.in_reply_to {
            body["replyTo"] = json!(reply_to);
        }
        let mut headers = BTreeMap::from([
            self.bearer(),
            ("content-type".to_owned(), "application/json".to_owned()),
        ]);
        if let Some(key) = &message.idempotency_key {
            headers.insert("idempotency-key".to_owned(), key.clone());
        }
        let request = Request {
            method: "POST".to_owned(),
            url: format!("{}/v1/messages", self.base),
            headers,
            body: body.to_string(),
        };
        let sent = self.relay.send(request, "chat-bridge: the network").await?;
        Ok(SendResult {
            provider_message_id: text(&sent["id"]),
            state: DeliveryState::Sent,
        })
    }

    async fn health(&self) -> Result<ChannelHealth, BoxError> {
        let request = Request {
            method: "GET".to_owned(),
            url: format!("{}/v1/health", self.base),
            headers: BTreeMap::from([self.bearer()]),
            body: String::new(),
        };
        self.relay.health(request, "the network").await
    }

    async fn inbound(&self, request: &WebhookRequest) -> Result<Vec<InboundMessage>, BoxError> {
        let body = self.relayed(request)?;
        body["messages"]
            .as_array()
            .into_iter()
            .flatten()
            .map(|message| {
                Ok(InboundMessage {
                    from: text(&message["from"]),
                    body: text(&message["text"]),
                    received_at: callback_time(&message["at"])?,
                    provider_message_id: text(&message["id"]),
                    in_reply_to: message["replyTo"].as_str().map(str::to_owned),
                    message_id: None,
                    references: Vec::new(),
                    to: Vec::new(),
                    subject: None,
                    authentication: None,
                    attachments: Vec::new(),
                    opt_out: None,
                    thread_id: None,
                    is_group: false,
                })
            })
            .collect()
    }
}

/// Relays each message to the app's inbound route through `relay`, bearing
/// `key`, one request each, and returns how many were relayed.
pub async fn run_bridge(
    messages: &[RelayedMessage],
    inbound_url: &str,
    key: &str,
    relay: &dyn Relay,
) -> Result<usize, BoxError> {
    let mut relayed = 0;
    for message in messages {
        let mut item = json!({
            "id": message.id,
            "from": message.from,
            "text": message.text,
            "at": message.at,
        });
        if let Some(reply_to) = &message.reply_to {
            item["replyTo"] = json!(reply_to);
        }
        let request = Request {
            method: "POST".to_owned(),
            url: inbound_url.to_owned(),
            headers: BTreeMap::from([
                ("authorization".to_owned(), format!("Bearer {key}")),
                ("content-type".to_owned(), "application/json".to_owned()),
            ]),
            body: json!({ "messages": [item] }).to_string(),
        };
        HttpStatusError::check("chat-bridge: the app", relay.status(request).await?)?;
        relayed += 1;
    }
    Ok(relayed)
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
        "chat-bridge",
        RuntimeInterface::Channel,
        move |settings, context| {
            Ok(ProviderInstance::Channel(Arc::new(Adapter {
                base: settings.text("URL")?.trim_end_matches('/').to_owned(),
                token: settings.secret("TOKEN")?,
                relay_key: settings.secret(CALLER_KEY)?,
                relay: relay
                    .clone()
                    .or_else(|| context.http_override.clone())
                    .unwrap_or_else(|| outbox()),
            })))
        },
    )
    .with_channel_kind("chat")
    .with_setting("URL", ProviderSettingSpec::plain())
    .with_setting("TOKEN", ProviderSettingSpec::secret())
    .with_setting(CALLER_KEY, ProviderSettingSpec::secret())
    .with_role(["messages.relay"])
    .with_operations(["inbound"])
}

#[cfg(test)]
mod tests {
    use super::*;
    use superschematic_http_runtime::providers::{providers_from, ConfigValue, ProvidersOptions};

    #[tokio::test]
    async fn send_health_inbound_and_bridge() {
        let box_relay = Arc::new(Outbox::default());
        let def = definition_with(box_relay.clone());
        assert_eq!(def.name, "chat-bridge");
        assert_eq!(def.role, vec!["messages.relay"]);
        assert_eq!(def.all_operations(), vec!["send", "health", "inbound"]);

        let providers = providers_from(ProvidersOptions {
            slots: BTreeMap::from([("CHAT".to_owned(), "channel".to_owned())]),
            config: BTreeMap::from([
                (
                    "CHAT".to_owned(),
                    ConfigValue::Text("chat-bridge".to_owned()),
                ),
                (
                    "CHAT_URL".to_owned(),
                    ConfigValue::Text("https://chat.test/".to_owned()),
                ),
                (
                    "CHAT_TOKEN".to_owned(),
                    ConfigValue::Secret(SecretValue::new("net-token")),
                ),
                (
                    "CHAT_CALLER_KEY".to_owned(),
                    ConfigValue::Secret(SecretValue::new("relay-secret")),
                ),
            ]),
            definitions: vec![def],
            manifests: BTreeMap::new(),
        })
        .expect("providers_from");
        assert_eq!(providers.extension_keys().len(), 1);
        assert_eq!(providers.extension_keys()[0].role, vec!["messages.relay"]);

        let channel = providers.channel("CHAT").expect("channel");
        assert_eq!(channel.kind(), "chat");

        let sent = channel
            .send(&OutboundMessage {
                to: "@fay".to_owned(),
                body: "Reply 123456".to_owned(),
                subject: None,
                reference: None,
                idempotency_key: Some("idem-1".to_owned()),
                message_id: None,
                in_reply_to: Some("m-0".to_owned()),
                references: Vec::new(),
                reply_to: None,
                thread_id: None,
                is_group: false,
            })
            .await
            .expect("send");
        assert_eq!(sent.provider_message_id, "chat-1");
        assert_eq!(sent.state, DeliveryState::Sent);
        assert_eq!(box_relay.sent()[0].url, "https://chat.test/v1/messages");

        let health = channel.health().await.expect("health");
        assert!(health.ok);

        // Bridge posts a relayed message and inbound accepts it with the matching relay key.
        let bridge_outbox = Outbox::default();
        let count = run_bridge(
            &[RelayedMessage {
                id: "m-1".to_owned(),
                from: "@fay".to_owned(),
                text: "Gate fixed".to_owned(),
                at: "2026-02-03T04:05:06Z".to_owned(),
                reply_to: Some("m-0".to_owned()),
            }],
            "https://app.test/webhooks/chat/inbound",
            "relay-secret",
            &bridge_outbox,
        )
        .await
        .expect("run_bridge");
        assert_eq!(count, 1);

        let relayed_req = &bridge_outbox.sent()[0];
        let messages = channel
            .inbound(&WebhookRequest {
                headers: relayed_req.headers.clone(),
                body: relayed_req.body.clone(),
            })
            .await
            .expect("inbound");
        assert_eq!(messages.len(), 1);
        assert_eq!(messages[0].provider_message_id, "m-1");
        assert_eq!(messages[0].from, "@fay");
        assert_eq!(messages[0].body, "Gate fixed");
        assert_eq!(messages[0].in_reply_to.as_deref(), Some("m-0"));
        assert_eq!(
            messages[0].received_at,
            superschematic_http_runtime::providers::parse_rfc3339("2026-02-03T04:05:06Z").unwrap()
        );

        // Wrong relay key is refused.
        let mut wrong = relayed_req.headers.clone();
        wrong.insert("authorization".to_owned(), "Bearer wrong".to_owned());
        let err = channel
            .inbound(&WebhookRequest {
                headers: wrong,
                body: relayed_req.body.clone(),
            })
            .await
            .expect_err("wrong relay key must be refused");
        assert!(err.to_string().contains("relay key"));
    }
}
