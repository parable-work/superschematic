---
title: Keep rows in a tree
description: Put a table's rows under one another with no cycle, delete and restore a part of the tree together, move and copy it, and empty the trash.
sidebar:
  order: 4.745
---

A workspace has pages, and a page has pages under it. Tree holds the
rules a table like that needs. No write puts a page under itself. A
delete takes the pages below along, and a restore brings the same pages
back. A move and a copy take a page with everything under it.

## Declare the tree

```ts
import { Identity, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { AutoGenerate, Ordered, Relation, Tree, key } from "@superschematic/db";

export abstract class Page implements Tree<Page, {
  parent: "parent";
  order: "rank";
  label: "title";
  trash: { purgeAfterDays: 30 };
}> {
  @key id: AutoGenerate<Identity.UUID>;
  title: string;
  parent: Nullable<Relation<Page, { onDelete: "SET NULL" }>>;
  rank: Ordered<{ within: "parent" }>;
  deletedAt: Nullable<Temporal.DateTime>;
}
```

| Member | What it says |
| --- | --- |
| `parent` | The relation of the table to itself that holds a row's parent. It is `Nullable`: a row at the top has none. On a table with `deletedAt` its `onDelete` is `SET NULL`, which the build asks for: deleting a row for good then never deletes a live one. |
| `order` | The table's [Ordered](/superschematic/guides/ordered/) field, whose `within` is the parent. With it, `moveTo` and `copy` take a place among the rows of the new parent. |
| `label` | An own text field that `ancestors` and `subtree` answer beside each id. |
| `maxDepth` | How many levels the tree may have, the top one counted. 64 when absent, 256 at most. |
| `maxRows` | The most rows one delete takes along, one copy makes, and one purge deletes at a time. 1000 when absent, 5000 at most. |
| `trash` | Deletes a deleted row for good after `purgeAfterDays`. It needs `deletedAt`. |

Only `parent` is required. A table composes Tree once, and its key is an
`Identity.UUID` or a string.

The build adds the column `tree_deleted_with`, an index on the parent
unless an index of yours starts with it, and, with `trash`, the table's
deadline queue. A `@behaviorWorker` runs that queue, as it does for any
deadline ([Queues and workers](/superschematic/guides/queues/)).

## What a write is held to

These rules hold for every write that goes through the behaviors' core,
an ordinary create and update among them.

| Refused as | When |
| --- | --- |
| `cycle` | The new parent is the row or a row below it. |
| `too_deep` | The row, or the deepest row below it, would pass `maxDepth`. |
| `parent_deleted` | A create, an update or a restore names a parent that is deleted. |
| `out_of_reach` | The caller may read the new parent and not write it, or a delete or a restore would take a row the caller may not write. |
| `too_many` | A delete or a copy would take more than `maxRows` rows. |

Each is a veto, and the write changes nothing. A parent the caller may
not read is `not_found`, the same as one that does not exist.

A table with an `@audience` looks for the new parent among the live rows
its caller may read before Tree is asked. There a create, an update or a
restore that names a deleted parent answers `400 bad_request`, as for a
row that does not exist.

Two moves at once do not close a cycle between them: the moves of one
table wait for each other. A create waits only for a write of its own
parent.

A create under a parent reads the parent and the rows above it, one read
for all of them. A create at the top reads nothing more. A create at the
same time as a move may leave a row deeper than `maxDepth`, by as many
levels as the move added.

## Move a row

`moveTo` takes the row and everything below it to a new parent:

```json
{ "parent": "8Qm…", "before": "3Kd…" }
```

`parent` is the new parent's id, or `null` for the top. `before` or
`after` names a row of the new parent to stand beside. They need
`order`, and a move gives one of them at most. With neither, a row that
changes parent goes last, and one that stays writes nothing. The answer
is `{ parent, position }`.

The caller must be able to write the new parent. A move among the rows
of one parent asks only for the row.

At the top, a row that inherits its audience is its owner's alone. Someone
else who moves it there can no longer read it. With
[`links`](/superschematic/guides/sharing/#say-whom-a-page-is-for) the people its own lists name read it
there too.

An update that changes the parent field is a move too. It puts the row
last.

## Read the tree

A list of the rows at the top filters by the parent. Somebody may read a row
and not the one above it, when rows are shared one by one. For them it belongs
at the top, and its parent field still names the row above. So filter through
the relation to the parent, which counts only a row the caller may read
([Filters through relations](/superschematic/guides/api-routes/#filters-through-relations)):

```ts
listPages(where: FilterBy<PageTitle, ["parentId"], { within: "parent.id" }>): PageTitle[]
```

| Filter | Finds |
| --- | --- |
| `filter[within][isNull]=true` | the rows under no row the caller may read |
| `filter[parentId]=8Qm…` | the rows under one row |
| `filter[parentId][isNull]=true` | the rows with no parent at all |

`ancestors` answers the rows above a row, from the top down, for a line
of links:

```json
{ "ancestors": [{ "id": "8Qm…", "label": "Handbook" }] }
```

`subtree` answers the rows below, the nearest first. It takes `depth`,
how many levels to read, `limit`, 100 when absent and 1000 at most, and
`after`, the `next` of the page before:

```json
{ "rows": [{ "id": "3Kd…", "parent": "8Qm…", "depth": 1, "label": "Leave", "position": "V" }], "next": "…" }
```

Both answer only the rows the caller may read. `ancestors` does not say
that it left one out. In `subtree`, a row whose own parent the caller
may not read has no `parent`.

With `order`, each row of `subtree` has its `position`, unless it holds
none. The rows come by depth and then by key, so sort the children of each
parent by position to draw them. Compare positions as plain text, by code
unit and not by locale, and put rows with no position last.

To draw one level, ask for `depth: 2`: a child that is the `parent` of a
row of depth 2 has children of its own. Read every page first, since the
rows of depth 2 come after all of depth 1.

## Delete and restore

A delete takes every live row below along. On a table without
`deletedAt` the rows are gone, the deepest first.

On a table with `deletedAt` they go to the trash. Each row taken along
holds the id of the row that was deleted, in `treeDeletedWith`. The
deleted row itself holds none, so a list of the trash shows one entry
for one delete.

A delete is refused when it would take a row the caller may not write,
one the caller cannot even see among them. The refusal says that there
is such a row and does not name it.

A route's [row rule](/superschematic/guides/api-routes/#row-rules) is
asked of the row the route names, not of the rows below it. So the load
refuses `by` on a delete or a restore of a tree with `deletedAt`. Say who
may write the rows with `@audience`.

A restore of the row brings back what its delete took:

- The caller must be able to write every row it brings back, as for the
  delete. If not, it is refused and nothing comes back. A row in the trash
  has the audience it had when it was deleted, one it inherits included.
- A page that was deleted before its parent was stays in the trash.
- One page taken along can be restored alone. It comes back with the
  pages that were below it.
- The fields a restore sets apply to the row it names, not to the rows
  below.
- When the parent is not live, the row comes back at the top. Name a
  live parent in the restore to put it elsewhere.
- A row that inherits its audience has only its owner's at the top. A
  restore that would leave its caller unable to read the row is
  `403 forbidden` and changes nothing. Name a live parent.
- With `order`, the row keeps its position under its old parent
  ([Ordered](/superschematic/guides/ordered/#move-a-row)).

## Empty the trash

With `trash`, a delete arms the deadline `purge`. When it falls due the
row is deleted for good, with every deleted row below it, those deleted
on their own included. A tree of more than `maxRows` rows goes in parts,
the deepest first, one run after another. A restore disarms the purge.

A row deleted before the table had `trash` has no deadline. It stays
until someone restores it or deletes it for good.

A write around the core, or a row deleted before the table was a tree,
can leave a live row under a deleted one. A purge does not delete that
row: `onDelete: "SET NULL"` leaves it at the top.

## Copy a row

`copy` makes a new row from a row, and with `deep` from every row below
it that the caller may read:

```json
{ "parent": null, "deep": true }
```

`parent` is the row's own when absent. `before` and `after` are as in a
move, and with neither the copy goes last. The answer is
`{ id, copied }`, the new row's id and how many rows were made. A row
under one the caller may not read is left out with it.

Every row goes through the table's own create, so each behavior starts
afresh: a Workflow in its initial state, a Numbering with a new number.
A copy leaves out:

- the key, and what a write stamps, `createdBy` among them;
- the row's audience, so the copy is shared as a new row is, and its share
  links and invitations;
- unique fields, and the fields of a unique index over several that are
  no relation;
- fields a [Formulas](/superschematic/guides/formulas/) use computes,
  `@fenced` counters and `Encrypted` fields, whose text opens under its
  own row alone.

A required unique field with no default cannot be left out, so the
database refuses the copy as it refuses any second value. A required
`Encrypted` field makes a table whose rows cannot be copied.

In a [RichText](/superschematic/guides/rich-text/) field, a link to a
row of the copied part, a mention of one and a block that holds one
point at the copy. References to other rows stay. Comment marks go,
since their threads stay with the original.

A file a block shows is not copied: it still belongs to the original row.
The copy's block shows nothing to a reader who may not read the original,
and to anyone once the original is deleted for good.

The copy belongs to the caller. When `@audience` names a field of the
table as its `owner`, that field holds the caller in every new row. A
caller with no id leaves it out, as a create that names no owner does.

The caller needs to read the row and nothing more. Copying writes nothing
to it: its version, `updatedAt` and `updatedBy` stay. The caller must be
able to write the row the copy goes under, so a copy of a page in a
folder you may only read needs a `parent`, or `null` for the top.

## Change the config

Tree can be added to a table with rows, and removed from one. While the
table has rows, `parent` stays. The rest may change. A tree that is
deeper than a lowered `maxDepth` stays as it is: its rows can move up or
sideways and no further down.

## Limits

A read of the rows below asks for the whole part at once, not a level at
a time, so a delete of 1,000 rows takes a handful of reads. A delete
holds a lock for each row it takes until it commits. On Postgres these
are advisory locks, and a `maxRows` of several thousand may need a
higher `max_locks_per_transaction`.

Raw SQL that writes the parent or deletes a row runs none of these
rules.
