import { IssuesDb } from "@issues/issues-db";
import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

export default defineConfig({
  name: "issues-api",
  kind: SchemaKind.API,
  authDb: IssuesDb,
  dependencies: [IssuesDb],
  // A channel for the notifier, which has to have one. This one sends nowhere.
  providers: ["../../../../deploy-smoke/providers/stub-relay"],
  outputs: {
    types: { [TargetLanguage.TypeScript]: { enabled: true } },
    // mcp keeps the log of events, which the endpoints are sent from.
    api: { enabled: true, language: "TYPESCRIPT", mcp: true },
    // The other system's client (scripts/other-system.ts).
    sdk: { [TargetLanguage.TypeScript]: { enabled: true } }
  }
});
