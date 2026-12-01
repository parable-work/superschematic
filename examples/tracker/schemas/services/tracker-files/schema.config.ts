import { defineConfig, SchemaKind } from "@superschematic/schema-config";

// A bucket of objects: its config is all it has. An API that stores objects
// in it lists it in its buckets.
export default defineConfig({
  name: "tracker-files",
  kind: SchemaKind.Bucket,
  outputs: {}
});
