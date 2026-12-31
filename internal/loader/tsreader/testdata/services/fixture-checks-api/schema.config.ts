import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureChecksDb } from "@schemas/fixture-checks-db";

// The API of fixture-checks-db's grants: each input is held to the table's
// checks whose fields it has, and to one of its own.
export default defineConfig({
  name: "fixture-checks-api",
  kind: SchemaKind.API,
  dependencies: [FixtureChecksDb],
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
