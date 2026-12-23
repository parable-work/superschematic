import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureModerationDb } from "@schemas/fixture-moderation-db";

// An API whose posts and topics callers report, and whose moderators list
// the reports and act on them (#931).
export default defineConfig({
  name: "fixture-moderation-api",
  kind: SchemaKind.API,
  dependencies: [FixtureModerationDb],
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    api: { enabled: true }
  }
});
