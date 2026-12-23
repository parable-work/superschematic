import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// Tables whose rows a delete keeps, and a restore brings back (#1360): one
// with levels and a parent to inherit them from, one of a person's own rows,
// and one that composes a behavior, whose core has no restore yet.
export default defineConfig({
  name: "fixture-pt-routes-db",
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
