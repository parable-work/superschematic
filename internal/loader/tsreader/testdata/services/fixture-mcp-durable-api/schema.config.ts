import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureMcpDurableDb } from "@schemas/fixture-mcp-durable-db";

// A Rust API whose MCP endpoint keeps its tasks and its events in
// fixture-mcp-durable-db (#1106): a tool that runs as a task, whose call
// the server runs in process through the tool's route, with no @worker of
// the tasks' work queue, and an event of a ticket's change, which the
// server delivers to webhooks in process.
export default defineConfig({
  name: "fixture-mcp-durable-api",
  kind: SchemaKind.API,
  dependencies: [FixtureMcpDurableDb],
  outputs: {
    types: {
      [TargetLanguage.Rust]: { enabled: true }
    },
    api: { enabled: true, mcp: true }
  }
});
