import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// The three wire rules: @writeNull, @omitEmpty and @orderedKeys. The parity
// package's TestWireRulesParity generates this service in four languages
// and decodes the same documents in each, and its Go and Rust legs check
// the bytes they write.
export default defineConfig({
  name: "fixture-wire-rules",
  kind: SchemaKind.General,
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Python]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    }
  }
});
