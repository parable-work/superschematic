import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// The desk's database: the people who sign in, customers, tickets and the
// comments on them, and the report over all three.
export default defineConfig({
  name: "desk-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      // The DB kind always generates the Go ORM, which imports the Go types.
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    // Who may write a row with the times it was made at: the caller the job
    // ImportHelpdesk names, and nobody else. Unset, nobody may.
    sql: { importPermission: "desk.import" }
  }
});
