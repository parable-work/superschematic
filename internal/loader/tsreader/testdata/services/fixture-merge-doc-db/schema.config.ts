import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// Documents that follow a merge (#1348): plain ones and those editors write
// together, which name rows of tables that merge.
export default defineConfig({
  name: "fixture-merge-doc-db",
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
