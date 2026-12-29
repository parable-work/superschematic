import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// A table whose rows are held to checks across their fields (@check).
export default defineConfig({
  name: "fixture-checks-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Python]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    sql: { dialects: ["postgres", "sqlite"] }
  }
});
