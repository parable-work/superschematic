import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureVersionGraphDb } from "@schemas/fixture-version-graph-db";

export default defineConfig({
  name: "fixture-graph-tables-api",
  kind: SchemaKind.API,
  // Its views are of the tables fixture-version-graph-db's Recipe graph
  // generates (#1031), which its build reads and lists through the
  // database's repositories.
  dependencies: [FixtureVersionGraphDb],
  outputs: {
    types: {
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    api: { enabled: true, language: "TYPESCRIPT" },
    sdk: {
      [TargetLanguage.TypeScript]: { enabled: true }
    }
  }
});
