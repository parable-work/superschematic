import { PeopleDb } from "@people/people-db";
import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

export default defineConfig({
  name: "people-api",
  kind: SchemaKind.API,
  authDb: PeopleDb,
  dependencies: [PeopleDb],
  outputs: {
    types: { [TargetLanguage.TypeScript]: { enabled: true } },
    api: {
      enabled: true,
      language: "TYPESCRIPT",
      mcp: true,
      mcpInstructions: "The people of the company, by name and email address."
    }
  }
});
