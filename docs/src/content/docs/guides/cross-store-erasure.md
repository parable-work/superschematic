---
title: Cross-store erasure
description: "Durable staged cross-store erasure (@erasureRoot, @erasure, @erasureOperations) with static ErasureGraph derivation, SSE01 database fences, ServingWriteGuard leases across Go, TypeScript and Rust, and crash-resumable verification."
sidebar:
  order: 4.7
---

Cross-store erasure is a declaration on the root table of a deletable subject
(such as a `Workspace` or a `User`), not an ad-hoc `DELETE` script that leaves
orphaned bucket objects, stale search entries, cached keys or in-flight uploads
behind. You mark the root table with `@erasureRoot`, declare four empty control
tables with `@erasure(...)`, and optionally expose HTTP routes with
`@erasureOperations(Root)`.

The compiler walks every reachable store from the root into a deterministic
`ErasureGraph`, refuses any build where a reachable retention-bound table is not
explicitly listed in `retentionExempt`, generates the control tables and
PostgreSQL/SQLite write-fence triggers (`SSE01` / `403 root_fenced`), and wires
a crash-resumable staged pipeline with `ServingWriteGuard` leases across Go,
TypeScript and Rust (#926).

## Schema authoring

### Declare `@erasureRoot` and `@erasure(...)` in a DB schema

Import `erasureRoot` and `erasure` from `@superschematic/db`:

```ts
// schemas/services/app-db/src/models.schema.ts
import { Identity } from "superscalar";
import {
  AutoGenerate,
  Relation,
  accessLog,
  attachments,
  erasure,
  erasureRoot,
  key,
  queue,
  searchable,
  tenant,
  tenantScoped,
} from "@superschematic/db";

@accessLog()
export abstract class AuditAccessLog {}

@queue()
export abstract class ReleasedAttachment {
  objectKey: string;
}

@queue()
export abstract class SearchIndexQueue {
  rowId: Identity.UUID;
}

@tenant()
@erasureRoot({
  approval: "required",
  settleDelaySeconds: 300,
  retentionExempt: [
    {
      table: AuditAccessLog,
      anonymize: { actor: "anonymized" },
    },
  ],
})
export abstract class Workspace {
  @key id: AutoGenerate<Identity.UUID>;
  name: string;
}

@tenantScoped()
@attachments<Document>({ released: ReleasedAttachment })
@searchable<Document>({ title: "title", queue: SearchIndexQueue })
export abstract class Document {
  @key id: AutoGenerate<Identity.UUID>;
  workspace: Relation<Workspace, { onDelete: "CASCADE" }>;
  title: string;
}

@erasure("requests")
export abstract class ErasureRequest {}

@erasure("manifests")
export abstract class ErasureManifestChunk {}

@erasure("servingLeases")
export abstract class ServingWriteLease {}

@erasure("work")
export abstract class ErasureWorkQueue {}
```

- **`@erasureRoot({ approval?, settleDelaySeconds?, retentionExempt? })`** marks
  a concrete DB table as an erasure root. Its primary key must be a single
  `UUID` or `Identity.UUID` column so the control tables and fence helper can
  key requests and leases uniformly.
  - `approval`: `"required"` (default) requires an explicit approval bound to
    the inventory SHA-256 digest before fencing starts. `"owner-automatic"`
    transitions directly from `inventoried` to `approved` for self-service
    subject deletion.
  - `settleDelaySeconds`: non-negative integer wait (default `300` seconds)
    between `purging` completion and `verifying` so asynchronous caches,
    replicas and indexers can settle before final zero-residue verification.
  - `retentionExempt`: array of `{ table, anonymize }` entries declaring every
    reachable retention-bound table that must keep rows rather than delete them,
    together with the column-to-value anonymization map applied during `purging`.
- **`@erasure("requests" | "manifests" | "servingLeases" | "work")`** marks the
  four control tables of the pipeline. Leave each class empty; the loader fills
  all columns and indexes:
  - `requests`: request lifecycle (`id`, `rootType`, `rootId`, `stage`,
    `inventoryDigest`, `approvedBy`, `approvedDigest`, `leaseHolder`,
    `leaseGeneration`, `leaseExpiresAt`, `errorMessage`, `createdAt`,
    `updatedAt`, `completedAt`) plus the partial unique index
    `UNIQUE (root_type, root_id) WHERE stage NOT IN ('aborted', 'deleted')`
    enforcing at most one active erasure per root.
  - `manifests`: bounded inventory chunks (`id`, `requestId`, `storeKind`,
    `seq`, `payload`, `chunkDigest`, `purgedAt`, `verifiedAt`).
  - `servingLeases`: short-TTL in-flight serving-write leases (`id`, `rootType`,
    `rootId`, `holder`, `operation`, `acquiredAt`, `renewedAt`, `expiresAt`)
    indexed on `(rootType, rootId, expiresAt)`.
  - `work`: durable stage-execution work items (`id`, `requestId`, `stage`,
    `chunkId`, `attempts`, `availableAt`, `completedAt`, `lastError`).

When a DB schema declares any `@erasureRoot`, the loader verifies that all four
`@erasure(...)` tables are declared (each at most once). Control tables are
automatically excluded from `tenancy.defaultScoped` so the pipeline coordinates
across tenants cleanly.

### Expose HTTP routes with `@erasureOperations(Root)`

In an API schema, import `erasureOperations` from `@superschematic/api`:

```ts
// schemas/services/app-api/src/routes.schema.ts
import { erasureOperations, requirePermission } from "@superschematic/api";
import { Workspace } from "@acme/app-db";

@requirePermission(["erasure.admin"])
@erasureOperations(Workspace)
export abstract class WorkspaceErasureApi {}
```

`@erasureOperations(Root)` expands into six routes under `/api/erasure/<root>`
across Go (`apigen`), TypeScript (`tsrestgen`) and Rust (`rustrestgen`), plus
OpenAPI and SDK types:

| Operation | Method and path | Purpose |
| --- | --- | --- |
| `submitErasure` | `POST /api/erasure/<root>` | Submit an idempotent erasure request (`requestId`, `rootId`, optional `mediatingActor`) |
| `erasureStatus` | `GET /api/erasure/<root>/{requestId}` | Read current stage, digest, approval and timestamps |
| `erasureInventory` | `GET /api/erasure/<root>/{requestId}/inventory` | Read chunk summary and `inventoryDigest` |
| `approveErasure` | `POST /api/erasure/<root>/{requestId}/approve` | Approve an `inventoried` request bound to `inventoryDigest` |
| `abortErasure` | `POST /api/erasure/<root>/{requestId}/abort` | Abort while reversible (`submitted` through `fenced`) |
| `drainErasure` | `POST /api/erasure/<root>/{requestId}/drain` | Advance staged execution and report current status |

`@publicRoute` is refused on `@erasureOperations`. Use `@requirePermission`
(and optional per-operation `permissions` overrides) to restrict callers.

## Static `ErasureGraph` and retention checks

At schema load time, `internal/loader/erasure` derives a deterministic
`ErasureGraph` for every `@erasureRoot`:

1. **Reachability**: Breadth-first walk from the root across foreign keys
   (`Relation`), `@tenantScoped` tables (when the root is `@tenant`),
   `@attachments` sub-tables and bucket prefixes, `@references` sub-tables,
   `@versioned` history tables, `@versionGraph` companion tables, `@searchable`
   `search_index` entries, `@queue` tables and behavior sub-tables.
2. **Leaf-to-root ordering**: Kahn's topological sort orders tables from leaves
   back to the root so database deletion satisfies foreign-key constraints
   without relying on unbounded `ON DELETE CASCADE` lock chains. Nullable
   cycles are broken deterministically with a `detach` action (`SET NULL`
   before delete).
3. **Retention enforcement**: Every reachable table whose IR reports
   `TypeDef.RequiresRetention() == true` (such as `@accessLog`, and audit-chain
   tables wired into the same helper) must appear in `retentionExempt` with an
   anonymization strategy. Missing a retention-bound table fails `check` and
   `build` immediately instead of silently deleting compliance records at
   runtime.

Inspect the compiled graph for any DB service without touching a database:

```sh
superschematic erasure graph schemas/services/app-db
```

## Database write fences (`SSE01` / `403 root_fenced`)

For Postgres, `sqlgen` and `sqlmigrate` emit:

- `erasure_is_root_fenced(p_root_type TEXT, p_root_id UUID) RETURNS BOOLEAN`:
  returns `FALSE` when transaction-local `app.erasure_bypass = 'on'` is set (used
  solely by the executor during `purging`), and otherwise returns `TRUE` when
  an active `erasure_request` row exists in stage `fenced`, `drained`,
  `purging`, `verifying` or `deleted`.
- `BEFORE INSERT / UPDATE / DELETE` triggers on the `@erasureRoot` table, direct
  children, and `serving_write_lease` that raise `ERRCODE = 'SSE01'` with
  message `root_fenced` whenever `erasure_is_root_fenced(...)` is true.

For SQLite, `sqlgen` and `sqlmigrate` emit equivalent `BEFORE INSERT / UPDATE /
DELETE` triggers using `RAISE(ABORT, 'root_fenced')`.

Across Go (`apperror`), TypeScript (`toErasureProblem`) and Rust (`ApiError`),
`SSE01` / `root_fenced` maps uniformly to HTTP `403` with RFC 9457 problem code
`root_fenced`.

## `ServingWriteGuard` runtime leases

Database triggers stop writes inside Postgres or SQLite, but external I/O
(uploading an object to a bucket, indexing a search document, writing a memory
store entry) happens outside a database transaction. Holding a database
connection open across external I/O would exhaust the pool; ignoring in-flight
uploads would let a request that started before `fenced` land an orphaned object
after `purging`.

`ServingWriteGuard` solves this with short-TTL leases in `serving_write_lease`
across Go (`runtime/http/go/erasure`), TypeScript (`runtime/http/typescript`),
and Rust (`runtime/http/rust`):

1. **Acquire**: `AcquireServingWrite` / `acquireServingWrite` /
   `acquire_serving_write` checks that the root is not fenced and inserts a
   short-TTL row in `serving_write_lease` in a single quick DB call, then
   immediately releases the DB connection back to the pool. If the root is
   fenced, acquisition fails immediately with `root_fenced` (`403`).
2. **Background heartbeat**: A background task renews `expires_at` at a fraction
   of the TTL. If renewal fails or the row is revoked/reaped, the guard cancels
   its `context.CancelFunc` (Go), `AbortController.signal` (TypeScript) or
   `CancellationToken` (Rust).
3. **Protect**: `guard.Protect(ctx, fn)` / `guard.protect(fn)` runs a
   verify-before check, races `fn` against heartbeat cancellation, and runs a
   verify-after check before committing metadata or returning success.
4. **Release**: Dropping or releasing the guard deletes the lease row so a
   waiting `fenced -> drained` transition can advance immediately.

Built-in wrappers wire `ServingWriteGuard` into storage paths:

- **Go**: `erasure.WrapBucket(bucket, store, rootRef, opts)` (`GuardedBucket`),
  `rowrefs.Attachments.WithWriteGuard(erasure.NewWriteGuardHook(store, rootRef, opts))`
  for `Begin` (`attachments.beginUpload`) and `Complete`
  (`attachments.completeUpload`).
- **TypeScript**: `wrapBucketWithServingWriteGuard(bucket, store, rootRef, opts)`.
- **Rust**: `GuardedBucket` implementing `Bucket` under the `server` feature.

## Staged crash-resumable pipeline

Every erasure request moves through a durable state machine guarded by a
monotonically increasing `lease_generation` fencing token so a stalled or
crashed worker cannot overwrite progress made by a replacement worker:

```text
submitted -> inventoried -> approved -> fenced -> drained -> purging -> verifying -> deleted
    |             |            |          |
    +-------------+------------+----------+--> aborted  (reversible; writes restored)
                                              from drained onward: 409 erasure_irreversible
```

1. **`submitted`**: Created idempotently with a client-supplied `requestId`
   UUID. Repeating `(requestId, rootId)` returns `202` with the current stage;
   submitting a different `requestId` while another request is active on the
   same root returns `409 conflict` (enforced by the partial unique index).
2. **`inventoried`**: Enumerates every reachable store into bounded chunks in
   `erasure_manifest_chunk` (including paginated bucket prefix `LIST` so
   unlinked pending uploads are captured), computes a deterministic SHA-256
   `chunk_digest` per chunk and an overall `inventory_digest` across Go,
   TypeScript and Rust (`chunk:v1` / `inventory:v1`). When `approval` is
   `"owner-automatic"`, the executor advances immediately to `approved`.
3. **`approved`**: For `approval: "required"`, the approver must pass the exact
   `inventory_digest` observed in `erasureInventory`. Any mismatch is rejected
   with `409 digest_mismatch`.
4. **`fenced`**: Atomically activates the root fence. New writes, new grants
   and new `ServingWriteGuard` acquisitions fail immediately with `403
   root_fenced`.
5. **`drained`**: Reaps expired rows from `serving_write_lease` and waits until
   zero unexpired leases remain for `(rootType, rootId)`. Aborting is still
   allowed up through `fenced` (which restores writes); once `drained` is
   reached, `abort` is refused with `409 erasure_irreversible`.
6. **`purging`**: Processes each unpurged chunk idempotently in safe cross-store
   order:
   1. Bucket batch object deletes (`ObjectPurger`)
   2. Search index deletes (`SearchPurger`)
   3. Memory store prefix deletes (`MemoryStorePurger`)
   4. Database leaf-to-root batched deletes and `retentionExempt` anonymization
      under transaction-local `SET LOCAL app.erasure_bypass = 'on'`

   Each chunk records `purged_at` once complete. If the executor crashes
   mid-`purging`, restarting resumes from the next chunk with `purged_at IS NULL`
   without repeating completed chunks.
7. **`verifying`**: Waits `settleDelaySeconds`, then re-scans every store
   (bucket prefix, search index, memory store prefix, database tables) to verify
   zero remaining rows, objects, search entries or keys. Any stragglers are
   retried before finalizing.
8. **`deleted`**: Marks `completed_at` and leaves a permanent tombstone record
   while sibling roots remain completely untouched.

## CLI commands

Manage erasure workflows and inspect compiled graphs from the terminal:

```sh
# Print the compiled ErasureGraph for a DB service
superschematic erasure graph schemas/services/app-db

# Submit, inspect, approve, drain, or abort via an API server
superschematic erasure submit --url http://localhost:8080/api --root Workspace --root-id <uuid> [--request-id <uuid>]
superschematic erasure status <request-id> --url http://localhost:8080/api --root Workspace
superschematic erasure inventory <request-id> --url http://localhost:8080/api --root Workspace
superschematic erasure approve <request-id> --url http://localhost:8080/api --root Workspace --digest <sha256>
superschematic erasure drain <request-id> --url http://localhost:8080/api --root Workspace
superschematic erasure abort <request-id> --url http://localhost:8080/api --root Workspace
```

Pass `--token <bearer>` (or set `SUPERSCHEMATIC_ERASURE_TOKEN`, and
`SUPERSCHEMATIC_ERASURE_URL` for `--url`) for authenticated endpoints and
`--json` for compact raw JSON output. See the
[CLI reference](/superschematic/reference/cli/#erasure) for every flag.
