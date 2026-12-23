import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixturePtServersDb } from "@schemas/fixture-pt-servers-db";

// Pages and sections in a tree, their trash and its worker (#1360).
export default defineConfig({
  name: "fixture-pt-servers-api",
  kind: SchemaKind.API,
  dependencies: [FixturePtServersDb],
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
