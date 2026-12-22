import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureRichTypeDb } from "@schemas/fixture-rich-type-db";

// Documents over HTTP (#1348): the operations are served from the tables of
// fixture-rich-type-db, its one DB dependency.
export default defineConfig({
  name: "fixture-rich-type-api",
  kind: SchemaKind.API,
  dependencies: [FixtureRichTypeDb],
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
