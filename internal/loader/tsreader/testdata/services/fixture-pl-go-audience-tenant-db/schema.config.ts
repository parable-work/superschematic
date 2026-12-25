import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// Folders of a tenant whose pages take a change of their audience through a
// queue, whose worker runs in no tenant (#1360, #734).
export default defineConfig({
  name: "fixture-pl-go-audience-tenant-db",
  kind: SchemaKind.DB,
  outputs: {
    types: { [TargetLanguage.Go]: { enabled: true } },
    sql: { dialects: ["postgres", "sqlite"] }
  }
});
