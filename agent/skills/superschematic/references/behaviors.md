# Table behaviors and bundles

Read this when declaring stateful behaviors on DB tables (`Workflow`, `Timers`, `Reactions`, `Constants`, `StateRules`, `Approvals`, `Lease`, `Retries`, `Presence`, `Budget`, `Seats`, `Reconcile`, `Schedules`, `Pool`, `Rollups`, `Dependencies`, `Blueprint`, `Numbering`, `Revisions`, `Comments`, `Moderation`, `Derived`, `Provenance`, commerce behaviors, or custom `@declaresBehavior`). Run `superschematic catalog behaviors` for exact config schemas.

## Core wiring rules

- DB tables use typed fields (`status: Workflow<{ ... }>`) and `implements <Behavior><Table, { ... }>` — never `@behavior(...)` (which is for General schemas, D16).
- Behavior-owned columns are omitted from repository create/update/upsert inputs; mutate them through generated operations (`orm.order.status.transition(id, { to })`, Go `db.Order.Status().Transition(...)`). Never write raw SQL into behavior columns/sub-tables except for operator repair.
- Serve behavior routes, SDK methods, and MCP tools via an empty API class `@behaviorOperations(Table)` (named `<Table>Actions`, no `@requireOwnership`; leave per-transition permissions to the core). Go stack servers require public APIs or `authDb` with `User`; Rust servers build in a checkout (`rules_adapter_rust`, `rules_behaviors_rust`).
- Run deadlines, change queues, and behavior events via an empty API class `@behaviorWorker(Table, { concurrency?, permissions? })`. Stacks refuse environments missing a worker for a DB with behavior queues (D151). Write no handler method for deadlines/changes; implement `Workers` methods only for emitted events (`Schedules.run`, `Pool.recheck`).
- Repository writes checking behavior permissions pass caller context (`orm.withBehaviorCaller(...)` / `WithBehaviorCaller(...)`). Bulk/raw SQL writes skip behavior rules (`updateMany`/`deleteMany` trigger change queues asynchronously where present).

## State, guards, and coordination

- **`Workflow`:** `from`/`to` accept arrays; terminal states use `outcomes`, reopenable completed states use `finished` (D113).
  - Row-level authorization uses transition `by: ["field" | "createdBy" | "updatedBy" | "deletedBy" | "seat:<name>"]` + optional `overridePermission` (D104); keep `by` fields out of update inputs or freeze them with `Constants`.
  - Set `repeat: "unchanged"` for retry-safe agent transitions, and pass `from` for compare-and-set moves.
  - Per-team named states (#817) bind via `named: { field, category, within, order }` + `Nullable<Relation<TeamState>>`; create accepts initial-category states only.
- **`Timers`:** arms deadlines on `{ create: true }`, `{ enters }`, `{ field }`, or `{ write: true }` (#813, never `{ field: "updatedAt" }`). Requires `@behaviorWorker(Table)`.
- **`Reactions`:** transitions or `set`s fields on `enters`, `changes`, `allTerminal`, or `anyTerminal` (`link`, `each`, `{ next: { by, within } }`, `{ literal }` for a time, UUID or JSON value, `{ key: true }` for the heard row's key; #818). Declare `@behaviorWorker` on linking child tables too.
- **`Constants`, `StateRules`, `Approvals`:** `Constants` freezes `fields` and bounds `oneWay` (`"up"`/`"down"`); `StateRules` enforces per-state `required` and `frozen` fields, which `by`'s subjects (own subject fields, `createdBy`/`updatedBy`/`deletedBy`, a relation, `seat:<name>`) may change (a relation by its name or `<rel>Id`); `Approvals` gates transitions with `count`, `permission`, `resetOn`, `pinned: true` (sends `_version`), `excludeCreator`, `floorFrom`, and `receipts`.
- **`Lease`, `Retries`, `Presence`, `Budget`:**
  - `Lease`: pass `{ Lease: { token } }` in API body `preconditions` or repo options (`token_stale` means lease lost). `lease.expireHolder({ holder })` clears dead workers. Exempt cross-principal ops (`"Presence.miss"`, `"Reconcile.observe"`, `"Seats.*"`, `"Schedules.*"`, `"Pool.*"`).
  - `Retries`: class backoff (`retryAt` -> `backing_off`), `then`, `window`, `keyField` (never `version`), `resultField`.
  - `Presence`: `principalField`, `ttlByState`, `onMissed`, `releaseLeases` (give worker the target Lease's `overridePermission`).
  - `Budget`: `hourly`/`daily`/`weekly`/`monthly`/`{ everyMs }`, rolling windows, relational `scope`, `observe(...)` for external meters.
- **`Seats`:** named row roles (`take`, `assign`, `max`, `onFull: "displace"`, `fromField` frozen via `Constants`); referenced as `seat:<name>` in `by`.
- **Bundles (D103):** prefer `Reservation`, `Barrier`, `Mailbox`, or `Assignment` over wiring parts manually; do not also declare expanded parts.

## External sync, scheduling, pools, dependencies, and content

- **`Reconcile`:** tracks external state (`observed.observe({ state, at })`) along shortest valid transitions, recording `drift` instead of failing on permission gaps, and moving to `unreachable` after `staleAfterMs`.
- **`Schedules`:** per-row `after`/`every`/`cron` (5-field Vixie cron; `minMs` 1m, `maxMs` 30d); handle `run` events idempotently and call `reportRun` in the event's `tx`.
- **`Pool`:** picks interchangeable providers (`pool.pick({ match, prefer, exclude })`, integrates with `Budget` meters), backs off via `markOut`, and recovers only via `reportRoom` from the worker's `recheck` event.
- **`Rollups`, `Dependencies`, `Blueprint`:** `Rollups` gates transitions on child aggregations (`all`/`any`); `Dependencies` enforces DAG blockers (`addBlocker`, cycle rejection); `Blueprint` stamps fixed child rows (`steps`, `after`, `when`, `copyFields`) on create.
- **`Numbering`, `Revisions`, `Comments`:** `Numbering` formats human IDs (`INV-{yyyy}-{seq:4}`, pair with a scoped unique `@index`); `Revisions` tracks history and optional merge-patch `review` proposals (use `@versioned` for history alone); `Comments` stores threaded messages/reactions beside the row without bumping row version or taking a Lease token (cannot be removed while rows exist).
- **`Moderation` (#931):** `implements Moderation<T, { reasons, moderatorPermission, tombstoneField, authorField, ... }>` + four structural tables `@moderation("reports" | "restrictions" | "audit" | "escalations" @queue())` (never add `@searchable` or `@audience` to them) + `@moderationOperations(T)`. Automatically enforces `403 account_banned` / `account_timed_out` across REST, behavior ops, MCP, and `actingFor` agent runs, and masks removed rows.

## AI derivation and commerce

- **`Derived` & `Provenance` (D73, D146):** `Derived` computes typed fields from row/to-one fields (never `Secret<T>`), run by `@deriver` deployables (`createDerivers` / `create_derivers` / `NewDerivers`) with per-environment model maps and `dailyCostCapMicros` (#651). `Provenance` queues low-confidence writes for human `accept`/`reject` and gates Workflow states.
- **Commerce (`Stock`, `Calendar`, `Holds`, `Payments`, D70):** `Holds` locks `Supply` rows (`Stock`/`Calendar`) atomically on Workflow moves (`takeOn`/`commitOn`/`releaseOn`); never call `holdFor`/`releaseFor` directly or edit `stock_*` columns; keep card fields out of schemas and record provider events via `payments.recordPaymentEvent`.
- **Custom behaviors (`@declaresBehavior`):** declare custom `<prefix>.<Name>` behaviors in the `behaviors` directory using declarative `rules` (`reference/declarative-behaviors/`) when possible, or a Rust `crate` when loops/deadlines/events are needed.
