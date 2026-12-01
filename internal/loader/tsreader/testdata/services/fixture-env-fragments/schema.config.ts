import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// An @envVars class that takes fields from three classes: the one it
// extends, the one that class extends, and one it composes. With
// rust.env_fragment_macros on, the Rust env loader writes an accessor macro
// for each of the three.
export default defineConfig({
  name: "fixture-env-fragments",
  kind: SchemaKind.General,
  outputs: {
    types: {
      [TargetLanguage.Rust]: { enabled: true }
    }
  }
});
