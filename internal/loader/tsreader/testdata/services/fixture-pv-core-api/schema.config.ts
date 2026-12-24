import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixturePvCoreDb } from "@schemas/fixture-pv-core-db";

// Memos, their revisions and the worker that deletes the old ones (#1360).
export default defineConfig({
  name: "fixture-pv-core-api",
  kind: SchemaKind.API,
  dependencies: [FixturePvCoreDb],
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    api: { enabled: true }
  }
});
