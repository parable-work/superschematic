import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// Tables that hold documents (#1348): RichText fields with and without the
// project's own blocks, and with and without Collaborative.
export default defineConfig({
  name: "fixture-rich-type-db",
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
