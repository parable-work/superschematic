import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// Pages their editors write together, which tell the people they mention, in
// tenants with guests (#1348, #1360).
export default defineConfig({
  name: "fixture-pl-rust-written-db",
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
