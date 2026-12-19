import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureOrderedDb } from "@schemas/fixture-ordered-db";

export default defineConfig({
  name: "fixture-ordered-api",
  kind: SchemaKind.API,
  // The tables whose rows it lists and moves are fixture-ordered-db's, its
  // one DB dependency (#1316). It names no authDb: the database has no User
  // table, so each server takes its caller from the project.
  dependencies: [FixtureOrderedDb],
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Python]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    api: { enabled: true },
    sdk: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Python]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    }
  }
});
