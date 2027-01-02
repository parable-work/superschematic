# HTTP runtime (Go)

`github.com/parable-work/superschematic/runtime/http/go` is the shared HTTP
runtime the generated Go API packages import. It holds the code every
generated API would otherwise emit a private copy of, and nothing that
depends on a generated type.

| Package | Holds |
|---|---|
| `apperror` | the error taxonomy generated handlers return and the response writer maps to status codes |
| `response` | JSON response and problem writers, each answer `Cache-Control: no-store` unless its handler set one, as the TypeScript and Rust runtimes answer |
| `requestctx` | request-scoped values (request id, database handle) with typed accessors |
| `middleware` | request logging, recovery, AES-GCM payload decryption and the `PayloadDecryptor` seam, and `KeepAliveHint`, which states the idle timeout of the `http.Server` that serves a request in the `Keep-Alive: timeout=N` header of its HTTP/1 response, so a generated SDK drops its idle connection before the server closes it |
| `routing` | route registration and handler adapter scaffolding |
| `session` | the principal on the request context, `RequireAuth` and the permission checks every provider's routes run, and the store interfaces a provider of its own may build on; the core user model's sessions are `identity`'s |
| `serviceauth` | the service step (D37): the `Authenticator` seam and `Caller`, the standard JWT `Verifier` over a `Config` of issuers, keys and callers (RS256, ES256, EdDSA, with a JWKS cache), the route gate (`Authenticate`, `Require`, `AllowOr`), end-user forwarding (`ForwardedToken`), and the client credential sources (`GoogleIDToken`, `TokenFile`, `SignedToken`) |
| `webhook` | verifiers for an `@hmacVerified` provider's `WebhookVerifiers` entry (D81): `JWTBodyHashVerifier`, for a provider that signs each webhook with an ES256 JWT carrying the body's SHA-256, as Plaid does, over a key lookup by `kid` or a JWKS URL, with the keys held by `kid` and the provider asked at most once a minute; it writes `runtime/http/testdata/webhook_jwt_parity.json` (`go test ./webhook -run TestWriteParityVectors -update`) |
| `identity` | the core user model's runtime (D50): the identity `Config`, argon2id passwords as PHC strings, session tokens and API keys (D114, `NewAPIKey`), the session cookie, the credential a request carries (`ExtractCredential`, a session token or an API key in `Authorization`), the cross-origin check and the credentialed `CORS` middleware, roles, the permissions an API key holds of them (`NarrowPermissions`) and capabilities, the `Store` with its `database/sql` `SQLStore` for Postgres and SQLite, the `Service` with every session, administration and API key operation, its handlers and its `Middleware`; `Service.Routes` lists a set's API key routes only under `WithAPIKeys` and `WithAPIKeyAdministration`, and `Service.Handler` has their handlers either way |
| `filterparse` | the filters of a list operation's `FilterBy` argument (D106): `Read`, the router's reader of the bracket form, `filter[field]=value` for equality and `filter[field][op]=value` for an operator (`eq`, `ne`, `in`, `notIn`, `gt`, `gte`, `lt`, `lte`, `contains`, `isNull`), against the operation's `Spec`, the fields a caller may filter by and each one's operators, with a query parameter's 400 at `filter[field]`, from the raw query as `paging` reads one, at most 50 filters and 100 values to an `in` or a `notIn`; the typed filter an implementation takes, `Equals`, `Ordered` or `Text` per field, which `DecodeEquals`, `DecodeOrdered` and `DecodeText` fill, each value decoded as an item of a query list of the field's type (`bodyargs.QueryItem`); and each typed filter's `Filters` with `Query`, its members written back as the bracket form's query parameters, which an SDK sends; it writes `runtime/http/testdata/filter_parity.json` (`go test ./filterparse -run TestWriteParityVectors -update`) |
| `paging` | the page of a `@paginated` operation (D60): `Read`, the router's reader of `cursor`, `limit` and a `SortBy` argument's sort (`Spec.Sort`, D60 amended) with a query parameter's 400s, from the raw query as the TypeScript and Rust routers parse one (`QueryValues`), into a `Request` whose `Sort` has its default filled in and whose cursor is unbound from its sort; `EncodeCursor` and `DecodeCursor`, a position as the unpadded base64url of its JSON, the encoder failing for a key no router reads back; `FromRows`, the page of the `limit + 1` rows an implementation read; and `Bind`, `BindCursor` and `UnbindCursor`, a sorted operation's cursor as the base64url of `{"sort":"-placedAt","key":K}`, whose sort a cursor sent with another refuses with the 400 `SortedCursorDetail`; it writes `runtime/http/testdata/page_parity.json` (`go test ./paging -run TestWriteParityVectors -update`). `Export` streams a list's pages as NDJSON, a page each time its client has taken the one before, and ends with an `$end` or an `$error` line; `ExportOptions.Recheck` establishes its caller anew before each page after the first (#820) |
| `batch` | a batch of a table or behavior operation (#819): `Run` runs the operation for each id in one transaction, all or nothing or each row in a savepoint, and again from its start when the database ends it to break a deadlock |
| `importer` | an API's `@importer` classes (#820): the start and cancel routes, which keep a file in a bucket in parts, and the handler and sweep of the queue's worker, which settles a line at a time through the table's one-row operations, as the person who started the import and as they are then. `runtime/http/testdata/import_files_parity.json` holds the files the three runtimes read alike |
| `stackconfig` | the config fields an API's edges derive in a stack: a database connection, a service endpoint, a bucket connection and an API's callers field, and their loaders from the environment variables a platform sets (`docs/stack-model.md`, section 3.4), which the TypeScript runtime's readers twin |
| `bucket` | the provider-neutral `Bucket` a generated `Deps` holds per bucket an API lists (D54): put, which with `IfAbsent` writes only when no object has the name and says whether it did (D142), head, get, delete, list and signed URLs; and `ContentBucket` (`NewContent`), the `Deps` member of a Bucket service whose config says `contentAddressed`, which puts a body under the SHA-256 of its bytes if absent and reads by hash (`Has`, `Missing`, `Get`, `SignedURL`, `Raw`). `Open`, which opens a bucket on the provider its connection names, under its prefix (#1088): S3 (SigV4 over the REST API, AWS's credential chain), Azure Blob Storage (Shared Key, a SAS or an Entra token over the REST API) and a local directory (`NewLocal`), with no SDK, and GCS through an opener its caller hands it; `NewPrefix` scopes any bucket to a prefix. No GCS client: that implementation is generated into the entrypoint of a server whose APIs list a bucket (`buckets.go`) |
| `memorystore` | the provider-neutral `Store` a generated `Deps` holds per memory store an API lists (D75): channels, keys and sets whose members each expire (`MemberSet`: `Add`, `Remove`, `Members`) under the names the store's typed definitions build, `Disabled` and an in-process store, the shared rate limit's httprate counter, and what the Redis implementation shares (the health ping, the local fan-out, the metrics, IAM tokens, redaction). No Redis client: the Redis implementation is generated into the entrypoint of a workload whose APIs list a store (`memorystores.go`) |
| `clientversion` | the oldest version of each client an API serves (D143): `Parse` reads `MIN_CLIENT_VERSIONS`, a list such as `cli=0.5.0,desktop=2.1.0`, and `Load` reads it from the environment as a generated `EnvConfig` does; `Minimums.Check` decides a request by its `X-Client-Version`, `<name>/<version>`, comparing as semantic versions, and `Minimums.Middleware`, which a generated `RegisterRoutes` puts before the routes under `/api`, answers a listed client under its minimum 426 with the problem `client_too_old`. The TypeScript and Rust runtimes decide alike (`runtime/http/testdata/client_version_parity.json`) |
| `idempotency` | the keys of `@idempotent` operations (D140): `Middleware` runs a route once per `Idempotency-Key`, keeps an answer under 500 and answers a repeat with it and `Idempotent-Replay: true`, refuses the key with another request 422 `idempotency_key_reused` and a repeat while the first runs 409 `idempotency_in_flight` with `Retry-After`; `NewSQLStore` keeps the rows in the table a generated API package names (`IdempotencyTable`), on Postgres or SQLite, and deletes up to 100 expired rows at most once a minute; `CallerPrincipal` names the caller a key belongs to; `IsKey`, `Lookup` and `RequestHash` answer as the TypeScript runtime's do (`runtime/http/testdata/idempotency_parity.json`) |
| `graphroutes` | what a generated API's graph operations share (D138), which its `graphs.go` serves through each graph's facade: the problem of each refusal of the engine or the core by its code, the bodies of the operations, a save's edits as the facade takes them, and a tree's rows, a ref, a commit and a release pointer as the API's types hold them; it names neither the ORM nor the engine, as the TypeScript runtime's `graph-routes.ts` does not |
| `bodyargs` | decoding the body arguments of an operation without an input type: each from its JSON value, with the list rules and the value rules, every failure at its path, and a JSON-object scalar's value first checked on its own JSON by the check the route passes in (`CheckJSON`); and a list argument of a `GET` operation from the query string (`QueryList`), with the same rules |
| `search` | what an implementation needs to answer a `SearchQuery` argument (D62): the search text's words (`Terms`), each word's `LIKE ... ESCAPE '\'` pattern (`LikePattern`), and the case folding an in-memory match compares by (`Fold`, `Matches`), with the lowercase mappings of the TypeScript and Rust runtimes' newer Unicode in `fold_table.go`, which `go generate` writes from the Rust runtime's `fold_mappings` example |
| `deriver` | a stack deriver's loop over tables that implement Derived (D146): `Run` pulls each table's stale fields, hands each to the answer and settles the answers, waiting five seconds when a pass settles nothing and waiting out a table whose pull or settle fails for a reason time cures; `TableOf` reads a repository's typed derived operations, and `Method` and `Methods` hand an item to a typed method of an API's generated `Derivers` |
| `worker` | a stack worker's claim loop (D53): claims, extensions, completions, failures and releases through the `Queue` a worker's entrypoint builds from its database's ORM, and a span per message it handles; `RunAll`, one loop per queue at once, which a behavior worker's entrypoint runs over the queues its API's generated `<Worker>Queues` returns (D103), whose handler completes each message in the transaction that runs it; and drain mode (D145), `Options.Drain`, which `DrainFromEnv` reads from `WORKER_MODE`, `WORKER_IDLE_SECONDS` and `WORKER_SLOTS`: the worker takes a slot of its queue through `Queue.Slot`, returning at once when none is free, and returns once no message was ready or held for the drain's idle time |
| `wake` | the wake a queue client sends after an enqueue (D145): `FromEnv` reads `QUEUE_WAKES`, a JSON object that gives each queue's class the list of its wakes, and a `Notifier`'s `Enqueued`, which an entrypoint gives its ORM's `OnEnqueue`, sends a queue's at most once in five seconds, in the background, and logs one that failed |
| `notify` | the notifier (D153, D190) over a database's generated `Notifications()`: `Raise` in the caller's transaction, `FromBehaviorEvent` and `Cleared`, `Handle` and `WorkerQueue` for its dispatch queue's worker (routing, deliveries through the channel adapters, fall-through, timeouts, escalation, digests and briefs), `Reply` and `Inbound`, `Statuses`, `CheckHealth`, the inbox, channel identities and their codes, `ApprovalReplies` and `PasswordReset`; a route's `{ agent }` recipient reaches `Options.Agents`, and a party's address whose identity lapsed with its grants is sent nothing (D192) |
| `inbound` | outside parties and inbound messages (D157, D192) over a database's generated `Orchestration()`: `Inbound` and `Receive`, the one path every inbound message takes (`EmailAuthenticated`, opt-outs, the sender resolved, a run request on the `@runRequests` queue), `Send`, `Release` and `Reject` held to the permission, the party's identity, the rate limit and the `SendApproval`, `PrincipalOf`, `File`, `Triage`, `Settle`, `Timeline`, `Message` and `RunQueue` |
| `agents` | the agent dispatcher (D158, D183, D192) over a database's generated `Orchestration()`: `RequestRun`, `Handle` and `WorkerQueue` (start, watch, follow-up), `PrincipalOf` of a run's token, `Gate`, `Approve`, `Deny` and `ReplyActions`, `SendPolicy` and `ApproveSend`, `MCPTools` and `Routes` (the run's turns, MCP endpoint, credential uses and finish), `Pause`, `Resume`, `SetPolicy`, `SetBudget`, `Define`, `Cancel`, `Transcript` and `Prune`, and the pure parts `agents_parity.json` holds; the sandbox's side is `providers.RunAgentInstance` |
| `fileprocessing` | the file processor's pass (D154, D159, #603): `Process` takes what a database's generated `Attachments()` have pending, hands each object's bytes from the bucket to the processors the environment's `files` slots name, in slot order, records the text as the files' `extractedText`, which search indexes with the row, puts the preview beside the object, and records a file no processor reads or one a processor fails on `failed`; a generated API's `ProcessPendingFiles` runs it. The TypeScript and Rust passes answer alike (`runtime/http/testdata/file_processing_parity.json`, `go test ./fileprocessing -run TestFileProcessingParity -update`) |
| `mcp` | an API's MCP endpoint, its tasks and its events: `SQLEventStore`, the event set over a database's `@mcpEvents` tables, `EventBridge`, which the notifier appends a row's `@event` to the log and fans it out through, and `WebhookDeliveries`, the handler of the deliveries queue, which signs each POST as Standard Webhooks and sends it under the `WebhookPolicy`; and `WebhookEndpoints` (#821), the thirteen operations of a `@webhookEndpointOperations` set over the same tables, which a generated `RegisterRoutes` serves through `Config.WebhookEndpoints`. `VerifyStandardWebhook` checks a delivery as a receiver does, against any of the signatures it carries, two while a secret is rotated. The TypeScript and Rust services answer alike (`runtime/http/testdata/webhook_endpoints_parity.json`) |
| `telemetry` | OpenTelemetry trace export over OTLP/HTTP for a stack's server, job and worker (D67, below): `Start`, `Handler`, `Transport` and `Job`; `telemetry/otlptest` is an OTLP receiver for tests |
| `cmd/superschematic-identity` | the identity runner, the binary that creates a database's first administrator (below) |

The generated API package keeps `Config`, `Implementations`, the route table,
per-endpoint decode and validate wiring, and anything that names a generated
type. An extension that registers its own auth provider ships the runtime for
that provider in its own module, alongside the provider.

```
cd runtime/http/go && go test ./...
```

## Queue retries and polling

A queued agent start uses the tenant, queue, message ID and agent selector
to identify the run across worker retries. Reclaim the same message when
retrying it. An independent enqueue or a direct `Handle` call without a
queue identity represents a new request. The worker reserves
`_agentStartDelivery` and `_agentPendingStep` in the stored input for
resumes, watch scheduling and backoff. A redelivery can finish a pending
enqueue without starting the provider again.

The launch itself is external to the database transaction. If a worker
dies between reserving a launch and recording the result, check the
provider by run ID before recovering a running row with no recorded
instance. Retrying the message alone will avoid a second launch.

Regenerate notification hosts to combine up to 200 notice IDs on a
ready digest job. Older Go hosts can queue individual notices. Existing
recipient-only jobs are drained in bounded pages. Update workers before
switching producers to explicit batches.

`events/poll` defaults to 100 results and accepts up to 1,000. A SQL poll
examines at most 1,000 occurrences, including hidden ones. Save the
returned cursor even for an empty result so the next poll can advance.
A poll reuses a subject decision only within that request. Streams check
each delivery independently.

## Trace export

A generated server's, job's or worker's `main.go` calls `telemetry.Start`
first, with the deployable's name, its stack and its kind, and defers the
function it returns, which flushes the spans still buffered and stops the
exporter (D67). Export is on only when the environment sets
`OTEL_EXPORTER_OTLP_ENDPOINT` or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, and
`OTEL_SDK_DISABLED` is not `true`. Off, `Start` installs nothing: the
global tracer stays a no-op, and `Handler` and `Transport` return what they
wrap. On, it exports over OTLP/HTTP in protobuf with a batch processor, and
reads the rest of OpenTelemetry's variables:

| Variable | Read as |
| --- | --- |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | the collector's base URL, to which the exporter adds `/v1/traces` |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | the full URL of the traces, in place of the base |
| `OTEL_EXPORTER_OTLP_HEADERS`, `OTEL_EXPORTER_OTLP_TIMEOUT`, `OTEL_EXPORTER_OTLP_COMPRESSION` and their `_TRACES_` forms | by the exporter |
| `OTEL_EXPORTER_OTLP_PROTOCOL`, `OTEL_EXPORTER_OTLP_TRACES_PROTOCOL` | `http/protobuf` or unset; any other value stops `Start` |
| `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES` | over the defaults: `service.name` the deployable, `service.namespace` the stack, `superschematic.deployable.kind` `server`, `job` or `worker` |
| `OTEL_TRACES_SAMPLER`, `OTEL_TRACES_SAMPLER_ARG` | the six standard samplers, `parentbased_always_on` unless set |
| `OTEL_PROPAGATORS` | `tracecontext`, `baggage` or `none`; `tracecontext,baggage` unless set |
| `OTEL_SDK_DISABLED` | `true` turns export off |

A value the runtime does not support stops `Start` with an error naming the
variable. The spans:

- `Handler`, which the entrypoint wraps around its whole handler, makes a
  server span per request but `/healthz` and `/readyz`, the child of an
  incoming `traceparent`. The generated API's `RequestLogMiddleware` names
  it `<METHOD> <route template>`, such as `GET /api/orders/{id}`.
- `Transport` is the transport of each `calls` edge's SDK client: a client
  span per call, whose context the call carries in `traceparent` and
  `tracestate`.
- `Job` runs a job's method in a span named after its `@job` class, whose
  status records the run's error.
- `worker.Run` makes a consumer span per message, `process <queue>`, the
  root of a trace of its own.

`telemetry/otlptest` starts an OTLP/HTTP receiver in a test's process and
decodes the spans each export carries; a stack's tests point the
deployables they run at its URL.

## Service auth parity vectors

`runtime/http/testdata/serviceauth_parity.json` holds the vectors the Go,
TypeScript and Rust runtimes all run through their route gates. The
`serviceauth` package writes it:

```
cd runtime/http/go && go test ./serviceauth -run TestWriteParityVectors -update
```

A normal run fails when the committed file is stale. The file has `users`
(the end-user stub's bearer tokens), `jwks` (public key sets by URL),
`configs` (service authenticator configs by name) and `vectors`. Each runtime
reads it in its own tests: per vector it builds its service authenticator from
`configs[config]` (none when `config` is null) with the clock at `now` and a
key fetcher that returns `jwks[url]` and fails for any other URL, sends
`headers` to a route with `route.service` and `route.user`, and compares
`want`: the status, the problem `code`, the caller and end user the handler
saw, and whether the end-user stub ran. The file's `comment` states the
harness in full. Every token in it is deterministic, so `-update` on an
unchanged corpus rewrites the same bytes.

Its `signing` section holds the signed-token source's vectors (D63): a key
as a signed-token credential holds it, a private JWK's JSON or an Ed25519
private key's PKCS#8 PEM, which the generic connector's key node writes,
and the token's header, `kid` included, and claims but its random `jti`.
Each runtime signs with its own source (`SignedToken`, `signedTokenSource`,
`SignedKeySource::from_key`), reads the callee's SubjectPublicKeyInfo PEM
as a JWK whose `kid` is its RFC 7638 thumbprint, and verifies the token
with it; a key the source refuses, such as a P-256 key, has no `want`.

## Identity parity vectors

`runtime/http/testdata/identity_parity.json` holds the vectors the Go,
TypeScript and Rust identity runtimes all run: config parsing, the password
rule, PHC hashes and their verification, tokens, the session cookie, the
credential on a request, the cross-origin check, permission names, a
principal's permissions, the grant rule and capabilities. The `identity`
package writes it:

```
cd runtime/http/go && go test ./identity -run TestWriteParityVectors -update
```

`runtime/http/testdata/README.md` states each section's harness. The
store's tests run against `runtime/http/testdata/identity`, the
`fixture-user-model-db` descriptor and DDL, on SQLite always and on the
Postgres `SUPERSCHEMATIC_IDENTITY_TEST_DATABASE_URL` names when it is set.

## Identity routes' answers

`Service.Handler` answers every route as a generated server answers its
operations: 200 with `{"data": ..., "meta": {"requestId": ...}}`, a list
with the collection envelope, and a refusal with the problem `WriteError`
writes. `logout`, `changePassword`, `setUserPassword` and `deleteRole`,
which the contract types as the boolean `true`, answer
`{"data": true, "meta": {...}}` with 200, never 204, so every SDK decodes
them as it decodes any other operation's result.

## The identity runner

`superschematic-identity` writes a database's users through the
`identity` package. Its `bootstrap` command creates a database's first
administrator in one transaction (`Store.Bootstrap`): a role with each
`--permission`, a user who signs in with `--login` and the password read
from standard input, and the grant of the role to the user. It refuses
when any role grant exists, so it runs once per database; the
administration routes manage users and roles after it.
`superschematic identity bootstrap` builds a DB service's identity
descriptor and runs it. The runner holds the database drivers (pgx and
the pure-Go `modernc.org/sqlite`), so none enters the compiler's module
graph (D27), and a deploy job runs `superschematic-identity bootstrap`
with the descriptor the build wrote and the password on standard input,
without the compiler.

```sh
printf '%s\n' "$ADMIN_PASSWORD" | superschematic-identity bootstrap \
  --descriptor dist/types/go/shop-db/identity/shop-db.json \
  --database-url "$DATABASE_URL" --login admin@example.com --name "Shop Admin" \
  --permission identity --permission orders
superschematic-identity version
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--descriptor` | (required) | the identity descriptor the DB build writes, `identity/<schema>.json` in the Go types module |
| `--login` | (required) | the administrator's login, a value of the `User` table's login scalar |
| `--permission` | (required) | a permission the role carries; repeatable |
| `--role` | `admin` | the role's name |
| `--tenant` | none | the key of the tenant the role is granted in; required for a schema with a `@tenant` table, and refused for one without |
| `--name` | the login | the administrator's display name, for a `User` trait that names a `name` field |
| `--database-url` | `$DATABASE_URL` | a `postgres://` or `postgresql://` URL is Postgres; a `sqlite:` URL, a `file:` URI or a path is SQLite, which must exist |
| `--dialect` | the URL's | `postgres` or `sqlite` |
| `--config` | the runtime's cost | an identity config file; its `password.argon2` sets the hash's cost |
| `--no-password` | off | create the administrator with no password and read no standard input, for a project that signs people in with `Service.IssueSession`; `--config` is refused beside it |

In a schema with a `@tenant` table a role grant is a tenant's row, so
`--tenant` names the key of the tenant's row, which must exist, and
bootstrap runs once per tenant. Users and roles are every tenant's, so each
run takes a `--login` and a `--role` no earlier one made. Where the schema
has a `@tenantMembers` table the administrator becomes a member of the
tenant in the same transaction.

The password is read from standard input, never from a flag or the
environment: at a terminal it is asked for twice with the echo off,
otherwise it is the first line. It must be an `Auth.Password`, 8 to 128
characters. The runner prints the role and the user it created, with
their ids, and never the password or its hash. It exits 0 when it created
them, 1 when it refused or failed, and 2 for flags it cannot run with.

Each release attaches the runner for linux and darwin on x64 and arm64,
`superschematic-identity_<version>_<platform>.tar.gz`, with this file, the
license and `BUILD_COMMIT`, as it attaches the migration runner
(runtime/migrate/README.md says how to download and check one). The
module keeps its `replace` lines, so `go install` cannot build it at a
tag. Build it from a checkout instead, with the superscalar library on
`CGO_LDFLAGS`, since the `identity` package reads scalars through
superscalar's Go binding:

```sh
cd runtime/http/go
CGO_LDFLAGS="$(../../../scripts/superscalar-dep.sh --print)" go build -trimpath -o superschematic-identity ./cmd/superschematic-identity
```

The compiler finds it as `$SUPERSCHEMATIC_IDENTITY`, else on `PATH`. Its
tests run against SQLite always and against the Postgres
`SUPERSCHEMATIC_IDENTITY_TEST_DATABASE_URL` names when it is set, and sign
the administrator in through the `identity` package's `Service`.

## Stack config parity vectors

`runtime/http/testdata/stackconfig_parity.json` holds the vectors the Go,
TypeScript and Rust runtimes read with their `stackconfig` readers (D51,
D57). Go and Rust refuse the members only a Worker reads (D64), a D1
binding, a service binding and an R2 binding with its credential, which
TypeScript reads; a vector's `workerOnly` holds their refusal. The
`stackconfig` package writes it from `ir.DerivedVariables`:

```
cd runtime/http/go && go test ./stackconfig -run TestWriteParityVectors -update
```

Each vector names a reader (`database`, `service` or `callers`) and a
field, and holds an `ir` derived value, the variables `ir.DerivedVariables`
makes of it, edits to them for an environment no value encodes, and the
loaded value or the messages of the refusal. The file's `comment` states
the harness in full.

## Search parity vectors

`runtime/http/testdata/search_parity.json` holds the answers of the Go
`search` package, which the TypeScript (`searchTerms`, `likePattern`,
`foldText`, `searchMatches`) and Rust (`search::terms`,
`search::like_pattern`, `search::fold`, `search::matches`) runtimes give
too (D62). The `search` package writes it:

```
cd runtime/http/go && go test ./search -run TestWriteParityVectors -update
```

A word is a run of characters that are not Unicode `White_Space` (U+0085
and U+00A0 separate, U+FEFF and U+200B do not), and the first 8 count. A
pattern escapes `\`, `%` and `_` with `\` and is wrapped in `%`. A fold maps
each character to its simple lowercase, one for one (`İ` is `i`, and a
final `Σ` is `σ`). The file's `comment` states the harness.

## Webhook JWT parity vectors

`runtime/http/testdata/webhook_jwt_parity.json` holds the vectors the Go
(`webhook.JWTBodyHashVerifier`), TypeScript (`jwtBodyHashVerifier`) and
Rust (`JwtBodyHashVerifier`) verifiers each run (D81). The `webhook`
package writes it:

```
cd runtime/http/go && go test ./webhook -run TestWriteParityVectors -update
```

The file holds no key and no signature. Each vector holds a token's
signing input, which key signs it and how the signature is then tampered
with, and each runtime signs it with P-256 keys it generates for the run,
so no key is committed. It runs the vector's request through its verifier
in front of a route that answers the body it reads, and compares the
status and the problem `code`. The file's `comment` states the harness.
