import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureBatchOpImportDb } from "@schemas/fixture-batch-op-import-db";

// The API of the import the API routes guide writes out (#820): an upload,
// a queue and a loop of createOne.
export default defineConfig({
  name: "fixture-batch-op-import-api",
  kind: SchemaKind.API,
  authDb: FixtureBatchOpImportDb,
  dependencies: [FixtureBatchOpImportDb],
  outputs: {
    types: { [TargetLanguage.TypeScript]: { enabled: true } },
    api: { enabled: true }
  }
});
