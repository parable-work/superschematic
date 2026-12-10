import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// Hostless HTTP contract between a git forge and external CI runners.
export default defineConfig({
  name: "tasks-forge-api",
  kind: SchemaKind.API,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    api: { enabled: true, language: "RUST" },
    sdk: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true }
    }
  }
});
