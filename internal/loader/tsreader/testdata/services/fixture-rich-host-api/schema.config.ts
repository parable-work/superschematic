import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureRichHostDb } from "@schemas/fixture-rich-host-db";

// The page's operations, its draft's among them, over HTTP and MCP (#1348).
export default defineConfig({
  name: "fixture-rich-host-api",
  kind: SchemaKind.API,
  dependencies: [FixtureRichHostDb],
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    api: { enabled: true, mcp: true },
    sdk: { [TargetLanguage.TypeScript]: { enabled: true } }
  }
});
