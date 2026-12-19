import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureFormulasDb } from "@schemas/fixture-formulas-db";

// An API over fixture-formulas-db, whose Line gives its formulas' sources
// (#1314). Its server is TypeScript's, which makes the formula evaluator
// and settles a line's sources in the write's transaction: the build
// refuses a Go or a Rust server over such a table. It names no authDb:
// the server takes its caller from the project.
export default defineConfig({
  name: "fixture-formulas-api",
  kind: SchemaKind.API,
  dependencies: [FixtureFormulasDb],
  outputs: {
    types: {
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    api: { enabled: true, language: "TYPESCRIPT" }
  }
});
