import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureGuildDb } from "@schemas/fixture-guild-db";

// An API over the user model of its database (D50), whose moderators are
// the members who hold a role that moderates (#931).
export default defineConfig({
  name: "fixture-guild-api",
  kind: SchemaKind.API,
  authDb: FixtureGuildDb,
  dependencies: [FixtureGuildDb],
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    api: { enabled: true }
  }
});
