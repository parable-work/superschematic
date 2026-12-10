import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// Configuration and status schema for the tasks runner service.
export default defineConfig({
  name: "tasks-runner",
  kind: SchemaKind.API,
  outputs: {
    types: {
      [TargetLanguage.Rust]: { enabled: true }
    },
    api: { enabled: true, language: "RUST" }
  }
});
