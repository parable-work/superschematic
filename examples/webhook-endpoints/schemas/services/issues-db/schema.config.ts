import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// The issues, the people who sign in, and the tables an event goes through on
// its way to another system. sqlite is first, so the example runs on a file and
// needs no database server.
export default defineConfig({
  name: "issues-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      // The DB kind always generates the Go ORM, which imports the Go types.
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    // The endpoints' signing secrets are sealed with these keys.
    sql: { dialects: ["sqlite", "postgres"], encryption: { key: "IssuesApiConfig.ISSUES_FIELD_KEYS" } }
  }
});
