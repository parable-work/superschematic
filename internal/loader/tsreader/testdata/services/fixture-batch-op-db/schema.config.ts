import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// The tables fixture-batch-op-api runs batches over (#819) and exports
// (#820): a table whose @audience lists levels, whose status a Workflow
// owns, and the keys of the API's @idempotent operations.
export default defineConfig({
  name: "fixture-batch-op-db",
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
