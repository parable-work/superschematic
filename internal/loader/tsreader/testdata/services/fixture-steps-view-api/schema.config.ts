import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureStepsDb } from "@schemas/fixture-steps-db";

export default defineConfig({
  name: "fixture-steps-view-api",
  kind: SchemaKind.API,
  // Views of fixture-steps-db's batches and steps whose fields hold values
  // their behaviors compute at a read (#812): a batch's progress, its
  // Rollups' values, and a step's blocked, its Dependencies'. A batch's
  // behavior operations serve the same values as its rollups' view (#1008).
  dependencies: [FixtureStepsDb],
  outputs: {
    types: {
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    api: { enabled: true }
  }
});
