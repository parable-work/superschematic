import { userAdministration, userSessions } from "@superschematic/api";

// Who signs in, and how. This file and the site's src/screens/sign-in.tsx
// are all there is to the desk's sign-in: the build serves the routes, and
// the implementation in typescript/desk-api has no method for them.
//
// The first person to register is the administrator. Everyone after waits
// for an administrator to approve them, and is then an agent.
// apiKeys: a person makes a key for a script or an agent.
// oauth: the API is its own OAuth 2.1 server, so an MCP client such as
// Claude signs in from the endpoint's address alone.
@userSessions({
  register: true,
  registration: "approval",
  defaultRoles: ["agent"],
  firstUser: {
    role: "admin",
    permissions: [
      "customers.read",
      "customers.write",
      "tickets.read",
      "tickets.write",
      "tickets.close",
      "tickets.reopen",
      "tickets.delete",
      "reports.read",
      "identity.users.read",
      "identity.users.write",
      "identity.roles.read",
      "identity.roles.write"
    ]
  },
  apiKeys: true,
  oauth: true
})
export abstract class Account {}

@userAdministration({ apiKeys: true, oauth: true })
export abstract class Admin {}
