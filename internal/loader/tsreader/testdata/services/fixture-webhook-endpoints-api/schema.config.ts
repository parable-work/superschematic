import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureWebhookEndpointsDb } from "@schemas/fixture-webhook-endpoints-db";

// An API whose callers register URLs that receive its tickets' events
// (#821), beside the MCP endpoint whose clients subscribe to them.
export default defineConfig({
  name: "fixture-webhook-endpoints-api",
  kind: SchemaKind.API,
  dependencies: [FixtureWebhookEndpointsDb],
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    api: { enabled: true, mcp: true }
  }
});
