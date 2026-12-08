import { defineConfig, SchemaKind } from "@superschematic/schema-config";
import { FixtureVersionGraphDb } from "@schemas/fixture-version-graph-db";

export default defineConfig({
  name: "broken-graph-tables-api",
  kind: SchemaKind.API,
  dependencies: [FixtureVersionGraphDb],
  outputs: {}
});
