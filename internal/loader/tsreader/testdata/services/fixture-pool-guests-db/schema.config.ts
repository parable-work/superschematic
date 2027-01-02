import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// Pools in a database that marks who of its users is a guest (#1360,
// #1260): runners, whose everyone is every caller but a guest, and desks,
// which may be public and whose everyone is the members.
export default defineConfig({
  name: "fixture-pool-guests-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    sql: { dialects: ["postgres", "sqlite"] }
  }
});
