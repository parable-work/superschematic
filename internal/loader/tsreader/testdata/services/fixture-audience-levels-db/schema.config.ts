import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// Tables whose @audience lists levels (#1324): a row says who may read it,
// who may comment on it and who may edit it, and its owner, or a caller who
// may share the library, changes that.
export default defineConfig({
  name: "fixture-audience-levels-db",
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
