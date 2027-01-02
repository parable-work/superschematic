import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// A table with a column of each kind that may be null, which an update
// clears, keeps or writes (#1260).
export default defineConfig({
  name: "fixture-nulls-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Python]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    // The key of Card's passcode, which fixture-nulls-api's @envVars class
    // declares.
    sql: { dialects: ["sqlite", "postgres"], encryption: { key: "CardKeys.CARD_FIELD_KEYS" } }
  }
});
