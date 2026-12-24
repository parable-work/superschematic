import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureImporterDb } from "@schemas/fixture-importer-db";
import { FixtureImporterFiles } from "@schemas/fixture-importer-files";

// An API whose contacts, members and labels a file imports (#820).
export default defineConfig({
  name: "fixture-importer-api",
  kind: SchemaKind.API,
  authDb: FixtureImporterDb,
  dependencies: [FixtureImporterDb],
  buckets: [FixtureImporterFiles],
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Python]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    api: { enabled: true },
    sdk: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Python]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    }
  }
});
