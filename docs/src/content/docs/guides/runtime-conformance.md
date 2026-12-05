---
title: Runtime conformance tracing
description: "Schema-derived runtime conformance trace checking and independent invariant replay across Go, TypeScript, and Rust servers, plus optional TLA+ export."
sidebar:
  order: 4.7
---

Static schema validation proves that your schemas are well-formed; runtime
conformance tracing answers the complementary question: *"Did the running Go,
TypeScript, or Rust server actually emit an execution trace that the Schema IR's
invariants accept, with zero unmonitored exits at critical security seams?"*

When enabled, generated servers and repositories record opaque, secret-free
NDJSON trace steps at security and state-transition boundaries and replay them
through an independent Go checker (`superschematic conformance check`) that
reads only the compiled Schema IR and the NDJSON trace file.

## Quick start

### 1. Opt in via `schema.config.ts`

Enable `conformanceTrace: true` on the API and/or SQL outputs in your service's
`schema.config.ts`:

```ts
// schemas/services/tickets-db/schema.config.ts
import { defineConfig } from "@superschematic/schema-config";

export default defineConfig({
  name: "tickets-db",
  kind: "DB",
  outputs: {
    types: { go: { enabled: true }, typescript: { enabled: true }, rust: { enabled: true } },
    sql: {
      enabled: true,
      dialects: ["postgres", "sqlite"],
      conformanceTrace: true,
    },
  },
});
```

```ts
// schemas/services/tickets-api/schema.config.ts
import { defineConfig } from "@superschematic/schema-config";

export default defineConfig({
  name: "tickets-api",
  kind: "API",
  outputs: {
    types: { go: { enabled: true } },
    api: {
      enabled: true,
      language: "GO",
      conformanceTrace: true,
    },
  },
});
```

When `conformanceTrace` is false or omitted (the default), no conformance hooks
are emitted into generated routers or repositories. Even when `conformanceTrace:
true` is set, the runtime sink stays disabled (zero allocations and zero file
I/O) unless explicitly activated via the `SUPERSCHEMATIC_CONFORMANCE_TRACE`
environment variable or an in-memory test collector. Trace output paths are
never configurable from HTTP requests.

### 2. Run tests with `SUPERSCHEMATIC_CONFORMANCE_TRACE`

Point `SUPERSCHEMATIC_CONFORMANCE_TRACE` at a writable NDJSON file path during
your test run:

```sh
SUPERSCHEMATIC_CONFORMANCE_TRACE=/tmp/trace.ndjson go test ./...
```

The same environment variable works across Go, TypeScript (Bun / Node), and
Rust servers.

### 3. Replay and check the trace against the Schema IR

```sh
superschematic conformance check schemas/services \
  --trace /tmp/trace.ndjson \
  --require-actions TenantResolve,AuthCheck,AudienceRead,WriteRow,StateMachineTransition,FenceAdvance,ErrorEmit
```

Use `--json` for machine-readable output in CI, or `--allow-empty` only when an
empty trace is intentionally expected (empty traces fail by default to prevent
vacuous green checks).

## Trace format (`SCHEMA_VERSION = 1`)

Each line of the NDJSON trace is a JSON object conforming to
`internal/conformance/trace.schema.json`:

```json
{
  "schema_version": 1,
  "seq": 1,
  "request_id": "req_01",
  "service": "tickets-api",
  "runtime_lang": "go",
  "abstract_state": {
    "resolved_tenant": "11111111-1111-4111-8111-111111111111",
    "actor_label": "sha256:9f86d081884c7d659a2feaa0c55ad015",
    "actor_kind": "user",
    "auth_verdict": "allow"
  },
  "action": {
    "type": "AuthCheck",
    "route": "POST /api/tickets",
    "operation": "tickets.createTicket",
    "required_permissions": ["tickets.write"],
    "granted_permissions": ["tickets.read", "tickets.write"],
    "verdict": "allow"
  }
}
```

### Secret-free opaque labels

Traces are designed to be safe to collect in shared CI environments:

- Principals, bound hostnames, acting-for labels, and grant holders are hashed
  with SHA-256 (`sha256:<32-hex>`) before emission.
- Row identifiers and tenant identifiers are opaque IDs only.
- Request bodies, response payloads, passwords, bearer tokens, session cookies,
  grant tokens, emails, and `Encrypted<T>` plaintexts are never written to any
  trace step.

### Action union

Every `action` belongs to a closed nine-variant tagged union:

| Action type | Emitted at |
| --- | --- |
| `TenantResolve` | Tenant resolution middleware (`host`, `path-prefix`, `issuer-claim`) |
| `AuthCheck` | Authentication and `@requirePermission` / `@auth` gate |
| `AudienceRead` | Repository reads on `@tenantScoped` or `@audience` tables |
| `WriteRow` | Repository creates and updates on tracked tables |
| `StateMachineTransition` | Updates touching `@stateMachine` fields |
| `FenceAdvance` | Updates advancing `@fenced` monotonic counters |
| `GrantCheck` | `@accessGrants` verification |
| `ErrorEmit` | Closed RFC 9457 error response serializer |
| `ImplBug` | Automatically emitted by a `SeamGuard` if a critical seam exits without recording an action |

### Coverage-breach detection (`SeamGuard`)

Critical seams in the Go, TypeScript, and Rust runtimes arm a `SeamGuard`
(`defer` in Go, `try`/`finally` in TypeScript, `Drop` in Rust). If a seam exits
via an early return, panic, or thrown exception without recording a concrete
action, the guard emits `ImplBug { seam, detail }`, which immediately fails
`Inv_NoCoverageBreach`.

## Independent replay checker invariants

The replay checker in `internal/conformance` imports only Go's standard library
and `ir` -- never any generated code or runtime helpers (enforced by an AST
import test). It tracks per-request auth and tenant context independently while
maintaining shared per-row `(table, row_id)` state so interleaved concurrent
requests in a single trace file are validated accurately.

| Invariant | What it enforces |
| --- | --- |
| `Inv_AuthSoundness` | Protected operations and data reads/writes require a preceding `AuthCheck(allow)` on the same `request_id` whose granted permissions cover the schema's required permissions. |
| `Inv_NonInterference` | For `@tenantScoped` tables, every `AudienceRead` row label and `WriteRow` must strictly match `abstract_state.resolved_tenant`; claimed tenant mismatches must be denied. |
| `Inv_AudienceSoundness` | Every `AudienceRead` row must satisfy `effective_audience_ok == true`. |
| `Inv_StateMachine` | Every accepted `StateMachineTransition` must match a declared edge in `ir.TypeDef.StateMachines`, match the checker's tracked current state for `(table, row_id, field)`, and never transition out of a terminal state. |
| `Inv_FenceMonotonic` | Every accepted `FenceAdvance` must strictly increase (`next_value > prev_value`) and advance monotonically from the checker's last observed counter value for `(table, row_id, field)`. |
| `Inv_SanitizedErrors` | Every `ErrorEmit` must carry `in_sanitized_alphabet == true` and an error code from the closed RFC 9457 + schema-declared error alphabet. |
| `Inv_NoCoverageBreach` | Zero `ImplBug` actions, no revoked or out-of-target `GrantCheck` allowed, non-empty trace (unless `--allow-empty`), and every action listed in `--require-actions` appeared at least once. |

## Optional TLA+ specification export

Export a readable `.tla` module and `.cfg` model-checking configuration directly
from the Schema IR:

```sh
superschematic conformance export-tla schemas/services --out spec/
```

The generated specification encodes:

- `@stateMachine` transition relations and terminal states
- `@fenced` monotonic counter steps and monotonicity invariant
- `@tenantScoped` non-interference label-flow invariant
- `@accessGrants` active/revoked state machine preventing revoked-grant acceptance

The exported `.tla` and `.cfg` files can be checked directly with TLC.
