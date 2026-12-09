import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureMcpDurableDb } from "@schemas/fixture-mcp-durable-db";

// A Rust API whose MCP endpoint keeps its tasks and its events in
// fixture-mcp-durable-db (#1106): a tool that runs as a task, and the
// worker of the tasks' work queue, which the generated wiring runs with no
// method of the implementation's. A test gives its endpoint an event.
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
