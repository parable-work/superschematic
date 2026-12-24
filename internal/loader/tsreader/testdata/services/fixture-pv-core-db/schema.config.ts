import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// Memos with a history, for the scenario every language's server runs over
// both dialects (#1360).
export default defineConfig({
  name: "fixture-pv-core-db",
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
