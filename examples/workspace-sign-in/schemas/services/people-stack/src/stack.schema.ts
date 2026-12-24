import { PeopleApi } from "@people/people-api";
import { environment, stack } from "@superschematic/stack";

@stack({ deploy: [PeopleApi] })
export abstract class People {}

// This machine, with `superschematic stack dev schemas/services/people-stack`.
// The two secrets are in the environment's secrets.env, as the README says.
// The port is fixed, since Google sends the browser back to an address its
// client lists.
@environment({
  target: "local",
  settings: [
    {
      of: PeopleApi,
      port: 8080,
      env: {
        GOOGLE_CLIENT_ID: "your-client-id.apps.googleusercontent.com",
        GOOGLE_REDIRECT_URI: "http://localhost:8080/api/auth/google/callback",
        GOOGLE_WORKSPACE_DOMAIN: "example.com"
      }
    }
  ]
})
export abstract class Dev {}
