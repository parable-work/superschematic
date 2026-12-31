import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureLinksDb } from "@schemas/fixture-links-db";

// Comments, the photos and albums they belong to, and the members who write
// them: links beyond a relation, as three servers answer their refusals.
export default defineConfig({
  name: "fixture-links-api",
  kind: SchemaKind.API,
  dependencies: [FixtureLinksDb],
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    api: { enabled: true }
  }
});
