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
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use async_trait::async_trait;
use serde_json::{json, Value};
use superschematic_http_runtime::providers::{
    ChannelAdapter, ChannelHealth, DeliveryState, InboundMessage, OutboundMessage,
    ProviderDefinition, ProviderInstance, ProviderSettingSpec, RuntimeInterface, SecretValue,
    SendResult, WebhookRequest, CALLER_KEY,
};
use superschematic_http_runtime::BoxError;

/// A request to the messaging network or app inbound route.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Request {
    pub method: String,
    pub url: String,
    pub headers: BTreeMap<String, String>,
    pub body: String,
}

/// What reaches the messaging network or app inbound route.
#[async_trait]
pub trait Relay: Send + Sync {
    /// The answer to `request`: its status and JSON body.
    async fn call(&self, request: Request) -> Result<(u16, Value), BoxError>;
}

/// The network as a stub in the process: it answers a send with id `chat-<n>`
/// and keeps every request it was sent.
#[derive(Default)]
pub struct Outbox {
    sent: Mutex<Vec<Request>>,
}

impl Outbox {
    /// The requests the network was sent, oldest first.
    pub fn sent(&self) -> Vec<Request> {
        self.sent.lock().unwrap().clone()
    }
}

#[async_trait]
impl Relay for Outbox {
    async fn call(&self, request: Request) -> Result<(u16, Value), BoxError> {
        let mut sent = self.sent.lock().unwrap();
        let health = request.method == "GET";
        sent.push(request);
        if health {
            return Ok((200, json!({ "ok": true })));
        }
        Ok((200, json!({ "id": format!("chat-{}", sent.len()) })))
    }
}

/// The process's network stub, which [`definition`] sends through.
pub fn outbox() -> Arc<Outbox> {
    static OUTBOX: OnceLock<Arc<Outbox>> = OnceLock::new();
    OUTBOX.get_or_init(|| Arc::new(Outbox::default())).clone()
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

/// Whether `a` and `b` are the same text, compared in constant time.
fn same_text(a: &str, b: &str) -> bool {
    let x = a.as_bytes();
    let y = b.as_bytes();
    let mut diff = x.len() ^ y.len();
    for i in 0..x.len().max(y.len()) {
        let bx = x.get(i).copied().unwrap_or(0);
        let by = y.get(i).copied().unwrap_or(0);
        diff |= usize::from(bx ^ by);
    }
    diff == 0
}

/// Parses an ISO 8601 UTC timestamp (`YYYY-MM-DDTHH:MM:SS[.fff]Z`) or epoch
/// seconds integer into `SystemTime`.
fn parse_at(value: &Value) -> SystemTime {
    if let Some(secs) = value.as_u64() {
        return UNIX_EPOCH + Duration::from_secs(secs);
    }
    let Some(s) = value.as_str() else {
        return UNIX_EPOCH;
    };
    parse_rfc3339_utc(s).unwrap_or(UNIX_EPOCH)
}

fn parse_rfc3339_utc(s: &str) -> Option<SystemTime> {
    let s = s.strip_suffix('Z').or_else(|| s.strip_suffix('z'))?;
    let (date, time) = s.split_once('T').or_else(|| s.split_once('t'))?;
    let mut d = date.split('-');
    let year: i64 = d.next()?.parse().ok()?;
    let month: u32 = d.next()?.parse().ok()?;
    let day: u32 = d.next()?.parse().ok()?;
    if d.next().is_some() || !(1..=12).contains(&month) || !(1..=31).contains(&day) {
        return None;
    }
    let (hms, frac) = match time.split_once('.') {
        Some((h, f)) => (h, Some(f)),
        None => (time, None),
    };
    let mut t = hms.split(':');
    let hour: u64 = t.next()?.parse().ok()?;
    let minute: u64 = t.next()?.parse().ok()?;
    let second: u64 = t.next()?.parse().ok()?;
    if t.next().is_some() || hour > 23 || minute > 59 || second > 59 {
        return None;
    }
    let nanos: u32 = match frac {
        Some(f) if !f.is_empty() => {
            let trimmed = &f[..f.len().min(9)];
            let mut n: u32 = trimmed.parse().ok()?;
            for _ in trimmed.len()..9 {
                n *= 10;
            }
            n
        }
        _ => 0,
    };
    let days = days_from_civil(year, month, day);
    let secs =
        days.checked_mul(86_400)? + i64::try_from(hour * 3600 + minute * 60 + second).ok()?;
    if secs < 0 {
        return None;
    }
    Some(UNIX_EPOCH + Duration::new(secs as u64, nanos))
}

/// Howard Hinnant's civil-from-epoch day count (1970-01-01 = 0).
fn days_from_civil(y: i64, m: u32, d: u32) -> i64 {
    let y = y - i64::from(m <= 2);
    let era = if y >= 0 { y } else { y - 399 } / 400;
    let yoe = (y - era * 400) as u64;
    let mp = u64::from(m) + if m > 2 { 0 } else { 12 } - 3;
    let doy = (153 * mp + 2) / 5 + u64::from(d) - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146_097 + doe as i64 - 719_468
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
        if !same_text(supplied, self.relay_key.reveal()) {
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
        let (status, sent) = self.relay.call(request).await?;
        if !(200..=299).contains(&status) {
            return Err(format!("chat-bridge: the network answered {status}").into());
        }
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
        let (status, _) = self.relay.call(request).await?;
        Ok(if (200..=299).contains(&status) {
            ChannelHealth {
                ok: true,
                detail: None,
            }
        } else {
            ChannelHealth {
                ok: false,
                detail: Some(format!("the network answered {status}")),
            }
        })
    }

    async fn inbound(&self, request: &WebhookRequest) -> Result<Vec<InboundMessage>, BoxError> {
        let body = self.relayed(request)?;
        Ok(body["messages"]
            .as_array()
            .into_iter()
            .flatten()
            .map(|message| InboundMessage {
                from: text(&message["from"]),
                body: text(&message["text"]),
                received_at: parse_at(&message["at"]),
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
            .collect())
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
        let (status, _) = relay.call(request).await?;
        if !(200..=299).contains(&status) {
            return Err(format!("chat-bridge: the app answered {status}").into());
        }
        relayed += 1;
    }
    Ok(relayed)
}

/// The definition, over `relay`.
pub fn definition_with(relay: Arc<dyn Relay>) -> ProviderDefinition {
    ProviderDefinition::new(
        "chat-bridge",
        RuntimeInterface::Channel,
        move |settings, _| {
            Ok(ProviderInstance::Channel(Arc::new(Adapter {
                base: settings.text("URL")?.trim_end_matches('/').to_owned(),
                token: settings.secret("TOKEN")?,
                relay_key: settings.secret(CALLER_KEY)?,
                relay: relay.clone(),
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

/// The definition a server links, over the process's [`outbox`].
pub fn definition() -> ProviderDefinition {
    definition_with(outbox())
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
        assert!(messages[0].received_at > UNIX_EPOCH);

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
