import { defineConfig, SchemaKind } from "@superschematic/schema-config";

// Where the API and its two workers run.
export default defineConfig({
  name: "issues-stack",
  kind: SchemaKind.Stack,
  outputs: {}
});
