import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// The roots fixture-erasure-api erases (#926), and the tables they reach.
export default defineConfig({
  name: "fixture-erasure-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    sql: { dialects: ["postgres"] }
  }
});
