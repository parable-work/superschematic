import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { TrackerDb } from "@tracker/tracker-db";
import { TrackerFiles } from "@tracker/tracker-files";

// The tracker's API: a TypeScript server over tracker-db, which holds its
// users, with the bucket an issue's files go to, an MCP endpoint at
// POST /api/mcp, and two provider packages: the stub mail relay the
// notifier sends through, and a file processor
// that reads a text file's text for the search index.
export default defineConfig({
  name: "tracker-api",
  kind: SchemaKind.API,
  authDb: TrackerDb,
  dependencies: [TrackerDb],
  buckets: [TrackerFiles],
  providers: ["../../../providers/stub-mail", "../../../providers/text-files"],
  outputs: {
    types: { [TargetLanguage.TypeScript]: { enabled: true } },
    api: { enabled: true, language: "TYPESCRIPT", mcp: true, mcpConfirmationKey: "TrackerConfig.MCP_CONFIRMATION_KEY" },
    sdk: { [TargetLanguage.TypeScript]: { enabled: true } }
  }
});
