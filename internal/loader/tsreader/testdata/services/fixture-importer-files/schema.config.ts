import { defineConfig, SchemaKind } from "@superschematic/schema-config";

// The bucket fixture-importer-api keeps a file in until its lines are
// settled (#820). Its config is all it has.
export default defineConfig({ name: "fixture-importer-files", kind: SchemaKind.Bucket, outputs: {} });
