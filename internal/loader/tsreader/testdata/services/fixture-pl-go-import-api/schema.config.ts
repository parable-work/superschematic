import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixturePlGoImportDb } from "@schemas/fixture-pl-go-import-db";
import { FixturePlGoImportFiles } from "@schemas/fixture-pl-go-import-files";

// An API whose pages a file imports, with the owner of each (#1360, #820).
export default defineConfig({
  name: "fixture-pl-go-import-api",
  kind: SchemaKind.API,
  authDb: FixturePlGoImportDb,
  dependencies: [FixturePlGoImportDb],
  buckets: [FixturePlGoImportFiles],
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true }
    },
    api: { enabled: true }
  }
});
