import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { FixtureWorkflowNamedDb } from "@schemas/fixture-workflow-named-db";

export default defineConfig({
  name: "fixture-workflow-named-api",
  kind: SchemaKind.API,
  // The tables it serves are fixture-workflow-named-db's, its one DB
  // dependency: an Issue whose status is a Workflow bound to its team's
  // named states (#817). It names no authDb: the database has no User
  // table, so each server takes its caller from the project.
  dependencies: [FixtureWorkflowNamedDb],
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Python]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    api: { enabled: true },
    sdk: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Python]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    }
  }
});
