import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// An API whose values may each hold a part of one enum (Validate's in): a
// field of an input and of a view, an argument of a body, one of a path and
// two of a query string.
export default defineConfig({
  name: "fixture-enum-part-api",
  kind: SchemaKind.API,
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
