import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureAudienceLevelsDb } from "@schemas/fixture-audience-levels-db";

// The operations the build serves from fixture-audience-levels-db's tables
// (#1324): each holds its caller to the level it needs on the row.
export default defineConfig({
  name: "fixture-audience-levels-api",
  kind: SchemaKind.API,
  dependencies: [FixtureAudienceLevelsDb],
  outputs: {
    types: {
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    api: { enabled: true }
  }
});
