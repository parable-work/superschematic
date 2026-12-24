import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixturePtServersVersionedDb } from "@schemas/fixture-pt-servers-versioned-db";

// Chapters in a tree whose table keeps its history (#1360).
export default defineConfig({
  name: "fixture-pt-servers-versioned-api",
  kind: SchemaKind.API,
  dependencies: [FixturePtServersVersionedDb],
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
