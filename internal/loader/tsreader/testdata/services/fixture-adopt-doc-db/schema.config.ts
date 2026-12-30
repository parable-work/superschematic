import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// A Markdown column on its way to a RichText field (#1348): the document
// beside the text it is filled from, on a table and on one whose editors
// write both together.
export default defineConfig({
  name: "fixture-adopt-doc-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    sql: { dialects: ["postgres", "sqlite"] }
  }
});
