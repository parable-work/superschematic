import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// An @envVars class with Python output: the Python types package gets
// config.py, the env loader, which the generator tests run against env maps.
export default defineConfig({
  name: "fixture-env-python",
  kind: SchemaKind.General,
  outputs: {
    types: {
      [TargetLanguage.Python]: { enabled: true }
    }
  }
});
