import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// The tables fixture-pl-go-import-api imports files into (#820): a table
// links open, whose rows a unique handle names, and the tables of the imports.
export default defineConfig({
  name: "fixture-pl-go-import-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true }
    },
    sql: { dialects: ["postgres", "sqlite"] }
  }
});
