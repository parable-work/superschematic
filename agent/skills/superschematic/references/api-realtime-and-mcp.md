# APIs, realtime feeds, background work, MCP tools, and apps

Read this when authoring API operations, pagination/filters, subscriptions, queues/jobs/workers, MCP tools, wire serialization, or custom HTTP apps / Topcoat UIs.

## Views, table operations, pagination, and filters

- **Views over tables:** APIs return `@source(Table)` views; `@sourceMustProject` warns if a required field is dropped.
- **Path parameters:** always use braces matching an argument name (`@rest(HttpMethod.GET, "orders/{id}/export")`); `:id` syntax is refused.
- **`@tableOperation()`:** handles plain `GET`, paged list, `POST`, `PATCH`, and `DELETE` over `@source` views with no handler code.
  - Parent relation key in path (`teams/{teamId}/issues`) scopes rows to parent.
  - Create body may carry a `Workflow` initial state or a `behaviors` member for recurrence/blockers in the same tx.
  - `@tableOperation({ by: ["ownerId"], overridePermission: "notes.admin" })` restricts rows to the caller (404 otherwise) and stamps them on create; dotted paths (`by: ["unit.contract.parties.party"]`) work on TS servers (D156).
  - `@tableOperation({ batch: { max: 200 } })` on an update, a delete or a restore adds `POST issues/batch-update-issue` over `{ ids, input, onError?: "abort" | "continue" }`, one transaction, each row by the one-row path (#819); `@behaviorOperations(Task, { batch: { "status.transition": true } })` does it for a behavior operation. A batch of an `@idempotent` operation without a `@timeout` gets one of 60 seconds. Declare it instead of a hand-written bulk route or a client loop.
  - A trash (#1360): `@tableOperation({ deleted: true })` on a list serves the deleted rows, and a `POST` whose path holds the key and ends in `/restore`, with no body or an update's, restores one. Declare them instead of a hand-written trash.
  - Null in an update's or a restore's body clears the column and a member left out keeps it (#1260). SDK inputs hold the two apart: `InputField[T]{Set: true, Null: true}` in Go, `Some(None)` in Rust, a passed `None` in Python. Give an update a body class that no operation answers, or those three SDKs leave its null out.
  - `@tableOperation({ export: true })` on a list adds `GET .../export-issues`, every row as NDJSON; a client reads the last line, `{"$end":{"rows":n}}` or `{"$error":{...}}`, or uses the SDK's iterator (#820). The caller is checked again before each page, so its token must outlive the export.
  - A file of rows for one table is an `@importer<Contact>({ key: "handle", fields: ["handle", "name"] })` class with `@auth` or `@requirePermission` (#820), not a hand-written upload: it needs the `@imports("runs")`, `@imports("lines")` and `@queue() @imports("work")` classes on the DB, a bucket, and a `@worker` of that queue, whose handler the build writes (`guides/api-routes/#import-rows-from-a-file`). A line is an upsert by `key` through the one-row path as the person who started it. Without the identity runtime, supply `importPerson`. Write your own (a `FileUpload`, a queue and a loop of `createOne`) only when a line is not one row of one table or rows keep their own times.
  - Computed behavior values use `implements Rollups<...>` + `@computed("rollups.values") progress: Generic.JSON` (or `boolean` for `dependencies.blocked`) on the view (#812, #1008).
  - Write a hand-written handler when a view needs `@virtual` fields or when the build warns a target language leaves it to you.
- **Pagination, sorting, search, and filters:** annotate list `GET` routes with `@paginated` and declare `SortBy<Item, [...]>`, `SearchQuery`, and `FilterBy<Item, [...], relationPaths?, { or: true }?>` (never hand-parse `filter[field][op]=value` or add per-filter `QueryParam`s).

## Realtime subscriptions (#696, #927, `guides/subscriptions/`)

- Put `@notifyChanges({ by? })` on watched DB tables and `@subscribable({ mode?, cursorField?, watches?, rerunIntervalSeconds?, ... })` on `GET` operations (`catalog decorators` lists the rest: backfill, retention, per-caller stream cap, interval, lifetime).
- Default `mode: "snapshot"` streams deduplicated views; `mode: "delta"` requires a monotonic `cursorField` and runs overlap-safe Buffering -> Backfill + `eose` -> Drain (`item`/`gone`) -> Live.
- Narrow hand-written `watches` with `{ table, key?, by? }` (#1052), or every open stream reruns on any write to the table. Use `rerunIntervalSeconds` for clock-dependent reads (#1053), not a short `maxLifetimeSeconds`.
- `outputs.api.subscriptions` (TS, Go, Rust): `sse`, `multiplexWebSocket` (one socket for every read), `maxSubsPerConnection`, `drainJitterMs`, `singleflightAuthCacheMs`, and the slow-consumer bounds `maxQueueFrames` / `maxQueueBytes` (default 256 frames, 1 MiB; past either the stream ends `closed("slow_consumer")`, #1201).
- **Several replicas:** list a MemoryStore on the API (`rateLimitStore`, or else the first of `memoryStores`) and the server shares its change notices through it, so a write on one replica wakes streams on the others (#1201). Without one, each replica hears only its own writes. Don't declare the core's `subscription-changes` channel yourself.
- React UIs consume the generated TS SDK's `./live` and `./react` hooks (`optimistic` updates, auto-invalidation on `@tableOperation` writes, `use<Op>Pages`), not a store of your own. `outputs.sdk.typescript.ui: true` also writes a `<sdk>-ui` package beside the SDK: form and record models typed from the schema, React components over them, and the sign-in, account, users and roles pages of the user model (#699).

## Reliability, background work, and serialization

- **Retries & traffic controls:** `@idempotent({ ttl? })` + `IdempotencyKey implements IdempotencyKeys` (D140); `@rateLimit({ requestsPerMinute, key: "ip" | "principal" })` (`"ip"` default for `@publicRoute`, `"principal"` for expensive authenticated mutations, D131); `@bodyLimit({ megabytes })` and `@timeout({ seconds })` on classes or operations; `clientVersions: true` answers 426 below `MIN_CLIENT_VERSIONS` (D143).
- **Jobs, queues, workers, derivers:**
  - `@job` for schedules; `@queue` (DB) + `@worker` (API) for transactional outbox messages.
  - Use `key` with `onDuplicate`/`serialize`, and `{ delaySeconds }` (Go `Enqueue<Queue>In`) for delayed messages (D80) — never sleeps or pollers.
  - `@enqueueOnChange` enqueues on any table write (`backfill: true` or `stack queue backfill` for existing rows).
  - `mode: "drain"` runs GCP workers on demand when enqueued (D145).
  - `@deriver` runs `Derived` table loops as a stack deployable (D146).
- **Strict vs. open decoding & canonical JSON:** put `@strictJSON` on closed API `*Input` classes so Go, TypeScript, Python, and Rust all reject unknown keys (`references/modeling-and-validation.md`). `@webhook` drops undeclared keys; mark open payloads `@allowUnknownFields`; use `RequiredNull` for fields that must be present and null (D130). For cross-language byte-identical JSON, use `@writeNull`, `@omitEmpty`, and `@orderedKeys` from `@superschematic/schema` (not on table/view/envVars fields; `guides/modeling-types/`).
- **Compatibility naming tables:** set `[sql]`, `[go]`, `[rust]`, `[go_api]`, `[rust_api]`, and `[typescript]` in `superschematic.toml` (`reference/naming/`) instead of editing generated files. For example, `json_list_null_elements = "keep"` under `[go]` (types and ORM, #1126) or `[typescript]` (#1156) keeps a `null` element of a `Generic.JSON` list; the default `"refuse"` rejects it.
- **Response headers (TypeScript):** headers every answer carries come from `responseHeaders` on the implementation `create(deps)` returns, per request from `ctx.responseHeaders` (#1058), not from middleware.

## MCP tools (`reference/mcp-tools/`)

- `@mcp` + `@docs` publishes an operation as an MCP tool when `outputs.api.mcp` is enabled (TS, Go, Rust).
- `@tableOperation`s document and publish themselves automatically (snake_case handle); put `@mcp({ reads: "auto", writes: "ask" })` on the class to set defaults for the set.
- Mark high-impact writes (money movement, bulk edits) `@mcp({ invocationPolicy: "ask" })` with `outputs.api.mcpConfirmationKey`; mark append-only writes `@mcp({ additive: true })` (D123); hide non-tool operations with `@mcp({ hidden: true, reason })`.
- Never pass a `confirmationToken` the user has not confirmed. Validation/auth refusals return 400/401/403 immediately without consuming tokens.
- **Tool hygiene (#1133):** `check` warns (it does not fail) on more than 25 visible tools in one API, ALL-CAPS boosters (`IMPORTANT:`, `YOU MUST`) or legacy chain-of-thought scaffolds in `@docs` text or `outputs.api.mcpInstructions`, instructions over 4000 characters, and a read-only tool that asks for confirmation. Hide internal operations or write plain descriptions rather than ignoring them. Each tool's limits and boundaries (`@rateLimit`, `@timeout`, `@bodyLimit`, `@autonomy`, `ask`, permissions) reach clients in its `_meta` without further declaration (#1132).

### MCP Tasks and Events (SEP-2663, SEP-3415; TS, Go, Rust on Postgres and SQLite)

- **Long-running tools:** `@mcp({ handle, task: { mode?: "optional" | "required", pollIntervalMs?, ttl?, cancellable? } })`. The API's database must declare `@mcpTasks("tasks")` and `@queue() @mcpTasks("work")` (empty classes the build fills). A generated worker runs the call through the tool's own route as the original caller, with no more permissions than the caller still holds (#1125); write no task store or worker.
- **Events agents subscribe to:** an API class `@mcpEvents(Table)` whose methods each carry `@mcpEvent({ name, event, modes?, retention?, webhookMaxTtl? })` (no `@rest`, no `@mcp`) and return a `@source(Table)` view; `event` names one of the table's `@event` kinds. Put `@auth` / `@requirePermission` on the class: a caller it would refuse cannot list, poll or subscribe to the event (#1125).
  - DB parts: `@mcpEvents("log")` for `poll`/`webhook` modes; `webhook` also needs `@mcpEvents("subscriptions")`, `@queue() @mcpEvents("deliveries")` and `outputs.sql.encryption`. Database `@event`s reach the log and webhooks when the DB also has the notifier's `@queue() @notifier("dispatch")` (#1135); `Secret` and encrypted fields are masked.
  - **Webhooks for systems that speak no MCP (#821):** `@mcpEvents("subscriptions", { endpoints: true })` in the DB and an empty API class `@webhookEndpointOperations(Subscriptions, { managePermission? }) @requirePermission([...])` serve thirteen routes under `/api/webhook-endpoints` (register a URL, rotate its secret, test, disable, delivery log, redeliver), with SDK methods. Needs `outputs.api.mcp`, an `@mcpEvent` whose `modes` hold `"webhook"`, and the notifier. In TypeScript also declare `@worker({ queue: Deliveries })`, off Cloudflare Workers, or nothing is sent. Write no signing, retry or log table (`guides/webhooks/`).
  - Webhook targets must be public `https` hosts; widen this per environment only with `MCP_WEBHOOK_ALLOW_HOSTS`, `MCP_WEBHOOK_ALLOW_CIDRS`, `MCP_WEBHOOK_ALLOW_HTTP`, never in code.
- **Standalone package (#1103):** `outputs.api.standalone: true` on a TypeScript API (not over a `sqlite`-first DB) writes `<out>/standalone/<service>/` with `openapi.json` and `mcp-manifest.json`; `bun bundle.ts <dir>` there produces `bundle.mjs` and `artifacts.json` with byte-identical output per schema (`reference/standalone-bundle/`).

## Apps and Topcoat

- Custom HTTP programs/back-offices over an API use `@app` on an empty API class (implemented at `apps/{app}`, receiving `Deps` and implementations via `serve(parts)` / `Serve(ctx, parts)`). Expose it in `@stack` and set `readiness: "/readyz"`. `@app({ callsApi: true })` gives it an edge to its own API's server, whose URL and service credential the parts hold as `api` (`API` in Go).
- `@app({ extensions: ["topcoat"] })` builds with `superschematic-topcoat`; `<service>_with_parts` serves pages alone while `_with_parts_and_api` also mounts the JSON API.
