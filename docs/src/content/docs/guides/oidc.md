---
title: OpenID Connect sign-in (oidc)
description: Accept ES256 access tokens from an OpenID Connect / OAuth 2.1 issuer, and sign a browser in through backend-for-frontend routes that keep the tokens in an encrypted HTTP-only cookie, in TypeScript and Rust servers.
sidebar:
  order: 4.65
---

The official `oidc` extension (`extensions/oidc`, linked in the installed
`superschematic` binary) is an `AuthProvider` that lets a TypeScript or Rust
API accept users an external OpenID Connect / OAuth 2.1 issuer signs in, in
place of the core's own user model (#1195). It has three parts:

- a token verifier that checks an ES256 JWT against the issuer's JWKS,
  locally, and turns its claims into the request's `Principal`;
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
| `[extension.oidc]` in `superschematic.toml`, decoded strictly | discovery of the issuer's endpoints from `/.well-known/openid-configuration`: the runtimes call fixed paths under the issuer (below) |
| ES256 access-token and ID-token verification against the issuer's JWKS, in TypeScript and Rust | an algorithm other than ES256 |
| the BFF routes and the encrypted session cookie, in TypeScript (Hono) and Rust (Axum) | a Go OIDC verifier: a Go server renders through the provider but checks no token (below) |
| a generated `auth-provider.ts` and `src/auth_provider.rs` per API package, and the OpenAPI document's security schemes | mounting: your entrypoint wires the authenticator and mounts the routes |

## 1. Enable oidc in `superschematic.toml`

Set the naming file's
[`auth_provider`](/superschematic/reference/naming/#auth_provider) to
`"oidc"` and configure `[extension.oidc]`. A key the extension does not
know, a URL that is not `http://` or `https://`, an empty or duplicated
scope, or a negative leeway fails config loading.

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
| `jwks_url` | `<issuer_url>/jwks` | The JWKS the verifier fetches signing keys from. |
| `client_id` | `""` | The OAuth client; every token's `aud` must include it. |
| `scopes` | `["openid", "profile", "email"]` | The scopes `/login` asks for. |
| `leeway_seconds` | `60` | Clock skew allowed on `exp`, `nbf` and `iat`. |
| `allowed_workspaces` | `[]` | When non-empty, a token must carry a `workspace_slug` (or `tenant`) or `workspace_id` claim in the list, else the request is refused 403. |
| `include_roles_in_permissions` | `true` | Adds each entry of the token's `roles` claim to the principal's permissions. |
| `role_permission_prefix` | `""` | Prefixes each role added that way, so `role:admin` for `admin`. |
| `session_cookie_name` | `oidc_session` | The encrypted session cookie. The login transaction's cookie is `<name>_tx`. |
| `auth_route_prefix` | `/auth` | Where the generated code says the BFF routes belong (`OIDC_CONFIG.authRoutePrefix`); you mount them there. |

The values are compiled into the generated files. Each runtime reads
overrides from the environment at start (below), so a deployment can set
the issuer, client and secrets without a rebuild.

### What the issuer must serve

The runtimes call these paths under `issuer_url` and nothing else:

| Path | Used by |
| --- | --- |
| `/jwks` (or `jwks_url`) | the verifier, for the ES256 public keys (`kty: EC`, `crv: P-256`) by `kid` |
| `/authorize` | `/login`'s redirect |
| `/token` | `/callback` (`authorization_code`) and `/refresh` and `/me` (`refresh_token`), form-encoded; with a client secret, as HTTP Basic |
| `/revoke` | `/logout`, best effort, with `token_type_hint=refresh_token` |

### What a token must carry

The verifier reads a compact JWS whose header has `alg: ES256` and a `kid`
the JWKS holds. An access token's `typ` must be `at+jwt` or
`application/at+jwt`; an ID token's must be `JWT` or absent. It then checks `iss`
against `issuer_url`, `aud` against `client_id`, and `exp`, `nbf` and `iat`
within the leeway, and requires `sub`. Each failure is a 401 naming the
check; a JWKS it cannot fetch is a 503.

A verified access token becomes a `Principal` of kind `user` whose subject
is `sub`, whose permissions are the `permissions` claim plus the `roles`
claim when `include_roles_in_permissions` is on, and whose `claims` are the
token's payload. A `grant` claim becomes the principal's credential, of
kind `oauth`. `@requirePermission` and the API's other permission checks
read those permissions as they read any authenticator's.

## 2. What the build generates

With `auth_provider = "oidc"`, each TypeScript API package gains
`auth-provider.ts`, exported from its index, and each Rust API crate gains
`src/auth_provider.rs`, declared in its `lib.rs`. The provider sets the
API's identity runtime off: the user model's session and administration
routes are not served, since the issuer owns sign-in.

The OpenAPI document gains two security schemes and a top-level
requirement of the first:

- `OidcBearer`, HTTP `bearer` with format `JWT`;
- `OpenIDConnect`, pointing at `<issuer_url>/.well-known/openid-configuration`,
  present when `issuer_url` is set.

A Go API package still builds: the provider's Go templates delegate the
principal and permission checks to the HTTP runtime's `session` package,
but nothing in the Go runtime verifies an OIDC token, so a Go server needs
a middleware of its own that puts the caller on the request context.

## 3. Wire a TypeScript server

`auth-provider.ts` exports `OIDC_CONFIG`, the compiled values, and:

| Export | What it does |
| --- | --- |
| `oidcConfigFromEnv(env, overrides)` | `OIDC_CONFIG` with `OIDC_ISSUER_URL`, `OIDC_JWKS_URL`, `OIDC_CLIENT_ID`, `OIDC_CLIENT_SECRET`, `OIDC_REDIRECT_URI`, `OIDC_SESSION_SECRET`, `OIDC_SCOPES` (space- or comma-separated) and `OIDC_ALLOWED_WORKSPACES` (comma-separated) from `env` laid over it, then `overrides` |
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

## 5. The BFF routes

`createOidcAuthRoutes` and `oidc_router` serve the same five routes. Both
refuse to build without a session secret and a redirect URI. The secret must
be at least 16 characters; its SHA-256 is the AES-256-GCM key.

| Route | What it does |
| --- | --- |
| `GET /login` | makes a state, a nonce and a PKCE verifier, seals them in the `<cookie>_tx` cookie for ten minutes, and redirects 302 to `<issuer>/authorize` with `code_challenge_method=S256`. A `return_to` (or `returnTo`) query parameter that is a path on this origin is where `/callback` sends the browser; any other is replaced by `/` |
| `GET /callback` | checks the state against the transaction cookie, exchanges the code at `<issuer>/token`, verifies the access token and the ID token's nonce, seals `{accessToken, refreshToken, idToken, expiresAt}` in the session cookie, and redirects to the `return_to`. An `error` from the issuer, or a missing or stale state, is a 400 JSON error |
| `POST /refresh` | exchanges the session's refresh token and rewrites the cookie with the rotated tokens |
| `POST /logout` | revokes the refresh token at `<issuer>/revoke`, ignoring a failure, and clears the cookie |
| `GET /me` | `{authenticated: true, user}` from a Bearer token or the session, refreshing an expired session's access token once; else 401 `{authenticated: false}` |

`/me`'s `user` holds `sub`, `email`, `name`, `workspaceId`,
`workspaceSlug`, `roles`, `permissions` and `scopes`. The cookies are
`HttpOnly`, `SameSite=Lax`, on path `/`; the session cookie lives 30 days.
They are `Secure` unless the redirect URI is `http://localhost` or
`http://127.0.0.1`, which `cookieSecure` (`cookie_secure` in Rust)
overrides.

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

See [Authentication and permissions](/superschematic/guides/auth-and-permissions/)
for how a principal's permissions gate routes, and
[keyauth](/superschematic/guides/keyauth/) for the other official
`AuthProvider`.
