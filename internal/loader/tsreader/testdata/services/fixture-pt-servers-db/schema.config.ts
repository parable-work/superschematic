import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// Trees with a trash, for the scenario every language's server runs over
// both dialects (#1360): pages with levels their parent hands down, and
// sections that belong to a tenant.
export default defineConfig({
  name: "fixture-pt-servers-db",
  kind: SchemaKind.DB,
  tenancy: { table: "Workspace" },
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    sql: { dialects: ["postgres", "sqlite"] }
  }
});
