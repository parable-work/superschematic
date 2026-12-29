import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// A table whose Formulas fields give their source (#1314), which
// fixture-formulas-api serves from a TypeScript server: the server's
// evaluator settles them in the write's transaction. The database generates
// its TypeScript types, with the Go types a DB service always generates.
export default defineConfig({
  name: "fixture-formulas-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    sql: { dialects: ["postgres", "sqlite"] }
  }
});
