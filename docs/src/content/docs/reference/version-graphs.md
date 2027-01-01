---
title: Version graphs
description: Declare a version graph over versioned DB tables with @versionGraph, @graphMember and @conflictUnit; the tables the loader adds, the merge core and its JSON contract, the Go engine and its Postgres and SQLite adapters with merge-only primary lines, releases, rebase, snapshots and the sweep, the generated Go facade, how a consumer links the core, the core, the engine, its SQLite adapter and the generated facade from TypeScript, the Rust engine, its SQLite adapter and facade, and the core, the engine, its SQLite adapter and the generated facade from Python.
sidebar:
  order: 8
---

A version graph keeps a tree of rows under one stable identity, the root,
and versions the tree as a whole. The tree's rows live in
[versioned tables](/superschematic/reference/versioned-tables/). A ref is a
line of work: a primary line, or a change set branched from another ref.
Each ref holds only the rows it overrides. A commit records the exact row
versions a ref sealed. Work happens on change sets; a primary line takes
writes only from merges, and each root's release pointer names the tagged
commit readers see. One core composes, merges, diffs, hashes and
validates trees. The Go, TypeScript, Rust and Python engines run every
graph operation on the core over a storage adapter, and a generated facade in
each language gives each graph typed methods over its engine.

The design and the alternatives not taken are D17, D19 and D32 in
[the decision log](https://github.com/parable-work/superschematic/blob/e8e685a5149a8897001153fb6cca1100ac90d0c0/docs/DECISIONS.md).

## Declare a graph

```ts
import { Generic, Identity, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import {
  AutoGenerate,
  Relation,
  conflictUnit,
  graphMember,
  key,
  versionGraph,
  versioned
} from "@superschematic/db";

@versionGraph({ schemaEpoch: 1, snapshotEvery: 32 })
export abstract class Recipe {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
}

@versioned({ retentionDays: 365, exclude: ["scratch"] })
@graphMember({ graph: Recipe, order: "position" })
export abstract class Step {
  @key
  id: AutoGenerate<Identity.UUID>;
  recipe: Relation<Recipe>;
  position: Generic.Int64;
  instruction: string;

  @conflictUnit("keyed")
  timings: Generic.JSON;

  @conflictUnit("excluded")
  scratch: Nullable<string>;

  updatedAt: Temporal.DateTime;
  updatedBy: Identity.UUID;
}

@versioned({ retentionDays: 365 })
@graphMember({ graph: Recipe, parent: { key: "stepKey", of: Step } })
export abstract class Ingredient {
  @key
  id: AutoGenerate<Identity.UUID>;
  recipe: Relation<Recipe>;
  stepKey: Identity.UUID;
  quantity: string;
}
```

The three decorators come from `@superschematic/db` and are only allowed
on DB tables. `examples/acme-schematic` declares its own graph the same
way (`schemas/services/shop-db/src/planogram.schema.ts`), with no edit to
the core.

| Decorator | Meaning |
| --- | --- |
| `@versionGraph({ name?, schemaEpoch?, epochs?, snapshotEvery?, enqueueOnCommit?, enqueueOnRelease? })` | Marks the root. `enqueueOnCommit` and `enqueueOnRelease` each name a `@queue` class ([Queues](#queues-on-a-commit-and-on-a-release)). The root is never overlaid and is in no commit. `name` prefixes the generated types (PascalCase) and tables (snake_case) and defaults to the root's name. `schemaEpoch`, default 0, is recorded on every commit, and `epochs` are the steps an older commit is read through ([Schema epochs](#schema-epochs)). `snapshotEvery`, default 64, is how many commits past the nearest snapshot on its chain a commit is snapshotted at ([Snapshots](#snapshots)). |
| `@graphMember({ graph, parent?, order?, singleton?, released?, conflictUnit?, conflictGroups? })` | Marks an entity kind of the graph. `graph` is the root class. |
| `parent: { key, of }` | Containment: the UUID field `key` holds the parent row's entity key, and `of` is a member of the same graph, the member itself included. Deleting a parent removes its descendants. |
| `order` | The field that orders siblings: a `Generic.Int64`, or a `string` that holds an order key ([Order keys](#order-keys)). |
| `singleton: true` | At most one live row of the kind per ref. |
| `released: true` | Keeps the rows of each root's released tree of the kind in a table of their own, `<Member>Released` ([Released rows](#released-rows)). |
| `conflictUnit: "member"` | The member's whole row is one merge unit ([Conflict units](#conflict-units)). |
| `conflictGroups: { name: [fields] }` | Groups of the member's fields that are one merge unit each ([Conflict units](#conflict-units)). |
| `@conflictUnit(strategy)` | On a member's field: its merge unit. The strategies are below. |

Verification refuses:

- a root that is not a DB table, has other than one UUID `@key`, has no
  member, or whose `name` is not PascalCase; a negative `schemaEpoch`; a
  `snapshotEvery` that is not positive;
- an epoch step an engine would refuse, or that leaves a row with a column
  its member does not have ([Schema epochs](#schema-epochs));
- a member that is not `@versioned`, has other than one UUID `@key`, has
  other than exactly one relation to its root, has `deletedAt`, or declares
  `entityKey`, `ref` or `deletedOnRef` or a field whose column is
  `entity_key`, `ref_id` or `deleted_on_ref` (such as `refId`);
- a type that is a root and a member, or a member of a graph the schema
  does not declare;
- a `parent.of` that is not a member of the same graph, a `parent.key`
  that is not a UUID field, and an `order` that is not a `Generic.Int64`
  field or a `string` field;
- a member with a `@searchField`, whose generated `search_text` column
  the graph's descriptor does not declare, and a `HasMany<Member>` on a
  table the member declares no relation to, which adds a foreign key to
  the member's table: a storage adapter refuses a row with a column its
  descriptor lacks, so no row of the member could be saved. Declare the
  relation on the member, and search its rows with a query of your own;
- a `released` member whose `<Member>Released` the schema already defines,
  that has a content field named `entityKey`, `commit` or `sequence`,
  which its released table adds, or that has an `Encrypted<T>` content
  field, whose envelope is bound to the member's row and could not be
  opened in the copy;
- a graph whose generated names collide with a definition of the schema or
  of another graph, and an index whose name collides with one the graph
  generates (`uq_<member>_entity_ref`, `uq_<graph>_ref_root_name`,
  `uq_<graph>_commit_root_sequence`, `uq_<graph>_patch_entity`,
  `idx_<graph>_patch_entity_version`, `uq_<graph>_release_root`,
  `uq_<graph>_snapshot_entry_entity` and
  `idx_<graph>_snapshot_entry_entity_version`): Postgres keeps index names
  in one namespace per schema, so an index on any table counts;
- `@conflictUnit` outside a member, an unknown strategy, and `keyed` or
  `jsonSchema` on a field that is not one JSON object (`Generic.JSON` or a
  `@jsonField` type);
- a `conflictUnit` other than `"member"`, and one on a member that has
  `conflictGroups` or a `keyed` or `jsonSchema` field, since a member that
  is one unit has no smaller one; a group whose name is not an identifier
  or is a field or a column of the member, since a conflict names a group
  where it names a field; a group with no fields; and a group's field that
  the member lacks, that is not content, that is `keyed` or `jsonSchema`,
  or that another group, or the same one, already lists;
- a member that excludes content from history with
  `@versioned({ exclude })`: it may exclude only its audit fields and
  nullable fields with `@conflictUnit("excluded")`. Revert and Merge
  rebuild rows from history images, so a required column missing from the
  image would be written as NULL and the statement would fail. The shell
  writes the audit fields itself.

A member has no `deletedAt` because a delete on a ref is a row that holds
the entity's `(entityKey, ref)` slot. A soft delete would free the slot and
hide the tombstone from every generated read.

## Order keys

Siblings sort by the member's `order` field and then by entity key. With a
`Generic.Int64` order, a row placed between two others takes a number
between theirs, and when none is left every later sibling is renumbered:
on a change set each renumbered row is an override row, and two change sets
that both insert near the head change the same rows.

A `string` order holds an order key instead: one or more characters of
`0-9A-Za-z`, compared by its bytes. Between any two keys there is another,
so an insert writes one row.

```ts
@versioned
@graphMember({ graph: Recipe, parent: { key: "parentKey", of: Part }, order: "rank" })
export abstract class Part {
  @key
  id: AutoGenerate<Identity.UUID>;
  recipe: Relation<Recipe>;
  parentKey: Nullable<Identity.UUID>;
  rank: string;
  heading: string;
}
```

The core makes the keys, so every language makes the same ones
([`order_keys`](https://github.com/parable-work/superschematic/blob/main/runtime/versiongraph/README.md#order_keys)),
and each facade has both ways to use them:

- `OrderKeys(before, after, count)` returns `count` keys that sort strictly
  between two others, evenly spread, each as short as it can be. An empty
  bound is the start or the end. Save a new row with one of them:
  `OrderKeys("", "", 3)` is `F`, `V` and `k`, and `OrderKeys("V", "W", 1)`
  is `VV`. It reads no database.
- `Arrange(ref, version, kind, parent, keys)` takes the entity keys of one
  parent's children in the order wanted. It keeps the longest run that is
  already in order and writes new keys for the rest alone, as the change
  set's own rows, so moving one row of forty writes one row. Arranged as
  they stand, the children get no write. A list that is not exactly the
  parent's live children is refused (`invalid_arrangement`), and so is a
  kind ordered by an integer (`order_not_a_key`): save its numbers
  yourself.

Merge has no rule of its own for order. The field is one atomic unit:

- Two change sets that insert into one gap make the same key. Their rows
  are different entities, so they merge, both keep the key, and the entity
  key orders them. Nothing reports it; arrange the parent to space them.
- A move on one side merges with an edit of another field on the other.
- Two moves of one row to different keys conflict on the order field, as
  two edits of any field do.

You may write keys of your own. Two things follow from the byte order: a
key sorts before every key it begins (`A` before `A0`), and no key lies
between a key and that key followed by zeros, which `OrderKeys` refuses as
`no_order_key` and `Arrange` works around by giving the later row a new key
too. The keys the core makes never end in `0`. A key appended after the
last one halves what is left of the gap to the end, so a list built only by
appends gains a character about every six rows; `OrderKeys("", "", n)`
saved over the whole list spaces it evenly again.

## Released rows

What a graph has released is read through `Released` or `Materialize`,
which walk commits. A member table holds each ref's rows, not the released
ones, so nothing can index, search, join or page what is published. A
member with `released: true` gets a table that can:

```ts
@versioned
@graphMember({ graph: Recipe, parent: { key: "parentKey", of: Part }, order: "rank", released: true })
export abstract class Part {
  // ...
}
```

The loader adds `PartReleased`, table `part_released`:

| Field | Holds |
| --- | --- |
| `id` | A row id of its own, the table's key. |
| the member's relation to its root (`recipe`) | The root whose released tree holds the row. The row is deleted with its root. |
| `entityKey` | The entity's key. A root and an entity key name one row (`uq_part_released_root_entity`). |
| the member's content fields | Every field of the member that is content: not its key, its audit fields or a field with `@conflictUnit("excluded")`. Each is declared as the member declares it, so its validations and its vector come with it. |
| `commit`, `sequence` | The released commit that last wrote the row, and that commit's sequence. |

A member `@table` names keeps its released rows in that name and
`_released` ([Table and column names](#table-and-column-names)). The member's `@index` and
`@unique` indexes that name content fields alone come too, under the
released table's name. The table is not `@versioned`,
and no ref overlays it.

`Release` owns the rows. In the transaction that moves the root's pointer
it diffs the tree of the commit released before against the new one's, and
writes each added or changed entity's row and deletes each removed one's,
so a reader never sees a pointer ahead of its rows. An entity a release did
not change keeps its row, with the commit and sequence of the release that
last wrote it. A root's first release writes the whole tree. A rollback
is a release, and rewrites the rows that differ; a row it leaves alone
keeps the commit and sequence of the release that wrote it, which can be a
later one than the pointer now names. So a row's `commit` and `sequence`
say which release wrote it, not which commit last changed the entity. A
release of the commit already released deletes the root's rows and writes
the whole tree again: use it once for each released root after a member
gains `released: true`, since releases before that wrote nothing, and to
repair rows written by hand. `Sweep` leaves the table alone.

To the ORM it is a table that is read: a repository with gets, finds, lists
and pages, and no create, update, upsert or delete. The Go repository and
the Rust one have no write. The TypeScript one has none in its type
(`ReadRepository`) and none in the object the ORM holds: the table's
definition in `orm.ts` says `readOnly: true`, and the runtime gives it the
reads alone. A `@tableOperation` may read and list the table; one that
writes it is refused. A raw SQL write is not refused; do not make one,
since the next release that touches the entity overwrites it and no
release repairs a row it does not touch, short of a release of the commit
already released.

When the graph's root has a `deletedAt`, a soft delete of the root leaves
its released rows in the table, and every read of the repository leaves
them out, in each of the three ORMs: a read holds each row to a live row of
its root, as a read of a soft-deletable table holds each row to its own
`deletedAt`. A read that asks for deleted rows (`IncludeDeleted`,
`includeDeleted`, `include_deleted`) reads them. A restore of the root,
which clears its `deletedAt`, sees the same rows again, since nothing
deleted them. A hard delete of the root deletes them with it.

The descriptor names the table as the kind's `releasedTable`, which the
core does not read and each storage adapter does. On SQLite, whose layout
has no table per kind, released rows live in one more table of the fixed
layout, `released`, created for a graph that has such a kind
([the contract](https://github.com/parable-work/superschematic/blob/main/runtime/versiongraph/README.md#released-rows)).

## Queues on a commit and on a release

Work that follows a commit or a release, such as rendering what was
published or telling a search index, belongs to a worker, and an enqueue
the application makes after each call is one it can forget. A graph names
the queues instead:

```ts
@queue({ key: "root", serialize: true })
export abstract class RecipeCommitted {
  root: Identity.UUID;
  ref: Nullable<Identity.UUID>;
  commit: Identity.UUID;
  sequence: Nullable<Generic.Int64>;
}

@queue({ key: "root", serialize: true })
export abstract class RecipePublished {
  root: Identity.UUID;
  commit: Identity.UUID;
  sequence: Nullable<Generic.Int64>;
}

@versionGraph({ enqueueOnCommit: RecipeCommitted, enqueueOnRelease: RecipePublished })
export abstract class Recipe {
  // ...
}
```

Each is a trigger, the one `@enqueueOnChange` writes
([Queues](/superschematic/guides/queues/)), on a table the graph
generates, so the message is enqueued in the transaction that made the
write, whatever made it:

| Option | Enqueues | Sets |
| --- | --- | --- |
| `enqueueOnCommit` | For every row written to the commit table: a change set's commit and a merge's alike, tagged or not. | `root` and `commit`, and `ref` and `sequence` when the message declares them. `sequence` is null on a commit that is not tagged. |
| `enqueueOnRelease` | When a root's release pointer is first written, and when it moves to another commit, a rollback included. A release of the commit it already names enqueues nothing. | `root` and `commit`, and `sequence` when the message declares it: the released commit's, which the trigger reads from the commit table, since the pointer holds none. |

Verification refuses a queue that is not a `@queue` class of the schema,
one whose message has no required `root` and `commit` of the root key's
scalar, a `ref` of another type or, for a release, a required one, a
`sequence` that is not a `Nullable<Generic.Int64>`, and any other required
field without a default, since the trigger sets those four alone. The
queue's own options decide what a duplicate does and how workers claim.
The triggers are the generated tables', so the SQLite layout, which has
none, enqueues nothing.

## Conflict units

| Strategy | Merges |
| --- | --- |
| `atomic` (the default) | The whole field as one unit. |
| `keyed` | Each top-level key of a JSON object. Two sides that change different keys merge. |
| `jsonSchema` | A JSON Schema object: each entry of `properties`, recursively; each name's membership in `required`; every other keyword as one unit. Removing or retyping a property conflicts with a concurrent edit under it. |
| `excluded` | Not content: never conflicts and is not hashed. |

The audit fields (`createdAt`, `createdBy`, `updatedAt`, `updatedBy`) are
excluded without a decorator, as is the member's relation to its root.
`updatedBy` names a row's author, and a conflict reports each side's.

A merge reports one conflict a unit, so a member whose fields are each a
unit reports one for each field both sides changed. Two declarations on
`@graphMember` make a unit of several fields:

```ts
// A section's content and what is derived from it change together.
@versioned
@graphMember({ graph: Document, order: "position", conflictGroups: { body: ["content", "contentHash", "title", "text"] } })
export abstract class Section {
  @key
  id: AutoGenerate<Identity.UUID>;
  document: Relation<Document>;
  position: Generic.Int64;
  content: Generic.JSON;
  contentHash: string;
  title: string;
  text: string;
}

// A comment is settled as a whole.
@versioned
@graphMember({ graph: Document, conflictUnit: "member" })
export abstract class Comment {
  @key
  id: AutoGenerate<Identity.UUID>;
  document: Relation<Document>;
  body: string;
  resolved: boolean;
}
```

| Declaration | Merges | A conflict |
| --- | --- | --- |
| `conflictGroups: { body: [...] }` | The group's fields together. Two sides that change the group differently conflict, whichever of its fields each changed, so no merge takes `content` from one side and `contentHash` from the other. A change to the group on one side merges with a change outside it on the other. | One, at the path `/body`. Its `base`, `ours` and `theirs` are objects of the group's fields, and it lists the fields the two sides hold differently. A resolution names `/body`, and takes a side or gives each of the group's fields. |
| `conflictUnit: "member"` | The whole row. Two different edits of one entity conflict. | One, at the path `""`, as an edit against a delete is. Its values are each side's row, and it lists the fields the two sides hold differently. A resolution takes a side. |

A group's name is yours: an identifier that is no field of the member. A
field is in at most one group, and a `keyed` or `jsonSchema` field is in
none.

## What the loader adds

After verification the loader expands each graph into ordinary types, as
it copies a trait's fields onto a type. The `sql`, `orm` and `types`
generators emit the result like any other table, and `--emit-ir` shows it.
Every expanded type, enum, field, index and prune pin carries
`origin: "versionGraph"` in the IR. `format` writes the decorators back and
skips the expansion.

For a graph named `Recipe`:

| Generated | Shape |
| --- | --- |
| `RecipeRef` (`recipe_ref`), `@versioned`, soft-deletable | `id`; `root` (relation to `Recipe`, `RESTRICT`); `parentRef?`; `baseCommit?`; `headCommit?`; `name`, unique per root among live refs; `sealedAt?`; audit fields. A ref with no `parentRef` is a primary line; one with a parent is a change set. Its `_version` fences every write through it. |
| `RecipeCommit` (`recipe_commit`), written once | `id`; `root`; `ref`; `parentCommit?`; `message?`; `schemaEpoch`; `contentHash`; `sequence?`, unique per root; `createdAt`; `createdBy`. A commit with a `sequence` is a published version. |
| `RecipePatch` (`recipe_patch`), written once | `id`; `commit` (`RESTRICT`); `entityKind`; `entityKey`; `entityId`; `entityVersion`; `operation`. Unique on `(commit, entityKind, entityKey)`, indexed on `(entityId, entityVersion)`. |
| `RecipeRelease` (`recipe_release`), `@versioned` | `id`; `root` (`RESTRICT`), unique; `commit` (`RESTRICT`); audit fields. A root's release pointer: the tagged commit readers see. Its `_version` fences every move, and its history is the release log. |
| `RecipeSnapshotEntry` (`recipe_snapshot_entry`), written once | `id`; `commit` (`RESTRICT`); `entityKind`; `entityKey`; `entityId`; `entityVersion`. A snapshotted commit's full pin set, one entry per entity of its tree. Unique on `(commit, entityKind, entityKey)`, indexed on `(entityId, entityVersion)`. |
| `RecipeEntityKind`, `RecipePatchOperation` | One value per member (`step`, `ingredient`), and `ADD`, `UPDATE`, `DELETE`. |
| On each member | `entityKey`, the logical identity, generated on insert; `ref` (`RESTRICT`); `deletedOnRef`, default false; a unique index on `(entityKey, ref)`; and, with `retentionDays`, `pruneKeepReferencedBy` pins on `recipe_patch(entity_id, entity_version)` and `recipe_snapshot_entry(entity_id, entity_version)`, so pruning never deletes a row version a commit or a snapshot names. |

### Table and column names

The root's table and each member's are named as any table's: the class's
name in snake case, or the name `@table` gives it
([Table and column names](/superschematic/guides/database-tables/#table-and-column-names)).
A member's history table, its history functions and triggers, its indexes
and its released table are named after its table, and the graph's
descriptor names the tables, so the Go, TypeScript, Rust and Python
runtimes read and write the renamed ones:

```ts
@table("recipe_part")
@versioned
@graphMember({ graph: Recipe, released: true })
export abstract class Part {
  // ...
}
```

`Part`'s rows are in `recipe_part`, its history in `recipe_part_history`
and its released rows in `recipe_part_released`. The entity kind stays
`part`, and the tables the graph adds keep the graph's name: `recipe_ref`,
`recipe_commit` and the rest. A table `@table` names may not take one of
their names, or a member's history or released table's. Adding or
changing a member's `@table` is a rename to the migration planner: it
renames the member's table, its history and released tables and what is
named after them.

A field of the root or of a member takes `@column` as a field of any
table does (#661). The descriptor names every column a kind's rows hold,
and the role each plays (its key, its relation to the root, its parent
key, its order), from the same names the DDL uses, so the Go, TypeScript,
Rust and Python runtimes read and write the renamed columns, and a member's
released table copies its content columns and its root column under them:

```ts
@versionGraph
export abstract class Shelf {
  @key
  @column("shelf_uuid")
  id: AutoGenerate<Identity.UUID>;
}

@versioned
@graphMember({ graph: Shelf, parent: { key: "parentKey", of: Section }, order: "rank", released: true })
export abstract class Section {
  @key
  @column("section_uuid")
  id: AutoGenerate<Identity.UUID>;

  @column("owning_shelf")
  shelf: Relation<Shelf>;

  @column("parent_section")
  parentKey: Nullable<Identity.UUID>;

  @column("sort_key")
  rank: string;

  @column("heading_text")
  heading: string;
}
```

`Section`'s descriptor names `owning_shelf` its root column,
`parent_section` its parent key and `sort_key` its order, its history is
keyed by `section_uuid`, and `section_released` holds `owning_shelf`,
`parent_section`, `sort_key` and `heading_text`. The generated facades,
their conflicts and their resolutions still name each column by its field
(`/heading`), and an epoch step names it by its column. The build refuses:

- `@column` on a member's audit fields (`createdAt`, `createdBy`,
  `updatedAt`, `updatedBy`), which every runtime's storage adapter stamps
  by their default names, and a field whose `@column` is one of those
  names;
- a column the graph adds to a member (`entity_key`, `ref_id`,
  `deleted_on_ref`, `_version`), and, on a member with `released: true`, a
  content column that is one its released table adds (`id`, `entity_key`,
  `commit_id`, `sequence`, or the member's root column).

Adding or changing a member's `@column` is a column rename to the
migration planner, and the rename of a content column is a history hazard
of the graph: raise `schemaEpoch` and declare a `rename` step at it
([Schema epochs](#schema-epochs)), so the history images written before
read under the new name.

The generated `createdBy`, `updatedBy` and `deletedBy` fields take the
scalar of the schema's first such audit field in type name order, else the
root key's.

A member's `entityKey` names it outside the graph, since each ref holds
its own row of it. A `Comments` ref block names a member by it, while the
member is live and its root is one the caller may read
([A ref block to a graph member](/superschematic/guides/database-tables/#a-ref-block-to-a-graph-member)).
A reference (`@references`) takes no member.

### Name a generated table in an API schema

No schema file declares these tables, so the build of a TypeScript DB
schema declares them in its package: `src/tables.generated.ts`, beside the
service's sentinel, which `src/index.ts` re-exports. It holds a class for
each generated table, with the fields above and their types, each
released member's `<Member>Released` among them, and the two enums. `build`
and `check` write it, rewrite it when a member or a graph changes, and
remove it when the schema declares no graph. Commit it with the schema's
files. The loader does not read it: the `@versionGraph` and `@graphMember`
declarations make the tables.

An API schema imports a generated table from the database's package and
names it in `@source`, as it names a table a schema file declares:

```ts
import { PartReleased, RecipeRef } from "@schemas/recipes-db";

// A part of a recipe's released tree.
@source(PartReleased)
export abstract class ReleasedPartView {
  id: Identity.UUID;
  recipeId: Identity.UUID;
  entityKey: Identity.UUID;
  heading: string;
  sequence: Generic.Int64;
}

export class ReleasedParts {
  @auth
  @rest(HttpMethod.GET, "released-parts")
  @paginated()
  @tableOperation()
  listReleasedParts(): ReleasedPartView[] {
    throw new Error("schema declaration only");
  }
}
```

The view is checked against the table's fields, and a `@tableOperation`
reads and lists its rows through the database's repositories. One that
would write a generated table is refused: the graph's operations write
them, a ref's version fences every write through it, and a commit and its
patches are written once. A schema in a data form names the table in its
`imports` block, as it names any table of another service.

## The core

The core is one Rust crate, `runtime/versiongraph/rust`, with no IO, clock
or randomness. It holds no per-kind code: a graph descriptor tells it
which column of each kind's rows plays which role. Its seven operations each
take one JSON document and return one:

| Operation | Input | Output |
| --- | --- | --- |
| `compose` | `{descriptor, base, overlay}` | `{tree, findings}`: the overlay's rows laid over the base by entity key; a tombstone removes the entity and its descendants. |
| `merge` | `{descriptor, base, ours, theirs, resolutions?}` | `{merged, conflicts, entities}`: a three-way merge per entity, then per conflict unit: a column, an entry of a `keyed` or `jsonSchema` column, a group of columns, or the whole entity. |
| `diff` | `{descriptor, from, to}` | `{changes}`: each entity's `ADD`, `UPDATE` or `DELETE`, with `to`'s row. |
| `content_hash` | `{descriptor, tree}` | `{contentHash}`: SHA-256 over the canonical JSON of each kind's content columns, less each declared one that is `null`, which hashes as one a row lacks, rows sorted by entity key. |
| `validate` | `{descriptor, tree}` | `{findings}`: duplicate entity keys, the singleton rule, absent parents, parent cycles, integer orders outside the integers a JavaScript number holds exactly. |
| `order_keys` | `{before?, after?, count}` | `{keys}`: `count` [order keys](#order-keys) that sort strictly between two others, evenly spread, each as short as it can be. |
| `arrange` | `{descriptor, tree, kind, parent?, keys}` | `{rows}`: the rows of one parent's children that need a new order key to read in the order `keys` gives. |

A tree is `{"<kind>": [row, ...]}`, and a row is a canonical row: a JSON
object keyed by column name whose values are the schema runtime's JSON for
each field's type, in one form per value class (below), so a live row and
its history image hash the same whatever database stored them. A kind's
content columns are its declared columns less the role and excluded ones,
and a row that lacks one holds it as `null` wherever the core compares,
merges, diffs or hashes content: after a kind gains a column, history
images written before the change lack it while live rows read it as `null`,
and both are the same content, so a ref and its head commit hash the same,
a save of a row as its base holds it is nothing to commit, and a side that
never set the column merges with one that sets it. `compose` returns each
row as it was given; each row `diff` and `merge` return, which an engine
writes back, carries every declared content column, `null` where its input
lacked one, so a revert to a commit written before the gain clears a value
the column holds. The hash leaves out a declared content column that is
`null`, as it leaves out one a row lacks, so a gained column moves no
hash: a commit written before the gain materializes to the hash it
recorded. A column the descriptor does not declare is hashed as the row
holds it, as `diff` reads it, and a `null` inside a `json` value is
content. A column added with a `DEFAULT` is outside the rule, since
Postgres gives its existing rows the default, a value, while the old
images lack it. A refused input returns `{"error": {"code", "message"}}`
with a stable code. The contract, with the descriptor's members, every
rule, the error codes and the C ABI, is
[runtime/versiongraph/README.md](https://github.com/parable-work/superschematic/blob/main/runtime/versiongraph/README.md).
Its vectors in `runtime/versiongraph/testdata/vectors` are the executable
form: the Rust tests, the Go binding, the TypeScript package's tests and the
Python package's tests run every one.

The same exports build as a static archive, a `cdylib` and a
`wasm32-unknown-unknown` module. The Go binding `runtime/versiongraph/go`
links the archive through cgo or embeds the WebAssembly module. The TypeScript
package `@superschematic/versiongraph` ships the WebAssembly module
([Use the core from TypeScript](#use-the-core-from-typescript)). Python
calls the crate's Rust API through a PyO3 extension instead
([Use the core from Python](#use-the-core-from-python)).

### The descriptor

Each graph's descriptor is built once from the IR, and every generated
package that runs the graph embeds the same one: the constant
`<Name>GraphDescriptor` in the Go ORM package and in the TypeScript types
package's `versiongraph/<name>.ts`, and `<NAME>_GRAPH_DESCRIPTOR` in the
Rust and Python types packages. The Go types module also writes it as
`versiongraph/<name>.json`, where a browser or another runtime reads the
same one. Writing the types module removes each
`versiongraph/*.json` that no graph of the schema writes and leaves any
other file there.

The descriptor is version 3, and the core refuses any other, version 2
included. Besides each kind's roles, it names the graph's tables and gives
every column of each kind's table a value class, which a storage adapter
reads to build its statements and to normalize the rows it reads. `root`
names the column that holds the root's key, which the adapter writes on
every row; the core does not read it. `history` says what the kind's
history keeps, as the sql generator's triggers and prune function hold it:
`retentionDays` from `@versioned({ retentionDays })` (absent for none),
`exclude`, the columns `@versioned({ exclude })` leaves out of every image,
and `actor`, the column a delete's image names its actor in (`deleted_by`,
else `updated_by`; absent when the kind has neither or excludes it). An
adapter that writes history itself reads it; the Postgres adapters leave
it to the triggers. A kind's `units` name the columns merged by their
entries, `"unit": "entity"` says that its whole row is one conflict unit
(`conflictUnit: "member"`), and `groups` lists its `conflictGroups`, each
as its columns:

```json
{
  "version": 3,
  "graph": "recipe",
  "root": { "table": "recipe", "key": "id" },
  "refTable": "recipe_ref",
  "commitTable": "recipe_commit",
  "patchTable": "recipe_patch",
  "releaseTable": "recipe_release",
  "snapshotTable": "recipe_snapshot_entry",
  "kinds": [
    {
      "kind": "ingredient",
      "table": "ingredient",
      "historyTable": "ingredient_history",
      "key": "entity_key", "id": "id", "ref": "ref_id", "root": "recipe_id",
      "tombstone": "deleted_on_ref", "version": "_version",
      "parent": { "key": "step_key", "kind": "step" },
      "excluded": ["recipe_id"],
      "history": { "retentionDays": 365, "exclude": [] },
      "columns": {
        "_version": "integer", "deleted_on_ref": "boolean", "entity_key": "uuid",
        "id": "uuid", "quantity": "string", "recipe_id": "uuid", "ref_id": "uuid",
        "step_key": "uuid"
      }
    },
    {
      "kind": "step",
      "table": "step",
      "historyTable": "step_history",
      "key": "entity_key", "id": "id", "ref": "ref_id", "root": "recipe_id",
      "tombstone": "deleted_on_ref", "version": "_version",
      "author": "updated_by",
      "order": "position",
      "units": { "timings": "keyed" },
      "excluded": ["recipe_id", "scratch", "updated_at"],
      "history": { "retentionDays": 365, "exclude": ["scratch"], "actor": "updated_by" },
      "columns": {
        "_version": "integer", "deleted_on_ref": "boolean", "entity_key": "uuid",
        "id": "uuid", "instruction": "string", "position": "integer",
        "recipe_id": "uuid", "ref_id": "uuid", "scratch": "string",
        "timings": "json", "updated_at": "dateTime", "updated_by": "uuid"
      }
    }
  ]
}
```

### Value classes and canonical rows

A column's value class comes from its field's type, as the schema runtime's
JSON tells values apart, and from the SQL type the column is stored as: a
scalar's `sql` type mapping, or the type its traits infer without one. Each
class has one rule that turns what Postgres
returns, in `to_jsonb` of a live row or in a history image, into the
canonical JSON:

| Class | Fields | Canonical JSON |
| --- | --- | --- |
| `string` | `string`, and string scalars stored as `TEXT`, `VARCHAR`, `CITEXT` or `INET` | The string. |
| `enum` | An enum | The member's value. |
| `integer` | Number scalars stored as `BIGINT`, `INTEGER` or `SMALLINT` (`Generic.Int64`) | The digits, exactly, however wide. |
| `number` | `number`, number scalars stored as `DOUBLE PRECISION`, `REAL`, `NUMERIC` or `DECIMAL` | The exact decimal value as `JSON.stringify` lays out a number: `1.5`, `1e+21`, `1.5e-7`. |
| `decimal` | String scalars stored as `NUMERIC` or `DECIMAL` (`Generic.Decimal`, #662) | The exact decimal in plain notation as a JSON string: `"1.5"`, `"0"`, `"-2.25"`, never an exponent, a trailing fraction zero or `-0`. |
| `boolean` | `boolean` | `true` or `false`. |
| `uuid` | `Identity.UUID`, `Identity.UserID`, a to-one relation to a UUID key | base62, the scalar core's form (`2tLrGjz6ktIRCukXDsqykS`). |
| `dateTime` | `Temporal.DateTime` | RFC 3339 in UTC with `Z` (`2026-09-01T10:00:00.12Z`), whatever the session's time zone. |
| `date` | `Temporal.Date` | `2026-09-01`. |
| `time` | `Temporal.Time` | `18:00:00`, with a fraction of a second when there is one. |
| `duration` | `Temporal.Duration` | The scalar core's form: `1h30m0s`, `1.5s`, `500ms`, `1500us`. A day is 24 hours; months and years are refused. |
| `json` | A scalar stored as `JSONB` (`Generic.JSON`, `Generic.StringMap`), an object type in a `@jsonField` column, a map | The value with object members sorted by key, no whitespace, numbers as `number`. |
| `vector` | `Embedding.Vector` with `dimensions`, stored as `vector(n)` (#662) | A JSON array of finite numbers, each as `number`, with no whitespace: `[0.5,-1,2]`. |

A list adds `[]` to its element's class (`uuid[]`) and a list of lists
`[][]`. A `@jsonField` value and a list of lists live in a `JSONB` column;
an element there that is not an object type or a JSON value keeps its own
class (`integer[][]`). A graph member with a field no class reads fails
generation, naming
the field and its SQL type: `Geo.Location`, a JSON object stored as
`POINT`, and an `Embedding.Vector` without `dimensions`, a JSON array
stored as `TEXT`. The contract, with every rule and its
vectors in `runtime/versiongraph/testdata/canonical`, is in
[runtime/versiongraph/README.md](https://github.com/parable-work/superschematic/blob/main/runtime/versiongraph/README.md#canonical-rows).
The Go package `github.com/parable-work/superschematic/runtime/versiongraph/go/canonical`
implements the Postgres rules, and the Postgres adapter normalizes every
row it reads with it.

## The engine and its adapters

The Go engine (package `engine` in `runtime/versiongraph/go`) implements
every graph operation once: create a primary line, branch, save, arrange,
commit, seal, merge, rebase, revert, release, released, materialize, compose, diff,
history, discard and sweep, with the walk ceiling, the schema-epoch check
and the named errors. It reads and writes canonical rows only, takes every
id as a UUID in its canonical form (base62) or hyphenated, and takes an
actor for every write. A save, a commit and a merge may name the time they
are written at, for a caller holding the engine's import permission
([Write times](#write-times)).

A branch starts a change set at the head of the ref it branches, or at a
commit you name: any commit of the ref's root. A change set that starts at
an older commit composes to that commit's tree, and its merge is three-way
against it, which is what an edit of a copy taken at that commit needs: a
change the line made since stays, and an entity both changed conflicts
with the old commit's value as the base. A base that does not exist is
`not_found`, and another root's `root_mismatch`.

An entity's history lists the commits of its root's primary line that
changed it, newest first, each with what it did and, but for a delete, the
entity's row as of that commit: the row version the commit pinned, read
from history, which is the row the commit's tree holds. It reads no tree.

It reaches storage only through the interface in package `storage`: read
and lock refs, read a ref's rows, upsert and remove a member row, read
history images by `(id, _version)`, read and write commits, patches,
snapshots and the release pointer, take the next sequence under a root
lock, walk commits, read discarded refs and idle change sets, prune and
take the sweep lock. It asks the adapter for one transaction per
operation. Every language's engine has a Postgres adapter and a SQLite
adapter; another database needs its own implementation of that
interface.

| Language | Engine | Postgres adapter | SQLite adapter | Scenarios |
| --- | --- | --- | --- | --- |
| Go | package `engine`; each operation takes a `context.Context` | package `postgres`, over pgx (`postgres.Pgx`) | [package `sqlite`](#the-go-sqlite-adapter), over `database/sql` and a driver you pick | `make versiongraph-scenarios` |
| TypeScript | [`Engine`](#use-the-engine-from-typescript), whose operations return promises, and `SyncEngine`, whose operations return their values | `PostgresAdapter`, over `pg` (`pgPool`, `pgClient`) | [`SqliteAdapter`](#the-typescript-sqlite-adapter), a `SyncStorage` over `node:sqlite` or `bun:sqlite` (`nodeSqlite`, `bunSqlite`) | `make versiongraph-scenarios-ts` |
| Rust | [`Engine`](#use-the-engine-from-rust), `async` | `postgres::Adapter`, over tokio-postgres (`postgres::TokioPostgres`, the default `tokio-postgres` feature) | `sqlite::Adapter`, over rusqlite (`sqlite::Rusqlite`, the `rusqlite` feature) | `make versiongraph-scenarios-rust` |
| Python | [`Engine`](#use-the-engine-from-python), synchronous | `PostgresAdapter`, over psycopg 3 (`psycopg_client`, the `postgres` extra) | `SqliteAdapter`, over the standard library's `sqlite3` (`sqlite_client`) | `make versiongraph-scenarios-python` |

The Go, Rust and Python SQLite adapters port
[the TypeScript one](#the-typescript-sqlite-adapter) statement for
statement: one fixed layout of nine `STRICT` tables for every graph, in
which a member row keeps its content in one JSON column, with the same
stored forms and rules. The vectors in
[`runtime/versiongraph/testdata/sqlite`](https://github.com/parable-work/superschematic/tree/main/runtime/versiongraph/testdata/sqlite)
hold each to the TypeScript one, so a file one language writes reads the
same in every other. On a connection of its own, each begins a
transaction with `BEGIN IMMEDIATE`, which takes the file's write lock;
inside a transaction its caller holds, it runs as a savepoint, and the
TypeScript adapter can also run with no transaction control at all, as
D16's engine runs it. Each refuses a SQLite older than 3.37.0, the first
with `STRICT` tables, one whose `json_each` and `json_extract` do not
work, and a clock or a stored time more than 2^53 - 1 microseconds from
the epoch, past which TypeScript reads a number inexactly.

The layout is the adapter's own, not the tables sqlgen generates for a
graph, which the Postgres adapters read. Create it with the adapter's `createTables` (`CreateTables`,
`create_tables`), or run the statements its layout function returns from
migrations of your own. Since a kind's content is one JSON column, a
field a version adds needs no change to the tables: a live row reads it
as `null`.

### The Go Postgres adapter

Package `postgres` is the Go engine's Postgres adapter. It builds its
statements at run time from the descriptor, reads live rows with
`to_jsonb` and history images from their `data` column, and returns each
as a canonical row. It
writes a canonical row through `jsonb_populate_record`, turning a UUID into
the hyphenated form and a duration into interval text, and writes the ref,
the root, the tombstone and the audit columns itself. It reaches Postgres
through a small `Client` interface (a transaction, and a query and an exec
inside it); `postgres.Pgx` binds a pgx connection, pool or open
transaction, where it runs in a savepoint. `postgres.Options` names the
history actor setting, the schema's
[`history_actor_setting`](/superschematic/reference/naming/#history_actor_setting).

```go
adapter, err := postgres.New(descriptor, postgres.Options{})
eng, err := engine.New(descriptor, adapter.Storage(postgres.Pgx(pool)), engine.Options{SchemaEpoch: 1, SnapshotEvery: 32})
ref, err := eng.CreatePrimary(ctx, actor, root, "main")
```

### The Go SQLite adapter

Package `sqlite` keeps a graph in a SQLite file. It is the TypeScript
[SQLite adapter](#the-typescript-sqlite-adapter) ported statement for statement, with
the same fixed layout, stored forms and rules, so a file one writes reads
the same through the other. It reaches SQLite through a `Client` and
`Conn` of the shape of package `postgres`'s, and `sqlite.DB`,
`sqlite.DBConn` and `sqlite.DBTx` bind a `database/sql` pool, connection or
open transaction. The package imports no driver: the caller opens the
database with one, such as `modernc.org/sqlite`, whose errors carry
SQLite's extended result code as `Code() int`; `sqlite.Options.ResultCode`
reads it from another driver's. Over a pool or a connection each
transaction turns the connection's foreign keys on and begins with
`BEGIN IMMEDIATE`, and one begun with the context another's function was
given is a savepoint inside it; inside an open transaction each is a
savepoint. `Storage` refuses a connection whose foreign keys are off, a
SQLite older than 3.37.0, and one built without the JSON functions.

Give a pool's connections a busy timeout, as the DSN below does for
`modernc.org/sqlite`, which sets none: without one, a transaction that
finds another connection holding the write lock fails `SQLITE_BUSY` at
once rather than waiting. Open a file, since over a pool `:memory:` gives
each connection a database of its own. Begin a nested transaction with the
context the outer one's function was given: one begun with a fresh context
takes another connection, and under `SetMaxOpenConns(1)` waits for one
until its context ends.

```go
db, err := sql.Open("sqlite", "recipes.sqlite?_pragma=busy_timeout(5000)") // modernc.org/sqlite
client := sqlite.DB(db)
adapter, err := sqlite.New(descriptor, sqlite.Options{Graph: "recipe"})
err = adapter.CreateTables(ctx, client)
store, err := adapter.Storage(ctx, client)
eng, err := engine.New(descriptor, store, engine.Options{SchemaEpoch: 1, SnapshotEvery: 32})
```

```
make versiongraph-scenarios   # every scenario on SQLite, over a pool and inside a transaction the runner holds, the adapter's tests and the SQLite vectors; then every scenario through the Postgres adapter
```

### The primary line and the release pointer

A primary line takes writes only from `Merge`. `Save`, `Commit`, `Seal`
and `Revert` on it fail with `ErrPrimaryMergeOnly`: work happens on a
change set and merges in, and the merge commits in the same transaction,
with the message and tag its options give. A primary line's live rows
therefore always compose to its head commit. To start a line, branch a
change set from it (its base is empty until the line has a commit), and to
undo work, revert a change set and merge that.

`Release(root, commit, version)` points the root's release pointer at a
tagged commit of that root; an untagged commit is `ErrNotTagged`, and
another root's `ErrRootMismatch`. It is fenced by the pointer's `_version`:
0 writes the root's first pointer, and a pointer at another version is
`ErrVersionConflict`. A release writes no member rows, so a rollback is a
`Release` to an earlier tagged commit, and the pointer's history table is
the release log. `Released(root)` returns the pointer and the released
commit's tree; a root never released is `ErrNotFound`. Readers of released
content read `Released`, or `Materialize` of a tagged commit, rather than
member tables.

### Rebase

`Rebase(draft, version, resolutions)` catches a change set up with its
parent's head. It merges the parent's head into the change set, with the
change set's base as the merge base and its composed tree, uncommitted work
included, as ours. With conflicts left after `resolutions` it returns them
and writes nothing, as `Merge` does. Otherwise it writes the change set's
rows so it composes to the merged tree over the parent's head: it keeps a
row for each entity that differs from the new base, a tombstone where the
merged tree lacks one, and removes every other row it held, which reads
through. It moves `baseCommit` to the parent's head and commits on the
change set with its previous head as the parent (its new base when it had
no commit), so its `History` keeps its commits. On a change set already on
its parent's head it moves only the ref's `_version`; on a primary line it
is `ErrNoParent`.

### Write times

A save, a commit and a merge may name the time they are written at (#1043),
so an import of history made in another system writes each row and each
commit at the time it happened, and nothing is backdated with SQL
afterwards. No other operation takes a time, and a write that names none
is at the database's clock, as every write was before.

One rule holds every such write: a write names its own time only when its
caller holds the graph's import permission. An engine is given the
permission when it is made, and each write passes the time and the names
of the permissions its caller holds. An engine with no import permission
lets nobody. A write that names a time and may not is refused and writes
nothing: it is never written at the clock's time instead. The actor grants
nothing, whoever it is; the application decides which permissions a
caller holds, and passes them.

A generated facade's engine takes the permission from the DB service's
`outputs.sql.importPermission`, the name that also holds a TypeScript
repository's imported rows
([Importing rows with their times](/superschematic/guides/database-tables/#importing-rows-with-their-times)):

```ts
outputs: {
  sql: { importPermission: "recipes.import" },
}
```

| Language | The engine's import permission | The time and the permissions | Refused as |
| --- | --- | --- | --- |
| Go | `engine.Options{ImportPermission}` | `SaveWith(ctx, actor, ref, version, edits, SaveOptions{At, Permissions})`; `CommitOptions{At, Permissions}` on `Commit` and `Merge` | `ErrImportForbidden`, `ErrInvalidTime` |
| TypeScript | `importPermission` in the engine's options | `save(..., { at, permissions })`; `{ at, permissions }` in `commit`'s and `merge`'s options | `ImportForbiddenError`, `InvalidTimeError` |
| Rust | `engine.with_import_permission(name)` | `save_with(..., &SaveOptions { at, permissions })`; `at` and `permissions` in `CommitOptions` | `Error::ImportForbidden`, `Error::InvalidTime` |
| Python | `Engine(..., import_permission=name)` | `save(..., at=..., permissions=[...])`; `CommitOptions(message, tag, at, permissions)` | `ImportForbiddenError`, `InvalidTimeError` |

Their codes are `import_forbidden` and `invalid_time` in every language.
The engine holds a write that names a time to these rules, in this order,
and refuses it at the first it breaks, before it writes anything:

1. The permission. One of the write's permissions covers the engine's
   import permission, by the rule a route's permissions are held to: they
   are equal, or the import permission is nested under the held one with a
   dot. `recipes` and `recipes.import` cover `recipes.import`; `recipesx`,
   `recipe` and `recipes.import.steps` do not. Else it is
   `import_forbidden`.
2. The form. The time is a date-time with an offset, `Z` or numeric (RFC
   3339), kept to the microsecond: digits past it are dropped, and it is
   stored and read back in UTC. Anything else is `invalid_time`.
3. The clock. A time after the engine's clock is `invalid_time`: nothing
   is written in the future.
4. The commit it follows, for a commit and a merge. A commit is not
   before the commit it follows, the ref's head or, with no commit of its
   own, its base; a merge is not before its source's head either. Else it
   is `invalid_time`.

A save's time is the `updated_at` of every row it writes, and the
`created_at` of each row it creates on the ref. A commit's and a merge's
is the commit's `createdAt`, and the time of the rows a merge writes onto
its target. A history image's `recorded_at` and a ref's own `updated_at`
stay the database's clock.
[runtime/versiongraph/README.md](https://github.com/parable-work/superschematic/blob/main/runtime/versiongraph/README.md#write-times)
has the rules in full, the range a time may lie in and the storage
contract.

The routes `@graphOperations` generates take a commit's message and tag
and no time, and a table's routes take none either: a request names no
time through them, whatever its caller holds.

### Snapshots

A snapshot is a commit's full pin set, stored as `<graph>_snapshot_entry`
rows. A commit is snapshotted when it is `snapshotEvery` commits past the
nearest snapshot on its parent chain (counting from before the chain's
first commit), when it is tagged, and when it is released. `Materialize`
walks back to the nearest snapshot and lays the later commits' patches over
its pins, so a read touches at most `snapshotEvery` commits' patches and
one pin set. The walk ceiling stays as a guard. A commit whose tree is
empty has no entries to store, and reads as having no snapshot.

### Sweep

`Sweep(options)` is one maintenance pass in one transaction, and nothing
runs it unless a service does. It takes the
graph's sweep lock: on Postgres a transaction-scoped advisory lock keyed
by the ref table, and on SQLite the file's write lock, which the pass's
own transaction holds, so the lock is always free there. While another
pass holds it, the pass does nothing and reports `Skipped`. Otherwise, in
order, it:

1. discards every live change set with no write for `AbandonAfter`, when
   that is set (it is off by default), and leaves one that a write reaches
   after the pass read it, since it is no longer idle;
2. hard-deletes the member rows of refs discarded longer ago than
   `DiscardGrace` (default seven days), recording the actor in history; the
   refs and their commits stay as the audit trail, and their commits still
   materialize from history;
3. prunes each kind's history past its declared `retentionDays`, keeping
   every row version a patch or a snapshot pins, at most `PruneBatch` per
   kind;
4. when `BackfillSnapshots` is set, scans commit history and writes any
   missing snapshots required by the graph's rules.

Commits already write their own snapshots. Leave this option off for
recurring sweeps. For a one-time repair, set `BackfillSnapshots` in Go,
`backfillSnapshots` in TypeScript or `backfill_snapshots` in Rust and Python.

It writes as `SweepOptions.Actor` and returns a `SweepReport` of what it
did. `RunSweeper(ctx, interval, options, onPass)` runs a pass at once and
then every `interval` until `ctx` is done; since each pass takes the lock,
one replica sweeps at a time. Every language's Postgres adapter takes the
lock under the same key, so sweepers written in different languages
exclude each other too.

### Schema epochs

A commit records the graph's `schemaEpoch`, and every engine refuses to
read a commit from a newer epoch than its own (`schema_epoch`). Raise the
epoch when a version changes a member's content in a way a row written
before cannot be read as written: a column renamed, dropped, retyped, or
holding values that now mean something else. A column a kind gains needs no
epoch when it may be `null`: every row written before reads it as `null`. A
required one needs a `fill`, since a typed tree holds no row without it.

History keeps each row version as it was written, and a migration changes
only the live rows. So the schema declares the graph's *epoch steps*, which
say how a row written before each epoch reads at it, and the engine reads
every history image through them:

```ts
@versionGraph({
  schemaEpoch: 2,
  epochs: [
    {
      epoch: 2,
      kinds: {
        part: [
          { rename: { from: "heading", to: "title" } },
          { map: { column: "unit", values: [["tsp", "teaspoon"]] } }
        ],
        note: [{ fill: { column: "body", value: "" } }]
      }
    }
  ]
})
export abstract class Recipe {
```

A step lists, per kind, transforms applied in order: `rename` moves a
column's value to another name, `drop` removes a column, `fill` sets a
column a row lacks or holds as `null`, and `map` replaces a value equal to a
pair's first with its second. A kind is a member's class name in snake case,
the name its entity kind enum holds, and a column is named as the database
names it, not by its field, since a step may name one the schema no longer
has. No transform names a role column the member has (the entity key, row id,
ref, root, tombstone, version or author), renames a kind, or splits one. A
member that no longer declares `updatedBy` has no author, so a step drops its
`updated_by`. The core applies the steps (its `upgrade` operation), so every
language reads a tree the same way.

A step reads a column in the canonical form of the column the steps leave
its value in, so a column has the same form at every step that names it,
whatever a later step renames it to, and a renamed column needs no `map` to
its canonical form. The value a `fill` writes, and each new value of a
`map`, is put in that form too: a later `map` finds a decimal filled with
`1.5` as `"1.5"`, and a duration filled with `"90m"` as `"1h30m0s"`. A
column a step drops, or a value the class it ends in does not read, is the
JSON history holds, or the step wrote: on Postgres a UUID there is
hyphenated and a `NUMERIC` is a number. Changing a column's type changes the
form the steps before it read, since a step does not say what type a column
had: a `map` of a column whose type may change lists each value in both
forms, as `[["1.5", "9"], [1.5, "9"]]` does for a decimal. A row the steps
leave with a column its kind does not have, or with a value its column's
class does not read, is `schema_epoch`.

Three rules keep every commit readable:

- Declare a step in the change that raises `schemaEpoch` to its epoch. A
  raised epoch with no step at it is allowed: rows written before it read as
  they were written.
- Never add, change or remove a step at an epoch a deployed version has
  reached. Commits at that epoch were written without it, and one that
  holds a row an older commit pinned is then refused (`schema_epoch`). Put
  the change in a step at a new epoch.
- Keep every step for as long as a commit from before it is read.

The migration planner says which step a column needs that a member renames
or drops, content or not, or that its content gains as required, and reports
a step that changes behind the deployed epoch
([Schema migrations](/superschematic/reference/migrations/#versioned-tables-and-version-graphs)).

The build refuses, naming the root and the place (`epochs[0].kinds.part[1]`):

- an epoch that is not an integer from 1 to 2^53 - 1, is above
  `schemaEpoch`, or does not follow the step before it;
- a step that names no kind, or one that is no member's, and a kind with no
  transform;
- a transform that is not exactly one of `rename`, `drop`, `fill` and
  `map`, names a role column, or renames a column to itself; a `fill` with
  `null`; a `map` whose `values` are not `[old, new]` pairs or map one value
  twice;
- a column a `rename` or a `fill` writes that no later transform renames or
  drops and the member does not have;
- a number past 2^53 - 1 either way, which TypeScript would round.

The generated facades build their engine with the steps, and the file of
each holds them: `RecipeGraphEpochs` in Go and TypeScript,
`RECIPE_GRAPH_EPOCHS` in Rust and Python, which a graph that declares none
does not have. The routes of `@graphOperations` run on those facades. An
engine you build yourself takes the same document:

| Language | Steps |
| --- | --- |
| Go | `engine.Options{SchemaEpoch: 2, Epochs: steps}`, `steps` the JSON |
| TypeScript | `{ schemaEpoch: 2, epochs: steps }`, the steps or their JSON |
| Rust | `Engine::new(...)?.with_epochs(steps)?`, `steps` the JSON |
| Python | `Engine(..., schema_epoch=2, epochs=steps)`, the steps or their JSON |

Each step's epoch is at most the engine's, and the engine refuses steps the
core finds malformed (`invalid_transform`) when it is built.

Write the migration so the live rows end as the steps read the images: a
rename or retype in the schema renames or retypes the column, and a change
of what a value means needs a data migration (an `UPDATE` of the member's
table) that writes the live rows as the step reads the images. A member
with `released: true` keeps its released rows in `<Member>Released`, which
no step reads: migrate that table's rows the same way.

With steps, every tree is read at the engine's epoch: `Materialize` reads a
commit's images and, when a step lies above the commit's epoch, reads them
through it, and compose, diff, merge, rebase, revert and release read every
tree that way. A commit's recorded `contentHash` stays the hash of its tree
at its own epoch, so once a step lies between them `Materialize` returns
another hash than `History` lists.

A commit is read at its own epoch, so it pins only row versions written at
that epoch. A ref's first commit after the epoch rose (its last commit, or
its base, is from before the step; or it has neither) is an *epoch
boundary*: it writes every entity of the ref's tree again onto the ref, as
the new epoch reads it, and is snapshotted with those rows, so no later
read walks past it to the older epoch. That costs one row write per entity,
once per ref per epoch. Later commits of a change set whose base is still
from before the step write again, onto the change set, any row they pin
that reads through from that base.

What stays refused, as `schema_epoch`:

- A commit from a newer epoch than the engine's. Reading back is not
  sound: `drop` and `fill` lose what a row held, `map` can fold two values
  into one, and an older build does not know the steps declared after it.
- A tree whose rows were pinned by commits of different epochs with a step
  between them, which an engine without the step wrote after the epoch
  rose. Declare a step with the epoch it belongs to, not after commits at
  that epoch exist.
- A row the steps leave in another shape than its kind has.

`engine.ErrorCode(err)` names an error with a code every language's engine
shares (`version_conflict`, `ref_sealed`, `primary_merge_only`,
`not_tagged`, `no_parent`, and the core's codes). The
scenarios in `runtime/versiongraph/testdata/scenarios` run sequences of
operations over canonical rows, with the expected trees, content hashes,
conflicts and errors, against the fixture in
`runtime/versiongraph/testdata/fixture`; the Go, TypeScript, Rust and
Python engines run every one on SQLite and on Postgres. A scenario names
the roots it uses, gives each of its SQL steps a statement per backend,
and may run a step on one backend only, as the steps that hold the sweep
lock run on Postgres only. Each language's target (in the
[table above](#the-engine-and-its-adapters)) runs the SQLite pass first,
which needs no database server, and then the Postgres pass, which needs
`SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL` and fails without it.
Their format is in
[runtime/versiongraph/README.md](https://github.com/parable-work/superschematic/blob/main/runtime/versiongraph/README.md#scenarios).

## The generated facade

When a DB schema declares a graph, the Go ORM generator writes
`versiongraph_<name>.go` beside the repositories, and puts the declarations
every graph's facade shares (`GraphEdits`, `GraphSweepOptions`,
`GraphSweepReport`, the named errors, `DefaultWalkCeiling`,
`DefaultDiscardGrace`) in `database.go`. `db.RecipeGraph()` returns a typed
`RecipeGraph`, which runs each operation on the engine and its Postgres
adapter. By default each operation opens its own transaction on the ORM's
pool. Each operation needs a user in the context (`WithUserID`) as its actor
or returns `ErrNoUserInContext`. The two exceptions, `Sweep` and
`RunSweeper`, use `GraphSweepOptions.Actor`. Every write through a ref takes
the ref's expected `_version` and fails with `ErrVersionConflict` when the
ref has moved on. A ref or commit that does not exist, or a discarded ref,
is `ErrNotFound`.

To commit a release and application records together, call
`bound, err := g.WithTx(tx)` inside the callback of `db.Transaction` or
`db.TransactionWith`. Use the returned graph only inside that callback.
It must belong to the same database as `tx`. Each operation opens a
savepoint. A failed operation rolls back to that savepoint. Return the
error from the callback to roll back all operations and application writes.
A bound graph refuses sweeps. The original graph keeps its own transactions.

From the ORM's own tests, a recipe's first draft branched, edited,
committed, merged as a tagged version and released:

```go
ctx := WithUserID(context.Background(), cook)
g := db.RecipeGraph()

main, err := g.CreatePrimary(ctx, *recipe.Id, "main")
draft, err := g.Branch(ctx, *main.Id, "first draft")
saved, err := g.Save(ctx, *draft.Id, draft.Version, RecipeEdits{Step: GraphEdits[types.Step]{Upsert: []*types.Step{
	{Position: 1, Instruction: "Mix", Timings: types.GenericJSON(`{"knead": 10, "rest": 30}`)},
	{Position: 2, Instruction: "Bake", Timings: types.GenericJSON(`{"oven": 40}`)},
}}})
_, err = g.Commit(ctx, *draft.Id, saved.Ref.Version, RecipeCommitOptions{Message: "first draft"})

// The only write a primary line takes is a merge. Tag makes the commit published version 1.
first, err := g.Merge(ctx, *draft.Id, *main.Id, main.Version, nil, RecipeCommitOptions{Message: "first", Tag: true})
release, err := g.Release(ctx, *recipe.Id, *first.Commit.Id, 0) // 0: the first release
released, err := g.Released(ctx, *recipe.Id)                    // the pointer and the released tree
```

| Method | Does |
| --- | --- |
| `CreatePrimary(ctx, root, name)` | Creates a primary line of `root`. |
| `Branch(ctx, fromRef, name)` | Creates a change set of `fromRef` whose base is `fromRef`'s head commit. |
| `BranchAt(ctx, fromRef, name, base)` | Creates a change set of `fromRef` whose base is the commit `base` points to, a commit of the ref's root, or `fromRef`'s head when `base` is nil. `ErrNotFound` for a commit that does not exist, `ErrRootMismatch` for another root's. |
| `Save(ctx, ref, version, RecipeEdits)` | On a change set, applies each kind's `GraphEdits[T]`: `Upsert` writes each row as the ref's override of its entity, found by `EntityKey` (a row without one is a new entity, whose key the database generates). Every ref holds its own row of an entity, so the row's id is never the caller's: Save ignores it and the table's default generates it, whether the `@key` is `AutoGenerate<Identity.UUID>` or a plain `Identity.UUID`. `Delete` writes a row that deletes the entity on the ref; `Unset` removes the ref's own row, so the ref reads the entity through its base again. A sealed ref refuses it with `ErrRefSealed`, a primary line with `ErrPrimaryMergeOnly`. A row the core would refuse in a tree, such as one whose order column holds no order key, is the core's `invalid_row`, and the save writes nothing. |
| `Arrange(ctx, ref, version, kind, parent, keys)` | On a change set, puts one parent's children of `kind` in the order `keys` gives ([Order keys](#order-keys)): the longest run already in order keeps its keys, and each other child's new key is written as the ref's row of it. `parent` is a pointer, nil for the rows with no parent. It returns what `Save` returns, the ref and the rows written, and moves the ref's `_version` also when nothing moved. The core's `invalid_arrangement` and `order_not_a_key` come back as a `*versiongraph.Error` with that `Code`. `ErrRefSealed` on a sealed ref, `ErrPrimaryMergeOnly` on a primary line. |
| `SaveWith(ctx, ref, version, RecipeEdits, RecipeSaveOptions)` | `Save` at a time ([Write times](#write-times)): `At` is the time of the rows it writes, held to `Permissions`, the permissions the caller holds. `ErrImportForbidden` when they do not cover the graph's import permission or it has none, and `ErrInvalidTime` for a time the engine does not take. With no `At` it is `Save`. |
| `OrderKeys(before, after, count)` | `count` order keys that sort strictly between `before` and `after`, the start and the end when empty. No transaction and no user. |
| `Commit(ctx, ref, version, RecipeCommitOptions)` | Composes a change set, checks the tree with `validate`, diffs it against the ref's last commit (or its base), and writes a commit with one patch per changed entity pinning the winning row's `(id, _version)`. Moves the ref's head. `Message` is stored; `Tag` takes the root's next `sequence`, which makes the commit a published version. `At` and `Permissions` write it at a time, as `SaveWith`'s do. `ErrNothingToCommit` when nothing changed; an `*InvalidTreeError` (`ErrInvalidTree`) lists what `validate` found; `ErrPrimaryMergeOnly` on a primary line. |
| `Seal(ctx, ref, version)` | Commits a change set when it has changes and sets `sealedAt`. The ref then refuses writes. `ErrPrimaryMergeOnly` on a primary line. |
| `Merge(ctx, source, target, targetVersion, resolutions, RecipeCommitOptions)` | Merges the source's head commit into the target against the source's base. Without conflicts it writes the result onto the target and commits in the same transaction, with the options' message and tag, at the options' `At` when they name one. It is the only write a primary line takes. With conflicts left after `resolutions` it returns them as `[]RecipeConflict` (kind, entity key, unit path, the base, ours and theirs values, the fields that differ in a group or a whole entity, and each side's author) and writes nothing. A `RecipeResolution` takes a side (`versiongraph.Take`) or gives a value for one conflict's path. |
| `Rebase(ctx, draft, version, resolutions)` | Catches a change set up with its parent's head ([Rebase](#rebase)), returning a `RecipeMergeResult`: the moved change set and its commit, or the conflicts, with nothing written. `ErrNoParent` on a primary line. |
| `Revert(ctx, ref, version, toCommit)` | Writes the rows that make a change set compose to `toCommit`'s tree, and commits. History is never rewritten. `ErrPrimaryMergeOnly` on a primary line. |
| `Release(ctx, root, commit, version)` | Points the root's release at a tagged commit, fenced by the pointer's `_version` (0 for the first release), and returns the typed `RecipeRelease`. In the same transaction it rewrites the root's rows in each [released table](#released-rows). `ErrNotTagged` for an untagged commit. |
| `Released(ctx, root)` | The release pointer and the released commit's tree, as `RecipeReleased`. `ErrNotFound` before the first release. |
| `Materialize(ctx, commit)` | Reads a commit's tree: the nearest snapshot on its chain with each later commit's patches laid over it, the nearest winning and a `DELETE` removing the entity. |
| `Compose(ctx, ref)` | Reads a ref's tree: its base commit's tree with its own rows laid over it. |
| `Diff(ctx, from, to)` | The `[]RecipeChange` between two commits' trees. |
| `History(ctx, ref)` | The commits the ref wrote, newest first. |
| `EntityHistory(ctx, root, kind, key)` | The commits of the root's primary line that changed one entity, newest first, as `[]RecipeEntityChange`: each commit, what it did to the entity (`ADD`, `UPDATE` or `DELETE`) and the entity's row as of the commit, a `*RecipeRow` whose member of the entity's kind is set (`Row.Step`); nil for a `DELETE`. It reads the line's commits, the entity's patches among them and the row versions they pin, at most the walk ceiling of commits, and no tree. An entity no commit changed lists nothing. |
| `Discard(ctx, ref, version)` | Soft-deletes the ref, which frees its name. |
| `Sweep(ctx, GraphSweepOptions)` | One maintenance pass ([Sweep](#sweep)) in a transaction of its own; returns a `GraphSweepReport`. `ErrNoActor` without an actor. |
| `RunSweeper(ctx, interval, GraphSweepOptions, onPass)` | Runs `Sweep` at once and every `interval` until `ctx` is done, and returns `ctx`'s error. |

A tree comes back as `RecipeTree`: a slice of typed rows per kind, the
content hash and any compose findings. The facade turns a typed edit into a
canonical row from each field's JSON, and a canonical row back into a typed
value, so a field comes back in its canonical form: an instant in UTC, a
time of day as `HH:MM:SS`. A conflict's values and a change's row are
canonical JSON.

A conflict names its unit as an edit and a tree's row do, by the schema's
field, in every language's facade: `Path` is `/contentHash` for the column
`content_hash`, `/timings/bake` for an entry of a keyed field, `/body` for
a group and `""` for the whole entity, and `Fields` lists the fields that
differ in a group or a whole entity. A group's value and a whole entity's
row are JSON keyed by field. A resolution is keyed as its conflict was
reported; the facade reads its path, and a group's value, by field, and by
column too.

`Materialize` stops with `ErrWalkCeiling` after `DefaultWalkCeiling`
(4096) commits; `g.WithWalkCeiling(n)` returns a graph with another
ceiling. It refuses a commit whose `schemaEpoch` is newer than the one the
ORM was generated with (`RecipeGraphSchemaEpoch`) with `ErrSchemaEpoch`.
`RecipeGraphSnapshotEvery` is the graph's snapshot interval, and
`RecipeGraphEpochs` its [epoch steps](#schema-epochs), a constant the ORM
has only when the graph declares some. `RecipeGraphImportPermission` is its
import permission, which the ORM has only when the DB service sets
`outputs.sql.importPermission`:

```go
at := RecipeSaveOptions{At: "2019-03-04T05:06:07Z", Permissions: []string{RecipeGraphImportPermission}}
saved, err := g.SaveWith(ctx, *draft.Id, draft.Version, edits, at)
```

The other named errors are `ErrEntityNotFound` (deleting or unsetting an
entity the ref does not hold), `ErrHistoryMissing` (a row version a commit
names is gone from history), `ErrRootMismatch` (two refs, or a ref and a
commit, of different roots), `ErrMergeIntoItself`, `ErrNameTaken` (the
root already has a live ref of that name), `ErrPrimaryMergeOnly`,
`ErrNotTagged`, `ErrNoParent`, `ErrNoActor`, and `ErrImportForbidden` and
`ErrInvalidTime` ([Write times](#write-times)). They are the engine's errors;
the engine's `ErrVersionConflict` and `ErrNotFound` also match the ORM's.

## Link the core

An ORM whose schema declares a graph imports the version-graph runtime's
Go module (the binding, `engine`, `postgres` and `canonical`), the module
the naming key
[`versiongraph_go_module`](/superschematic/reference/naming/#versiongraph_go_module)
names (default `github.com/parable-work/superschematic/runtime/versiongraph/go`).
With `CGO_ENABLED=0`, build the WebAssembly module first. Run
`make versiongraph-wasm` in a checkout of Superschematic. This stages
`runtime/versiongraph/go/lib/superschematic_versiongraph.wasm`. Point the
consuming module's Go replacement for the binding at that checkout's
`runtime/versiongraph/go`. The Go compiler embeds the staged module. The
binding runs it with wazero and needs no native archive. The
`versiongraph_wasm` build tag also selects this path with cgo enabled.

By default, a build with `CGO_ENABLED=1` links the core's static archive
through cgo. It needs a C compiler and the archive.

```
scripts/versiongraph-archive.sh           # build it; prints -L<dir>
export CGO_LDFLAGS="$(scripts/superscalar-dep.sh --print) $(scripts/versiongraph-archive.sh --print)"
```

The script builds the crate with cargo and stages
`libsuperschematic_versiongraph.a` under
`runtime/versiongraph/go/lib/<goos>_<goarch>`, where the binding looks for
it. With
[`[paths] versiongraph_go`](/superschematic/reference/naming/#pathsversiongraph_go)
pointing at a checkout, the generated `go.mod` replaces the binding with
that checkout and finds the staged archive without the flag. A public API
whose `authDb` declares a graph carries the same replace, since the ORM's
own does not reach it. In this repository `make setup` and
`make versiongraph` build the archive, and the Makefile puts its directory
in `CGO_LDFLAGS`.

The binding ships link flags for linux and darwin on amd64 and arm64.

## Use the core from TypeScript

`@superschematic/versiongraph` runs the same core in the browser, bun and
Node. It ships the `wasm32-unknown-unknown` build and compiled ES modules,
and its core entry has no dependencies and no generated glue and types
every input and output of the contract.

```ts
import { init, VersionGraphError, type Descriptor } from "@superschematic/versiongraph";
import recipe from "./versiongraph/recipe.json" with { type: "json" };

const descriptor = recipe as Descriptor;
const graph = await init();

const { tree, findings } = graph.compose({ descriptor, base, overlay });
const { merged, conflicts, entities } = graph.merge({ descriptor, base, ours, theirs });
const { changes } = graph.diff({ descriptor, from: base, to: tree });
const { contentHash } = graph.contentHash({ descriptor, tree });

try {
  graph.validate({ descriptor, tree: { recipe_step: [] } });
} catch (error) {
  if (error instanceof VersionGraphError) console.log(error.code); // "unknown_kind"
}
```

`init(source?, options?)` compiles and instantiates the module; every
operation on the graph it returns is synchronous. `source` is the module's
bytes, a URL, a `Response` or a promise of one, or a compiled
`WebAssembly.Module`. Without it, `init` loads the
`superschematic_versiongraph.wasm` shipped next to the package's `index.js`,
found with `new URL(..., import.meta.url)`: fetched in a browser (a bundler
that understands that pattern copies the file into the build), and read
from disk under bun and Node. A server that sends the module as
`application/wasm` lets the browser compile it while it downloads. The file
is also exported as
`@superschematic/versiongraph/superschematic_versiongraph.wasm`.

| Method | Operation | Input and output types |
| --- | --- | --- |
| `compose` | `compose` | `ComposeInput`, `ComposeOutput` |
| `merge` | `merge` | `MergeInput`, `MergeOutput` |
| `diff` | `diff` | `DiffInput`, `DiffOutput` |
| `contentHash` | `content_hash` | `TreeInput`, `ContentHashOutput` |
| `validate` | `validate` | `TreeInput`, `ValidateOutput` |
| `run(operation, json)` | any, by its contract name | JSON text in, JSON text out |

A refused input throws a `VersionGraphError`, whose `code` is the
contract's error code (`ErrorCode`) and whose `message` is the core's.
Every type names its members as the contract does, and rows are plain
objects keyed by column name, the form the Go shell sends the core.

`JSON.parse` reads a number as a double, so a numeric column wider than 53
bits would lose digits on the way back. `options.parse` and
`options.stringify` replace the JSON codec, for example with a reviver that
returns `JSON.rawJSON(context.source)` for each number. An order column
needs neither: the core refuses one outside the integers a double holds
exactly.

The package's test suite runs every vector through the package. It decodes
each vector's input and output through the package's types, with one
decoder per member that the compiler requires to cover each type exactly
and a check of each literal union's values, and compares the decoded JSON,
member order included, with the vector. It also fails when a member or
literal of the types appears in no vector. A member or literal that is
missing, extra or misnamed in the types therefore fails it.

## Use the engine from TypeScript

`@superschematic/versiongraph` also carries the TypeScript engine, its
Postgres and SQLite adapters and the base of the generated TypeScript
facade. They port the Go engine and its Postgres adapter rule for rule,
pass the same
[scenarios](https://github.com/parable-work/superschematic/tree/main/runtime/versiongraph/testdata/scenarios)
on Postgres and on SQLite, and fail with the same error codes. Each has
an entry point of its own, so the core's entry loads in a browser without
them:

| Entry | Holds |
| --- | --- |
| `@superschematic/versiongraph/engine` | `Engine` and `SyncEngine`, the storage interfaces (`Storage` and `Tx`, `SyncStorage` and `SyncTx`), the named errors and `errorCode`, and the canonical rules (`canonicalRow`, `canonicalValue`) with the exact JSON codec they read with. |
| `@superschematic/versiongraph/postgres` | `PostgresAdapter`, its `Client` interface, and `pgPool` and `pgClient`, which bind the npm package `pg`. |
| `@superschematic/versiongraph/sqlite` | `SqliteAdapter`, its `SqliteClient` interface and `SqliteError`, `sqliteLayout`, `minSqliteVersion`, and `nodeSqlite` and `bunSqlite`, which bind `node:sqlite` and `bun:sqlite`. |
| `@superschematic/versiongraph/facade` | `VersionGraphFacade`, which each generated `<Name>Graph` extends, and the types it returns. |

`pg` is an optional peer dependency. The bindings use only the methods they
call on a pool or a client, so no entry imports it: install it to use
`pgPool` or `pgClient`, or implement `Client` over another driver. A
`Client` runs a transaction, and a `query` inside it that returns every
column as the text Postgres writes, so no driver's type parsing touches a
date, a time, an interval, a numeric or a bigint. `pgPool` takes a
connection of the pool per transaction; `pgClient` runs transactions one
at a time on one connection, and with `{ savepoint: true }` as savepoints
of a transaction the caller holds.

```ts
import pg from "pg";
import { Engine } from "@superschematic/versiongraph/engine";
import { PostgresAdapter, pgPool } from "@superschematic/versiongraph/postgres";

const pool = new pg.Pool({ connectionString });
const adapter = new PostgresAdapter(descriptor, { historyActorSetting: "superschematic.history_actor_id" });
const engine = await Engine.create(descriptor, adapter.storage(pgPool(pool)), { schemaEpoch: 1, snapshotEvery: 32 });

const main = await engine.createPrimary(actor, root, "main");
const draft = await engine.branch(actor, main.id, "draft");
const saved = await engine.save(actor, draft.id, draft.version, {
  step: { upsert: ['{"entity_key": null, "position": 1, "instruction": "Mix", "timings": {}}'] },
});
```

The engine's methods take the Go engine's arguments in the same order,
with the actor first on every write, and return promises. A canonical row
is JSON text, as Go's `json.RawMessage` is, so a wide integer or numeric
keeps its digits: a tree is `Record<string, string[]>`, and a conflict's
values, a change's row, an entity change's row and a resolution's `value`
are JSON text. `branch(actor, fromRef, name, base?)` takes the commit a
change set starts at as its last argument. A
duration argument is in milliseconds. `runSweeper(intervalMs, options,
onPass, signal)` runs until its `AbortSignal` aborts and then rejects with
the signal's reason. It runs no pass when the signal has already aborted,
and a pass under way when it aborts finishes first, where Go's
`RunSweeper` cancels that pass through its context. The named errors are
classes with the stable `code` the scenario files name
(`VersionConflictError` is a `NotFoundError`, as in Go); `errorCode(err)`
returns it, or the core's code for an input the core refused.

`SyncEngine` runs the same operations, written once, over synchronous
storage, for a database whose driver blocks, as SQLite's does in bun and
Node: `SyncStorage.transact<T>(fn: (tx: SyncTx) => T): T`, and `SyncTx` has
every method of `Tx` returning its value (`undefined` for the three with
none, so an async method does not type-check). Each operation returns its
value or throws, with `Engine`'s arguments, rules and errors, and a
`SyncTx` method or a `transact` that returns a promise ends it with a
`TypeError`. A `SyncEngine` is built over a core already instantiated,
which `initSync` from `@superschematic/versiongraph` instantiates without
awaiting: from the module's bytes or a compiled `WebAssembly.Module`, or,
given neither under bun and Node, from the wasm file the package ships. A
`SyncEngine` has no `runSweeper`, since a loop that waits between passes
would block its thread, so its host schedules `sweep`.

```ts
import { initSync } from "@superschematic/versiongraph";
import { SyncEngine } from "@superschematic/versiongraph/engine";

const engine = new SyncEngine(initSync(), descriptor, storage, { schemaEpoch: 1, snapshotEvery: 32 });
const main = engine.createPrimary(actor, root, "main");
```

### The TypeScript SQLite adapter

`SqliteAdapter` is a `SyncStorage` over SQLite, so a `SyncEngine` keeps a
graph in a SQLite file under bun or Node. Where the Postgres adapters use
the tables sqlgen generates for each graph, it owns one fixed layout of
nine `STRICT` tables, the same for every graph: `ref`, `ref_history`,
`commit`, `patch`, `snapshot_entry`, `release`, `release_history`, `member`
and `member_history`. Every row carries its graph's name, so one file
holds several graphs; a function the caller gives names each table and
index (`graph_ref` and so on by default). A member row keeps its kind's
role columns as columns and its other columns as one canonical JSON
object, so a kind needs no table of its own. Foreign keys check every edge
inside the layout; there is no root table, so the adapter itself refuses a
write through another graph's or another root's ref or commit.

```ts
import { DatabaseSync } from "node:sqlite";
import { initSync } from "@superschematic/versiongraph";
import { SyncEngine } from "@superschematic/versiongraph/engine";
import { SqliteAdapter, nodeSqlite } from "@superschematic/versiongraph/sqlite";

const client = nodeSqlite(new DatabaseSync("recipes.sqlite"));
const adapter = new SqliteAdapter(descriptor, { graph: "recipe" });
adapter.createTables(client);
const engine = new SyncEngine(initSync(), descriptor, adapter.storage(client), { schemaEpoch: 1, snapshotEvery: 32 });
```

SQLite has no trigger that can set `NEW`, so the adapter does in its own
statements what the generated triggers do on Postgres: it sets `_version`
(1, then the old version plus 1), writes each insert's and update's image
at the new version and a delete's at the old version plus 1 with the
kind's actor column set to the delete's actor, and leaves the kind's
`@versioned({ exclude })` columns out of every image. It reads those facts
from the descriptor's `history` (version 3), and prunes a kind's images
past its `retentionDays`, keeping every pinned one, as the prune function
does. Refs and release pointers keep history too. A transaction reads its
time once, from a clock option, and every write in it takes that time; ids
are version-4 UUIDs the adapter generates; and every value is stored in its
canonical form, so a row reads back as the canonical row it was written as.
A live row reads with every column its kind declares, `null` where the
stored row lacks one, as Postgres's `ADD COLUMN` without a `DEFAULT` gives
an existing row, and a history image reads as it was stored, as a Postgres
image does: one taken before its kind gained a column lacks it, which the
core reads as `null`.

On a connection of its own the adapter begins each transaction with
`BEGIN IMMEDIATE`, which takes the file's write lock, and runs one begun
inside another as a savepoint. With `callerTransaction: true` it runs
inside the transaction its caller holds and issues no transaction control,
for a host such as D16's engine that holds the transaction. With one
writer per file, a ref needs no lock of its own and the sweep lock is
always free. `sqliteLayout(tableName)` returns the layout's statements, one
statement each, for a caller that runs its own migrations. The adapter
refuses a SQLite older than 3.37.0 (`minSqliteVersion`, the first with
`STRICT` tables) and one without the JSON functions `json_each` and
`json_extract`.
`nodeSqlite(db)` and `bunSqlite(db)` bind an open `node:sqlite`
`DatabaseSync` and an open `bun:sqlite` `Database`; another driver
implements `SqliteClient` (`run`, `get` and `all` with numbered `?1`
parameters, and `exec`), whose errors carry SQLite's extended result code
in `code`. The Go adapter is package `sqlite`
([above](#the-go-sqlite-adapter)), the Rust engine has the same adapter
([below](#use-the-engine-from-rust)), and Python's is in
[Use the engine from Python](#use-the-engine-from-python).
The vectors in
[`runtime/versiongraph/testdata/sqlite`](https://github.com/parable-work/superschematic/tree/main/runtime/versiongraph/testdata/sqlite)
hold every language's adapter to this one: the layout's statements, a
database the TypeScript adapter wrote, as SQL text, and what it reads back
as, so a file one language's adapter writes reads the same in another's.

When a schema declares a graph, tsgen writes a typed facade per graph into
the TypeScript types package, `versiongraph/<name>.ts`, exported as
`./versiongraph`, and the package depends on the runtime package the
naming key
[`versiongraph_npm_package`](/superschematic/reference/naming/#versiongraph_npm_package)
names, at
[`[paths] versiongraph_typescript`](/superschematic/reference/naming/#pathsversiongraph_typescript)
when that is set. The file holds `RecipeGraphDescriptor`,
`RecipeGraphSchemaEpoch`, `RecipeGraphSnapshotEvery`, the typed tree,
edits, conflict, resolution and change types, and `RecipeGraph`,
`RecipeGraphEpochs` when the graph declares [epoch steps](#schema-epochs),
and `RecipeGraphImportPermission` when the DB service sets
`outputs.sql.importPermission`:

```ts
import { pgPool } from "@superschematic/versiongraph/postgres";
import { RecipeGraph } from "@schemas/recipes-db-types/versiongraph";

const graph = new RecipeGraph(pgPool(pool), { actor: userId });
const draft = await graph.branch(mainId, "rest longer");
const saved = await graph.save(draft.id, draft.version, { step: { upsert: [{ ...mix, instruction: "Mix well" }] } });
const { ref, commit } = await graph.commit(draft.id, saved.ref.version);
const merged = await graph.merge(draft.id, mainId, mainVersion, [], { message: "rest longer", tag: true });
const { tree } = await graph.released(recipeId);
```

`RecipeGraph` has the Go facade's operations, from `createPrimary` to
`runSweeper`, plus `withActor`, `withWalkCeiling` and `inTransaction`;
`branch(fromRef, name, base?)` is Go's `Branch` and `BranchAt`. A
conflict's `path`, its `fields` and the members of a group's value and of
a whole entity's row are the typed value's field names, and
`entityHistory` gives each entry's `row` as a typed value of its kind.
`inTransaction(tx)` is the graph in a transaction the caller holds, the
one of the database's repositories (`orm.transaction`) or a pg client
after `BEGIN`: each operation is a savepoint of it, so its writes commit
and roll back with the transaction's other writes. A generated API holds
each graph's facade in its `Deps`
([A version graph's operations](/superschematic/guides/api-routes/#a-version-graphs-operations)).
Every write records
the facade's `actor` and fails with `NoActorError` without one; a sweep
writes as its options' `actor`. It turns a typed value into a canonical
row through the value's JSON (an instant is its ISO string) and back
through the type's generated `parse<Type>FromJSON`, so a field comes back
in its canonical form: an instant as a `Date` in UTC, a time of day as
`HH:MM:SS`, a duration in the scalar core's form and a UUID in base62. A
relation field comes back as an object holding the target's key. The
TypeScript repositories (D79) leave a graph's own tables to the facade, so
refs, commits and release pointers come back as the engine's `Ref`,
`Commit` and `Release`.

`save`, `commit` and `merge` take the time they are written at and the
permissions their caller holds in their options
([Write times](#write-times)). A facade generated with no import
permission refuses a time with `ImportForbiddenError`:

```ts
const at = { at: "2019-03-04T05:06:07Z", permissions: caller.permissions };
const saved = await graph.save(draft.id, draft.version, { step: { upsert: [mix] } }, at);
const { commit } = await graph.commit(draft.id, saved.ref.version, { message: "imported", ...at });
```

```
make versiongraph-scenarios-ts   # every scenario on SQLite, the SQLite adapter's tests and the SQLite vectors; then every scenario, the canonical vectors against Postgres, the adapter's, the sweeper's and the facade's tests; a gained column end to end on each backend
```

The SQLite pass needs no database server. The Postgres pass needs
`SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL`, and the target fails
without it once the SQLite pass has run; CI runs it in the versiongraph
job.

## Use the engine from Rust

`superschematic-versiongraph-engine`
([runtime/versiongraph/rust-engine](https://github.com/parable-work/superschematic/tree/main/runtime/versiongraph/rust-engine))
is the Rust engine. It has every operation, rule and error code of the Go
engine, runs over the same kind of storage adapter, and calls the core
natively. Its operations are `async`. Its Postgres adapter
(`postgres::Adapter`) builds its statements from the descriptor at run
time and reaches Postgres through `postgres::Client`, a two-trait seam;
`postgres::TokioPostgres` binds one tokio-postgres connection and is on by
default (the `tokio-postgres` feature). A service that runs operations side
by side, or inside a transaction it holds, implements `Client` over its own
pool or transaction. Every scenario runs through it against Postgres
(`make versiongraph-scenarios-rust`).

Its SQLite adapter (`sqlite::Adapter`) is the TypeScript one's port: the
same fixed layout, statements and stored forms, so a file one writes the
other reads. It reaches SQLite through `sqlite::Client`, a two-trait seam
whose errors carry SQLite's extended result code; `sqlite::Rusqlite` binds
one rusqlite connection, with the SQLite rusqlite bundles, behind the
`rusqlite` feature, which is off by default. A transaction begins with
`BEGIN IMMEDIATE`, or as a savepoint inside a transaction the caller holds
on the connection, and a transaction a dropped operation left is rolled
back at once. rusqlite's calls are synchronous, so each statement blocks
the executor while SQLite runs it. The adapter refuses a SQLite older than
3.37.0, and one without working `json_each` and `json_extract`. Every
scenario runs through it too, with no database server; it reads the SQLite
vectors' database, which the TypeScript adapter wrote, as they say it
reads, and the script that wrote it, run through the Rust adapter, writes
the same file byte for byte.

The adapter's fixed layout also runs on Postgres, without a trigger
(`fixed::FixedLayout::with_dialect(fixed::Dialect::Postgres, ...)`), for
tables a caller's own migrations create, and inside a synchronous
transaction the caller holds: the caller implements `fixed::HostTx` over
it, `fixed::HostClient` makes that the layout's client, and
`Engine::run_on` runs each operation over it on the calling thread, with
no executor. Every scenario runs through it so, on SQLite and on Postgres.

```rust
use std::sync::Arc;
use superschematic_versiongraph_engine::{sqlite, Engine, Options};

let client = sqlite::Rusqlite::new(rusqlite::Connection::open("recipes.sqlite")?);
let adapter = Arc::new(sqlite::Adapter::new(descriptor, sqlite::Options { graph: "recipe".into(), ..Default::default() })?);
adapter.create_tables(&client).await?;
let engine = Engine::new(descriptor, Arc::new(adapter.storage(client).await?), Options { schema_epoch: 1, ..Options::default() })?;
```

```
make versiongraph-scenarios-rust   # every scenario, the SQLite adapter's tests and the SQLite vectors on SQLite; then every scenario and canonical vector through the Postgres adapter
```

When a DB schema declares a graph and its Rust types are on, the types
generator writes `src/versiongraph_<name>.rs` beside the types, and the
crate depends on the engine
([`versiongraph_rust_crate`](/superschematic/reference/naming/#versiongraph_rust_crate),
at [`[paths] versiongraph_rust`](/superschematic/reference/naming/#pathsversiongraph_rust)
when it is set). The file holds the descriptor
(`RECIPE_GRAPH_DESCRIPTOR`), the schema epoch and snapshot interval, the
[epoch steps](#schema-epochs) the graph declares (`RECIPE_GRAPH_EPOCHS`),
and a typed `RecipeGraph` with the Go facade's operations in Rust's
spelling:

```rust
use std::str::FromStr;
use schemas_recipes_types::{IdentityUUID, RecipeEdits, RecipeGraph, RecipeKindEdits};
use superschematic_versiongraph_engine::{postgres::TokioPostgres, CommitOptions};

let (client, connection) = tokio_postgres::connect(url, tokio_postgres::NoTls).await?;
tokio::spawn(connection);
let graph = RecipeGraph::postgres(TokioPostgres::new(client))?;

let main = graph.create_primary(&actor, &recipe, "main").await?;
let draft = graph.branch(&actor, &IdentityUUID::from_str(&main.id)?, "first draft").await?;
let draft_id = IdentityUUID::from_str(&draft.id)?;
let edits = RecipeEdits {
    step: RecipeKindEdits { upsert: vec![mix], ..RecipeKindEdits::default() },
    ..RecipeEdits::default()
};
let saved = graph.save(&actor, &draft_id, draft.version, &edits).await?;
graph.commit(&actor, &draft_id, saved.ref_.version, &CommitOptions::default()).await?;
let merged = graph
    .merge(&actor, &draft_id, &IdentityUUID::from_str(&main.id)?, main.version, &[],
        &CommitOptions { message: "first".into(), tag: true, ..CommitOptions::default() })
    .await?;
let tree = graph.materialize(&IdentityUUID::from_str(&merged.commit.unwrap().id)?).await?;
```

The Rust facade differs from the Go one where the languages do:

- `RecipeGraph::postgres(client)` builds it over the engine's Postgres
  adapter, and `RecipeGraph::new(storage)` over a `Storage` you give it.
- Every write takes its actor as an argument; there is no context user.
  `sweep` and `run_sweeper` write as `SweepOptions::actor`, and
  `run_sweeper` stops when its `shutdown` future completes, and lets a
  pass under way finish, where Go's `RunSweeper` cancels it.
- The types crate has no ORM, so refs, commits and release pointers come
  back as the engine's `Ref`, `Commit` and `Release`, with ids as canonical
  strings, rather than as typed rows.
- A typed row read back through the facade leaves its to-one relations
  (the root, the ref) `None`, since a canonical row holds only their keys.
- `branch_at(actor, from_ref, name, base)` is Go's `BranchAt`, with the
  base as an `Option`.
- An entity change's row is a `RecipeEntityRow`, an enum with a variant for
  each kind (`RecipeEntityRow::Step`), and a conflict's `fields` an
  `Option<Vec<String>>`. In a group's value and a whole entity's row a
  to-one relation is the object that holds its key.
- Errors are the engine's `Error`; `Error::code()` is the stable code
  (`version_conflict`, `primary_merge_only`, ...).
- `save_with(actor, ref_, version, edits, &SaveOptions)` is Go's
  `SaveWith`, and `commit` and `merge` take the engine's `CommitOptions`
  whole, its `at` and `permissions` among them
  ([Write times](#write-times)). The file holds
  `RECIPE_GRAPH_IMPORT_PERMISSION`, which `new` makes the engine with,
  when the DB service sets `outputs.sql.importPermission`:

  ```rust
  let at = SaveOptions { at: Some("2019-03-04T05:06:07Z".into()), permissions: caller_permissions };
  let saved = graph.save_with(&actor, &draft_id, draft.version, &edits, &at).await?;
  ```

The facade turns a typed edit into a canonical row from each field's serde
JSON, and a canonical row back into a typed value, so a field comes back in
its canonical form, as through the Go facade. `save_values` saves edits
held as JSON: each kind's under its kind (`"step"`), each upsert an object
of the kind's fields by their serde names. A caller that holds the rows as
JSON, such as the Rust server's graph routes, saves with it, since a typed
value needs members, such as the audit fields, that such a row does not
carry.

## Use the core from Python

`superschematic-versiongraph` (module `superschematic_versiongraph`,
[runtime/versiongraph/python](https://github.com/parable-work/superschematic/tree/main/runtime/versiongraph/python))
is the core for Python: a PyO3 extension module over the crate, built with
maturin as superscalar's Python binding is, for CPython 3.9 and newer. It
calls the core's Rust API natively, with the GIL released, and types every
input and output of the contract. It is not published yet; build it from a
checkout (`uv sync` in its directory, which needs cargo).

```python
import superschematic_versiongraph as vg

result = vg.compose({"descriptor": descriptor, "base": base, "overlay": overlay})
merged = vg.merge({"descriptor": descriptor, "base": base, "ours": ours, "theirs": theirs})
changes = vg.diff({"descriptor": descriptor, "from": base, "to": result["tree"]})["changes"]
content_hash = vg.content_hash({"descriptor": descriptor, "tree": result["tree"]})["contentHash"]

try:
    vg.validate({"descriptor": descriptor, "tree": {"recipe_step": []}})
except vg.VersionGraphError as error:
    print(error.code)  # "unknown_kind"
```

| Function | Operation | Input and output types |
| --- | --- | --- |
| `compose` | `compose` | `ComposeInput`, `ComposeOutput` |
| `merge` | `merge` | `MergeInput`, `MergeOutput` |
| `diff` | `diff` | `DiffInput`, `DiffOutput` |
| `content_hash` | `content_hash` | `TreeInput`, `ContentHashOutput` |
| `validate` | `validate` | `TreeInput`, `ValidateOutput` |
| `run(operation, json)` | any, by its contract name | JSON text or bytes in, JSON text out |

The types are `TypedDict`s and `Literal`s in
`superschematic_versiongraph.contract`, re-exported from the package, each
member named as the contract names it; inputs and outputs are plain dicts
and lists. A refused input raises `VersionGraphError`, whose `code` is the
contract's error code (`ErrorCode`) and whose `message` is the core's. An
operation name the core does not have raises `ValueError`.

The module-level functions encode with `json` and decode with
`json.loads`, which keeps an integer's digits however wide but reads a
number with a fraction or an exponent as a float, so a numeric column that
a double does not hold would lose digits. `VersionGraph(loads=..., dumps=...)`
gives the same methods over another codec, for example one that decodes
with `parse_float=decimal.Decimal` and writes a Decimal's digits back;
`run` leaves the JSON to the caller.

The package's tests run every core vector through `run` and through the
typed methods with an exact codec, and compare each output with the
vector, member order and number digits included, and through the
module-level functions when `json` reads the vector without loss. They
check each vector's input and output against the types
and fail when a member or literal of the types appears in no vector. `make
python` runs them under the default Python and under 3.9, and CI's python
job runs them too.

## Use the engine from Python

The same package carries the Python engine, its Postgres and SQLite
adapters and the base of the generated Python facade. They port the Go
engine and adapter, and the TypeScript SQLite adapter, rule for rule, pass
the same
[scenarios](https://github.com/parable-work/superschematic/tree/main/runtime/versiongraph/testdata/scenarios)
against Postgres and SQLite, and fail with the same error codes:

| Module | Holds |
| --- | --- |
| `superschematic_versiongraph.engine` | `Engine`, its options, results and `SweepOptions`, and `run_sweeper`. |
| `superschematic_versiongraph.storage` | The storage protocol (`Storage`, `Tx`) and the values it takes and returns. |
| `superschematic_versiongraph.errors` | The named errors and `error_code`. |
| `superschematic_versiongraph.canonical` | The canonical rules (`canonical_row`, `canonical_value`), over the exact JSON codec in `superschematic_versiongraph.exactjson`. |
| `superschematic_versiongraph.postgres` | `PostgresAdapter`, its `Client` protocol, and `psycopg_client`, which binds psycopg 3. |
| `superschematic_versiongraph.sqlite` | `SqliteAdapter`, `sqlite_layout`, its `Client` protocol, and `sqlite_client`, which binds the standard library's `sqlite3`. |
| `superschematic_versiongraph.facade` | `VersionGraphFacade`, which each generated `<Name>Graph` extends, and the types it returns. |

The operations are synchronous: each runs in one transaction and returns
when it commits. psycopg 3 is the `postgres` extra
(`superschematic-versiongraph[postgres]`); no module imports it until
`psycopg_client` is called, so the core and the engine load without it. A
`Client` runs a transaction, and a `query` inside it that takes Postgres's
own `$1` placeholders and returns every column as the text Postgres
writes, so no driver's type adaptation touches a date, a time, an
interval, a numeric or a bigint. `psycopg_client` runs each statement
through a raw cursor and reads the libpq result as text. Over a
`psycopg.Connection` it runs transactions one at a time; when the caller
already holds a transaction on the connection, the adapter's is a
savepoint of it. Over a `psycopg_pool.ConnectionPool` each transaction
takes a connection of its own. Another driver implements `Client` itself.

```python
import psycopg
from superschematic_versiongraph.engine import Engine, KindEdits
from superschematic_versiongraph.postgres import PostgresAdapter, psycopg_client

connection = psycopg.connect(url, autocommit=True)
adapter = PostgresAdapter(descriptor, history_actor_setting="superschematic.history_actor_id")
engine = Engine(descriptor, adapter.storage(psycopg_client(connection)), schema_epoch=1, snapshot_every=32)

main = engine.create_primary(actor, root, "main")
draft = engine.branch(actor, main.id, "draft")
saved = engine.save(actor, draft.id, draft.version, {
    "step": KindEdits(upsert=['{"entity_key": null, "position": 1, "instruction": "Mix", "timings": {}}']),
})
```

The engine's methods take the Go engine's arguments in the same order,
spelled in snake case, with the actor first on every write. A canonical
row is JSON text, as Go's `json.RawMessage` is, so a wide integer or
numeric keeps its digits: a tree is `Dict[str, List[str]]`, and a
conflict's values, a change's row and a resolution's `value` are JSON text.
Durations are `datetime.timedelta`. `run_sweeper(interval, options,
on_pass, stop)` runs until its `threading.Event` is set and then returns.
It runs no pass when the event is already set, and a pass under way when
it is set finishes first, where Go's `RunSweeper` cancels that pass through
its context. The named errors are exception classes with the stable `code`
the scenario files name (`VersionConflictError` is a `NotFoundError`, as
in Go); `error_code(err)` returns it, or the core's code for an input the
core refused.

`SqliteAdapter` keeps a graph in a SQLite file with the standard library
alone. It is the TypeScript SQLite adapter
([above](#the-typescript-sqlite-adapter)), statement for statement and stored form
for stored form, so a file either writes the other reads.
`sqlite_client(connection)` binds a `sqlite3.Connection` opened with
`isolation_level=None` (or `autocommit=True` from Python 3.12), so the
module begins no transaction on its own: the client begins each with
`BEGIN IMMEDIATE`, and runs one begun inside another, or while the caller
holds a transaction on the connection, as a savepoint of it. It turns the
connection's foreign keys on and refuses a SQLite older than 3.37.0, the
first with `STRICT` tables. A transaction's clock is the system's, in whole
microseconds, unless `clock` gives another.

```python
import sqlite3
from superschematic_versiongraph.engine import Engine
from superschematic_versiongraph.sqlite import SqliteAdapter, sqlite_client

client = sqlite_client(sqlite3.connect("recipes.sqlite", isolation_level=None))
adapter = SqliteAdapter(descriptor, graph="recipe")
adapter.create_tables(client)
engine = Engine(descriptor, adapter.storage(client), schema_epoch=1, snapshot_every=32)
```

When a schema declares a graph and its Python types are on, pygen writes
`<module>/versiongraph_<name>.py` beside the types, and the package
depends on the distribution the naming key
[`versiongraph_pypi_dist`](/superschematic/reference/naming/#versiongraph_pypi_dist)
names and imports the module
[`versiongraph_python_module`](/superschematic/reference/naming/#versiongraph_python_module)
names, from a uv path source at
[`[paths] versiongraph_python`](/superschematic/reference/naming/#pathsversiongraph_python)
when that is set. The file holds `RECIPE_GRAPH_DESCRIPTOR`, the schema
epoch and snapshot interval, the typed `RecipeTree` and `RecipeEdits`, and
`RecipeGraph`, `RECIPE_GRAPH_EPOCHS` when the graph declares
[epoch steps](#schema-epochs), and `RECIPE_GRAPH_IMPORT_PERMISSION` when
the DB service sets `outputs.sql.importPermission`:

```python
from schemas_types_recipes_db.types import Step
from schemas_types_recipes_db.versiongraph_recipe import RecipeEdits, RecipeGraph
from superschematic_versiongraph.facade import CommitOptions, TypedKindEdits, psycopg_client

graph = RecipeGraph(psycopg_client(pool), actor=user_id)
draft = graph.branch(main_id, "rest longer")
saved = graph.save(draft.id, draft.version, RecipeEdits(step=TypedKindEdits(upsert=[mix])))
committed = graph.commit(draft.id, saved.ref.version)
merged = graph.merge(draft.id, main_id, main_version, options=CommitOptions("rest longer", True))
released = graph.released(recipe_id).tree
```

`RecipeGraph` has the Go facade's operations, from `create_primary` to
`run_sweeper`, plus `with_actor` and `with_walk_ceiling`. Every write
records the facade's `actor` and fails with `NoActorError` without one; a
sweep writes as its options' `actor`. It turns a typed value into a
canonical row through the model's JSON (`model_dump(mode="json",
by_alias=True)`) and back through the model's `model_validate_json`, so a
field comes back in its canonical form: an instant as a `datetime` in UTC,
a time of day as `HH:MM:SS`, a duration in the scalar core's form and a
UUID in base62. A typed row read back leaves its to-one relations (the
root, the ref) `None`, since a canonical row holds only their keys. There
is no Python ORM, so refs, commits and release pointers come back as the
engine's `Ref`, `Commit` and `Release`.

`branch(from_ref, name, base=None)` takes the commit a change set starts
at. `merge` and `rebase` return a `TypedMergeResult` whose conflicts are
`TypedConflict`s, named by field, with `fields` for a group and a whole
entity. A whole entity's row leaves its to-one relations out, as a typed
row does, so the model validates it; a group's value holds one as the
object that holds its key. `entity_history` returns
`RecipeEntityChange`s, whose `row` is the model of the entity's kind.

`save` takes the time it is written at and the permissions its caller
holds as `at` and `permissions`, and `commit` and `merge` take them in
`CommitOptions` ([Write times](#write-times)). A facade generated with no
import permission refuses a time with `ImportForbiddenError`:

```python
saved = graph.save(draft.id, draft.version, edits, at="2019-03-04T05:06:07Z", permissions=caller_permissions)
graph.commit(draft.id, saved.ref.version, CommitOptions("imported", at="2019-03-04T05:06:07Z", permissions=caller_permissions))
```

```
make versiongraph-scenarios-python   # every scenario, the SQLite adapter's tests and the SQLite vectors on SQLite; then every scenario, the canonical vectors against Postgres, the adapter's, the sweeper's and the facade's tests
```

The SQLite pass needs no database server. The Postgres pass needs
`SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL`, and the target fails
without it once the SQLite pass has run; CI runs it in the versiongraph
job. `make python` runs the engine's tests that need no database, the
SQLite ones among them, on the default Python and on 3.9.

## Limits

- History is linear per row; a branch exists because each ref writes its
  own rows.
- The core reads whole trees, and `Materialize` walks commits back to the
  nearest snapshot, up to its ceiling.
- The facades name `Arrange`'s kind as they name a kind elsewhere: Go and
  Rust by the generated entity kind enum, Python by the descriptor's kind
  name (`"part"`), and TypeScript by the tree member (`"part"`), whose type
  lists only the kinds ordered by a string key.
- A member's `parent.of` names one type; a parent of several types is not
  supported.
- A graph's Postgres tables migrate as other tables do
  ([Schema migrations](/superschematic/reference/migrations/#versioned-tables-and-version-graphs)),
  but nothing rewrites history: commits made before a member's content
  columns change keep rows of the old shape, which an engine reads forward
  only through [epoch steps](#schema-epochs).
- The generated facades bind the Postgres adapter, except Rust's, whose
  `new` takes any storage. On SQLite, run the engine over the SQLite
  adapter directly; a generated Rust server does so for its graph
  operations (#592).
- A graph's operations are served as routes, with no handler to write, by
  `@graphOperations(Root)` in an API schema
  ([API routes](/superschematic/guides/api-routes/#a-version-graphs-operations));
  the TypeScript, Go and Rust servers serve them on Postgres, a Rust
  server on a SQLite file too, through the SQLite adapter, and a
  TypeScript server on Workers bundles the core's WebAssembly module
  through the package's `workerd` entry (#592).
- A request names no time: the graph's routes and a table's routes write
  at the database's clock ([Write times](#write-times)), so an import runs
  through a facade or an engine, in a script or a job of the application.
- Who may commit, seal, merge, tag or release is the application's policy.
  `Sweep` collects discarded drafts and prunes history, but nothing runs it
  unless a service calls it or `RunSweeper`.
