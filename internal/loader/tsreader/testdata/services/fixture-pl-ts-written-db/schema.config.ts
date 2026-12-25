import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// Pages written together, which links open and which mention people, with no
// tenants (#1360, #1348).
export default defineConfig({
  name: "fixture-pl-ts-written-db",
  kind: SchemaKind.DB,
  outputs: {
    types: { [TargetLanguage.TypeScript]: { enabled: true } },
    sql: { dialects: ["postgres", "sqlite"] }
  }
});
