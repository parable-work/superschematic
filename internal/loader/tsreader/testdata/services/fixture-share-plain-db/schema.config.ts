import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// The pages of fixture-share-db without tenants: a guest is a mark on the
// user (#1360).
export default defineConfig({
  name: "fixture-share-plain-db",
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
