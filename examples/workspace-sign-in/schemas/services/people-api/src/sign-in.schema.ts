import { Secret, Validate } from "@superschematic/schema";
import { envVars } from "@superschematic/schema-config";
import {
  HttpMethod,
  manualRouteRegistration,
  mcp,
  publicRoute,
  rateLimit,
  rest,
  userAdministration,
  userSessions
} from "@superschematic/api";

// The sessions are the built-in ones: me, logout, the list of a person's
// sessions, API keys, and OAuth for an MCP client. passwords: false serves
// no login, no register and no password change, so Google is the only way
// in. signInPath is where the consent page sends a person with no session.
@userSessions({ passwords: false, apiKeys: true, oauth: { signInPath: "/api/auth/google/login" } })
export abstract class Account {}

@userAdministration()
export abstract class Admin {}

@envVars
export abstract class PeopleApiConfig {
  GOOGLE_CLIENT_ID: string;
  GOOGLE_CLIENT_SECRET: Secret<string>;
  // The callback's public address, as the Google client lists it.
  GOOGLE_REDIRECT_URI: string;
  // The Workspace whose people may sign in.
  GOOGLE_WORKSPACE_DOMAIN: string;
  // Seals the cookie of a sign-in in progress: openssl rand -base64 48.
  SIGN_IN_SECRET: Secret<Validate<string, { minLength: 32 }>>;
}

// The two routes of the sign-in. @manualRouteRegistration gives each to a
// handler in typescript/people-api, which answers a redirect; the declared
// result is not used, and an operation must have one. The routes are public,
// since nobody has a session yet, and so they are rate limited.
export class GoogleSignIn {
  // Sends the browser to Google.
  @rest(HttpMethod.GET, "auth/google/login")
  @publicRoute
  @rateLimit({ requestsPerMinute: 30 })
  @manualRouteRegistration
  @mcp({ hidden: true, reason: "A person signs in with a browser." })
  startSignIn(): string {
    throw new Error("schema declaration only");
  }

  // Google sends the browser back here, signed in.
  @rest(HttpMethod.GET, "auth/google/callback")
  @publicRoute
  @rateLimit({ requestsPerMinute: 30 })
  @manualRouteRegistration
  @mcp({ hidden: true, reason: "A person signs in with a browser." })
  finishSignIn(): string {
    throw new Error("schema declaration only");
  }
}
