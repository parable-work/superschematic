//! How core obtains the provider an environment configures (D159, D185).
//! The API's `@envVars` class names its slots with `@providers`, and the
//! stack binds each slot, a config field, to a provider's name in each
//! environment, with the provider's settings in the fields named after the
//! slot. [`providers_from`] reads the loaded config with the slots and the
//! definitions the server links, and answers [`Providers`]:
//! `channel("SMS")` gives the channel adapter slot `SMS` names, made on
//! first use from its settings, with its own principal in its context.
//!
//! The build refuses an environment whose slot names an unknown provider
//! or leaves a needed setting unbound; `providers_from` refuses the same
//! at start, with every problem and never a value, for a config no build
//! checked.

use serde::Serialize;
use serde_json::Value;
use std::collections::BTreeMap;
use std::fmt;
use std::sync::{Arc, Mutex};

use super::define::{check_provider_manifest, extension_principal, ConfigValue, ExtensionKey};
use super::{
    provider_config_field, ChannelAdapter, CredentialProvider, FileProcessor, HttpTransport,
    ModelProvider, ProviderContext, ProviderContractError, ProviderDefinition, ProviderInstance,
    ProviderSettings, RemoteAgentLauncher, RuntimeInterface, SandboxProvider, SearchProvider,
    CALLER_KEY,
};
use crate::auth::Principal;
use crate::BoxError;

/// What [`providers_from`] reads.
#[derive(Clone, Default)]
pub struct ProvidersOptions {
    /// The API's provider slots, as `@providers` declares them: `SMS` takes
    /// `channel`.
    pub slots: BTreeMap<String, String>,
    /// The API's loaded config: each slot's field names a provider, and
    /// the fields after it hold its settings. A field unset is absent.
    pub config: BTreeMap<String, ConfigValue>,
    /// The definitions of the provider crates the server links, the ones
    /// the API's config lists.
    pub definitions: Vec<ProviderDefinition>,
    /// The manifests the build read of the providers the API's config
    /// lists, by name, as JSON: each definition is held to its own
    /// ([`check_provider_manifest`]). Empty for a server no build wrote.
    pub manifests: BTreeMap<String, Value>,
}

/// A slot an environment fills.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct ConfiguredProvider {
    pub slot: String,
    pub interface: RuntimeInterface,
    pub provider: String,
}

/// The config names an unknown provider, one of another interface, or
/// leaves a setting unset: every problem, and never a value.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ProviderConfigError {
    pub problems: Vec<String>,
}

impl fmt::Display for ProviderConfigError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "runtime providers: {}", self.problems.join("; "))
    }
}

impl std::error::Error for ProviderConfigError {}

/// Asked for a slot the environment leaves unset, or one of another
/// interface.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ProviderNotConfiguredError(pub String);

impl fmt::Display for ProviderNotConfiguredError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.0)
    }
}

impl std::error::Error for ProviderNotConfiguredError {}

struct Entry {
    iface: RuntimeInterface,
    definition: ProviderDefinition,
    settings: ProviderSettings,
    principal: Principal,
    made: Mutex<Option<ProviderInstance>>,
}

/// The providers an environment configures. A server holds one, shared,
/// in its Deps (`Arc<Providers>`).
pub struct Providers {
    slots: BTreeMap<String, String>,
    entries: BTreeMap<String, Entry>,
    http_override: Option<Arc<dyn HttpTransport>>,
}

impl fmt::Debug for Providers {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Providers")
            .field("configured", &self.configured(None))
            .finish()
    }
}

/// Reads the providers `options.config` configures; it fails with a
/// [`ProviderConfigError`] naming every problem.
pub fn providers_from(options: ProvidersOptions) -> Result<Providers, ProviderConfigError> {
    let mut problems = Vec::new();
    let mut by_name: BTreeMap<String, ProviderDefinition> = BTreeMap::new();
    for definition in options.definitions {
        if by_name.contains_key(&definition.name) {
            problems.push(format!(
                "two linked providers are named {}",
                definition.name
            ));
        }
        if let Some(manifest) = options.manifests.get(&definition.name) {
            if let Err(err) = check_provider_manifest(manifest, &definition) {
                problems.push(err.0);
            }
        }
        by_name.insert(definition.name.clone(), definition);
    }
    for name in options.manifests.keys() {
        if !by_name.contains_key(name) {
            problems.push(format!(
                "the API's config lists provider {name}, which the server does not link"
            ));
        }
    }
    let mut entries = BTreeMap::new();
    for (slot, iface) in &options.slots {
        let Some(iface) = RuntimeInterface::parse(iface) else {
            problems.push(format!(
                "slot {slot} takes {iface:?}, which is no runtime interface"
            ));
            continue;
        };
        let name = match options.config.get(slot) {
            None => continue,
            Some(ConfigValue::Text(name)) if name.is_empty() => continue,
            Some(ConfigValue::Text(name)) => name,
            Some(ConfigValue::Secret(_)) => {
                problems.push(format!("slot {slot} holds no provider's name"));
                continue;
            }
        };
        let Some(definition) = by_name.get(name) else {
            let links = by_name.keys().cloned().collect::<Vec<_>>().join(", ");
            problems.push(format!(
                "slot {slot} names provider {name}, which the server does not link (it links {})",
                if links.is_empty() { "none" } else { &links }
            ));
            continue;
        };
        if definition.implements != iface {
            problems.push(format!(
                "slot {slot} takes a {}, and provider {name} implements {}",
                iface.contract().title,
                definition.implements
            ));
            continue;
        }
        let mut values = BTreeMap::new();
        for (key, spec) in &definition.config {
            let field = provider_config_field(slot, key);
            let value = match options.config.get(&field) {
                None => None,
                Some(ConfigValue::Text(text)) if text.is_empty() => None,
                Some(value) => Some(value),
            };
            let Some(value) = value else {
                if !spec.optional {
                    problems.push(format!(
                        "provider {name} in slot {slot} needs {field}, which is not set"
                    ));
                }
                continue;
            };
            let secret = matches!(value, ConfigValue::Secret(_));
            if spec.secret != secret {
                let what = |secret: bool| if secret { "a secret" } else { "no secret" };
                problems.push(format!(
                    "provider {name} in slot {slot} reads {field} as {}, and the config holds it as {}",
                    what(spec.secret),
                    what(secret)
                ));
                continue;
            }
            values.insert(key.clone(), value.clone());
        }
        entries.insert(
            slot.clone(),
            Entry {
                iface,
                principal: extension_principal(&definition.name, &definition.role),
                settings: ProviderSettings::new(slot.clone(), values),
                definition: definition.clone(),
                made: Mutex::new(None),
            },
        );
    }
    if !problems.is_empty() {
        return Err(ProviderConfigError { problems });
    }
    Ok(Providers {
        slots: options.slots,
        entries,
        http_override: None,
    })
}

impl Providers {
    /// Providers with no slot: an API that declares none.
    pub fn none() -> Self {
        Self {
            slots: BTreeMap::new(),
            entries: BTreeMap::new(),
            http_override: None,
        }
    }

    /// Supply a transport for the providers in this registry only, before
    /// sharing the registry. Instances made earlier retain their own client;
    /// the next lookup constructs a new instance with this transport.
    #[must_use]
    pub fn with_http(mut self, transport: Arc<dyn HttpTransport>) -> Self {
        self.http_override = Some(transport);
        for entry in self.entries.values_mut() {
            entry.made = Mutex::new(None);
        }
        self
    }

    /// The slots the environment fills, of one interface or of every one,
    /// sorted by slot.
    pub fn configured(&self, iface: Option<RuntimeInterface>) -> Vec<ConfiguredProvider> {
        self.entries
            .iter()
            .filter(|(_, entry)| iface.is_none_or(|iface| entry.iface == iface))
            .map(|(slot, entry)| ConfiguredProvider {
                slot: slot.clone(),
                interface: entry.iface,
                provider: entry.definition.name.clone(),
            })
            .collect()
    }

    fn entry(
        &self,
        slot: &str,
        iface: Option<RuntimeInterface>,
    ) -> Result<&Entry, ProviderNotConfiguredError> {
        let Some(entry) = self.entries.get(slot) else {
            return Err(ProviderNotConfiguredError(
                if self.slots.contains_key(slot) {
                    format!("slot {slot} names no provider in this environment")
                } else {
                    format!("{slot} is no provider slot of the API")
                },
            ));
        };
        if let Some(iface) = iface {
            if entry.iface != iface {
                return Err(ProviderNotConfiguredError(format!(
                    "slot {slot} takes a {}, not a {}",
                    entry.iface.contract().title,
                    iface.contract().title
                )));
            }
        }
        Ok(entry)
    }

    /// The provider of `slot`, which takes `iface`, made on first use; a
    /// [`ProviderNotConfiguredError`] for a slot unset, and the provider's
    /// own error for one whose `create` failed, which the next call tries
    /// again.
    pub fn get(&self, slot: &str, iface: RuntimeInterface) -> Result<ProviderInstance, BoxError> {
        let entry = self.entry(slot, Some(iface))?;
        let mut made = entry
            .made
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if let Some(instance) = made.as_ref() {
            return Ok(instance.clone());
        }
        let context = ProviderContext {
            slot: slot.to_owned(),
            provider: entry.definition.name.clone(),
            principal: entry.principal.clone(),
            http_override: self.http_override.clone(),
            span: tracing::info_span!("provider", provider = %entry.definition.name, slot = %slot),
        };
        let instance = (entry.definition.create)(&entry.settings, &context)?;
        if instance.interface() != entry.iface {
            return Err(Box::new(ProviderContractError(format!(
                "{} {}: create made a {}",
                entry.iface.contract().title,
                entry.definition.name,
                instance.interface().contract().title
            ))));
        }
        *made = Some(instance.clone());
        Ok(instance)
    }

    /// The optional operations of its interface the provider of `slot`
    /// implements, as its definition declares them: a channel adapter's
    /// `status` and `inbound`, which the notifier asks before it waits on a
    /// delivery report or reads a callback (D153, D191).
    pub fn operations(&self, slot: &str) -> Result<&[String], ProviderNotConfiguredError> {
        Ok(&self.entry(slot, None)?.definition.operations)
    }

    /// The credential provider of `slot`.
    pub fn credentials(&self, slot: &str) -> Result<Arc<dyn CredentialProvider>, BoxError> {
        match self.get(slot, RuntimeInterface::Credentials)? {
            ProviderInstance::Credentials(provider) => Ok(provider),
            _ => unreachable!("get holds the instance to its interface"),
        }
    }

    /// The channel adapter of `slot`.
    pub fn channel(&self, slot: &str) -> Result<Arc<dyn ChannelAdapter>, BoxError> {
        match self.get(slot, RuntimeInterface::Channel)? {
            ProviderInstance::Channel(provider) => Ok(provider),
            _ => unreachable!("get holds the instance to its interface"),
        }
    }

    /// The sandbox provider of `slot`.
    pub fn sandbox(&self, slot: &str) -> Result<Arc<dyn SandboxProvider>, BoxError> {
        match self.get(slot, RuntimeInterface::Sandbox)? {
            ProviderInstance::Sandbox(provider) => Ok(provider),
            _ => unreachable!("get holds the instance to its interface"),
        }
    }

    /// The model provider of `slot`.
    pub fn model(&self, slot: &str) -> Result<Arc<dyn ModelProvider>, BoxError> {
        match self.get(slot, RuntimeInterface::Model)? {
            ProviderInstance::Model(provider) => Ok(provider),
            _ => unreachable!("get holds the instance to its interface"),
        }
    }

    /// The file processor of `slot`.
    pub fn files(&self, slot: &str) -> Result<Arc<dyn FileProcessor>, BoxError> {
        match self.get(slot, RuntimeInterface::Files)? {
            ProviderInstance::Files(provider) => Ok(provider),
            _ => unreachable!("get holds the instance to its interface"),
        }
    }

    /// The search provider of `slot`.
    pub fn search(&self, slot: &str) -> Result<Arc<dyn SearchProvider>, BoxError> {
        match self.get(slot, RuntimeInterface::Search)? {
            ProviderInstance::Search(provider) => Ok(provider),
            _ => unreachable!("get holds the instance to its interface"),
        }
    }

    /// The one-way remote agent launcher of `slot` (#930).
    pub fn remote_launcher(&self, slot: &str) -> Result<Arc<dyn RemoteAgentLauncher>, BoxError> {
        match self.get(slot, RuntimeInterface::RemoteLauncher)? {
            ProviderInstance::RemoteLauncher(provider) => Ok(provider),
            _ => unreachable!("get holds the instance to its interface"),
        }
    }

    /// The principal of the provider `slot` names.
    pub fn principal_of(&self, slot: &str) -> Result<Principal, ProviderNotConfiguredError> {
        Ok(self.entry(slot, None)?.principal.clone())
    }

    /// The name of the provider `slot` names.
    pub fn provider_of(&self, slot: &str) -> Result<&str, ProviderNotConfiguredError> {
        Ok(&self.entry(slot, None)?.definition.name)
    }

    /// The keys the providers the environment configures call the app with
    /// (#744): one per slot whose provider lists [`CALLER_KEY`] and whose
    /// `<SLOT>_CALLER_KEY` the config sets, with the provider's name and
    /// role, sorted by slot. A server wraps its routes' authenticator in an
    /// [`ExtensionAuthenticator`](super::ExtensionAuthenticator) over them,
    /// outermost; [`providers_from`] has already held the key to a secret.
    pub fn extension_keys(&self) -> Vec<ExtensionKey> {
        self.entries
            .values()
            .filter(|entry| entry.definition.config.contains_key(CALLER_KEY))
            .filter_map(|entry| {
                let key = entry.settings.secret(CALLER_KEY).ok()?;
                (!key.reveal().is_empty()).then(|| ExtensionKey {
                    key,
                    name: entry.definition.name.clone(),
                    role: entry.definition.role.clone(),
                })
            })
            .collect()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::auth::PrincipalKind;
    use crate::providers::{
        ChannelHealth, DeliveryState, HttpRequest, OutboundMessage, ProviderSettingSpec,
        RecordingHttp, SecretValue, SendResult,
    };
    use async_trait::async_trait;

    struct Recording {
        url: String,
        token: SecretValue,
        principal: Principal,
        http: Arc<dyn HttpTransport>,
    }

    #[async_trait]
    impl ChannelAdapter for Recording {
        fn kind(&self) -> &str {
            "sms"
        }

        async fn send(&self, message: &OutboundMessage) -> Result<SendResult, BoxError> {
            let reply = self
                .http
                .send(
                    HttpRequest {
                        method: "POST".into(),
                        url: self.url.clone(),
                        headers: BTreeMap::from([(
                            "sender".into(),
                            self.principal.subject.clone(),
                        )]),
                        body: message.body.clone(),
                    },
                    "test relay",
                )
                .await?;
            Ok(SendResult {
                provider_message_id: reply["id"].as_str().unwrap().to_owned(),
                state: DeliveryState::Queued,
            })
        }

        async fn health(&self) -> Result<ChannelHealth, BoxError> {
            Ok(ChannelHealth {
                ok: !self.token.reveal().is_empty(),
                detail: None,
            })
        }
    }

    fn recording(name: &'static str) -> ProviderDefinition {
        ProviderDefinition::new(name, RuntimeInterface::Channel, move |settings, context| {
            Ok(ProviderInstance::Channel(Arc::new(Recording {
                url: settings.text("URL")?.to_owned(),
                token: settings.secret("TOKEN")?,
                principal: context.principal.clone(),
                http: context.http(),
            })))
        })
        .with_setting("URL", ProviderSettingSpec::plain())
        .with_setting("TOKEN", ProviderSettingSpec::secret())
        .with_setting("SENDER", ProviderSettingSpec::plain().optional())
        .with_role(["messages.relay"])
    }

    fn options(config: &[(&str, ConfigValue)], slots: &[(&str, &str)]) -> ProvidersOptions {
        ProvidersOptions {
            slots: slots
                .iter()
                .map(|(a, b)| ((*a).to_owned(), (*b).to_owned()))
                .collect(),
            config: config
                .iter()
                .map(|(k, v)| ((*k).to_owned(), v.clone()))
                .collect(),
            definitions: vec![recording("relay-a"), recording("relay-b")],
            manifests: BTreeMap::new(),
        }
    }

    fn text(value: &str) -> ConfigValue {
        ConfigValue::Text(value.to_owned())
    }

    #[tokio::test]
    async fn a_slot_gives_the_provider_it_names_made_from_its_settings_as_its_own_principal() {
        let http = Arc::new(RecordingHttp::new(|request, sequence| {
            assert_eq!(request.headers["sender"], "extension:relay-b");
            let provider = request.headers["sender"]
                .strip_prefix("extension:")
                .unwrap();
            (
                202,
                serde_json::json!({ "id": format!("{provider}-{sequence}") }),
            )
        }));
        let providers = providers_from(options(
            &[
                ("SMS", text("relay-b")),
                ("SMS_URL", text("http://relay.test")),
                (
                    "SMS_TOKEN",
                    ConfigValue::Secret(SecretValue::new("token-value-1")),
                ),
            ],
            &[("SMS", "channel"), ("VAULT", "credentials")],
        ))
        .unwrap()
        .with_http(http.clone());
        assert_eq!(
            providers.configured(None),
            [ConfiguredProvider {
                slot: "SMS".into(),
                interface: RuntimeInterface::Channel,
                provider: "relay-b".into()
            }]
        );
        assert!(providers
            .configured(Some(RuntimeInterface::Credentials))
            .is_empty());
        let sms = providers.channel("SMS").unwrap();
        let message = OutboundMessage {
            to: "+15550100".into(),
            body: "hello".into(),
            ..OutboundMessage::default()
        };
        assert_eq!(
            sms.send(&message).await.unwrap().provider_message_id,
            "relay-b-1"
        );
        assert_eq!(http.sent()[0].url, "http://relay.test");
        assert_eq!(http.sent()[0].body, "hello");
        assert!(sms.health().await.unwrap().ok);
        assert!(Arc::ptr_eq(&sms, &providers.channel("SMS").unwrap()));
        let principal = providers.principal_of("SMS").unwrap();
        assert_eq!(
            (
                principal.subject.as_str(),
                principal.kind,
                principal.permissions.as_slice()
            ),
            (
                "extension:relay-b",
                PrincipalKind::Extension,
                ["messages.relay".to_owned()].as_slice()
            )
        );
        assert!(!format!("{providers:?}").contains("token-value-1"));
        let err = providers.credentials("VAULT").err().unwrap();
        assert!(
            err.downcast_ref::<ProviderNotConfiguredError>().is_some(),
            "{err}"
        );
        assert!(providers
            .get("SMS", RuntimeInterface::Model)
            .err()
            .unwrap()
            .to_string()
            .contains("not a model provider"));
        assert!(providers
            .channel("PUSH")
            .err()
            .unwrap()
            .to_string()
            .contains("no provider slot"));
    }

    #[test]
    fn a_config_that_names_an_unknown_provider_or_leaves_a_setting_unset_is_refused_naming_no_value(
    ) {
        let refused = |config: &[(&str, ConfigValue)], slots: &[(&str, &str)]| {
            providers_from(options(config, slots)).unwrap_err().problems
        };
        assert_eq!(
            refused(&[("SMS", text("relay-x"))], &[("SMS", "channel")]),
            ["slot SMS names provider relay-x, which the server does not link (it links relay-a, relay-b)"]
        );
        assert_eq!(
            refused(&[("BOT", text("relay-a"))], &[("BOT", "model")]),
            ["slot BOT takes a model provider, and provider relay-a implements channel"]
        );
        assert_eq!(
            refused(
                &[
                    ("SMS", text("relay-a")),
                    (
                        "SMS_TOKEN",
                        ConfigValue::Secret(SecretValue::new("token-value-2"))
                    )
                ],
                &[("SMS", "channel")]
            ),
            ["provider relay-a in slot SMS needs SMS_URL, which is not set"]
        );
        let problems = refused(
            &[
                ("SMS", text("relay-a")),
                ("SMS_URL", text("u")),
                ("SMS_TOKEN", text("token-value-3")),
            ],
            &[("SMS", "channel")],
        );
        assert_eq!(
            problems,
            ["provider relay-a in slot SMS reads SMS_TOKEN as a secret, and the config holds it as no secret"]
        );
        assert!(!problems.join("").contains("token-value-3"));
        assert_eq!(
            refused(&[], &[("SMS", "payments")]),
            ["slot SMS takes \"payments\", which is no runtime interface"]
        );
    }

    #[test]
    fn a_linked_crate_is_held_to_the_manifest_the_build_read() {
        let mut with = options(&[], &[("SMS", "channel")]);
        with.manifests.insert(
            "relay-a".into(),
            serde_json::json!({"name": "relay-a", "implements": "channel", "config": {"URL": {}, "TOKEN": {"secret": true}, "SENDER": {"optional": true}}, "role": ["messages.send"]}),
        );
        with.manifests.insert(
            "relay-c".into(),
            serde_json::json!({"name": "relay-c", "implements": "channel"}),
        );
        let problems = providers_from(with).unwrap_err().problems;
        assert_eq!(problems.len(), 2, "{problems:?}");
        assert!(problems[0].contains("manifest's role"), "{problems:?}");
        assert!(
            problems[1].contains("lists provider relay-c, which the server does not link"),
            "{problems:?}"
        );
    }

    #[test]
    fn a_create_that_makes_another_interface_is_refused() {
        let broken = ProviderDefinition::new("half", RuntimeInterface::Channel, |_, _| {
            Ok(ProviderInstance::Model(Arc::new(Stub)))
        });
        let providers = providers_from(ProvidersOptions {
            slots: BTreeMap::from([("SMS".into(), "channel".into())]),
            config: BTreeMap::from([("SMS".into(), text("half"))]),
            definitions: vec![broken],
            manifests: BTreeMap::new(),
        })
        .unwrap();
        let err = providers.channel("SMS").err().unwrap();
        assert!(
            err.to_string().contains("create made a model provider"),
            "{err}"
        );
    }

    #[tokio::test]
    async fn the_extension_keys_are_the_slots_whose_provider_calls_the_app() {
        use crate::auth::Authenticator;
        use crate::providers::ExtensionAuthenticator;
        // A key the test makes, so no fixture holds one.
        let key = format!(
            "key-{}",
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        );
        let mut options = options(
            &[
                ("CHAT", text("relay-b")),
                ("CHAT_URL", text("http://chat.test")),
                ("CHAT_TOKEN", ConfigValue::Secret(SecretValue::new("t"))),
                (
                    "CHAT_CALLER_KEY",
                    ConfigValue::Secret(SecretValue::new(key.clone())),
                ),
                ("SMS", text("relay-a")),
                ("SMS_URL", text("http://relay.test")),
                ("SMS_TOKEN", ConfigValue::Secret(SecretValue::new("t"))),
                (
                    "SMS_CALLER_KEY",
                    ConfigValue::Secret(SecretValue::new("unread")),
                ),
            ],
            &[("CHAT", "channel"), ("SMS", "channel")],
        );
        options.definitions[1] =
            recording("relay-b").with_setting(CALLER_KEY, ProviderSettingSpec::secret().optional());
        let providers = providers_from(options).unwrap();
        let keys = providers.extension_keys();
        assert_eq!(keys.len(), 1, "{keys:?}");
        assert_eq!(keys[0].name, "relay-b");
        assert_eq!(keys[0].role, ["messages.relay"]);
        assert!(!format!("{keys:?}").contains(&key));

        let parts = |token: &str| {
            http::Request::builder()
                .header("authorization", format!("Bearer {token}"))
                .body(())
                .unwrap()
                .into_parts()
                .0
        };
        let auth = ExtensionAuthenticator::new(keys);
        let principal = auth.authenticate(&parts(&key)).await.unwrap().unwrap();
        assert_eq!(principal.subject, "extension:relay-b");
        assert_eq!(principal.kind, PrincipalKind::Extension);
        assert_eq!(principal.permissions, ["messages.relay"]);
        assert!(auth.authenticate(&parts("unread")).await.unwrap().is_none());
    }

    struct Stub;

    #[async_trait]
    impl ModelProvider for Stub {
        async fn complete(
            &self,
            _turn: &crate::providers::ModelTurn,
        ) -> Result<crate::providers::ModelCompletion, BoxError> {
            Err("stub".into())
        }
    }

    struct FakeSearch;

    #[async_trait]
    impl SearchProvider for FakeSearch {
        async fn search(
            &self,
            query: &crate::providers::SearchQuery,
        ) -> Result<Vec<crate::providers::SearchResult>, BoxError> {
            Ok(vec![crate::providers::SearchResult {
                title: format!("Result: {}", query.query),
                url: "https://example.test".into(),
                snippet: "ok".into(),
                published_at: None,
            }])
        }

        async fn places(
            &self,
            query: &crate::providers::PlacesQuery,
        ) -> Result<Vec<crate::providers::PlaceResult>, BoxError> {
            Ok(vec![crate::providers::PlaceResult {
                name: format!("{} IMAX", query.query),
                ..crate::providers::PlaceResult::default()
            }])
        }
    }

    #[tokio::test]
    async fn search_slot_and_optional_operations_work() {
        let search_def = crate::providers::define_provider(
            ProviderDefinition::new("brave-search", RuntimeInterface::Search, |_, _| {
                Ok(ProviderInstance::Search(Arc::new(FakeSearch)))
            })
            .with_operations(["places"]),
        )
        .unwrap();
        let cred_def = crate::providers::define_provider(
            ProviderDefinition::new("onepassword", RuntimeInterface::Credentials, |_, _| {
                Err("unused".into())
            })
            .with_operations(["write"]),
        )
        .unwrap();
        assert_eq!(cred_def.all_operations(), vec!["list", "resolve", "write"]);
        let providers = providers_from(ProvidersOptions {
            slots: BTreeMap::from([("SEARCH".into(), "search".into())]),
            config: BTreeMap::from([("SEARCH".into(), text("brave-search"))]),
            definitions: vec![search_def, cred_def],
            manifests: BTreeMap::from([(
                "brave-search".into(),
                serde_json::json!({
                    "name": "brave-search",
                    "implements": "search",
                    "operations": ["search", "places"]
                }),
            )]),
        })
        .unwrap();
        assert_eq!(
            providers.configured(Some(RuntimeInterface::Search)),
            vec![ConfiguredProvider {
                slot: "SEARCH".into(),
                interface: RuntimeInterface::Search,
                provider: "brave-search".into(),
            }]
        );
        let search = providers.search("SEARCH").unwrap();
        let hits = search
            .search(&crate::providers::SearchQuery {
                query: "Odyssey".into(),
                ..crate::providers::SearchQuery::default()
            })
            .await
            .unwrap();
        assert_eq!(hits[0].title, "Result: Odyssey");
        let places = search
            .places(&crate::providers::PlacesQuery {
                query: "AMC".into(),
                ..crate::providers::PlacesQuery::default()
            })
            .await
            .unwrap();
        assert_eq!(places[0].name, "AMC IMAX");
    }
}
