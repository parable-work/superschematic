import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixturePtRoutesDb } from "@schemas/fixture-pt-routes-db";

// An API with a trash (#1360): lists of deleted rows, and the restores that
// bring them back, bare or with a patch of the row's own fields.
export default defineConfig({
  name: "fixture-pt-routes-api",
  kind: SchemaKind.API,
  dependencies: [FixturePtRoutesDb],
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
