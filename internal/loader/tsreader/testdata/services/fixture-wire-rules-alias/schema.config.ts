import { defineConfig, SchemaKind } from "@superschematic/schema-config";

// The wire rules imported under another package's name, which a naming
// file's [package_aliases] maps to @superschematic/schema.
export default defineConfig({
  name: "fixture-wire-rules-alias",
  kind: SchemaKind.General,
  outputs: {}
});
