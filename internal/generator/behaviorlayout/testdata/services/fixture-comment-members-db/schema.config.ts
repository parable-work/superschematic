import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// A conversation beside a version graph (#1037): a Doc whose messages' ref
// blocks may name a member of the Plan graph by its entity key. It lives
// here, not among the loader's fixtures, which every generator's golden
// tests enumerate: the layout's tests and tsgen's end-to-end test load it.
export default defineConfig({
  name: "fixture-comment-members-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    sql: { dialects: ["postgres", "sqlite"] }
  }
});
