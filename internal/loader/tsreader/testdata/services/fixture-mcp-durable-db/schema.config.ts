import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// The tables a Rust API's MCP endpoint keeps its tasks and its events in
// (#1106): @mcpTasks("tasks"), the @mcpTasks("work") queue whose worker
// runs each task, @mcpEvents("log"), its webhook subscriptions and their
// deliveries' queue, with the tickets its events are reports, and the
// notifier that bridges a ticket's @event into the log. The Go and Rust
// types, on Postgres and SQLite.
export default defineConfig({
  name: "fixture-mcp-durable-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    // The keys of the subscriptions' sealed secrets, which
    // fixture-mcp-durable-api's @envVars class declares.
    sql: { dialects: ["postgres", "sqlite"], encryption: { key: "McpDurableKeys.MCP_DURABLE_FIELD_KEYS" } }
  }
});
