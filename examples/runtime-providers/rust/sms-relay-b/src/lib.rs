//! A second SMS channel adapter (D159, D185), for a relay of another
//! shape: form posts to `<URL>/accounts/<ACCOUNT>/send` with basic
//! authentication, and no callbacks. The Rust port of
//! `providers/sms-relay-b`. An environment swaps sms-relay-a for it by its
//! config alone: the slot's value and the settings this one reads.
//!
//! [`definition`], which a server links, sends through the process's
//! [`outbox`], a stub of the relay, since this is an example.

use std::collections::BTreeMap;
use std::sync::{Arc, LazyLock};

use async_trait::async_trait;
use base64::Engine as _;
use serde_json::{json, Value};
use superschematic_http_runtime::providers::{
    ChannelAdapter, ChannelHealth, DeliveryState, OutboundMessage, ProviderDefinition,
    ProviderInstance, ProviderSettingSpec, RuntimeInterface, SecretValue, SendResult,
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
        (200, json!({ "sid": format!("b-{sequence}") }))
    }
}

/// The process's recording stub, used by default.
pub fn outbox() -> Arc<Outbox> {
    static OUTBOX: LazyLock<Arc<Outbox>> = LazyLock::new(Arc::default);
    OUTBOX.clone()
}

/// A form value, percent-encoded as `application/x-www-form-urlencoded`
/// writes it.
fn form(value: &str) -> String {
    value
        .bytes()
        .map(|b| match b {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'_' | b'.' | b'*' => {
                char::from(b).to_string()
            }
            b' ' => "+".to_owned(),
            other => format!("%{other:02X}"),
        })
        .collect()
}

struct Adapter {
    base: String,
    account: String,
    token: SecretValue,
    relay: Arc<dyn Relay>,
}

impl Adapter {
    fn authorization(&self) -> String {
        let pair = format!("{}:{}", self.account, self.token.reveal());
        format!(
            "Basic {}",
            base64::engine::general_purpose::STANDARD.encode(pair)
        )
    }
}

#[async_trait]
impl ChannelAdapter for Adapter {
    fn kind(&self) -> &str {
        "sms"
    }

    async fn send(&self, message: &OutboundMessage) -> Result<SendResult, BoxError> {
        let request = Request {
            method: "POST".into(),
            url: format!("{}/accounts/{}/send", self.base, form(&self.account)),
            headers: BTreeMap::from([
                ("authorization".to_owned(), self.authorization()),
                (
                    "content-type".to_owned(),
                    "application/x-www-form-urlencoded".to_owned(),
                ),
            ]),
            body: format!("To={}&Body={}", form(&message.to), form(&message.body)),
        };
        let sent = self.relay.send(request, "sms-relay-b: the relay").await?;
        Ok(SendResult {
            provider_message_id: sent["sid"].as_str().unwrap_or_default().to_owned(),
            state: DeliveryState::Sent,
        })
    }

    async fn health(&self) -> Result<ChannelHealth, BoxError> {
        self.relay
            .health(
                Request {
                    method: "GET".into(),
                    url: format!("{}/accounts/{}", self.base, form(&self.account)),
                    headers: BTreeMap::from([("authorization".to_owned(), self.authorization())]),
                    body: String::new(),
                },
                "the relay",
            )
            .await
    }
}

/// Use an explicit relay, independent of the registry default.
pub fn definition_with(relay: Arc<Outbox>) -> ProviderDefinition {
    make_definition(Some(relay))
}

/// The definition a server links. An explicit host transport opts in to
/// that service. Unconfigured examples keep using [`outbox`].
pub fn definition() -> ProviderDefinition {
    make_definition(None)
}

fn make_definition(relay: Option<Arc<dyn Relay>>) -> ProviderDefinition {
    ProviderDefinition::new(
        "sms-relay-b",
        RuntimeInterface::Channel,
        move |settings, context| {
            Ok(ProviderInstance::Channel(Arc::new(Adapter {
                base: settings.text("URL")?.trim_end_matches('/').to_owned(),
                account: settings.text("ACCOUNT")?.to_owned(),
                token: settings.secret("TOKEN")?,
                relay: relay
                    .clone()
                    .or_else(|| context.http_override.clone())
                    .unwrap_or_else(|| outbox()),
            })))
        },
    )
    .with_channel_kind("sms")
    .with_setting("URL", ProviderSettingSpec::plain())
    .with_setting("ACCOUNT", ProviderSettingSpec::plain())
    .with_setting("TOKEN", ProviderSettingSpec::secret())
}

#[cfg(test)]
mod tests {
    use super::*;
    use superschematic_http_runtime::providers::{providers_from, ConfigValue, ProvidersOptions};

    #[tokio::test]
    async fn form_and_basic_auth_reach_the_host_transport() {
        let http = Arc::new(RecordingHttp::new(|_, _| (201, json!({"sid": "received"}))));
        let channel = providers_from(ProvidersOptions {
            slots: BTreeMap::from([("SMS".into(), "channel".into())]),
            config: BTreeMap::from([
                ("SMS".into(), ConfigValue::Text("sms-relay-b".into())),
                ("SMS_ACCOUNT".into(), ConfigValue::Text("AC-1".into())),
                (
                    "SMS_TOKEN".into(),
                    ConfigValue::Secret(SecretValue::new("token")),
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
        .with_http(http.clone())
        .channel("SMS")
        .unwrap();
        let message = OutboundMessage {
            to: "+15550100".into(),
            body: "plan ready".into(),
            ..Default::default()
        };
        let sent = channel.send(&message).await.unwrap();
        assert_eq!(sent.provider_message_id, "received");
        assert!(channel.health().await.unwrap().ok);
        let requests = http.sent();
        assert_eq!(requests[0].url, "https://relay.test/accounts/AC-1/send");
        assert_eq!(
            requests[0].headers["authorization"],
            "Basic QUMtMTp0b2tlbg=="
        );
        assert_eq!(requests[0].body, "To=%2B15550100&Body=plan+ready");
        assert_eq!(requests[1].method, "GET");
        assert_eq!(requests[1].url, "https://relay.test/accounts/AC-1");
    }
}
