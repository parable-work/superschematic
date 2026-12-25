import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureAudienceLevelsDb } from "@schemas/fixture-audience-levels-db";
import { FixtureReferencesFiles } from "@schemas/fixture-references-files";

// The operations the build serves from fixture-audience-levels-db's tables
// (#1324): each holds its caller to the level it needs on the row.
export default defineConfig({
  name: "fixture-audience-levels-api",
  kind: SchemaKind.API,
  dependencies: [FixtureAudienceLevelsDb],
  buckets: [FixtureReferencesFiles],
  outputs: {
    types: {
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    api: { enabled: true }
  }
});
