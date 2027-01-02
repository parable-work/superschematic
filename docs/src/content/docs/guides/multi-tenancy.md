---
title: Multi-tenancy
description: "First-class row-level multi-tenancy across Go, TypeScript and Rust: @tenant, @tenantMembers, @tenantScoped, @tenantGlobal, opaque TenantContext, Postgres RLS, :tenant(alias) queries, PublicDeps, and tenant-isolated stores, buckets and queues."
sidebar:
  order: 4.6
---

Row-level multi-tenancy is a declaration in the schema, not a `WHERE tenant_id = ?`
filter you remember to write in every handler. You mark one DB table as the
table of tenants, mark which tables belong to a tenant or stay global, and
configure how each API resolves the active tenant. The compiler then adds
`tenant_id` columns, composite unique keys and same-tenant foreign keys,
PostgreSQL Row Level Security policies, opaque `TenantContext` guards,
per-tenant memberships and roles, tenant-isolated queues, buckets and memory
stores, and compile-time `PublicDeps` boundaries across Go, TypeScript and Rust.

## Schema authoring

### Declare the tenant tables in a DB schema

Import `@tenant`, `@tenantMembers`, `@tenantScoped` and `@tenantGlobal` from
`@superschematic/db`:

```ts
// schemas/services/saas-db/src/models.schema.ts
import { Contact, Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import {
  AutoGenerate,
  Relation,
  User,
  UserRole,
  index,
  key,
  tenant,
  tenantGlobal,
  tenantMembers,
  tenantScoped,
  unique,
} from "@superschematic/db";

@tenant({ hostField: "host" })
export abstract class Workspace {
  @key id: AutoGenerate<Identity.UUID>;
  @unique host: string;
  name: string;
}

@tenantMembers()
export abstract class WorkspaceMember {}

export abstract class Account implements User<{ login: "email"; name: "displayName" }> {
  @key id: AutoGenerate<Identity.UUID>;
  @unique email: Contact.Email;
  displayName: string;
}

export abstract class Role implements UserRole {
  @key id: AutoGenerate<Identity.UUID>;
  @unique name: string;
  permissions: string[];
}

@tenantGlobal()
export abstract class Currency {
  @key code: string;
  symbol: string;
}

@tenantScoped()
@index<Project>(["code", "slug"], { unique: true })
export abstract class Project {
  @key id: AutoGenerate<Identity.UUID>;
  @unique slug: string;
  code: string;
  title: string;
  owner: Relation<Account, { onDelete: "RESTRICT" }>;
}

@tenantScoped()
export abstract class Issue {
  @key id: AutoGenerate<Identity.UUID>;
  project: Relation<Project, { onDelete: "CASCADE" }>;
  parent: Nullable<Relation<Issue, { onDelete: "SET NULL" }>>;
  title: string;
}
```

- **`@tenant({ hostField? })`** marks the concrete DB table whose rows are
  tenants. A DB schema declares at most one `@tenant` table. Its primary key
  must be a single `UUID` or `Identity.UUID` column so PostgreSQL RLS policies
  can cast `current_setting('app.tenant_id', true)` to `uuid`. When `hostField`
  is set, it must name a string or string-backed scalar field on the class that
  is `@unique` or covered by a single-column unique `@index`.
- **`@tenantMembers()`** marks an empty DB class holding tenant memberships. A
  DB schema declares at most one. Leave the class empty: the loader fills `id`
  (`@key`), `tenant` (`tenant_id`, `Relation<Tenant, { onDelete: "CASCADE" }>`),
  `user` (`user_id`, `Relation<User, { onDelete: "CASCADE" }>` when the schema
  declares a `User` table, otherwise `Identity.UUID`), `createdAt`
  (`Temporal.DateTime`), `revokedAt` (`Nullable<Temporal.DateTime>`), a unique
  index on `(tenant, user)`, and an index on `(user)`.
  `@tenantMembers({ guests: true })` adds `guest`, a boolean that is false
  unless a write sets it. A [guest](/superschematic/guides/sharing/#guests) of a tenant sees the rows that
  name them, and none because it is for everyone.
- **`@tenantScoped()`** marks a DB table as row-level tenant-scoped. Every row
  belongs to one tenant and every query and write is bound to the active
  `TenantContext`.
- **`@tenantGlobal()`** marks a DB table as explicitly global when
  `tenancy.defaultScoped` is `true` in the DB service's config.

### Configure `tenancy` in `schema.config.ts`

A DB service sets `tenancy` to name its tenant table and optionally default all
user-authored tables to tenant-scoped:

```ts
// schemas/services/saas-db/schema.config.ts
import { SchemaKind, defineConfig } from "@superschematic/schema-config";

export default defineConfig({
  name: "saas-db",
  kind: SchemaKind.DB,
  tenancy: {
    table: "Workspace",
    defaultScoped: true,
  },
  outputs: {
    sql: { dialects: ["postgres", "sqlite"] },
    types: { go: { enabled: true }, typescript: { enabled: true }, rust: { enabled: true } },
    orm: { enabled: true },
  },
});
```

With `defaultScoped: true`, every plain DB table becomes `@tenantScoped()`
unless it is marked `@tenantGlobal()`, `@tenant`, `@tenantMembers`, or belongs
to the global identity tables (`User`, `Session`, `UserCredential`,
`UserApiKey`, `UserExternalIdentity`, `UserRole`, and OAuth tables). The `oidc`
provider's [`users = "directory"`](/superschematic/guides/oidc/#sync-the-issuers-directory)
is refused in a schema with a `@tenant` table. Queues also default to
tenant-scoped when `defaultScoped: true` unless marked `@tenantGlobal()`.

A table that `@seedRows` seeds holds rows of the deployment, which the
migration writes with no tenant, so mark it `@tenantGlobal()`: a seeded table
that `defaultScoped` (or `@tenantScoped()`) makes tenant-scoped is refused at
load time, since its `tenant_id` column takes no row without a tenant.

The reserved idempotency keys table (`implements IdempotencyKeys`) is a plain
table, so `defaultScoped: true` scopes it as any other: each server's store
writes the request's tenant in its rows and names it in every statement, so
the same caller's same `Idempotency-Key` at a second tenant runs, and is kept,
apart from the first.

The MCP event tables are plain tables too: `defaultScoped: true` scopes
`@mcpEvents("log")` and `@mcpEvents("subscriptions")` as any other table, and
`@queue() @mcpEvents("deliveries")` as any other queue. The TypeScript, Go
and Rust event stores name the tenant in every statement on them. An event is logged in the
tenant of the row it is about, a subscription is kept in its subscriber's
tenant, a reader polls and streams its own tenant's events, and a webhook goes
to the subscriptions of the event's tenant alone. Each tenant's log numbers
its events from 1, so a cursor is a tenant's
([MCP Events](/superschematic/reference/mcp-tools/#mcp-events-iomodelcontextprotocolevents-sep-3415)).

The MCP task tables are plain tables as well: `defaultScoped: true` scopes
`@mcpTasks("tasks")` as any other table and `@queue() @mcpTasks("work")` as
any other queue. The TypeScript, Go and Rust task stores name the tenant in
every statement on them. A task is kept in the tenant of the `tools/call`
that made it. `tasks/get`, `tasks/update` and `tasks/cancel` find it at that
tenant's host alone. Its worker runs it in that tenant, as its caller with
the roles the caller holds there. A task whose tenant is gone, or whose
caller has left the tenant, fails and runs nothing. Leave the work queue
tenant-scoped: its message carries the tenant to the worker
([Tasks on a tenant-scoped database](/superschematic/reference/mcp-tools/#tasks-on-a-tenant-scoped-database)).

An API service sets `tenancy` to choose how incoming requests resolve the
active tenant:

```ts
// schemas/services/saas-api/schema.config.ts
import { SchemaKind, defineConfig } from "@superschematic/schema-config";
import { SaasDb } from "@acme/saas-db";

export default defineConfig({
  name: "saas-api",
  kind: SchemaKind.API,
  authDb: SaasDb,
  dependencies: [SaasDb],
  tenancy: {
    resolve: "host",
    failClosedOnUnknownHost: true,
  },
  outputs: {
    api: { enabled: true, language: "TYPESCRIPT", mcp: true },
    types: { typescript: { enabled: true } },
  },
});
```

| Service | Option | Meaning |
| --- | --- | --- |
| DB | `table` | Names the DB schema's `@tenant` table; checked against the `@tenant` class at load time. |
| DB | `defaultScoped` | When `true`, DB tables and `@queue` classes default to tenant-scoped unless marked `@tenantGlobal()`, `@tenant`, `@tenantMembers`, or global identity tables. |
| API | `resolve` | Required on an API `tenancy` block: `"host"` (HTTP `Host` header), `"path-prefix"` (leading URL path segment), or `"issuer-claim"` (verified identity token claim). |
| API | `failClosedOnUnknownHost` | When `true` (the default when omitted), requests that do not resolve to a known tenant fail closed with a uniform RFC 9457 `404` before authentication, routing or MCP. |
| API | `issuerClaim` | Token claim name used when `resolve` is `"issuer-claim"`; defaults to `"tenant_id"`. Refused for other `resolve` modes. |

### Load-time verification rules

`superschematic check` and `superschematic build` reject misconfigured tenancy
before any SQL or code is emitted:

- A DB schema using `@tenantMembers`, `@tenantScoped`, or `tenancy` must declare
  exactly one `@tenant` table, and at most one `@tenantMembers` table.
- `@tenant`, `@tenantMembers`, `@tenantScoped`, and `@tenantGlobal` are mutually
  exclusive on one class, and `@tenant` / `@tenantMembers` cannot be combined
  with `@accessGrants`, `@accessLog`, `@team`, or `@teamMembers` (`@tenantMembers`
  also takes no `@audience`).
- A non-tenant-scoped (global) table cannot hold a foreign key pointing into a
  `@tenantScoped` table. Either mark the referencing table `@tenantScoped()` or
  remove the cross-tenant relation.
- When `@tenantMembers` or `UserRole` is declared alongside tenancy, the `User`
  table must stay global so a single user account can belong to multiple tenants.
- An API declaring `tenancy` must depend on a DB service (or `authDb`) with a
  `@tenant` table. Setting `resolve: "host"` requires `@tenant({ hostField })`
  on that table.
- `@seedRows` on a tenant-scoped table is refused; mark the table
  `@tenantGlobal()` to seed it. The message says when `tenancy.defaultScoped`
  made the table tenant-scoped.
- A `@tableOperation` over the `@tenantMembers` table takes the membership's
  tenant from the request: a body or a path that names `tenantId` is refused,
  and the API must declare `tenancy`.

## Opaque `TenantContext` and resolution middleware

A tenant scope can never be parsed from a request body, query string, or
untrusted client header. Every runtime represents the active tenant as an
opaque, non-deserializable `TenantContext`:

| Runtime | Type and ambient propagation | Unforgeability guarantees | Trusted constructors |
| --- | --- | --- | --- |
| Go | `tenancy.Context` in `context.Context` via `tenancy.WithContext` / `tenancy.FromContext` | Unexported fields; `UnmarshalJSON` and `UnmarshalText` unconditionally return `tenancy.ErrCannotDeserialize` | `tenancy.Middleware`, `tenancy.RestoreForWorker`, `tenancy.NewForTest` |
| TypeScript | `TenantContext` in `AsyncLocalStorage` via `withTenant` / `currentTenant` | Private `Symbol` brand and internal constructor token; `toJSON()` throws `TypeError` | `tenantMiddleware`, `restoreWorkerTenantContext`, `createTestTenantContext` |
| Rust | `TenantContext` in HTTP `Extensions` and Tokio task-local via `scope_tenant` / `current_tenant` | Implements neither `serde::Deserialize` nor `serde::Serialize`, nor `From<String>`, `From<Uuid>` or `FromStr`; no public `new` | `TenantLayer` / `TenantMiddleware`, `TenantContext::restore_for_worker`, `TenantContext::for_test` |

Every constructor validates the tenant identifier (`CheckTenantID` /
`checkTenantId` / `check_tenant_id`): 1 to 128 bytes of valid UTF-8, with no
control bytes (`< 0x20` or `0x7f`), no whitespace, no path separators or
traversal (`/`, `\`, `.`, `..`), and no memory-store delimiter characters (`:`,
`*`, `?`, `[`, `]`, `@`).

The generated API router mounts the tenant-resolution middleware first: before
CORS, OpenAPI, authentication, rate limiting, route dispatch, and MCP. By
default it skips `/healthz` and `/readyz` so health probes succeed without a
tenant host.

- **`host`**: normalizes the HTTP `Host` header (trims, lowercases, strips
  `:port` and trailing dot, rejects malformed hosts) and looks it up against the
  `@tenant` table's `hostField`.
- **`path-prefix`**: extracts the leading tenant key segment (in Go under
  `PathPrefixBase`, defaulting to `"/t/"`, and strips the prefix before
  routing; in TypeScript and Rust from the first path segment) and resolves it
  via the key lookup.
- **`issuer-claim`**: reads the named claim (default `"tenant_id"`) through the
  server's verified claim extractor and optionally verifies it against the
  tenant lookup.

When `failClosedOnUnknownHost` is `true` (the default), any request for an
unknown host or tenant receives a uniform RFC 9457 `404 not_found` response
whether it targets a `@publicRoute`, an authenticated endpoint, or `/api/mcp`.

### Host storage and lookup caching

Store DNS host names in lowercase without a port or a trailing dot. Generated
Go, TypeScript and Rust servers that resolve tenants directly from the database
compare the normalized request host to the stored value with an equality
predicate. An ordinary index on the host column can serve this lookup.
Identity-backed SQL stores continue to compare hosts case-insensitively.

Before deploying an updated Rust server, check for rows whose hosts would
coincide after normalization. Resolve any conflicts before normalizing existing
values. A direct lookup previously matched a mixed-case stored host and can now
return an unknown tenant for it.

For direct lookups each Rust API caches host and path-key results separately
per database, with up to 512 entries per lookup. A match lasts up to two
seconds and a miss up to 500 milliseconds. Database errors are never cached.
Allow existing matches to expire on all replicas before assigning a removed
host or key to another tenant.

## Database schema guarantees

### Automatic `tenant_id`, composite keys, and same-tenant foreign keys

For every `@tenantScoped` table, `sqlgen` emits:

- **Tenant column**: `"tenant_id" UUID NOT NULL` (on SQLite, `TEXT NOT NULL`).
- **Composite unique constraints and indexes**:
  - `UNIQUE ("tenant_id", id)` alongside the primary key so composite foreign
    keys can target the table.
  - Every `@unique` column becomes `UNIQUE ("tenant_id", col)`.
  - Every unique `@index` (including unique expression indexes) leads with
    `"tenant_id"`, for example
    `CREATE UNIQUE INDEX uq_project_slug_lower ON project USING BTREE ("tenant_id", (lower(slug)));`.
    Two tenants can store the exact same slug or code without colliding, while
    duplicates within the same tenant are still refused.
  - Non-unique indexes keep their declared columns.
- **Composite same-tenant foreign keys**:
  - A `Relation` (or `HasMany` inverse) between two `@tenantScoped` tables
    compiles to `FOREIGN KEY ("tenant_id", project_id) REFERENCES project("tenant_id", id)`.
    The database itself makes cross-tenant foreign-key references impossible.
  - For a nullable relation with `onDelete: "SET NULL"`, PostgreSQL uses
    PostgreSQL 15+ column-list syntax:
    `FOREIGN KEY ("tenant_id", parent_id) REFERENCES issue("tenant_id", id) ON DELETE SET NULL ("parent_id")`,
    so deleting a parent clears `parent_id` without attempting to null out
    `tenant_id`.
  - Because SQLite does not support column-list `ON DELETE SET NULL`, the SQLite
    generator emits a single-column `ON DELETE SET NULL` foreign key paired with
    `BEFORE INSERT` and `BEFORE UPDATE` triggers
    (`trg_<table>_<col>_same_tenant_insert` and `_update`) that abort with
    `cross-tenant foreign key violation` if the referenced row belongs to
    another tenant.
  - A relation from a `@tenantScoped` table to a `@tenantGlobal` table (such as
    `User`) remains a standard single-column foreign key.
  - `@manyToMany` join tables between scoped tables get `"tenant_id"`,
    `PRIMARY KEY ("tenant_id", left_id, right_id)`, a foreign key to the
    `@tenant` table, and composite foreign keys to both sides.
- **Composite primary keys on shared behavior tables**: shared behavior tables
  that key by a logical key rather than a parent row id (such as `Numbering`
  counts) receive `PRIMARY KEY ("tenant_id", "key")` in both PostgreSQL and
  SQLite so each tenant counts independently.

### Companion and feature tables

The tenancy expander propagates `TenantScoped` automatically to generated
companion and feature tables whenever their parent or source table is
tenant-scoped:

| Feature | Tenant-scoped tables and triggers |
| --- | --- |
| `@versioned` | `<table>_history` includes `"tenant_id"`, tenant-prefixed indexes `("tenant_id", id, _version)` and `("tenant_id", id, recorded_at)`, and capture triggers recording `NEW."tenant_id"` / `OLD."tenant_id"`. |
| `@versionGraph` | If the root or any `@graphMember` is tenant-scoped, generated `Ref`, `Commit`, `Patch`, `Release`, `SnapshotEntry`, and `<Member>Released` tables are tenant-scoped. |
| `@attachments` | `<table>_attachments` is tenant-scoped, and release triggers enqueue `o."tenant_id"` onto the release queue. |
| `@references` | `<table>_references` is tenant-scoped, and clear triggers match `r."tenant_id" = o."tenant_id"` and enqueue `tenant_id` on the cleared queue. |
| `@searchable` | `search_index` is tenant-scoped when any `@searchable` table is scoped; triggers filter `DELETE FROM search_index WHERE "tenant_id" = OLD."tenant_id"` and enqueue `NEW."tenant_id"`. |
| `@shareLinks`, `@invitations`, `@mentions` | The links, the invitations and `<table>_mentioned_people` are tenant-scoped, so a link opens a row only in a request of its own tenant. |
| `@accessGrants`, `@accessLog`, `@team`, `@teamMembers` | Automatically tenant-scoped when the DB declares a `@tenant` table; team-member check/clear triggers and `@audience` inheritance triggers/cascades filter by `"tenant_id"`. |
| Behavior sub-tables and queues | Behavior sub-tables, shared behavior tables, and behavior deadline/change/event queues inherit tenancy from their owning table; change and target-change triggers stamp `"tenant_id"`. |
| `@queue` | Behavior queues follow their owning table; user-defined queues are tenant-scoped when marked `@tenantScoped()` or when `tenancy.defaultScoped` is `true` (unless marked `@tenantGlobal()`). |
| `UserRoleGrant`, `UserRoleProposal` | Tenant-scoped whenever the DB declares `@tenant` or `@tenantMembers`, while `User`, `Session`, `UserCredential`, `UserApiKey`, `UserRole`, and OAuth tables remain global. |

## Defense-in-depth PostgreSQL Row Level Security

Application-level `WHERE "tenant_id" = $n` predicates are backed by PostgreSQL
Row Level Security on every `@tenantScoped` table (entity tables, join tables,
history tables, queue tables, companion tables, and role-grant tables):

```sql
ALTER TABLE "project" ENABLE ROW LEVEL SECURITY;
ALTER TABLE "project" FORCE ROW LEVEL SECURITY;
CREATE POLICY "project_tenant_isolation" ON "project"
  USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
```

- `FORCE ROW LEVEL SECURITY` enforces the policy even when the application
  connects as the table owner.
- Non-scoped tables (`@tenant`, `@tenantMembers`, and `@tenantGlobal`) never
  enable RLS.
- On every PostgreSQL query or transaction against a scoped table, the generated
  ORMs in Go, TypeScript, and Rust run inside a transaction and execute
  transaction-local session settings:
  - Normal tenant operations: `SELECT set_config('app.tenant_id', $1, true)`
    (equivalent to `SET LOCAL app.tenant_id = ...`).
  - System bypass operations (`asSystem()` in TypeScript, `orm.AsSystem(ctx)` in
    Go, system bypass in Rust): `SELECT set_config('app.tenant_bypass', 'on', true)`.
- Because the third argument to `set_config` is `true` (`SET LOCAL`), PostgreSQL
  clears the setting automatically when the transaction commits or rolls back.
  A pooled connection returned to `pgxpool`, `pg`, `deadpool_postgres`, or
  Hyperdrive never leaks one tenant's setting into another request.
- In TypeScript, `teamAuthenticator` and `moderationAuthenticator` read a
  caller's teams and restrictions in the tenant the request resolved, which
  the tenant middleware does before authentication. With no tenant resolved
  they find none, and never bypass the policies: a caller is not held to
  another tenant's restriction.
- In Rust, `TeamAuthenticator`, `ModerationAuthenticator` and
  `GrantAuthenticator` do the same, in the tenant on the request's `Parts`: a
  grant's token is refused in any tenant but the grant's. The access log's
  entry, the calendar's routes and its MCP tool run in that tenant too, so a
  calendar feed's URL is one of its own tenant's host. So do the search
  routes and MCP tools, over a database and over an environment's index that
  is a tenant's, and the list of active grants, each of which refuses a
  request with no tenant. An agent run's token is the run's in its own tenant
  alone, and the notifier reads whether a principal reads a row in the
  tenant of the dispatch message or the request. A `TeamReader` or
  `RestrictionReader` of your own that reads a tenant's rows implements
  `teams_in` or `active_restriction_in`, which take the tenant; the default
  of each calls the method without it.
- In Go, `moderation.Authenticator` over `moderation.NewORMRestrictions(db,
  table)` holds a caller to the restrictions of the tenant the request
  resolved, or of the one `db` is bound to with `db.InTenant(tc)`, and to none
  with no tenant. A raw statement of your own over a tenant's rows runs in
  `WithinTenant`, a method of the generated `*orm.Database`: it opens a
  transaction that names the tenant to the policies, which `Query`, on the
  pool, does not.
- In Go, `session.TeamAuthenticator` puts on a caller the teams of that same
  tenant, and none with no tenant or with only a system bypass. The generated
  `Teams` method it calls names the tenant in its statement and to the
  policies, and so does the read of a webhook subscriber's teams by the MCP
  event bridge. A cache, with `TeamAuthenticatorWithTTL` or
  `TeamAuthenticatorWithCache`, keeps each tenant's teams apart: it goes by
  the tenant of the request's context, or by what `TeamsTenant` answers for a
  `TeamAuthority` that implements `access.TenantTeamAuthority`, as the
  generated databases do.
- In Rust, `Notifier`, its push devices, `Agents` and `Inbound` read and write
  their own tables (notices, deliveries, channel identities, runs, messages
  and the rest) in the task's tenant when those tables are `@tenantScoped`.
  `TenantLayer` sets it for a request and a queue's worker for a message; in a
  task of your own, use `scope_tenant`. With no tenant a read finds nothing or
  is refused and a write is refused, so run a periodic job such as
  `Notifier::prune` once in each tenant.
- A login that is an email address is its user's email channel identity. When
  the `@channelIdentities` table is `@tenantScoped`, the identity store writes
  and reads that row in the request's tenant, in Go, TypeScript and Rust. A
  registration, a user the directory creates or `changeLogin` in no tenant, or
  under a system bypass, answers 403 and changes nothing, so resolve the tenant
  before the identity routes and the SCIM routes. A sign-in in no tenant passes
  and writes no row; the user's next sign-in in a tenant writes theirs there,
  and after a changed login replaces the old address in that tenant.
- A role grant and a role proposal are a tenant's rows, while a user and a role
  are every tenant's. The identity store writes and reads both in the request's
  tenant, in Go, TypeScript and Rust, so a user holds in each tenant only the
  roles granted there, and a proposal is listed, approved and denied only where
  it was opened. In no tenant the store refuses with 403 to grant or revoke a
  role, to open or decide a proposal, to register a user with `defaultRoles` or
  `firstUser`, and to read a user with their roles, a signed-in caller's
  included.
- In Rust, the copy into an environment's search index that is a tenant's
  writes each row's `tenant_id`. `index_environment_search` takes the task's
  tenant, else the tenant of the source's row. `reindex_environment_search`
  covers the task's tenant, else each tenant the source's index holds a row
  of. A tenant with no row left in the source keeps its stale rows until a
  reindex runs in that tenant.

SQLite has no Row Level Security, so there the predicates are all that keeps
one tenant's rows from another. On a SQLite file the Rust runtime's own
statements name the tenant themselves, with the same answers: a caller's
teams, restrictions and grants, the access log's entry, and the calendar's
routes, MCP tool and occurrences. The search route, its MCP tool and the list
of active grants run in that tenant too, and refuse a request with none.
`SqliteModerationService` runs a report, the queue and a decision in the
tenant `TenantLayer` or `scope_tenant` set, and answers 403 with none; it
tells a tenant's table by its `tenant_id` column.
`PostgresModerationService` does the same on Postgres, where its statements
name the tenant beside the policies.

The Go ORM's `Teams` and `moderation.NewORMRestrictions` name the tenant on
SQLite too, with the same answers.

Go's `moderation.Service` runs a report, the queue and a decision in the tenant
of its `context.Context`, on SQLite and on Postgres, and answers 403 with none,
or with only a system bypass. Its statements name the tenant beside the
policies, so it holds under a role that bypasses them, and it too tells a
tenant's table by its `tenant_id` column. Give it the server's `*sql.DB`: it
needs no handle bound to a tenant.

### Fail-closed ORM operations and explicit scoping

Every repository read, list, update, delete, upsert, and declared query on a
`@tenantScoped` table fails closed when no `TenantContext` is active:

- **Go**: returns `orm.ErrNoTenantInContext`. Pass a `context.Context` carrying
  `tenancy.WithContext(ctx, tc)` or create a scoped database handle with
  `db.InTenant(tc)`.
- **TypeScript**: throws `NoTenantError`. Run inside `tenantMiddleware` /
  `withTenant(tc, fn)` or bind a scoped handle with `orm.inTenant(tc)`.
- **Rust**: returns a tenant-missing error. Run inside `TenantLayer` /
  `scope_tenant(tc, fut)` or bind with `.in_tenant(tc)`.

A table that composes behaviors keeps to its tenant the same way in the Go,
TypeScript and Rust ORMs. A behavior's operation of a row
(`orm.order.status.transition(id, ...)`), and the update and the delete the
behaviors' core runs, answer the tenant the row is in. For another tenant the
row is not found, in the words of a key no row holds, and nothing is written.
With no `TenantContext` the call fails closed as a read does. In the TypeScript
and Rust ORMs a merge (`orm.label.mergeInto({ from, into })`, Rust's
`merge_into`) is held the same way: both rows are the active tenant's, or the
merge is not found.

The behaviors' core reads and writes through a store of its own, and that
store keeps to the tenant too, so isolation does not rest on RLS alone
(#1087): it holds under a role that bypasses RLS, such as a superuser, and
on SQLite, which has none. The layout the generator writes lists
`tenantTables`: every `@tenantScoped` table, its behavior sub-tables, the
shared behavior tables, the behavior queues and the tenant-scoped identity
tables. The store wraps each statement that touches one of them:

- An insert stamps `tenant_id`, and an update, a delete, a select, a join
  and a subquery filter by it, a `WHERE` body parenthesized so an `OR` in
  it cannot widen the filter.
- On Postgres an advisory lock's key is prefixed with the tenant, so two
  tenants never wait on each other's locks.
- With no active tenant the statement fails closed (`NoTenantError` in
  TypeScript). Under system bypass reads, updates and deletes run unscoped;
  an insert still needs a tenant.

TypeScript wraps the Postgres and SQLite/D1 stores in `tenantRulesStore`,
Go uses `NewTenantStore` of `runtime/rules/go/postgres` and `.../sqlite`, and
the Rust adapter takes the scope through `Host::with_tenant`,
`with_tenant_bypass` or `with_tenant_scope`. A generated server, worker and
ORM session pass the request's or the claimed message's tenant.

System bypass (`AsSystem(ctx)` in Go, `orm.asSystem()` / `withSystemBypass` in
TypeScript) allows cross-tenant reads, updates, and deletes for trusted
internal jobs or lookups. Inserts into `@tenantScoped` tables still require an
explicit `TenantContext` even under system bypass so no row can ever be written
without a tenant.

## Declared queries with `:tenant(alias)`

Any `@query` that reads a `@tenantScoped` table (or a `@projection` view over
one) must place `:tenant(alias)` in its `WHERE` or `JOIN ... ON` clause for
every scoped table reference, where `alias` is the table's SQL alias (or table
name when unaliased):

```ts
@query<FindProjectParams, ProjectRow>({
  name: "findProjectBySlug",
  sql: `SELECT p.id, p.slug, p.title
    FROM project p
    WHERE :tenant(p) AND p.slug = :slug`,
  returns: "optional",
})
export abstract class FindProjectBySlug {}
```

- Both `superschematic check` and `superschematic queries verify` refuse a
  query that references a `@tenantScoped` table (or a projection over one)
  without a matching `:tenant(alias)` mark, and refuse a `:tenant(alias)` mark
  whose alias does not match a scoped reference.
- During `superschematic queries verify`, each `:tenant(alias)` mark prepares as
  `alias."tenant_id" IS NOT NULL` so PostgreSQL checks the alias and column
  without shifting parameter positions.
- At runtime, the Go, TypeScript, and Rust ORMs expand `:tenant(alias)` to the
  active tenant filter (`alias."tenant_id" = $n` on Postgres, `?n` on SQLite),
  fail closed if no tenant is active, and expand to `TRUE` under system bypass.
- See [Declared queries](/superschematic/reference/declared-queries/#a-query-of-a-tenantscoped-table)
  for projection-view rules and details.

## Per-tenant membership and roles

When a database combines `@tenant` and `@tenantMembers()` with the core user
model (`implements User`, `implements UserRole`):

- **`User`, `Session`, `UserCredential`, and `UserApiKey` stay global.** A
  person signs in once with one email and password and holds one session token
  or cookie that can be presented across workspaces.
- **`UserRoleGrant` is tenant-scoped.** The same user can hold `admin` in
  Workspace Alpha and `viewer` in Workspace Beta. Calling `UserRoles` or
  `GrantRole` without an active `TenantContext` fails closed.
- **Membership is checked on every request.** After resolving the active tenant
  and verifying the session or API key, the identity runtime checks that the
  user has an active row in `@tenantMembers` (`revoked_at IS NULL`) for that
  tenant and loads only that tenant's `UserRoleGrant` permissions.
- **Immediate revocation without disturbing other workspaces.** Setting
  `revokedAt` on a user's `@tenantMembers` row immediately rejects both session
  tokens and API keys for that tenant with `403 forbidden`. The server does not
  clear the global session cookie, and requests from the same session to other
  workspaces where membership is still active continue to succeed.
- **An invitation makes a guest.** Somebody who is invited to a row of a tenant
  they are no member of joins it as a guest, once their address is confirmed
  ([Invite somebody](/superschematic/guides/sharing/#invite-somebody)). A membership with `revokedAt` set
  is not brought back.
- **A share link needs no membership, and gives none.** A signed-in person who
  is no member gets `403` with a link too. Send the link with no credential.

### The first administrator of a tenant

`superschematic identity bootstrap --tenant <key>` creates a tenant's first
administrator: it grants the role in the tenant with that key, whose row must
exist, and refuses once the tenant has a role grant. See
[the command](/superschematic/reference/cli/#identity-bootstrap-db-service-dir).
A registration under
[`firstUser`](/superschematic/guides/users-and-sessions/#approve-new-users)
does the same for the first person who registers in a tenant with no role
grant, in Go, TypeScript and Rust.

When the database declares `@tenantMembers`, both also make the administrator
a member of the tenant, never a guest, in the same transaction, so their first
request there is served. Nobody else who registers becomes a member.

Under `firstUser` the administrator of a new tenant is whoever registers first
at its host, a stranger included. When people you do not know can reach that
host, leave `firstUser` out and create each tenant's administrator with the
command.

### Managing memberships from an API

An API's `@source` views of the `@tenantMembers` class see the fields the
loader fills (`id`, `userId`, `createdAt`, `revokedAt`), so `@tableOperation`
lists, creates and updates its rows. The membership's tenant is the request's,
as the tenancy step resolved it: a create writes it, and a list, a read, an
update and a delete keep to the request's tenant's rows, so another tenant's
membership answers `404`. No view may name `tenantId`, in a body or a path.

```ts
// schemas/services/saas-api/src/members.schema.ts
@source(WorkspaceMember)
export class MemberView {
  id: Identity.UUID;
  userId: Identity.UUID;
  createdAt: Temporal.DateTime;
  revokedAt: Nullable<Temporal.DateTime>;
}

@source(WorkspaceMember)
export class AddMemberInput {
  userId: Identity.UUID;
}

@source(WorkspaceMember)
export class EndMembershipInput {
  revokedAt?: Nullable<Temporal.DateTime>;
}

export class Members extends Authenticated {
  @rest(HttpMethod.GET, "members")
  @requirePermission(["users.read"])
  @paginated({ defaultLimit: 100, maxLimit: 500 })
  @tableOperation()
  listMembers(): MemberView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "members")
  @requirePermission(["users.write"])
  @tableOperation()
  addMember(input: AddMemberInput): MemberView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "members/{id}")
  @requirePermission(["users.write"])
  @tableOperation()
  endMembership(id: Identity.UUID, input: EndMembershipInput): MemberView {
    throw new Error("schema declaration only");
  }
}
```

### A tenant's first member

The identity runtime answers every request of a user who is no member of the
request's tenant `403`, so nobody can call `addMember` at a tenant that has no
member yet. A person who registers at a tenant's host has a user account and
no membership, unless `firstUser` makes them the tenant's first administrator.
The first member is that administrator, whom `identity bootstrap --tenant` or
`firstUser` creates with their membership
([above](#the-first-administrator-of-a-tenant)).

Both create a new user. To give a new tenant to somebody who has an account
already, whatever creates the tenant writes the rows: a provisioning job,
worker or operator script that inserts the `@tenant` row, its first
`@tenantMembers` row and that member's `UserRoleGrant` together, in the new
tenant (on PostgreSQL, in a transaction that sets `app.tenant_id` to the new
tenant's id, or as a role that bypasses row-level security).

From then on, a member who holds the permission adds and removes members
through the API, as above.

## Tenant-isolated `MemoryStore` and `Bucket`

### `MemoryStore` namespacing

Shared caches, counters, claims, sets, and pub/sub channels are isolated per
tenant under the prefix `{store}@{tenant}:<name>`. A custom backend that takes
no prefix is handed each name as `@<tenant>:<name>`. No declaration's name can
open with `@`, so a tenant's names stay apart from the names outside every
tenant whatever the tenant is called, and a backend that writes its names with
the runtime's helper (`memorystore.FullName` in Go, `formatMemoryStoreKey` in
TypeScript, `memorystore::full_name` in Rust) writes the same
`{store}@{tenant}:<name>`:

- **Go**: `memorystore.ForTenant(store, tc)` or `memorystore.ForContext(ctx, store)`.
  `KeyForTenant`, `ChannelForTenant` and `MemberSetForTenant`, which a generated
  definition's `ForTenant` calls, scope one key, channel or set for a caller
  that holds the shared store: each names what the tenant's view names.
- **TypeScript**: `tenantMemoryStore(store, tc)` from `@superschematic/http-runtime`,
  or the generated API helpers `memoryStoreFor(store, tenant?)` and
  `memoryStoresFor(deps, tenant?)`.
- **Rust**: `memorystore::for_tenant(store, tc)` (`TenantMemoryStore`).

Tenant IDs and segments containing reserved delimiters (`:`, `*`, `?`, `[`, `]`,
`@`, `\`) or control characters are rejected, preventing cross-tenant key
spoofing or pattern escape.

### `Bucket` prefixing and traversal rejection

Object storage is isolated per tenant by prefixing every object key with
`tenants/<tenantId>/` (and `tenants/<tenantId>/sha256/<hex>` for
`contentAddressed: true` buckets):

- **Go**: `bucket.ForTenant(b, tc)`, `bucket.ForContext(ctx, b)`,
  `bucket.ForTenantContent(cb, tc)`, and `bucket.ForContextContent(ctx, cb)`.
- **TypeScript**: `tenantBucket(b, tc)` from `@superschematic/http-runtime`, or
  the generated API helpers `bucketFor(bucket, tenant?)` and
  `bucketsFor(deps, tenant?)`.
- **Rust**: `TenantBucket::new(b, tc)`.

Every read, write, delete, list, and signed URL operation validates the caller's
relative object name and rejects empty names (for non-list calls), leading or
trailing slashes, `.` or `..` segments, backslashes, control/NUL bytes, and
oversized keys. Returned object names and list results strip the
`tenants/<tenantId>/` prefix, and not-found errors never leak the internal
tenant prefix.

## `PublicDeps` on `@publicRoute`

On a multi-tenant API, operation sets whose routes are all `@publicRoute`
receive `PublicDeps` instead of `Deps`:

- `PublicDeps` intentionally omits `db`, `orm`, buckets, and memory stores at
  both compile time and runtime (`publicDepsOf(deps)` in TypeScript,
  `deps.Public()` in Go, `deps.public_deps()` in Rust). An unauthenticated
  public handler cannot accidentally compile against or reach `@tenantScoped`
  tables.
- When a public route genuinely needs to read or write `@tenantGlobal` tables
  (for example, a public status banner, catalog, or signup flow), opt in on the
  decorator:

```ts
export abstract class PublicInfo {
  @rest(HttpMethod.GET, "/public/status")
  @publicRoute({ allowTenantGlobalDb: true })
  getStatus(): StatusView {
    throw new Error("schema declaration only");
  }
}
```

When any `@publicRoute` sets `allowTenantGlobalDb: true`, `PublicDeps` gains a
restricted global-only handle exposing strictly `@tenantGlobal` tables (never
`@tenantScoped` tables and never raw SQL):

| Language | Field on `PublicDeps` | Exposed repositories |
| --- | --- | --- |
| TypeScript | `deps.globalOrm` | `Pick<Orm, ...>` containing only `@tenantGlobal` table repositories |
| Go | `deps.GlobalDB` | `GlobalDB` interface with `Get<Table>Repository()` only for `@tenantGlobal` tables |
| Rust | `deps.global_db` | `PublicGlobalDb` / `PublicGlobalConn` restricted strictly to `@tenantGlobal` tables |

## Queues and workers

Tenant-scoped `@queue` tables (explicit `@tenantScoped()`, `defaultScoped: true`
queues, and behavior queues of scoped tables) carry `"tenant_id" UUID NOT NULL`
with a foreign key to the `@tenant` table:

- **Enqueueing**: enqueueing from application code requires an active
  `TenantContext` (otherwise it fails closed) and stamps `"tenant_id"`. Triggers
  for `@enqueueOnChange`, `@attachments`, `@searchable`, `@references`, and
  behavior change queues stamp `NEW."tenant_id"` / `OLD."tenant_id"`
  automatically. Queue deduplication and serialization indexes (`onDuplicate`,
  `serialize`) are prefixed with `"tenant_id"` so keys are isolated per tenant.
- **Single-tenant claim batches**: a worker's `claim(n, lease)` query restricts
  every batch to a single tenant (`tenant_id IS NOT DISTINCT FROM (SELECT tenant_id ...)`
  on PostgreSQL; `IS` on SQLite) so one claimed batch never interleaves
  messages from different tenants. Each claimed message carries its `tenant_id`.
- **Automatic tenant restoration**: generated `@worker` and `@behaviorWorker`
  runners across Go, TypeScript, and Rust restore an opaque `TenantContext` from
  each claimed message via `RestoreForWorker` / `restoreWorkerTenantContext` /
  `TenantContext::restore_for_worker` and execute the handler (and behavior
  deadlines, changes, and events) inside that tenant context. On PostgreSQL,
  claim and lifecycle statements run in short transactions with `SET LOCAL`
  bypass so RLS stays enforced with zero connection-pool leakage.

### Jobs

A `@job` runs with no tenant. Nothing resolves a host, a path or a claim for
it, and it has no message to restore one from. Its reads and writes of
tenant-scoped tables fail closed, as an unscoped request's do. A job that works
across tenants runs under the system bypass (`orm.asSystem()` or
`withSystemBypass` in TypeScript, `tenancy.WithSystemBypass(ctx)` in Go,
`as_system()` in Rust): it reads, updates and deletes the rows of every tenant,
and an insert still needs a `TenantContext`.

The file processing pass is such a job's work. Run with no tenant,
`processPendingFiles` (TypeScript), `ProcessPendingFiles` (Go) and
`process_pending_files` (Rust) read the pending files of every tenant under the
system bypass, and record each file's result inside that file's tenant. A pass
run inside a tenant, as an operation's after an upload, takes that tenant's
files alone.

## Closed RFC 9457 error-sanitization boundary

Multi-tenant APIs enforce a closed error boundary across Go, TypeScript, and
Rust so database errors never leak schema identifiers, tenant IDs, or
conflicting tuples across tenants:

- Raw PostgreSQL SQLSTATE errors and SQLite constraint errors are mapped to
  client-safe RFC 9457 problems while the underlying driver error stays in
  server-side logs only:
  - Unique / primary-key violations (`23505`): `409 conflict` (`"A conflicting record already exists"`).
  - Foreign-key violations (`23503`): `409 conflict` (`"Referenced record does not exist or is in use"`).
  - Not-null violations (`23502`): `400 invalid_input` (`"Required field is missing"`).
  - Check violations (`23514`): `422 invalid_input` (`"Input violates a validation constraint"`).
  - RLS / privilege violations (`42501`): `403 forbidden`.
- Any `5xx` error is sanitized to a generic `500 internal` problem with
  `details` and extensions stripped. Each server logs the error behind it, at
  `error`, with the request's id, so the id a client reports finds it; the
  TypeScript server's line also names the operation, the error's stack and
  cause chain, and a database error's SQLSTATE, and covers a `@subscribable`
  stream's re-run that fails.
- A `@subscribable` read's re-run, which a change wakes outside any request,
  runs in the tenant its stream's request resolved, and a stream whose request
  resolved none is answered `403 forbidden`.
- On the TypeScript runtime's multiplexed socket, each frame, caller recheck
  and re-run runs in the tenant active when the socket's upgrade was answered
  (or `MultiplexSessionOptions.tenant`), and a `NoTenantError` closes the
  socket with `403 forbidden`.
- A generated server resolves the multiplexed socket's tenant at its upgrade
  as its router resolves a route's: the TypeScript server passes the router's
  `multiplexTenantResolver` as the socket's `resolveTenant`, and the Rust
  router mounts the socket behind its tenant layer, as the Go server does. An
  unknown tenant's upgrade is answered the routes' uniform `404`, and the
  caller check when a subscription opens, and before each run, checks the
  caller in the socket's tenant, its `@tenantMembers` membership among it.
- A `"path-prefix"` API's socket resolves no tenant at its upgrade in
  TypeScript and Rust, since there a route's own path names the tenant and
  the socket's configured path names none. Each run resolves the tenant its
  route's path names and checks the caller there, so a caller who is not a
  member is refused by the run rather than when the subscription opens.
- Cross-tenant reads by primary key and unknown-host requests both answer
  uniform `404 not_found` responses so callers cannot probe whether a tenant or
  record ID exists elsewhere.

## Migrations and RLS hazards

`superschematic migrate plan` models PostgreSQL RLS flags (`rls`, `forceRls`)
and isolation policies (`policies`) as first-class objects:

- **Adding `@tenantScoped()` to an existing table**: creates the
  `<table>_tenant_isolation` policy in `expand`, then runs `enableRLS`
  (`ENABLE ROW LEVEL SECURITY` and `FORCE ROW LEVEL SECURITY`) in `contract`
  with hazards `data-dependent:rls:<table>` and `compat:rls:<table>`. Backfill
  `tenant_id` before running the contract step, and acknowledge the hazard with
  `--allow 'data-dependent:rls:<table>'` when gating on `data-dependent`.
- **Removing `@tenantScoped()` from an existing table**: orders `disableRLS`,
  `dropPolicy`, and `dropColumn` (`tenant_id`) in `contract`, emitting
  `destructive:rls:<table>` and `compat:rls:<table>`. Plans fail closed until
  explicitly acknowledged with `--allow 'destructive:rls:<table>'`.
- **Changing or dropping a policy**: updating a policy expression runs
  `replacePolicy` in `expand` (`compat`). Dropping a policy while RLS remains
  enabled emits `destructive:rls:<table>` in `contract`.
- **SQL safety analysis and drift detection**: raw SQL containing
  `DISABLE ROW LEVEL SECURITY`, `NO FORCE ROW LEVEL SECURITY`, or `DROP POLICY`
  is blocked as `destructive` unless explicitly allowed. `superschematic-migrate`
  drift checks compare live PostgreSQL `ENABLE` / `FORCE ROW LEVEL SECURITY`
  flags and normalized policy expressions against the recorded model.

See [Schema migrations](/superschematic/reference/migrations/#row-level-multi-tenancy-and-rls)
for the full expand/contract table.

## Multi-namespace rules engine

In [development mode](/superschematic/guides/development-mode/#routes) and
[runtime mode](/superschematic/guides/runtime-mode/), the rules engine serves
any valid namespace at `/namespaces/{namespace}/...` (1 to 128 ASCII letters,
digits, `-`, `_`, or `.`, excluding `.` and `..`; `default` when unspecified).
Schemas, rows, sub-tables, shared tables, queues, events, signals, access
policies, and MCP endpoints are isolated per namespace, so a hosted server can
map each tenant to its own namespace.
