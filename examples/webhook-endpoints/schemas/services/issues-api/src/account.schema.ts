import { userSessions } from "@superschematic/api";

// Sign-in, which the build serves. The first person to register manages
// everyone's endpoints; anyone after is a member. A person makes an API key
// for the system that registers an endpoint in their name.
@userSessions({
  register: true,
  defaultRoles: ["member"],
  firstUser: { role: "admin", permissions: ["issues", "webhooks", "identity"] },
  apiKeys: true
})
export abstract class Account {}
