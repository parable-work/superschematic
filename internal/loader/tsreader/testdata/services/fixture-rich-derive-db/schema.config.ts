import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// What a database derives from the documents it holds (#1348): pages found
// by the words of their documents, whose links, mentions and blocks are
// references of the page, read back from the rows they name.
export default defineConfig({
  name: "fixture-rich-derive-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    sql: { dialects: ["postgres", "sqlite"] }
  }
});
