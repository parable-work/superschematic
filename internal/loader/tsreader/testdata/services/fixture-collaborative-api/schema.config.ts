import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureCollaborativeDb } from "@schemas/fixture-collaborative-db";

export default defineConfig({
  name: "fixture-collaborative-api",
  kind: SchemaKind.API,
  // The table whose Collaborative operations it serves is
  // fixture-collaborative-db's, its one DB dependency (#697). It names no
  // authDb: each server takes its caller from the project.
  dependencies: [FixtureCollaborativeDb],
  outputs: {
    types: {
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    api: { enabled: true }
  }
});
