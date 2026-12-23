import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// The tables fixture-moderation-api reports, removes and bans over (#931):
// one keyed by a UUID, one by a text.
export default defineConfig({
  name: "fixture-moderation-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    sql: { dialects: ["postgres", "sqlite"] }
  }
});
