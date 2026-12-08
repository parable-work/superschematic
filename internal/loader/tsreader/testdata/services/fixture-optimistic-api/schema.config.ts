import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureOptimisticDb } from "@schemas/fixture-optimistic-db";

// A pantry's API over the @optimistic tables of fixture-optimistic-db, its
// one DB dependency (#1054): each view of a shelf lists _version, the row
// version the table keeps, so a client that read a shelf holds the version
// to send back with its write.
export default defineConfig({
  name: "fixture-optimistic-api",
  kind: SchemaKind.API,
  dependencies: [FixtureOptimisticDb],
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
