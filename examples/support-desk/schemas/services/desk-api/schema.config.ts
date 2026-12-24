import { DeskDb } from "@desk/desk-db";
import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

// The desk's API, served in TypeScript: the site calls it through the
// generated SDK, and agents through its MCP endpoint, as the person who
// connected them.
export default defineConfig({
  name: "desk-api",
  kind: SchemaKind.API,
  authDb: DeskDb,
  dependencies: [DeskDb],
  outputs: {
    types: { [TargetLanguage.TypeScript]: { enabled: true } },
    api: {
      enabled: true,
      language: "TYPESCRIPT",
      mcp: true,
      // A tool that asks runs once the person confirms the call. The server
      // signs each confirmation with this secret, which DeskApiConfig holds.
      mcpConfirmationKey: "DeskApiConfig.MCP_CONFIRMATION_KEY",
      mcpInstructions: `The desk's customers, their tickets and the comments on them.
A ticket is open, pending (waiting for the customer), solved or closed.
Find a customer or a ticket with its list and the q argument before you write. Times are UTC.`
    },
    sdk: {
      [TargetLanguage.TypeScript]: {
        enabled: true,
        // The SDK imports the validators, 3 MB before compression, on its
        // first call and not with the page. That helps a page that uses the
        // SDK alone; the forms of ui import them at the start, so this site,
        // which has a form on its first screen, waits for them all the same.
        lazyValidation: true,
        // @desk/desk-api-ui: the form and record models, and the React pages
        // for sign-in, users, roles and the account that the site mounts.
        ui: true
      }
    }
  }
});
