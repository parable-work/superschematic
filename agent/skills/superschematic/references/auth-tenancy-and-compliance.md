# Auth, permissions, multi-tenancy, and compliance

Read this when configuring sign-in, roles, API keys, OAuth 2.1, keypair auth, multi-tenancy, row-level access, audit chains, erasure, conformance tracing, or `@envVars`.

## Users, roles, API keys, OAuth, and keyauth

- **Permissions on operations:** `extends Authenticated`, `@auth`, `@requirePermission([...])`, `@publicRoute`.
- **Built-in user model:** `implements User<{ login }>` on a DB table + `@userSessions` on an API class. Seed default roles with `@seedRoles([{ name, permissions }])` on `UserRole`. Custom SQL table/column names apply via `User<{ session?, credential?, apiKey?, oauthClient?, oauthGrant?, oauthCode?, oauthToken? }>` and `UserRole<{ grant?, proposal? }>`.
- **Two-person role review:** `implements UserRole<{ review: { permission } }>` served by `@userAdministration`.
- **Caller stamping:** `createdBy`, `updatedBy`, `deletedBy` are stamped automatically via `Deps.orm` / route `ctx` — do not call `.as(ctx.principal)` or `WithUserID` by hand. Jobs and workers write as `deps.orm.asSystem()` / `orm.AsSystem(ctx)` (`outputs.sql.systemActor`).
- **API keys (D114):** `@userSessions({ apiKeys: true })` adds `createApiKey`, `listApiKeys`, `rotateApiKey`, `revokeApiKey`. Bind with `allowedOrigins` / `allowedAddresses`; keys carry `Authorization: Bearer key_...` and optional permission subsets (narrow routes by creating a dedicated agent user/role).
- **OAuth 2.1 for MCP connectors (#695):** `@userSessions({ oauth: true })` on a TypeScript or Rust API serving MCP (Go refuses it) turns the API into its own OAuth 2.1 authorization server (discovery, consent page, narrowed grants) — do not place an IdP in front of it.
- **An outside OpenID Connect provider (`guides/oidc/`, #1195):** set `auth_provider = "oidc"` with `[extension.oidc]` (`issuer_url`, `jwks_url`, `client_id`, `scopes`, `allowed_workspaces`, `role_permission_prefix`, `auth_route_prefix`, ...) in `superschematic.toml` in place of the built-in user model. TypeScript and Rust servers get a generated `auth-provider.ts` / `src/auth_provider.rs` (token verifier, sign-in routes, session cookie) configured from `OIDC_*` environment variables (`OIDC_CLIENT_SECRET`, `OIDC_SESSION_SECRET`, ...); Go gets no OIDC verification. The extension refuses an unknown key.
- **Local sign-in limits:** the identity config's `rateLimits: { enabled?, perMinute? }` (in `<API>_IDENTITY`) relaxes the session routes' limits for local testing; only the local platform accepts it and only TypeScript servers honor it (Go and Rust refuse to start with it, #1065).
- **Keypair auth (`guides/keyauth/`):** set `auth_provider = "keyauth"` with `[extension.keyauth]` in `superschematic.toml` and `@publicKeyBindings()` from `@superschematic/keyauth` for `Authorization: KeySig v1, ...` (Ed25519 / BIP-340 Schnorr) and stateless `X-Identity-Voucher` JWS; pair SDK request-signer hooks with `withKeypairSigner`.

## Row-level access & multi-tenancy

- **Per-record audience (`guides/api-routes/#per-record-access`):** `@audience<Doc>({ owner: "ownerId", inheritFrom: "folder", agents: "readOnly" })` enforces visibility on every repository read and cross-table search (not `@query`/raw SQL). Add `levels: ["read", "comment", "edit"]` for Google-Docs-style sharing: `audienceNamed` reads, `audienceComment` comments and proposes, `audienceEdit` updates; a reader's write is a 403 with `details.needs`; `sharePermission` lets non-owners share (#1324). Add `queue:` for wide parent-child trees (#734). External callers reach rows via `@accessGrants`; views reveal `Encrypted<T>` fields with `@decrypted({ permission })` and record reveals via `@accessLog` (D156).
- **Row-level multi-tenancy (#923, `guides/multi-tenancy/`):**
  - DB schema: `@tenant({ hostField })` (UUID key), empty `@tenantMembers()`, `@tenantScoped()`, `@tenantGlobal()`, and `tenancy: { table, defaultScoped }` in DB `schema.config.ts`.
  - API schema: `tenancy: { resolve: "host" | "path-prefix" | "issuer-claim", failClosedOnUnknownHost?, issuerClaim? }` in API `schema.config.ts`.
  - Generated stack enforces `tenant_id`, composite keys/FKs, forced Postgres RLS (`SET LOCAL app.tenant_id` / `app.tenant_bypass`), opaque `TenantContext` across Go/TS/Rust, per-tenant role/member revocation (403), tenant-namespaced `MemoryStore` and `Bucket`, single-tenant queue batches, and `PublicDeps` on `@publicRoute({ allowTenantGlobalDb: true })`.
  - Every `@query` touching a `@tenantScoped` table must place `:tenant(alias)` in `WHERE`/`ON`. Adding/removing `@tenantScoped` emits RLS hazards requiring `--allow`.

## Audit chains, cross-store erasure, and conformance tracing

- **Tamper-evident audit logs & signed receipts (#925, `guides/audit-chain/`):** mark append-only tables `@auditChain<T>({ scopeField?, signingKeyEnv?, retentionDays? })` or `@accessLog({ chained: true, ... })`. Generates `seq`/`prevHash`/`entryHash`, immutability triggers, serialized `append`/`verifyChain`/`exportChain`, and offline verification via `superschematic audit verify <export.json> --pubkey <key>`. `Approvals` supports non-overridable `floorFrom` and Ed25519 `receipts: { table, recordRefusals?, signingKeyEnv? }` (also on `@versionGraph`).
- **Cross-store erasure (#926, `guides/cross-store-erasure/`):** `@erasureRoot({ approval?, settleDelaySeconds?, retentionExempt? })` + four empty control classes `@erasure("requests" | "manifests" | "servingLeases" | "work")` + `@erasureOperations(Root)` (never `@publicRoute`). Derives a deterministic leaf-to-root `ErasureGraph`, refuses unlisted retention-bound tables (`@accessLog`/`@auditChain`), generates `SSE01` (`403 root_fenced`) triggers, `ServingWriteGuard` leases, and a crash-resumable staged executor across Go/TS/Rust.
- **Runtime conformance tracing (#928, `guides/runtime-conformance/`):** opt-in via `outputs.api.conformanceTrace: true` / `outputs.sql.conformanceTrace: true`. Activate in tests with `SUPERSCHEMATIC_CONFORMANCE_TRACE=<path>`, check with `superschematic conformance check <schemas> --trace <file>`, or export TLC models via `conformance export-tla`.

## Environment variables

- A service's config is the leaf `@envVars` class (extending any shared `@envVars` classes like `FieldKeys`); two unrelated `@envVars` classes fail the load. Compose reusable traits via `implements Trait<WorkerEnv>, Trait<Partial<DeployEnv>>` (D120). Settings changeable without restart use `Runtime<T>` (D129). Type fields with enums, built-in scalars (`Network.Port`, `Network.Uri` for DB/Redis/local endpoints, `Network.Url` for public HTTP(S) URLs, `Temporal.Seconds`), and `Secret<Validate<string, { minLength: 32 }>>` for signing/encryption secrets rather than plain `string`.
