import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// A page edited together whose @audience has levels (#1348, #1324).
export default defineConfig({
  name: "fixture-rich-host-db",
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
