# Orchestration, agents, and dynamic engines

Read this when wiring cross-table search, calendars, notifications, outside parties, `@agents` orchestration, runtime providers, or development/runtime engine modes.

## Generated server wiring (search, calendars, notifications, parties)

Generated TypeScript, Go, and Rust servers (over Postgres, SQLite, or D1 in TS) build these into `Deps` and mount their routes, callbacks, and workers automatically. Pass only app-specific hooks (`createRuntimeOptions` / `NewWiring` / `Wire`) — never build custom dispatchers, inboxes, or search tables.

- **Cross-table search (`guides/database-tables/#search-across-tables`, D155):** `@searchable<T>({ title, body?, scope?, queue })` + `searchTables`, preserving each caller's `@audience` and grants.
- **Recurrence & calendars (`guides/database-tables/#a-rows-recurrence-and-the-calendar`, D152):** `implements Recurrence<T, { anchors, ... }>` + `@calendarSource` for `readCalendar` and iCalendar feeds.
- **Notifications (`guides/notifications/`, D153, #932):** `@event<T>({ kind, urgency? })` + `@notifier(...)` + `@channelIdentities()`, raised via `notifier.raise(tx, ...)` inside the change transaction. For blind mobile push wakes without plaintext payloads, add `@notifier("pushDevices")` and a `deliveryMode: "wake"` channel adapter; woken clients pull via `GET /api/notifications/inbox/since` (`pullInboxSince`).
- **Outside parties (`guides/parties/`, D157):** `@party<T>()` with `@accessGrants`, `@conversations(...)`, and `@runRequests()`.

## Agents and information-flow control (`guides/agent-runs/`, `guides/agent-ifc/`)

- **Tables:** declare `@agents("definitions")` (must be `@versioned`), `"runs"`, `"requests"` (`@queue()`), `"policies"`, `"approvals"`, `"controls"`, plus optional `"actions"` (secure `/a/<id>` links) and `"memory"` (two-tier durable memory) — never hand-rolled tables.
- **Autonomy:** mark API operations `@autonomy(class, mode?)` (`moneyMovement` is always `ask`; `externalEgress` defaults to `ask`, D158).
- **Execution modes (#930):** `executionMode` (`"turn-loop"`, `"acp-session"`, `"remote-body"`), `idleShutdownSeconds`, `maxLifetimeSeconds` (mandatory for `"remote-body"`), `singleInstance`.
- **Effort, pacing, and resource signals (#1116):** a definition row's `effort` (`low|medium|high|max`, forwarded to the model provider) and `pacing` (`fast|balanced|thorough`) columns, defaulted from the schema or set per row (`limits.effort` / `limits.pacing` are fallbacks), replace prompt boosters (`IMPORTANT`/`MUST`, which `check` warns of in tool docs). With `pacing` set (or `limits.resourceSignalPrompt: true`), each turn tells the model its elapsed and remaining time, turns and tokens; give runs real `limits.maxSeconds` / `limits.maxTurns` rather than prompt text about hurrying.
- **Harness feedback (#1131):** unattended runs (trigger `route`, `schedule`, `assigned` or `inbound`, or `remote-body`) get a built-in `report_harness_issue` tool (missing context, broken tool, credential error, undersized limit, ...; `limits.reportHarnessIssues` forces it on or off), read at `GET <endpoint>/runs/<id>/harness-issues`. `superschematic audit harness <files or dirs> [--json] [--fail-on warn|error]` audits exported definitions, runs and these reports offline (#1134).
- **Virtual filesystem (TypeScript runtime, `guides/agent-virtual-filesystem/`):** no schema declaration; a hand-built VFS session takes `promptStyle: "minimal" | "standard"` and a `context.budget` provider that serves the live `/context/budget.json` (#1117).
- **Information-flow control (`guides/agent-ifc/`):** `@classificationPolicy` and `@classification` declare sensitivity lattices; runs track observed `@audience` reader sets and clearances monotonically in `ifcFlowState` and gate egress/declassification approvals.
- **Runtime providers (`guides/runtime-providers/`, D159):** declare slots via API config `providers` and `@providers({ SMS: "channel", REMOTE: "remote-launcher" })` on `@envVars`. Validate custom sandbox/remote-launcher providers with `superschematic provider test sandbox --provider <path>`.

## Dynamic engine modes (no generated server)

- **Development mode (`guides/development-mode/`, D117):** runs General schemas with `@behavior("Workflow", {...})` over JSON rows in SQLite/memory/Postgres; publishes take effect immediately (refusing rows no longer matching unless `discard`). Run via `cargo run -p superschematic-rules-dev --features server --bin superschematic-dev -- --db dev.db` in `runtime/engine/rust` (isolated `/namespaces/{namespace}`, `/events`, `/mcp` with `define_schema`/`publish_schema` and D93 confirmation tokens; `X-Superschematic-Subject` / `--as` / `--policy`), or embed in TS with `@superschematic/rules-handler` (`openDev('dev.db')`, call `dev.runDue()` on a timer).
- **Runtime mode (`guides/runtime-mode/`, D117):** `superschematic-rules-runtime` serves the same handler over real generated tables (SQLite or Postgres). A publish runs `superschematic migrate plan --request` against the recorded DB model; always plan first (`{"kind": "plan", "documents": [...]}`; add `"sample": 5`, 1 to 20, and each `stale` entry shows what the draft's formula sources compute of the type's first rows, `samples`, beside what they hold, or why not, `samplesSkipped`, #1320), review hazards, name renames explicitly (`task.title=task.summary`), and never allow a `destructive`/`data-dependent` hazard without explicit user agreement. With `JobRunner` (D46), servers never run DDL.
