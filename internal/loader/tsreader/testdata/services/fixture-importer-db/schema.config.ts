import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// The tables fixture-importer-api imports files into (#820): a table whose
// @audience lists levels and whose status a Workflow owns, one a unique set
// of fields names, one keyed by text, and the tables of the imports.
export default defineConfig({
  name: "fixture-importer-db",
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
