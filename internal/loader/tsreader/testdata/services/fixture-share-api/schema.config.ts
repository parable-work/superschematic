import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureShareDb } from "@schemas/fixture-share-db";

// The pages of fixture-share-db, opened by a link, shared by address and read
// with no caller (#1360, #1348).
export default defineConfig({
  name: "fixture-share-api",
  kind: SchemaKind.API,
  dependencies: [FixtureShareDb],
  tenancy: { resolve: "host" },
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    api: { enabled: true },
    sdk: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    }
  }
});
