---
title: Moderation
description: Composable Moderation behavior, private report queues, tombstones, identity-seam bans and timeouts, and two-layer platform escalation.
sidebar:
  order: 5.72
---

Composable moderation (#931) adds user reporting, moderator queues,
content tombstones, account timeouts and bans enforced at the identity
seam, and durable platform-safety escalation to any database table without
hand-wiring per-route ban checks.

## Declare reportable tables and structural tables

Attach `implements Moderation<Table, Config>` to any table whose rows users
can report or moderators can remove, and declare the four auto-filled
structural tables in the same DB schema with `@moderation(...)`:

```ts
import { Identity, Temporal } from 'superscalar';
import {
  AutoGenerate,
  Comments,
  Moderation,
  key,
  moderation,
  queue,
} from '@superschematic/db';

export abstract class Post
  implements
    Comments<Post, {}>,
    Moderation<
      Post,
      {
        reasons: ['spam', 'harassment', 'illegal'];
        moderatorPermission: 'moderation.act';
        escalatePermission: 'moderation.escalate';
        ownerPermission: 'moderation.owner';
        tombstoneField: 'body';
        authorField: 'createdBy';
      }
    >
{
  @key
  id: AutoGenerate<Identity.UUID>;

  body: string;
  createdBy: Identity.UUID;
  createdAt: Temporal.DateTime;
}

@moderation('reports')
export abstract class ModerationReport {}

@moderation('restrictions')
export abstract class ModerationRestriction {}

@moderation('audit')
export abstract class ModerationDecision {}

@moderation('escalations')
@queue()
export abstract class PlatformEscalation {}
```

The compiler adds:

- **Row columns on `Post`**: `moderation_removed_at`,
  `moderation_tombstone_reason`, and `moderation_removed_by`.
- **Private `reports` table**: open and resolved reports with a unique
  partial index on `(scope_id, target_type, target_id, reporter_id) WHERE status = 'open'`
  (Postgres and SQLite) so one caller cannot flood duplicate open reports.
  `@searchable` and `@audience` are refused on `@moderation` tables so
  reporter IDs and internal notes never leak into search or public reads.
- **`restrictions` table**: active `timeout` and `ban` records with
  `sanitized_reason`, `internal_note`, `issued_by`, `starts_at`,
  `expires_at`, and `revoked_at`.
- **`audit` table**: immutable decision records capturing `decision_kind`,
  `actor_id`, `target_type`, `target_id`, `restricted_principal_id`,
  `sanitized_reason`, `internal_reason`, `report_ids`, and `enforced_at`.
- **`escalations` queue**: a `@queue()` table holding durable
  platform-safety escalations with frozen `target_snapshot` payloads.

## Tombstone masking

When a row is removed (`moderation_removed_at` is set):

- Non-moderator `@tableOperation` reads and lists of `@source(Post)` views
  mask `tombstoneField` (`body`) to `null` (or empty value in Go structs),
  strip `moderationRemovedBy`, and expose sanitized tombstone metadata.
- `Comments` reads (`listMessages` / `getMessage`) mask bodies for
  non-moderators while preserving thread structure.
- Callers holding `moderatorPermission` continue to read unmasked content
  and internal moderation metadata.

## Serve moderation routes

Declare `@moderationOperations(Post)` on an empty class in your API schema:

```ts
import { moderationOperations } from '@superschematic/api';
import { Post } from '@schemas/forum-db';

@moderationOperations(Post)
export abstract class PostModeration {}
```

The build expands three routes into OpenAPI, all four SDKs (TypeScript,
Go, Python, Rust), and the TypeScript, Go, and Rust servers:

- `POST /api/post/{id}/report` -- authenticated callers submit a report
  with a configured reason; private rows return `404` and duplicate open
  reports return `409 duplicate_report`.
- `GET /api/moderation/queue` -- callers holding `moderatorPermission`
  read open reports grouped by `(targetType, targetId)` with counts and
  reasons, newest first, a page at a time: `limit` and `cursor`, and `next`
  in the answer. An item's `targetAuthorId` is the author as the row holds
  it, a UUID hyphenated.
- `POST /api/moderation/act` -- atomic transaction supporting `dismiss`,
  `remove`, `timeout`, `ban`, and `escalate` (the last requiring
  `escalatePermission` beside `moderatorPermission`).

A target's id is its key as its own routes carry it: base62 for a UUID.
Both forms of a UUID name the row, and its open reports.

### Give the server its moderation service

The routes run on a moderation service. A server that a
[stack](/superschematic/guides/stacks/) generates builds it from the
schema: the structural tables, and each reportable table with the settings
of its `Moderation` behavior. You write no code for it. A report reads its
row as the caller, who gets `404` for a row they may not see. `act` reads
the row whether or not the moderator sees it.

The service runs on Postgres and SQLite in all three languages, and in
TypeScript on D1 too.

Where the moderation tables are `@tenantScoped`, each operation in Go and Rust
reads and writes the rows of the tenant the request resolved, and is refused
with `403` when it resolved none. On Postgres the service also names the tenant
to row-level security.

#### Say who else moderates

A moderator may not restrict another moderator or an owner. The service has
to know which permissions the author holds:

- An API with a [user model](/superschematic/guides/auth-and-permissions/) needs
  nothing from you: the service reads the author's roles from the identity
  store.
- Any other API sets `permissionsOf` in its implementation. Without it the
  service knows no moderators, and one can ban another.

The implementation may also set the notifier, the memory store a ban is
published on, and how a report reads its row. None of them has a default
that sends or publishes anything.

In TypeScript, export `moderationOptions`:

```ts
import type { Deps } from '@schemas/forum-api-api';

export const moderationOptions = (deps: Deps) => ({
  permissionsOf: async (principalId: string) => permissionsIn(deps, principalId),
});
```

In Go, set `Moderation` in what `New` returns:

```go
return api.Implementations{
	Moderation: api.ModerationOptions{
		PermissionsOf: func(ctx context.Context, principalID, _ string) ([]string, error) {
			return permissionsIn(ctx, deps, principalID)
		},
	},
}, nil
```

In Rust, implement `moderation` of the `Wire` trait, which gets the options
as the server built them: `PostgresServiceOptions`, or
`SqliteServiceOptions` where the database lists `sqlite` first:

```rust
impl Wire for ForumApiWiring {
    fn moderation(
        &self,
        mut options: PostgresServiceOptions,
    ) -> Result<PostgresServiceOptions, BoxError> {
        options.permissions_of = Some(Arc::new(|principal, _| {
            let principal = principal.to_owned();
            Box::pin(async move { permissions_in(&principal).await })
        }));
        Ok(options)
    }
}
```

#### Build the service in a host of your own

A host you write, without a stack, passes the service itself:

- TypeScript: `moderationService(implementation, deps)` of the generated
  API package, as the router's `moderation`. Or
  `createModeration({ orm, targets, tables })` of
  `@superschematic/http-runtime`, where you name the escalations queue,
  `tables: { escalations: 'platform_escalation_queue' }`, since a queue has
  no repository.
- Go: `NewModeration(db, handle, logger, options)` of the generated API
  package, as `Config.Moderation`; with a user model it also takes the
  identity store, after `handle`. Or
  `moderation.NewService(moderation.ServiceOptions{...})`, where a caller
  sees every row unless `ReadTarget` reads the target as the caller.
- Rust: `PostgresModerationService::new(PostgresServiceOptions { pool, ... })`
  over the server's pool, or `SqliteModerationService::new(SqliteServiceOptions
  { connection, ... })`, as the last argument of `Implementations::new`. A
  caller sees every row unless `read_target` reads the target as the caller,
  as each module's `read_as_caller(tables)` does.

#### What the service refuses and sends

Hierarchy guardrails refuse with `403 cannot_restrict_peer_or_owner`:

- Nobody can restrict themselves.
- Only a holder of `ownerPermission` can restrict a peer moderator or an
  owner. A table that names no `ownerPermission` lets nobody do either.

An owner holds the table's `ownerPermission` or the bare permission `owner`,
which marks its holder as an owner and does not let them restrict another.

A decision reads the target from its table, whatever the moderator can see.
When the row is gone, `timeout` and `ban` take the author from the open
reports the decision resolves.

After the database transaction commits, the runtime performs best-effort
side effects that never roll back or block enforcement on failure:

- Publishes a ban revocation signal on `MemoryStore` when configured.
- Dispatches closed-loop `@notifier` notices (`moderation.restricted` with
  sanitized reason only, never `internalNote`; and
  `moderation.reportResolved` with outcome only).

The author's id reaches `permissionsOf`, the notifier and the revocation
signal as the row holds it. An `Identity.UUID` author's is hyphenated:
convert it to base62 before you compare it with a subject.

## Identity-seam enforcement

When a database declares `@moderation('restrictions')`, generated
TypeScript (`moderationAuthenticator`), Go (`moderation.Authenticator`),
and Rust (`ModerationAuthenticator`) servers automatically wrap the API
authenticator at the identity seam:

- Checks active, unrevoked, unexpired restrictions for both
  `principal.subject` and `principal.actingFor` (so an agent run acting
  for a restricted user inherits the restriction).
- A row holds an `Identity.UUID` author hyphenated, and a caller's subject
  is the same UUID in base62. A restriction stored in either form holds
  the caller.
- **`ban`**: rejects REST, behavior operations, and `/api/mcp` with
  `403 account_banned` (`{ reason, expiresAt: null }`), keeping logout and
  status paths accessible.
- **`timeout`**: allows `GET`, `HEAD`, `OPTIONS`, and read-only MCP tool
  calls, and rejects mutating HTTP requests, mutating behavior operations,
  and mutating MCP tool calls with `403 account_timed_out`
  (`{ reason, expiresAt }`) until `expiresAt` passes.
