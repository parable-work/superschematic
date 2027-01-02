#![cfg(all(feature = "sqlite", feature = "server", feature = "identity"))]

use std::collections::BTreeMap;
use std::path::PathBuf;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, SystemTime};

use async_trait::async_trait;
use axum::body::Body;
use axum::http::request::Parts;
use axum::http::{Request, StatusCode};
use serde_json::{json, Map, Value};
use tower::ServiceExt as _;

use superschematic_http_runtime::identity::PushDeviceRevoker;
use superschematic_http_runtime::orm::notify::{
    NoticeWork, Notifier, NotifierError, NotifierRoutes, PullInboxSinceOptions, RaiseInput,
    RecipientRef, RegisterPushDevice, SendDirect,
};
use superschematic_http_runtime::orm::store::Store;
use superschematic_http_runtime::orm::{sqlite, Definition, Error};
use superschematic_http_runtime::providers::{
    providers_from, ChannelAdapter, ChannelDeliveryMode, ChannelHealth, ConfigValue, DeliveryState,
    OutboundMessage, OutboundWake, ProviderDefinition, ProviderInstance, Providers,
    ProvidersOptions, PushPlatform, RuntimeInterface, SendResult, WakePriority, WakeSendResult,
};
use superschematic_http_runtime::queue::QueueDefinition;
use superschematic_http_runtime::{ApiError, Authenticator, BoxError, Principal, PrincipalKind};

struct StaticAuth(Principal);

#[async_trait]
impl Authenticator for StaticAuth {
    async fn authenticate(&self, _parts: &Parts) -> Result<Option<Principal>, ApiError> {
        Ok(Some(self.0.clone()))
    }
}

struct TempFile(PathBuf);
impl Drop for TempFile {
    fn drop(&mut self) {
        let _ = std::fs::remove_file(&self.0);
        let _ = std::fs::remove_file(format!("{}-wal", self.0.display()));
        let _ = std::fs::remove_file(format!("{}-shm", self.0.display()));
    }
}

fn obj(value: Value) -> Map<String, Value> {
    match value {
        Value::Object(map) => map,
        _ => panic!("expected JSON object"),
    }
}

const SQLITE_WAKE_DDL: &str = "
    CREATE TABLE account (id TEXT PRIMARY KEY);
    CREATE TABLE ticket (
        id TEXT PRIMARY KEY,
        title TEXT NOT NULL,
        assignee_id TEXT,
        effective_audience TEXT NOT NULL DEFAULT '[]',
        effective_agents TEXT NOT NULL DEFAULT 'followRole'
    );
    CREATE TABLE notice (
        id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
        recipient TEXT NOT NULL,
        recipient_kind TEXT NOT NULL DEFAULT 'user',
        reference INTEGER NOT NULL,
        event_id TEXT NOT NULL,
        event_kind TEXT NOT NULL,
        urgency TEXT NOT NULL,
        subject_table TEXT,
        subject_key TEXT,
        title TEXT NOT NULL,
        payload TEXT,
        route TEXT,
        state TEXT NOT NULL DEFAULT 'unread',
        escalation INTEGER NOT NULL DEFAULT 0,
        read_at TEXT,
        acknowledged_at TEXT,
        acknowledged_via TEXT,
        digested_at TEXT,
        created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
    );
    CREATE TABLE delivery (
        id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
        purpose TEXT NOT NULL DEFAULT 'notice',
        notice TEXT,
        recipient TEXT,
        channel_kind TEXT NOT NULL,
        slot TEXT,
        address TEXT,
        attempt INTEGER NOT NULL DEFAULT 1,
        state TEXT NOT NULL,
        provider_message_id TEXT,
        detail TEXT,
        due_at TEXT,
        sent_at TEXT,
        delivered_at TEXT,
        read_at TEXT,
        acknowledged_at TEXT,
        failed_at TEXT,
        ended_at TEXT
    );
    CREATE TABLE notice_route (
        id TEXT PRIMARY KEY,
        name TEXT NOT NULL,
        event_kind TEXT NOT NULL,
        subject_table TEXT,
        filter TEXT,
        recipients TEXT NOT NULL,
        urgency TEXT,
        escalation TEXT,
        enabled INTEGER NOT NULL DEFAULT 1
    );
    CREATE TABLE notice_preference (
        id TEXT PRIMARY KEY,
        principal TEXT NOT NULL,
        principal_kind TEXT NOT NULL DEFAULT 'user',
        event_kind TEXT NOT NULL DEFAULT '*',
        urgency TEXT NOT NULL DEFAULT 'normal',
        channels TEXT NOT NULL,
        quiet_start TEXT,
        quiet_end TEXT,
        time_zone TEXT,
        digest_at TEXT
    );
    CREATE TABLE channel_identity (
        id TEXT PRIMARY KEY,
        principal TEXT NOT NULL,
        principal_kind TEXT NOT NULL DEFAULT 'user',
        kind TEXT NOT NULL,
        address TEXT NOT NULL,
        trust TEXT NOT NULL DEFAULT 'verified',
        revoked_at TEXT,
        opted_out_at TEXT
    );
    CREATE TABLE channel_trust (
        id TEXT PRIMARY KEY,
        channel_kind TEXT NOT NULL,
        trust TEXT NOT NULL
    );
    CREATE TABLE push_device (
        id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
        principal TEXT NOT NULL,
        platform TEXT NOT NULL,
        device_token TEXT,
        device_token_hash TEXT NOT NULL,
        wake_capability_hash TEXT NOT NULL,
        key_attestation TEXT,
        session TEXT,
        last_seen_at TEXT NOT NULL,
        failed_deliveries INTEGER NOT NULL DEFAULT 0,
        revoked_at TEXT,
        revoked_reason TEXT,
        created_at TEXT NOT NULL
    );
    CREATE TABLE notice_work_queue (
        id INTEGER PRIMARY KEY AUTOINCREMENT,
        step TEXT NOT NULL,
        event TEXT,
        delivery TEXT,
        notice TEXT,
        recipient TEXT,
        subscription TEXT,
        due_at TEXT,
        state TEXT NOT NULL DEFAULT 'ready'
    );
";

const SQLITE_WAKE_DEF: &str = r#"{
  "dialect": "sqlite",
  "clauses": {
    "eq": "%s = ?%d", "ne": "%s IS DISTINCT FROM ?%d", "gt": "%s > ?%d", "gte": "%s >= ?%d",
    "lt": "%s < ?%d", "lte": "%s <= ?%d", "ilike": "%s LIKE ?%d ESCAPE '\\'", "in": "%s IN (%s)",
    "noneOf": "(%s IN (%s)) IS NOT TRUE", "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
    "search": "%s LIKE ?%d ESCAPE '\\'", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
    "set": "%s = ?%d", "setNull": "%s = NULL", "pageKey": "page_key.%s", "placeholder": "?%d",
    "default": "", "or": " OR ", "group": "(%s)", "where": " WHERE ", "and": " AND ",
    "orderBy": " ORDER BY ", "orderTerm": "%s %s", "limit": " LIMIT %d", "offset": " OFFSET %d",
    "changed": "(%s) IS DISTINCT FROM (%s)", "never": "FALSE", "null": "NULL"
  },
  "defaultLimit": 100,
  "tables": [
    {
      "name": "Account",
      "table": "account",
      "key": "id",
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "account.id", "key": true, "required": true, "filter": ["eq"]}
      ],
      "statements": {
        "columns": "\"id\"",
        "qualifiedColumns": "account.id",
        "getOne": "SELECT \"id\" FROM account WHERE id = ?1",
        "findOne": "SELECT %s FROM account%s%s LIMIT 1",
        "findMany": "SELECT %s FROM account%s%s%s",
        "count": "SELECT COUNT(*) FROM account%s",
        "insert": "INSERT INTO account (%s) VALUES (%s) RETURNING %s",
        "update": "UPDATE account SET %s WHERE id = ?%d",
        "returning": " RETURNING \"id\"",
        "updateMany": "UPDATE account SET %s%s",
        "updatedAt": "",
        "updatedBy": "",
        "delete": "DELETE FROM account WHERE id = ?1"
      }
    },
    {
      "name": "Ticket",
      "table": "ticket",
      "key": "id",
      "audience": {"effective": "effective_audience", "agents": "effective_agents"},
      "events": [
        {"kind": "ticket.assigned", "urgency": "normal", "title": "title"},
        {"kind": "ticket.urgent", "urgency": "urgent", "title": "title"}
      ],
      "relations": [
        {"field": "assignee", "target": "Account", "probe": ""}
      ],
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "ticket.id", "key": true, "required": true, "filter": ["eq"]},
        {"name": "title", "column": "title", "field": "title", "qualified": "ticket.title", "required": true, "filter": ["eq"]},
        {"name": "assigneeId", "column": "assignee_id", "field": "assignee", "qualified": "ticket.assignee_id", "relation": "Account", "filter": ["eq", "isNull"]},
        {"name": "effectiveAudience", "column": "effective_audience", "field": "effectiveAudience", "qualified": "ticket.effective_audience", "json": true},
        {"name": "effectiveAgents", "column": "effective_agents", "field": "effectiveAgents", "qualified": "ticket.effective_agents"}
      ],
      "statements": {
        "columns": "\"id\", \"title\", \"assignee_id\", \"effective_audience\", \"effective_agents\"",
        "qualifiedColumns": "ticket.id, ticket.title, ticket.assignee_id, ticket.effective_audience, ticket.effective_agents",
        "getOne": "SELECT \"id\", \"title\", \"assignee_id\", \"effective_audience\", \"effective_agents\" FROM ticket WHERE id = ?1",
        "findOne": "SELECT %s FROM ticket%s%s LIMIT 1",
        "findMany": "SELECT %s FROM ticket%s%s%s",
        "count": "SELECT COUNT(*) FROM ticket%s",
        "insert": "INSERT INTO ticket (%s) VALUES (%s) RETURNING %s",
        "update": "UPDATE ticket SET %s WHERE id = ?%d",
        "returning": " RETURNING \"id\", \"title\", \"assignee_id\", \"effective_audience\", \"effective_agents\"",
        "updateMany": "UPDATE ticket SET %s%s",
        "updatedAt": "",
        "updatedBy": "",
        "delete": "DELETE FROM ticket WHERE id = ?1"
      }
    },
    {
      "name": "Notice",
      "table": "notice",
      "key": "id",
      "notifier": "inbox",
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "notice.id", "key": true, "auto": true, "required": true, "filter": ["eq", "in"]},
        {"name": "recipient", "column": "recipient", "field": "recipient", "qualified": "notice.recipient", "required": true, "filter": ["eq"]},
        {"name": "recipientKind", "column": "recipient_kind", "field": "recipientKind", "qualified": "notice.recipient_kind", "filter": ["eq"]},
        {"name": "reference", "column": "reference", "field": "reference", "qualified": "notice.reference", "required": true, "filter": ["eq", "gt"], "sort": true},
        {"name": "eventId", "column": "event_id", "field": "eventId", "qualified": "notice.event_id", "required": true, "filter": ["eq"]},
        {"name": "eventKind", "column": "event_kind", "field": "eventKind", "qualified": "notice.event_kind", "required": true, "filter": ["eq"]},
        {"name": "urgency", "column": "urgency", "field": "urgency", "qualified": "notice.urgency", "required": true, "filter": ["eq"]},
        {"name": "subjectTable", "column": "subject_table", "field": "subjectTable", "qualified": "notice.subject_table", "filter": ["eq"]},
        {"name": "subjectKey", "column": "subject_key", "field": "subjectKey", "qualified": "notice.subject_key", "filter": ["eq"]},
        {"name": "title", "column": "title", "field": "title", "qualified": "notice.title", "required": true},
        {"name": "payload", "column": "payload", "field": "payload", "qualified": "notice.payload", "json": true},
        {"name": "route", "column": "route", "field": "route", "qualified": "notice.route", "filter": ["eq"]},
        {"name": "state", "column": "state", "field": "state", "qualified": "notice.state", "required": true, "filter": ["eq", "in"]},
        {"name": "escalation", "column": "escalation", "field": "escalation", "qualified": "notice.escalation"},
        {"name": "readAt", "column": "read_at", "field": "readAt", "qualified": "notice.read_at", "timestamp": true},
        {"name": "acknowledgedAt", "column": "acknowledged_at", "field": "acknowledgedAt", "qualified": "notice.acknowledged_at", "timestamp": true},
        {"name": "acknowledgedVia", "column": "acknowledged_via", "field": "acknowledgedVia", "qualified": "notice.acknowledged_via"},
        {"name": "digestedAt", "column": "digested_at", "field": "digestedAt", "qualified": "notice.digested_at", "timestamp": true, "filter": ["isNull"]},
        {"name": "createdAt", "column": "created_at", "field": "createdAt", "qualified": "notice.created_at", "timestamp": true, "sort": true}
      ],
      "statements": {
        "columns": "\"id\", \"recipient\", \"recipient_kind\", \"reference\", \"event_id\", \"event_kind\", \"urgency\", \"subject_table\", \"subject_key\", \"title\", \"payload\", \"route\", \"state\", \"escalation\", \"read_at\", \"acknowledged_at\", \"acknowledged_via\", \"digested_at\", \"created_at\"",
        "qualifiedColumns": "notice.id, notice.recipient, notice.recipient_kind, notice.reference, notice.event_id, notice.event_kind, notice.urgency, notice.subject_table, notice.subject_key, notice.title, notice.payload, notice.route, notice.state, notice.escalation, notice.read_at, notice.acknowledged_at, notice.acknowledged_via, notice.digested_at, notice.created_at",
        "getOne": "SELECT \"id\", \"recipient\", \"recipient_kind\", \"reference\", \"event_id\", \"event_kind\", \"urgency\", \"subject_table\", \"subject_key\", \"title\", \"payload\", \"route\", \"state\", \"escalation\", \"read_at\", \"acknowledged_at\", \"acknowledged_via\", \"digested_at\", \"created_at\" FROM notice WHERE id = ?1",
        "findOne": "SELECT %s FROM notice%s%s LIMIT 1",
        "findMany": "SELECT %s FROM notice%s%s%s",
        "count": "SELECT COUNT(*) FROM notice%s",
        "insert": "INSERT INTO notice (%s) VALUES (%s) RETURNING %s",
        "update": "UPDATE notice SET %s WHERE id = ?%d",
        "returning": " RETURNING \"id\", \"recipient\", \"recipient_kind\", \"reference\", \"event_id\", \"event_kind\", \"urgency\", \"subject_table\", \"subject_key\", \"title\", \"payload\", \"route\", \"state\", \"escalation\", \"read_at\", \"acknowledged_at\", \"acknowledged_via\", \"digested_at\", \"created_at\"",
        "updateMany": "UPDATE notice SET %s%s",
        "updatedAt": "",
        "updatedBy": "",
        "delete": "DELETE FROM notice WHERE id = ?1"
      }
    },
    {
      "name": "Delivery",
      "table": "delivery",
      "key": "id",
      "notifier": "deliveries",
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "delivery.id", "key": true, "auto": true, "required": true, "filter": ["eq", "in"]},
        {"name": "purpose", "column": "purpose", "field": "purpose", "qualified": "delivery.purpose", "filter": ["eq"]},
        {"name": "notice", "column": "notice", "field": "notice", "qualified": "delivery.notice", "filter": ["eq"]},
        {"name": "recipient", "column": "recipient", "field": "recipient", "qualified": "delivery.recipient", "filter": ["eq"]},
        {"name": "channelKind", "column": "channel_kind", "field": "channelKind", "qualified": "delivery.channel_kind", "required": true, "filter": ["eq"]},
        {"name": "slot", "column": "slot", "field": "slot", "qualified": "delivery.slot"},
        {"name": "address", "column": "address", "field": "address", "qualified": "delivery.address"},
        {"name": "attempt", "column": "attempt", "field": "attempt", "qualified": "delivery.attempt"},
        {"name": "state", "column": "state", "field": "state", "qualified": "delivery.state", "required": true, "filter": ["eq", "in"]},
        {"name": "providerMessageId", "column": "provider_message_id", "field": "providerMessageId", "qualified": "delivery.provider_message_id"},
        {"name": "detail", "column": "detail", "field": "detail", "qualified": "delivery.detail"},
        {"name": "dueAt", "column": "due_at", "field": "dueAt", "qualified": "delivery.due_at", "timestamp": true},
        {"name": "sentAt", "column": "sent_at", "field": "sentAt", "qualified": "delivery.sent_at", "timestamp": true},
        {"name": "deliveredAt", "column": "delivered_at", "field": "deliveredAt", "qualified": "delivery.delivered_at", "timestamp": true},
        {"name": "readAt", "column": "read_at", "field": "readAt", "qualified": "delivery.read_at", "timestamp": true},
        {"name": "acknowledgedAt", "column": "acknowledged_at", "field": "acknowledgedAt", "qualified": "delivery.acknowledged_at", "timestamp": true},
        {"name": "failedAt", "column": "failed_at", "field": "failedAt", "qualified": "delivery.failed_at", "timestamp": true},
        {"name": "endedAt", "column": "ended_at", "field": "endedAt", "qualified": "delivery.ended_at", "timestamp": true}
      ],
      "statements": {
        "columns": "\"id\", \"purpose\", \"notice\", \"recipient\", \"channel_kind\", \"slot\", \"address\", \"attempt\", \"state\", \"provider_message_id\", \"detail\", \"due_at\", \"sent_at\", \"delivered_at\", \"read_at\", \"acknowledged_at\", \"failed_at\", \"ended_at\"",
        "qualifiedColumns": "delivery.id, delivery.purpose, delivery.notice, delivery.recipient, delivery.channel_kind, delivery.slot, delivery.address, delivery.attempt, delivery.state, delivery.provider_message_id, delivery.detail, delivery.due_at, delivery.sent_at, delivery.delivered_at, delivery.read_at, delivery.acknowledged_at, delivery.failed_at, delivery.ended_at",
        "getOne": "SELECT \"id\", \"purpose\", \"notice\", \"recipient\", \"channel_kind\", \"slot\", \"address\", \"attempt\", \"state\", \"provider_message_id\", \"detail\", \"due_at\", \"sent_at\", \"delivered_at\", \"read_at\", \"acknowledged_at\", \"failed_at\", \"ended_at\" FROM delivery WHERE id = ?1",
        "findOne": "SELECT %s FROM delivery%s%s LIMIT 1",
        "findMany": "SELECT %s FROM delivery%s%s%s",
        "count": "SELECT COUNT(*) FROM delivery%s",
        "insert": "INSERT INTO delivery (%s) VALUES (%s) RETURNING %s",
        "update": "UPDATE delivery SET %s WHERE id = ?%d",
        "returning": " RETURNING \"id\", \"purpose\", \"notice\", \"recipient\", \"channel_kind\", \"slot\", \"address\", \"attempt\", \"state\", \"provider_message_id\", \"detail\", \"due_at\", \"sent_at\", \"delivered_at\", \"read_at\", \"acknowledged_at\", \"failed_at\", \"ended_at\"",
        "updateMany": "UPDATE delivery SET %s%s",
        "updatedAt": "",
        "updatedBy": "",
        "delete": "DELETE FROM delivery WHERE id = ?1"
      }
    },
    {
      "name": "NoticeRoute",
      "table": "notice_route",
      "key": "id",
      "notifier": "routes",
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "notice_route.id", "key": true, "required": true, "filter": ["eq"]},
        {"name": "name", "column": "name", "field": "name", "qualified": "notice_route.name", "required": true, "filter": ["eq"]},
        {"name": "eventKind", "column": "event_kind", "field": "eventKind", "qualified": "notice_route.event_kind", "required": true, "filter": ["eq", "in"]},
        {"name": "subjectTable", "column": "subject_table", "field": "subjectTable", "qualified": "notice_route.subject_table", "filter": ["eq"]},
        {"name": "filter", "column": "filter", "field": "filter", "qualified": "notice_route.filter", "json": true},
        {"name": "recipients", "column": "recipients", "field": "recipients", "qualified": "notice_route.recipients", "json": true, "required": true},
        {"name": "urgency", "column": "urgency", "field": "urgency", "qualified": "notice_route.urgency", "filter": ["eq"]},
        {"name": "escalation", "column": "escalation", "field": "escalation", "qualified": "notice_route.escalation", "json": true},
        {"name": "enabled", "column": "enabled", "field": "enabled", "qualified": "notice_route.enabled", "boolean": true, "required": true, "filter": ["eq"]}
      ],
      "statements": {
        "columns": "\"id\", \"name\", \"event_kind\", \"subject_table\", \"filter\", \"recipients\", \"urgency\", \"escalation\", \"enabled\"",
        "qualifiedColumns": "notice_route.id, notice_route.name, notice_route.event_kind, notice_route.subject_table, notice_route.filter, notice_route.recipients, notice_route.urgency, notice_route.escalation, notice_route.enabled",
        "getOne": "SELECT \"id\", \"name\", \"event_kind\", \"subject_table\", \"filter\", \"recipients\", \"urgency\", \"escalation\", \"enabled\" FROM notice_route WHERE id = ?1",
        "findOne": "SELECT %s FROM notice_route%s%s LIMIT 1",
        "findMany": "SELECT %s FROM notice_route%s%s%s",
        "count": "SELECT COUNT(*) FROM notice_route%s",
        "insert": "INSERT INTO notice_route (%s) VALUES (%s) RETURNING %s",
        "update": "UPDATE notice_route SET %s WHERE id = ?%d",
        "returning": " RETURNING \"id\", \"name\", \"event_kind\", \"subject_table\", \"filter\", \"recipients\", \"urgency\", \"escalation\", \"enabled\"",
        "updateMany": "UPDATE notice_route SET %s%s",
        "updatedAt": "",
        "updatedBy": "",
        "delete": "DELETE FROM notice_route WHERE id = ?1"
      }
    },
    {
      "name": "NoticePreference",
      "table": "notice_preference",
      "key": "id",
      "notifier": "preferences",
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "notice_preference.id", "key": true, "required": true, "filter": ["eq"]},
        {"name": "principal", "column": "principal", "field": "principal", "qualified": "notice_preference.principal", "required": true, "filter": ["eq", "isNull"]},
        {"name": "principalKind", "column": "principal_kind", "field": "principalKind", "qualified": "notice_preference.principal_kind", "filter": ["eq", "isNull"]},
        {"name": "eventKind", "column": "event_kind", "field": "eventKind", "qualified": "notice_preference.event_kind", "filter": ["eq", "in", "isNull"]},
        {"name": "urgency", "column": "urgency", "field": "urgency", "qualified": "notice_preference.urgency", "filter": ["eq", "in", "isNull"]},
        {"name": "channels", "column": "channels", "field": "channels", "qualified": "notice_preference.channels", "json": true, "required": true},
        {"name": "quietStart", "column": "quiet_start", "field": "quietStart", "qualified": "notice_preference.quiet_start"},
        {"name": "quietEnd", "column": "quiet_end", "field": "quietEnd", "qualified": "notice_preference.quiet_end"},
        {"name": "timeZone", "column": "time_zone", "field": "timeZone", "qualified": "notice_preference.time_zone"},
        {"name": "digestAt", "column": "digest_at", "field": "digestAt", "qualified": "notice_preference.digest_at"}
      ],
      "statements": {
        "columns": "\"id\", \"principal\", \"principal_kind\", \"event_kind\", \"urgency\", \"channels\", \"quiet_start\", \"quiet_end\", \"time_zone\", \"digest_at\"",
        "qualifiedColumns": "notice_preference.id, notice_preference.principal, notice_preference.principal_kind, notice_preference.event_kind, notice_preference.urgency, notice_preference.channels, notice_preference.quiet_start, notice_preference.quiet_end, notice_preference.time_zone, notice_preference.digest_at",
        "getOne": "SELECT \"id\", \"principal\", \"principal_kind\", \"event_kind\", \"urgency\", \"channels\", \"quiet_start\", \"quiet_end\", \"time_zone\", \"digest_at\" FROM notice_preference WHERE id = ?1",
        "findOne": "SELECT %s FROM notice_preference%s%s LIMIT 1",
        "findMany": "SELECT %s FROM notice_preference%s%s%s",
        "count": "SELECT COUNT(*) FROM notice_preference%s",
        "insert": "INSERT INTO notice_preference (%s) VALUES (%s) RETURNING %s",
        "update": "UPDATE notice_preference SET %s WHERE id = ?%d",
        "returning": " RETURNING \"id\", \"principal\", \"principal_kind\", \"event_kind\", \"urgency\", \"channels\", \"quiet_start\", \"quiet_end\", \"time_zone\", \"digest_at\"",
        "updateMany": "UPDATE notice_preference SET %s%s",
        "updatedAt": "",
        "updatedBy": "",
        "delete": "DELETE FROM notice_preference WHERE id = ?1"
      }
    },
    {
      "name": "ChannelIdentity",
      "table": "channel_identity",
      "key": "id",
      "notifier": "channelIdentities",
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "channel_identity.id", "key": true, "required": true, "filter": ["eq"]},
        {"name": "principal", "column": "principal", "field": "principal", "qualified": "channel_identity.principal", "required": true, "filter": ["eq"]},
        {"name": "principalKind", "column": "principal_kind", "field": "principalKind", "qualified": "channel_identity.principal_kind", "filter": ["eq"]},
        {"name": "kind", "column": "kind", "field": "kind", "qualified": "channel_identity.kind", "required": true, "filter": ["eq"]},
        {"name": "address", "column": "address", "field": "address", "qualified": "channel_identity.address", "required": true, "filter": ["eq"]},
        {"name": "trust", "column": "trust", "field": "trust", "qualified": "channel_identity.trust", "required": true, "filter": ["eq", "in"]},
        {"name": "revokedAt", "column": "revoked_at", "field": "revokedAt", "qualified": "channel_identity.revoked_at", "timestamp": true, "filter": ["isNull"]},
        {"name": "optedOutAt", "column": "opted_out_at", "field": "optedOutAt", "qualified": "channel_identity.opted_out_at", "timestamp": true, "filter": ["isNull"]}
      ],
      "statements": {
        "columns": "\"id\", \"principal\", \"principal_kind\", \"kind\", \"address\", \"trust\", \"revoked_at\", \"opted_out_at\"",
        "qualifiedColumns": "channel_identity.id, channel_identity.principal, channel_identity.principal_kind, channel_identity.kind, channel_identity.address, channel_identity.trust, channel_identity.revoked_at, channel_identity.opted_out_at",
        "getOne": "SELECT \"id\", \"principal\", \"principal_kind\", \"kind\", \"address\", \"trust\", \"revoked_at\", \"opted_out_at\" FROM channel_identity WHERE id = ?1",
        "findOne": "SELECT %s FROM channel_identity%s%s LIMIT 1",
        "findMany": "SELECT %s FROM channel_identity%s%s%s",
        "count": "SELECT COUNT(*) FROM channel_identity%s",
        "insert": "INSERT INTO channel_identity (%s) VALUES (%s) RETURNING %s",
        "update": "UPDATE channel_identity SET %s WHERE id = ?%d",
        "returning": " RETURNING \"id\", \"principal\", \"principal_kind\", \"kind\", \"address\", \"trust\", \"revoked_at\", \"opted_out_at\"",
        "updateMany": "UPDATE channel_identity SET %s%s",
        "updatedAt": "",
        "updatedBy": "",
        "delete": "DELETE FROM channel_identity WHERE id = ?1"
      }
    },
    {
      "name": "ChannelTrust",
      "table": "channel_trust",
      "key": "id",
      "notifier": "channelTrust",
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "channel_trust.id", "key": true, "required": true, "filter": ["eq"]},
        {"name": "channelKind", "column": "channel_kind", "field": "channelKind", "qualified": "channel_trust.channel_kind", "required": true, "filter": ["eq"]},
        {"name": "trust", "column": "trust", "field": "trust", "qualified": "channel_trust.trust", "required": true}
      ],
      "statements": {
        "columns": "\"id\", \"channel_kind\", \"trust\"",
        "qualifiedColumns": "channel_trust.id, channel_trust.channel_kind, channel_trust.trust",
        "getOne": "SELECT \"id\", \"channel_kind\", \"trust\" FROM channel_trust WHERE id = ?1",
        "findOne": "SELECT %s FROM channel_trust%s%s LIMIT 1",
        "findMany": "SELECT %s FROM channel_trust%s%s%s",
        "count": "SELECT COUNT(*) FROM channel_trust%s",
        "insert": "INSERT INTO channel_trust (%s) VALUES (%s) RETURNING %s",
        "update": "UPDATE channel_trust SET %s WHERE id = ?%d",
        "returning": " RETURNING \"id\", \"channel_kind\", \"trust\"",
        "updateMany": "UPDATE channel_trust SET %s%s",
        "updatedAt": "",
        "updatedBy": "",
        "delete": "DELETE FROM channel_trust WHERE id = ?1"
      }
    },
    {
      "name": "PushDevice",
      "table": "push_device",
      "key": "id",
      "notifier": "pushDevices",
      "columns": [
        {"name": "id", "column": "id", "field": "id", "qualified": "push_device.id", "key": true, "auto": true, "required": true, "filter": ["eq", "in"]},
        {"name": "principal", "column": "principal", "field": "principal", "qualified": "push_device.principal", "required": true, "filter": ["eq"]},
        {"name": "platform", "column": "platform", "field": "platform", "qualified": "push_device.platform", "required": true, "filter": ["eq"]},
        {"name": "deviceToken", "column": "device_token", "field": "deviceToken", "qualified": "push_device.device_token"},
        {"name": "deviceTokenHash", "column": "device_token_hash", "field": "deviceTokenHash", "qualified": "push_device.device_token_hash", "required": true, "filter": ["eq"]},
        {"name": "wakeCapabilityHash", "column": "wake_capability_hash", "field": "wakeCapabilityHash", "qualified": "push_device.wake_capability_hash", "required": true, "filter": ["eq"]},
        {"name": "keyAttestation", "column": "key_attestation", "field": "keyAttestation", "qualified": "push_device.key_attestation", "json": true},
        {"name": "session", "column": "session", "field": "session", "qualified": "push_device.session", "filter": ["eq"]},
        {"name": "lastSeenAt", "column": "last_seen_at", "field": "lastSeenAt", "qualified": "push_device.last_seen_at", "timestamp": true, "required": true, "sort": true},
        {"name": "failedDeliveries", "column": "failed_deliveries", "field": "failedDeliveries", "qualified": "push_device.failed_deliveries"},
        {"name": "revokedAt", "column": "revoked_at", "field": "revokedAt", "qualified": "push_device.revoked_at", "timestamp": true, "filter": ["isNull"]},
        {"name": "revokedReason", "column": "revoked_reason", "field": "revokedReason", "qualified": "push_device.revoked_reason"},
        {"name": "createdAt", "column": "created_at", "field": "createdAt", "qualified": "push_device.created_at", "timestamp": true, "required": true, "sort": true}
      ],
      "statements": {
        "columns": "\"id\", \"principal\", \"platform\", \"device_token\", \"device_token_hash\", \"wake_capability_hash\", \"key_attestation\", \"session\", \"last_seen_at\", \"failed_deliveries\", \"revoked_at\", \"revoked_reason\", \"created_at\"",
        "qualifiedColumns": "push_device.id, push_device.principal, push_device.platform, push_device.device_token, push_device.device_token_hash, push_device.wake_capability_hash, push_device.key_attestation, push_device.session, push_device.last_seen_at, push_device.failed_deliveries, push_device.revoked_at, push_device.revoked_reason, push_device.created_at",
        "getOne": "SELECT \"id\", \"principal\", \"platform\", \"device_token\", \"device_token_hash\", \"wake_capability_hash\", \"key_attestation\", \"session\", \"last_seen_at\", \"failed_deliveries\", \"revoked_at\", \"revoked_reason\", \"created_at\" FROM push_device WHERE id = ?1",
        "findOne": "SELECT %s FROM push_device%s%s LIMIT 1",
        "findMany": "SELECT %s FROM push_device%s%s%s",
        "count": "SELECT COUNT(*) FROM push_device%s",
        "insert": "INSERT INTO push_device (%s) VALUES (%s) RETURNING %s",
        "update": "UPDATE push_device SET %s WHERE id = ?%d",
        "returning": " RETURNING \"id\", \"principal\", \"platform\", \"device_token\", \"device_token_hash\", \"wake_capability_hash\", \"key_attestation\", \"session\", \"last_seen_at\", \"failed_deliveries\", \"revoked_at\", \"revoked_reason\", \"created_at\"",
        "updateMany": "UPDATE push_device SET %s%s",
        "updatedAt": "",
        "updatedBy": "",
        "delete": "DELETE FROM push_device WHERE id = ?1"
      }
    }
  ]
}"#;

const TEST_DISPATCH_QUEUE: &str = r#"{
  "name": "NoticeWork",
  "database": "test",
  "table": "notice_work_queue",
  "retries": 5,
  "backoffSeconds": 30,
  "maxBackoffSeconds": 3600,
  "leaseSeconds": 60,
  "retainSeconds": 604800,
  "fields": [
    {"name": "step", "column": "step"},
    {"name": "event", "column": "event", "json": true},
    {"name": "delivery", "column": "delivery"},
    {"name": "notice", "column": "notice"},
    {"name": "recipient", "column": "recipient"},
    {"name": "subscription", "column": "subscription"}
  ],
  "statements": {
    "insert": "INSERT INTO notice_work_queue",
    "dueIn": "now()",
    "expire": "UPDATE notice_work_queue SET state = 'dead'",
    "claim": "SELECT 1",
    "complete": "UPDATE notice_work_queue SET state = 'done'",
    "fail": "UPDATE notice_work_queue SET state = 'ready'",
    "extend": "UPDATE notice_work_queue SET state = 'claimed'",
    "release": "UPDATE notice_work_queue SET state = 'ready'",
    "prune": "DELETE FROM notice_work_queue",
    "slot": "SELECT true",
    "nextDue": "SELECT NULL"
  },
  "sqliteStatements": {
    "insert": "INSERT INTO notice_work_queue",
    "dueIn": "strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '+' || ?1 || ' seconds')",
    "expire": "UPDATE notice_work_queue SET state = 'dead'",
    "claim": "SELECT 1",
    "complete": "UPDATE notice_work_queue SET state = 'done'",
    "fail": "UPDATE notice_work_queue SET state = 'ready'",
    "extend": "UPDATE notice_work_queue SET state = 'claimed'",
    "release": "UPDATE notice_work_queue SET state = 'ready'",
    "prune": "DELETE FROM notice_work_queue",
    "due": "SELECT 1"
  }
}"#;

fn wake_definition() -> Result<&'static Definition, Error> {
    static DEF: OnceLock<Definition> = OnceLock::new();
    Ok(DEF.get_or_init(|| Definition::parse(SQLITE_WAKE_DEF).expect("parse wake definition")))
}

fn open_sqlite_env() -> (TempFile, PathBuf, Store, QueueDefinition) {
    static SEQ: AtomicU64 = AtomicU64::new(0);
    let path = std::env::temp_dir().join(format!(
        "notify_wake_test_{}_{}.sqlite",
        std::process::id(),
        SEQ.fetch_add(1, Ordering::Relaxed)
    ));
    {
        let conn = sqlite::rusqlite::Connection::open(&path).expect("open sqlite");
        conn.execute_batch(SQLITE_WAKE_DDL).expect("apply ddl");
    }
    let db = Arc::new(sqlite::Database::open(&path).expect("open sqlite db"));
    let store = Store::Sqlite(sqlite::Tables::new(db, wake_definition));
    let dispatch = QueueDefinition::parse(TEST_DISPATCH_QUEUE).expect("dispatch queue");
    (TempFile(path.clone()), path, store, dispatch)
}

fn read_queued_work(path: &PathBuf) -> Vec<Value> {
    let conn = sqlite::rusqlite::Connection::open(path).expect("open sqlite");
    let mut stmt = conn
        .prepare("SELECT step, event, delivery, notice, recipient, subscription, due_at FROM notice_work_queue ORDER BY id ASC")
        .expect("prepare");
    let rows = stmt
        .query_map([], |row| {
            let step: String = row.get(0)?;
            let event: Option<String> = row.get(1)?;
            let delivery: Option<String> = row.get(2)?;
            let notice: Option<String> = row.get(3)?;
            let recipient: Option<String> = row.get(4)?;
            let subscription: Option<String> = row.get(5)?;
            let due_at: Option<String> = row.get(6)?;
            let mut m = Map::new();
            m.insert("step".into(), json!(step));
            if let Some(ev) = event {
                m.insert(
                    "event".into(),
                    serde_json::from_str(&ev).unwrap_or(json!(ev)),
                );
            }
            if let Some(d) = delivery {
                m.insert("delivery".into(), json!(d));
            }
            if let Some(n) = notice {
                m.insert("notice".into(), json!(n));
            }
            if let Some(r) = recipient {
                m.insert("recipient".into(), json!(r));
            }
            if let Some(s) = subscription {
                m.insert("subscription".into(), json!(s));
            }
            if let Some(due) = due_at {
                m.insert("dueAt".into(), json!(due));
            }
            Ok(Value::Object(m))
        })
        .expect("query");
    rows.map(|r| r.expect("row")).collect()
}

#[derive(Default)]
struct RecordingWake {
    wakes: Mutex<Vec<OutboundWake>>,
    invalid_handles: Mutex<Vec<String>>,
}

#[async_trait]
impl ChannelAdapter for RecordingWake {
    fn kind(&self) -> &str {
        "push"
    }
    fn delivery_mode(&self) -> ChannelDeliveryMode {
        ChannelDeliveryMode::Wake
    }
    async fn send_wake(&self, wake: &OutboundWake) -> Result<WakeSendResult, BoxError> {
        self.wakes.lock().unwrap().push(wake.clone());
        if self
            .invalid_handles
            .lock()
            .unwrap()
            .iter()
            .any(|h| h == &wake.device_handle)
        {
            return Ok(WakeSendResult {
                provider_message_id: String::new(),
                state: DeliveryState::Failed,
                token_invalid: true,
            });
        }
        Ok(WakeSendResult {
            provider_message_id: format!("w-{}", wake.wake_id),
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

#[derive(Default)]
struct RecordingSms {
    sent: Mutex<Vec<OutboundMessage>>,
}

#[async_trait]
impl ChannelAdapter for RecordingSms {
    fn kind(&self) -> &str {
        "sms"
    }
    async fn send(&self, msg: &OutboundMessage) -> Result<SendResult, BoxError> {
        self.sent.lock().unwrap().push(msg.clone());
        Ok(SendResult {
            provider_message_id: "sms-1".to_owned(),
            state: DeliveryState::Sent,
        })
    }
    async fn health(&self) -> Result<ChannelHealth, BoxError> {
        Ok(ChannelHealth {
            ok: true,
            detail: None,
        })
    }
}

fn build_providers(
    wake: Option<Arc<RecordingWake>>,
    sms: Option<Arc<RecordingSms>>,
    status: bool,
) -> Arc<Providers> {
    let mut slots = BTreeMap::new();
    let mut config = BTreeMap::new();
    let mut definitions = Vec::new();
    if let Some(w) = wake {
        slots.insert("PUSH".to_owned(), "channel".to_owned());
        config.insert("PUSH".to_owned(), ConfigValue::Text("test-push".to_owned()));
        definitions.push(
            ProviderDefinition::new("test-push", RuntimeInterface::Channel, move |_, _| {
                Ok(ProviderInstance::Channel(w.clone()))
            })
            .with_channel_kind("push")
            .with_operations(["sendWake"].into_iter().chain(status.then_some("status"))),
        );
    }
    if let Some(s) = sms {
        slots.insert("SMS".to_owned(), "channel".to_owned());
        config.insert("SMS".to_owned(), ConfigValue::Text("test-sms".to_owned()));
        definitions.push(
            ProviderDefinition::new("test-sms", RuntimeInterface::Channel, move |_, _| {
                Ok(ProviderInstance::Channel(s.clone()))
            })
            .with_channel_kind("sms")
            .with_operations(status.then_some("status")),
        );
    }
    Arc::new(
        providers_from(ProvidersOptions {
            slots,
            config,
            definitions,
            manifests: BTreeMap::new(),
        })
        .expect("providers_from"),
    )
}

#[tokio::test]
async fn wake_zero_plaintext_sentinel_canaries() {
    const CANARY_TITLE: &str = "CANARY-RUST-TITLE-932-MERGER";
    const CANARY_BODY: &str = "CANARY-RUST-BODY-932-SALARY";
    const CANARY_ENCRYPTED: &str = "CANARY-RUST-ENC-932-SSN";
    const CANARY_PAYLOAD: &str = "CANARY-RUST-PAYLOAD-932-SECRET";

    let (_guard, path, store, dispatch) = open_sqlite_env();
    let wake = Arc::new(RecordingWake::default());
    let providers = build_providers(Some(wake.clone()), None, false);
    let notifier = Notifier::new(store.clone(), dispatch)
        .expect("new notifier")
        .with_providers(providers)
        .with_render(Arc::new(|_, _| {
            (CANARY_TITLE.to_owned(), CANARY_BODY.to_owned())
        }));

    {
        let conn = sqlite::rusqlite::Connection::open(&path).unwrap();
        conn.execute(
            "INSERT INTO account (id) VALUES ('11111111-1111-4111-8111-111111111111')",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO ticket (id, title, assignee_id, effective_audience) VALUES ('t-1', ?1, '11111111-1111-4111-8111-111111111111', '[\"11111111-1111-4111-8111-111111111111\"]')",
            [CANARY_TITLE],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO notice_route (id, name, event_kind, subject_table, recipients, enabled) VALUES ('r-1', 'Assigned', 'ticket.assigned', 'Ticket', '[{\"path\":\"assignee\"}]', 1)",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO notice_preference (id, principal, principal_kind, event_kind, urgency, channels) VALUES ('p-1', '11111111-1111-4111-8111-111111111111', 'user', '*', 'normal', '[\"push\"]')",
            [],
        )
        .unwrap();
    }

    notifier
        .register_push_device(
            &RecipientRef::user("11111111-1111-4111-8111-111111111111"),
            RegisterPushDevice {
                platform: "apns".to_owned(),
                device_token: "apns-rust-tok-1".to_owned(),
                wake_capability: None,
                key_attestation: None,
                session: Some("sess-1".to_owned()),
            },
        )
        .await
        .expect("register push device");

    {
        let mut client = store.client().await.unwrap();
        let tx = client.transaction().await.unwrap();
        notifier
            .raise(
                tx.db(),
                RaiseInput {
                    id: None,
                    kind: "ticket.assigned".to_owned(),
                    table: Some("Ticket".to_owned()),
                    key: Some("t-1".to_owned()),
                    payload: obj(json!({ "note": CANARY_PAYLOAD, "secret": CANARY_ENCRYPTED })),
                    urgency: None,
                },
            )
            .await
            .expect("raise");
        tx.commit().await.unwrap();
    }

    let mut processed = 0;
    loop {
        let items = read_queued_work(&path);
        if processed >= items.len() {
            break;
        }
        let work: NoticeWork = serde_json::from_value(items[processed].clone()).expect("work");
        notifier.handle(work).await.expect("handle");
        processed += 1;
    }

    let recorded = wake.wakes.lock().unwrap().clone();
    assert_eq!(recorded.len(), 1);
    assert_eq!(recorded[0].device_handle, "apns-rust-tok-1");
    assert_eq!(recorded[0].platform, PushPlatform::Apns);
    assert_eq!(recorded[0].priority, WakePriority::Normal);
    let serialized = serde_json::to_string(&recorded).unwrap();
    for canary in [
        CANARY_TITLE,
        CANARY_BODY,
        CANARY_ENCRYPTED,
        CANARY_PAYLOAD,
        "Ticket",
        "ticket.assigned",
        "t-1",
    ] {
        assert!(
            !serialized.contains(canary),
            "canary {canary} leaked into OutboundWake: {serialized}"
        );
    }
}

#[tokio::test]
async fn wake_quiet_hours_token_invalid_fallthrough_audience_revocation_escalation_and_routes() {
    let (_guard, path, store, dispatch) = open_sqlite_env();
    let wake = Arc::new(RecordingWake::default());
    wake.invalid_handles
        .lock()
        .unwrap()
        .push("dead-rust-tok".to_owned());
    let sms = Arc::new(RecordingSms::default());
    let providers = build_providers(Some(wake.clone()), Some(sms.clone()), false);

    // 2027-03-10T23:30:00Z = 1804721400s since UNIX_EPOCH (inside 22:00-07:00 UTC quiet window).
    let quiet_clock = Arc::new(Mutex::new(
        SystemTime::UNIX_EPOCH + Duration::from_secs(1_804_721_400),
    ));
    let clock_for_notifier = quiet_clock.clone();
    let notifier = Arc::new(
        Notifier::new(store.clone(), dispatch)
            .expect("new notifier")
            .with_providers(providers)
            .with_push_device_cap(2)
            .with_clock(Arc::new(move || {
                let mut guard = clock_for_notifier.lock().unwrap();
                *guard += Duration::from_secs(1);
                *guard
            })),
    );

    {
        let conn = sqlite::rusqlite::Connection::open(&path).unwrap();
        conn.execute(
            "INSERT INTO account (id) VALUES ('11111111-1111-4111-8111-111111111111')",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO ticket (id, title, assignee_id, effective_audience) VALUES ('t-1', 'Confidential Outage', '11111111-1111-4111-8111-111111111111', '[\"11111111-1111-4111-8111-111111111111\"]')",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO notice_route (id, name, event_kind, subject_table, recipients, urgency, escalation, enabled) VALUES ('r-1', 'Urgent', 'ticket.urgent', 'Ticket', '[{\"path\":\"assignee\"}]', 'urgent', '[{\"afterSeconds\":300,\"channels\":[\"sms\"]}]', 1)",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO notice_preference (id, principal, principal_kind, event_kind, urgency, channels, quiet_start, quiet_end, time_zone) VALUES ('p-1', '11111111-1111-4111-8111-111111111111', 'user', '*', 'normal', '[\"push\",\"sms\"]', '22:00', '07:00', 'UTC')",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO notice_preference (id, principal, principal_kind, event_kind, urgency, channels, quiet_start, quiet_end, time_zone) VALUES ('p-2', '11111111-1111-4111-8111-111111111111', 'user', '*', 'urgent', '[\"push\",\"sms\"]', '22:00', '07:00', 'UTC')",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO channel_identity (id, principal, principal_kind, kind, address, trust) VALUES ('ci-1', '11111111-1111-4111-8111-111111111111', 'user', 'phone', '+15550199', 'verified')",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO notice (id, recipient, recipient_kind, reference, event_id, event_kind, urgency, title, state) VALUES ('n-norm', '11111111-1111-4111-8111-111111111111', 'user', 1, 'e-norm', 'ticket.assigned', 'normal', 'Normal', 'unread')",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO delivery (id, purpose, notice, channel_kind, attempt, state) VALUES ('d-norm', 'notice', 'n-norm', 'push', 1, 'queued')",
            [],
        )
        .unwrap();
    }

    // 1. Register 3 devices with cap=2 -> oldest LRU-evicted.
    let d1 = notifier
        .register_push_device(
            &RecipientRef::user("11111111-1111-4111-8111-111111111111"),
            RegisterPushDevice {
                platform: "apns".to_owned(),
                device_token: "evicted-tok".to_owned(),
                wake_capability: None,
                key_attestation: None,
                session: Some("sess-1".to_owned()),
            },
        )
        .await
        .unwrap();
    let d2 = notifier
        .register_push_device(
            &RecipientRef::user("11111111-1111-4111-8111-111111111111"),
            RegisterPushDevice {
                platform: "fcm".to_owned(),
                device_token: "dead-rust-tok".to_owned(),
                wake_capability: None,
                key_attestation: None,
                session: Some("sess-2".to_owned()),
            },
        )
        .await
        .unwrap();
    let _d3 = notifier
        .register_push_device(
            &RecipientRef::user("11111111-1111-4111-8111-111111111111"),
            RegisterPushDevice {
                platform: "webpush".to_owned(),
                device_token: "live-rust-tok".to_owned(),
                wake_capability: None,
                key_attestation: None,
                session: Some("sess-3".to_owned()),
            },
        )
        .await
        .unwrap();
    {
        let conn = sqlite::rusqlite::Connection::open(&path).unwrap();
        let reason: Option<String> = conn
            .query_row(
                "SELECT revoked_reason FROM push_device WHERE id = ?1",
                [&d1.id],
                |r| r.get(0),
            )
            .unwrap();
        assert_eq!(reason.as_deref(), Some("evicted"));
    }

    // 2. Quiet hours hold normal wake!
    notifier
        .handle(serde_json::from_value(json!({ "step": "deliver", "delivery": "d-norm" })).unwrap())
        .await
        .unwrap();
    assert_eq!(wake.wakes.lock().unwrap().len(), 0);
    let queued_after_quiet = read_queued_work(&path);
    assert_eq!(queued_after_quiet.len(), 1);
    assert_eq!(queued_after_quiet[0]["step"], "deliver");
    assert!(queued_after_quiet[0].get("dueAt").is_some());

    // 3. Urgent wake bypasses quiet hours, revokes dead-rust-tok (tokenInvalid), delivers to live-rust-tok!
    {
        let mut client = store.client().await.unwrap();
        let tx = client.transaction().await.unwrap();
        notifier
            .raise(
                tx.db(),
                RaiseInput {
                    id: None,
                    kind: "ticket.urgent".to_owned(),
                    table: Some("Ticket".to_owned()),
                    key: Some("t-1".to_owned()),
                    payload: Map::new(),
                    urgency: Some("urgent".to_owned()),
                },
            )
            .await
            .unwrap();
        tx.commit().await.unwrap();
    }
    let items = read_queued_work(&path);
    let route_item: NoticeWork =
        serde_json::from_value(items.iter().find(|w| w["step"] == "route").unwrap().clone())
            .unwrap();
    notifier.handle(route_item).await.unwrap();

    let items = read_queued_work(&path);
    let deliver_item: NoticeWork = serde_json::from_value(
        items
            .iter()
            .rev()
            .find(|w| w["step"] == "deliver" && w["delivery"] != "d-norm")
            .unwrap()
            .clone(),
    )
    .unwrap();
    let escalate_item: NoticeWork = serde_json::from_value(
        items
            .iter()
            .find(|w| w["step"] == "escalate")
            .unwrap()
            .clone(),
    )
    .unwrap();
    notifier.handle(deliver_item).await.unwrap();
    assert_eq!(wake.wakes.lock().unwrap().len(), 2);
    assert_eq!(wake.wakes.lock().unwrap()[0].priority, WakePriority::Urgent);

    // dead-rust-tok must now be durably revoked with reason tokenInvalid.
    {
        let conn = sqlite::rusqlite::Connection::open(&path).unwrap();
        let reason: Option<String> = conn
            .query_row(
                "SELECT revoked_reason FROM push_device WHERE id = ?1",
                [&d2.id],
                |r| r.get(0),
            )
            .unwrap();
        assert_eq!(reason.as_deref(), Some("tokenInvalid"));
    }

    // 4. Audience visibility re-check on pull_inbox_since!
    let mut ada_claims = Map::new();
    ada_claims.insert("sessionId".to_owned(), json!("sess-3"));
    let mut ada = Principal::new("11111111-1111-4111-8111-111111111111", Vec::<String>::new());
    ada.kind = PrincipalKind::User;
    ada.claims = ada_claims;
    let before = notifier
        .pull_inbox_since(
            &RecipientRef::user("11111111-1111-4111-8111-111111111111"),
            PullInboxSinceOptions {
                cursor: Some("1".to_owned()),
                limit: Some(10),
                principal: Some(ada.clone()),
            },
        )
        .await
        .unwrap();
    assert_eq!(before.notices.len(), 1);
    let urgent_notice_id = before.notices[0]["id"].as_str().unwrap().to_owned();

    // Revoke 11111111-1111-4111-8111-111111111111 from ticket's effective_audience between wake and pull!
    {
        let conn = sqlite::rusqlite::Connection::open(&path).unwrap();
        conn.execute(
            "UPDATE ticket SET effective_audience = '[]' WHERE id = 't-1'",
            [],
        )
        .unwrap();
    }
    let after = notifier
        .pull_inbox_since(
            &RecipientRef::user("11111111-1111-4111-8111-111111111111"),
            PullInboxSinceOptions {
                cursor: Some("1".to_owned()),
                limit: Some(10),
                principal: Some(ada.clone()),
            },
        )
        .await
        .unwrap();
    assert_eq!(after.notices.len(), 0);
    assert_eq!(after.cursor, before.cursor);

    // Restore audience so escalation SMS can deliver, verify wake did NOT stop escalation!
    {
        let conn = sqlite::rusqlite::Connection::open(&path).unwrap();
        conn.execute(
            "UPDATE ticket SET effective_audience = '[\"11111111-1111-4111-8111-111111111111\"]' WHERE id = 't-1'",
            [],
        )
        .unwrap();
    }
    let count_before_esc = read_queued_work(&path).len();
    notifier.handle(escalate_item.clone()).await.unwrap();
    let all_after_esc = read_queued_work(&path);
    assert!(all_after_esc.len() > count_before_esc);
    for item in &all_after_esc[count_before_esc..] {
        let w: NoticeWork = serde_json::from_value(item.clone()).unwrap();
        notifier.handle(w).await.unwrap();
    }
    assert_eq!(sms.sent.lock().unwrap().len(), 1);

    // Explicit acknowledge stops further escalation.
    notifier
        .acknowledge(
            &RecipientRef::user("11111111-1111-4111-8111-111111111111"),
            &urgent_notice_id,
            Some("inapp"),
        )
        .await
        .unwrap();
    let count_after_ack = read_queued_work(&path).len();
    notifier.handle(escalate_item).await.unwrap();
    assert_eq!(read_queued_work(&path).len(), count_after_ack);

    // 5. PushDeviceRevoker session revocation.
    let revoked_count = PushDeviceRevoker::revoke_session_push_devices(notifier.as_ref(), "sess-3")
        .await
        .unwrap();
    assert_eq!(revoked_count, 1);

    // 6. Zero active devices remaining -> next push delivery falls through to SMS!
    {
        let conn = sqlite::rusqlite::Connection::open(&path).unwrap();
        conn.execute(
            "INSERT INTO notice (id, recipient, recipient_kind, reference, event_id, event_kind, urgency, title, state) VALUES ('n-fall', '11111111-1111-4111-8111-111111111111', 'user', 99, 'e-fall', 'ticket.urgent', 'urgent', 'Fallback', 'unread')",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO delivery (id, purpose, notice, channel_kind, attempt, state) VALUES ('d-fall', 'notice', 'n-fall', 'push', 1, 'queued')",
            [],
        )
        .unwrap();
    }
    let before_fall = read_queued_work(&path).len();
    notifier
        .handle(serde_json::from_value(json!({ "step": "deliver", "delivery": "d-fall" })).unwrap())
        .await
        .unwrap();
    let after_fall = read_queued_work(&path);
    assert!(after_fall.len() > before_fall);
    for item in &after_fall[before_fall..] {
        let w: NoticeWork = serde_json::from_value(item.clone()).unwrap();
        notifier.handle(w).await.unwrap();
    }
    assert_eq!(sms.sent.lock().unwrap().len(), 2);

    // 7. HTTP routes check via Axum router!
    let router = notifier.routes(NotifierRoutes {
        authenticator: Some(Arc::new(StaticAuth(ada.clone()))),
        ..Default::default()
    });

    let reg_res = router
        .clone()
        .oneshot(
            Request::builder()
                .method("POST")
                .uri("/api/notifications/devices")
                .header("content-type", "application/json")
                .body(Body::from(
                    r#"{"platform":"apns","deviceToken":"http-rust-tok-1"}"#,
                ))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(reg_res.status(), StatusCode::OK);
    let reg_bytes = axum::body::to_bytes(reg_res.into_body(), 64 * 1024)
        .await
        .unwrap();
    let reg_json: Value = serde_json::from_slice(&reg_bytes).unwrap();
    let dev_id = reg_json["data"]["id"].as_str().unwrap().to_owned();
    assert!(reg_json["data"]["wakeCapability"].as_str().unwrap().len() > 10);

    let pull_res = router
        .clone()
        .oneshot(
            Request::builder()
                .method("GET")
                .uri("/api/notifications/inbox/since?cursor=1&limit=10")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(pull_res.status(), StatusCode::OK);
    let pull_bytes = axum::body::to_bytes(pull_res.into_body(), 64 * 1024)
        .await
        .unwrap();
    let pull_json: Value = serde_json::from_slice(&pull_bytes).unwrap();
    assert!(!pull_json["data"]["notices"].as_array().unwrap().is_empty());

    let del_res = router
        .oneshot(
            Request::builder()
                .method("DELETE")
                .uri(format!("/api/notifications/devices/{dev_id}"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(del_res.status(), StatusCode::NO_CONTENT);
}

#[tokio::test]
async fn wake_channel_trust_and_send_direct_refused() {
    let (_guard, path, store, dispatch) = open_sqlite_env();
    {
        let conn = sqlite::rusqlite::Connection::open(&path).unwrap();
        conn.execute(
            "INSERT INTO channel_trust (id, channel_kind, trust) VALUES ('ct-1', 'push', 'high')",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO notice (id, recipient, recipient_kind, reference, event_id, event_kind, urgency, title, state) VALUES ('n-1', '11111111-1111-4111-8111-111111111111', 'user', 1, 'e1', 'ticket.assigned', 'normal', 'Trust', 'unread')",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO delivery (id, purpose, notice, channel_kind, attempt, state) VALUES ('d-1', 'notice', 'n-1', 'push', 1, 'queued')",
            [],
        )
        .unwrap();
    }
    let wake = Arc::new(RecordingWake::default());
    let providers = build_providers(Some(wake), None, false);
    let notifier = Notifier::new(store, dispatch)
        .expect("new notifier")
        .with_providers(providers);

    let err = notifier
        .handle(serde_json::from_value(json!({ "step": "deliver", "delivery": "d-1" })).unwrap())
        .await
        .expect_err("expected ChannelTrust refusal");
    assert!(
        err.to_string().contains("ChannelTrust"),
        "unexpected err: {err}"
    );

    let err2 = notifier
        .send_direct(SendDirect {
            channel: "push".to_owned(),
            to: "tok".to_owned(),
            subject: None,
            body: "hi".to_owned(),
            purpose: None,
            recipient: None,
        })
        .await
        .expect_err("expected send_direct refusal");
    assert!(err2.to_string().contains("ChannelTrust") || err2.to_string().contains("wake"));
}

/// A dispatch failure must leave the delivery due for the same attempt.
/// Retrying the job after the failure queues exactly one follow-up.
#[tokio::test]
async fn delivery_changes_commit_with_their_follow_up() {
    const USER: &str = "11111111-1111-4111-8111-111111111111";
    let (_temp, path, store, dispatch) = open_sqlite_env();
    let wake = Arc::new(RecordingWake::default());
    let sms = Arc::new(RecordingSms::default());
    let notifier = Notifier::new(store, dispatch)
        .unwrap()
        .with_providers(build_providers(Some(wake.clone()), Some(sms.clone()), true))
        // Inside 22:00 to 07:00 UTC. The urgent notice bypasses this window.
        .with_clock(Arc::new(|| {
            SystemTime::UNIX_EPOCH + Duration::from_secs(1_804_721_400)
        }));
    let conn = sqlite::rusqlite::Connection::open(&path).unwrap();
    conn.execute_batch(&format!(
        r#"
        INSERT INTO account (id) VALUES ('{USER}');
        INSERT INTO notice_preference (id, principal, channels, quiet_start, quiet_end, time_zone)
            VALUES ('pref', '{USER}', '["push"]', '22:00', '07:00', 'UTC');
        INSERT INTO notice (id, recipient, reference, event_id, event_kind, urgency, title)
            VALUES ('normal', '{USER}', 1, 'e1', 'message', 'normal', 'Normal'),
                   ('urgent', '{USER}', 2, 'e2', 'message', 'urgent', 'Urgent');
        INSERT INTO delivery (id, notice, channel_kind, state, address)
            VALUES ('quiet', 'normal', 'push', 'queued', NULL),
                   ('wake', 'urgent', 'push', 'queued', NULL),
                   ('sms', 'urgent', 'sms', 'queued', '+15550199');
        CREATE TRIGGER refuse_work BEFORE INSERT ON notice_work_queue
            BEGIN SELECT RAISE(ABORT, 'unavailable'); END;
    "#
    ))
    .unwrap();
    notifier
        .register_push_device(
            &RecipientRef::user(USER),
            RegisterPushDevice {
                platform: "apns".to_owned(),
                device_token: "device".to_owned(),
                wake_capability: None,
                key_attestation: None,
                session: None,
            },
        )
        .await
        .unwrap();
    let work = |id: &str| {
        serde_json::from_value::<NoticeWork>(json!({"step":"deliver","delivery":id})).unwrap()
    };
    let deliveries = [
        ("quiet", "deliver"),
        ("wake", "timeout"),
        ("sms", "timeout"),
    ];
    for (id, _) in deliveries {
        let error = notifier.handle(work(id)).await.unwrap_err();
        assert!(matches!(error, NotifierError::Queue(_)), "{id}: {error}");
    }
    assert!(read_queued_work(&path).is_empty());
    let unchanged: i64 = conn
        .query_row(
            "SELECT COUNT(*) FROM delivery WHERE state = 'queued'
         AND due_at IS NULL AND sent_at IS NULL AND provider_message_id IS NULL",
            [],
            |row| row.get(0),
        )
        .unwrap();
    assert_eq!(unchanged, 3);
    conn.execute_batch("DROP TRIGGER refuse_work").unwrap();
    for (id, _) in deliveries {
        notifier.handle(work(id)).await.unwrap();
    }
    let queued = read_queued_work(&path);
    assert_eq!(queued.len(), deliveries.len());
    for (id, step) in deliveries {
        assert!(
            queued
                .iter()
                .any(|row| row["step"] == step && row["delivery"] == id),
            "{queued:?}"
        );
    }
    let changed: i64 = conn
        .query_row(
            "SELECT COUNT(*) FROM delivery
         WHERE (id = 'quiet' AND state = 'queued' AND due_at IS NOT NULL)
         OR (id <> 'quiet' AND state = 'sent' AND sent_at IS NOT NULL AND ended_at IS NULL)",
            [],
            |row| row.get(0),
        )
        .unwrap();
    assert_eq!(changed, 3);
    // A provider call cannot roll back. Each retry reuses its original key.
    let sent = sms.sent.lock().unwrap();
    assert_eq!(sent.len(), 2);
    assert!(sent
        .iter()
        .all(|msg| msg.idempotency_key.as_deref() == Some("sms")));
    let wakes = wake.wakes.lock().unwrap();
    assert_eq!(wakes.len(), 2);
    assert!(wakes[0].idempotency_key.is_some());
    assert_eq!(wakes[0].idempotency_key, wakes[1].idempotency_key);
}
