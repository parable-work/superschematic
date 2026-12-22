import { WikiDb } from "@schemas/wiki-db";
import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// The wiki's API, served in TypeScript, and the SDK its web page calls.
export default defineConfig({
  name: "wiki-api",
  kind: SchemaKind.API,
  dependencies: [WikiDb],
  outputs: {
    types: {
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    api: { enabled: true, language: "TYPESCRIPT" },
    sdk: { [TargetLanguage.TypeScript]: { enabled: true } }
  }
});
