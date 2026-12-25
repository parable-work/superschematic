import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// Pages shared by link and by address, public ones, guests and mentions, in
// a tree and in tenants (#1360, #1348).
export default defineConfig({
  name: "fixture-share-db",
  kind: SchemaKind.DB,
  tenancy: { table: "Workspace", defaultScoped: true },
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    sql: { dialects: ["postgres", "sqlite"] }
  }
});
