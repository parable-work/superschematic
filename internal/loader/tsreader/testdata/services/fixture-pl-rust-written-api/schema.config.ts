import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixturePlRustWrittenDb } from "@schemas/fixture-pl-rust-written-db";

// The pages of fixture-pl-rust-written-db, written through Collaborative, and
// the workers that tell the people they mention (#1348).
export default defineConfig({
  name: "fixture-pl-rust-written-api",
  kind: SchemaKind.API,
  dependencies: [FixturePlRustWrittenDb],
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
