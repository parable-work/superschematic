import { TasksCommon } from "@superschematic/tasks-common";
import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// Hostless HTTP contract between a CI tasks runner and a sandbox compute backend.
export default defineConfig({
  name: "tasks-sandbox-api",
  kind: SchemaKind.API,
  dependencies: [TasksCommon],
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    api: { enabled: true, language: "RUST" },
    sdk: {
      [TargetLanguage.Rust]: { enabled: true }
    }
  }
});
