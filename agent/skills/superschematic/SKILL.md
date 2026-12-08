---
name: superschematic
description: Build backends with superschematic by declaring them in schema files (.schema.ts), not by writing SQL, migrations, validation, DTOs, routes, auth checks, OpenAPI or clients. The compiler generates Postgres and SQLite DDL, migration plans, repositories, validated servers in Go, TypeScript or Rust, OpenAPI, SDKs in four languages, MCP tools and deploys. Use whenever a project has a superschematic.toml or schema.config.ts, or the task is to add or change a type, table, field, route, permission, row access rule, user model, job, queue, search, notification, agent run, bucket, memory store, site or environment in such a project, or to start a new one.
---

# superschematic

superschematic is a schema compiler. You describe a service once, in a
schema, and `superschematic build` generates every layer that would
otherwise restate it. Your job in a superschematic project is to **say
what you want in the schema and write only the code the schema cannot
say**.

## The rule

Before you write code, ask whether a declaration says it. It usually
does. You never write, edit or duplicate:

- SQL DDL or migrations: the DB schema is the table; `migrate plan` diffs
  two versions of it.
- Report SQL as raw strings on the pool: an aggregate, a time series or a
  joined list is a `@query<Params, Row>({ sql })` in the DB schema, which
  the Go, TypeScript and Rust ORMs run, on Postgres and SQLite, as a typed
  function (`orm.queries.<name>(params)`), its
  rows decoded. Run `superschematic queries verify schemas/services/<db>`
  after changing one, a table or projection one reads, or a constant one
  interpolates: it prepares each on Postgres, and on SQLite when the
  service lists it, and writes `queries.lock`, which `check` and `build`
  require current. A query whose SQL only Postgres takes (`ANY`, a
  `::uuid[]` cast) says `dialects: ["postgres"]`.
- The same SQL twice: reports that share a filter interpolate it,
  `` sql: `SELECT ... WHERE ${DASHBOARD_FILTER} GROUP BY 1` ``, a `const`
  string or a template literal of such constants in the schema file or
  one it imports. `+` and calls are refused. A report of one row takes
  `returns: "one"` (`const totals = await orm.queries.dashboardTotals(f)`,
  no `[0]` and no `!`), or `"optional"` for the row or `null`.
- Validation: a field's scalar type and `Validate<T, {...}>` are checked
  by every generated decoder, server and SDK alike. Never re-check in a
  handler what a constraint can say.
- Request and response types, DTOs or mappers between layers: the types
  are generated in Go, TypeScript, Python and Rust.
- The handler that reads, lists, creates, updates or deletes a table's
  rows through `@source` views: mark the method `@tableOperation()` and
  the TypeScript, Go and Rust servers serve it from the repositories, in
  one transaction and as the caller.
- The check that a row is the caller's: `@tableOperation({ by:
  ["ownerId"] })` keeps a read, a list, an update and a delete to the
  rows one of the named members holds the caller in, and sets them on a
  create.
- A filter in every read that hides a row from callers who may not see
  it: `@audience` on the table (below).
- Routing, argument decoding, 400s, auth and permission checks, rate,
  body and time limits, pagination plumbing, a list's filter parsing,
  webhook signature checks.
- OpenAPI, SDKs, MCP tool documents, env-var loaders, server entrypoints,
  Dockerfiles, deploy scripts, CI.
- Anything under the output root, `<schemas-root>/dist/`: it is rewritten
  on every build.
- Joins to read related rows, or stitching them together in code: a
  repository read includes relations (`include: { category: { include:
  { parent: true } } }`, Go's nested `Fields`), selects members, and a
  filter reaches through a to-one relation (`{ category: { parentId: {
  in: ids } } }`, `anyOf` for an OR, `allOf` to AND two OR groups); a
  flat list is a `@projection`, which the Go, TypeScript and Rust ORMs read
  through a repository of its own (`deps.orm.transactionListRow.findPage(...)`), with
  `searchText` over its source's `@searchField`s; one too costly to
  compute per read is `materialized: true`, which `refresh()` recomputes,
  not a materialized view in `@rawSql`.

You do write:

- the body of each operation that is not a `@tableOperation`, against
  the generated interface (`Constructor`, `Implementations`, `Deps` in
  Go; the same names in TypeScript and Rust);
- ownership checks behind `@requireOwnership`;
- `@virtual` fields of a view, job bodies, worker handlers, and the
  handler of a `@manualRouteRegistration` operation;
- tests.

`superschematic catalog capabilities` maps each thing a backend needs to
its declaration, what is generated and what is left for you. Read it when
you are not sure how to say something.

## The model

A **schemas root** holds `superschematic.toml` (the naming file),
`tsconfig.base.json` and `services/`. Each service is a directory:
`schema.config.ts` (its name, kind and `outputs`) and `src/*.schema.ts`.
Output goes to `<schemas-root>/dist`.

The **kind** decides what a class means:

| Kind | A class is | Imports | Generates |
| --- | --- | --- | --- |
| `General` | a plain type shared by services; with `@envVars`, a service's settings | `@superschematic/schema`, `superscalar` | types, env loader |
| `DB` | a table | `+ @superschematic/db` | SQL, Go ORM, TypeScript and Rust repositories, types |
| `API` | a request or response type; with `@source(Table)` a view of a table; a class of methods is an operation set | `+ @superschematic/api` | types, server, OpenAPI, SDKs |
| `Stack` | the stack, a server, a database or an environment | `@superschematic/stack` | entrypoints, `environment.json`, CI |
| `MemoryStore` | with `@channel` or `@key`, a channel or a key of a Redis or Valkey store that replicas share and can lose; its fields are the name's parts | `@superschematic/memory-store`, `superscalar` | typed definitions per language |
| `Tasks` | with `@task`, one unit of the work a commit needs: a command, the tracked files it reads (`inputs`), the outputs of other tasks it reads (`uses`), the tasks it only waits for (`after`) and the outputs it writes; with `@tasks`, the defaults of every task (D203) | `@superschematic/tasks` | the task file a forge reads, installed at `outputs.tasks.install` and held current by `tasks --check`; `tasks plan <commit>` gives each task an input key |
| `Bucket`, `Site` | config only: a file bucket, a static front end | | |

Schema classes are `abstract`. An operation's body is
`throw new Error("schema declaration only")`: nothing runs it, the
compiler reads the declaration. An API reaches a DB through `authDb`, a
DB `dependencies` entry or `@source`; another API through `calls`; a
bucket through `buckets`; a memory store through `memoryStores`, and
`rateLimitStore` to share its `@rateLimit` budgets across replicas. A
memory store never holds a fact: every key expires, and the code keeps a
path for when the store is unavailable. A key is a counter, a claim, or a
set whose members each expire (`@key({ use: "set", ttlSeconds, maxMembers
})`), for presence such as who has a page open.

## The loop

1. **Pick the service and kind.** A new table goes in a DB schema, a new
   route in an API schema, a type several services share in a General one.
2. **Edit the schema.** Choose a scalar for every field first
   (`superschematic catalog scalars`): `Contact.Email`, not `string` plus a
   pattern. Then wrappers and decorators (`superschematic catalog
   decorators`).
3. **Check, then build.** From the directory holding `schemas/`:
   ```sh
   superschematic check --json                        # load and verify in tens of milliseconds; writes no code
   superschematic check --watch --json schemas/services  # re-check what each edit affects, one document per line
   superschematic build-all schemas/services          # every service, in dependency order
   superschematic build --with-deps schemas/services/shop-api  # one service and what it needs
   ```
   Check after every schema edit; build when the schemas check clean and
   you need the generated code.
4. **Read the error.** Check and build errors name the field and say the fix, often
   with the decision record behind it (`(D34)`). Change the schema as the
   message says; don't work around it in code. When output surprises you,
   `superschematic build <dir> --emit-ir | jq` shows what the generators were
   given.
5. **Implement what was generated.** `build --scaffold` (or a stack's
   build) writes a missing implementation: Go at `go/<service>`,
   TypeScript at `typescript/<service>`, Rust at `rust/<service>`, beside
   the schemas root. Each method answers 501 until you fill it. Compile
   errors after a schema change point at exactly the code to follow. The
   build never writes a scaffolded package again: when it warns that one's
   `package.json` or `Cargo.toml` lacks a dependency, as a site's after a
   new `calls` entry, add the line the warning names; when it warns that a
   site's build script skips the type-check, change the script as it
   says. Make a branded scalar value with
   `parse<Scalar>Strict` or `normalize<Scalar>Strict` from the types
   package the implementation depends on, never with a cast.
6. **Test.** `superschematic stack dev schemas/services/<stack>` runs the
   whole stack locally, with Postgres in Docker and migrations applied. A
   site whose config names `site.dev` runs its dev server there, with its
   APIs under `/api/<service>` on the site's origin; `--build-sites`
   builds it as a deploy does. For a deploy to serve a site and its APIs
   on one origin too, as a cookie session wants, add `origins: [{ site,
   apis }]` to `@stack` rather than setting `trustedOrigins`, CORS or
   `cookie.domain`. Run the language's own tests against the generated
   SDKs.
7. **Changing a table that holds data?** `superschematic migrate plan
   schemas/services/<db> --from-ref origin/main` plans expand and contract
   steps with their hazards. Show the hazards to the user. With no
   checkout, as in a runtime environment, `migrate plan --documents
   <db's .schema.json files> --from <model>` plans from the documents
   `format --to=json` writes and the model `superschematic-migrate status
   --model` prints.

## Choices that matter

- **Scalars before constraints, constraints before code.** A superscalar
  type brings parsing, normalizing (an email is trimmed and lowercased),
  the check and the SQL type everywhere. `Validate` adds ranges, lengths
  and patterns. Handler code is for rules that span fields or rows.
- **Views, not tables, in responses.** An API returns `@source(Table)`
  classes listing the fields it shows; the loader checks each against the
  table, and `@sourceMustProject` warns when a view drops a field it must
  carry.
- **A table's plain operations are declared.** A `GET` by key, a paged
  list, a `POST`, a `PATCH` and a `DELETE` whose result and body are
  `@source` views of one table take `@tableOperation()` and no handler:
  a path parameter named for a relation's key (`teams/{teamId}/issues`)
  holds the row to its parent, a body view lists only the columns a
  caller may set, and an update's members are all `Nullable`. A create's
  body may hold a `Workflow` field, the state the row starts in: the
  handler creates the row and makes the transition, as the caller. Write the
  `@tableOperation({ by: ["ownerId"], overridePermission: "notes.admin"
  })` holds it to the rows a member names the caller in, a row of
  someone else's a 404, and sets those members on a create; a rule needs
  a route that requires a caller. A `by` member may be a dotted path
  through relations, `by: ["unit.contract.parties.party"]`, which the
  TypeScript server serves (D156). Write the operation by hand, with the
  same route and types, when it needs a `@virtual` field, or when the
  build warns that a server leaves it to you (a projection or a path on
  Go and Rust; on Go also a member that holds text, or a view that holds
  a list or JSON). A count, a progress or a reader's
  unread is a behavior's, not SQL: `implements Rollups<...>` on the
  table and `@computed("rollups.values") progress: Generic.JSON` on the
  view, which a generated read and list fill through the core as the
  caller on every server (#812, #1008). The field's type holds what the
  behavior computes: `boolean` for `dependencies.blocked`, and
  `Generic.JSON` holds any of them.
  `superschematic catalog decorators` has its rules.
- **A list's page, sort, search and filters are declared.** `@paginated`
  on a `GET` that returns a list, with a `SortBy<Item, [...]>`, a
  `SearchQuery` and a `FilterBy<Item, [...]>` argument. Don't add a
  `QueryParam` per filter or parse `filter[field][op]=value` yourself:
  the handler takes the filter typed, a member per field, and copies it
  into the repository's filter. To filter by a related row's field
  (issues labelled bug), give `FilterBy` a third argument of paths,
  `{ label: "labels.labelId" }`, on a list of a `@source` view; don't
  list the join's rows. For "this or that" (assigned to me or filed by
  me), give it a fourth argument, `{ or: true }`, and send groups
  `filter[or][0][assigneeId]=…&filter[or][1][createdBy]=…`; don't add a
  second list or merge two pages. `superschematic catalog decorators`
  has each one's rules.
- **Permissions on the operation.** `extends Authenticated`, `@auth`,
  `@requirePermission([...])`, `@publicRoute`. For users and sign-in, turn
  on the user model (`implements User<{ login }>` on a DB table,
  `@userSessions` on an API class) instead of writing auth. Seed the
  roles new users get with `@seedRoles([{ name, permissions }])` on the
  `UserRole` table, so an approved user can act with no admin step.
  Rows any other table starts with (a default preference, a channel
  kind's trust) are `@seedRows<T>([...], { key })` on it, not a seed
  script: the migrations insert each once and never overwrite an edit.
  An agent or a script that calls as a user gets an API key, not the
  user's session and not a key table of your own:
  `@userSessions({ apiKeys: true })` adds `createApiKey`, `listApiKeys`,
  `rotateApiKey` and `revokeApiKey` (D114); bind a key with
  `allowedOrigins` or `allowedAddresses` rather than checking where a
  call came from yourself. A key is sent as `Authorization: Bearer
  key_...`, lives up to the config's `apiKeyMaxTtlSeconds`, and holds its
  user's permissions or the subset `permissions` names. The subset
  narrows permissions, not routes: give an agent that should reach less a
  user and a role of its own.
  For Claude's connectors (claude.ai, Desktop, mobile), which sign in by
  OAuth alone, `@userSessions({ oauth: true })` on a TypeScript or Rust
  API that serves MCP (Go refuses it) makes the API its own OAuth 2.1 authorization server (#695):
  discovery, a consent page and grants narrowed as a key is. Do not put an
  identity provider in front of it.
  For keypair-signed requests (`Authorization: KeySig v1, ...` with Ed25519
  or BIP-340 Schnorr) and stateless federated `X-Identity-Voucher` JWS
  instead of bearer sessions, set `auth_provider = "keyauth"` with
  `[extension.keyauth]` in `superschematic.toml` and mark the binding table
  with `@publicKeyBindings()` from `@superschematic/keyauth` (docs:
  `guides/keyauth/`). All four generated SDKs accept a provider-neutral
  request-signer hook (`SignRequest` / `signRequest` / `request_signer`)
  paired with each runtime's `withKeypairSigner` helper.
- **Row-level multi-tenancy is declared.** Mark one DB table
  `@tenant({ hostField })` (single UUID key), an empty membership class
  `@tenantMembers()`, scoped tables `@tenantScoped()`, and global tables
  `@tenantGlobal()`, with `tenancy: { table, defaultScoped }` in the DB
  `schema.config.ts` and `tenancy: { resolve: "host" | "path-prefix" |
  "issuer-claim", failClosedOnUnknownHost?, issuerClaim? }` in the API
  `schema.config.ts` (#923). The build adds `tenant_id`, composite unique
  keys and same-tenant foreign keys (Postgres 15+ `ON DELETE SET NULL
  (<col>)`, SQLite guard triggers), forced Postgres RLS keyed off
  transaction-local `SET LOCAL` `app.tenant_id` / `app.tenant_bypass`,
  opaque non-deserializable `TenantContext` across Go, TypeScript and Rust,
  per-tenant `UserRoleGrant` and `@tenantMembers` checks (revoking a
  member immediately returns 403 for that tenant without disturbing their
  global session or other tenants), tenant-namespaced `MemoryStore`
  (`{store}@{tenant}:...`) and `Bucket` (`tenants/<tenantId>/...`),
  single-tenant queue claim batches with worker tenant restoration, a
  `@job` that runs with no tenant (the file processing pass it runs reads
  every tenant's files under the system bypass and records each in its own
  tenant), and `PublicDeps` on `@publicRoute` sets (`@publicRoute({ allowTenantGlobalDb:
  true })` for `@tenantGlobal` tables only). Every `@query` reading a
  `@tenantScoped` table must place `:tenant(alias)` in `WHERE`/`ON`
  (verified by `check` and `queries verify`). Adding or removing
  `@tenantScoped` emits `data-dependent` / `destructive` RLS migration
  hazards requiring `--allow` (`guides/multi-tenancy/`).
- **Runtime conformance tracing is opt-in and independent.** Set
  `outputs.api.conformanceTrace: true` and/or `outputs.sql.conformanceTrace:
  true` in `schema.config.ts` (#928) to emit zero-cost disabled-by-default
  `ConformanceSink` hooks and `SeamGuard` (`ImplBug` on unrecorded exit)
  wrappers across Go, TypeScript, and Rust servers and ORMs. Activate in tests
  via `SUPERSCHEMATIC_CONFORMANCE_TRACE=<path>` (never configurable from HTTP
  input), verify traces with `superschematic conformance check <schemas>
  --trace <file> [--require-actions ...] [--allow-empty] [--json]`, and
  optionally export TLC models with `superschematic conformance export-tla
  <schemas> --out <dir>` (`guides/runtime-conformance/`).
- **Tamper-evident audit logs and signed decision receipts are declared.**
  Mark append-only audit tables `@auditChain<T>({ scopeField?, signingKeyEnv?,
  retentionDays? })` or `@accessLog({ chained: true, ... })` (#925). The build
  adds `seq`, `prevHash`, `entryHash`, `createdAt`, per-scope unique `(scope,
  seq)` index, Postgres and SQLite `BEFORE UPDATE OR DELETE` immutability
  triggers, and append-only `append`/`verifyChain`/`exportChain` repositories
  (serialized per scope via `pg_advisory_xact_lock` on Postgres and `BEGIN
  IMMEDIATE` on SQLite). On `Approvals` gates, use `floorFrom` for
  non-overridable higher-scope policy floors evaluated conjunctively alongside
  `requirementsFrom`, and `receipts: { table, recordRefusals?, signingKeyEnv? }`
  (also supported on `@versionGraph`) for Ed25519-signed decision receipts
  persisted atomically on accept and in an independent audit tx on refusal.
  Verify exports and receipts offline with `superschematic audit verify
  <export.json> --pubkey <key>` (`guides/audit-chain/`).
- **Cross-store erasure is declared.** Mark the root table (single UUID key)
  `@erasureRoot({ approval?, settleDelaySeconds?, retentionExempt? })`, declare
  four empty control classes `@erasure("requests" | "manifests" |
  "servingLeases" | "work")` in the DB schema, and expose routes with
  `@erasureOperations(Root)` on an API class (never `@publicRoute`) (#926).
  The build derives a deterministic leaf-to-root `ErasureGraph` across FKs,
  `@tenantScoped`, `@attachments`, `@references`, `@versioned`, `@versionGraph`,
  `@searchable` and `@queue`, refuses any reachable retention-bound table
  (`RequiresRetention()`: `@accessLog` and `@auditChain`) not listed in
  `retentionExempt` with an anonymization map, generates
  `erasure_is_root_fenced` and `SSE01` (`403 root_fenced`) triggers, and
  provides `ServingWriteGuard` short-TTL leases plus a crash-resumable
  generation-fenced staged executor (`submitted -> inventoried -> approved ->
  fenced -> drained -> purging -> verifying -> deleted`; abort reversible
  through `fenced`, `409 erasure_irreversible` from `drained` onward) across
  Go, TypeScript and Rust (`guides/cross-store-erasure/`).
- **Who may see a row is declared on its table.** A private folder, a
  shared page, a document that inherits its folder's readers:
  `@audience<Doc>({ owner: "ownerId", inheritFrom: "folder", agents:
  "readOnly" })`, which every repository read in an operation keeps to,
  hand-written handlers' and search's too (a `@query` and raw SQL read
  every row), never a filter per handler. A table whose parents hold
  very many children names a `@queue` (`queue:`), whose worker resolves
  the children after the parent's write (#734).
  A caller outside the user table reaches rows through grants
  (`@accessGrants`), a view's `@decrypted({ permission })` field opens an
  `Encrypted<T>` value only for a caller holding the permission, and
  `@accessLog` records each reveal (D156). These hold in the Go,
  TypeScript and Rust servers, on Postgres and SQLite (docs:
  `guides/api-routes/#per-record-access`).
  A role edit or grant a second person must approve is `implements
  UserRole<{ review: { permission } }>` on the role table, whose
  proposals `@userAdministration` serves, not a proposals table of your
  own.
- **Live feeds are declared on the `GET` route and its DB tables.** Add
  `@notifyChanges` on watched DB tables and `@subscribable({ mode?,
  cursorField?, maxBackfillRows?, retentionWindowSeconds? })` on any `GET`
  operation (#696, #927). Default `mode: "snapshot"` streams deduplicated
  views; `mode: "delta"` requires a monotonic `cursorField` and runs an
  overlap-safe 4-step Buffering -> Backfill + `eose` -> Drain (`item`/`gone`
  with zero row fields on `@audience`/grant revocation) -> Live sequence. A
  hand-written read names its tables in `watches`; narrow each to the path
  with `{ table, key?, by? }` (`{ table: Task, by: { listId: "id" } }`, the
  member listed in the table's `@notifyChanges({ by })`), or every open
  stream reruns on any write to the table (#1052). A read whose answer
  changes with the clock declares `rerunIntervalSeconds` (#1053), not a short
  `maxLifetimeSeconds`. Set
  `outputs.api.subscriptions` in `schema.config.ts` (`sse`,
  `multiplexWebSocket`, `maxSubsPerConnection`, `drainJitterMs`,
  `singleflightAuthCacheMs`) to enable single-socket WebSocket multiplexing
  (TypeScript, Go and Rust servers),
  jittered `SIGTERM` drain closes, and singleflight auth coalescing. All four
  SDKs generate cursor-resuming `subscribe*` iterators with full-jitter
  backoff and a `SubscriptionClient` when `multiplexWebSocket` is configured;
  a delta list's or page's iterator yields one row per `item` frame
  (docs: `guides/subscriptions/`). A React UI over such a route uses the
  TypeScript SDK's live client and hooks (`./live`, `./react`), not a
  store of your own: its reads share one socket when `multiplexWebSocket`
  is set (a stream each otherwise, or with `subscriptions: "sse"`), a write
  hook's `optimistic` change shows before the server answers and is taken
  back on a failure, a `@tableOperation`
  write marks the results watching its table stale by itself, and a
  `@paginated` route has a `use<Op>Pages` hook with `loadMore`.
- **Retries, per-caller budgets and old clients are declared.** A write a
  client may send twice takes `@idempotent({ ttl? })` and a table
  `IdempotencyKey implements IdempotencyKeys` in its database (D140; Go,
  TypeScript and Rust). A route that spends something per caller takes
  `@rateLimit({ requestsPerMinute, key: "principal" })`, its counter store
  passed to the router (D131). `clientVersions: true` in an API's config
  answers a client older than `MIN_CLIENT_VERSIONS` 426 (D143).
- **Background work is declared.** `@job` for schedules, `@queue` on a DB
  class plus `@worker` on an API class for messages written in the same
  transaction as the change that causes them; `key` (one field, or a list
  that keys together) with `onDuplicate` or `serialize` for one waiting
  or one running message per key; a delay given to the enqueue
  (`{ delaySeconds }`, Go's `Enqueue<Queue>In`) for a message due later,
  never a sleep or a poller (D80); `@enqueueOnChange` on a table to
  enqueue whatever writes its rows, with `backfill: true` (or `stack
  queue backfill`) for the rows already there;
  `mode: "drain"` in an environment's worker settings for a gcp worker
  that runs only when an enqueue wakes it (D145; Go, TypeScript and Rust,
  a behavior worker's among them); and
  `@deriver` on an API class to fill the Derived fields of a table that
  implements Derived from a model (D146).
- **What every writer must keep is declared.** A status that moves only
  along listed moves is an enum field with `@stateMachine` on its class,
  and a counter that writers compare and set is `@fenced` on its table:
  the database refuses a write that breaks either, a script's and
  `psql`'s too, and the generated code follows them. Don't keep the list
  of moves in a handler or write the trigger by hand (rules below).
- **Syncs and imports upsert by a unique key, in batches.** The generated
  repositories' `upsertMany(inputs, on, fields, { onlyIfChanged: true })`
  (Go `UpsertMany`, Rust `upsert_many`, which runs on SQLite too) writes a
  batch in one statement and reports each row
  `inserted`, `updated` or `unchanged`; an unchanged row is not rewritten,
  so it keeps its `updatedAt` and fires no `@enqueueOnChange`. Use it, or
  `upsertOneResult`, rather than a loop of `upsertOne` or a find then a
  create, which races; an upsert sets an `Encrypted<T>` field on any
  unique key. `nearest(..., { iterativeScan: 'relaxed_order' })` keeps
  finding neighbours a selective filter keeps.
- **The caller wrote the row.** `createdBy`, `updatedBy` and `deletedBy`
  are stamped with each operation's caller: write through `Deps.orm`
  (TypeScript) or with the route's `ctx` (Go), never
  `.as(ctx.principal)` or `WithUserID` by hand. A job or a worker has no
  caller, so it writes as `deps.orm.asSystem()` or `orm.AsSystem(ctx)`,
  the system actor `outputs.sql.systemActor` names; don't invent a user
  row for it.
- **A sqlite-first database has repositories too.** A TypeScript API on
  a DB service that lists `sqlite` first gets `Deps.orm` over its SQLite
  file under `stack dev` and over its D1 binding on Workers: use it rather
  than SQL by hand. D1 has no interactive transaction, so there
  `orm.transaction(fn)` commits each statement as it runs; write what must
  commit together as one `deps.db.batch([...])`.
- **Encrypted fields and exact lookups are declared.** Use `Encrypted<T>`
  from `@superschematic/db` on strings or non-string types (`number`,
  `boolean`, scalars, lists, maps, embedded objects): strings use `v1`
  envelopes and non-string values use `v2` typed canonical-JSON envelopes
  across Go, TypeScript (Node/Bun and Workers/D1), and Rust ORMs. Add
  `@blindIndex` on an `Encrypted<T>` field when equality lookups (`eq`,
  `in`, `isNull`) are needed: the build adds an indexed `<col>_bidx`
  column using HKDF+HMAC-SHA256 digests that work across key rotation and
  `reencrypt` while still refusing range, substring, and sort queries.
  Custom SQL table and column names also apply to every table the user
  model adds, via `User<{ session?, credential?, apiKey?, oauthClient?,
  oauthGrant?, oauthCode?, oauthToken? }>` and `UserRole<{ grant?,
  proposal? }>`.
- **Two rows that are one are merged, not rewritten by hand.** Put
  `implements Mergeable` on a table of things people type (labels,
  customers, tags) and call `orm.label.mergeInto({ from, into })`
  (`MergeInto(ctx, from, into)` in Go): one transaction repoints every
  relation of the schema that references `from`, deletes a referencing
  row a unique key would then refuse, and deletes `from` (D147). Don't
  write the repointing against the relations you remember: the build
  enumerates them. It copies no field of `from`, so update `into` first
  with what to keep. The Rust repositories merge on Postgres and SQLite
  (`merge_into(&from, &into)`), in the caller's transaction.
- **A name people know a row by, with its old names, is an Aliased
  field.** Type it `name: Aliased<string>` (or `Aliased<string, {
  normalize: "slug" }>`), not a `@unique` column and an aliases table of
  your own (D147). A create gives the name; change it with
  `name.rename`, which keeps the old one as an alias, and keep the rest
  with `name.addAlias` and `name.removeAlias`; find a row by any of them
  with `name.resolve({ name })`, which answers no row its caller may not
  read. A name another row holds is refused (`name_taken`) naming nothing
  of that row, and a merge moves the aliases.
- **A link to a row of any table, or a file, is a declaration.** Put
  `@references<T>({ tables?, cleared? })` or `@attachments<T>({ released,
  mediaTypes?, verifyMagicBytes?, sanitize?, derivatives? })` on the table
  and use `orm.references` (`add`, `of`, `referencedBy`) and
  `orm.attachments` (`begin`, `complete`, `file`, `release`) (D154, #933).
  Don't add a `targetTable`/`targetKey` column pair or a files table by
  hand: the build adds the sub-table, clears references to a deleted row,
  keeps backlinks to what the reader may see, verifies magic bytes and
  image pixel caps on `completeUpload` (`422 media_type_mismatch` / `422
  image_too_large`), optionally strips EXIF and builds BlurHash/thumbnails
  via a `FileProcessor` slot (`409 attachment_processing` while staged,
  `?variant=<name>` on download), and releases an object and its
  derivatives once no file names it. A browser uploads to the URL `begin`
  signs, never through the API; give the bucket's environment settings
  `cors` for the page's origin (D148).
- **Files stored once by their bytes** are a Bucket service with
  `contentAddressed: true` (D142): its API's `Deps` gets a content bucket
  that names each object by its SHA-256 and writes it only when absent. A
  plain bucket's `put` takes `ifAbsent` rather than a `head` then a `put`,
  which races.
- **Drafts, branches and releases of a document are a version graph.**
  `@versionGraph` on the root, `@graphMember({ graph, parent?, order?,
  released?, conflictUnit?, conflictGroups? })` on each member table, a
  string `order` field for order keys (D137), `released: true` for a table
  of the released rows (D139), `conflictGroups` or `conflictUnit: "member"`
  for fields that conflict as one unit, and `@graphOperations(Root)` on an
  empty API class to serve the graph's operations as routes, SDK methods
  and MCP tools (D138, TypeScript, Go and Rust servers). A conflict names
  its unit by field, and its resolution carries that path; `branch` takes
  a `base` commit for an edit of an older copy. Docs:
  `reference/version-graphs/`.
- **Reads that may lag go to a replica in Go.** `ConnectWithPools(primary,
  replica)`, then `ReadOnly()` or `ReadOnlyTransaction` (D150); a
  `@projection` whose rows a write withdraws takes `replica: false`. The
  TypeScript ORM has no replica.
- **Search, calendars, notifications, parties and agents are declared;
  the generated server wires them.** A generated TypeScript, Go or Rust
  server, over Postgres or a database that lists `sqlite` first (and D1
  in TypeScript), builds each into its `Deps` and mounts its routes,
  inbox, relay callbacks and workers itself. Give it only what the app
  knows (TypeScript's `createRuntimeOptions`, the hooks the guide names),
  never a dispatcher, inbox or search index built from tables of your own.
  - One search over many tables, ranked, holding each caller's access:
    `@searchable<T>({ title, body?, scope?, queue })`, `searchTables`
    (D155; `guides/database-tables/#search-across-tables`).
  - A rule that dates what is due (a filing every quarter, a check 90
    days after the last): `implements Recurrence<T, { anchors, ... }>`;
    `@calendarSource` puts a table's dates on `readCalendar` and an
    iCalendar feed (D152; `guides/database-tables/#a-rows-recurrence-and-the-calendar`).
    A create `@tableOperation` takes the row's recurrence or blockers in
    its body's `behaviors` member, in the row's transaction: not a second
    call.
  - Telling people: `@event<T>({ kind, urgency? })` on the table, the
    `@notifier(...)` and `@channelIdentities()` tables, and
    `notifier.raise(tx, ...)` in the change's transaction; routes and
    preferences are rows (D153; `guides/notifications/`). For blind mobile
    push wakes without plaintext payloads (`#932`), add
    `@notifier("pushDevices")` and configure a `deliveryMode: "wake"` channel
    adapter (`operations: ["sendWake", "health"]`, never in `ChannelTrust`);
    woken clients pull notices via `GET /api/notifications/inbox/since`
    (`pullInboxSince`) which re-checks `@audience`/`@team`/`@accessGrants`.
  - People outside the user table who text or email: `@party<T>()` with
    `@accessGrants`, `@conversations(...)` and `@runRequests()`
    (D157; `guides/parties/`).
  - Agents that act on rows: the `@agents(...)` tables (`"memory"` for
    what an agent keeps between runs, `"actions"` for action links,
    never tables of your own), and
    `@autonomy(class, mode?)` on each operation an agent may call; a
    money movement is always `ask`, and `externalEgress` defaults to `ask`
    (D158; `guides/agent-runs/`). Agent definitions and runs also support
    `executionMode` (`"turn-loop"`, `"acp-session"`, `"remote-body"`),
    `idleShutdownSeconds`, `maxLifetimeSeconds` (mandatory for
    `"remote-body"`), and `singleInstance` (#930).
  - Information-flow control (IFC) for agent runs: `@classificationPolicy`
    and `@classification` on tables declare ordered sensitivity lattices;
    agent runs track observed `@audience` reader sets and clearances
    monotonically in `ifcFlowState` and enforce egress or route
    parameter-bound declassification approvals strictly to authorized
    principals (`guides/agent-ifc/`).
  - The SMS relay, sandbox, model, credential broker, file processor,
    search provider, or `remote-launcher` (`RemoteAgentLauncher`) they
    use, chosen per environment: the API config's `providers` and
    `@providers({ SMS: "channel", REMOTE: "remote-launcher" })` on its
    `@envVars` class (D159, #930; `guides/runtime-providers/`). Validate
    custom sandbox or remote-launcher providers with
    `superschematic provider test sandbox --provider <path>`.
- **Payloads you don't control gain keys.** A `@webhook`'s input drops the
  keys its type does not declare; mark any other such type
  `@allowUnknownFields`, rather than a manual route to read the body. A
  member that must be present and null is typed `RequiredNull`, not
  `Nullable<T>`, which also allows it absent (D130).
- **Bytes another program compares.** When a stored or hashed JSON
  document must have the same bytes from every writer, say so on the
  field, from `@superschematic/schema`, rather than hand-write a
  serializer: `@writeNull` on a `Nullable<T>` writes `null` for no value
  in place of leaving the key out; `@omitEmpty` on a
  `Default<T[], '[]'>` or `Default<Record<string, T>, '{}'>` leaves an
  empty list or map out, and the field must declare that empty default
  itself; `@orderedKeys` on a `Record<string, T>` writes its keys in
  order (a `BTreeMap` in Rust). They change what the Go and Rust types
  write and nothing any language reads. Not on a field of a table, a
  `@source` view or an `@envVars` class, and no `@writeNull` on an input
  type's field or a single `Generic.JSON` (`guides/modeling-types/`).
- **Your own HTTP program is an app.** Pages or a back office over a Go,
  TypeScript or Rust API is `@app` on an empty API class: the stack runs
  the package at `[implementation_paths] go_app`, `typescript_app` or
  `rust_app` (`apps/{app}`), whose `serve(parts)` (`Serve(ctx, parts)` in
  Go) gets the API's `Deps` and implementations, beside the API's
  servers. Expose it in `@stack`, or no one reaches it. An
  `@app({ extensions: ["topcoat"] })` builds only with
  `superschematic-topcoat`, which each release ships beside
  `superschematic`: `superschematic` plans the stack and refuses
  `build-all`, `stack dev` and deploys, and the generated CI of every
  stack in that services root runs `superschematic-topcoat`. Topcoat's
  `<service>_with_parts` serves the app's pages alone; the JSON API needs
  `_with_parts_and_api`. Give it `readiness: "/readyz"` and answer that
  path with 200 once the program is ready, or it counts as ready as
  soon as its port accepts a connection.
- **No server at all?** If the data's shape is defined at run time, or
  the need is workflow, comments, revisions, approvals and the like, a
  General schema runs with no generated code: its types compose behaviors
  with `@behavior("Workflow", {...})` (D16; `superschematic catalog
  behaviors`), which development mode serves. A DB schema's type is a
  table and takes no `@behavior`.
- **Working out a schema against sample rows?** Development mode (D117,
  the Rust crates `superschematic-rules-handler` and
  `superschematic-rules-dev`) keeps a type's rows as JSON in fixed tables
  of a SQLite file, a database in memory or a Postgres schema, and a
  publish takes effect at once. It has no compatibility rule: a publish
  may rename, retype, remove and tighten, and is refused with each stored
  row it no longer describes unless it says `discard`. It gives a table's
  answers (unique fields, relations, the ORMs' filters and sorts) but not
  a table's speed, so it is not where an application's data goes. Run it
  as a server with `cargo run -p superschematic-rules-dev --features
  server --bin superschematic-dev -- --db dev.db` in
  `runtime/engine/rust`: the engine's paths under
  `/namespaces/{namespace}` (defaulting to `/namespaces/default`, with any
  valid 1-128 character ASCII namespace isolated per tenant), per-namespace
  event streams at `/namespaces/{namespace}/events` and MCP at
  `/namespaces/{namespace}/mcp`,
  whose tools include `define_schema` and `publish_schema`, and which
  confirms a call of an operation whose declaration asks as a generated
  endpoint does (D93: `confirmation_required` and a `confirmationToken`
  to call again with once the person confirms). A request's
  caller is the `X-Superschematic-Subject` header, or `--as`, and
  `--policy` takes the engine's access policy (`"permission"` or
  `{"rules": [...]}`). In a TypeScript server written by hand, mount it
  with `@superschematic/rules-handler` (`runtime/rules-handler/typescript`,
  the handler built for WebAssembly): `openDev('dev.db')` from its
  `./sqlite` entry over the same tables on bun:sqlite, then
  `dev.request(caller, {kind: 'create', type, data}, namespace?)` or
  `Bun.serve({fetch: request => dev.http(request)})`, and call
  `dev.runDue()` on a timer so deadlines fall due.
- **Schemas that change while the app runs, rows that matter?** Runtime
  mode (D117, the Rust crate `superschematic-rules-runtime`) serves the
  same handler over each type's own table, the table a build writes, in a
  SQLite file or a Postgres database. A publish takes the DB service's
  schema documents whole (`format --to=json`) and is a migration: it runs
  `superschematic migrate plan --request` from the model the database
  recorded, and the runner applies the plan. Plan first
  (`{"kind": "plan", "documents": [...]}`) and read each step's hazards. A
  publish with a `destructive` or `data-dependent` hazard is refused with
  the hazard's id: allow a drop only when the data may go, and name a
  rename (`task.title=task.summary`) rather than allowing the drop it
  reads as. Never allow a hazard the person did not agree to. A list's
  filters, sorts and pages, a unique field and a relation's delete are
  queries of the type's table, and a table with `deletedAt` serves its
  live rows alone. Where the runner is a job on another machine
  (`JobRunner`, D46's migration job), the publish waits on the model the
  database records, and the servers' roles keep D46's grants: they never
  run DDL.
- **A `@tableOperation` documents itself.** Without `@docs` it takes its
  title from the method's name, its description from the method's
  comment and its capability from the set and the method; without `@mcp`
  it is a tool under the method's name in snake_case (`list_issues`).
  Write the comment for the reader, add `@mcp({ invocationPolicy: "ask"
  })` to a tool a person should confirm, and `@mcp({ hidden: true,
  reason })` to keep one out. For a whole set, put `@mcp({ reads:
  "auto", writes: "ask" })` on the class rather than repeating it on
  every method.
- **Tools for agents are declared too.** `@mcp` with `@docs` makes an
  operation an MCP tool, and `outputs.api.mcp` serves the tools from a
  TypeScript, Go or Rust API. Mark a tool that moves money or changes data in bulk
  `@mcp({ invocationPolicy: "ask" })`: the endpoint then runs it only once
  the person confirms the call, by elicitation or a two-step
  `confirmationToken`, and the API's config names the `@envVars` secret
  that signs confirmations, `outputs.api.mcpConfirmationKey`. A tool that
  only adds takes `@mcp({ additive: true })`, so its record does not call
  it destructive (D123). Never pass a
  `confirmationToken` the person has not confirmed. A call its route
  would refuse (an argument the tool does not take, a value that fails
  validation, a caller the route refuses) gets the route's 400, 401 or 403
  at once, with no token: fix the arguments from the error, as the tool's
  `inputSchema` lists them, and call again; a token sent with such a call
  is not used up.
- **Outputs must line up.** A server or SDK in a language needs
  `outputs.types` in that language, and a DB always needs Go types; the
  config fails to load and says so otherwise.

## Rules worth knowing

Most are load errors; knowing them saves a build round-trip:

- `schema.config.ts` imports only `@superschematic/schema-config` and other
  services' **sentinels** (`import { ShopDb } from "@acme/shop-db"`), never
  a class or a type. A service's first build writes its sentinel to
  `src/service.generated.ts` and exports it from `src/index.ts`; commit
  both.
- A schema file imports only the authoring packages its kind allows (the
  table above), `superscalar` and other services' packages.
- A DB schema cannot import `@superschematic/api`, and an API schema
  cannot import `@superschematic/db`.
- Every plain class in a DB schema is a table; give each one a `@key`.
  A `@jsonField` class, a `@queue` message, a `@projection`, a `@query`
  class and the params and row types it names are not tables; a class
  that implements a behavior or types a field as one stays a table. A DB
  type takes no `@behavior`, a General schema's (D16): the load refuses
  it and names the table form, `status: Workflow<{ ... }>` or
  `implements Timers<Ticket, { ... }>` (D103). A table the build fills
  takes no `@key` and is usually empty:
  `@accessGrants() export abstract class Grant {}`, and so `@accessLog()`,
  `@notifier(...)`, `@channelIdentities()`, `@conversations(...)`,
  `@runRequests()`, the `@agents(...)` parts and `IdempotencyKey
  implements IdempotencyKeys`.
- A Workflow transition may list states in `from` and `to`, in a
  TypeScript schema: `{ from: ["backlog", "todo"]; to: ["done",
  "canceled"]; permission: "issues.close" }` is four transitions, and the
  same list in both is every move among its states. The build holds the
  config to the core's rules (states exist, no move to itself or listed
  twice, outcomes only on states nothing leaves). A state a row may leave
  that still counts as finished, a done task that may be reopened, goes
  in `finished: { done: "success" }` beside `{ from: "done"; to: "todo" }`
  (D113); `outcomes` keeps the states nothing leaves.
- Per-team named states ("Ready for QA") bind to a Workflow's states, which
  stay the categories every rule reads (#817): `named: { field: "state";
  category: "category"; within: "team"; order: "position" }` beside
  `state: Nullable<Relation<TeamState, { onDelete: "RESTRICT" }>>`, where
  TeamState's `category` is an enum of the states frozen by `Constants`.
  `transition` takes `{ state }`, a named state's key, in place of `to`:
  the status moves to its category and the relation is set in one
  command; two named states of one category move the relation alone, with
  no transition's permission. `{ to }` alone takes the category's first
  named state by `order`, or none. An update never sets the relation; a
  create may name a named state of the initial state's category, the one
  the row starts in; a create naming one of another category is refused
  (`named_state_not_initial`): create it, then transition.
- A field whose shape another field picks (a step's result by its kind)
  is a variant union, from `@superschematic/schema` (D149), declared as an
  exported alias and given to the field: `export type StepResult =
  Variant<"kind", { verify: VerifyResult; review: ReviewResult }>`, then
  `result?: StepResult` beside `kind: StepKind`. Each key is a value of
  the sibling, a member of its enum, and names a `@jsonField` class (an
  object type outside a DB schema). Every validator refuses a value while
  the sibling names no member with the rule `variant`, and every decoder
  reads the member the sibling names; a table's column gets a `CHECK`.
  The build refuses the union as a list, a map, an argument or a result,
  and a type that holds the field without the sibling. Not
  `@behavior("Variants", ...)`, a General schema's form, for a table or a
  view.
- A field typed as a behavior (`status: Workflow<{ ... }>`) keeps its
  table a table (D103): the behavior's fields are columns
  (`status`, `status_entered_at`) that the generated repositories read
  and leave out of their create, update and upsert inputs. Change them
  with the use's operations, `orm.order.status.transition(id, { to })` in
  TypeScript and `db.Order.Status().Transition(ctx, id, ...)` in Go. A raw
  SQL write of one is not refused, so an operator can repair a row, but
  it skips the behavior's rules: do not write one to move a state, in a
  migration, a seed or a handler.
- A pattern the core's behaviors do not cover can be the project's own
  behavior (D103's step 5): an abstract class marked `@declaresBehavior`
  from `@superschematic/db`, in the directory `behaviors` names in
  `superschematic.toml`, named `<prefix>.<Name>`, with the Rust crate
  that runs it on the core (`crate`) or its declarative `rules` (below).
  A table implements it with
  `implements Behavior<typeof Rating, Movie, { ... }>`, and the build
  writes the project's rules crate (`rules/rust/<schema>`), whose archive
  a Go server links in the stock one's place. Write the class's bodies as
  abstract signatures: a class declares and never implements. The
  extension guide's "A behavior declared by a class" lists its form.
- An extension's behavior whose rules are a count or an average over a
  sub-table, a guard over the row and the caller, a counter, a move or a
  field kept or frozen needs no Rust: state them in its class's
  `@declaresBehavior({ rules })`, or its declaration's `rules` (D103's
  step 5), which the behaviors' core interprets, as acme.Rating's class
  `examples/acme-schematic/ext/rating.behavior.ts` does. Reach for a
  crate only for what the vocabulary has no rule for (loops, expressions,
  deadlines, events, contracts); the reference page "Declarative
  behaviors" lists it.
- A status no writer may move out of order, and that needs no permission
  (a ledger entry, a payment, a run), is an enum field with a
  `@stateMachine` on its class, from `@superschematic/schema` (D118), not
  a Workflow field: `@stateMachine<Ticket>({ field: "state", transitions:
  { [TicketState.Open]: [TicketState.Resolved, TicketState.Closed],
  [TicketState.Resolved]: [TicketState.Open, TicketState.Closed] },
  terminal: [TicketState.Closed] })`. One per field; every state is a
  member of the field's enum; `terminal` is `[]` when no state is final;
  on a `Nullable` field `fromNull` lists the states a null may take, and
  `null` in a state's list returns it to null. The load fails when a
  terminal state has a transition, or when a member cannot be reached
  from the field's `Default` (or from null by `fromNull`). On a table a
  trigger refuses every other update of the column with
  `check_violation`, whatever writes the row; an unchanged value is no
  move, and an insert is not held. The types of each language carry the
  moves: ask before a write and answer a 409 yourself, with
  `TicketCanTransitionState(from, to)` (Go), `ticketCanTransitionState`
  (TypeScript), `Ticket.can_transition_state` (Python) or
  `ticket_can_transition_state` (Rust), and read `TicketStateTerminal()`
  and its like for whether a row is finished. A `@tableOperation` update
  does not ask for you, and a refused move reaches the caller as the
  database's error, a 500. Not on a Workflow field or a `@queue` class;
  a machine on a dependency's enum works from a
  TypeScript schema only. A migration plan creates the guard in
  `contract`, and drops a changed one in `expand`.
- A row writers compare and set on a counter gets `@fenced` on its table,
  from `@superschematic/schema` (D119): `@fenced<Parcel>({ field:
  "version" })`, the fence a required integer field, `version:
  Default<Generic.Int64, 0>`. Every update of a row then advances it by
  one: the generated repositories add the bump themselves, a
  `@tableOperation` with them, and a trigger refuses a hand-written
  update that leaves it, skips a value or moves it back (write `SET ...,
  version = version + 1`). When two parties write one row, give each a
  fence over its own fields, `@fenced<Delivery>({ field: "planVersion",
  covers: ["address", "courier"] })` beside `@fenced<Delivery>({ field:
  "runVersion", covers: ["attempts", "proof"] })`: each lists `covers`,
  and no field is in two lists. Don't set the fence in a repository
  update except to compare: filter on the value you read and set it to
  that plus one with `updateMany` (`UpdateMany`), and read the count. An
  insert is not fenced. On an `@optimistic` table of a service that
  lists `sqlite`, a fence lists `covers`. Don't cover a relation whose
  `onDelete` is `SET NULL`, or put a fence without `covers` on a table
  that has one: the database sets that column itself when the row it
  names is deleted, an update that advances no fence, so the build
  refuses it. Give the relation `RESTRICT`, `CASCADE` or `NO ACTION`, or
  leave it out of `covers`. Don't put `@fenced` on a table
  that composes a behavior (a field typed as one, `status: Workflow<{
  ... }>`, or an `implements` use): the behaviors' core writes its rows
  with statements that advance no fence, so the build refuses it, with
  `covers` or without; nor on a `@queue` class or a version graph's
  member. For one counter over the whole row that the
  database bumps, `@optimistic` is enough.
- To refuse a write over a row someone else changed since the client read
  it, mark the table `@optimistic`, list `_version: Generic.Int64` in the
  API's `@source` view of it (no `@virtual`; the class declares no such
  field), and send the version the client read with the write: `{ ifMatch:
  row._version }` in the TypeScript SDK, `If-Match` on the wire. The
  TypeScript server's update and delete table operations answer 409 for a
  stale version (#1054). Don't add an `updatedAt` comparison of your own,
  and don't put `_version` in a create's or an update's body (docs:
  `reference/versioned-tables/#the-version-a-client-sends-back`).
- To serve a table's behavior operations from an API, write a class with
  no members that names the table, imported from the API's database (its
  authDb or its one DB dependency), and guard it as a method:
  `@behaviorOperations(Order) @requirePermission(["orders.write"])
  export abstract class OrderActions {}`. The build adds a route per
  field and operation (`POST /api/order/{id}/status/transition`, body
  `{ to }`), an SDK method under the field
  (`sdk.order.status.transition(id, { to: OrderStatusState.Paid })`) and
  an MCP tool (`order_status_transition`), and every server runs it with
  a generated handler: write no implementation method for it, and do not
  hand-write a route that updates the owned column instead. Name the class
  `<Table>Actions`, give it no `@requireOwnership`, and leave a
  permission the behavior's config names (a transition's) to the core,
  which checks it against the caller. Go servers need `Config.DB`,
  TypeScript `RouterOptions.orm`, Rust the pool in
  `Implementations::new`; a Rust one builds only in a checkout (`[paths]
  rules_adapter_rust`, `rules_behaviors_rust`). A stack's Go server
  authenticates a caller only for a `public` API or one over the user
  model, so for any other API it refuses a set that needs a caller: make
  the API public, give it an authDb with a `User` table, or mount its
  `RegisterRoutes` behind your own authentication in a server you write.
- When a row says who may move it (only the person a question is asked of
  answers it, only its asker withdraws it), name the fields in the
  transition's `by` rather than writing a permission per row or a guard of
  your own: `{ from: "open"; to: "answered"; by: ["askedOf"] }`, with
  `createdBy` for the row's creator (D104). A `by` field is an own field of
  type `string`, `Identity.UUID` or `Identity.UserID`, a to-one relation by
  its `<relation>Id` or its name, `createdBy`, `updatedBy` (the row's last
  writer, read before the move) or `deletedBy`, or a seat of the table's
  Seats as `seat:<name>` (below); never a list or an audit time. Add
  `overridePermission: "<perm>"` for moderators, who still need a
  transition's own `permission`; it is matched as any permission, so a
  parent grant (`questions` for `questions.moderate`) overrides `by` too,
  and a set whose routes require one passes every caller past `by` (the
  build warns). Keep every field a `by` names out of any update input a
  caller who should not make the move can write (an update operation's
  `@source` view, a `PATCH`), or freeze it by listing it in the table's
  Constants `fields`, or the caller sets it to itself and moves the
  row: the build only warns of a `@source` input of an operation that
  updates a row (a `PUT`, a `PATCH`, or one that takes the key), and sees
  no other write.
  `createdBy` is safe, since the repositories stamp it. For agents and
  other callers that retry a call whose answer they lost, set `repeat:
  "unchanged"`, so a move to the state the row is in answers `{ from, to,
  unchanged: true }` and writes nothing instead of the veto
  `already_in_state`; and have a caller that must not act on a stale read
  send `from`, the state it read, and treat `stale` whose
  `vetoDetails.status` equals its `to` as its own retry having landed.
- For deadlines on a table's rows (an SLA, an expiring hold, a reminder),
  implement Timers on the table, its first type argument the table itself:
  `export abstract class Ticket implements Timers<Ticket, { deadlines: {
  respond: { start: { create: true }; afterMs: 14400000; then: {
  transition: "escalated" }; until: { leaves: "open" } } }; permission:
  "tickets.timers" }> { ... status: Workflow<{ ... }> }` (D103). A start
  is `{ create: true }`, `{ enters: "<state>" }`, `{ field: "<date-time
  field>" }` or `{ write: true }`, the row's last write ("cancel an issue
  nobody touched for 180 days"; not `{ field: "updatedAt" }`, an audit
  column the core never sees), which every write of the row but the
  deadline's own fire and Timers' own operations starts again, and which
  like a field start names its then's `from` (#813); `then` and `until`
  read the table's Workflow field, and a
  table with several names it with `status: "<field>"`. The build adds the
  sub-table `ticket_timers_deadlines`, the deadline queue
  `ticket_deadline_queue` and the operations `timers.fireTimer`,
  `resetTimer` and `snoozeTimer`; a `@behaviorOperations(Ticket)` set
  serves them (`POST /api/ticket/{id}/timers/fire-timer`). Run the
  deadlines with a worker of the API, a class with no members:
  `@behaviorWorker(Ticket, { concurrency: 2 }) export abstract class
  TicketTimers {}`, with `permissions: [...]` when a `then`'s transition
  needs one. Write no handler or `Workers` method for its deadlines and
  changes (a table whose behaviors emit events, Schedules' or Pool's, gets
  one `Workers` method per event kind, below). The same worker
  runs the table's change queue (`ticket_change_queue`), which a trigger
  writes on every insert, update and delete of a row, a soft delete and a
  restore among them, whoever makes it, and runs one row's in the order
  written, a failed one holding the row's later ones until it runs or is
  dead. Without such a worker on some API over the database the deadlines
  fall due, the changes pile up and nothing runs them: `check` and
  `build` only warn, and a stack refuses an environment that runs the
  database with no worker draining one of its behavior queues (D151).
  Go, TypeScript and Rust behavior workers claim on SQLite, and a
  TypeScript one on D1.
  Writes through the repositories one row at a time (`createOne`,
  `updateOne`, `deleteOne`; `CreateOne`, `UpdateOne`, `DeleteOne` in Go)
  and the operations arm and clear the deadlines in their own
  transaction. A raw SQL write and the bulk and hard writes (TypeScript's
  `updateMany`, `deleteMany` and `hardDeleteOne`, Go's `UpdateMany`,
  `DeleteMany` and `HardDeleteOne`) are heard after the commit, when the
  worker runs their change: until then a moved date-time leaves its
  deadline armed at the old time, though a deadline that falls due first
  reconciles its row before it fires. Never write the sub-table or the
  queues' rows by hand, nor enqueue a `<Table>Deadline` or `<Table>Change`
  message yourself. A fire a guard vetoes comes back a minute later; one
  that keeps failing otherwise goes dead after its sixth attempt and is not
  armed again: retry it with `stack queue retry`.
- To move statuses when rows are written (a project active when a task
  starts, done when every task is done, failed when one fails), implement
  Reactions on the table, its first type argument the table itself:
  `export abstract class Project implements Reactions<Project, { rules: [
  { when: { allTerminal: { schema: "Task"; link: "project"; outcomes:
  ["success"] } }; then: { transition: "done" } } ] }> { ... status:
  Workflow<{ ... }> }` and `export abstract class Task implements
  Reactions<Task, { rules: [{ when: { enters: "doing" }; then: { link:
  "project"; transition: "active" } }] }> { ... project:
  Relation<Project>; status: Workflow<{ ... }> }` (D103). A `when` is
  `enters`, `changes: { field, to?, from? }` (a field of the table by its
  name), `allTerminal` or `anyTerminal` (`schema` another table of the
  database, `link` its to-one relation to this one); a `then` moves this
  row's Workflow, or with `link` the row a to-one relation of this table
  points at. Give the Workflow fields' terminal states `outcomes` for
  `allTerminal` and `anyTerminal`, and a state a row may leave that still
  counts as finished `finished` (D113); reopening a row moves no parent
  back unless the parent lists the transition and a rule makes it. `holds` and `revised` are refused on a
  table. A rule runs after the write commits, for every write of the row,
  raw SQL included, when a `@behaviorWorker` of the table runs its change
  queue: declare one for each table with a change queue, the linking table
  (`Task`) too, since its worker runs the other table's `allTerminal` and
  `anyTerminal` and moves that row with its own `permissions` (the build
  warns an API serving `Project` that declares no worker of `Task`). A
  `changes` rule cannot name a binary, vector or `Geo.Location` field. A
  rule that cannot move its target (already there, no transition, vetoed,
  gone) leaves it as it is. A `then` may `set` own fields instead of
  moving (`then: { set: { priority: null } }`, a literal, `null` or `{
  field: "title" }` of the heard row), on the row, the `link` row, or
  `each: { schema; link; unfinished? }` row of another table that points
  here, 200 a command and the rest from a deadline the worker runs; an
  optional to-one relation may take `{ next: { by: "startsAt"; within:
  "team" } }`, the row after the current one (#818). Reactions has no
  operations, so no route or SDK method comes from it.
- For fields a row keeps, freezes or only moves one way, and moves that
  wait for sign-offs, implement Constants, StateRules and Approvals on the
  table beside its Workflow field (D104), never a guard in a handler:
  `implements Constants<Task, { fields: ["owner"]; oneWay: { urgent:
  "up"; attempts: "up" }; permission: "tasks.admin" }>`,
  `StateRules<Task, { states: { planned: { frozen: ["plan"]; by:
  ["createdBy"] }; proving: { required: ["proof"] } } }>` and
  `Approvals<Task, { gates: { done: { count: 1; permission:
  "tasks.review"; resetOn: ["proof"]; pinned: true } } }>`. Constants'
  `fields` are set by the create for good; `oneWay` fields (a boolean, a
  number or a date-time, never a decimal or a list) only go `"up"` or
  `"down"` after it, a create giving any value and clearing one counting
  as a move down; a table whose one rule is a read mark names `oneWay`
  alone, `Constants<Message, { oneWay: { readAt: "up" } }>`. These configs
  name a to-one relation by the field that holds its key, `authorityId`,
  never by its name. StateRules' `required` fields are needed to enter a
  state and kept while in it, for every caller; its `frozen` fields change
  only for a caller with `permission` or the subject a state's `by` field
  held before the update (the entries a transition's `by` takes,
  `createdBy`, `updatedBy` and `deletedBy` among them, but a relation only
  by its `<relation>Id`). An
  Approvals gate's `resetOn` lists the fields whose change clears its
  sign-offs (`[]` keeps them; without it any update clears them unless
  `resetOnChange: false`), entering the gated state uses them, and the
  creator signs none unless `excludeCreator: false` (which needs a
  `createdBy` field). With `pinned: true`, `signOff` must send `version`,
  the row's `_version` the signer read; on `stale` read the row again and
  sign again. Serve `approvals.signOff`, `withdrawSignOff` and
  `listSignOffs` with `@behaviorOperations(Task)`. An update through the
  repository names the caller whose permissions the core checks with
  `orm.withBehaviorCaller({ subject, permissions })` (Go's
  `WithBehaviorCaller(ctx, rules.Caller{...})`); without one Constants'
  and StateRules' `permission` never passes. A frozen or `by` field is
  only as strong as the update operations that take it: keep a StateRules
  `by` field out of every update input a caller who should not edit what
  the state freezes can write, or list it in Constants' `fields` (the
  build warns of a `@source` input that carries one). An upsert's update of
  the row its key holds (`upsertOne`, `upsertMany`, Go's `UpsertOne`,
  `UpsertMany`) runs through the core as `updateOne` does, so all three
  hold it. A raw SQL write and the bulk and hard writes (`updateMany`,
  `UpdateMany`) skip all three and consume no sign-off: use them only to
  repair a row. The core reads no value of a field encrypted at rest or
  a list or map of date-times, so the build refuses one in Constants,
  StateRules' `required` and `frozen` and `resetOn`.
- For a row a worker leases, a row retried with a wait, a row a device or
  agent keeps alive, or usage capped per period, implement Lease, Retries,
  Presence and Budget on the table beside its Workflow field (D104), never
  a lease column, a retry counter or a quota of your own:
  `implements Lease<Job, { onExpiry: { transition: "queued"; from:
  ["running"] }; requireToken: true; overridePermission: "jobs.override"
  }>`, `Retries<Job, { classes: { timeout: { attempts: 5; backoff: {
  firstMs: 60000; maxMs: 600000 } }; build: { attempts: 1 } };
  totalAttempts: 6; exhaustedState: "failed"; retryInto: ["running"];
  then: { transition: "queued"; from: ["waiting"] }; keyField: "revision"
  }>`, `Presence<Session, { ttlMs: 180000; ttlByState: { turn: 900000 };
  principalField: "device"; onMissed: { ... }; releaseLeases: ["Job"] }>`
  and `Budget<Account, { meters: { questions: { limit: 40; reset:
  "hourly"; scope: "workspace" }; tokens: { limit: 1000000; reset:
  "daily"; window: "rolling" } }; observePermission: "accounts.observe"
  }>`. Lease: `lease.acquire` answers the fencing token; every write under
  the lease presents it as its precondition, `{ Lease: { token } }`: an
  API call in its body's `preconditions` member (`sdk.job.lease.heartbeat(id,
  { preconditions: { Lease: { token } } })`, the MCP tool's `preconditions`
  argument), a repository write in its options
  (`updateOne(id, update, { preconditions })`, Go's
  `orm.WithPreconditions(ctx, rules.Preconditions{...})`), never a header.
  On `token_stale` the process lost the lease: stop writing for the row.
  A lapsed lease expires when its deadline falls due, `onExpiry` moving
  the row back. To expire every lease of a holder that is gone (a worker
  process that died), call `lease.expireHolder({ holder })`, an operation
  of the table as a whole with no key (`POST /api/job/lease/expire-holder`,
  `sdk.job.lease.expireHolder({ holder })`), as a caller holding
  `overridePermission`; it expires each lease through `expire`, spares one
  renewed after `notRenewedAfter`, and answers `{ expired, reasons, ids }`.
  Lease takes no `sweepMs` or `directOn` on a table. Retries: a class's `backoff` sets `retryAt`,
  until which a move into `retryInto` and Lease's `acquire` are
  `backing_off`; `then` moves the row back when it ends; `giveUpAfterMs`
  exhausts after a while; `window: { attempts, ms }` caps starts
  (`throttled`); `keyField` starts the counts again at each new value of
  a field of yours (never one named `version`, which a behavior table
  keeps in `_version`); `resultField` keeps the last kept attempt's
  `recordAttempt({ result })` on the row. Presence:
  only the principal `principalField` holds beats (`not_principal`);
  `ttlByState` keeps a state's rows present longer, counted from the later
  of the last beat and the state's entry; a miss moves the row by
  `onMissed` and expires the principal's leases on the `releaseLeases`
  tables, which needs that Lease's `overridePermission` on the worker:
  `@behaviorWorker(Session, { permissions: ["jobs.override"] })`; a table
  with both Lease and Presence lists `"Presence.miss"` in Lease's
  `exempt`. Budget: `reset` is `hourly`, `daily`, `weekly`, `monthly` (UTC)
  or `{ everyMs }`; `window: "rolling"` counts the last period; `scope`
  names a to-one relation whose table implements Budget with the meter;
  `observe({ meter, used, limit?, resetsAt? })` takes a provider's figure
  in place of the count until `resetsAt` or the next period, for a caller
  with `observePermission`; set a `limitField` meter's limit by updating
  the field, not `setLimit`. Serve the operations with
  `@behaviorOperations(Table)` and run Lease's expiry, Retries' `then` and
  Presence's miss with `@behaviorWorker(Table)`; Budget needs no worker.
  The tables have no upserts. A raw SQL write of a `lease_*`, `retries_*`
  or `presence_*` column or a `*_budget_*` row is never refused but runs
  no rule and re-arms no deadline: repair with the operations
  (`lease.release` with `overridePermission`, `lease.resetExpiries`,
  `budget.setLimit`) where you can.
- When a row has named roles that subjects take and leave (an accountable
  person and responsible agents, a document's owner and editors, a
  ticket's assignees, handles an agent claims), implement Seats on the
  table rather than a column per role or an assignee table of your own:
  `implements Seats<Problem, { seats: { accountable: { max: 1; onFull:
  "displace"; take: "problems.own"; assign: "problems.assign" };
  responsible: { fromField: "agent"; take: "problems.work" }; handles: {
  max: 5; assign: "problems.release" } } }>` (D104). `take` is what a
  caller needs to seat itself (give every seat a `by` names one, or any
  caller takes it and makes the move; the build warns), `assign` what it
  needs to seat or unseat another; a caller leaves its own seat freely.
  `fromField` seats the subject an own field holds, who cannot leave
  (`held_by_field`) and is never displaced: it is read from the field, so
  freeze the field with Constants or keep it out of every update input a
  caller who should not sit there can write. An update that gives the
  field a new subject takes the seat past no permission, but is held to
  `max` (`seat_full` under `refuse`; `displace` unseats the longest
  seated). Name a seat in a Workflow
  transition's or a StateRules state's `by` as `seat:<name>`:
  `{ from: "review"; to: "done"; by: ["seat:accountable"] }`. Calls are
  `seats.takeSeat({ seat, subject? })`, `leaveSeat` and the read
  `listSeats`; a repeat answers `unchanged: true`.
- When a table repeats one of the core's bundles, implement the bundle
  rather than wiring its parts by hand (D103, step 5): `implements
  Reservation<Booking, { resource: "room"; interval: { start: "startsAt";
  end: "endsAt" }; amount: "priceCents"; currency: "GBP" }>` for a booking
  that holds a Calendar's time and waits for its payment; `Barrier<Rollout,
  { rows: "Agent"; link: "rollout"; timeoutMs: 300000; releasePermission:
  "rollouts.release" }>` for a row that waits for its related rows to
  finish; `Mailbox<Message, { ttlMs: 30000; takePermission: "messages.take"
  }>` for a message a taker leases, the table declaring `createdBy`; and
  `Assignment<Problem, { take: "problems.take"; assign: "problems.assign"
  }>` for one assignee, named `seat:assignee` in a `by`. In the data forms
  write `"bundles": [{ "name": "Reservation", "settings": { ... } }]`. The
  loader expands a bundle into its parts, each named as the use it is
  (`status`, `holds_state`, the `holds` and `payments` operations), so do
  not also write a part, or declare the field a part is anchored on (the
  build refuses both). A Barrier is released once every row is ready,
  at its timeout, or by a go-ahead from a caller who holds
  `releasePermission`: its gate exempts those two (Rollups'
  `exemptions`).
  `superschematic format` writes the bundle, not its parts.
- When a row's status should follow what an outside system reports (a
  sandbox at its provider, a deployment at its platform, a payment at its
  processor), type a field as a Reconcile beside the Workflow field rather
  than setting the status from your poller:
  `observed: Reconcile<{ status: "status"; unreachable: "unreachable";
  staleAfterMs: 300000; observePermission: "sandboxes.observe" }>` (D104).
  Your poller calls `observed.observe({ state, at })` with `at` the time it
  saw the state, in epoch milliseconds in the server's clock (a later one
  is refused); an older or equal one changes nothing. The core moves the
  status along the fewest transitions, each as the poller, so give the
  poller the transitions' permissions and seats, or a step it may not make
  stops the path and records `drift` (`{ status, observed, code }`)
  rather than failing the call. With `staleAfterMs`, a `@behaviorWorker`
  moves a row no report has reached to `unreachable`, which every state but
  a terminal one must reach and which must reach every state (the build
  refuses otherwise). On a table with Lease, list `"Reconcile.observe"`
  (and `"Seats.takeSeat"`, `"Seats.leaveSeat"` for Seats) in Lease's
  `exempt` to let them through another principal's lease. A raw SQL write
  of a `*_seats_occupants` row, of an `observed_*` column or of the status
  is never refused but runs none of their rules and re-arms nothing until
  the stale deadline falls due: repair with `seats.leaveSeat` by a caller
  holding `assign`, or a newer observation, where you can.
- When a row wakes on times its users or agents set (reminders, an agent's
  wake-ups, a recurring invoice, a digest, a report's delivery), implement
  Schedules on the table rather than a `@job` per schedule, a cron parser
  of your own or a poller over a `next_run` column:
  `implements Schedules<Problem, { max: 10; kinds: ["after", "every",
  "cron"]; timeZone: "America/New_York"; outcomes: ["told", "missed"];
  retry: { outcome: "missed"; afterMs: 300000 }; endOn: { enters: ["done",
  "dropped"] }; permission: "problems.schedule" }>` (D104), beside a
  Workflow field when it uses `endOn`. `minMs` (a minute) and `maxMs`
  (thirty days) bound every delay, interval and cron line. Calls are
  `schedules.setSchedule({ name, after? | every? | cron?, timeZone? })`,
  one live schedule per name (the same spec again answers `unchanged`,
  another replaces it), `pauseSchedule`, `resumeSchedule`,
  `cancelSchedule`, `reportRun({ name, run, attempt?, outcome })` and the read
  `listSchedules`. A run fires once however late it is, on the API's
  `@behaviorWorker(Problem)`, which you must declare (give it the
  config's `permission`, so its handler can report), and its event `run`
  reaches your `Workers` method, `problemWakeUpsSchedulesRun(event, tx,
  signal)` in TypeScript (`ProblemWakeUpsSchedulesRun(ctx, tx, event)` in Go,
  `problem_wake_ups_schedules_run(&self, event, run)` in Rust). Answer it
  there: do the work, then `reportRun` through `tx` (Rust: `run.operation`)
  with the payload's `run` and `attempt`, so the report commits with the
  event's completion and a late one of an earlier attempt changes nothing;
  return an error to have it tried again after the queue's backoff. An
  event comes at least once, so be idempotent by the row's key and the
  payload's `name`, `setAt`, `run` and `attempt` (a name's runs count on
  across a replace and a set again), and complete one whose row is gone
  (`not_found`). A
  reported `retry` outcome fires the run again as its next attempt. Write
  a cron line as five fields (Vixie cron, names allowed, `@daily` and the
  like); seconds, `L`, `W`, `#` and `?` are refused. On a table with
  Lease, list `"Schedules.reportRun"` (and the other operations callers
  make) in Lease's `exempt`. A raw SQL write of a
  `*_schedules_schedules` row, of a deadline message or of an event
  message is never refused but runs none of Schedules' rules: the row is
  read as it is at the schedule's next fire, nothing re-arms on it, and an
  event deleted with SQL is never handed on. Repair with the operations
  (`pauseSchedule`, `resumeSchedule`, a replacing `setSchedule`,
  `cancelSchedule`) where you can.
- When work runs on one of several interchangeable rows that a provider
  can refuse for a while (a person's accounts at model vendors, paid
  keys, payment processors, SMS gateways, API credentials), implement Pool
  on the table, beside Budget when you meter it, rather than an
  `available` column, a selector over your own columns or a poller:
  `implements Pool<Account, { order: "rank"; outForMs: 1800000;
  recheckAfterMs: 120000; permission: "accounts.pool" }>` (D104), `order`
  an own number field, lowest first. Pick with `pool.pick({ match: {
  owner }, prefer: { vendor }, exclude: [<keys tried this attempt>] })`,
  an operation of the table as a whole with no key (`POST
  /api/account/pool/pick`, `sdk.account.pool.pick({ ... })`, the MCP tool
  `account_pool_pick`); it answers `{ member: { key, availability, order,
  preferred } }`, the open members `prefer` keeps first, then its near
  ones, then the rest, or `{ member: null, until }`: wait until `until` on
  a deadline of your own, never in a loop that picks again. On an
  `@audience` table a member the caller does not see is answered as
  `{ member: null }`, so `match` the caller's own (`{ owner }`). When the
  provider refuses, call `pool.markOut(key, { until?, reason })` with the
  time it names (thirty minutes when it names none); an out member keeps
  the later time. An out member comes back only through
  `pool.reportRoom(key, { room: true })` made at or after its `outUntil`,
  never by the clock: its recheck falls due then and every
  `recheckAfterMs` after on the API's `@behaviorWorker(Account)`, which
  you must declare with the config's `permission`, and its event
  `recheck` reaches your `Workers` method `accountRechecksPoolRecheck(event,
  tx, signal)` (`AccountRechecksPoolRecheck(ctx, tx, event)` in Go,
  `account_rechecks_pool_recheck(&self, event, run)` in Rust). Answer it
  there: ask the provider, then `reportRoom` through `tx` with `room`,
  `near` and `resetsAt` as the provider gives them; the core calls no
  provider. Be idempotent by the row's key and the payload's `dueAt`, and
  complete an event whose row is gone (`not_found`). With Budget on the
  table, a member with a full meter counts as out at `pick` until the
  meter has room again; no column of Budget's needs reading. On a table
  with Lease, list `"Pool.markOut"` and `"Pool.reportRoom"` in Lease's
  `exempt`. A null member of `match` or `prefer` names the members whose
  field holds no value, and an absent one names every member: leave a
  member out to pick whatever it holds (a Rust server still reads a
  request body's null member as absent). `match` and `prefer` also take
  the state of a Workflow field of the table (`{ status: "active" }`). A raw SQL
  write of a `pool_*` column is never refused but runs none of Pool's
  rules and re-arms no recheck: repair with `markOut` and `reportRoom`
  where you can.
- When a row waits for the rows that point at it (a batch done once its
  steps are, a barrier released once every agent is ready, D104),
  implement Rollups on the table rather than a count column you keep by
  hand: `implements Rollups<Batch, { rollups: { done: { schema: "Step";
  link: "batch"; function: "all"; outcomes: ["success"]; gatedStates:
  ["done"] } } }>`, `schema` the table that points here and `link` its
  `Relation<Batch>`, the rows `steps: HasMany<Step>` lists. A transition
  into a gated state is refused as `not_held` until the rollup holds;
  the table that points here must compose a behavior (Workflow for `all`
  and `any`), and `latest` is not yet taken on a table. No column holds a
  value and no route reads one yet.
- When rows wait for other rows (a step after the steps before it),
  implement Dependencies on the table, beside its Workflow, rather than a
  `blocked_by` column: `implements Dependencies<Step, { gatedStates:
  ["doing", "done"] }>`. Add an edge with `dependencies.addBlocker(key,
  { id })` (`POST /api/step/{id}/dependencies/add-blocker`), or in a
  create's parameters; a move into a gated state is refused as `blocked`
  while a blocker is not done with an outcome `satisfiedBy` lists, and a
  cycle as `cycle`. A table serves no `listDependents`. A raw SQL
  write of the `<table>_dependencies_blockers` sub-table is never refused
  but runs none of its checks: add and remove edges through the
  operations.
- When a row's create should make a fixed set of child rows (a batch's
  steps, a release's checks), implement Blueprint on the table rather than
  creating them in app code (D149): `implements Blueprint<Batch, { schema:
  "Job"; parentLink: "batch"; keyField: "step"; steps: { fetch: {}; index:
  { after: ["fetch"] } }; copyFields: ["topic"] }>`. The child table has a
  `batch: Relation<Batch>`, a string `step`, Constants over `step` and the
  copied fields, and Dependencies when a step has `after`. The create
  stamps every child in its own write, blocked after its steps; a `when`
  (`{ field, equals }` or `{ field, includes }`) leaves a step out. Steps
  are inline, with no `from`. `children` is computed at
  a read and no column holds it; the table has no upserts.
- When a row needs a number a person reads (an invoice's INV-2026-0042,
  a ticket's T-17), type a field as a Numbering rather than a counter
  column of your own or a database sequence: `number: Numbering<{ format:
  "INV-{yyyy}-{seq:4}"; scope: { link: "customer" }; reset: "yearly" }>`
  (D56, D103). The format prints `{seq}` or `{seq:N}` exactly once, and
  `{yyyy}` or `{yy}`; `scope.link` names a required to-one relation, and
  `reset: "yearly"` needs the year in the format. Add `@index<T>(["customer",
  "number"], { unique: true })` to hold a label unique within its scope:
  the core keeps no index of labels. A create takes the next number, a
  refused one takes none, and a delete leaves a gap. Rows made before the
  table numbered get theirs from `number.assignNumber`, in the year of
  their `createdAt`. While the table has rows, keep the format, the scope
  and the reset, and keep Numbering. The table has no upserts.
- When changes of a row's own fields must be kept, or go through a
  reviewer, implement Revisions on the table: `implements Revisions<Policy,
  { review: { permission: "policies.review" } }>` (D16, D103). Each create
  and change keeps a revision (`revisions.listRevisions`,
  `revisions.getRevision`). With `review`, a caller proposes a merge patch
  (`revisions.propose({ patch, note?, evidence? })`) and a caller holding
  the permission approves it (`revisions.approve({ proposal })`), which
  writes it through every rule an update meets, or rejects it. Hold the
  patch's own-field validation in the API or the reviewer's eyes: the core
  holds it to the behaviors' rules alone. Revisions cannot be removed from
  a table with rows. For history alone, `@versioned` is the lighter
  choice, on Postgres or SQLite.
- When a row needs a discussion (a ticket's, a change under review's, an
  incident's), implement Comments on the table rather than a `HasMany` of
  notes: `implements Comments<Ticket, { moderatePermission:
  "tickets.moderate"; editWindowMs: 900000 }>` (D77, D103). It keeps the
  messages, edits and reactions in sub-tables of the row, with threads one
  level deep, quotes, mentions, ref, action and code blocks, pins and
  resolved threads (`comments.post`, `edit`, `deleteMessage`, `purge`,
  `react`, `pin`, `resolve`, `listMessages`, ...). Every write is beside the
  row: it moves no version or ETag of the row and no other behavior's
  guard is asked, so a Lease does not stop a reply; do not present a Lease
  token to a post, which is refused. Pass `clientId` on a post a client
  may retry. Development mode (`superschematic-dev`) also runs streamed
  replies (`begin`, `appendDraft`, `finish`, `interrupt`, the `draft`
  signal on its event stream with `signals=1`), read state (`markRead`,
  `follow`, `unread`, `readUpTo`) and the `inbox`. In a build, a table's
  generated API serves none of those yet, nor the deliveries' claims,
  search or `moveAnchor`: the build refuses their config members
  (`composeTimeoutMs`, `deliverPermission`, `anchorPermission`, ...) and
  leaves their operations out; an in-app inbox is the notifier's (D153),
  though Comments raises nothing into it yet. A message's attachment
  block may name a file of the row's own `@attachments` as
  `attachment:<id>` (D154). Comments cannot be removed from a table with
  rows.
- When users can report content or moderators need to remove rows, time out
  or ban accounts, or escalate severe abuse, compose `Moderation` on each
  reportable table (`implements Moderation<Post, { reasons, moderatorPermission,
  escalatePermission?, ownerPermission?, tombstoneField, authorField }>`) and
  declare the four auto-filled structural tables in the same DB schema:
  `@moderation("reports")`, `@moderation("restrictions")`, `@moderation("audit")`,
  and `@moderation("escalations") @queue()` (#931). Never put `@searchable` or
  `@audience` on `@moderation` tables (the compiler refuses it so reporter IDs
  and internal notes cannot leak). Expose report, queue, and atomic act routes
  with `@moderationOperations(Post)` in the API schema: when
  `@moderation("restrictions")` is present, generated TypeScript, Go, and Rust
  servers wrap authentication at the identity seam so bans return `403
  account_banned` and timeouts allow reads while returning `403
  account_timed_out` on writes across REST, behavior ops, MCP, and `actingFor`
  agent runs. Removed rows automatically mask `tombstoneField` on non-moderator
  `@source` views and `Comments` reads.
- When a model should fill fields of a row from its other fields (a
  ticket's category, an article's summary), implement Derived on the
  table rather than a worker that writes columns of its own: `implements
  Derived<Ticket, { fields: { category: { from: ["subject", "body"];
  instruction: "Classify the request."; model: "standard" } }; permission:
  "tickets.derive" }>` (D73, D103). Type each derived field as the answer
  you want, an enum for a pick: its JSON Schema is the output the model is
  asked for, and a value it refuses counts an attempt. A deriver holding
  the permission pulls with `derived.staleDerivations` and settles with
  `derived.settleDerivations`, presenting each item's `sourceHash`; both
  take no key. A caller's write of a derived field overrides it until
  `derived.rederive`. A `from` may follow a to-one relation
  (`"customer.tier"`): don't copy a linked row's field onto the row to
  derive from it. Never derive from a `Secret<T>` field. A `@deriver`
  of a TypeScript, Rust or Go API runs that loop as a deployable of the
  stack (D146): name the tables in `schemas` and implement one method per
  derived field in `createDerivers` (TypeScript), `create_derivers` (Rust)
  or `NewDerivers` (Go). A Go API's deriver fills tables alone. Map the
  model labels to provider's models per environment in the deriver's
  settings element, `{ of: ShopCart, deriver: "TriageTickets", models: {
  standard: "<model>" }, dailyCostCapMicros: 5_000_000 }`, rather than in
  code: a method reads `providerModel`, and the cap stops its calls for
  the UTC day once the `usage.costMicros` its answers report reach it
  (#651). Once one environment maps a deriver's labels, every environment
  that runs it maps each one.
- When each field must say who set it, or a model's answers must wait
  for a person, implement Provenance beside it: `implements
  Provenance<Ticket, { review: { sources: ["Derived"]; below: 0.8;
  permission: "tickets.review" }; gates: { assigned: { reviewed:
  ["category"] } } }>` (D73, D103). A write from a source below the
  confidence is proposed until `provenance.accept` or `provenance.reject`;
  `provenance_in_review` is a column to list the queue by; a gate holds
  the Workflow's move into its state. For who wrote the row as a whole,
  the audit fields (`createdBy`, `updatedBy`, D87) are enough. Neither
  behavior can be removed from a table with rows.
- When a table sells units or books time, implement the commerce
  behaviors on it rather than counters and overlap checks of your own
  (D70, D103): `implements Stock<Inventory, { permission: "stock.adjust";
  price: { field: "priceCents"; currency: "GBP" } }>` on what is counted,
  `implements Calendar<Desk, { timeZone: "Europe/London"; hours: { mon:
  [["09:00", "17:30"]] }; capacity: 1; permission: "desk.manage" }>` on
  what is booked, `implements Holds<Checkout, { holds: { lines: { each: {
  field: "lines"; target: "inventoryId" }; schema: "Inventory"; quantity:
  { field: "quantity" } } }; takeOn: ["held"]; commitOn: ["placed"];
  releaseOn: ["expired", "cancelled"] }>` beside a `status: Workflow<{ ...
  }>` on the claim, and `implements Payments<Order, { amount: { field:
  "totalCents" }; currency: "GBP"; require: { placed: "paid" }; record: {
  permission: "payments.record" } }>` on what is paid. A hold names a
  table that implements `Supply` (Stock, Calendar, or a behavior of your
  own), through an `each` list or a to-one relation (`link`). Move the
  claim's status to take, commit and release; never call a supply's
  `holdFor` or `releaseFor` yourself, which is `not_requested`. Let a
  Timers deadline expire a hold. A take locks the supply rows it reads,
  so two claims for the last unit never both hold it. Never write
  `stock_on_hand`, `stock_held` or a behavior's sub-tables by hand: the
  ledger stops agreeing. Give no card fields to a schema; a card goes to
  the provider's hosted fields, and an adapter of your own records the
  provider's events with `payments.recordPaymentEvent`.
- A service's config is the `@envVars` class no other `@envVars` class
  extends; it holds the fields of each class it extends. Two `@envVars`
  classes that do not extend one another fail the load: make the
  settings class extend the one that declares a shared secret, as in
  `@envVars FinancesConfig extends FieldKeys`. Parts other code writes are
  plain classes the config composes, `implements Trait<WorkerEnv>,
  Trait<Partial<DeployEnv>>` (D120). A setting to change without a
  restart is `Runtime<T>`, which each loader's Live handle applies
  (D129).
- A required date or time column has no default unless it is `createdAt`
  or `updatedAt`: a posting date an import leaves out fails `NOT NULL`.
  Declare `Default<Temporal.DateTime, "now">` (or `Temporal.Date`) where
  the time of the insert is the right value.
- A `@projection`'s `migration` stamp names the migration pair the build
  writes, for a migration runner of the project's own (a stack builds the
  view from its plan and ignores it). The first build records the stamp
  in `projections.lock` beside the config; commit it. After that, a change
  to the projection, its doc comments included, fails `check` until it
  takes the stamp the message names, or, while no database has applied
  the old one, `superschematic build <db-dir> --rewrite-migration <stamp>`.
- A path parameter is in braces and names an argument:
  `@rest(HttpMethod.GET, "orders/{id}/export")`. A router's `orders/:id`
  is refused.
- The comment directly above a declaration is its documentation, in every
  generated language, OpenAPI and `COMMENT ON`. Leave a blank line under a
  note or a section banner (`// ---- Plaid ----`) that is not; a banner or
  rule at a comment's head is dropped anyway.

## Starting a project

Two commands write the boilerplate; don't write these files by hand:

```sh
superschematic init --superschematic <checkout>                                 # writes ./schemas
superschematic init --template api-auth --language typescript --superschematic <checkout>
superschematic new service shop-db --kind DB                                    # from the project or schemas root
superschematic new service shop-api --kind API
```

`init [<schemas-root>]` writes `superschematic.toml` (`--go-module-root`,
`--npm-scope`, and a `[paths]` table pointing the generated packages at
the checkout's runtimes), `tsconfig.base.json` (whose `paths` map
`@superschematic/*` and `superscalar` to the checkout and
`"<npm_scope>/*"` to `./services/*/src/index.ts`), the `.gitignore` for
`dist/` and `services/`. Pass `--template` to scaffold a wired starter
scenario under `services/` right away: `empty` (default), `api-db`
(DB + API with `@tableOperation` CRUD), `api-auth` (DB with the core
user/session/role model + API with `authDb`, `@userSessions`,
`@userAdministration` and `@auth`/`@requirePermission` CRUD),
`api-worker` (DB with `@queue()` + API with `@worker`), or `full-stack`
(DB with sign-in + API + `Site` wired with `calls`). Pair a scenario
template with `--language go|typescript|rust` (default `go`) to pick the
API server's language. superschematic is pre-release and
nothing is published, so it needs a checkout prepared with `make setup`:
`--superschematic` names it, else the checkout that holds the project.

`new service <name> --kind DB|API|General|Bucket|Site|MemoryStore|Tasks [--root <schemas-root>]`
writes `services/<name>/`: `schema.config.ts` with an `outputs` block
that loads, `package.json` (`<npm_scope>/<name>`), `tsconfig.json`,
`src/index.ts` and, for DB, API, General, MemoryStore and Tasks, a
starter `src/<name>.schema.ts` to rename and grow. Then it builds the
service once, which writes `src/service.generated.ts`, so other configs
can import its handle at once; a Tasks service, which nothing names, has
none. Wire services together afterwards in the
configs (`authDb`, `calls`, `buckets`, `memoryStores`, `rateLimitStore`,
`dependencies`).

Both refuse to replace a file that exists and write nothing then. Once
APIs exist, `superschematic stack init` writes the Stack service.

## Before you deploy

`stack dev` runs on your machine only. `stack bootstrap`, `stack secrets
set`, `stack deploy` and `stack destroy` act on cloud accounts and cost
money. Run `stack plan <environment>` and show it to the user, and run
those commands only when the user asks for that environment.

A generated CI deploy refuses a migration hazard unless the Stack
service's `acknowledgments/<environment>.json` names it, with the
service, the hazard id, the model hash it moves to and a reason. That
file is the user's sign-off: show them the hazards, and add an entry only
when they agree. `migrate analyze <db> --from-ref origin/main` gives a
plan a `safe`, `warn` or `blocked` verdict and the hash a deploy approval
pins.

On gcp, a worker whose settings give `maxInstances` above `instances`
scales its pool with its queue's depth; never write a scaler.

An image that needs OS packages or a build step of yours takes `images:
[{ of, packages?, extend? }]` in `@stack` (D144), `extend` a Dockerfile of
the project built on the generated image; never edit a generated
Dockerfile.

On the cloudflare target, a DB service that lists `postgres` first is a
Postgres outside Cloudflare (Neon, Supabase, Cloud SQL) that Workers reach
through a Hyperdrive config: the user makes the config, names its id in
the environment's `settings` (`{ of: FinancesDb, hyperdrive: "<id>" }`),
and keeps the database's connection string in `HYPERDRIVE_ORIGIN_<DB>`
for the deploy's migration and for `stack queue dead|retry|drop|backfill`,
which run from the user's machine against that origin and refuse a string
whose host, port or database is not the config's (it may name a migrator
user of its own). Several APIs over one database each take their own
config through `hyperdriveByAPI`. Don't make the
config or handle the connection string yourself. Queue workers there must be TypeScript; each
drains its queue once a minute under a Cron Trigger, a `@behaviorWorker`
its table's deadline, change and event queues, and a deadline or an
enqueue due before the next firing wakes it through a Workflow (D151).
An API over the user model signs users in there when its `authDb` is
that Postgres; each
password hash takes about 120 ms of CPU, so it needs Workers Paid.

On gcp, a name the target makes from an API's and a class's names and
that GCP would refuse as too long, such as a job's service account past
30 characters, is shortened to a prefix and a hash, with the whole name
in a label: don't rename a class to make it fit. A deployable the stack
declares by name is still refused when its name is too long.

## Reference

The binary prints its own references, written from what it links, its
extensions included, so they always match the compiler you build with.
Each is Markdown on stdout; save one to a scratch file or pipe it through
`grep` rather than reading it all:

| Command | What it lists |
| --- | --- |
| `superschematic catalog capabilities` | need → declaration → what is generated → what you write |
| `superschematic catalog scalars` | every scalar: its checks, its SQL type, its type in each language |
| `superschematic catalog decorators` | every decorator and wrapper: its TypeScript declaration, where it may sit, which kinds may use it |
| `superschematic catalog behaviors` | every behavior: its config, what it requires, the fields and operations it adds |

The decorator catalog is long. Find one entry with
``superschematic catalog decorators | grep -A 15 '^### `@paginated`'``.

Also:

- `superschematic json-schema` prints the schema the JSON and YAML forms
  of a schema file are checked against, an extension's decorators
  included, and `superschematic --help` lists the commands of the binary
  you run.
- The docs: <https://parable-work.github.io/superschematic/>. The guides
  under `guides/` cover each area; `reference/cli/` lists every command
  and flag. A page this skill names (`guides/notifications/`) is a path
  under that address.
- Code that must match another compiler's output (its DDL checks, Go
  shapes, Rust limit constants and `validate()`, the Rust reading of a
  null optional `Generic.JSON`, Go router refusals, TypeScript limit and
  enum text constants, union modules, an SDK's permissions entry and the
  package that reads YAML) sets the naming file's `[sql]`, `[go]`, `[rust]`,
  `[go_api]` and `[typescript]` tables (`reference/naming/`), not edits to
  generated files.
- A Rust API server that must read an input body as another compiler's
  router did sets the naming file's `[rust_api]` table
  (`reference/naming/`).

A binary older than the `catalog` command answers `unknown command
"catalog"`; read the docs site's capability map, scalar and decorator
pages instead, and tell the user the binary predates the command.
