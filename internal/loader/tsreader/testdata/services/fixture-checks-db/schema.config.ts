import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// A table whose rows are held to checks across their fields (@check), and
// one whose ids begin with the time (AutoGenerate, version 7).
export default defineConfig({
  name: "fixture-checks-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Python]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    sql: { dialects: ["postgres", "sqlite"] }
  }
});
