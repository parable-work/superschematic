import { Nullable, Secret } from "@superschematic/schema";
import { envVars, providers } from "@superschematic/schema-config";
import { userAdministration, userSessions } from "@superschematic/api";

// Sign-in, sign-out, me, capabilities and the password routes, which the
// identity runtime serves. Anyone may register and is a member; the first
// to register is the admin. apiKeys gives each person named, revocable
// keys for their scripts and agents, and oauth makes the API its own
// OAuth 2.1 authorization server, so Claude's connectors and other MCP
// clients connect by signing the person in.
@userSessions({
  register: true,
  defaultRoles: ["member"],
  firstUser: { role: "admin", permissions: ["identity", "teams", "issues", "planning", "labels", "views", "notifications"] },
  apiKeys: true,
  oauth: true,
})
export class Account {}

// Users, roles, the grants between them, and any person's keys and
// connected apps, for an admin.
@userAdministration({ apiKeys: true, oauth: true })
export class AccountAdmin {}

// The API's settings. MAIL is a channel slot: each environment names the
// adapter the notifier sends email through. PREVIEWS is a file processor
// slot: the adapter that reads the text of an issue's files, which the
// search indexes. MCP_CONFIRMATION_KEY signs the confirmations of the MCP
// tools that ask before they run.
@envVars
@providers({ MAIL: "channel", PREVIEWS: "files" })
export abstract class TrackerConfig {
  MAIL: Nullable<string>;
  PREVIEWS: Nullable<string>;
  MCP_CONFIRMATION_KEY: Secret<string>;
}
