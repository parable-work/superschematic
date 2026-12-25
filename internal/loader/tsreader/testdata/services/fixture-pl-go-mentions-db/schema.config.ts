import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// Pages written together that mention people, for the Go ORM (#1348).
export default defineConfig({
  name: "fixture-pl-go-mentions-db",
  kind: SchemaKind.DB,
  outputs: {
    types: { [TargetLanguage.Go]: { enabled: true } },
    sql: { dialects: ["postgres", "sqlite"] }
  }
});
