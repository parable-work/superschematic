import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureErasureDb } from "@schemas/fixture-erasure-db";

// An API whose operators erase a workspace, or a person, and all of theirs
// (#926).
export default defineConfig({
  name: "fixture-erasure-api",
  kind: SchemaKind.API,
  dependencies: [FixtureErasureDb],
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    api: { enabled: true }
  }
});
