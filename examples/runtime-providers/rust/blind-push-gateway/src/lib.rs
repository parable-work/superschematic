//! Blind push gateway HTTP client channel adapter (D159, D185, #932): the
//! Rust port of `providers/blind-push-gateway`.
//!
//! Posts only opaque wake signals (`POST <URL>/v1/wake`) authenticated by a
//! capability bearer token (`Authorization: Bearer <TOKEN>`) so the app server
//! never holds APNs/FCM signing keys and the push gateway never sees plaintext
//! notice content, titles, bodies, table names, or record keys.
//!
//! [`definition`] records requests through an in-process [`GatewayTransport`]
//! (mirroring the other Rust example providers without requiring outbound
//! network calls in unit tests). A host can opt in to real HTTP with
//! `Providers::with_http`.

use std::collections::BTreeMap;
use std::sync::{Arc, LazyLock, Mutex};

use async_trait::async_trait;
use serde_json::{json, Value};
use superschematic_http_runtime::providers::{
    ChannelAdapter, ChannelDeliveryMode, ChannelHealth, DeliveryState, HttpRequest, HttpResponder,
    HttpStatusError, HttpTransport, OutboundWake, ProviderDefinition, ProviderInstance,
    ProviderSettingSpec, RecordingHttp, RuntimeInterface, SecretValue, WakeSendResult,
};
use superschematic_http_runtime::BoxError;

/// The gateway-specific JSON form of a provider request.
pub type GatewayRequest = HttpRequest<Option<Value>>;

/// Minimal response from the blind push gateway transport.
#[derive(Clone, Debug)]
pub struct GatewayResponse {
    pub status: u16,
    pub body: Value,
}

/// Pluggable HTTP transport for sending requests to `<URL>/v1/wake` and
/// `<URL>/v1/health`.
#[async_trait]
pub trait GatewayTransport: Send + Sync {
    async fn send(&self, request: GatewayRequest) -> Result<GatewayResponse, BoxError>;
}

/// Keep the typed gateway interface over either an injected HTTP
/// transport or the local recorder.
#[derive(Default)]
pub struct HttpGateway<T: ?Sized>(Arc<T>);

#[async_trait]
impl<T: HttpTransport + ?Sized> GatewayTransport for HttpGateway<T> {
    async fn send(&self, request: GatewayRequest) -> Result<GatewayResponse, BoxError> {
        let request = HttpRequest {
            method: request.method,
            url: request.url,
            headers: request.headers,
            body: request
                .body
                .map(|body| body.to_string())
                .unwrap_or_default(),
        };
        let (status, body) = if request.method == "GET" {
            (self.0.status(request).await?, Value::Null)
        } else {
            self.0.call(request).await?
        };
        Ok(GatewayResponse { status, body })
    }
}

/// In-process stub gateway transport for examples and unit tests.
pub type StubGateway = HttpGateway<RecordingHttp<GatewayReplies>>;

#[derive(Default)]
pub struct GatewayReplies {
    gone_handles: Mutex<Vec<String>>,
}

impl StubGateway {
    /// Marks a device handle to answer `410 Gone`.
    pub fn mark_gone(&self, handle: impl Into<String>) {
        self.0
            .responder
            .gone_handles
            .lock()
            .unwrap()
            .push(handle.into());
    }

    /// Returns all requests sent to the gateway, oldest first.
    pub fn requests(&self) -> Vec<GatewayRequest> {
        self.0
            .sent()
            .into_iter()
            .map(|request| GatewayRequest {
                method: request.method,
                url: request.url,
                headers: request.headers,
                body: serde_json::from_str(&request.body).ok(),
            })
            .collect()
    }
}

impl HttpResponder for GatewayReplies {
    fn reply(&self, request: &HttpRequest, sequence: usize) -> (u16, Value) {
        if request.method == "GET" {
            return (200, json!({ "ok": true }));
        }
        let body: Value = serde_json::from_str(&request.body).unwrap_or_default();
        if let Some(handle) = body["deviceHandle"].as_str() {
            if self
                .gone_handles
                .lock()
                .unwrap()
                .iter()
                .any(|h| h == handle)
            {
                return (410, json!({ "tokenInvalid": true }));
            }
        }
        (200, json!({ "id": format!("gw-wake-{sequence}") }))
    }
}

/// Process-wide stub gateway transport used by [`definition`].
pub fn stub_gateway() -> Arc<StubGateway> {
    static GATEWAY: LazyLock<Arc<StubGateway>> = LazyLock::new(Arc::default);
    GATEWAY.clone()
}

struct Adapter {
    base: String,
    token: SecretValue,
    transport: Arc<dyn GatewayTransport>,
}

impl Adapter {
    fn auth_header(&self) -> String {
        format!("Bearer {}", self.token.reveal())
    }
}

#[async_trait]
impl ChannelAdapter for Adapter {
    fn kind(&self) -> &str {
        "push"
    }

    fn delivery_mode(&self) -> ChannelDeliveryMode {
        ChannelDeliveryMode::Wake
    }

    async fn send_wake(&self, wake: &OutboundWake) -> Result<WakeSendResult, BoxError> {
        let mut payload = serde_json::Map::new();
        payload.insert("deviceHandle".to_owned(), json!(wake.device_handle));
        payload.insert("platform".to_owned(), json!(wake.platform));
        payload.insert("wakeId".to_owned(), json!(wake.wake_id));
        payload.insert("priority".to_owned(), json!(wake.priority));
        if let Some(badge) = wake.badge {
            payload.insert("badge".to_owned(), json!(badge));
        }
        if let Some(key) = &wake.idempotency_key {
            payload.insert("idempotencyKey".to_owned(), json!(key));
        }

        let mut headers = BTreeMap::from([
            ("authorization".to_owned(), self.auth_header()),
            ("content-type".to_owned(), "application/json".to_owned()),
        ]);
        if let Some(key) = &wake.idempotency_key {
            headers.insert("idempotency-key".to_owned(), key.clone());
        }

        let response = self
            .transport
            .send(GatewayRequest {
                method: "POST".to_owned(),
                url: format!("{}/v1/wake", self.base),
                headers,
                body: Some(Value::Object(payload)),
            })
            .await?;

        if response.status == 410 {
            return Ok(WakeSendResult {
                provider_message_id: String::new(),
                state: DeliveryState::Failed,
                token_invalid: true,
            });
        }
        HttpStatusError::check("blind-push-gateway: gateway", response.status)?;
        let id = response
            .body
            .get("id")
            .and_then(Value::as_str)
            .unwrap_or(&wake.wake_id)
            .to_owned();
        let token_invalid = response
            .body
            .get("tokenInvalid")
            .and_then(Value::as_bool)
            .unwrap_or(false);
        if token_invalid {
            return Ok(WakeSendResult {
                provider_message_id: id,
                state: DeliveryState::Failed,
                token_invalid: true,
            });
        }
        Ok(WakeSendResult {
            provider_message_id: id,
            state: DeliveryState::Sent,
            token_invalid: false,
        })
    }

    async fn health(&self) -> Result<ChannelHealth, BoxError> {
        let response = self
            .transport
            .send(GatewayRequest {
                method: "GET".to_owned(),
                url: format!("{}/v1/health", self.base),
                headers: BTreeMap::from([("authorization".to_owned(), self.auth_header())]),
                body: None,
            })
            .await?;
        let detail = HttpStatusError::check("gateway", response.status)
            .err()
            .map(|err| err.to_string());
        Ok(ChannelHealth {
            ok: detail.is_none(),
            detail,
        })
    }
}

/// Provider definition over `transport`.
pub fn definition_with(transport: Arc<dyn GatewayTransport>) -> ProviderDefinition {
    make_definition(Some(transport))
}

fn make_definition(transport: Option<Arc<dyn GatewayTransport>>) -> ProviderDefinition {
    ProviderDefinition::new(
        "blind-push-gateway",
        RuntimeInterface::Channel,
        move |settings, context| {
            Ok(ProviderInstance::Channel(Arc::new(Adapter {
                base: settings.text("URL")?.trim_end_matches('/').to_owned(),
                token: settings.secret("TOKEN")?,
                transport: transport
                    .clone()
                    .unwrap_or_else(|| match &context.http_override {
                        Some(http) => Arc::new(HttpGateway(http.clone())),
                        None => stub_gateway(),
                    }),
            })))
        },
    )
    .with_channel_kind("push")
    .with_operations(["sendWake"])
    .with_setting("URL", ProviderSettingSpec::plain())
    .with_setting("TOKEN", ProviderSettingSpec::secret())
}

/// Default definition a server links, over [`stub_gateway`].
pub fn definition() -> ProviderDefinition {
    make_definition(None)
}

#[cfg(test)]
mod tests {
    use super::*;
    use superschematic_http_runtime::providers::{
        check_provider_manifest, providers_from, ConfigValue, ProvidersOptions, PushPlatform,
        WakePriority,
    };

    #[tokio::test]
    async fn manifest_zero_plaintext_and_gone_mapping_hold() {
        let gw = Arc::new(StubGateway::default());
        gw.mark_gone("gone-handle");
        let def = definition_with(gw.clone());
        let manifest = serde_json::json!({
            "name": "blind-push-gateway",
            "implements": "channel",
            "channelKind": "push",
            "operations": ["sendWake", "health"],
            "config": {
                "URL": {},
                "TOKEN": { "secret": true }
            }
        });
        check_provider_manifest(&manifest, &def).expect("manifest matches definition");

        let providers = providers_from(ProvidersOptions {
            slots: BTreeMap::from([("PUSH".to_owned(), "channel".to_owned())]),
            config: BTreeMap::from([
                (
                    "PUSH".to_owned(),
                    ConfigValue::Text("blind-push-gateway".to_owned()),
                ),
                (
                    "PUSH_URL".to_owned(),
                    ConfigValue::Text("https://push.test".to_owned()),
                ),
                (
                    "PUSH_TOKEN".to_owned(),
                    ConfigValue::Secret(SecretValue::new("cap-secret-1")),
                ),
            ]),
            definitions: vec![def],
            manifests: BTreeMap::from([("blind-push-gateway".to_owned(), manifest)]),
        })
        .expect("build providers");
        let channel = providers.channel("PUSH").expect("load channel");

        let sent = channel
            .send_wake(&OutboundWake {
                device_handle: "live-handle".to_owned(),
                platform: PushPlatform::Apns,
                wake_id: "wake-1".to_owned(),
                priority: WakePriority::Urgent,
                badge: Some(2),
                idempotency_key: Some("idem-1".to_owned()),
            })
            .await
            .expect("send_wake succeeds");
        assert_eq!(sent.state, DeliveryState::Sent);
        assert!(!sent.token_invalid);

        let gone = channel
            .send_wake(&OutboundWake {
                device_handle: "gone-handle".to_owned(),
                platform: PushPlatform::Fcm,
                wake_id: "wake-2".to_owned(),
                priority: WakePriority::Normal,
                badge: None,
                idempotency_key: None,
            })
            .await
            .expect("410 maps to token_invalid");
        assert!(gone.token_invalid);
        assert_eq!(gone.state, DeliveryState::Failed);

        let reqs = gw.requests();
        assert_eq!(reqs.len(), 2);
        assert_eq!(reqs[0].url, "https://push.test/v1/wake");
        assert_eq!(
            reqs[0].headers.get("authorization").unwrap(),
            "Bearer cap-secret-1"
        );
        let body_str = reqs[0].body.as_ref().unwrap().to_string();
        for forbidden in [
            "title",
            "body",
            "subject",
            "table",
            "eventKind",
            "recordKey",
        ] {
            assert!(
                !body_str.contains(forbidden),
                "forbidden key {forbidden} in {body_str}"
            );
        }
    }
}
