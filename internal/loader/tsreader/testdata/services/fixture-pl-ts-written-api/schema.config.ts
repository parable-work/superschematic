import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixturePlTsWrittenDb } from "@schemas/fixture-pl-ts-written-db";

// The drafts of pages that links open and that mention people (#1360, #1348).
export default defineConfig({
  name: "fixture-pl-ts-written-api",
  kind: SchemaKind.API,
  dependencies: [FixturePlTsWrittenDb],
  // A channel that sends nowhere.
  providers: ["../../../../../generator/servergen/testdata/typescript/services/ts-tasks-channel"],
  outputs: {
    types: { [TargetLanguage.TypeScript]: { enabled: true } },
    api: { enabled: true }
  }
});
