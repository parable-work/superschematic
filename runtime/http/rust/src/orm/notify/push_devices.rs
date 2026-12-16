//! Blind mobile push wake delivery, push device management, and cursor-based
//! inbox pull (#932).

use std::time::Duration;

use aws_lc_rs::rand::SecureRandom as _;
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

use super::super::store::PgClient;
use super::super::{FindOptions, OrderBy, Values};
use super::notifier::{
    at_text, eq, key, new_id, none, number, obj, ordered, refused, string, text, wire_state,
    Channel, NoticeWork, Notifier, NotifierError, RecipientRef,
};
use super::{quiet_delay_at, same_id};
use crate::auth::Principal;
use crate::providers::{
    ChannelDeliveryMode, DeliveryState, OutboundWake, PushPlatform, WakePriority,
};

/// Default maximum active push devices per principal before LRU eviction (#932).
pub const DEFAULT_PUSH_DEVICE_CAP: usize = 20;

/// Default consecutive failed wakes before a push device is auto-revoked (#932).
pub const DEFAULT_PUSH_DEVICE_FAILURE_CAP: i64 = 5;

/// Input for [`Notifier::register_push_device`] (#932).
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct RegisterPushDevice {
    pub platform: String,
    pub device_token: String,
    #[serde(default)]
    pub wake_capability: Option<String>,
    #[serde(default)]
    pub key_attestation: Option<Value>,
    #[serde(skip)]
    pub session: Option<String>,
}

/// Result of [`Notifier::register_push_device`] (#932). Never exposes the
/// device token or hashes.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PushDeviceRegistration {
    pub id: String,
    pub platform: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub wake_capability: Option<String>,
    pub last_seen_at: String,
    pub created_at: String,
}

/// Options for [`Notifier::pull_inbox_since`] (#932).
#[derive(Clone, Debug, Default)]
pub struct PullInboxSinceOptions {
    pub cursor: Option<String>,
    pub limit: Option<u32>,
    pub principal: Option<Principal>,
}

/// Result of [`Notifier::pull_inbox_since`] (#932).
#[derive(Clone, Debug, PartialEq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct PullInboxSinceResult {
    pub notices: Vec<Values>,
    pub cursor: String,
    pub has_more: bool,
}

fn sha256_hex(input: &str) -> String {
    let digest = aws_lc_rs::digest::digest(&aws_lc_rs::digest::SHA256, input.as_bytes());
    digest.as_ref().iter().map(|b| format!("{b:02x}")).collect()
}

fn random_wake_capability() -> String {
    let mut bytes = [0u8; 32];
    let _ = aws_lc_rs::rand::SystemRandom::new().fill(&mut bytes);
    bytes.iter().map(|b| format!("{b:02x}")).collect()
}

pub(super) fn is_wake_channel(channel: &Channel) -> bool {
    channel.adapter.delivery_mode() == ChannelDeliveryMode::Wake
}

impl Notifier {
    /// Whether the underlying database declares `@notifier("pushDevices")` (#932).
    pub fn has_push_devices(&self) -> bool {
        self.inner.parts.push_devices.is_some()
    }

    /// Maximum active push devices per principal before LRU eviction (default 20, #932).
    #[must_use]
    pub fn with_push_device_cap(self, cap: usize) -> Self {
        self.edit(|inner| inner.push_device_cap = cap.max(1))
    }

    /// Consecutive failed wakes before a push device is auto-revoked (default 5, #932).
    #[must_use]
    pub fn with_push_device_failure_cap(self, cap: i64) -> Self {
        self.edit(|inner| inner.push_device_failure_cap = cap.max(1))
    }

    /// When true, omit unread badge counts from `OutboundWake` payloads (#932).
    #[must_use]
    pub fn with_zero_metadata_wake(self, enabled: bool) -> Self {
        self.edit(|inner| inner.zero_metadata_wake = enabled)
    }

    pub(super) async fn validate_wake_channel_trust(
        &self,
        channel: &Channel,
    ) -> Result<(), NotifierError> {
        if !is_wake_channel(channel) {
            return Ok(());
        }
        if channel.inbound {
            return Err(refused(format!(
                "wake channel {:?} cannot implement inbound replies (#932)",
                channel.kind
            )));
        }
        let Some(trust) = &self.inner.parts.trust else {
            return Ok(());
        };
        let client = self.store().client().await?;
        let filter = obj(json!({ "channelKind": eq(channel.kind.as_str()) }));
        let row = self
            .sys(client.db())?
            .table(trust)?
            .find_one(Some(&filter), &FindOptions::default())
            .await?;
        if row.is_some() {
            return Err(refused(format!(
                "wake channel {:?} cannot be listed as a reply-capable channel in ChannelTrust (#932)",
                channel.kind
            )));
        }
        Ok(())
    }

    pub(super) fn has_wake_channel_of_kind(&self, kind: &str) -> bool {
        self.channels()
            .into_iter()
            .any(|c| c.kind == kind && is_wake_channel(&c))
    }

    fn push_devices_table(&self) -> Result<&str, NotifierError> {
        self.inner
            .parts
            .push_devices
            .as_deref()
            .ok_or_else(|| refused("the database declares no @notifier(\"pushDevices\") table"))
    }

    async fn record_device_wake_failure(
        &self,
        devices_table: &str,
        dev_id: &str,
        prev_failures: i64,
    ) -> Result<(), NotifierError> {
        let failures = prev_failures + 1;
        let mut upd = obj(json!({ "failedDeliveries": failures }));
        if failures >= self.inner.push_device_failure_cap {
            upd.insert("revokedAt".to_owned(), at_text(self.now()));
            upd.insert("revokedReason".to_owned(), json!("failures"));
        }
        let client = self.store().client().await?;
        self.sys(client.db())?
            .table(devices_table)?
            .update_one(&key(dev_id), &upd, &none())
            .await?;
        Ok(())
    }

    async fn send_wake_to_device(
        &self,
        devices_table: &str,
        delivery_id: &str,
        channel: &Channel,
        device: &Values,
        priority: WakePriority,
        badge: Option<u32>,
    ) -> Result<Result<(String, &'static str), String>, NotifierError> {
        let dev_id = string(device, "id");
        let handle = string(device, "deviceToken");
        if handle.is_empty() {
            return Ok(Err("push device has no token".to_owned()));
        }
        let Some(platform) = PushPlatform::parse(&string(device, "platform")) else {
            return Ok(Err("push device has invalid platform".to_owned()));
        };
        // Structurally zero-plaintext OutboundWake (#932).
        let wake = OutboundWake {
            device_handle: handle,
            platform,
            wake_id: new_id(),
            priority,
            badge,
            idempotency_key: Some(format!("{delivery_id}:{dev_id}")),
        };
        match channel.adapter.send_wake(&wake).await {
            Ok(result) if result.token_invalid => {
                let client = self.store().client().await?;
                self.sys(client.db())?
                    .table(devices_table)?
                    .update_one(
                        &key(&dev_id),
                        &obj(json!({
                            "revokedAt": at_text(self.now()),
                            "revokedReason": "tokenInvalid",
                        })),
                        &none(),
                    )
                    .await?;
                Ok(Err("push device token invalid".to_owned()))
            }
            Ok(result) if result.state == DeliveryState::Failed => {
                self.record_device_wake_failure(
                    devices_table,
                    &dev_id,
                    number(device, "failedDeliveries"),
                )
                .await?;
                Ok(Err("push service reported failure".to_owned()))
            }
            Ok(result) => {
                if number(device, "failedDeliveries") > 0 {
                    let client = self.store().client().await?;
                    self.sys(client.db())?
                        .table(devices_table)?
                        .update_one(
                            &key(&dev_id),
                            &obj(json!({ "failedDeliveries": 0 })),
                            &none(),
                        )
                        .await?;
                }
                Ok(Ok((result.provider_message_id, wire_state(result.state))))
            }
            Err(err) => {
                let detail = err.to_string();
                tracing::warn!(slot = %channel.slot, delivery = %delivery_id, device = %dev_id, detail = %detail, "sendWake failed");
                self.record_device_wake_failure(
                    devices_table,
                    &dev_id,
                    number(device, "failedDeliveries"),
                )
                .await?;
                Ok(Err(detail))
            }
        }
    }

    async fn defer_wake_if_quiet(
        &self,
        id: &str,
        notice: Option<&Values>,
        recipient: &RecipientRef,
    ) -> Result<bool, NotifierError> {
        let Some(notice) = notice else {
            return Ok(false);
        };
        let urgency = string(notice, "urgency");
        if urgency == "urgent" {
            return Ok(false);
        }
        let client = self.store().client().await?;
        let pref = self
            .preference_of(
                client.db(),
                recipient,
                &string(notice, "eventKind"),
                &urgency,
            )
            .await?;
        drop(client);
        let delay = quiet_delay_at(
            self.now(),
            &pref.time_zone,
            pref.quiet_start.as_deref(),
            pref.quiet_end.as_deref(),
        )
        .unwrap_or(0);
        if delay == 0 {
            return Ok(false);
        }
        let due = at_text(self.now() + Duration::from_secs(delay));
        self.update_delivery(id, obj(json!({ "dueAt": due })))
            .await?;
        let client = self.store().client().await?;
        let mut work = NoticeWork::step("deliver");
        work.delivery = Some(id.to_owned());
        client
            .db()
            .enqueue(&self.inner.dispatch, &work, Duration::from_secs(delay))
            .await?;
        Ok(true)
    }

    async fn wake_badge_for(&self, recipient: &RecipientRef) -> Result<Option<u32>, NotifierError> {
        if self.inner.zero_metadata_wake {
            return Ok(None);
        }
        let client = self.store().client().await?;
        let filter = obj(json!({
            "recipient": eq(recipient.id.as_str()),
            "state": eq("unread"),
        }));
        let unread = self
            .sys(client.db())?
            .table(&self.inner.parts.inbox)?
            .find_many(
                Some(&filter),
                &FindOptions {
                    limit: Some(1000),
                    skip_count: true,
                    ..FindOptions::default()
                },
            )
            .await?
            .rows;
        Ok(Some(u32::try_from(unread.len()).unwrap_or(u32::MAX)))
    }

    /// Blind mobile push wake delivery (#932).
    pub(super) async fn deliver_wake(
        &self,
        delivery: &Values,
        notice: Option<&Values>,
        recipient: Option<&RecipientRef>,
        channel: &Channel,
    ) -> Result<(), NotifierError> {
        self.validate_wake_channel_trust(channel).await?;
        let id = string(delivery, "id");
        let mut failed_delivery = delivery.clone();
        failed_delivery.insert("slot".to_owned(), json!(channel.slot));
        let Some(devices_table) = self.inner.parts.push_devices.as_deref() else {
            return self
                .fall_through_alone(
                    &failed_delivery,
                    "the database declares no @notifier(\"pushDevices\") table",
                )
                .await;
        };
        let Some(recipient) = recipient else {
            return self
                .fall_through_alone(&failed_delivery, "wake delivery requires a recipient")
                .await;
        };
        if self.defer_wake_if_quiet(&id, notice, recipient).await? {
            return Ok(());
        }
        let cap = u32::try_from(self.inner.push_device_cap).unwrap_or(20);
        let devices = {
            let client = self.store().client().await?;
            let filter = obj(json!({
                "principal": eq(recipient.id.as_str()),
                "revokedAt": { "isNull": true },
            }));
            self.sys(client.db())?
                .table(devices_table)?
                .find_many(Some(&filter), &ordered(cap, OrderBy::desc("lastSeenAt")))
                .await?
                .rows
        };
        if devices.is_empty() {
            return self
                .fall_through_alone(&failed_delivery, "the recipient has no active push devices")
                .await;
        }
        let priority = if notice.is_some_and(|n| text(n, "urgency") == Some("urgent")) {
            WakePriority::Urgent
        } else {
            WakePriority::Normal
        };
        let badge = self.wake_badge_for(recipient).await?;
        let mut succeeded = 0usize;
        let mut first_msg_id = String::new();
        let mut first_state = "sent";
        let mut last_detail = "all push device wakes failed".to_owned();
        for device in &devices {
            match self
                .send_wake_to_device(devices_table, &id, channel, device, priority, badge)
                .await?
            {
                Ok((msg_id, state)) => {
                    succeeded += 1;
                    if succeeded == 1 {
                        first_msg_id = msg_id;
                        first_state = state;
                    }
                }
                Err(detail) => last_detail = detail,
            }
        }
        if succeeded == 0 {
            return self
                .fall_through_alone(&failed_delivery, &last_detail)
                .await;
        }
        let at = at_text(self.now());
        let mut update = obj(json!({
            "state": first_state,
            "slot": channel.slot,
            "providerMessageId": if first_msg_id.is_empty() { Value::Null } else { json!(first_msg_id) },
            "sentAt": at,
        }));
        if first_state == "delivered" {
            update.insert("deliveredAt".to_owned(), at.clone());
        }
        if !channel.status {
            update.insert("endedAt".to_owned(), at);
        }
        self.update_delivery(&id, update).await?;
        if channel.status && first_state != "delivered" && first_state != "read" {
            let client = self.store().client().await?;
            let mut work = NoticeWork::step("timeout");
            work.delivery = Some(id);
            client
                .db()
                .enqueue(
                    &self.inner.dispatch,
                    &work,
                    Duration::from_secs(self.inner.timeout_seconds),
                )
                .await?;
        }
        Ok(())
    }

    /// Registers or rotates a push device for `recipient`, enforcing the
    /// per-principal LRU cap (#932).
    pub async fn register_push_device(
        &self,
        recipient: &RecipientRef,
        input: RegisterPushDevice,
    ) -> Result<PushDeviceRegistration, NotifierError> {
        let devices_table = self.push_devices_table()?.to_owned();
        let Some(platform) = PushPlatform::parse(&input.platform) else {
            return Err(refused(format!(
                "platform must be one of apns, fcm, webpush; got {:?}",
                input.platform
            )));
        };
        let token = input.device_token.trim().to_owned();
        if token.is_empty() {
            return Err(refused("deviceToken is required"));
        }
        let token_hash = sha256_hex(&token);
        let at = at_text(self.now());
        let at_str = at.as_str().unwrap_or_default().to_owned();
        let client = self.store().client().await?;
        let db = client.db();
        let repos = self.sys(db)?;
        let table = repos.table(&devices_table)?;

        // 1. Rotate an existing device in place when its wakeCapability is presented.
        if let Some(cap_token) = input
            .wake_capability
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
        {
            let cap_hash = sha256_hex(cap_token);
            let filter = obj(json!({
                "principal": eq(recipient.id.as_str()),
                "wakeCapabilityHash": eq(cap_hash),
                "revokedAt": { "isNull": true },
            }));
            if let Some(existing) = table
                .find_one(Some(&filter), &FindOptions::default())
                .await?
            {
                let existing_id = string(&existing, "id");
                let clash_filter = obj(json!({
                    "deviceTokenHash": eq(token_hash.as_str()),
                    "revokedAt": { "isNull": true },
                }));
                let clash = table
                    .find_many(
                        Some(&clash_filter),
                        &FindOptions {
                            limit: Some(20),
                            skip_count: true,
                            ..FindOptions::default()
                        },
                    )
                    .await?
                    .rows;
                for row in &clash {
                    if same_id(&string(row, "id")) != same_id(&existing_id) {
                        table
                            .update_one(
                                &key(&string(row, "id")),
                                &obj(json!({ "revokedAt": at, "revokedReason": "reassigned" })),
                                &none(),
                            )
                            .await?;
                    }
                }
                let mut upd = obj(json!({
                    "platform": platform.as_str(),
                    "deviceToken": token,
                    "deviceTokenHash": token_hash,
                    "lastSeenAt": at,
                    "failedDeliveries": 0,
                }));
                if let Some(att) = input.key_attestation {
                    upd.insert("keyAttestation".to_owned(), att);
                }
                if let Some(session) = input.session {
                    upd.insert("session".to_owned(), json!(session));
                }
                let updated = table.update_one(&key(&existing_id), &upd, &none()).await?;
                return Ok(PushDeviceRegistration {
                    id: string(&updated, "id"),
                    platform: string(&updated, "platform"),
                    wake_capability: None,
                    last_seen_at: text(&updated, "lastSeenAt").unwrap_or(&at_str).to_owned(),
                    created_at: text(&updated, "createdAt").unwrap_or(&at_str).to_owned(),
                });
            }
        }

        // 2. Check if this device token is already registered and active.
        let match_filter = obj(json!({
            "deviceTokenHash": eq(token_hash.as_str()),
            "revokedAt": { "isNull": true },
        }));
        let matching = table
            .find_many(
                Some(&match_filter),
                &FindOptions {
                    limit: Some(20),
                    skip_count: true,
                    ..FindOptions::default()
                },
            )
            .await?
            .rows;
        let mut own_existing: Option<Values> = None;
        for row in matching {
            if same_id(&string(&row, "principal")) == same_id(&recipient.id)
                && own_existing.is_none()
            {
                own_existing = Some(row);
            } else {
                table
                    .update_one(
                        &key(&string(&row, "id")),
                        &obj(json!({ "revokedAt": at, "revokedReason": "reassigned" })),
                        &none(),
                    )
                    .await?;
            }
        }
        if let Some(existing) = own_existing {
            let existing_id = string(&existing, "id");
            let mut upd = obj(json!({
                "platform": platform.as_str(),
                "deviceToken": token,
                "lastSeenAt": at,
                "failedDeliveries": 0,
            }));
            if let Some(att) = input.key_attestation {
                upd.insert("keyAttestation".to_owned(), att);
            }
            if let Some(session) = input.session {
                upd.insert("session".to_owned(), json!(session));
            }
            let updated = table.update_one(&key(&existing_id), &upd, &none()).await?;
            return Ok(PushDeviceRegistration {
                id: string(&updated, "id"),
                platform: string(&updated, "platform"),
                wake_capability: None,
                last_seen_at: text(&updated, "lastSeenAt").unwrap_or(&at_str).to_owned(),
                created_at: text(&updated, "createdAt").unwrap_or(&at_str).to_owned(),
            });
        }

        // 3. Register a new device with a fresh opaque wake capability returned once.
        let wake_cap = random_wake_capability();
        let created = table
            .create_one(&obj(json!({
                "principal": recipient.id,
                "platform": platform.as_str(),
                "deviceToken": token,
                "deviceTokenHash": token_hash,
                "wakeCapabilityHash": sha256_hex(&wake_cap),
                "keyAttestation": input.key_attestation.unwrap_or(Value::Null),
                "session": input.session.map(Value::String).unwrap_or(Value::Null),
                "lastSeenAt": at,
                "failedDeliveries": 0,
                "createdAt": at,
            })))
            .await?;
        let created_id = string(&created, "id");

        // 4. Enforce per-principal active device cap by LRU-evicting oldest unseen devices.
        let cap = self.inner.push_device_cap;
        let active_filter = obj(json!({
            "principal": eq(recipient.id.as_str()),
            "revokedAt": { "isNull": true },
        }));
        let active = table
            .find_many(
                Some(&active_filter),
                &FindOptions {
                    limit: Some(u32::try_from(cap + 50).unwrap_or(200)),
                    skip_count: true,
                    order_by: vec![OrderBy::desc("lastSeenAt"), OrderBy::desc("createdAt")],
                    ..FindOptions::default()
                },
            )
            .await?
            .rows;
        if active.len() > cap {
            for excess in &active[cap..] {
                let excess_id = string(excess, "id");
                if same_id(&excess_id) == same_id(&created_id) {
                    continue;
                }
                table
                    .update_one(
                        &key(&excess_id),
                        &obj(json!({ "revokedAt": at, "revokedReason": "evicted" })),
                        &none(),
                    )
                    .await?;
            }
        }
        Ok(PushDeviceRegistration {
            id: created_id,
            platform: string(&created, "platform"),
            wake_capability: Some(wake_cap),
            last_seen_at: text(&created, "lastSeenAt").unwrap_or(&at_str).to_owned(),
            created_at: text(&created, "createdAt").unwrap_or(&at_str).to_owned(),
        })
    }

    /// Revokes one push device owned by `recipient` (#932).
    pub async fn revoke_push_device(
        &self,
        recipient: &RecipientRef,
        id: &str,
        reason: Option<&str>,
    ) -> Result<(), NotifierError> {
        let devices_table = self.push_devices_table()?.to_owned();
        let client = self.store().client().await?;
        let repos = self.sys(client.db())?;
        let table = repos.table(&devices_table)?;
        let filter = obj(json!({ "id": eq(id) }));
        let Some(device) = table
            .find_one(Some(&filter), &FindOptions::default())
            .await?
        else {
            return Err(refused("no such push device of the caller"));
        };
        if same_id(&string(&device, "principal")) != same_id(&recipient.id) {
            return Err(refused("no such push device of the caller"));
        }
        if device.get("revokedAt").is_none_or(Value::is_null) {
            table
                .update_one(
                    &key(&string(&device, "id")),
                    &obj(json!({
                        "revokedAt": at_text(self.now()),
                        "revokedReason": reason.unwrap_or("user"),
                    })),
                    &none(),
                )
                .await?;
        }
        Ok(())
    }

    /// Revokes all active push devices bound to `session_id` (#932).
    pub async fn revoke_session_push_devices(
        &self,
        session_id: &str,
    ) -> Result<usize, NotifierError> {
        let Some(devices_table) = self.inner.parts.push_devices.as_deref() else {
            return Ok(0);
        };
        if session_id.is_empty() {
            return Ok(0);
        }
        let client = self.store().client().await?;
        let repos = self.sys(client.db())?;
        let table = repos.table(devices_table)?;
        let filter = obj(json!({
            "session": eq(session_id),
            "revokedAt": { "isNull": true },
        }));
        let active = table
            .find_many(
                Some(&filter),
                &FindOptions {
                    limit: Some(1000),
                    skip_count: true,
                    ..FindOptions::default()
                },
            )
            .await?
            .rows;
        let at = at_text(self.now());
        for row in &active {
            table
                .update_one(
                    &key(&string(row, "id")),
                    &obj(json!({ "revokedAt": at, "revokedReason": "signout" })),
                    &none(),
                )
                .await?;
        }
        Ok(active.len())
    }

    /// Revokes all active push devices of `principal_id`, keeping those bound
    /// to `keep_session_id` when provided (#932).
    pub async fn revoke_principal_push_devices(
        &self,
        principal_id: &str,
        keep_session_id: Option<&str>,
    ) -> Result<usize, NotifierError> {
        let Some(devices_table) = self.inner.parts.push_devices.as_deref() else {
            return Ok(0);
        };
        if principal_id.is_empty() {
            return Ok(0);
        }
        let client = self.store().client().await?;
        let repos = self.sys(client.db())?;
        let table = repos.table(devices_table)?;
        let filter = obj(json!({
            "principal": eq(principal_id),
            "revokedAt": { "isNull": true },
        }));
        let active = table
            .find_many(
                Some(&filter),
                &FindOptions {
                    limit: Some(1000),
                    skip_count: true,
                    ..FindOptions::default()
                },
            )
            .await?
            .rows;
        let at = at_text(self.now());
        let mut revoked = 0usize;
        for row in &active {
            if let Some(keep) = keep_session_id {
                if !keep.is_empty() && text(row, "session") == Some(keep) {
                    continue;
                }
            }
            table
                .update_one(
                    &key(&string(row, "id")),
                    &obj(json!({ "revokedAt": at, "revokedReason": "signout" })),
                    &none(),
                )
                .await?;
            revoked += 1;
        }
        Ok(revoked)
    }

    /// Cursor-based inbox pull invoked by a woken client (#932), re-verifying
    /// each notice's underlying record visibility as the authenticated caller
    /// (`@audience`, `@team`, `@accessGrants`) at read time.
    pub async fn pull_inbox_since(
        &self,
        recipient: &RecipientRef,
        options: PullInboxSinceOptions,
    ) -> Result<PullInboxSinceResult, NotifierError> {
        let cursor_ref: i64 = match options.cursor.as_deref().map(str::trim) {
            None | Some("") => 0,
            Some(raw) => raw.parse::<i64>().ok().filter(|n| *n >= 0).ok_or_else(|| {
                refused(format!(
                    "cursor must be a non-negative integer; got {raw:?}"
                ))
            })?,
        };
        let limit = options.limit.unwrap_or(50).clamp(1, 200) as usize;
        let principal = match options.principal {
            Some(p) => p,
            None => self.reader_of(recipient).await?,
        };
        let mut notices = Vec::new();
        let mut last_ref = cursor_ref;
        let mut has_more = false;
        let batch_size = (limit * 2).clamp(50, 200);
        let client = self.store().client().await?;
        while notices.len() < limit {
            let filter = obj(json!({
                "recipient": eq(recipient.id.as_str()),
                "reference": { "gt": last_ref },
            }));
            let batch = self
                .sys(client.db())?
                .table(&self.inner.parts.inbox)?
                .find_many(
                    Some(&filter),
                    &ordered(
                        u32::try_from(batch_size).unwrap_or(200),
                        OrderBy::asc("reference"),
                    ),
                )
                .await?
                .rows;
            if batch.is_empty() {
                break;
            }
            let batch_len = batch.len();
            for candidate in batch {
                let ref_num = number(&candidate, "reference");
                if let (Some(table), Some(subject)) = (
                    text(&candidate, "subjectTable"),
                    text(&candidate, "subjectKey"),
                ) {
                    if !self
                        .reads_as(client.db(), &principal, Some(table), Some(subject))
                        .await?
                    {
                        last_ref = ref_num;
                        continue;
                    }
                }
                if notices.len() >= limit {
                    has_more = true;
                    break;
                }
                notices.push(candidate);
                last_ref = ref_num;
            }
            if has_more || batch_len < batch_size {
                break;
            }
        }
        Ok(PullInboxSinceResult {
            notices,
            cursor: last_ref.to_string(),
            has_more,
        })
    }

    pub(super) async fn reads_as<C: PgClient>(
        &self,
        client: super::super::store::Db<'_, C>,
        principal: &Principal,
        table: Option<&str>,
        key_val: Option<&str>,
    ) -> Result<bool, NotifierError> {
        let (Some(table), Some(key_val)) = (table, key_val) else {
            return Ok(true);
        };
        let Some(def) = self.definition_of(Some(table)) else {
            return Ok(false);
        };
        let repositories = self.as_reader(client, principal)?;
        let mut filter = Values::new();
        filter.insert(def.key.clone(), eq(key_val));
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
}
