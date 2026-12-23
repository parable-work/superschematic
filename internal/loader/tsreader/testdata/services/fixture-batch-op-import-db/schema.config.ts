import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// The database of the import the API routes guide writes out (#820):
// contacts, and the queue and the lines of an import of them.
export default defineConfig({
  name: "fixture-batch-op-import-db",
  kind: SchemaKind.DB,
  outputs: {
    types: { [TargetLanguage.TypeScript]: { enabled: true } },
    sql: { dialects: ["postgres"] }
  }
});
