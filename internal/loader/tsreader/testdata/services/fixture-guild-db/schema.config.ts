import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// A database whose moderators and authors are the users of its own user
// model (D50), and that keeps no escalations (#931).
export default defineConfig({
  name: "fixture-guild-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    sql: { dialects: ["sqlite", "postgres"] }
  }
});
