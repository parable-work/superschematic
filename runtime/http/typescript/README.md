# HTTP runtime (TypeScript)

`@superschematic/http-runtime` is the runtime the generated TypeScript API
packages build their Hono router on. A service selects the TypeScript server
with `api: { enabled: true, language: "TYPESCRIPT" }` in its
`schema.config.ts`; the generator emits `<out>/api/<service>`
(`<scope>/<service>-api`), whose `buildRouter` mounts every operation through
this package. It is the sibling of `runtime/http/go` and `runtime/http/rust`
and keeps their wire contract:

| Outcome | Content type | Body |
|---|---|---|
| success | `application/json` | `{data, meta: {requestId}}` |
| failure | `application/problem+json` | RFC 9457: `type`, `title`, `status`, `detail`, `code`, `requestId`, `details`, extension members |

Its entry points:

- `@superschematic/http-runtime`, with no framework import:
  `RequestContext`, whose `responseHeaders` a route adds to whatever it
  answers (#1051), `HttpProblem` and the problem envelope, the success
  envelope and `OperationResult` for a non-200 status, path, query and
  body parameter decoding from `ParamSpec`s (`Identity.UUID` and
  `Temporal.DateTime` go through superscalar; primitives stay local), the
  permission gate, the service-caller verifier and credential sources
  (below), a token-bucket rate limiter with a pluggable store, and what a
  generated server reads at startup: the stack's derived config fields
  and a JSON-lines logger (below).
  `parseMinClientVersions` reads `MIN_CLIENT_VERSIONS`, the oldest
  version of each client an API serves (D143), and `loadMinClientVersions`
  reads it from the environment as a generated `EnvConfig` does;
  `clientTooOld` decides a request by its `X-Client-Version`,
  `<name>/<version>`, comparing as semantic versions (`compareVersions`),
  and a route mounted with `minClientVersions` in its options answers a
  listed client under its minimum 426 with the problem `client_too_old`
  before any other step, as the Go and Rust runtimes do
  (`runtime/http/testdata/client_version_parity.json`).
  A route whose spec says `idempotent` runs once per `Idempotency-Key`
  (D140): `runIdempotent` keeps an answer under 500 and answers a repeat
  with it and `Idempotent-Replay: true`, refuses the key with another
  request 422 `idempotency_key_reused` and a repeat while the first runs
  409 `idempotency_in_flight` with `Retry-After`. The router's options
  take the store, `idempotencyStore`: `postgresIdempotencyStore` over a
  pg pool or `sqliteIdempotencyStore` over a SQLite or D1 database, on
  the table a generated API package names (`idempotencyTable`), or
  `memoryIdempotencyStore` in a test. `isIdempotencyKey`,
  `idempotencyLookup` and `idempotencyRequestHash` answer as the Go
  runtime's do (`runtime/http/testdata/idempotency_parity.json`). The MCP
  endpoint sends a tool's `idempotencyKey` argument to such a route as the
  header.
  `readPage` reads a `@paginated` operation's `cursor` and `limit` (D60)
  with a query parameter's 400s; `encodeCursor`, `decodeCursor` and
  `pageFromRows` build its `Page`, `{items, next}`, as the Go and Rust
  runtimes do (`runtime/http/testdata/page_parity.json`), the encoder
  throwing for a key no router reads back. A sorted operation's spec has a
  `sort` (D60, amended): `readPage` reads it into `PageRequest.sort`,
  `{field, desc}`, its default filled in, and unbinds the cursor from it
  (`unbindCursor`); `bindPage` binds the `next` of a `Page`, or of an
  `OperationResult` holding one, to it (`bindCursor`), the base64url of
  `{"sort":"-placedAt","key":K}`. A cursor sent with another sort is the
  400 `SORTED_CURSOR_DETAIL`.
  `readFilter` reads a list operation's filters (`FilterBy`, D106), the
  bracket form `filter[field]=value` and `filter[field][op]=value`, against
  the operation's `FilterSpec`, and answers the typed filter an
  implementation takes: a member per field the request filters by
  (`EqualsFilter`, `OrderedFilter` or `TextFilter`), each value decoded as
  an item of a query list of the field's type is, a date and a decimal by
  the scalar library, and `{}` for a request with no filter. `readFilters` is the reader alone, each filter's field,
  operator and values as the query sent them, as the Go and Rust runtimes
  read them (`runtime/http/testdata/filter_parity.json`). A field or an
  operator the spec does not name, and a value its type refuses, are a 400
  at `filter[field]`.
  `tableRead`, `tableList`, `tableCreate`, `tableUpdate`, `tableDelete` and
  `tableRestore` (`src/table-routes.ts`) are the handlers of a generated router's table
  operations (D106), the routes of an API's operations marked
  `@tableOperation`, which have no implementation method. Each takes the
  repositories (`RouterOptions.orm`), the operation's `TableOperation`
  (its kind, its table's repository, the key and the parents its path
  names, the members of its result's view and of its body) and the decoded
  request, and runs in one transaction as the route's principal
  (`orm.as`) and as the behaviors' caller it gives: a read answers the
  view of the live row under the path's key and parents; a list a page
  through `findPage`, the request's filter mapped member for member
  (`tableFilter`: `contains` is `ilike` with `\`, `%` and `_` escaped),
  its search text, its sort and its cursor, the repository's page key; a
  create sets the body's members and each parent; an update the members
  the body sets, null clearing a column that may be null, and writes
  nothing for a body that sets none; a delete goes through `deleteOne`
  and answers the view as it was; a restore finds the deleted row, 404
  for a live one, and brings it back through `restore`, with the members
  its body sets when it takes one, and a list whose operation says
  `deleted` pages through the deleted rows, the last deleted first
  (#1360). A response holds the view's members alone. An error is mapped once the transaction has rolled back, with
  none of a statement's or the driver's words: no live row is 404
  `not_found`, a unique key another row holds (23505) and a delete of a
  row another still references (23503) 409 `conflict`, a
  relation's key that names no row (23503) 400 at the body's member
  (`reference`) or 404 for a parent's, any kind under a parent that is
  soft-deleted the parent's 404 before it reads or writes a row (#1046), a
  null a column does not take 400
  at the member (`required`), a write with no caller to stamp 401
  `unauthorized`, a cursor that names no row the refused-cursor 400, and a
  refusal of the behaviors' core what `behaviorOperation` answers. They
  read a table's columns from the definition its repository holds and
  know an error by its shape, importing neither `pg` nor the repositories.
  `batchOperation` (`src/batch-routes.ts`) runs one of them, or a behavior
  operation, once for each id of a batch in one transaction (#819): all or
  nothing, or each row in a savepoint, and again from its start when the
  database ends it to break a deadlock. `exportStream`
  (`src/export-routes.ts`) streams a list's pages as NDJSON, a page each
  time its client has taken the one before, and ends with an `$end` or an
  `$error` line; a route's establishes its caller anew before each page
  after the first (#820). `createImports`
  (`src/importer.ts`) runs an API's `@importer` classes (#820): it keeps a
  file in a bucket in parts (`src/import-file.ts`), and settles a line at a
  time through the table's one-row operations, as the person who started
  the import and as they are then.
  `behaviorCaller` and `behaviorOperation` (`src/behavior-routes.ts`) are
  the handlers of a generated router's behavior operations (D103), the
  routes an API's `@behaviorOperations` sets add, which run each operation
  through the database's repositories (`RouterOptions.orm`):
  `behaviorCaller(ctx)` is the caller the behaviors' core checks a
  behavior's own permissions against (`BehaviorCaller`, the shape of the
  rules adapter's `CoreCaller`): the principal with its permissions, each
  once, else a calling service standing in for one and holding none, else
  an empty subject. `behaviorOperation(run)` throws the core's refusal, or
  a repository's `NotFoundError` over one, as the `HttpProblem` of its
  status, code, message and details, and a refusal of status 500 as a
  plain error, so the route answers the server's own 500. Around a
  handler's own work over the repositories it throws their
  `NotFoundError` and `ParentNotFoundError` as a 404 and their
  `VersionConflictError` as a 409 too, and rethrows any other error, which
  the route answers 500. It knows a refusal by its shape and imports
  neither `pg` nor the adapter, so this entry stays free of them.
  `behaviorParams(input, optional)` gives a behavior route its input with
  each optional member that is null left out (D104): the API's types and
  MCP tool schemas take null for an optional member and a behavior's
  paramsSchema does not (Workflow's `from`), so a caller's `from: null`
  reaches the core absent; its third argument names the members it leaves
  out whatever their value, the input's `preconditions` among them.
  `behaviorPreconditions(input)` is what the input presents the core apart
  from the parameters (D16, D104): its `preconditions` member, each use's
  entry by its use id (`{ Lease: {
  token } }`), a null entry left out, which the route hands the
  repository's operation in its options beside the caller.
  `decodeParam` reads a path or query value from its strings; a query
  list accepts repeated keys and comma-separated values.
  `decodeJsonParam` reads every body parameter from its JSON value, with
  the schema runtimes' list rules. A value must arrive as its kind's JSON
  type (`type` otherwise); kind `object` goes through the generated parser
  of its type, and kind `json` (`Generic.JSON`) is any JSON value but
  null. An optional single `json` value takes null as a value: the
  implementation receives `null`, apart from an absent one (`undefined`).
  A list is its JSON array: `[]` satisfies a required list, list
  bounds apply to the outer list, and a null element is refused at
  `name[i]` (`required`). A list of lists (`T[][]`) travels only as a body
  parameter; `decodeListOfLists` also refuses a null inner list at
  `name[i]` (`required`) and a non-list inner value (`type`), and checks
  each element at `name[i][j]`. A map (`isMap`, `Record<string, T>`)
  also travels only as a body parameter; `decodeMap` takes a JSON object
  (`type` otherwise) and checks each value as a list element at
  `name[key]`, or, with `isArray`, each list value at `name[key]` and its
  elements at `name[key][i]`. List bounds do not bound a map. A spec's
  `scalar` carries its scalar type's lengths, pattern and range, checked
  on every value before the argument's own constraints; a constraint
  refusal names its rule (`pattern`, `minLength`, `maxLength`, `min`,
  `max`) in the detail's `errors`. The 400 detail carries the failing
  `path`. A list-of-lists result is sent with every nullish list as `[]`.
- `@superschematic/http-runtime/hono`, the Hono adapter. `mountOperation`
  runs the pipeline for one operation, in the Go router's order: request
  id, the webhook verifier, `@rateLimit`, `hono/body-limit`, the service
  step, `hono/bearer-auth` and the permission gate, then under `@timeout`
  parameter decoding, JSON parsing, the generated strict body parser and
  the implementation, and the envelope. It maps every failure to the
  problem envelope. `@rateLimit` keys a client by the transport's peer
  address (`remoteAddressKey`), which the adapter reads from
  `@hono/node-server`'s bindings, or from Bun's server when `app.fetch`
  gets it as its bindings, as a generated entrypoint hands it; behind a
  proxy you trust, pass
  `rateLimit: { keyOf: clientIpKey }` to key by the client IP it reports in
  `X-Forwarded-For`, which a client could otherwise write itself. `mountManualOperation` gates a `@manualRouteRegistration`
  operation and hands the Hono context to the service's own handler (a
  streaming response, say). An `@hmacVerified` operation's spec names its
  `webhookProvider`, and both mount it only with a `webhookVerifier`, Hono
  middleware that runs before every other step. It may read the body to
  check the signature; the route reads a copy taken before it ran.
  `jwtBodyHashVerifier` is a built-in one (D81), for a provider that signs
  each webhook with an ES256 JWT carrying the body's SHA-256, as Plaid
  does: it looks keys up by `kid` or fetches a JWKS, holds them by `kid`,
  and asks the provider at most once a minute. The runtime has no step that decrypts a request
  body or reads a multipart one, so the generator refuses an encrypted
  operation or a file upload that is not `@manualRouteRegistration`; the
  service's handler decrypts or reads the body itself. `notFoundHandler` and `errorHandler` cover the
  application root, and `disconnectSignal` aborts when the client leaves on
  `@hono/node-server`. `@timeout` answers 504, as the Go runtime does.
  Each route adds the headers of its request's `ctx.responseHeaders` to
  what it answers, a refusal as a success, where the answer does not
  carry the header itself (#1051). `RouterRuntimeOptions.responseHeaders`
  names such headers for every route: the adapter calls it for each
  request before every other step and sets what it returns on the
  context. A sandboxed file answer keeps its sandbox and takes the other
  directives of a `Content-Security-Policy` named in the file's headers,
  or on the context (`sandboxedPolicy`, #1047).
- `@superschematic/http-runtime/openapi`, what a generated router mounts
  beside its operations (D81): `mountOpenAPI` serves the document the
  package embeds at `GET /api/openapi.json`, with the running version and
  server URL (`openAPIVersion`, `openAPIBaseURL`, `1.0.0` and
  `http://localhost:8080` unless set), and its RapiDoc page at
  `GET /api/docs`, as the Go and Rust servers do, unless `serveOpenAPI` is
  false.
- `@superschematic/http-runtime/mcp`, the MCP endpoint of an API with
  `outputs.api.mcp` on (D81): `serveMcp` is the engine's stateless
  streamable HTTP transport over any tool set, and `mountMcp` mounts it at
  `POST /api/mcp` behind the router's auth gate, listing the tools whose
  routes the caller may call and running each `tools/call` in process
  through its operation's route. A tool's `filter` argument (`FilterBy`,
  D106), an object with a member per field holding a value or an object of
  operators, goes to the route's query as the bracket form, so the route's
  reader refuses a field, an operator or a value as it does any caller's.
  A tool marked `confirm`, whose invocation
  policy is ask, runs only once the person confirms the call (D93): a
  2026-07-28 client that elicits forms is asked with `elicitation/create`
  in an `input_required` result, any other gets a `confirmation_required`
  tool error with a `confirmationToken` to call again with;
  `McpConfirmations` (`src/mcpconfirm.ts`) signs and redeems both under
  `confirmationKey`. `src/mcp-parity.test.ts` replays the engine's MCP
  corpus through the transport, and `src/mcpconfirm.test.ts` holds the
  confirmations. `WebhookEndpoints` (`src/webhook-endpoints.ts`) runs the
  operations of an API's `@webhookEndpointOperations` set (#821), which a
  router mounts with `webhookEndpointOperation`: another system's URL for an
  event is a row of the event store's subscriptions, sent what a publish
  fans out by `mcpWebhookDeliverer`. The routes run in a Worker over D1
  (`test/workerd/fixtures/d1-webhook-endpoints`), and the deliverer in a
  container. `src/webhook-endpoints-parity.test.ts` holds both to the Go and
  Rust runtimes (`runtime/http/testdata/webhook_endpoints_parity.json`).
- `@superschematic/http-runtime/vfs`, a read-only virtual filesystem and
  in-memory POSIX bash session (`createVfsSession`, `projectMcpOps`,
  `createApiCommand`, `createVfsDataFs`, `inferDataBindings`, `ReadOnlyFs`,
  `DynamicLazyFs`) over any caller-scoped `McpToolSet`, backed by the
  optional peer `just-bash` (`just-bash/browser`, compatible with Bun,
  Node.js, and Cloudflare Workers under `nodejs_compat`). Projects
  authorized operations into `/ops/INDEX.tsv` (with required-parameter
  signatures) and `/ops/<area>/<handle>.md` (with response shapes from
  `tool.outputSchema` or `toolSet.openAPI`), mounts `/skills/` guides and
  `toolSet.instructions`, lazily projects authorized read-only collections
  and snapshots into `/data/`, and exposes the `api` CLI command with HTTP
  `428` confirmation handling (exit code `2`). `src/vfs/vfs.test.ts` tests
  all layers including Hono router + `createRouterMcpBridge` permission
  scoping.
- `@superschematic/http-runtime/postgres`, a `pg` Pool over a derived
  database connection, the Postgres value codec, the generated
  repositories' runtime, the behaviors' adapter on Postgres (D103,
  `src/rules.ts`), and a queue's enqueue and claims (below). It is the only
  entry that imports `pg`. The adapter applies a change set's row writes,
  its sub-table rows and its deadline arms and clears, messages of the
  table's deadline queue, in one unit; `runDeadline` runs a due deadline at
  the later of the host's clock and its time, spending a worker's claim of
  its message in that unit (`ran: false` with why `claim lost` when the
  claim is no longer held, `gone` when the row or the use is), and without
  a claim reads the arming before each run; `readSubRows` and
  `readArmedDeadlines` read a row's sub-table rows and armed deadlines.
  With a claim, a fire a guard vetoes is released, due again in a minute
  (`VETOED_RETRY_SECONDS`) counting no attempt (`ran: false` with why
  `vetoed`). `runChange` runs a message of a table's change queue, as its
  trigger wrote it, through the core's change command: the key and the
  images mapped by the layout and converted as a row read converts each
  column, a worker's claim of the message spent in the unit after the row
  writes (`claim lost` when it is no longer held), a gone row's deadline
  messages and, deleted for good, its sub-table rows deleted. `runRestore`
  brings a soft-deleted row back, with a patch of its own fields and the
  rows its behaviors bring back with it (#1360), and a delete stamps every
  row it takes. The adapter
  answers the core's `linked` read (a type's rows whose own field holds a
  key, a page at a time, in key order) and its `holding` read (a type's
  rows whose use's owned field holds a value, `readHolding`, by the
  layout's column of that field, D104) and its `rows` read (D104,
  `readRows`: a type's live rows each own field `equal` names holds, `IS
  NULL` for a null, a UUID field's value that is no UUID matching none, a
  page at a time in key order, each row with its rows of the sub-tables
  `tables` names, read by one query per sub-table per page), refused under
  a lock on SQLite and D1 as the linked read is; its `neighbor` read
  (#1316, `readNeighbor`: the one live row whose use's string field holds
  the nearest value before or after a value, by the column's bytes, among
  the rows `equal` keeps and no key of `except`, one read on that column's
  index), checked again in the unit when it is made under a lock on SQLite
  and D1 (#1360); its `above` and `below`
  walks (#1360, `readWalk`: the rows above or below a row by an own field
  that holds a parent's key, one recursive query each, over live or
  soft-deleted rows), a walk under a lock on SQLite and D1 checked again in
  the unit; its reads of what the caller may write, by the host's
  `writeFilter` beside its `readFilter`; its `composing` read (D77's
  primitive 3) from the layout, the types that compose a behavior in name
  order, none left out since a table's API authorizes; `runTableOperation` runs
  an operation of a table as a whole (D104), a command without a row,
  through the same host loop, each row its calls write held to its
  version, and one that writes no row applying nothing; and it passes a command's
  `preconditions` (D16, D104), each use's entry by its use id, to the core
  as the command or `ExecuteOptions.preconditions` gives them, which the
  core checks before it reads the row; it reads none of them. An owned or
  sub-table column of IR type `Generic.Int64` reaches the core as a number,
  from the BIGINT's text pg hands a pool that does not parse it too. Every row read holds the layout's
  audit fields (`createdBy`, D104) among the row's own fields, converted as
  an own column is (a UUID to base62, NULL absent); no change set writes
  one, and a change set with no writes (a Workflow repeat) applies
  nothing. An own or sub-table column of IR type `Generic.JSON` is bound
  as its JSON text whatever the value, a string, a number and a boolean
  among them, and read back parsed on SQLite (as pg parses JSONB on
  Postgres), so it reaches the core as it was written (D104). A generated repository whose table
  arms deadlines runs them with its `runDeadline` (typed
  `BehaviorDeadlines`), and one whose writes are heard runs its changes
  with its `runChange` (typed `BehaviorChanges`), each in its transaction;
  an operation of the table as a whole is a method of its use's member
  with no key (`TableOperations`, `RulesTableCallOptions`), run in the
  repository's transaction as the caller;
  and one whose behaviors keep sub-tables or arm deadlines has no upserts
  (`WithoutUpserts`), since an upsert applies no change set.
- `@superschematic/http-runtime/identity`, the core user model's runtime
  (D50, below). The main entry point does not load it.
- `@superschematic/http-runtime/providers`, the runtime extension points
  (D159): the five interfaces a provider package implements
  (`CredentialProvider`, `ChannelAdapter`, `SandboxProvider`,
  `ModelProvider`, `FileProcessor`), `defineProvider` and
  `checkProviderPackage`, which hold a package to its interface's
  contract, `providersFrom`, which reads the providers an environment's
  config names and runs each as its own principal (kind `extension`), and
  `Injection` and `useCredential`, through which a credential reaches only
  the runner. It imports node:async_hooks alone, as a Worker has it.
  `examples/runtime-providers` holds six provider packages.
- `@superschematic/http-runtime/buckets`, `openBucket`, which opens a
  `Bucket` on the provider a bucket connection names, under its prefix
  (#1088, below), importing that provider's module only when it opens
  one.
- `@superschematic/http-runtime/gcs`, a `Bucket` on GCS, or on an
  emulator that serves its API, over a derived bucket connection (below).
  It is the only entry that imports `@google-cloud/storage`.
- `@superschematic/http-runtime/redis`, a `MemoryStore` on Redis or
  Valkey over a derived memory store connection (D75, below). It is the
  only entry that imports `@redis/client`.
- `@superschematic/http-runtime/worker`, the claim loop of a stack's
  worker (D53, below). It imports nothing.
- `@superschematic/http-runtime/deriver`, the loop of a stack's deriver
  over tables that implement Derived (D146): `runDeriver` pulls each
  table's stale fields through its repository's `staleDerivations`, hands
  each to the project's answer, and settles the answers with
  `settleDerivations`. It imports nothing.
- `@superschematic/http-runtime/telemetry`, OpenTelemetry trace export
  for a stack's server, job and worker on Bun (D67, below). It is the
  only entry that imports the `@opentelemetry/*` packages, so the other
  entries bundle without them.
- `@superschematic/http-runtime/workers`, what a Worker's generated entry
  reads its env and bindings with on Cloudflare Workers (D64, below).
- `@superschematic/http-runtime/d1`, `SqlDatabase`, the runtime's copy of
  D1's interface, which `Deps.db` is for a database whose DB service lists
  `sqlite` first, `ping`, and the behaviors' adapter (D103, `src/rules.ts`)
  with `sqliteRulesStore`, which runs a command of a table that composes
  behaviors over the layout its generated `orm.ts` embeds. Its batch checks
  again each read made under a lock before it writes, a page of a `subRows`
  read over the rows of the page alone (#1360).
- `@superschematic/http-runtime/sqlite`, `openSqlite(path)`, a
  `SqlDatabase` over `bun:sqlite` for `stack dev`, and `sqliteFile(url)`,
  the path a `sqlite:` URL names. It runs under Bun alone.
- `@superschematic/http-runtime/r2`, a `Bucket` over a Worker's R2
  binding, which presigns S3 URLs with WebCrypto.
- `@superschematic/http-runtime/hyperdrive`, the request-scoped `pg` pool
  of a Worker over Postgres: `hyperdrivePool(binding)` over a Hyperdrive
  binding, and `workersPostgresPool(connectionString)` over a direct
  connection string, for a Worker under self-hosted or local `workerd`
  (#1084). Each opens a pool per `withHyperdrive` scope and ends it when
  the scope settles, so no socket crosses requests.
- `@superschematic/http-runtime/oidc`, the `oidc` auth provider's runtime
  (#1195): `OidcTokenVerifier`, which verifies ES256 and RS256 access and
  ID tokens against the issuer's JWKS, with the issuer's endpoints fixed or
  from its discovery document; `createOidcAuthenticator`, an `Authenticator`
  over a Bearer token or the encrypted session cookie;
  `createOidcAuthRoutes`, the `/login`, `/callback`, `/refresh`, `/logout`
  and `/me` routes as a Hono app; `OidcSessionCipher`, AES-256-GCM over
  WebCrypto; `extractOidcAccessToken`; `createOidcSignInRoutes`, `/login`
  and `/callback` that start a session of the project's own identity
  service, with `googleOidc` for Google and `refusalReturnTo` for the page
  a refused browser goes to; and `createOidcSignIn`, which an
  identity service takes as `signIn` to keep the issuer's users in the
  project's `User` table, and with `directory` to let the issuer's
  directory alone create them, by `mountScimRoutes` and `syncDirectory` of
  `@superschematic/http-runtime/identity` (#1323)
  ([OpenID Connect sign-in](https://parable-work.github.io/superschematic/guides/oidc/)).
- `@superschematic/http-runtime/perceptions`, `PerceptionsClient`, a
  read-only client of a Perceptions API over `fetch`, with `list`,
  `schema`, `query`, `searchOptions` and `hydrateByIds` (#1199).
- `@superschematic/http-runtime/lake`, the live data lake routes
  (#1200): `createLakeRoutes`, which serves the manifest and the query
  route behind a reader Bearer token, `compileLakeSelectSql`, and the
  executors `sqlDatabaseLakeExecutor` and `pgPoolLakeExecutor`
  ([Live data lake](https://parable-work.github.io/superschematic/guides/lake/)).
- `@superschematic/http-runtime/formulas`, what a host of a Formulas
  field that gives its source reads (#1314): `stripTypeScriptTypes`, the
  evaluator's `stripTypes` for a TypeScript source, and `computeFormulas`
  and `pendingFormulas`, which compute a row's `pending` answer for a
  settle made by hand. `createOrm(pool, { formulas, formulasCaller })`
  takes a formula evaluator (`@superschematic/formulas` makes one; the
  runtime depends on no evaluator) and settles the sources of each row a
  create, an update or an operation leaves stale, in the write's
  transaction, or in a second batch on D1, as `formulasCaller` holding
  the permission the type's config names. A settle the core refuses
  leaves the row stale, and the write stands.

The main entry, `./hono`, `./openapi`, `./mcp`, `./workers`, `./d1`,
`./r2`, `./workers-telemetry`, `./providers`, `./builder`, `./keysig`,
`./oidc`, `./perceptions` and `./lake` import nothing from `node:` and
read no Bun global, so a Worker bundles them with no
`nodejs_compat`; `scripts/workers-check.mjs` holds them to it (below).

## Authentication and permissions

The generated operation table says what each route requires: `@publicRoute`,
an authenticated caller, or one of the `@requirePermission` permissions. The
runtime applies that requirement. It does not decide who the caller is.

- The router takes an `Authenticator`, `(ctx) => Promise<Principal | null>`.
  The Hono adapter extracts a Bearer token into `ctx.bearerToken`; an
  authenticator can read it, a header such as `X-API-Key`, an
  `Authorization` header of another scheme, or anything else on the
  request. No authenticator means every route that needs a caller
  answers 401. An authenticator that sets `readsAuthorization` reads the
  header itself, and the adapter does not run `hono/bearer-auth` for it.
- `hasAnyPermission` is the default matcher, with the Go `session`
  runtime's rule: permissions are dotted paths, a granted permission covers
  itself and every permission nested under it, and no permission covers
  everything.
- A project with its own vocabulary passes `permissionMatcher` in the
  router options: a root permission, roles resolved elsewhere. This is the
  counterpart of the Go runtime's `RequirePermissionsWith`.

Unless the schemas declare the core user model (Identity, below), identity
models and token formats of end users belong to the project's own package,
next to the auth provider it registers for the Go server. That package
supplies the `Authenticator` and, if it needs one, the
`PermissionMatcher`. A calling service is not an end user: it has its own
credential and step (D37).

## Service callers

A server that another server in a stack calls learns which deployable is
calling from a short-lived JWT in `Service-Authorization: Bearer <token>`,
beside the end user's own `Authorization` (D37, section 9 of
`docs/stack-model.md`).

- The router takes `authenticateService`, a `ServiceAuthenticator`
  (`(ctx) => Promise<ServiceCaller | null>`), beside `authenticate`. With
  one, every route verifies a service credential that is present and puts
  the caller (`deployable`, the APIs it `serves`, the credential's
  `subject`) on `ctx.serviceCaller`. A credential that does not verify is
  401 `service_unauthorized`, an identity the config does not list 403
  `service_forbidden`, keys that cannot be fetched 503
  `service_unavailable`.
- The operation table's `service` (`{ mode: 'require' | 'allow', from }`,
  from `@requireService` and `@allowService`) is applied right after,
  before the end-user step: `require` refuses a missing caller (401) or one
  `from` does not list (403), then runs the user clause if there is one;
  `allow` admits a listed caller with no end-user step at all, and sends
  anyone else through the user clause. An empty `from` lists every caller.
  Without `authenticateService`, a route with `service` answers 401
  `service_unauthorized` and other routes ignore the header.
- `serviceAuthenticator(config, { now, fetchKeys, readFile })` is the
  standard authenticator over the JSON config every runtime reads: per
  issuer, the audience, the algorithms (`RS256`, `ES256`, `EdDSA`), the
  keys or a `jwksUrl` (cached per URL, fetched again for an unknown kid or
  after an hour, at most once a minute), the claim that names the caller
  and the callers. It verifies with WebCrypto only.
- The credential sources a calling server passes to its SDK's
  `serviceCredential.token`: `googleIdTokenSource(audience)` (Cloud Run's
  metadata server), `tokenFileSource(path)` (a Kubernetes projected token)
  and `signedTokenSource(privateJwk, { issuer, subject, audience })` (an
  edge's Ed25519 key). Each caches its token; `token(true)` gets a new one.

None of this imports from `node:`, so it runs on Node.js 22.13 and later,
Bun and Cloudflare Workers. A token file (`tokenFileSource`,
`jwksBearerTokenFile`) and a CA file (`jwksCaFile`, a Kubernetes cluster's
CA, which the default key fetch trusts in place of the system's roots) are
read through `process.getBuiltinModule` on Node.js and Bun; elsewhere pass
`readFile`. The default fetch trusts a CA through Bun's `tls.ca`; Node.js's
fetch takes none, so there it refuses the fetch, and a deployment passes
`fetchKeys`.

## Share links and guests

A database with a `@shareLinks()` table has requests that carry a link's
token in the `Share-Link` header (#1360).

- `shareLinkAuthenticator({ inner, orm })` wraps the router's
  `authenticate` and reads the link behind it. A link that is unknown, ended
  or revoked is 403 `link_ended`, for a signed-in caller too. A signed-in
  caller keeps who they are and gains the link. A request with no credential
  becomes a caller of kind `link`, which reaches the public routes and those
  the build marked open to links; a link to edit answers it 401
  `sign_in_required`. A generated router does this itself.
- `Principal.guest` marks a person who sees only the rows that name them. An
  `Authenticator` may set it. The identity runtime reads it from the user and
  from the tenant's membership at each request.
- `claimInvitations(store, userId, address)`, of
  `@superschematic/http-runtime/identity`, gives a user the rows an address
  was invited to. The identity service calls it where an address is
  confirmed. A project with an authenticator of its own calls it itself, and
  vouches that the user holds the address.

## A schema and a caller for each request

A host may serve many Postgres schemas of one database from one process,
behind a pooler in transaction mode (PgBouncer, say), with a gateway in
front that has already resolved who calls and what they may do. Nothing of
that is known at startup, so two things are bound per request: the schema
the repositories run in, and what the router runs the request with.

### An ORM bound to a schema

`createOrm(pool, { schema })` (`OrmOptions.schema`) opens the repositories
bound to one schema. Every statement they run is in a transaction whose
first statement is `SET LOCAL search_path TO "<schema>"`:

- `orm.transaction(fn)` sets it after `BEGIN`, before a tenant's
  `set_config`. A nested transaction is a savepoint of it and sets nothing.
- A statement outside a transaction is wrapped in one of its own: a
  repository's read or write, `orm.query` and `orm.exec`, a declared
  query, a behavior's command, search, references and attachments.

`SET LOCAL` ends with its transaction, so a connection returns to the pool
with the `search_path` it had. The runtime never sets a session's
`search_path`. The path is the one schema alone: nothing falls back to
`public`, and `public` is a schema like any other when it is the one
named.

The name is checked when the ORM is opened (`checkSchemaName`): lowercase
ASCII letters, digits and underscores, beginning with a letter or an
underscore, at most 63 bytes, not beginning with `pg_`, and not
`information_schema`. Anything else throws `SchemaBindingError` there,
before any statement: the empty string, a `schema` member that is
`undefined` or `null`, and a name that fails the rule. Its `reason` is
`missing`, `empty`, `invalid` or `unsupported`. `requireSchema: true`
throws it for options that name no schema at all, so a host that failed to
resolve one opens no ORM on the connection's own `search_path`. Leave both
out and the ORM runs as before, statement for statement.

```ts
import { SchemaBindingError } from '@superschematic/http-runtime';
import { createOrm } from '@acme/shop-db-types/orm';

const orms = new Map<string, ShopDbOrm>();
/** One ORM per schema, each over the one pool. */
function ormFor(schema: string): ShopDbOrm {
  let orm = orms.get(schema);
  if (!orm) orms.set(schema, (orm = createOrm(pool, { schema, requireSchema: true })));
  return orm;
}
```

What else reads the schema's tables through a pool takes
`schemaPool(pool, schema)` (`./postgres`), a pool whose `query` runs each
statement in such a transaction: `enqueue` and `postgresQueue`,
`postgresIdentityStore`, `postgresIdempotencyStore`. An `enqueue` given the
ORM or a transaction of it is one of the ORM's statements.

What a transaction cannot hold is refused, not run unbound:

- A bound pool gives no connection of its own: `connect()` rejects with
  `SchemaBindingError`. So a queue's `slot`, whose advisory lock is the
  session's, throws over one.
- `LISTEN` is a session's too, and a pooler in transaction mode does not
  keep one. `createPostgresSubscriptionListener` opens a client of its own
  from the database's connection, which must reach Postgres itself, not
  the pooler. Its channel is the database's, so a change in one schema
  wakes the subscriptions of every schema: each wake runs the route again,
  bound to its own request's schema, and answers that schema's rows.
- SQLite has no schemas: `createOrm` of `./orm/sqlite` throws
  `SchemaBindingError` for `schema` and for `requireSchema`.

#### Extension schemas

With the schema alone on the `search_path`, an extension installed in
another schema, `public` among them, is not found: an unqualified
`pgcrypto` or `pg_trgm` function fails, and a `CITEXT` column's comparison
finds no `citext` operator and compares as text, with case, with no error.
`extensionSchemas` names the schemas that hold the extensions, after the
target one:

```ts
// CREATE SCHEMA extensions; CREATE EXTENSION citext SCHEMA extensions;
const orm = createOrm(pool, { schema: 'tenant_a', extensionSchemas: ['extensions'] });
// Each statement: SET LOCAL search_path TO "tenant_a", "extensions"
const bound = schemaPool(pool, 'tenant_a', { extensionSchemas: ['extensions'] });
```

- The path is the target schema, then each extension schema in the order
  given, and nothing else. `public` may be listed; it is never added.
  None, or an empty list, is the target schema alone, statement for
  statement as before.
- Each name is held to the schema rule. One named twice, one that is the
  target schema, a list that is no list of names, and a list with no
  target schema throw `SchemaBindingError` when the ORM is opened, before
  any statement.
- A name the target schema lacks resolves in an extension schema, so list
  a schema that holds extensions alone, such as one created for them. The
  repositories ask the catalog nothing; give the migrate runner the same
  list (`--extension-schema`), which refuses an extension schema that
  holds any relation that is no extension's.
- A pool `schemaPool` bound keeps its list: an ORM over it takes it, and
  is bound to no other.

### What a request runs with

`RouterRuntimeOptions.bind` (`./hono`), a generated router's
`RouterOptions.bind`, resolves a `RequestBinding` for each request from
its Hono context: the `implementations`, the `orm` opened for the
request's schema, or a `tx` over it, and the `caller`. The generated
`buildRequestRouter(bind, options)` builds the router from the binder
alone, with no implementations and no repositories of its own.

```ts
import { HttpProblem } from '@superschematic/http-runtime';
import { buildRequestRouter } from '@acme/shop-storefront-api';

app.route('/', buildRequestRouter(async c => {
  const resolved = await gateway.resolve(c.req.raw);
  if (!resolved) throw new HttpProblem(404, 'No such tenant', { code: 'tenant_not_found' });
  const orm = ormFor(resolved.schema);
  return {
    implementations: implementationsOver(orm),
    orm,
    caller: { principal: { subject: resolved.user }, permissions: resolved.permissions },
  };
}, {}));
```

- The binder runs once for each request, after the rate limit and the
  body limit and before the service step and the permission gate, on a
  public route too. The binding is set on the request's own context
  (`ctx.binding`, `requestBindingOf(ctx)`) and nowhere else, so no request
  reads another's.
- With a binder, the table, behavior, graph and row feature operations
  run through the binding's `tx`, else its `orm`, and never through
  `RouterOptions.orm`. A binding that names neither refuses the request
  (`RequestBindingError`, a 500), and so does one that resolved to no
  object, and one with no `implementations` on `buildRequestRouter`.
- A binder that throws an `HttpProblem` answers it. Any other failure is a
  500, or what `onError` makes of it.
- `tx` is a transaction the host opened, `orm.transaction(tx => ...)`
  around the request in its own middleware. Each operation runs in a
  savepoint of it, and the host commits it or rolls it back.
- The binder also runs for the requests the router dispatches in process,
  an MCP tool's call among them, so it resolves from the request's headers
  or the bindings. A multiplexed socket's subscriptions have no Hono
  context, and a router with a binder refuses them.

What the binding does not carry stays the router's: its identity service,
its idempotency store, its access log and its graphs' facades. Give each
what its own schema needs, or leave it out of a router that serves many.

### A caller a gateway resolved

A binding's `caller` is `{ principal, permissions }`: who calls, and the
permission set it holds for this request (#1097). The end-user step makes
one `Principal` of it (`externalPrincipal`) and holds it to the permission
gate an authenticator's principal passes (`authorize`, with the router's
`permissionMatcher`). A `@tableOperation`'s row rule and reveal
permissions and the caller of a behavior's command (`behaviorCaller`) read
that same principal, so they decide alike for both.

- A missing set, `null` and `[]` hold nothing: a route that requires a
  permission answers 403. A permission no route names covers nothing.
- Permissions are dotted names, as a route's are: `orders` covers
  `orders.read`. There is no wildcard and no permission that covers all.
- The principal's own `permissions` are dropped, never added to the set.
  What is no list names none, and a member that is no string is dropped.
- `caller: null` is no caller: a route that requires one answers 401. With
  no `caller` member the router's `authenticate` establishes it, and with
  no authenticator there is none.
- A caller with no subject refuses the request (`RequestBindingError`).
- The route does not parse `Authorization` for a request whose binding
  names its caller: the header is the gateway's to forward as it is.

An Approvals requirement with `recheckPermission` reads the permissions of
the subjects who signed earlier, which the adapter answers from the
database's identity tables. A host whose identity is elsewhere opens the
ORM with `permissionsLookup`, `({ subjects, agents }) => permissions by
subject`, which answers in their place:

```ts
const orm = createOrm(pool, {
  schema,
  permissionsLookup: ({ subjects }) => gateway.permissionsOf(subjects),
});
```

It is asked each time the core asks, so a permission revoked since the
request began is no longer held. Nothing is answered from the permission
set the request's caller came with: a host that means a recheck to read
that snapshot answers from it in its lookup. A subject the lookup leaves
out holds none, and so does every subject when it throws. With no lookup
and no identity tables every subject holds none.

### A hint to a behavior worker, after the commit

`createOrm(pool, { onBehaviorWake })` reports the behavior queues a
transaction wrote messages to, once it has committed (#1095): each
deadline a behavior armed, each event one emitted, and each row a
behavior's command wrote of a table that keeps a change queue. A host
publishes it, to Redis or to a bus in memory, so the worker that drains
many schemas hears of work at once. The database's wake table
(`outputs.sql.behaviorWake`) is the durable half: a trigger writes it in
the writer's own transaction, so it is there after a crash, and it hears
the writes the hook does not.

```ts
const orm = createOrm(pool, {
  schema,
  onBehaviorWake: wakes => bus.publish('behavior-wake', wakes),
});
```

Each entry is one queue: `schema`, the schema the ORM is bound to and the
wake table's `schema_name`; `queue`, the queue's table and its
`queue_name` (`ticket_deadline_queue`); `name`, its `@queue` class;
`kind`, `deadlines`, `changes` or `events`; and `dueAt`, the earliest time
a deadline the transaction armed is due, in epoch milliseconds, the
`due_at` its message holds. A queue of changes or events has no `dueAt`:
its messages are due when they are written, by the database's clock. An
ORM bound to no schema reports no `schema`, and guesses none.

- The hook is called once, after `COMMIT` has succeeded and the connection
  is back in the pool. A transaction that wrote no such message calls
  nothing, and neither does one that rolled back or whose `COMMIT` failed.
- A savepoint that is rolled back takes what it wrote with it; a released
  one hands it to the transaction.
- Every behavior command runs in a transaction, the caller's or one of its
  own, on an unbound pool and on one bound to a schema alike, so each is
  reported at the commit of the transaction that holds it. A transaction
  the host opened, a request's `tx` among them, reports at the host's
  commit, never when an operation inside it ends.
- `takeBehaviorWakes(tx)` (`./postgres`) returns what a transaction has
  collected so far and leaves the hook nothing of it, for a host that
  commits the work as part of something larger and sends the hint, or
  drops it, itself.
- What the hook returns is awaited before the write's promise resolves. A
  hook that throws or rejects is logged as a JSON line (`console.warn`)
  and the write stands.
- A message written past a behavior's command is in the wake table and
  not in the hint: a raw SQL or bulk write a change trigger hears, and a
  worker's release or retry of a message.

On SQLite and D1 the hook is called the same way, once the transaction
that holds the file, or D1's unit, has ended without a throw, with no
`schema`.

## Identity

`@superschematic/http-runtime/identity` is the TypeScript runtime of the
core user model (D50), the sibling of the Go
runtime's `identity` package, held to the same parity vectors
(`runtime/http/testdata/identity_parity.json`, whose harness
`runtime/http/testdata/README.md` states).

- `parseIdentityConfig` reads the identity config every runtime reads;
  `hashPassword` and `verifyPassword` write and read argon2id PHC strings
  (`node:crypto`'s `argon2`, so Node.js 24.7 or later, or Bun);
  `passwordProblem` is `Auth.Password`'s rule through superscalar;
  `newToken`, `newApiKey`, `hashToken`, `extractCredential`,
  `sessionCookie`, `clearCookie`, `crossOriginAllowed` (Go's
  `net/http.CrossOriginProtection`), `validPermission`,
  `effectivePermissions`, `uncovered` (the grant rule),
  `narrowPermissions` (what an API key holds of a role) and
  `capabilitiesOf` are the primitives the vectors pin. `routesOf` reads a
  generated operation table into the route requirements capabilities
  answers for, keyed by the OpenAPI operation id.
- `IdentityStore` is the storage interface. `SqlIdentityStore` implements
  it from the schema's identity descriptor, over `pg`
  (`postgresIdentityStore(pool, descriptor)`) or SQLite
  (`sqliteIdentityStore(client, descriptor)`, with `nodeSqlite` and
  `bunSqlite` binding an open `node:sqlite` or `bun:sqlite` database; the
  engine's `SqlDriver` is a client as it is). It quotes every name, parses a
  login with its scalar and looks it up by equality, and keeps an
  `Identity.UUID` key base62 on the wire and hyphenated in the database.
  On SQLite every operation runs synchronously, its transaction included.
  The package imports no driver: `pg` is an optional peer dependency.
  A descriptor with `apiKey` gives the store its API keys (`hasApiKeys`,
  `createApiKey`, `findApiKey`, `touchApiKey`, `listApiKeys`,
  `revokeApiKey`); one written before D114 has none, and its store refuses
  them.
- `IdentityService` holds every session, administration and API key
  operation, with the Go runtime's problems: 401 `invalid_credentials` and
  `unauthorized`, 403 `forbidden` and `cross_origin`, 404 `not_found`, 409
  `conflict`, 422 `invalid_permission`, and 400 `bad_request` with field
  errors. `identityAuthenticator(service)` is the router's
  `Authenticator`: the principal's subject is the user's id, its
  permissions the roles', and its claims carry the session id, login,
  name, transport and roles.
- `issueSession(userId, transport)` starts the session `login` does, for
  server code that has verified who the person is itself, and
  `userOfLogin(login)` finds the user. `issueSession` has no caller, so
  no route may pass it an id a request chose. `passwords: false` builds a
  service that checks and stores no password: `login`, `register`,
  `changePassword`, `setUserPassword` and `resetPassword` are 403, and
  `identityRoutes` leaves their routes out.
- An API key (D114) is `key_` and 43 characters of base64url, which a
  request carries as its bearer token wherever a session token goes, never
  in the cookie. It authenticates as its user whenever the store has the
  table: until it expires (`apiKeyMaxTtlSeconds` at most, 365 days by
  default), is revoked, or its user is disabled, with no idle timeout. A
  key made with permissions holds its user's roles narrowed to them
  (`narrowRoles`). Its principal has an empty `sessionId` and the key's id
  as `apiKeyId` (`identityPrincipalOf`), and the routes that act on the
  caller's own account (the session set's key routes, logout and
  changePassword) refuse it with 403.
- `identityHandler(service, op)` is the Hono handler of one operation of
  `ir/identity_routes.go`, in `ManualRouteHandler`'s shape;
  `identityRoutes` and `mountIdentityRoutes` lay them out as the Go
  runtime's `Service.Routes` does, and `identityCors` is the credentialed
  CORS middleware for the trusted origins. Every success is the `{data,
  meta}` envelope; logout, changePassword, setUserPassword, deleteRole,
  revokeApiKey and revokeUserApiKey answer `data: true`. The API key
  operations (createApiKey, listApiKeys and revokeApiKey in the session
  set; listUserApiKeys and revokeUserApiKey in the administration set) are
  in `identityRoutes` only for a service built with `apiKeys: true` for
  the first set and `apiKeyAdministration: true` for the second, as the
  API's `@userSessions({ apiKeys: true })` and `@userAdministration({
  apiKeys: true })` declare them; `identityHandler` answers each whatever
  the service's options.
- `identityCorsRoutes(app, service)` scopes that CORS to the app's own
  routes, for an app a server mounts beside others: the routers of the
  APIs a TypeScript server serves, or a router beside the engine's app.
  Hono merges the apps' routes, so middleware on a pattern such as
  `/api/*` would answer every app's requests under it. It returns a
  function that registers a route (`{ method, path }`, an operation table
  entry), called before the route's handler is mounted: a trusted origin's
  request that the route answers gets the CORS headers, and a trusted
  origin's preflight of its path that asks for a method the app registers
  there gets 204. Any other preflight passes on, to the app that
  registers the method or to not found, as the Go server hands each
  request, a preflight by the method it asks about, to the router of the
  API that registers it.
- `identityOperations` holds each operation's rule (public, a caller, or
  an administration permission) and rate limit (login 10, register 5,
  changePassword 10 and createApiKey 10 a minute per client).
  `identityOperationSpec` writes an operation table entry from them, and
  `mountIdentityOperations` mounts the routes through
  `mountManualOperation` with those entries, so the request id, the rate
  limit, the gate and the timeout run first: for a server whose router has
  no generated table, such as the engine.
- `identityRouterOptions(options)` checks a router's options and returns
  them with `identityAuthenticator(options.identity)` as `authenticate`: it
  refuses options without `identity`, and an `authenticate` beside it.

A generated router (`internal/generator/tsrestgen`) of an API whose authDb
has a `User` table takes `identity` in place of `authenticate` and passes
its options through `identityRouterOptions`, so every route authenticates
with the service. It registers each of its routes with
`identityCorsRoutes`, so its CORS answers its own routes alone, and mounts
each operation of the API's route sets with
`mountManualOperation(router, spec, identityHandler(service, name), ...)`,
with the rate limit and body limit of the spec and of the router's
options. Its `identityService(options)` builds the service with
`routes: routesOf(operationSpecs)`, so capabilities answers for every
operation of the API. The project builds the store from the authDb's
identity descriptor, which its generated TypeScript types export as
`identityDescriptor`:

```ts
import pg from 'pg';
import { parseIdentityConfig, postgresIdentityStore } from '@superschematic/http-runtime/identity';
import { identityDescriptor } from '@acme/shop-db-types/identity';
import { buildRouter, identityService } from '@acme/shop-storefront-api';

const identity = identityService({
  store: postgresIdentityStore(new pg.Pool({ connectionString: process.env.DATABASE_URL }), identityDescriptor),
  config: parseIdentityConfig(JSON.parse(process.env.IDENTITY_CONFIG ?? '{}')),
});
app.route('/', buildRouter(implementations, { identity }));
```

The store tests run on `node:sqlite` and `bun:sqlite` always, and on the
Postgres `SUPERSCHEMATIC_IDENTITY_TEST_DATABASE_URL` names when it is set.
`bun run test` ends by building the package and running
`scripts/identity-node-check.mjs` under Node.

## Agent transcripts

With `AgentsOptions.transcripts` configured, the TypeScript dispatcher keeps
short transcripts on the run row. At `liveTranscriptThreshold` (20 by default)
it stores immutable segments under `agent-runs/<encoded run ID>/live/`. The
run's `transcriptObject` points at the latest segment. Each segment has
`version: 1`, `previous` (the preceding object key or null), and `entries`.
A segment with `post: true` completes the last running call with the same tool
and optional reference. A finished run points at a redacted array under
`archive/`. Old standalone arrays remain readable.

Upgrade every reader before enabling the new writer on a shared bucket.
Use the runtime transcript API to read the chain. Go and Rust expose
structured content blocks as JSON text in their existing string fields.
Keep one dispatcher responsible for writing each live run. Give the runtime
read, write and delete access to its private bucket and keep the same bucket
available across restarts. Live objects can include provider state that the
model needs intact. Only the public transcript and finished array redact it.

Generated repositories conditionally update the head and counters in one
transaction. A custom adapter without `updateMany` must serialize concurrent
transactions for a run across processes. An upload whose commit outcome is
unknown can leave an unreferenced object. When reclaiming storage, follow
all live heads through their previous keys and allow for in-flight uploads
before removing unreferenced objects.

## A server in a stack

A stack derives config fields for each API a server serves (section 3.4
of `docs/stack-model.md`), and a platform sets each as one environment
variable per member of its value. The generated API package's
`loadEnvConfig()` and the server's generated entrypoint read them with
these, the twins of the Go runtime's `stackconfig` package (D51):

- `loadDatabase(field, env = process.env)` reads a database connection:
  `field_URL`, a connection string, or `field_CLOUD_SQL_INSTANCE`,
  `_DATABASE` and `_USER`, a Cloud SQL connector configuration, or on
  Workers `field_D1_BINDING` and `field_D1_DATABASE`, a D1 binding (D64).
  It returns a `DatabaseConnection`: a `Database`, `{ url }` or
  `{ cloudSql: { instance, database, user } }`, which a server opens a
  pool over, or `{ d1: { binding, database } }`.
- `loadService(field, env)` reads a service endpoint: `field_URL`, on
  Workers `field_BINDING_NAME` and `field_BINDING_WORKER`, the service
  binding the callee is reached through (D64), and, when
  `field_CREDENTIAL_SOURCE` is set, the members that source reads. It
  returns a `Service`, `{ url, binding?, credential? }`, whose credential
  is a
  `google-id-token` (`audience`), a `token-file` (`tokenFile`) or a
  `signed-token` (`audience`, `issuer`, `key`, a private JWK's JSON or,
  from the generic connector, an Ed25519 private key's PKCS#8 PEM, D63),
  with the `headers` that carry it when they are set.
- `loadBucket(field, env)` reads a bucket connection (D54): `field_NAME`,
  `field_ENDPOINT` when an emulator serves the bucket, and on Workers
  `field_BINDING`, the R2 binding, and `field_R2_ACCOUNT`,
  `field_R2_ACCESS_KEY_ID` and `field_R2_TOKEN`, the credential that signs
  its URLs (D64), with `field_R2_JURISDICTION` for a bucket in a
  jurisdiction, `eu` or `fedramp`, whose URLs name
  `<account>.<jurisdiction>.r2.cloudflarestorage.com` (D64, amended). It
  returns a `BucketConnection`, `{ name, endpoint?, binding?, r2? }`.
- `loadCallers(field, env)` reads an API's callers field
  (`<API>_CALLERS`): its issuers, keys and callers, as the
  `ServiceAuthConfig` that `serviceAuthenticator` takes. A key is a JWK's
  JSON, or an Ed25519 public key's SubjectPublicKeyInfo PEM from the
  generic connector, which `ed25519PublicJwkFromPem` reads as a JWK whose
  `kid` is its RFC 7638 thumbprint (D63).
- `serviceCredentialFor(credential)` maps a loaded credential onto the
  credential sources above, as an SDK's `serviceCredential`: `{ token,
  headers }`, with `Service-Authorization` alone when the credential names
  no headers.

Each refuses what Go's refuses, with the same messages: neither form of a
database or both, a partial Cloud SQL configuration, a credential member
its source does not read or one it reads that is unset, headers without
`Service-Authorization`, and a variable under a callers field that is no
member of it. A refusal is a `StackConfigError`, whose `problems` name
each variable at fault and never its value. An unset variable and an
empty one are alike, but under a callers field an empty optional member
is present and empty, as Go reads its environment. The vectors in
`runtime/http/testdata/stackconfig_parity.json`, which the Go runtime
writes from `ir.DerivedVariables` (`go test ./stackconfig -run
TestWriteParityVectors -update` in `runtime/http/go`), hold the three
runtimes to one encoding. The members only a Worker reads, a D1 binding, a
service binding and an R2 binding with its credential, are read here and
refused by the Go and Rust readers, which say only a Worker reads them; a
vector's `workerOnly` holds their refusal.

`createLogger(fields, { level, write })` returns a `Logger` that writes
one JSON object per line to stdout through `console.log`: `level`, `time`
and `msg`, then the fields it binds, then the call's own. `child(fields)`
binds more. It writes `info` and above unless `level` says otherwise, an
`Error` field as its message and a `bigint` as its decimal. It has no
dependency.

`connectPostgres(db, { pool, onIdleError })`, from
`@superschematic/http-runtime/postgres`, opens a `pg` Pool over a
`Database`: over a connection string with `pg`, or over a Cloud SQL
configuration through `@google-cloud/cloud-sql-connector`, logging in as
the IAM database user with no password, on the instance's public IP, as
the Go server's dialer does. Both are optional peer dependencies: a
server installs `pg`, and the connector only when some environment places
its database on Cloud SQL. A Cloud SQL configuration without the
connector is refused with an error that names the package. Every Cloud
SQL pool shares one connector, which ending the last pool closes. A pool
connects when first used, so a database that is not up fails a query, not
the open; the connector does read the instance's settings from the Cloud
SQL Admin API when the pool opens. `ping(pool, timeoutMs)` resolves when
`SELECT 1` answers in time, which is what `/readyz` asks of each pool.

A pool `connectPostgres` opens reads a BIGINT as a number, refused past
2^53 - 1 with an error that names the cast, a NUMERIC as its exact text
and a DATE as its `YYYY-MM-DD` text, as the TypeScript types hold them,
through type parsers of its own (`postgresTypeParsers`), never `pg.types`
(D79); `typeParsers: false` keeps pg's. The value codec of the same entry
reads and writes a column as the types hold it: `uuidToDb(id)` writes a
UUID, base62 on the wire or hyphenated, as the hyphenated text a `UUID`
column takes, and `uuidFromDb` reads one back as base62, the form
`ctx.principal.subject` and every generated type hold;
`decodeRow(row, fields)` reads a raw query's row by the fields a DB's
types package describes (a table's `columns` in its `./orm` entry, a
queue's `fields` in its `./queues` entry), and `encodeParam(value, codec)`
binds a value as its column takes it. Both go by the column's type, never
by the value's: a JSON or JSONB column is read as pg parses it, so a JSON
string stays a string, and bound as its JSON text, `null` the JSON null in
a column that may not be null.

`ormOf(pool, definition, user?)` runs a DB's generated repositories, which
its types' `./orm` entry describes and whose `createOrm(pool)` calls it
(D79): each table's statements, which the generator writes from the one
source the Go ORM's come from, filled in the Go ORM's order, so the two
send the same SQL. A repository reads and writes rows through the codec;
`withUser(id)` and `as(principal)` act as a user, whom `createdBy`,
`updatedBy` and `deletedBy` record, and a write that needs one throws
`NoUserError` without it; `withBehaviorCaller({ subject, permissions })`
runs the behaviors' commands of the repositories and their transactions
(a create, an update, a delete and a restore through the core, and an operation, a
deadline or a change given no `options.caller`) as that caller, the
subject and the permissions the behaviors' configs name, such as
Constants' and StateRules' permission on an update (D104), while the acting
user still stamps the audit fields; `null` unsets it, and unset a command
runs as the acting user holding no permissions (Go's ORM is
`WithBehaviorCaller`); `createOne(input, { import: { createdAt, updatedAt } })`
writes a row with the times an import gives it, `updatedAt` the
`createdAt` when it gives none, only when that caller holds the
definition's `importPermission`, the DB service's
`outputs.sql.importPermission` (#1044): a definition that names none lets
nobody, the acting user grants nothing, and a create that gives times and
may not throws `ImportForbiddenError` and writes nothing;
`updateOne(id, update, { preconditions })`,
`deleteOne(id, { preconditions })`, `restore(id, patch, { preconditions })`
and an operation's `{ preconditions }`
present the caller's preconditions to the core (D16, D104), each use's
entry by its use id, typed per table by the generated orm.ts
(`<Type>Preconditions`), such as a lease's fencing token, and a table that
composes no behaviors throws for any rather than drop them (Go's ORM is
`WithPreconditions`); `transaction(fn)` gives `fn` repositories on one
connection, with `query` and `exec`, and rolls back when it throws. A key
no live row holds is `NotFoundError`, and a page key that names no row
`PageKeyError`.

The same entry runs a queue (D53) over a definition a DB service's
TypeScript types export from their `./queues` entry, such as
`orderPlacedQueue`: the queue's table, its arguments, the column each
field writes, and its statements on Postgres, which the generator writes
from the one source the Go ORM's come from. `enqueue(client, queue, msg)`
writes a message in the transaction `client` runs, each field as the Go
ORM writes it: a JSON field its JSON text, an unset field nothing, so its
column's default, and an unset enum its schema default.
`postgresQueue(pool, queue)` returns the claims a worker makes: `claim(n)`
takes up to n due messages with `FOR UPDATE SKIP LOCKED`, after marking
dead each message whose last attempt's claim expired, and reads each
column as the TypeScript types hold it (a 64-bit integer a number, a date
its text); `complete`, `fail` (which resolves to whether the message is
dead; one that is not is due again after the backoff, doubled for each
attempt before and capped at the queue's `maxBackoffSeconds`, D68),
`extend` and `release` take the message's ID and its claim's token and
reject with `ClaimLostError` once the token no longer claims it; and
`prune(limit)` deletes up to `limit` messages done for the queue's
`retainSeconds`, never a dead one, and resolves to how many.
`src/queue.test.ts` runs them against the Postgres
`SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL` names, and skips without
one.

On SQLite (D53, amended) a definition of a database that lists the sqlite
dialect also carries `sqliteStatements`, which `queue-sqlite.ts` runs over a
`SqlDatabase`: `enqueueStatement(db, queue, msg)`, from `./sqlite` and
`./d1`, is the statement that writes a message, which the caller adds to the
batch whose writes caused it, since a `SqlDatabase` has no interactive
transaction (`enqueueSqlite` runs it alone); and `sqliteQueue(db, queue)`,
from `./sqlite` alone, since no worker claims on D1, returns the same claims
as `postgresQueue`, each one statement under SQLite's single writer, after a
read of whether any message is due. `openSqlite` puts the file in
write-ahead logging and runs `batch` IMMEDIATE. On either database a
claimed row that does not read is failed alone (`UNREADABLE`). A field
crosses as its definition marks it: a UUID, base62 or hyphenated, as its
hyphenated text (on Postgres too), a
timestamp in RFC 3339 in UTC with its fraction kept (read back as a
`Date`), a boolean 1 or 0, a duration its canonical text, a JSON value or
a list its JSON text. `src/queue-sqlite.test.ts` runs them on a file
opened twice, as a server and a worker would.

`runWorker(queue, { signal, concurrency, graceMs, logger })`, from
`@superschematic/http-runtime/worker`, is the twin of the Go runtime's
`worker.Run`: it claims for its free slots, runs each message's handler
with a signal of its own, extends the claim every third of the lease while
the handler runs, completes the message when the handler resolves and
fails it when it rejects, and logs each outcome. When `signal` aborts it
claims no more, lets the running handlers finish within the grace, eight
seconds unless set, then aborts their signal and releases their messages.
As it starts and every `pruneEveryMs`, five minutes unless set, it runs
the queue's `prune` in batches of `PRUNE_BATCH`, a thousand, until a batch
is short, and logs `done messages pruned` with `pruned`.
`workerConcurrency(fallback)` reads `WORKER_CONCURRENCY`, which a platform
sets. With `drain: { idleMs, slots }` the worker runs in drain mode (D145):
it takes one of `slots` locks of its queue through the queue's `slot`,
resolving at once when none is free, and resolves once no message was
ready or held for `idleMs`, thirty seconds unless set. `workerDrain()`
reads that drain from `WORKER_MODE`, `WORKER_IDLE_SECONDS` and
`WORKER_SLOTS`, and is undefined for a worker that polls until it is
stopped. `postgresQueue(pool, queue).slot(slots)` takes the slot, a
session's advisory lock on a connection of its own, which giving the slot
back ends. `runWorkers(queues, options)` runs a behavior worker's queues
together, as Go's `worker.RunAll` does: in drain mode it takes one slot
for them all, of the first queue that has `slot`, and its loops share one
idle clock, so they stop together. The rules adapter wakes a behavior
worker's queues once a command's statements have run: the event queue of
each event, the deadline queue of each deadline armed, and the change
queue of each row written, whose trigger writes the message; a
repository's `updateMany`, `deleteMany` and `hardDeleteOne` wake the
change queue too.

`enqueue` also wakes its queue's worker where the environment holds a
wake for it in `QUEUE_WAKES` (D145), a JSON object that gives each queue's
class the list of its wakes, `{ url, token?: { url, headers } }`: a `POST`
of `{}` to `url`, with the bearer token a `GET` of the token's `url`
answers as `{ access_token, expires_in }`. It is sent once the enqueue's
statement has run, at most once per queue in `WAKE_INTERVAL_MS`, five
seconds, per process; nothing awaits it, and one that fails is logged with
`console.warn` and fails nothing. `queueWaker(wakes, host)` is the sender
over a host a test replaces, `parseQueueWakes` reads the variable, and
`setProcessQueueWaker` replaces the process's waker.

`Bucket`, from the main entry, is the provider-neutral interface of a
bucket an API lists in its `buckets` (D54), which its `Deps` holds: `put`
(from a stream, the bytes or a string), `get` (a stream and the object's
metadata), `delete`, `list` (a page under a prefix, with the next page's
token) and `signedUrl` (a V4 URL to `GET` or `PUT` one object, for up to
seven days). A missing object is an `ObjectNotFoundError`. `put` with
`ifAbsent` writes only when no object has the name, in one step with the
provider, and every `put` answers `created`; `head` is the object's
metadata without its bytes, or `undefined` (D142). `contentBucket(bucket,
{ maxBytes })` is the `ContentBucket` a generated `Deps` holds for a
Bucket service whose config says `contentAddressed`: `put` reads a body
whole, names it `sha256/<hex>` by its SHA-256 and writes it if absent,
and `has`, `missing`, `get` and `signedUrl` read by hash, as the Go
runtime's `bucket.ContentBucket` does
(`runtime/http/testdata/content_bucket_parity.json`).
`openBucket(connection, { env })`, from `@superschematic/http-runtime/buckets`,
opens one over a `BucketConnection` on the provider it names, as Go's
`bucket.Open` and Rust's `bucket::open` do (#1088), and resolves to it:
on S3, over the REST API with SigV4 and AWS's credential chain
(`src/bucket-s3.ts`); on Azure Blob Storage, over the REST API with an
account key, a SAS or an Entra token (`src/bucket-azure.ts`); on a local
directory, on the Go and Rust runtimes' layout (`src/bucket-local.ts`);
and under the connection's prefix, through `prefixBucket`. Each is
imported only when a connection names it. `src/bucket-providers.test.ts`
runs the contract on a temporary directory, and on versitygw and Azurite
when `SUPERSCHEMATIC_TEST_S3_ENDPOINT` and
`SUPERSCHEMATIC_TEST_AZURE_ENDPOINT` name them.
On GCS, the `./gcs` entry's `openBucket(connection, { env })`
opens one over a `BucketConnection` with `@google-cloud/storage`, an
optional peer dependency that a server installs only when its APIs list a
bucket. A connection with an endpoint, or `STORAGE_EMULATOR_HOST`,
reaches an emulator with no credential, and signs its URLs with a key the
process makes, which fake-gcs-server takes without checking; on GCS the
client takes the application default credentials and signs as the
workload's account through IAM's `signBlob`. `src/gcs.test.ts` runs
against a fake-gcs-server that `SUPERSCHEMATIC_TEST_GCS_EMULATOR` names.

`MemoryStore`, from the main entry, is what `Deps` holds per memory store
an API lists in its `memoryStores` (D75): `available`, `publish` and
`subscribe` on a channel, `increment`, `count`, `claim` and `delete`
on a key, and `add`, `remove` and `members` on a set, each by a `Ref`
that the store's generated definitions build
(`shopCache.stockChanged.for(productId)` returns a `Channel<Signal>`, a
key's `for` or `forTTL` a `Key`, and a set's `for` a `MemberSet`). A set
holds members that each expire their TTL after the add that wrote them,
for presence such as who has a page open, and never a fact. A member is
one segment, as a part is. `members` answers the live ones in the byte
order of their UTF-8 (`compareUtf8`), at most the set's `maxMembers`, and
an add to a full set drops the member that expires soonest. On Redis a
member's expiry is read by each caller's clock (the `now` option, for a
test), so replicas keep their clocks in step to well within the TTL. A
disabled, closed or unreachable
store throws `MemoryStoreUnavailableError` at once, and the caller takes
its fallback path. `memoryStoreName` joins a declaration and its parts,
each one segment, and throws `MemoryStoreNameError` for one that is not.
`disabledMemoryStore(name)` refuses every call, and
`InProcessMemoryStore` keeps keys and channels in the process, with TTLs
against a clock a test sets. `Channel<T>` drops and counts a message that
does not decode; a `Signal` encodes as `{}`. `MemoryStoreRateLimitStore`
is the shared rate limit of an API whose config names a
`rateLimitStore`: httprate's sliding window over the reserved
`rate-limit` counters, falling back to an in-process `MemoryRateLimitStore`
while the store is unavailable or a call fails.
`openRedisMemoryStore(connection, { logger })`, from
`@superschematic/http-runtime/redis`, opens one with `@redis/client`
(node-redis), an optional peer dependency that a server installs only when
its APIs list a store. Bun's own `RedisClient` takes a password only in
its URL and reuses it on reconnect, which an IAM token per connection
rules out. Open never fails for a server that is down: it pings once
within a second, then reconnects with jittered backoff from 100 ms to 5 s
while a health ping every 2 s keeps `available` true to the connection.
A call takes at most 500 ms with one retry, the client sends no `CLIENT`
command and asks for no maintenance notifications, `rediss://` verifies
the server against the connection's CA over TLS 1.2 or later, trusting
the CA as an anchor even when it is an intermediate (gcp gives the first
certificate of Memorystore's managed server CA chain), and with
`auth: iam` each new connection authenticates as `default` with an access
token from the metadata server (`GCE_METADATA_HOST` overrides its host).
The store has one subscriber connection, refuses a message over 64 KiB
before sending it, and logs no URL, token, part or member. A set is one
sorted set scored by each member's expiry, written in one `MULTI` and
read by one `ZRANGE`, with no script on the server. `src/redis.test.ts`
runs against the server `SUPERSCHEMATIC_TEST_MEMORY_STORE` names, a
loopback `redis://` URL whose database is not 0, and the TLS and IAM cases
against `SUPERSCHEMATIC_TEST_MEMORY_STORE_TLS`, its CA file
`SUPERSCHEMATIC_TEST_MEMORY_STORE_CA` and its password
`SUPERSCHEMATIC_TEST_MEMORY_STORE_PASSWORD`, and the intermediate CA case
against `SUPERSCHEMATIC_TEST_MEMORY_STORE_TLS_CHAIN` and the intermediate's
PEM file `SUPERSCHEMATIC_TEST_MEMORY_STORE_TLS_CHAIN_CA`. The runtime records no
OpenTelemetry metrics, so the store records none.

## On Cloudflare Workers

A TypeScript server or job some environment places on the `cloudflare`
target runs as a Worker (D64, section 18 of `docs/stack-model.md`). A
server's generated `fetch.ts`, and a job's `scheduled.ts`, build what
`main.ts` builds on Bun from these. A site's Worker runs a script the
target embeds, and none of this package:

- `stackEnvOf(env)` turns the Worker's env into the string map the readers
  above take: each `plain_text` and `secret_text` binding, a literal, a
  parameter or a derived variable, by its name. The entry reads its config
  from it at module scope, so a refused config fails the version's upload.
- `loadSecrets(env, names)` awaits each Secrets Store secret binding a
  config names (a `Secret<T>` field's) once per isolate, and again after a
  `get()` that failed; `stackEnvWithSecrets(env, names)` adds them to the
  map.
- `binding(env, name, kind)` takes a `d1`, `r2`, `service` or `secret`
  binding by the name a value gives (`database.d1.binding`,
  `service.binding.name`, `bucket.binding`), and throws a
  `WorkersBindingError` naming one that is missing or of another kind.
  `serviceFetch(binding)` is the `fetch` an SDK client takes, so its calls
  go through the service binding.
- `workerdServiceCredential(env, caller, endpoint)` and
  `workerdServiceKeys(env)` are the caller's credential and the callee's
  `serviceAuthenticator` options for a call within one self-hosted workerd
  bundle, whose process makes the signing keys (section 22). They act
  through the bundle's `WORKERD_SERVICE_KEYS` binding: on Cloudflare, which
  has none, the first is undefined and the second fetches every key set as
  usual.
- `requestIP(request)` reads `CF-Connecting-IP` in the shape of Bun's
  `server.requestIP`, which the Hono adapter reads from the bindings
  `app.fetch` takes: `app.fetch(request, { requestIP })`.
- `perIsolate(build)` builds a value on the first call of an isolate,
  shares it with every later call and every call while it builds, and
  builds again after a build that failed: `Deps`, the clients and the app.

`SqlDatabase`, from `./d1`, is D1's interface: `prepare(sql).bind(...)`
then `first`, `all`, `run` or `raw`; `batch`, atomic; and `exec`, which
runs a script one line per statement. Placeholders are `?` and `?N`.
`ping(db)` resolves when `SELECT 1` answers within two seconds, as
`/readyz` asks. A D1 binding is one; `openSqlite(path)`, from `./sqlite`,
gives one over `bun:sqlite` for `stack dev`, with foreign keys on, a
boolean bound as 1 or 0, `bind` throwing D1's `D1_TYPE_ERROR` for
`undefined` (bind an optional field as `value ?? null`), a BLOB read back
as an `Array` of its bytes, `batch` in one transaction and each run's
`changes`, `last_row_id` and duration in its `meta`, as D1 reports them.
`connectPostgres` refuses a D1 connection. Under `stack dev` the local
target derives a sqlite-first database's connection as a `sqlite:` URL to
a file under the environment's state directory: `sqliteFile(url)` reads
`sqlite:PATH` and `sqlite://PATH` as `PATH`, as the migration runner
does, and refuses any other URL by its scheme alone, since a connection
string may hold a password. The generated `main.ts` opens the database
with `openSqlite(sqliteFile(url))`.

`openR2Bucket(binding, connection)`, from `./r2`, is the `Bucket` over an
R2 binding: `put` (a stream read whole first, since R2 takes a stream
only when it knows its length), `get`, `delete`, `list` in key order,
and `signedUrl`, a V4 query-string URL for
`https://<account>.r2.cloudflarestorage.com/<bucket>/<object>`, signed
with WebCrypto's HMAC, for at most seven days. Its access key is the
edge's token id and its secret the hex SHA-256 of the token's value, which
it computes once. `presignV4` signs AWS's published example as AWS does.

`scripts/workers-check.mjs` bundles the entries above from `dist/` as a
Worker's `bundle.ts`
does, `bun build --target=browser --conditions=workerd` with `.wasm`
modules external, and fails on an import from `node:` (read from the
bundle's metafile, since Bun's browser target swaps such a module for a
polyfill or an empty one), an import from `bun:` or the `Bun` global, and
a WebAssembly module other than superscalar's `superscalar_wasm_bg.wasm`.
Given files, it checks them instead; `src/workers-check.test.ts` plants a
`node:fs` import, the `Bun` global and another module, and sees each
refused.

`scripts/workerd-test.mjs` runs the fixtures under `test/workerd/fixtures`
with the `workerd` binary that `test/workerd/bun.lock` pins, apart from
the runtime's own dependencies. It bundles each fixture as above, copies
superscalar's module beside it, writes its `config.capnp` with a fresh
Ed25519 key pair for the edge, and runs `workerd test`. The `app` fixture
is a storefront Worker configured as the cloudflare target configures one:
text bindings for its config, wrapped stand-ins for D1, R2 and a Secrets
Store secret, and a service binding to a pricing Worker. Its test handler
reads a cart through a Hono app built once per isolate, checks the
shopper's address through superscalar's `workerd` build, signs a token for
pricing, which verifies it against its callers field, and signs an R2
URL. The `calls` fixture holds the two Workers of the cloudflare target's
calls fixture with the bindings its Staging gives them, which the
target's tests hold to its golden file: the storefront's call through
the service binding with a token signed by the edge's key is accepted,
one with no credential and one signed by another key are refused 401, a
call to an API the server serves itself stays in process, and an object
goes into the bucket through its r2_bucket binding and gets a URL signed
with the edge's R2 credential. The `refused` fixture's config is refused
at module scope, and workerd must fail to load it, naming the variable.
The `rules-handler-d1` fixture runs development mode's handler
(`@superschematic/rules-handler`, D117) in a Worker over its `MemoryStore`
and over workerd's own D1; the script copies the handler's module from
`runtime/rules-handler/typescript/dist/`, so build that package first.

## Trace export

`startTelemetry({ service, stack, kind, logger })`, from
`@superschematic/http-runtime/telemetry`, is what a generated server's,
job's or worker's `main.ts` calls first (D67), the twin of the Go
runtime's `telemetry.Start`. Export is on only when the environment sets
`OTEL_EXPORTER_OTLP_ENDPOINT` or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` and
`OTEL_SDK_DISABLED` is not `true`; off, it sets nothing up, and each hook
it returns only calls through. On, it exports over OTLP/HTTP in protobuf
(`@opentelemetry/exporter-trace-otlp-proto`) through a batch processor,
carries a span's context through `AsyncLocalStorage`, which Bun
implements, and reads OpenTelemetry's variables as Go's does:
`OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES` over the defaults
(`service.name` the deployable, `service.namespace` the stack,
`superschematic.deployable.kind`), the six standard samplers,
`tracecontext`, `baggage` or `none` for `OTEL_PROPAGATORS`, and
`http/protobuf` alone for the protocol. A value it does not support throws
an error that names the variable. The `Telemetry` it returns holds:

- `middleware()`, registered first on the server's Hono app: a server
  span per request but `/healthz` and `/readyz`, the child of an incoming
  `traceparent`, named `<METHOD> <route template>` from the route Hono
  matched, in the `{param}` form the other runtimes write;
- `fetch`, the `fetch` of each `calls` edge's SDK client: a client span
  per call, whose context the call carries in `traceparent` and
  `tracestate`;
- `job(name, run)` and `message(queue, { id, attempt }, handle)`, a span
  per job run and per message a worker handles, each recording its
  error;
- `shutdown()`, which flushes the spans still buffered within five
  seconds and stops the exporter, before the process exits.

The `@opentelemetry/*` packages are optional peer dependencies at the
versions this package is tested with, which a generated Bun package
depends on. `src/telemetry.test.ts` runs each hook against an OTLP/HTTP
receiver in the test's process (`src/otlp.testing.ts`), and a job's
process that flushes before it exits.

### On Workers

`startWorkersTelemetry(env, { service, stack, kind, logger })`, from
`@superschematic/http-runtime/workers-telemetry`, is the twin a generated
`fetch.ts` and `scheduled.ts` call at module scope (D67, D64 amended).
It reads the same variables, with the same refusals, from the Worker's
string bindings, refuses too a member of `OTEL_RESOURCE_ATTRIBUTES` or of
a headers variable without `=`, and shares its hooks with Bun's through
`telemetry-core.ts`. A Worker differs in three ways:

- the context of a span travels in `AsyncLocalStorage` from
  `node:async_hooks`, the one `node:` module this entry imports, which
  workerd gives under the `nodejs_als` compatibility flag, without the
  rest of Node; every Worker version of a server or a job names it, and
  `bundle.ts`, `scripts/workers-check.mjs` and the workerd harness keep
  `node:*` external and refuse every other `node:` import;
- an isolate runs no I/O outside a request, so no timer exports: ended
  spans wait until `flush()`, which `fetch.ts` hands to the request's
  `waitUntil` and a scheduled run or a Workflow step awaits, and each
  flush sends what the isolate ended since the last, at most 2048 spans;
- OpenTelemetry's browser exporter sends with `fetch` options workerd
  refuses, so the entry posts the OTLP/HTTP protobuf body itself, built by
  `@opentelemetry/otlp-transformer`'s serializer, to the traces endpoint or
  the base endpoint's `v1/traces`, with the headers and timeout the
  variables give. A headers variable may be a Secrets Store secret
  binding, as the cloudflare target binds a collector's headers from the
  environment's `telemetry.headersSecret` (#644): the first flush awaits
  its `get()`, once per isolate and again after a read that failed, and a
  read that fails or a value with a member without `=` drops that flush's
  spans with a warning naming the variable, never the value
  (`src/workers-telemetry.test.ts`).

The `WorkersTelemetry` it returns holds `middleware()`, `traced(fetch)`,
which wraps a client's transport (a service binding's `fetch`, or the
in-process app's), `job(name, run)` and `flush()`. The workerd harness's
`telemetry` fixture runs it: two requests at once with their own
`traceparent`s land in their own traces, each with a client span the
callee received, a job's span follows, the exports carry the bindings'
headers to `v1/traces` through a receiver Worker, the app with no `OTEL_`
binding exports nothing, and the `telemetry-refused` fixture's sampler is
refused at module scope.

## Using it

The package ships compiled ESM with declarations (`dist/`), so it runs
on Node.js as well as on Bun. The generated API packages that import it
ship TypeScript sources, so a service that serves one still needs a
TypeScript-aware toolchain for them (Bun, a bundler, or a loader such as
tsx). Its peer dependencies are `hono` and, optionally,
`@hono/node-server`. It imports `superscalar`, which the consuming service
already declares for the generated types packages.

```ts
import { Hono } from 'hono';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';
import { buildRouter, type Implementations } from '@acme/shop-storefront-api';

const app = new Hono();
app.route('/', buildRouter(implementations, {
  authenticate: async ctx => lookUpCaller(ctx.headers.get('x-api-key')),
}));
app.notFound(notFoundHandler());
app.onError(errorHandler());
```

## Development

```
cd runtime/http/typescript
bun install --frozen-lockfile
bun run build    # links superscalar, then tsc writes dist/
bun run test     # links superscalar, runs tsc --noEmit, bun test src, the identity check under Node, the Workers check and the workerd fixtures
```

Both scripts link `third_party/superscalar` (built by
`scripts/superscalar-dep.sh`) into `node_modules`, because superscalar is
not published yet. The tests run the sources under Bun. The Postgres
tests that need a database run when
`SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL` names one, and are
skipped otherwise. A package that
resolves this one by name gets `dist/`, so build before linking it: the
generator's own tests (`internal/generator/tsrestgen`) build it, then
type-check a generated package against it and drive its router over HTTP.
