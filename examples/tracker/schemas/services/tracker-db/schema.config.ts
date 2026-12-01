import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// A database: each plain class of its schema files is a table. Every DB
// has Go types, which its migrations and ORM are generated with.
export default defineConfig({
  name: "tracker-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true }
    }
  }
});
