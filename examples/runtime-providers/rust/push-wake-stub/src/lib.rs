//! Local stub mobile push wake channel adapter (D159, D185, #932): the Rust
//! port of `providers/push-wake-stub`. Records every blind wake payload in
//! memory and treats handles listed in `INVALID_TOKENS` as unregistered
//! (`token_invalid: true`).

use std::collections::BTreeSet;
use std::sync::{Arc, Mutex, OnceLock};

use async_trait::async_trait;
use superschematic_http_runtime::providers::{
    ChannelAdapter, ChannelDeliveryMode, ChannelHealth, DeliveryState, OutboundWake,
    ProviderDefinition, ProviderInstance, ProviderSettingSpec, RuntimeInterface, WakeSendResult,
};
use superschematic_http_runtime::BoxError;

/// In-memory sink recording outbound blind wakes.
#[derive(Default)]
pub struct WakeSink {
    wakes: Mutex<Vec<OutboundWake>>,
}

impl WakeSink {
    /// Returns every wake accepted by the stub, oldest first.
    pub fn wakes(&self) -> Vec<OutboundWake> {
        self.wakes.lock().unwrap().clone()
    }

    fn record(&self, wake: OutboundWake) -> usize {
        let mut wakes = self.wakes.lock().unwrap();
        wakes.push(wake);
        wakes.len()
    }
}

/// Process-wide sink used by [`definition`].
pub fn sink() -> Arc<WakeSink> {
    static SINK: OnceLock<Arc<WakeSink>> = OnceLock::new();
    SINK.get_or_init(|| Arc::new(WakeSink::default())).clone()
}

struct Adapter {
    sink: Arc<WakeSink>,
    invalid: BTreeSet<String>,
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
        let seq = self.sink.record(wake.clone());
        if self.invalid.contains(&wake.device_handle) {
            return Ok(WakeSendResult {
                provider_message_id: String::new(),
                state: DeliveryState::Failed,
                token_invalid: true,
            });
        }
        Ok(WakeSendResult {
            provider_message_id: format!("stub-wake-{seq}"),
            state: DeliveryState::Sent,
            token_invalid: false,
        })
    }

    async fn health(&self) -> Result<ChannelHealth, BoxError> {
        Ok(ChannelHealth {
            ok: true,
            detail: None,
        })
    }
}

/// Provider definition recording wakes into `sink`.
pub fn definition_with(sink: Arc<WakeSink>) -> ProviderDefinition {
    ProviderDefinition::new(
        "push-wake-stub",
        RuntimeInterface::Channel,
        move |settings, _| {
            let invalid = settings
                .optional_text("INVALID_TOKENS")?
                .unwrap_or_default()
                .split(',')
                .map(|part| part.trim().to_owned())
                .filter(|part| !part.is_empty())
                .collect();
            Ok(ProviderInstance::Channel(Arc::new(Adapter {
                sink: sink.clone(),
                invalid,
            })))
        },
    )
    .with_channel_kind("push")
    .with_operations(["sendWake"])
    .with_setting("INVALID_TOKENS", ProviderSettingSpec::plain().optional())
}

/// Default definition a server links, over the process's [`sink`].
pub fn definition() -> ProviderDefinition {
    definition_with(sink())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::BTreeMap;
    use superschematic_http_runtime::providers::{
        check_provider_manifest, providers_from, ConfigValue, ProvidersOptions, PushPlatform,
        WakePriority,
    };

    #[tokio::test]
    async fn manifest_and_wake_contract_hold() {
        let recorded = Arc::new(WakeSink::default());
        let def = definition_with(recorded.clone());
        let manifest = serde_json::json!({
            "name": "push-wake-stub",
            "implements": "channel",
            "channelKind": "push",
            "operations": ["sendWake", "health"],
            "config": {
                "INVALID_TOKENS": { "optional": true }
            }
        });
        check_provider_manifest(&manifest, &def).expect("manifest matches definition");

        let providers = providers_from(ProvidersOptions {
            slots: BTreeMap::from([("PUSH".to_owned(), "channel".to_owned())]),
            config: BTreeMap::from([
                (
                    "PUSH".to_owned(),
                    ConfigValue::Text("push-wake-stub".to_owned()),
                ),
                (
                    "PUSH_INVALID_TOKENS".to_owned(),
                    ConfigValue::Text("dead-handle".to_owned()),
                ),
            ]),
            definitions: vec![def],
            manifests: BTreeMap::from([("push-wake-stub".to_owned(), manifest)]),
        })
        .expect("build providers");
        let channel = providers.channel("PUSH").expect("load channel");
        assert_eq!(channel.delivery_mode(), ChannelDeliveryMode::Wake);

        let sent = channel
            .send_wake(&OutboundWake {
                device_handle: "live-handle".to_owned(),
                platform: PushPlatform::Apns,
                wake_id: "wake-1".to_owned(),
                priority: WakePriority::Normal,
                badge: Some(1),
                idempotency_key: Some("idem-1".to_owned()),
            })
            .await
            .expect("live wake succeeds");
        assert!(!sent.token_invalid);
        assert_eq!(sent.state, DeliveryState::Sent);

        let dead = channel
            .send_wake(&OutboundWake {
                device_handle: "dead-handle".to_owned(),
                platform: PushPlatform::Fcm,
                wake_id: "wake-2".to_owned(),
                priority: WakePriority::Urgent,
                badge: None,
                idempotency_key: None,
            })
            .await
            .expect("dead wake returns token_invalid");
        assert!(dead.token_invalid);
        assert_eq!(dead.state, DeliveryState::Failed);
        assert_eq!(recorded.wakes().len(), 2);
    }
}
