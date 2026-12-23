import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// A tree with a trash whose table keeps its history (#1360), which Postgres
// alone does.
export default defineConfig({
  name: "fixture-pt-servers-versioned-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Python]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    sql: { dialects: ["postgres"] }
  }
});
