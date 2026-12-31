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
import { Nullable } from "@superschematic/schema";
import {
  AutoGenerate,
  Relation,
  attachments,
  erasure,
  erasureRoot,
  key,
  queue,
  searchable,
  tenant,
  tenantGlobal,
  tenantScoped,
} from "@superschematic/db";

// Outlives the workspace it was for.
@tenantGlobal()
export abstract class Receipt {
  @key id: AutoGenerate<Identity.UUID>;
  workspace: Nullable<Relation<Workspace>>;
  payer: Nullable<string>;
  total: number;
}

@queue()
export abstract class ReleasedAttachment {}

@queue()
export abstract class SearchIndexQueue {}

@tenant()
@erasureRoot({
  approval: "required",
  settleDelaySeconds: 30,
  retentionExempt: [
    {
      table: Receipt,
      anonymize: ["payer"],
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

@queue()
@erasure("work")
export abstract class ErasureWork {}
```

- **`@erasureRoot({ approval?, settleDelaySeconds?, retentionExempt? })`** marks
  a concrete DB table as an erasure root. Its primary key must be a single
  `UUID` or `Identity.UUID` column so the control tables and fence helper can
  key requests and leases uniformly.
  - `approval`: `"required"` (default) requires an explicit approval bound to
    the inventory SHA-256 digest before fencing starts. `"owner-automatic"`
    transitions directly from `inventoried` to `approved` for self-service
    subject deletion.
  - `settleDelaySeconds`: integer wait from `0` to `86400` (default `30` seconds)
    between `purging` completion and `verifying` so asynchronous caches,
    replicas and indexers can settle before final zero-residue verification.
  - `retentionExempt`: array of tables, or `{ table, anonymize? }` entries,
    declaring every reachable retention-bound table that must keep rows rather
    than delete them. During `purging` a kept row lets go of its parent, and the
    fields `anonymize` lists are set to null, so each of them is nullable.
    `check` refuses a kept table whose rows could not let go, since they would
    stop the purge for good: its relation to its parent is
    `Nullable<Relation<...>>`, and so is a relation to any other table the
    erasure deletes, which `anonymize` lists too unless it is
    `onDelete: "SET NULL"`. When the root is the `@tenant` table, a kept table is
    `@tenantGlobal()`, as `Receipt` is above: a tenant-scoped row always names
    its tenant. An `@accessLog` of such a database is `@tenantGlobal()` too, and
    then the erasure does not reach it.

  An erasure takes along every row whose `Relation` names an erased one, whatever
  its `onDelete` says. A plain ID that a foreign key holds
  ([`ForeignKey`](/superschematic/guides/database-tables/#a-plain-id-that-the-database-holds))
  does what its `onDelete` says, so a person's erasure takes along what they made
  only where the schema says so:
  - `CASCADE`: the row is erased.
  - `SET NULL`, `SET DEFAULT`: the row stays, and the database empties its ID.
  - `NO ACTION`, `RESTRICT`: the delete would be refused, so `check` asks for the
    table in `retentionExempt`, which empties the ID and keeps the row. The ID is
    `Nullable` then.

  `check` refuses one whose `value` only the fields of its `within` make unique,
  since the purge follows a link by one column.
- **`@erasure("requests" | "manifests" | "servingLeases" | "work")`** marks the
  four control tables of the pipeline. Leave each class empty; the loader fills
  all columns and indexes:
  - `requests`: request lifecycle (`id`, `rootType`, `rootId`, `stage`,
    `requestedBy`, `mediatingActor`, `inventoryDigest`, `approvedBy`,
    `approvedAt`, `leaseHolder`, `leaseGeneration`, `leaseExpiresAt`,
    `diagnostic`, `fenceWriters`, `createdAt`, `updatedAt`, `abortedAt`,
    `completedAt`) plus the
    partial unique index
    `UNIQUE (root_type, root_id) WHERE stage NOT IN ('aborted', 'deleted')`
    enforcing at most one active erasure per root.
  - `manifests`: bounded inventory chunks (`id`, `request`, `storeKind`,
    `chunkSeq`, `payload`, `chunkDigest`, `purgedAt`, `createdAt`).
  - `servingLeases`: short-TTL in-flight serving-write leases (`id`, `rootType`,
    `rootId`, `operation`, `holder`, `expiresAt`, `releasedAt`, `createdAt`)
    indexed on `(rootType, rootId, expiresAt)`.
  - `work`: a `@queue()` class of stage-execution work items.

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
| `submitErasure` | `POST /api/erasure/<root>` | Submit an idempotent erasure request (`requestId`, `rootId`, optional `mediatingActor`); answers `200` with its status |
| `erasureStatus` | `GET /api/erasure/<root>/{request}` | Read current stage, digest, approval and timestamps |
| `erasureInventory` | `GET /api/erasure/<root>/{request}/inventory` | Read chunk summary and `inventoryDigest` |
| `approveErasure` | `POST /api/erasure/<root>/{request}/approve` | Approve the inventory with this `inventoryDigest`, the first one or [a later one](#what-is-written-after-the-inventory) |
| `abortErasure` | `POST /api/erasure/<root>/{request}/abort` | Abort while reversible (`submitted` through `fenced`) |
| `drainErasure` | `POST /api/erasure/<root>/{request}/drain` | Advance as many stages as can proceed now and report the current status; call it again until the stage is `deleted` |

`@publicRoute` is refused on `@erasureOperations`. Use `@requirePermission`
(and optional per-operation `permissions` overrides) to restrict callers. A
request of one root is `404 not_found` on another root's routes, whose callers
may hold another permission.

A request records who submitted and who approved it when the caller's id is a
UUID, as a user's is. Another caller's id is not kept.

### Run the routes

The routes run on an erasure service. A server that a
[stack](/superschematic/guides/stacks/) generates builds it from the schema:
the control tables, and each root with the tables its graph reaches. It runs in
Go, TypeScript and Rust. You write no code for it unless a root owns something
outside its database.

The service runs on Postgres. No runtime has an erasure store for SQLite, so
`check` and `build` refuse an API with `@erasureOperations` whose database lists
`sqlite` first in `outputs.sql.dialects`, in every language.

#### Say how other stores are purged

The schema does not say where a row's objects, search documents and cached keys
are, so the implementation does. It sets up to three purgers, each of which
lists what a root owns and deletes it:

| Purger | Finds and deletes | Without it |
| --- | --- | --- |
| objects | objects in buckets | the server refuses to start when a root reaches `@attachments`, and otherwise leaves objects as they are |
| search | documents in a search service of your own | they are left; entries of the database's own search index go with their rows |
| memory store | keys in memory stores | they stay until they expire |

The objects purger is given the prefix `tenants/<id>/` for the `@tenant` table,
as a tenant's bucket names its objects, and `<root type in lowercase>/<id>/` for
any other root. The memory store purger is given `<id>:`. Each `<id>` is the
hyphenated UUID. When your names differ, ignore the prefix and find them by the
root, which each call is given too.

In TypeScript, export `erasureOptions`:

```ts
import { bucketObjectPurger } from '@superschematic/http-runtime';
import type { Deps } from '@schemas/app-api-api';

export const erasureOptions = (deps: Deps) => ({
  objects: bucketObjectPurger(deps.uploads),
});
```

In Go, set `Erasure` in what `New` returns:

```go
return api.Implementations{
	Erasure: api.ErasureOptions{
		Objects: &erasure.BucketObjectPurger{Bucket: deps.Uploads},
	},
}, nil
```

In Rust, implement `erasure` of the `Wire` trait, with a type of your own that
implements `ObjectPurger`:

```rust
impl Wire for AppApiWiring {
    fn erasure(&self) -> Result<ErasureOptions, BoxError> {
        Ok(ErasureOptions {
            objects: Some(Arc::new(self.uploads.clone())),
            ..ErasureOptions::default()
        })
    }
}
```

#### Build the service in a host of your own

A host you write, without a stack, passes the service itself:

- TypeScript: `erasureService(implementation, deps)` of the generated API
  package, as the router's `erasure`.
- Go: `NewErasure(handle, options)` of the generated API package, over a
  `*sql.DB`, as `Config.Erasure`.
- Rust: `erasure::service(&tables, options)` of the generated API crate, as the
  last argument of `Implementations::new`.

## Static `ErasureGraph` and retention checks

At schema load time, `internal/loader/erasure` derives a deterministic
`ErasureGraph` for every `@erasureRoot`:

1. **Reachability**: Breadth-first walk from the root across foreign keys
   (`Relation`), `@tenantScoped` tables (when the root is `@tenant`),
   `@attachments` sub-tables and bucket prefixes, `@references` sub-tables,
   `@versioned` history tables, `@versionGraph` companion tables, `@searchable`
   `search_index` entries, `@queue` tables and behavior sub-tables. A person
   is also reached where their id is a plain column (#1360): the record that a
   `@mentions` table's documents mention them, and, when the root reaches the
   `User` table, the `@invitations` they accepted and those addressed to the
   address they sign in with. The invitations they sent stay, as the rows they
   created do. The text of a document that mentions them stays as it is.
2. **Leaf-to-root ordering**: Kahn's topological sort orders tables from leaves
   back to the root so database deletion satisfies foreign-key constraints
   without relying on unbounded `ON DELETE CASCADE` lock chains. Nullable
   cycles are broken deterministically with a `detach` action (`SET NULL`
   before delete).
3. **Retention enforcement**: Every reachable table whose IR reports
   `TypeDef.RequiresRetention() == true` (`@accessLog`, including chained
   `@accessLog`, and `@auditChain` tables) must appear in `retentionExempt`
   with an anonymization strategy. Missing a retention-bound table fails
   `check` and `build` immediately instead of silently deleting compliance
   records at runtime.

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
  `purging` or `verifying`.
- `BEFORE INSERT / UPDATE / DELETE` triggers on the `@erasureRoot` table, every
  table whose rows the erasure deletes, however many relations away from the
  root, and `serving_write_lease`. They raise `ERRCODE = 'SSE01'` with message
  `root_fenced` whenever `erasure_is_root_fenced(...)` is true. A
  `retentionExempt` table has no trigger, so an access log still takes entries
  about a fenced root.
  The record that a `@mentions` table's documents mention a person has no
  trigger for that person, so nobody else's page is refused while they are
  erased. The `verifying` stage finds a mention written meanwhile.

For SQLite, `sqlgen` and `sqlmigrate` emit equivalent `BEFORE INSERT / UPDATE`
triggers using `RAISE(ABORT, 'root_fenced')` on the root and the tables that hold
its key, though no runtime has an erasure store that sets a fence there
([Run the routes](#run-the-routes)).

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
4. **Release**: Dropping or releasing the guard marks the lease released so a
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
   UUID. Repeating `(requestId, rootId)` returns `200` with the current stage;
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
   with `409 digest_mismatch`. What is written after the inventory needs
   [an approval of its own](#what-is-written-after-the-inventory).
4. **`fenced`**: Atomically activates the root fence. New writes, new grants
   and new `ServingWriteGuard` acquisitions fail immediately with `403
   root_fenced`.
5. **`drained`**: Reaps expired rows from `serving_write_lease` and waits until
   zero unexpired leases remain for `(rootType, rootId)`, and until every
   transaction has ended that was writing one of the root's tables when the
   fence went up, since its rows show only once it commits. `drainErasure`
   answers at once while it waits. Then lists the root's objects and rows again
   and compares them to the inventory. Aborting is still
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
   without repeating completed chunks. Before it deletes a table's rows it looks
   for rows that name them and that the inventory does not list, so a foreign
   key with `onDelete: "CASCADE"` erases nothing unapproved.
7. **`verifying`**: Once `settleDelaySeconds` have passed since the purge ended,
   re-scans every store (bucket prefix, search index, memory store prefix,
   database tables) to verify zero remaining rows, objects, search entries or
   keys. Objects and rows the inventory lists, and any search entries and memory
   store keys, are purged again, counted in the request's `diagnostic`, and the
   delay runs again before the next scan. A drain does not wait for the delay: until it has passed,
   `drainErasure` answers at once with the stage `verifying`, so call it again
   later to finish. Calling it early does not start the delay again.
8. **`deleted`**: Marks `completed_at` and leaves a permanent tombstone record
   while sibling roots remain completely untouched.

### What is written after the inventory

An approval covers the objects and rows its inventory lists, and the erasure
deletes no others. The root still takes writes between `inventoried` and
`fenced`, so there can be more of them by then. The executor looks for them
before `drained`, before it deletes the rows they name, and in `verifying`.
When it finds any:

1. It adds them to the inventory, which gets a new `inventoryDigest`, and takes
   back the approval. Nothing it found is deleted. `erasureStatus` shows no
   `approvedAt`, and a `diagnostic` that counts what was found, by store.
2. The request stays in its stage, and the root stays fenced. `drainErasure`
   answers with that stage and changes nothing.
3. Read `erasureInventory` again and approve the new digest. The next
   `drainErasure` goes on from there. In `fenced` you can abort instead, which
   restores writes. After that the first approval's deletes have started, and
   the erasure can only be finished.

A root with `approval: "owner-automatic"` approves the new inventory itself.

Rows of a `retentionExempt` table count too, since the erasure changes them. That
table takes writes while the root is fenced, so one that is written often can
need more than one new approval: approve and drain soon after reading the
inventory.

Search entries and memory store keys are the exception. The erasure deletes
every one it finds for the root, listed or not.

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
