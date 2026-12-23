import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// A wiki's pages, in a SQLite file: the config lists sqlite first. It
// lists postgres and generates Go types too, as every DB service does.
export default defineConfig({
  name: "wiki-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    sql: { dialects: ["sqlite", "postgres"] }
  }
});
