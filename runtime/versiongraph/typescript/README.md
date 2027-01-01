# Version graph (TypeScript)

`@superschematic/versiongraph` is the version graph for TypeScript: the
version-graph core (`runtime/versiongraph/rust`) built for
`wasm32-unknown-unknown`, with typed `compose`, `merge`, `diff`,
`contentHash`, `validate`, `orderKeys` and `arrange` over its JSON contract
(`runtime/versiongraph/README.md`); the engine, which runs every graph
operation over a storage adapter; the engine's Postgres and SQLite
adapters; and the base of the facade tsgen generates per graph (D19 and
D32).

| Entry | Holds |
| --- | --- |
| `@superschematic/versiongraph` | The core: `init` and `initSync`, the operations, `VersionGraphError` and the contract's types. Runs in the browser, bun and Node, has no dependencies, and drives the module through its C ABI exports (`vg_alloc`, `vg_<op>`, `vg_free`, `vg_dealloc`) with no generated glue. |
| `@superschematic/versiongraph/engine` | `Engine` and `SyncEngine`, the storage interfaces (`Storage` and `Tx`, `SyncStorage` and `SyncTx`), the named errors and `errorCode`, `orderKeys`, the canonical rules (`canonicalValue`, `canonicalRow`) and the exact JSON codec they read with (`parseJson`, `stringifyJson`, `JsonNumber`). |
| `@superschematic/versiongraph/postgres` | `PostgresAdapter`, its `Client` interface, and `pgPool` and `pgClient`, which bind the npm package `pg`. |
| `@superschematic/versiongraph/sqlite` | `SqliteAdapter`, its `SqliteClient` interface and `SqliteError`, `sqliteLayout` and `sqliteTables`, `sqliteReleasedLayout` and `sqliteReleasedTable`, `minSqliteVersion`, and `nodeSqlite` and `bunSqlite`, which bind `node:sqlite` and `bun:sqlite`. |
| `@superschematic/versiongraph/facade` | `VersionGraphFacade`, which each generated `<Name>Graph` extends, the types it returns, and `orderKeys`. |

## The core

```ts
import { init, VersionGraphError } from "@superschematic/versiongraph";

const graph = await init();
const { tree, findings } = graph.compose({ descriptor, base, overlay });
```

- `init(source?, options?)` compiles and instantiates the module. `source`
  is its bytes, a URL (a `file:` URL is read from disk under bun and Node;
  any other is fetched), a `Response` or a promise of one, or a compiled
  `WebAssembly.Module`. Without it, `init` loads
  `superschematic_versiongraph.wasm` from next to `index.js`
  (`new URL(..., import.meta.url)`), which a bundler that understands that
  pattern copies into the build.
  The file is also exported as
  `@superschematic/versiongraph/superschematic_versiongraph.wasm`.
- `initSync(source?, options?)` compiles and instantiates the module
  without awaiting, for a caller that cannot await, such as a behavior of
  D16's engine. `source` is the module's bytes (an `ArrayBuffer` or an
  `ArrayBufferView`) or a compiled `WebAssembly.Module`. Without it,
  `initSync` reads `superschematic_versiongraph.wasm` from next to
  `index.js` with the `node:fs` that `process.getBuiltinModule` returns
  under bun and Node; anywhere else it throws, and the caller passes the
  module or calls `init`. It takes `init`'s options, and returns the same
  `VersionGraph`. A browser may refuse to compile a large module
  synchronously on its main thread.
- The operations are synchronous. A refused input throws a
  `VersionGraphError` with the contract's `code` and the core's `message`.
- `run(operation, json)` takes and returns JSON text, for a caller with its
  own JSON handling. `options.parse` and `options.stringify` replace the
  JSON codec of the typed operations, for rows whose numbers do not fit a
  double.
- `src/contract.ts` holds the contract's types, one module, every member
  named as the contract names it.

## The engine and the Postgres adapter

```ts
import pg from "pg";
import { Engine } from "@superschematic/versiongraph/engine";
import { PostgresAdapter, pgPool } from "@superschematic/versiongraph/postgres";

const adapter = new PostgresAdapter(descriptor, { historyActorSetting: "superschematic.history_actor_id" });
const engine = await Engine.create(descriptor, adapter.storage(pgPool(new pg.Pool())), { schemaEpoch: 1, snapshotEvery: 64 });
const main = await engine.createPrimary(actor, root, "main");
```

The engine ports the Go engine (`runtime/versiongraph/go/engine`)
operation for operation: `createPrimary`, `branch`, `save`, `arrange`,
`commit`, `seal`, `merge`, `rebase`, `revert`, `release`, `released`,
`materialize`, `compose`, `diff`, `history`, `entityHistory`, `discard`,
`sweep` and `runSweeper`, with the walk ceiling, the snapshots, the schema-epoch check
and the named errors and their stable codes. A canonical row is JSON text,
so a number keeps its digits; durations are milliseconds; `runSweeper`
stops when its `AbortSignal` aborts, runs no pass when it has already
aborted, and lets a pass under way finish.

`arrange(actor, ref, version, kind, parent, keys)` puts one parent's
children of a kind ordered by a string key in the order `keys` gives
(D137): it keeps the longest run already in order and writes a new order
key for each other child, as the change set's own rows, and returns what
`save` returns. A `parent` that is absent, `null` or empty is the rows with
no parent. `orderKeys(core, before, after, count)` is the Go engine's
`OrderKeys`: the core's `order_keys` as a list of keys, for the order of a
row a `save` inserts, an absent, `null` or empty bound being the start or
the end. It takes a core and no storage. The facade has both, as
`arrange(ref, version, kind, parent, keys)`, which names the kind as the
graph's tree does and returns typed rows, and as
`orderKeys(before, after, count)`, a method and a function of the entry,
on the core every facade shares.

`branch(actor, fromRef, name, base?)` makes a change set of `fromRef`
whose base is `fromRef`'s head, or the commit `base` names (#1040): a
commit of the ref's root, so a change set can start at an older commit and
merge three ways against it. A base that does not exist is `not_found`,
and another root's `root_mismatch`. The facade's is
`branch(fromRef, name, base?)`.

`save(actor, ref, version, edits, options?)`, `commit` and `merge` may
name the time they are written at (#1043;
`runtime/versiongraph/README.md`, "Write times"), for an import of history
made elsewhere: `options.at`, a date-time with an offset, and
`options.permissions`, the permissions the caller holds (`SaveOptions`,
and `CommitOptions` beside `message` and `tag`). The engine takes a time
only when it was built with `importPermission` (`EngineOptions`) and one
of the permissions covers it, as `recipes` covers `recipes.import`;
otherwise the write is `ImportForbiddenError` (`import_forbidden`). A
time that is no date-time with an offset, is after the engine's clock, or
is before the time of the commit the new one follows is
`InvalidTimeError` (`invalid_time`). A save's rows take the time as their
`updated_at`, and as their `created_at` when the save creates them; a
commit takes it as its `createdAt`, and a merge as its commit's and as the
time of the rows it writes onto its target. Without `at` nothing changes,
and `permissions` is not read. `EngineOptions.clock` gives the engine the
clock it holds a time to, in microseconds, when its storage has one of its
own, as the SQLite adapter's `clock` option; absent is the system clock.
The storage interface carries the time as `RowWrite.at` and
`NewCommit.createdAt`, each optional. A facade's graph names the
permission (`FacadeGraph.importPermission`), and its `save`, `commit` and
`merge` pass `at` and `permissions` through; the facade keeps no
permissions of its own. It names the epoch steps its schema declares too
(`FacadeGraph.epochs`), which the facade builds its engine with.

`entityHistory(root, kind, key)` lists the commits of the root's primary
line that changed one entity, newest first, each as
`{ commit, operation, row? }` with the operation `ADD`, `UPDATE` or
`DELETE` (D138). `row` is the entity's canonical row as of the commit, the
row the commit's tree holds (#1038): the row version the commit's patch
pins, read from history; a `DELETE` has none, and neither has an entry
whose row version history no longer holds. It reads the line's commits
(`refCommits`, up to the walk ceiling), the entity's patches among them
(the storage's `primaryRefs` and `entityPatches`) and those row versions
(`images`), and no tree. A root with several primary lines lists each
line's in the order the lines were created. The facade has it too, naming
the kind as the descriptor does, with each row typed as a tree's row of
the kind is.

A merge's and a rebase's conflicts are the core's
(`runtime/versiongraph/README.md`, "merge"): one a unit, where a unit is a
column, an entry of a keyed or JSON Schema column, a group of columns the
descriptor declares (`/<group>`, its values objects of the group's
columns), or the whole entity (`""`) for a kind that is one unit; a group's
and a whole entity's list the `columns` that differ (#1041). The engine
names each by column. The facade names each by the typed value's field, as
its edits and its trees do (#1057): `path` is `/contentHash` for the column
`content_hash`, the engine's `columns` are `fields`, and a group's value
and a whole entity's row are keyed by field, a to-one relation as the
object that holds its key. A resolution is keyed as its conflict was
reported: the facade reads its path, and a group's value, by field, and by
column too.

`release` also keeps the released rows of each kind whose descriptor names
a `releasedTable` (D139; `runtime/versiongraph/README.md`, "Released
rows"). In its transaction it reads the commit the root's release names,
moves the pointer, diffs that commit's tree against the new one's with the
core's `diff`, and hands each such kind its part to the adapter's
`writeReleased(kind, { root, commit, sequence, replace, upsert, delete })`:
the rows added or changed, with the new commit and its sequence, and the
keys deleted. A root's first release, and a release of the commit already
released, set `replace` and write the whole tree. A graph with no such
kind reads and writes nothing more, and its storage's `writeReleased` is
never called. The Postgres adapter writes the kind's released table, a
table of the schema: the kind's root and entity key columns, `commit_id`,
`sequence`, and its content columns (its `columns` less its role columns
and `excluded`), each value as `upsertRow` writes it, in one `INSERT ...
ON CONFLICT` on the root and the entity key.

The operations are written once, as generator functions that yield each
storage call, and two drivers run them (D32). `Engine` awaits each call
over `Storage` and `Tx`, whose methods return promises. `SyncEngine` makes
each call over `SyncStorage` and `SyncTx`, which have `Tx`'s methods
returning their values (`transact<T>(fn: (tx: SyncTx) => T): T`), for a
database whose driver blocks, as SQLite's does in bun and Node. Either
driver sends a call's value back into the operation and throws a failed
call's error into it, so an operation that catches a storage error, as a
sweep catches a moved ref's `VersionConflictError`, does the same under
both.

```ts
import { initSync } from "@superschematic/versiongraph";
import { SyncEngine } from "@superschematic/versiongraph/engine";

const engine = new SyncEngine(initSync(), descriptor, storage, { schemaEpoch: 1, snapshotEvery: 64 });
const main = engine.createPrimary(actor, root, "main");
```

`SyncEngine` has `Engine`'s operations, arguments and errors, each
returning its value or throwing. An actor or an id it refuses throws before
a transaction begins, where `Engine` rejects; the entity keys of a save's
deletes and unsets and of a merge's or a rebase's resolutions are checked
inside the transaction, under both. A `SyncTx` method that returns a
promise, or a `transact` that does, ends the operation with a `TypeError`
naming it, and `SyncTx`'s methods with no value return `undefined`, not
`void`, so tsc refuses an async one (a class declares them `: undefined`).
`SyncEngine` is built over a core already instantiated, so it has no
`create`, and it has no `runSweeper`, since a loop that waits between
passes would block its thread; its host schedules `sweep`. The facade stays
asynchronous, over `Engine`.

The adapter builds its statements at run time from the descriptor
(version 3) and reaches Postgres through `Client`, whose `query` returns
every column as the text Postgres writes: no driver's type parsing touches
a date, a time, an interval, a numeric or a bigint, and the canonical rules
turn each row into its canonical form. `pgPool(pool)` runs each
transaction on a connection of a `pg.Pool`; `pgClient(client)` runs them
one at a time on one connection, and with `{ savepoint: true }` as
savepoints of a transaction the caller holds. The facade entry's
`transactionClient(tx)` is that client over what runs a statement in the
caller's transaction, a pg client after `BEGIN` or the transaction of a
database's generated repositories, and a generated facade's
`inTransaction(tx)` is the graph over it: its writes commit and roll back
with the transaction's other writes. `pg` is an optional peer
dependency: the bindings call the methods they need on what they are
given, so no entry imports it, and the core loads without it.

## The SQLite adapter

```ts
import { DatabaseSync } from "node:sqlite";
import { initSync } from "@superschematic/versiongraph";
import { SyncEngine } from "@superschematic/versiongraph/engine";
import { SqliteAdapter, nodeSqlite } from "@superschematic/versiongraph/sqlite";

const client = nodeSqlite(new DatabaseSync("recipes.sqlite"));
const adapter = new SqliteAdapter(descriptor, { graph: "recipe" });
adapter.createTables(client);
const engine = new SyncEngine(initSync(), descriptor, adapter.storage(client), { schemaEpoch: 1, snapshotEvery: 64 });
const main = engine.createPrimary(actor, root, "main");
```

`SqliteAdapter` is `SyncStorage` and `SyncTx` over one fixed layout of nine
`STRICT` tables (`ref`, `ref_history`, `commit`, `patch`, `snapshot_entry`,
`release`, `release_history`, `member` and `member_history`), the same for
every graph (D32). Every row carries the graph's name, `options.graph`, so
one file holds several graphs, and `options.tableName` names each table and
index from its local name (`graph_` before it by default), so a D16 behavior
can pass its `sql.table`. It reads from the descriptor only its kinds' role
columns, value classes and `history`. It returns each live row with every
column its kind declares, `null` where the stored row lacks one, as
Postgres's `ADD COLUMN` without a `DEFAULT` gives an existing row, and each
history image as it was stored, as a Postgres image reads, so one taken
before its kind gained a column lacks it; the core reads a content column a
row lacks as `null`, so the two compare, merge and hash the same.
`createTables` creates the layout where it is missing, and
`sqliteLayout(tableName)` returns its statements, one each, with no trigger
and no transaction control, for a caller that runs its own migrations.
A graph with a kind that names a `releasedTable` has a tenth table,
`released` (`sqliteReleasedTable`), which is not among the layout's nine:
one row per entity of a kind of a root, keyed by `graph`, `kind`, `root_id`
and `entity_key`, with the `commit_id` and `sequence` of the release that
wrote it and the kind's content columns as one canonical JSON object,
`data`, `null` for a column the row lacks. `sqliteReleasedLayout(tableName)`
returns its one statement, `createTables` runs it for such a graph alone,
and only that function and such a graph's adapter ask `options.tableName`
for `released`, so a name function that knows the layout's nine tables
serves `sqliteLayout` and every other graph. `writeReleased` refuses a
commit that is another graph's or another root's, as `writeRelease` does.
`runtime/versiongraph/README.md` ("SQLite") holds the layout and its rules.
The vectors in `runtime/versiongraph/testdata/sqlite` hold every language's
SQLite adapter to this one, so a file one writes reads the same in
another's: the layout's statements and the released table's under the
default names, a database this adapter wrote, as SQL text, and what it
reads back as through each graph's adapter. Their README gives each file's shape.

The adapter does what Postgres's history triggers do, in the statements of
the transaction that changes a row: it sets `_version`, writes each
insert's and update's image at its new version and a delete's at the old
version plus 1, naming the delete's actor, and leaves the kind's excluded
columns out. A transaction reads its time once, from `options.clock`
(microseconds since the Unix epoch; the system clock by default), and the
adapter generates every id, a version-4 UUID in its canonical form. On a
connection of its own it turns foreign keys on when it is bound, begins
each transaction with `BEGIN IMMEDIATE`, and runs one begun inside another
as a savepoint; with `options.callerTransaction` it runs in the
transaction its caller holds and issues no transaction control, as a D16
behavior's `sql` requires. A taken name is the live-name index's
`SQLITE_CONSTRAINT_UNIQUE`, and `lockRef`, `nextSequence` and `sweepLock`
lean on SQLite's one writer. `createTables` and `storage` refuse a SQLite
older than `minSqliteVersion` (3.37.0, the first with `STRICT` tables) and
one that cannot run `json_each` and `json_extract`; in the caller's
transaction, where D16 refuses the name `sqlite_version`, they check the
JSON functions only. A check that passes runs once, by client or, in the
caller's transaction, by layout; one that fails runs again at the next
open.

`SqliteClient` is the shape of D16's `SqlDriver`: `run`, `get` and `all`
with positional parameters for numbered placeholders (`?1`), plain rows,
`undefined` for no row, and an error whose `code` is SQLite's extended
result code; `exec`, which only a connection of the adapter's own needs, is
for transaction control. `nodeSqlite(db)` and `bunSqlite(db)` bind an open
`DatabaseSync` and an open `bun:sqlite` `Database`. They call only the
methods they need on what they are given, so no entry imports a SQLite
module.

## Development

```
cd runtime/versiongraph/typescript
bun install --frozen-lockfile
bun run test     # cargo build for wasm32, tsc into dist/, the tests, the Node check
SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL=postgres://... bun test test   # with the Postgres tests
make versiongraph-scenarios-ts   # from the repository root: the SQLite pass, then the Postgres tests, failing without the variable
UPDATE_SQLITE_VECTORS=1 bun test test/sqlite-vectors.test.ts   # after bun run build: rewrite the SQLite vectors; review the diff
```

The build needs cargo and the toolchain `tools.env`'s `RUST_VERSION` names,
with the `wasm32-unknown-unknown` target (`rustup toolchain install
<RUST_VERSION> --target wasm32-unknown-unknown`); it builds with that
toolchain whatever rustup's default is, unless `RUSTUP_TOOLCHAIN` names
another. `bun run test` builds the package,
type-checks the tests against the built `dist/`, runs every vector in
`runtime/versiongraph/testdata/vectors` through the package API
(`test/vectors.test.ts`), checks each way of loading the module
(`test/load.test.ts`), runs every canonical vector
(`test/canonical.test.ts`), reads every scenario file and checks the
scenario format's rules (`test/scenarios.test.ts`), runs every scenario on
SQLite through `SyncEngine` and the SQLite adapter, in memory, once through
`bun:sqlite` and once through `node:sqlite` in a transaction the runner
holds with every statement held to D16's rules for a behavior's SQL
(`test/scenarios.test.ts`), runs the SQLite adapter's own tests through both
bindings (`test/sqlite.test.ts`, over the cases in `test/sqlite-cases.ts`),
checks the SQLite vectors in `runtime/versiongraph/testdata/sqlite` through
both bindings (`test/sqlite-vectors.test.ts`, over the checks in
`test/sqlite-vectors-cases.ts`): `sqliteLayout()` and
`sqliteReleasedLayout()` are `layout.json`,
`typescript.sql` reads as `typescript.json`, one graph reads none of
another's, the file holds every stored form, and the script in
`test/sqlite-vectors.ts` still writes both files,
runs a kind that gains a column end to end on SQLite
(`test/gained-column.test.ts`), checks `initSync`'s sources and
`SyncEngine`'s driver (`test/sync.test.ts`), and loads every entry under
Node with the `pg` driver and the SQLite modules refused, then runs the
SQLite adapter's tests and the SQLite vectors' checks through
`node:sqlite` (`test/node.mjs`). With the
variable set it also runs every scenario in
`runtime/versiongraph/testdata/scenarios` through the engine and the adapter
(`test/scenarios.test.ts`), replaying each operation through a `SyncEngine`
that must make the recorded storage calls, in the recorded order, and return
the `Engine`'s result or error (`test/replay.ts`); checks each canonical
vector's rendering against Postgres; and runs the adapter's
(`test/adapter.test.ts`), the sweeper's (`test/sweeper.test.ts`) and the
facade's (`test/facade.test.ts`) own tests; and runs the gained column on
Postgres too, with `ALTER TABLE ... ADD COLUMN`, and checks that both
backends give the same trees and hashes (`test/gained-column.test.ts`).
Without it they skip.

The reference page is "Version graphs" in the docs site
(`docs/src/content/docs/reference/version-graphs.md`).
