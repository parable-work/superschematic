---
title: OpenID Connect sign-in (oidc)
description: Accept ES256 or RS256 access tokens from an OpenID Connect / OAuth 2.1 issuer, sign a browser in through backend-for-frontend routes that keep the tokens in an encrypted HTTP-only cookie, or sign people in with Google and keep the built-in sessions, in TypeScript and Rust servers.
sidebar:
  order: 4.65
---

The official `oidc` extension (`extensions/oidc`, linked in the installed
`superschematic` binary) is an `AuthProvider` that lets a TypeScript or Rust
API accept users an external OpenID Connect / OAuth 2.1 issuer signs in
(#1195). By default a caller is their token and the project keeps no row
for them; with `users = "login"` each one is a row of the project's `User`
table, created at their first sign-in ([below](#keep-the-users-in-your-database),
#1323), and with `users = "directory"` one the issuer's directory creates,
by SCIM 2.0 or by a job of yours
([below](#sync-the-issuers-directory)).

To sign people in with Google Workspace or Okta and keep superschematic's
own sessions, roles and API keys, you need the runtime's sign-in routes and
not this provider: go to
[Sign in with Google and keep the built-in sessions](#sign-in-with-google-and-keep-the-built-in-sessions).

The provider has three parts:

- a token verifier that checks an ES256 or RS256 JWT against the issuer's
  JWKS, locally, and turns its claims into the request's `Principal`;
- backend-for-frontend (BFF) routes, `/login`, `/callback`, `/refresh`,
  `/logout` and `/me`, which run the Authorization Code flow with PKCE
  `S256` and keep the tokens in an AES-256-GCM encrypted HTTP-only cookie;
- a read-only client of a Perceptions API that takes the signed-in user's
  access token (#1199).

The verifier and the routes are in the HTTP runtimes:
`@superschematic/http-runtime/oidc` and
`@superschematic/http-runtime/perceptions` in TypeScript, and
`superschematic_http_runtime::oidc` and `::perceptions` in Rust. The
TypeScript modules use WebCrypto and `fetch` alone, so they bundle for
Cloudflare Workers and workerd (`scripts/workers-check.mjs` checks both).

| Built | Not built yet |
| --- | --- |
| `[extension.oidc]` in `superschematic.toml`, decoded strictly | an algorithm other than ES256 and RS256 |
| ES256 and RS256 access-token and ID-token verification against the issuer's JWKS, in TypeScript and Rust | a Go OIDC verifier: a Go server renders through the provider but checks no token (below) |
| discovery of the issuer's endpoints from `/.well-known/openid-configuration`, with `discovery = true` | API keys, and OAuth for MCP clients, for users this provider signs in |
| the BFF routes and the encrypted session cookie, in TypeScript (Hono) and Rust (Axum) | roles granted in your database added to the token's permissions |
| sign-in routes that start a built-in session, for a project that does not select this provider, with a preset for Google ([below](#sign-in-with-google-and-keep-the-built-in-sessions)) | those routes in a server a stack generates |
| `users = "login"`: a local user for each person the issuer signs in, on Postgres, SQLite and D1, in TypeScript and Rust | mounting: your entrypoint wires the authenticator and mounts the routes |
| `users = "directory"`: users and teams the issuer's directory keeps, by SCIM 2.0 routes and a `syncDirectory` function, on the same databases and languages | |
| a generated `auth-provider.ts` and `src/auth_provider.rs` per API package, and the OpenAPI document's security schemes | |

## 1. Enable oidc in `superschematic.toml`

Set the naming file's
[`auth_provider`](/superschematic/reference/naming/#auth_provider) to
`"oidc"` and configure `[extension.oidc]`. A key the extension does not
know, a URL that is not `http://` or `https://`, an empty or duplicated
scope, an algorithm that is not supported, or a negative leeway fails config
loading.

```toml
auth_provider = "oidc"

[extension.oidc]
issuer_url = "https://auth.example.com/oauth"
client_id = "orders-app"
scopes = ["openid", "profile", "email"]
allowed_workspaces = ["acme"]
role_permission_prefix = "role:"
```

| Key | Default | Meaning |
| --- | --- | --- |
| `issuer_url` | `""` | The expected `iss` claim and the base of the issuer's endpoints. A trailing `/` is trimmed. |
| `jwks_url` | `<issuer_url>/jwks`, or the discovery document's | The JWKS the verifier fetches signing keys from. Set, it wins over the discovery document's. |
| `client_id` | `""` | The OAuth client; every token's `aud` must include it. |
| `algorithms` | `["ES256"]` | The algorithms a token may be signed with: `ES256`, `RS256` or both. |
| `discovery` | `false` | Reads the issuer's endpoints from `<issuer_url>/.well-known/openid-configuration` in place of the fixed paths ([below](#what-the-issuer-must-serve)). The issuer URL must be `https`, or `http` on `localhost`, `127.0.0.1` or `[::1]`. |
| `scopes` | `["openid", "profile", "email"]` | The scopes `/login` asks for. |
| `leeway_seconds` | `60` | Clock skew allowed on `exp`, `nbf` and `iat`. |
| `allowed_workspaces` | `[]` | When non-empty, a token must carry a `workspace_slug` (or `tenant`) or `workspace_id` claim in the list, else the request is refused 403. |
| `include_roles_in_permissions` | `true` | Adds each entry of the token's `roles` claim to the principal's permissions. |
| `role_permission_prefix` | `""` | Prefixes each role added that way, so `role:admin` for `admin`. |
| `session_cookie_name` | `oidc_session` | The encrypted session cookie. The login transaction's cookie is `<name>_tx`. |
| `auth_route_prefix` | `/auth` | Where the generated code says the BFF routes belong (`OIDC_CONFIG.authRoutePrefix`); you mount them there. |
| `users` | `"none"` | `"login"` makes each caller a row of the `User` table of the API's `authDb` ([below](#keep-the-users-in-your-database)). `"directory"` does too, and only the issuer's directory creates the row ([below](#sync-the-issuers-directory)). |
| `link_by_email` | `false` | With `users = "login"`, a first sign-in takes over the user who already has the token's verified email address as their login. With `users = "directory"`, the directory's sync does, by its `userName`. Refused with `users = "none"`. |

The values are compiled into the generated files. Each runtime reads
overrides from the environment at start (below), so a deployment can set
the issuer, client and secrets without a rebuild.

### What the issuer must serve

Without `discovery`, the runtimes call these paths under `issuer_url` and
nothing else:

| Path | Used by |
| --- | --- |
| `/jwks` (or `jwks_url`) | the verifier, for the public keys by `kid`: `kty: EC`, `crv: P-256` for ES256, and `kty: RSA` of at least 2048 bits for RS256 |
| `/authorize` | `/login`'s redirect |
| `/token` | `/callback` (`authorization_code`) and `/refresh` and `/me` (`refresh_token`), form-encoded; with a client secret, as HTTP Basic |
| `/revoke` | `/logout`, best effort, with `token_type_hint=refresh_token` |

With `discovery = true` they call the document's `jwks_uri`,
`authorization_endpoint`, `token_endpoint` and `revocation_endpoint`
instead. The last is optional: without it, `/logout` revokes nothing. The
document's `issuer` must be `issuer_url` exactly, and each endpoint `https`,
unless the issuer itself is on `http://localhost`. The document is kept for
an hour. While it cannot be fetched again, the last one serves for up to a
day; with none, a request that needs it is a 503.

### What a token must carry

The verifier reads a compact JWS whose header has one of the `algorithms`
as `alg` and a `kid` the JWKS holds. The key must be of that algorithm's
type, and its own `alg` and `use`, when it has them, must agree. An access token's `typ` must be `at+jwt` or
`application/at+jwt`; an ID token's must be `JWT` or absent. It then checks `iss`
against `issuer_url`, `aud` against `client_id`, and `exp`, `nbf` and `iat`
within the leeway, and requires `sub`. Each failure is a 401 naming the
check; a JWKS it cannot fetch is a 503.

A verified access token becomes a `Principal` of kind `user` whose subject
is `sub`, whose permissions are the `permissions` claim plus the `roles`
claim when `include_roles_in_permissions` is on, and whose `claims` are the
token's payload. A `grant` claim becomes the principal's credential, of
kind `oauth`. `@requirePermission` and the API's other permission checks
read those permissions as they read any authenticator's. With
`users = "login"` or `"directory"` the subject is the local user's id instead.

## 2. What the build generates

With `auth_provider = "oidc"`, each TypeScript API package gains
`auth-provider.ts`, exported from its index, and each Rust API crate gains
`src/auth_provider.rs`, declared in its `lib.rs`. The provider sets the
API's identity runtime off: the user model's session and administration
routes are not served, since the issuer owns sign-in. With
`users = "login"` or `"directory"` the identity runtime stays on, and authenticates with the
issuer's tokens alone.

The OpenAPI document gains two security schemes and a top-level
requirement of the first:

- `OidcBearer`, HTTP `bearer` with format `JWT`;
- `OpenIDConnect`, pointing at `<issuer_url>/.well-known/openid-configuration`,
  present when `issuer_url` is set.

A Go API package still builds: the provider's Go templates delegate the
principal and permission checks to the HTTP runtime's `session` package,
but nothing in the Go runtime verifies an OIDC token, so a Go server needs
a middleware of its own that puts the caller on the request context. With
`users = "login"` or `"directory"` the build refuses a Go server for a public API, or for one
that serves the user model's routes.

## 3. Wire a TypeScript server

`auth-provider.ts` exports `OIDC_CONFIG`, the compiled values, and:

| Export | What it does |
| --- | --- |
| `oidcConfigFromEnv(env, overrides)` | `OIDC_CONFIG` with `OIDC_ISSUER_URL`, `OIDC_JWKS_URL`, `OIDC_CLIENT_ID`, `OIDC_CLIENT_SECRET`, `OIDC_REDIRECT_URI`, `OIDC_SESSION_SECRET`, `OIDC_SCOPES` and `OIDC_ALGORITHMS` (space- or comma-separated), `OIDC_ALLOWED_WORKSPACES` (comma-separated) and `OIDC_DISCOVERY` (`true` is on, any other value off) from `env` laid over it, then `overrides` |
| `createConfiguredOidcAuthenticator(options)` | an `Authenticator` over `OIDC_CONFIG` and `options` |
| `createConfiguredOidcAuthRoutes(options)` | the BFF routes as a Hono app |
| `createOidcVerifier(options)` | an `OidcTokenVerifier` |
| `createOidcPerceptionsClient(env, overrides)` | a `PerceptionsClient` (below) |
| `extractOidcAccessToken` | the request's access token, from its Bearer header or its session cookie, to forward to another API |

The three `createConfigured…`/`createOidcVerifier` helpers read no
environment themselves: they pass an empty map to `oidcConfigFromEnv`. To
take the `OIDC_*` variables, pass them through `oidcConfigFromEnv` and use
the runtime's constructors:

```ts
import { createOidcAuthenticator, createOidcAuthRoutes } from '@superschematic/http-runtime/oidc';
import { OIDC_CONFIG, oidcConfigFromEnv } from './generated/api/orders-api';

const oidc = oidcConfigFromEnv(process.env);

// The implementation's authenticate (AuthenticatorFactory):
export const authenticate = () => createOidcAuthenticator(oidc);

// On the Hono app that serves the API:
app.route(OIDC_CONFIG.authRoutePrefix, createOidcAuthRoutes(oidc));
```

The authenticator reads `Authorization: Bearer <token>` first. When the
config has a `sessionSecret`, it falls back to the session cookie, opens
it, and verifies the access token inside. A request with neither has no
principal, so a route that needs one answers 401.

## 4. Wire a Rust server

`src/auth_provider.rs` exports `OIDC_AUTH_ROUTE_PREFIX`,
`OIDC_SESSION_COOKIE_NAME`, and:

| Function | What it does |
| --- | --- |
| `oidc_config()` | the compiled `OidcConfig` |
| `oidc_config_from_env()` | `oidc_config().with_env_overrides()`: the TypeScript variables above, and `OIDC_JWKS_CA_FILE`, a PEM file trusted when fetching the JWKS and calling the token endpoints |
| `oidc_verifier(config)` | an `Arc<OidcVerifier>` |
| `oidc_authenticator(&config, verifier)` | an `Arc<OidcAuthenticator>`, the runtime's `Authenticator`, reading the session cookie too when `session_secret` is set |
| `oidc_bff(config, verifier, token_client)` | the BFF state; `ReqwestOidcTokenClient` (feature `http-client`) is the default token client |
| `configured_oidc_router(bff)` | the BFF routes as an `axum::Router` (feature `server`) |
| `oidc_perceptions_client(&config)` | a `PerceptionsClient` (feature `http-client`) |

```rust
let config = auth_provider::oidc_config_from_env();
let verifier = auth_provider::oidc_verifier(config.clone())?;
let authenticator = auth_provider::oidc_authenticator(&config, verifier.clone())?;
// Implementations { authenticator, .. }

let token_client = Arc::new(ReqwestOidcTokenClient::new(config.jwks_ca_file.as_deref())?);
let bff = auth_provider::oidc_bff(config, verifier, token_client)?;
let app = app.nest(auth_provider::OIDC_AUTH_ROUTE_PREFIX, auth_provider::configured_oidc_router(bff));
```

Without the `http-client` feature, the verifier has no key fetcher and
every token fails until you pass one with `with_key_fetcher`.

## Keep the users in your database

A caller whose subject is the issuer's `sub` matches no row of yours, so
a relation to a user, `createdBy`, [`@audience`](/superschematic/guides/api-routes/#a-tables-audience)
and teams have nothing to point at. `users = "login"` gives each person a
row (#1323):

```toml
[extension.oidc]
issuer_url = "https://auth.example.com/oauth"
client_id = "orders-app"
users = "login"
link_by_email = false
```

The API's `authDb` needs a table that
[implements `User`](/superschematic/guides/users-and-sessions/#turn-it-on),
whose login is a `Contact.Email`. The build adds one table beside it, in
no other project:

| Table | Columns |
| --- | --- |
| `UserExternalIdentity` | `id`, `user`, `issuer`, `subject`, `createdAt`, `lastSeenAt`; unique on `issuer` and `subject`, indexed on `user` |

`externalIdentity` on the `User` trait gives it
[names of your own](/superschematic/guides/database-tables/#table-and-column-names).
Turning the setting on changes the schema, so it needs a migration. A
sign-in fills the login, the name and the key, so a required field of the
`User` table that has no default and is none of those fails the build.

Each request reads the user by the token's `iss` and `sub`, whether the
token came as a Bearer token or in the session cookie:

| The token | What happens |
| --- | --- |
| has no user yet | the user and their external identity are written in one transaction: the login is the `email` claim, the name the `name` claim, else `given_name` and `family_name`, else the address |
| has a user | the request runs as them; a changed `email` or `name` is written to the row, unless another user has the address, which leaves the login as it was |
| has no user, and no `email` that is an address | 403, and no user is created |
| has no user, and its `email` is another user's login | 403, unless `link_by_email` is on and `email_verified` is the boolean `true`; a user who already has an identity of this issuer is never linked |
| is a client's own, its `sub` being its `client_id` or `azp` | 403, and no user is created |
| is of a user who is disabled, or waits for approval | 403, from the next request on |

The issuer must put `email` in the access token, since a Bearer token is
all the request carries. For a session cookie whose access token has none,
the ID token beside it is read.

A first sign-in takes the address whether or not the issuer verified it, so
an issuer that lets a person enter any address should verify it before it
issues a token. A client's token whose `sub` is neither its `client_id` nor
its `azp` is taken for a person's.

The principal's subject is the user's id, as a password session's is. Its
permissions are the token's, as under `none`: roles granted in your
database add none. The token's `sub` stays in the principal's `claims`.
`lastSeenAt` is written at most every five minutes.

Set `link_by_email` only when your issuer alone decides who holds a
verified address. You need it for users created before they first sign in,
by an administrator or a script.

An API may then declare `@userAdministration`, whose routes list, disable
and enable the users, and `@userSessions({ login: false })`, whose `me`
answers the local user. A set with a password login or with `apiKeys` fails
the build: the service accepts no session and no key of its own. The
default path of `@userSessions` is `auth`, as `auth_route_prefix` is, so
give one of them another path when the BFF routes are mounted under the
API's prefix. With [tenants](/superschematic/guides/multi-tenancy/), users
and their external identities are global: a first sign-in at a tenant's
host creates the user, and the request still needs a membership.

The provider's module exports the sign-in, and no authenticator. A
[stack](/superschematic/guides/stacks/)'s server passes it to the
identity service, from the `OIDC_*` variables. In a server of your own:

```ts
const service = identityService({ store, config, signIn: externalSignIn(process.env) });
app.route(
  OIDC_CONFIG.authRoutePrefix,
  createOidcAuthRoutes({ ...oidcConfigFromEnv(process.env), users: service.externalUsers }),
);
```

```rust
let service = Arc::new(identity::service(store, identity_config)?); // runs with external_sign_in()
let bff = OidcBff::new(config, verifier, token_client)?
    .with_users(Arc::clone(service.external_users().unwrap()));
```

With `users`, `/callback` signs the user in before it sets the cookie, and
`/me` adds the local id as `user.id`; each route answers 403 for a user the
service refuses. Without it, the user's first request to the API creates
them.

## Sync the issuer's directory

With `users = "login"` nobody can be mentioned, assigned or put in a team
before they first sign in, and a person who leaves keeps their row.
`users = "directory"` hands the users to the issuer's directory, the list
of people and groups its administrators keep (#1323):

```toml
[extension.oidc]
issuer_url = "https://auth.example.com/oauth"
client_id = "orders-app"
users = "directory"
```

Everything [above](#keep-the-users-in-your-database) holds, but for who
writes the row:

| | `"login"` | `"directory"` |
| --- | --- | --- |
| A sign-in with no user | creates them | 403, and no user is created |
| The login and the name | as the token has them | as the directory has them; no token changes them |
| `link_by_email` | a first sign-in with a verified address takes over the user who has it | the sync takes over the user whose login is the directory's `userName`, when they are nobody at this issuer |

The directory writes them in two ways, which may run side by side: the
issuer calls SCIM routes, or a job of yours calls `syncDirectory`. Both
find a user by their subject, the `sub` their tokens carry, so a user the
directory adds is the one their first sign-in finds.

A user the directory deactivates is disabled: they are refused from the
next request on, and their sessions, keys, grants and push devices are
revoked. Activating them ends that, and no disable that an administrator
made. A user who leaves the directory is disabled too, and leaves its
teams; their row stays with its login, so what points at it does, and the
same subject coming back is the same user. The sync writes no password, no role, no
permission, and no user who is not of this issuer. A login another user has
is refused.

The build adds two columns to `UserExternalIdentity`: `deactivatedAt`, when
the directory deactivated the user, and `removedAt`, when they left it. The
setting changes the schema, so it needs a migration, and with it the users
of `users = "login"` are the directory's from then on: the first complete
listing takes out those it does not name. It is refused at build for a
project with a `@tenant` table, and for a `User` table whose key is not a
UUID.

### SCIM 2.0

A server whose environment has `OIDC_SCIM_SECRET` serves SCIM 2.0
(RFC 7643, RFC 7644) at `/scim/v2`, at the root of its origin beside the
API's `/api`. Give the issuer that URL and the secret. The secret is at
least 32 characters, or the server does not start; make one with
`openssl rand -base64 48`. It is the bearer token of these routes alone:
it opens no route of the API, and no user's token opens these. Without
the variable they answer 404.

| Route | Methods |
| --- | --- |
| `/scim/v2/Users`, `/scim/v2/Users/{id}` | `GET`, `POST`; `GET`, `PUT`, `PATCH`, `DELETE` |
| `/scim/v2/Groups`, `/scim/v2/Groups/{id}` | the same, when the schema has a [`@team`](/superschematic/guides/api-routes/#teams) table |
| `/scim/v2/ServiceProviderConfig`, `/ResourceTypes`, `/Schemas` | `GET` |

| A User's attribute | What it is here |
| --- | --- |
| `userName` | the login; required |
| `externalId` | the subject; required, and must be the `sub` of the user's tokens, so map it to that at the issuer |
| `displayName` | the name; without one, `name.formatted`, else `name.givenName` and `name.familyName`, else the login |
| `active` | `false` disables the user |
| `id` | the user's key |

Any other attribute, an email or a title, is accepted and not kept. A list
takes `startIndex`, `count` (100 by default, 200 at most), `attributes`,
`excludedAttributes`, and a `filter` of one `eq` on `userName`,
`externalId`, `displayName` or `id`. `PATCH` takes `add`, `replace` and
`remove`, with a path or without, and `members[value eq "<id>"]`. `DELETE`
of a user takes them out of the directory as above, and later requests for
their id answer 404. There is no bulk, sort, ETag or password change, which
`ServiceProviderConfig` says. An error is a SCIM error body; a login, an
`externalId` or a group's name that is taken is a 409 with `scimType`
`uniqueness`.

### Groups are teams

A group of the directory is a row of the `@team` table, and its members
rows of the `@teamMembers` table: users of the directory's, and other
groups of its. The build adds to the first `directoryExternalId` and to
both `directorySyncedAt`, which marks the row the directory's, and a
`DirectorySync` table, which holds a row only while the sync writes.
The team table needs a text field `name`, which takes the group's
`displayName`, and no other required field without a default. Triggers of
the database refuse any other write of a marked team or of its
members; a route of the API answers 409. A team your app creates is
unmarked: the sync neither reads nor writes it, and it may hold a team of
the directory's as a member. A group whose name a team of yours has is
refused, and one that a row of yours holds with a restricting reference
cannot be deleted.

### `syncDirectory`

For an issuer that sends no SCIM, the API package exports `syncDirectory`,
which reads the directory through a function you write. Run it in a
[job](/superschematic/guides/stacks/#jobs) on a schedule:

```ts
import { syncDirectory } from './generated/api/orders-api';

const result = await syncDirectory(deps, async () => ({
  users: people.map(p => ({ subject: p.sub, login: p.email, name: p.name, active: !p.suspended })),
  groups: groups.map(g => ({ externalId: g.id, name: g.name, users: g.memberSubs, groups: g.childIds })),
  complete: true,
}));
```

```rust
let result = identity::sync_directory(&deps, || async {
    let users = people.iter().map(|p| DirectoryUserEntry {
        name: Some(p.name.clone()),
        ..DirectoryUserEntry::new(&p.sub, &p.email)
    });
    Ok::<_, MyError>(DirectoryListing { users: users.collect(), groups: None, complete: true })
})
.await?;
```

It is there when the API's own database is its `authDb`. It takes the
issuer from the `OIDC_*` variables, so give the job the ones its server
has; it needs no SCIM secret. In a
server or a job of your own, the identity runtime's `syncDirectory` and
`sync_directory` take a store and a sign-in.

| In the listing | What happens |
| --- | --- |
| a user or a group with no row | it is created |
| one that differs from its row | the row is written; nothing is when they agree |
| no entry for a user, or a group, and `complete: true` | the user leaves the directory, the team is deleted |
| no entry, and `complete: false` | nothing |
| no `groups` | the teams stay as they are |

A complete listing is the whole directory: read every page before you
answer, and let a failed read throw. `syncDirectory` then fails and writes
nothing. It does the same for a complete listing that names none of the
users the directory already has here, an empty one among them, which would
disable everyone, and an empty `groups` deletes no team. What your tables
cannot take, such as a login another user has, is passed over and listed in
the result's `refused` beside the counts, and takes no one out.

## 5. The BFF routes

`createOidcAuthRoutes` and `oidc_router` serve the same five routes. Both
refuse to build without a session secret and a redirect URI that is an
`https` or `http` URL. The secret must be at least 16 characters; its SHA-256
is the AES-256-GCM key.

| Route | What it does |
| --- | --- |
| `GET /login` | makes a state, a nonce and a PKCE verifier, seals them in the `<cookie>_tx` cookie for ten minutes, and redirects 302 to the authorization endpoint with `code_challenge_method=S256`. A `return_to` (or `returnTo`) query parameter that is a path, such as `/reports`, is where `/callback` sends the browser; any other, a URL among them, is replaced by `defaultReturnTo`, which is `/` unless you set it |
| `GET /callback` | checks the state against the transaction cookie, exchanges the code at the token endpoint, verifies the access token and the ID token's nonce, seals `{accessToken, refreshToken, idToken, expiresAt}` in the session cookie, and redirects to the `return_to` [on the redirect URI's origin](#where-the-callback-sends-the-browser). An `error` from the issuer, or a missing or stale state, is a 400 JSON error |
| `POST /refresh` | exchanges the session's refresh token and rewrites the cookie with the rotated tokens |
| `POST /logout` | revokes the refresh token at the revocation endpoint, if there is one, ignoring a failure, and clears the cookie |
| `GET /me` | `{authenticated: true, user}` from a Bearer token or the session, refreshing an expired session's access token once; else 401 `{authenticated: false}` |

`/me`'s `user` holds `sub`, `email`, `name`, `workspaceId`,
`workspaceSlug`, `roles`, `permissions` and `scopes`. The cookies are
`HttpOnly`, `SameSite=Lax`, on path `/`; the session cookie lives 30 days.
They are `Secure` unless the redirect URI is `http://localhost` or
`http://127.0.0.1`, which `cookieSecure` (`cookie_secure` in Rust)
overrides. With `discovery`, a route that needs the document while it cannot
be read answers 503 and leaves the session as it was.

### Where the callback sends the browser

`return_to`, `defaultReturnTo` and, in the sign-in routes of the next
section, `refusalReturnTo` are paths on the origin of the redirect URI, which
is where the issuer sent the browser. The callback answers the full URL: with
the redirect URI `https://app.example.com/auth/callback`, a `return_to` of
`/reports` is a redirect to `https://app.example.com/reports`. No header of
the request decides the origin, and no `return_to` leaves it.

An API on [a site's own origin](/superschematic/guides/static-sites/#one-origin)
is reached under `/api/<service>`, so its redirect URI has that path, and a
`return_to` is a path of the whole origin:

| With the redirect URI `https://app.example.com/api/people-api/auth/callback` | The browser goes to |
| --- | --- |
| `return_to=/reports` | `https://app.example.com/reports`, a page of the site |
| `return_to=/api/people-api/oauth/consent?request=7` | that route of the API |

Start the login on the redirect URI's host. The cookie of a login in progress
belongs to the host that set it, so a login begun at `http://127.0.0.1:5173`
with a redirect URI on `http://localhost:5173` is refused at the callback.

## Sign in with Google and keep the built-in sessions

There are two ways to let an outside issuer sign people in. Choose by who
your API's sessions and permissions belong to:

| | `auth_provider = "oidc"` | The sign-in routes of this section |
| --- | --- | --- |
| What a request carries | the issuer's access token, as a Bearer token or in the session cookie | your own session cookie, or an API key |
| The access token must be | a JWT for your client, `typ: at+jwt` | anything: it is neither read nor kept |
| Permissions come from | the token's claims | the roles in your database |
| API keys, and OAuth for MCP clients | no | yes |
| Signing out, or disabling a user | the issuer's token stays good until it expires; with `users` set, a disabled user is refused at once | ends the session at once |
| Fits | an issuer of your own that puts permissions in its tokens | Google Workspace, Okta, or any issuer that you need only to say who a person is |

Google's documentation describes its access tokens as tokens to send to
Google's APIs, and promises no JWT for your API, so Google takes the second
way.

The sign-in routes work in a project that keeps the default auth provider
and [the built-in users and sessions](/superschematic/guides/users-and-sessions/).
Leave `auth_provider` unset: `[extension.oidc]` and the `OIDC_*` variables do
not configure these routes, and the options in your entrypoint do. In a server
that a [stack](/superschematic/guides/stacks/) generates, two manual routes
of the API [hand their requests to these](#mount-them-in-a-typescript-server).

These routes are tested against an issuer the tests play. They have not been
run against Google, Okta or Entra.

### Register the client

In the Google Cloud console, create an OAuth client of type "Web
application" and add the URL of your callback as an authorized redirect
URI, such as `https://app.example.com/auth/google/callback`. Google compares
it exactly, takes no wildcard and no fragment, and asks for `https`, except
on localhost. Register `http://localhost:3000/auth/google/callback` too if
you sign in on your machine. For Google Workspace alone, set the consent
screen's audience to internal; keep `allowedDomains` as well, which is your
server's own check.

### Declare the routes

```ts
@userSessions({ passwords: false, apiKeys: true, oauth: true })
```

on the API's operations keeps the session, API key and MCP OAuth routes and
serves no route that takes a password. See
[Users and sessions](/superschematic/guides/users-and-sessions/).

### Mount them in a TypeScript server

```ts
import { createOidcSignInRoutes, googleOidc } from '@superschematic/http-runtime/oidc';

const identity = identityService({ store, config });

app.route('/auth/google', createOidcSignInRoutes({
  ...googleOidc({
    clientId: process.env.GOOGLE_CLIENT_ID!,
    clientSecret: process.env.GOOGLE_CLIENT_SECRET!,
    redirectUri: 'https://app.example.com/auth/google/callback',
    allowedDomains: ['example.com'],
  }),
  sessionSecret: process.env.SIGN_IN_SECRET!,
  identity,
}));
app.route('/', buildRouter(implementations, { identity }));
```

`identityService` and `buildRouter` are the API package's, and `identity` is
one service, given to both. `sessionSecret` seals the cookie of a login in
progress: make one with `openssl rand -base64 48`, and give every instance
the same. The path is yours, as long as the redirect URI is the callback's
public URL and no route of the API has it. For an API on
[a site's own origin](/superschematic/guides/static-sites/#one-origin), that
URL has the API's path on the site:
`https://app.example.com/api/people-api/auth/google/callback`.

Point your sign-in button at `/auth/google/login?return_to=/reports`, with the
API's path on the site before it if it has one. `return_to` is a path of the
whole origin, so `/reports` is the site's page
([more](#where-the-callback-sends-the-browser)).

The server a stack generates mounts the API's own routes alone, so declare
the two there and hand each to these:

```ts
@rest(HttpMethod.GET, "auth/google/login")
@publicRoute
@rateLimit({ requestsPerMinute: 30 })
@manualRouteRegistration
startSignIn(): string {
  throw new Error("schema declaration only");
}
```

```ts
export const createManualRoutes: ManualRoutesConstructor = deps => {
  const routes = new Hono().route('/api/auth/google', createOidcSignInRoutes({ /* as above */ }));
  return { startSignIn: c => routes.fetch(c.req.raw), finishSignIn: c => routes.fetch(c.req.raw) };
};
```

[`examples/workspace-sign-in`](https://github.com/parable-work/superschematic/tree/main/examples/workspace-sign-in)
is a whole project that does so, with its tests.

| Route | What it does |
| --- | --- |
| `GET /login` | makes a state, a nonce and a PKCE verifier, seals them in the `oidc_session_tx` cookie for ten minutes, and redirects 302 to the issuer. A `return_to` that is a path, such as `/reports`, is where `/callback` sends the browser; any other, a URL among them, is replaced by `defaultReturnTo`, which is `/` unless you set it |
| `GET /callback` | checks the state against the cookie, exchanges the code, verifies the ID token, decides the user, starts a session of the identity service, sets its session cookie, and redirects to the `return_to` [on the redirect URI's origin](#where-the-callback-sends-the-browser) |

The ID token must have a signature of an accepted algorithm by a key of the
issuer's, its `iss`, your client in `aud`, the login's nonce, `exp` and
`iat`. `azp` must be your client when the token has one, and a token with
several audiences must have one. From then on the session is the service's
own: its lifetime, its `me` and `logout`, and the list of a user's sessions
are the built-in ones. Signing out ends it, and does not sign the person out
of Google. Leave the session cookie's `sameSite` at `Lax`: with `Strict` the
browser holds the cookie back on the page it reaches from Google.

### Decide the user

The ID token must have an `email` and an `email_verified` of the boolean
`true`. Then:

1. `allowedDomains` holds the account to your domains. For Google it is
   checked against the token's `hd` claim, the Workspace domain, and an
   account with no `hd` is refused: Google documents that the domain of an
   address alone does not show that the organization manages the account. For
   another issuer it is checked against the domain of the address. A
   subdomain is a domain of its own.
2. `resolveUser(claims)` answers the id of the user, or `null` to refuse
   them. Without it, the user is the one whose login is the address, and
   nobody is created.

Google signs in anyone with an account, so the routes refuse to build for it
with neither.

`superschematic identity bootstrap` makes
[the first user](/superschematic/guides/users-and-sessions/). To create each
person of the domain at their first sign-in, say so in `resolveUser`:

```ts
resolveUser: async ({ email, name }) => {
  const known = await identity.userOfLogin(email);
  if (known) return known;
  // An empty hash is a user no password signs in.
  const user = await identity.store.createUser({ login: email, name: name ?? email, passwordHash: '', at: new Date() });
  return user.id;
},
```

A new user has no role until someone grants one. Google asks an app to know
an account by `sub`, which never changes, and not by the address, which may.
Finding users by address fits a Workspace whose administrators decide who
has which address. Otherwise keep `claims.sub` in a table of yours and look
the user up by it.

Somebody may have been
[invited to a row](/superschematic/guides/sharing/#when-an-invitation-is-claimed) by the address. Call
`await identity.claimInvitations(user.id, email)` before you answer their id,
since a new user's address is not confirmed yet. The routes take only an address
whose `email_verified` is `true`. A user made here is no guest unless you pass
`guest: true` to `createUser`.

### What a refusal answers

A refusal is JSON, `{ error, error_description }`, and no session starts:

| Status and `error` | When |
| --- | --- |
| 400 `invalid_request`, `invalid_state` | the state or the code is missing, or the state is stale or another login's |
| 400 `authorization_failed` | the issuer answered an error, as when the person cancels |
| 401 `authentication_failed` | the code was not exchanged, or the ID token does not verify |
| 403 `access_denied` | no verified address, a domain that is not allowed, no user, or a user who is disabled or waits for approval |
| 503 `service_unavailable` | the discovery document or the JWKS cannot be read |

The person is at the callback because the issuer sent their browser there,
so give them a page instead: `refusalReturnTo` (Rust `refusal_return_to`),
a path on the redirect URI's origin. For an API on a site's own origin, that
is a page of the site.

```ts
createOidcSignInRoutes({
  // as above
  refusalReturnTo: '/sign-in',
})
```

A refused callback then redirects 302 to
`https://app.example.com/sign-in?signin_error=access_denied&signin_reason=no_user`,
clears the cookie of the login in progress, and starts no session. `signin_error` is
the `error` of the table. `signin_reason` comes with `access_denied`:

| `signin_reason` | Why |
| --- | --- |
| `no_email`, `email_not_verified` | the account has no address, or the issuer has not verified it |
| `domain_not_allowed` | the account is of none of `allowedDomains` |
| `no_user` | no user has the address, or `resolveUser` refused the account: ask an administrator to add them |
| `pending_approval` | the user waits for approval |
| `disabled` | the user is disabled, or the identity service refused them a session for another reason |

The parameters join the path's own query. With a hash router, name the
route, `/#/sign-in`, and they join the route's:
`/#/sign-in?signin_error=...`. `GET /login`, and a failure of your own
server's, still answer JSON.

### In a Rust server

```rust
use superschematic_http_runtime::oidc::{
    google_oidc, oidc_sign_in_router, GoogleOidc, IdentitySessions, OidcSignInFlow, ReqwestOidcTokenClient,
};

let mut google = google_oidc(GoogleOidc {
    client_id,
    client_secret,
    redirect_uri: "https://app.example.com/auth/google/callback".to_string(),
    allowed_domains: Some(vec!["example.com".to_string()]),
});
google.oidc.session_secret = Some(sign_in_secret);

// service is the Arc<identity::Service> your IdentityAuthenticator has.
let client = Arc::new(ReqwestOidcTokenClient::new(None)?);
let flow = OidcSignInFlow::new(google, Arc::new(IdentitySessions(service)), None, client)?;
let app = app.nest("/auth/google", oidc_sign_in_router(Arc::new(flow)));
```

It needs the features `server`, `identity` and `http-client`. The third
argument is an `OidcUserResolver`, `resolveUser`'s counterpart. An identity
service of your own implements `OidcSessions`.

### Another issuer

In place of the preset, give the options it sets:

```ts
createOidcSignInRoutes({
  issuerUrl: 'https://example.okta.com',
  discovery: true,
  algorithms: ['RS256'],
  clientId, clientSecret, redirectUri, sessionSecret,
  scopes: ['openid', 'email', 'profile'],
  allowedDomains: ['example.com'],
  identity,
})
```

The issuer must put `email` and `email_verified` in the ID token. Okta
documents both for the `email` scope. Microsoft Entra ID documents no
`email_verified` among its ID token's claims, so its sign-ins are refused
unless your tenant adds one that is the boolean `true`. An issuer whose
`iss` ends in `/` does not verify, since the trailing `/` of `issuerUrl` is
trimmed.

## 6. The Perceptions client

`PerceptionsClient` is a read-only client of a Perceptions REST API: a
service, outside superschematic, that lists a workspace's concepts and
answers queries over them. Each call takes the user's access token, which
needs the `perceptions:read` scope, and sends it as a Bearer token to
`<apiBaseUrl>/api/v1/perceptions` (`pathPrefix` changes that):

| TypeScript | Rust | Request |
| --- | --- | --- |
| `list(token)` | `list` | `GET /api/v1/perceptions` |
| `schema(token, concept)` | `schema` | `GET …/{concept}/schema` |
| `query(token, concept, input)` | `query` | `POST …/{concept}/query`, with `q`, `ids`, `filters` (`eq`, `in`, `contains`), `columns`, `sort` and `level` |
| `searchOptions(token, concept, …)` | `search_options` | a query shaped for a dropdown or typeahead |
| `hydrateByIds(token, concept, ids)` | `hydrate_by_ids` | queries by id in batches of 200 and indexes the rows by the concept's id column |

A non-2xx answer throws `PerceptionsClientError` with its status and code.
`createOidcPerceptionsClient` and `oidc_perceptions_client` take the API's
origin from `OIDC_API_URL`, else derive it from the issuer URL by dropping a
trailing `/api/oauth` or `/oauth` (`deriveApiBaseUrlFromIssuer`).

A Perceptions API whose concepts are the workspace's people is one source
of [`syncDirectory`](#syncdirectory). The columns are the workspace's own,
so the function names them, and the job brings a token of its own with the
`perceptions:read` scope:

```ts
import type { DirectoryUserEntry } from '@superschematic/http-runtime/identity';
import { createOidcPerceptionsClient, syncDirectory } from './generated/api/orders-api';

const client = createOidcPerceptionsClient(process.env);

await syncDirectory(deps, async () => {
  const users: DirectoryUserEntry[] = [];
  let cursor: string | undefined;
  do {
    const page = await client.query(token, 'person', { columns: ['sub', 'email', 'name'], limit: 200, cursor });
    for (const row of page.rows) {
      users.push({ subject: String(row.sub), login: String(row.email), name: String(row.name) });
    }
    cursor = page.nextCursor ?? undefined;
  } while (cursor);
  return { users, complete: true };
});
```

See [Authentication and permissions](/superschematic/guides/auth-and-permissions/)
for how a principal's permissions gate routes, and
[keyauth](/superschematic/guides/keyauth/) for the other official
`AuthProvider`.
