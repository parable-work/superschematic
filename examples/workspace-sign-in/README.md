# workspace-sign-in

An API whose people sign in with their company's Google account and nothing
else. superschematic's own user model holds the people, their roles, the
sessions, the API keys and OAuth for MCP clients; Google says who a person
is. No route takes a password.

| | |
| --- | --- |
| `schemas/services/people-db` | The people and the role each one starts with |
| `schemas/services/people-api/src/sign-in.schema.ts` | `@userSessions({ passwords: false })`, the settings, and the two routes of the sign-in |
| `typescript/people-api/google.ts` | The whole implementation: which person of ours signed in |
| `typescript/people-api/test` | A sign-in from end to end, with the test as Google |

`scripts/check.sh` generates the server and runs the tests, on a Postgres
that `WORKSPACE_SIGN_IN_TEST_DATABASE_URL` names. The tests play Google's
side, so this example has not itself been run against Google.

## Run it with your Workspace

You need Bun, Docker, and `bin/superschematic` and
`bin/superschematic-migrate` from `make cli` at the root of the checkout,
with `bin` on your `PATH`.

1. In the Google Cloud console, make an OAuth client of the type "Web
   application", with the authorized redirect URI
   `http://localhost:8080/api/auth/google/callback`.
2. In `schemas/services/people-stack/src/stack.schema.ts`, set
   `GOOGLE_CLIENT_ID` and `GOOGLE_WORKSPACE_DOMAIN`.
3. Put the secrets in a file git ignores,
   `schemas/.superschematic/local/people-stack/Dev/secrets.env`:

   ```sh
   PeopleApiConfig.GOOGLE_CLIENT_SECRET=the client's secret
   PeopleApiConfig.SIGN_IN_SECRET=what `openssl rand -base64 48` prints
   ```

4. Start it, and open `http://localhost:8080/api/auth/google/login`:

   ```sh
   superschematic stack dev schemas/services/people-stack
   ```

You land on `/api/auth/me`, signed in, with the role `member`. To make the
first administrator, use
[`identity bootstrap --no-password`](../../docs/src/content/docs/guides/users-and-sessions.mdx).

## Take it into a project of your own

- With a site, serve the API under the site's address (`origins` in the
  stack), leave `defaultReturnTo` out, and point the button at the login
  route with `?return_to=` and the page to come back to. The redirect URI is
  then the callback at the site's address,
  `https://app.example.com/api/people-api/api/auth/google/callback`: a
  `return_to` of `/reports` is a page on its origin.
  [`examples/support-desk`](../support-desk) has such a site: this replaces
  its `account.schema.ts` and `sign-in.tsx`.
- To let in only the people an administrator added, leave `resolveUser` out.
- For Okta or another OpenID Connect issuer, give `issuerUrl` and the
  algorithms in place of `googleOidc`. The
  [OIDC guide](../../docs/src/content/docs/guides/oidc.md) has the options.
