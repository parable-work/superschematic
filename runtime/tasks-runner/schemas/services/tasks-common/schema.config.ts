import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// Shared container/service resource and mount types used by both the forge
// contract and the sandbox contract.
export default defineConfig({
  name: "tasks-common",
  kind: SchemaKind.General,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true }
    }
  }
});
