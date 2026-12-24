import { defineConfig, SchemaKind } from "@superschematic/schema-config";

// Where the API runs.
export default defineConfig({
  name: "people-stack",
  kind: SchemaKind.Stack,
  outputs: {}
});
