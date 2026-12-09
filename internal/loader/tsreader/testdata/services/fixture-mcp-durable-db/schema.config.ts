import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// The tables a Rust API's MCP endpoint keeps its tasks and its events in
// (#1106): @mcpTasks("tasks"), the @mcpTasks("work") queue whose worker
// runs each task, and @mcpEvents("log"), with the tickets its events are
// reports. The Go and Rust types, on Postgres and SQLite.
export default defineConfig({
  name: "fixture-mcp-durable-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    sql: { dialects: ["postgres", "sqlite"] }
  }
});
