import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// Two trees whose rows are copied (#1360), on both dialects: one whose
// audience names an own field as the owner, and one that lists levels and
// whose owner is its creator.
export default defineConfig({
  name: "fixture-pt-copy-db",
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
