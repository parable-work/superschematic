# APIs, realtime feeds, background work, MCP tools, and apps

Read this when authoring API operations, pagination/filters, subscriptions, queues/jobs/workers, MCP tools, wire serialization, or custom HTTP apps / Topcoat UIs.

## Views, table operations, pagination, and filters

- **Views over tables:** APIs return `@source(Table)` views; `@sourceMustProject` warns if a required field is dropped.
- **Path parameters:** always use braces matching an argument name (`@rest(HttpMethod.GET, "orders/{id}/export")`); `:id` syntax is refused.
- **`@tableOperation()`:** handles plain `GET`, paged list, `POST`, `PATCH`, and `DELETE` over `@source` views with no handler code.
  - Parent relation key in path (`teams/{teamId}/issues`) scopes rows to parent.
  - Create body may carry a `Workflow` initial state or a `behaviors` member for recurrence/blockers in the same tx.
  - `@tableOperation({ by: ["ownerId"], overridePermission: "notes.admin" })` restricts rows to the caller (404 otherwise) and stamps them on create; dotted paths (`by: ["unit.contract.parties.party"]`) work on TS servers (D156).
  - Computed behavior values use `implements Rollups<...>` + `@computed("rollups.values") progress: Generic.JSON` (or `boolean` for `dependencies.blocked`) on the view (#812, #1008).
  - Write a hand-written handler when a view needs `@virtual` fields or when the build warns a target language leaves it to you.
- **Pagination, sorting, search, and filters:** annotate list `GET` routes with `@paginated` and declare `SortBy<Item, [...]>`, `SearchQuery`, and `FilterBy<Item, [...], relationPaths?, { or: true }?>` (never hand-parse `filter[field][op]=value` or add per-filter `QueryParam`s).

## Realtime subscriptions (#696, #927, `guides/subscriptions/`)

- Put `@notifyChanges({ by? })` on watched DB tables and `@subscribable({ mode?, cursorField?, maxBackfillRows?, retentionWindowSeconds?, watches?, rerunIntervalSeconds? })` on `GET` operations.
- Default `mode: "snapshot"` streams deduplicated views; `mode: "delta"` requires a monotonic `cursorField` and runs overlap-safe Buffering -> Backfill + `eose` -> Drain (`item`/`gone`) -> Live.
- Narrow hand-written `watches` with `{ table, key?, by? }` (#1052), and use `rerunIntervalSeconds` for clock-dependent reads (#1053).
- Enable single-socket WebSocket multiplexing, jittered `SIGTERM` drain, and singleflight auth coalescing via `outputs.api.subscriptions` (TS, Go, Rust). React UIs consume the generated TS SDK's `./live` and `./react` hooks (`optimistic` updates, auto-invalidation on `@tableOperation` writes, `use<Op>Pages`).

## Reliability, background work, and serialization

- **Retries & rate limits:** `@idempotent({ ttl? })` + `IdempotencyKey implements IdempotencyKeys` (D140); `@rateLimit({ requestsPerMinute, key: "principal" })` (D131); `clientVersions: true` answers 426 below `MIN_CLIENT_VERSIONS` (D143).
- **Jobs, queues, workers, derivers:**
  - `@job` for schedules; `@queue` (DB) + `@worker` (API) for transactional outbox messages.
  - Use `key` with `onDuplicate`/`serialize`, and `{ delaySeconds }` (Go `Enqueue<Queue>In`) for delayed messages (D80) — never sleeps or pollers.
  - `@enqueueOnChange` enqueues on any table write (`backfill: true` or `stack queue backfill` for existing rows).
  - `mode: "drain"` runs GCP workers on demand when enqueued (D145).
  - `@deriver` runs `Derived` table loops as a stack deployable (D146).
- **External payloads & canonical JSON:** `@webhook` drops undeclared keys; mark open payloads `@allowUnknownFields`; use `RequiredNull` for fields that must be present and null (D130). For cross-language byte-identical JSON, use `@writeNull`, `@omitEmpty`, and `@orderedKeys` from `@superschematic/schema` (not on table/view/envVars fields; `guides/modeling-types/`).
- **Compatibility naming tables:** set `[sql]`, `[go]`, `[rust]`, `[go_api]`, `[rust_api]`, and `[typescript]` in `superschematic.toml` (`reference/naming/`) instead of editing generated files.

## MCP tools (`reference/mcp-tools/`)

- `@mcp` + `@docs` publishes an operation as an MCP tool when `outputs.api.mcp` is enabled (TS, Go, Rust).
- `@tableOperation`s document and publish themselves automatically (snake_case handle); put `@mcp({ reads: "auto", writes: "ask" })` on the class to set defaults for the set.
- Mark high-impact writes (money movement, bulk edits) `@mcp({ invocationPolicy: "ask" })` with `outputs.api.mcpConfirmationKey`; mark append-only writes `@mcp({ additive: true })` (D123); hide non-tool operations with `@mcp({ hidden: true, reason })`.
- Never pass a `confirmationToken` the user has not confirmed. Validation/auth refusals return 400/401/403 immediately without consuming tokens.

## Apps and Topcoat

- Custom HTTP programs/back-offices over an API use `@app` on an empty API class (implemented at `apps/{app}`, receiving `Deps` and implementations via `serve(parts)` / `Serve(ctx, parts)`). Expose it in `@stack` and set `readiness: "/readyz"`.
- `@app({ extensions: ["topcoat"] })` builds with `superschematic-topcoat`; `<service>_with_parts` serves pages alone while `_with_parts_and_api` also mounts the JSON API.
