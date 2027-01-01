import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureNullsDb } from "@schemas/fixture-nulls-db";

// Updates and restores whose bodies clear, keep or write a card's columns
// (#1260): one row, many at once, and by a class that is also an answer.
export default defineConfig({
  name: "fixture-nulls-api",
  kind: SchemaKind.API,
  dependencies: [FixtureNullsDb],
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
