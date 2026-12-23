import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureBatchOpDb } from "@schemas/fixture-batch-op-db";

// An API whose updates, deletes and transitions also take a batch of rows
// (#819), and whose list also streams every row it holds (#820).
export default defineConfig({
  name: "fixture-batch-op-api",
  kind: SchemaKind.API,
  dependencies: [FixtureBatchOpDb],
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
