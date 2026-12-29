import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// A database whose tickets' events another system receives at a URL it
// registers over REST (#821): the MCP events' tables, whose subscriptions
// take endpoints, the notifier that bridges a ticket's @event into their
// log, and the tickets. On Postgres and SQLite.
export default defineConfig({
  name: "fixture-webhook-endpoints-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    // The keys of the endpoints' sealed secrets, which
    // fixture-webhook-endpoints-api's @envVars class declares.
    sql: { dialects: ["postgres", "sqlite"], encryption: { key: "WebhookEndpointsKeys.WEBHOOK_ENDPOINTS_FIELD_KEYS" } }
  }
});
