import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// Folders that are public, opened by a link or neither, read every way a
// generated Go ORM reads a table (#1360): the truth table of
// internal/generator/plgo_audience_test.go, which turns public rows and
// links off in turn.
export default defineConfig({
  name: "fixture-pl-go-audience-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true }
    },
    sql: { dialects: ["postgres"] }
  }
});
