import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// The people who sign in, their roles, and the sessions the build adds.
export default defineConfig({
  name: "people-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      // The DB kind always generates the Go ORM, which imports the Go types.
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true }
    }
  }
});
