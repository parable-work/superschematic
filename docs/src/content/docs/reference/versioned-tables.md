---
title: Versioned tables
description: The @versioned and @optimistic decorators on DB tables; the history table, triggers and prune function the sql generator writes, the history readers and fenced writes the ORM generates, and what verification refuses.
sidebar:
  order: 7
---

`@versioned` keeps every version of a table's rows. Each row carries a
`_version` that every update bumps, and a history table records the row
as stored after each insert and update, and a tombstone for each delete.
The ORM reads history back and fences writes on a row's version.
`@optimistic` gives a table the version and the fenced writes without the
history.

Both decorators come from `@superschematic/db` and are only allowed on DB
tables. A table carries one or the other: `@versioned` implies
`@optimistic`. A `@versioned` table that keeps every version plans on
SQLite too, its history kept by row triggers (D189); a history kept for
some days, pinned or partitioned is Postgres's alone, and a service that
lists `sqlite` fails its build on one
([Schema migrations](/superschematic/reference/migrations/#refusals)), as
it does on a `@versioned` table beside the Python types, which read
history with Postgres's statements alone. `@optimistic` plans on SQLite
too, its bump an `AFTER UPDATE` trigger. On
a database that already holds data, a migration plan makes a table
versioned, or changes its options
([Versioned tables and version graphs](/superschematic/reference/migrations/#versioned-tables-and-version-graphs)).

## Declare a versioned table

```ts
import { Generic, Identity, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { AutoGenerate, key, versioned } from "@superschematic/db";

// A recipe card, with every edit kept for a year.
@versioned({
  retentionDays: 365,
  partitionBy: "month",
  pruneKeepReferencedBy: { table: "menu_pin", keyColumn: "card_id", versionColumn: "card_version" },
  exclude: ["draftNotes"]
})
export abstract class RecipeCard {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  servings: Generic.Int64;
  draftNotes: Nullable<string>;
  updatedAt: Temporal.DateTime;
  updatedBy: Identity.UUID;
}
```

`@versioned` with no argument keeps history forever.

| Option | Meaning |
| --- | --- |
| `retentionDays` | A whole number of days, greater than 0 and at most 2147483647, the largest Postgres `INTEGER`, which the prune function's `retention_days` is. Generates `<table>_prune_history`, which deletes history rows older than this many days, and the ORM's `PruneHistory`. Nothing schedules it for a table on its own; a [version graph](/superschematic/reference/version-graphs/#sweep)'s sweep prunes its members' history. |
| `partitionBy` | `"month"` is the only value. The history table is partitioned by range on `recorded_at`. The generator writes only its default partition. |
| `pruneKeepReferencedBy` | One `{ table, keyColumn, versionColumn }` or a list of them. The prune function keeps every history row whose `(key, _version)` a row of `table` names in `(keyColumn, versionColumn)`. Requires `retentionDays`. |
| `exclude` | Fields left out of every history image. |

The table must have exactly one `@key`, and no field named `version` or
`_version`, since the generated `_version` field would collide with it in
Go and Rust.

## What the sql generator writes

For a table `recipe_card`:

| Object | Does |
| --- | --- |
| `_version BIGINT DEFAULT 1` on the table | The row's version. An insert stores 1; every update stores the previous version plus one. |
| `recipe_card_history` | `history_id`, the key column, `_version`, `operation` (`INSERT`, `UPDATE` or `DELETE`), `data` (the row as `to_jsonb` renders it) and `recorded_at`. Unique on `(key, _version)`, indexed on `(key, recorded_at)`, and on `recorded_at` when the table has a retention. A partitioned history table keeps a plain `(key, _version)` index, since a unique index on a partitioned table must include the partition key. |
| `recipe_card_capture_history()` and three triggers | `trg_recipe_card_bump_version`, `BEFORE UPDATE`, sets `_version`. `trg_recipe_card_capture_history_write`, `AFTER INSERT OR UPDATE`, records the row as stored, so an `INSERT ... ON CONFLICT DO UPDATE` records the one `UPDATE` it made. `trg_recipe_card_capture_history_delete`, `AFTER DELETE`, records the tombstone. |
| `recipe_card_prune_history(retention_days, max_rows)` | With `retentionDays`. Deletes history rows recorded more than `retention_days` ago that a newer version of the same key supersedes, keeping the latest row per key and every pinned row. `max_rows` caps one call; `NULL` means no cap. |

A delete's tombstone is the row as it was before the delete, at
`_version + 1`. Its actor column is `deleted_by` when the table has one,
else `updated_by`, else none. The trigger reads the actor from the
transaction-local Postgres setting the naming key
[`history_actor_setting`](/superschematic/reference/naming/#history_actor_setting)
names (default `superschematic.history_actor_id`), falling back to the
row's own value. The ORM's hard deletes set that setting to the context
user for their statement and clear it after. A statement of your own sets
it with `SELECT set_config('<setting>', '<user id>', true)`. The capture
function names the built-ins it calls as `pg_catalog`'s
(`pg_catalog.to_jsonb`, `pg_catalog.jsonb_build_object`,
`pg_catalog.current_setting`, #1207), so a function of the same name in
another schema of the `search_path` is never the one it runs.

### Excluded fields

`exclude` names schema fields (camelCase). The capture function subtracts
their columns from every image it records: the insert and update rows and
the tombstone. The history readers return an excluded field as its zero
value. Excluding the actor column leaves tombstones without an actor, and
the ORM then sets no actor setting.

Verification refuses a name that is not a field of the type, the key,
`deletedAt` and relations: the history readers find and filter rows by
them. A member of a [version graph](/superschematic/reference/version-graphs/)
may exclude only its audit fields (`createdAt`, `createdBy`, `updatedAt`,
`updatedBy`) and nullable fields with `@conflictUnit("excluded")`, because
a commit reads the member's content back from history, and Revert and
Merge rebuild rows from history images: a required column missing from the
image would be written as NULL. The graph writes the audit fields itself.

## What the ORM generates

The repository of a versioned table has the ordinary methods plus the
methods below. The Go history readers decode a duration in the image as
Postgres writes it under its default `IntervalStyle`, `postgres`, as pgx
does. A server set to another style records history rows that the readers
refuse.

| Method | Does |
| --- | --- |
| `GetVersion(ctx, id, version)` | The row at that version. A tombstone's version reads as `ErrNotFound`. |
| `GetVersions(ctx, keys)` | Many versions in one query. `keys` is a `[]VersionKey[K]` of `{ID, Version}`, and entry `i` of the result is what `GetVersion` returns for `keys[i]`, or nil where it returns `ErrNotFound`. A key named twice fills both entries. |
| `GetVersionsWithFields(ctx, keys, fields)` | `GetVersions` that reads only the fields `fields` selects. The other fields are zero, and a selected relation holds only the key it stored. An empty selection and a nested one are errors. |
| `ListVersions(ctx, id, opts)` | Every history record of the row, oldest first, as `types.HistoryRecord[*T]` (`Version`, `Operation`, `RecordedAt`, `Value`). `opts` pages. |
| `GetAsOf(ctx, id, ts)` | The row as it was at `ts`: its latest history record at or before `ts`. `ErrNotFound` when there was none or it was a delete (for a soft-deletable table, also a soft-deleted image). |
| `ListAsOfBy<Relation>ID(ctx, id, ts, opts)` | Per to-one relation: the rows that pointed at `id` at `ts`, with the same rule for deleted rows. |
| `UpdateOneIfVersion(ctx, id, expectedVersion, update)` | Updates the row only when its stored `_version` equals `expectedVersion`. |
| `DeleteOneIfVersion(ctx, id, expectedVersion)` | Deletes the row only at `expectedVersion`: a soft delete for a table with `deletedAt`, a hard delete otherwise. |
| `PruneHistory(ctx, retentionDays, chunkRows)` | With `retentionDays`. Calls the prune function, in chunks of `chunkRows` until the backlog is drained when `chunkRows > 0`, and returns the number of rows deleted. `PruneHistoryFunctionName()` names the SQL function. |

The fenced writes return `ErrVersionConflict` when the row exists at
another version and `ErrNotFound` when it does not exist.
`ErrVersionConflict` wraps `ErrNotFound`, so `errors.Is(err, ErrNotFound)`
holds for both.

The Go, TypeScript, Rust and Python types give the table's type a field
that holds `_version` in JSON (`Version` in Go, `_version` in TypeScript,
`version` in Rust and `version_` in Python) and declare `HistoryRecord`.
The Go ORM's methods above run on Postgres and, but for `PruneHistory`,
on a SQLite file (#618), with the same answers and the same per-record
access checks.

The TypeScript repositories have the same readers and fenced writes
(#655), on Postgres, on a SQLite file and on D1: `getVersion`,
`getVersions(keys, { select })`, `listVersions(id, { limit, offset })`,
`getAsOf`, `listAsOfBy(relationField, id, ts)`, `pruneHistory`
(Postgres alone), `updateOneIfVersion` and `deleteOneIfVersion`, which
throw `VersionConflictError` or `NotFoundError` as Go answers. Any
`updateOne` or `deleteOne` takes `{ expectedVersion }` in its options
too. A history read keeps to the caller's audience and tenant, and reads
a soft-deleted row's history.

A Rust repository fences `update_one` and `delete_one` on `_version`
through `WriteOptions { expected_version: Some(2), .. }`, and fails one
that finds the row at another version with `Error::VersionConflict`
([Rust](/superschematic/guides/database-tables/#rust)); it reads no
history. The Python types read and send `_version` as a field.

```go
ctx := WithUserID(context.Background(), userID)

// Update only if nobody has written since version 2.
updated, err := db.Recipe.UpdateOneIfVersion(ctx, breadID, 2, &RecipeUpdate{Title: &rye})
if errors.Is(err, ErrVersionConflict) {
	// The row moved on: reload it and try again, or tell the caller.
}

past, err := db.Recipe.GetVersion(ctx, breadID, 2)          // the row as version 2 left it
pinned, err := db.Recipe.GetVersions(ctx, []VersionKey[types.IdentityUUID]{
	{ID: breadID, Version: 2},
	{ID: soupID, Version: 5},
}) // pinned[1] is nil when soup has no version 5
then, err := db.Recipe.GetAsOf(ctx, breadID, lastWeek)      // the row as it was at a time
steps, err := db.Step.ListAsOfByRecipeID(ctx, breadID, lastWeek, nil)
```

## `@optimistic`

```ts
@optimistic
export abstract class Pantry {
  @key
  id: AutoGenerate<Identity.UUID>;
  shelves: Generic.Int64;
}
```

An `@optimistic` table gets `_version`, a `BEFORE UPDATE` trigger that
bumps it (`<table>_bump_version`, `trg_<table>_bump_version`),
`UpdateOneIfVersion`, `DeleteOneIfVersion` and `ErrVersionConflict`. It
has no history table, capture function, prune function or history
readers, and the types declare `_version` but no `HistoryRecord`. Use it
for a table that needs a fence on concurrent writes and no past versions.

`_version` is the whole row's, and the database bumps it. A counter that
is a field of the class, or one for each party that writes a row, each
over its own columns, is `@fenced`
([Fences](/superschematic/guides/database-tables/#fences)), which the
writer advances and a trigger checks.

### The version a client sends back

The class declares no `_version` field: the build adds the column. An
API's view of an `@optimistic` or a `@versioned` table may still list it,
and then reads the row's version, with no `@virtual` (#1054):

```ts
@source(Pantry)
export abstract class PantryView {
  id: Identity.UUID;
  shelves: Generic.Int64;
  _version: Generic.Int64;
}
```

A client that read a row then holds the version to send back with its
write, in `If-Match`, and the write is refused with a 409 when the row has
moved on since. The TypeScript SDK sends it from a method's
`RequestOptions`:

```ts
const pantry = await sdk.pantries.getPantry(id);
try {
  await sdk.pantries.updatePantry(id, { shelves: 4 }, { ifMatch: pantry._version });
} catch (error) {
  if (error instanceof ApiError && error.statusCode === 409) {
    // Someone wrote the row first: read it again and decide.
  }
  throw error;
}
```

A list's items and a subscription's results carry each row's version the
same way. The loader holds the field to its table: the source keeps a
version, and the field is one `Generic.Int64`. A body of a create or an
update may not name it, since no write sets a version.
[An update's members](/superschematic/guides/api-routes/#an-updates-members)
says which server fences a table operation's write.
