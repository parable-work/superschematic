# superschematic-versiongraph-engine

The Rust engine of the version graph (D17, D19 and D32):
every graph operation, written once over a storage
adapter, with a Postgres adapter and a SQLite adapter, whose fixed layout
also runs on Postgres without a trigger and inside a synchronous
transaction a host holds (D58). It calls the core
(`../rust`, crate `superschematic-versiongraph`) natively through a path
dependency. `../README.md` is the contract it keeps: the descriptor,
canonical rows, the engine's rules and error codes, and the scenario
format.

```
src/engine.rs      Engine: create_primary, branch, branch_at, save, save_with, arrange, commit,
                   seal, merge, rebase, revert, release, released, materialize, compose, diff,
                   history, entity_history, discard; EngineOn, the same over a storage it
                   borrows; Engine::run_on and ready
src/sweep.rs       Engine::sweep and Engine::run_sweeper
src/storage.rs     the Storage and Tx traits an adapter implements
src/postgres/      the Postgres adapter, its Client seam and the tokio-postgres binding
src/fixed/         the fixed layout in either dialect (FixedLayout, Dialect), its Client seam,
                   and HostTx and HostClient, a host's synchronous transaction as its client
src/sqlite/        the SQLite adapter: the fixed layout on SQLite under its names, the version
                   check, SQLite's result codes and the rusqlite binding
src/canonical/     the canonical row rules for what Postgres returns
src/core.rs        the core's operations over trees of canonical rows, and order_keys
src/error.rs       Error and its stable codes
```

## Use

```rust
use std::sync::Arc;
use superschematic_versiongraph_engine::{postgres, CommitOptions, Engine, Options};

let (client, connection) = tokio_postgres::connect(url, tokio_postgres::NoTls).await?;
tokio::spawn(connection);
let adapter = Arc::new(postgres::Adapter::new(descriptor, postgres::Options::default())?);
let storage = Arc::new(adapter.storage(postgres::TokioPostgres::new(client)));
let engine = Engine::new(descriptor, storage, Options { schema_epoch: 1, snapshot_every: 64, ..Options::default() })?;

let main = engine.create_primary(actor, root, "main").await?;
let draft = engine.branch(actor, &main.id, "first draft").await?;
let saved = engine.save(actor, &draft.id, draft.version, &edits).await?;
let committed = engine.commit(actor, &draft.id, saved.ref_.version, &CommitOptions::default()).await?;
let tagged = CommitOptions { message: "v1".into(), tag: true, ..CommitOptions::default() };
let merged = engine.merge(actor, &draft.id, &main.id, main.version, &[], &tagged).await?;
```

Every operation is `async` and runs in one transaction of its `Storage`.
Rows are canonical rows (`serde_json::Value` objects keyed by column name),
and every id is a UUID string, taken in its canonical form (base62) or
hyphenated and returned canonical. Every write takes an actor and every
write through a ref the ref's expected version. The engine's errors are
`Error`; `Error::code()` is the stable code every language's engine shares
(`version_conflict`, `primary_merge_only`, ...), or the core's code for an
input it refused.

A kind whose order column is a string holds order keys (D137).
`engine.arrange(actor, &draft.id, version, "part", Some(parent), &keys)`
puts one parent's live children in the order `keys` gives, their entity
keys, and writes new order keys for the fewest rows it can, as the change
set's own rows; `None` for the parent is the rows that have none. It
returns what `save` does. `order_keys(before, after, count)` makes `count`
keys strictly between two others, the start and the end when `None`, for a
row a save places itself; it takes no engine.

A kind whose descriptor names a `releasedTable` keeps the rows of each
root's released tree in that table (D139, `../README.md`, "Released
rows"). `engine.release` rewrites them in its transaction: it diffs the
tree of the commit released before against the new one's and hands each
such kind's part to the adapter (`Tx::write_released`), the rows added or
changed and the keys deleted. A root's first release, and a release of the
commit already released, write the whole tree over the root's rows. For a
graph with no such kind a release reads and writes what it did before.

`engine.branch(actor, &main.id, name)` starts a change set at the head of
the ref it branches. `engine.branch_at(actor, &main.id, name, Some(&commit.id))`
starts it at a commit of the ref's root instead, so the change set
composes to that commit's tree and its merge is three-way against it;
`None`, or an empty base, is the head. A base that does not exist is
`not_found`, and another root's `root_mismatch`.

A save, a commit and a merge may name the time they are written at
(#1043, `../README.md`, "Write times"), for an import of history made in
another system. `engine.save_with(actor, &draft.id, version, &edits,
&SaveOptions { at, permissions })` is `save` at a time, and `commit` and
`merge` take the same two members in their `CommitOptions`: `at` is an
`Option<String>`, a date-time with an offset, and `permissions` the names
of the permissions the caller holds. `None`, or an empty time, names no
time: the write is at the storage's clock, as `save` and a default
`CommitOptions` write it, and its permissions are not read.

```rust
let engine = engine.with_import_permission("recipes.import");
let at = SaveOptions { at: Some("2001-02-03T04:05:06Z".into()), permissions: vec!["recipes".into()] };
let saved = engine.save_with(actor, &draft.id, draft.version, &edits, &at).await?;
```

An engine takes a time only when it has an import permission, which
`Engine::with_import_permission` gives a copy of it (an empty one is none,
as an engine is made), and only from a caller one of whose permissions
covers it: equal to it, or a dotted parent of it. Otherwise the write is
`Error::ImportForbidden` (`import_forbidden`), whatever the time is. A time
that is not a date-time with an offset, is more than 2^53 - 1 microseconds
from the Unix epoch, is after the engine's clock, or is before the time of
the commit the write follows (for a merge, of its source's head too) is
`Error::InvalidTime` (`invalid_time`). The engine's clock is the system's,
to the microsecond; `Engine::with_clock` gives a copy another, for an
engine whose storage writes with a clock of its own (`fixed::Options`'
`clock`). The time is kept to the microsecond, finer digits dropped, and
is handed to the adapter with each row (`RowWrite::at`) and with the commit
(`NewCommit::created_at`) as its canonical dateTime; an adapter writes its
clock where a write names none, with the statements it ran before.

A merge or a rebase that leaves conflicts returns them and writes nothing.
A `Conflict` names its unit by `path`: a column (`/instruction`), an entry
of a keyed or JSON Schema column (`/timings/bake`), a group of columns the
descriptor's kind declares in `groups` (`/rating`), or the whole entity
(`""`), for an edit against a delete and for two edits of an entity whose
kind is one unit (`"unit": "entity"`). `base`, `ours` and `theirs` are the
unit's canonical values: a group's is the object of its columns and the
whole entity's its row. `columns` lists the columns of a group, or of an
entity that is one unit, that ours and theirs hold differently, and is
`None` on any other conflict. A `Resolution` names the conflict's `path`
and takes a side or gives the unit's value: an object of each of a group's
columns, and a side alone for the whole entity.

`engine.entity_history(root, kind, key)` lists the commits of the root's
primary line that changed one entity, newest first, each an `EntityChange`:
the commit, what it did, `ADD`, `UPDATE` or `DELETE` (D138), and `row`, the
entity's canonical row as of the commit, which is the row the commit's
tree holds. A `DELETE` has no row, and neither has an entry whose row
version history no longer holds. It reads the line's commits, the entity's
patches among them and the row versions those pin (`Tx::primary_refs`,
`Tx::entity_patches`, `Tx::images`) and no tree, takes no actor, and walks
at most the engine's ceiling of commits a line. A row of a commit from an
older schema epoch is read as recorded (`Tx::recorded_images`), each column
by the class of the one the graph's epoch steps leave its value in, and
then through those steps; a commit from a newer epoch than the engine's is
`schema_epoch`.

`engine.on(&storage)` runs the same operations over a storage the caller
lends, which need not be `'static`: it may borrow a transaction the
caller holds. `engine.run_on(&storage, |e| e.save(...))` runs one of them
synchronously, with no executor: `ready` polls the operation's future
once, and refuses one that is not ready. An operation awaits nothing but
its storage, so over a storage whose futures are always ready (the fixed
layout over a host's transaction, below) it runs to its end on the
calling thread. `Engine::unbound` builds an engine with no storage of its
own, for a host that lends one to every operation. The operation's future
borrows its arguments, so bind them before the closure.

The generated Rust types crate of a schema that declares a graph carries a
typed facade over this crate (`<Name>Graph` in `src/versiongraph_<name>.rs`),
which turns typed edits into canonical rows and canonical rows into typed
trees. It names a conflict's unit by the typed value's field, as an edit
and a tree's row name it (`facade::conflict_by_field`): a path's column
(`/content_hash` reads `/contentHash`), the columns a conflict lists, and
the members of a group's value and of a whole entity's row, a to-one
relation as the object that holds its key. A resolution it is given names
its unit by field or by column (`facade::resolution_by_column`).

## The Postgres adapter

`postgres::Adapter::new(descriptor, options)` reads a version 3 descriptor
and builds its statements from it at run time. It reaches Postgres through
`postgres::Client`, a small seam of two traits (begin a transaction; query,
execute, commit, roll back) over `postgres::SqlValue` arguments and columns.
`postgres::TokioPostgres` binds one tokio-postgres connection and is on by
default (the `tokio-postgres` feature); operations on one binding take
turns. A service that runs operations side by side, or inside a transaction
it holds, implements `Client` over its own pool or transaction.

Each row is read as `to_jsonb` text and turned into its canonical row by
`canonical::postgres_row`, the rules the Go module's package `canonical`
implements.

A kind's released table (D139) is a table of the schema, as the sql
generator writes it: the kind's root and entity key columns, its content
columns under their names (its `columns` less its role columns and
`excluded`), `commit_id` and `sequence`, with a unique index on the root
and the entity key. The adapter writes a release's rows of a kind in one
statement, each value as it writes a member row's.

## The SQLite adapter

`sqlite::Adapter` is `fixed::FixedLayout`, and `sqlite::SqliteStorage`
`fixed::FixedStorage`: the fixed layout on SQLite, under the names it has
had since D32. `sqlite::Adapter::new(descriptor, options)` reads a version 3 descriptor and
keeps every graph in one fixed layout of nine `STRICT` tables (D32,
`../README.md`, "SQLite"), the same for every graph, under the names
`options.table_name` gives (`graph_ref` and so on by default), with every
row carrying `options.graph`. It is the TypeScript adapter
(`../typescript/src/sqlite.ts`) statement for statement, and stores what it
does, so a file one writes the other reads. It writes history itself, as
Postgres's triggers do: `_version`, an image of every insert and update,
and a delete's image naming its actor. A transaction reads its time once,
from `options.clock` (microseconds since the Unix epoch; the system clock
by default), after it has taken the file's write lock; `create_tables`
reads it too, as the TypeScript adapter's does, and a row's id is drawn
before a key the row lacks, so a seeded run writes the TypeScript adapter's
file byte for byte (`src/sqlite/write_parity.rs`, a test of the crate).

```rust
use std::sync::Arc;
use superschematic_versiongraph_engine::{sqlite, Engine, Options};

let client = sqlite::Rusqlite::new(rusqlite::Connection::open("recipes.sqlite")?);
let adapter = Arc::new(sqlite::Adapter::new(descriptor, sqlite::Options { graph: "recipe".into(), ..Default::default() })?);
adapter.create_tables(&client).await?;
let storage = Arc::new(adapter.storage(client).await?);
let engine = Engine::new(descriptor, storage, Options { schema_epoch: 1, ..Options::default() })?;
```

It reaches SQLite through `sqlite::Client`, a seam of two traits as the
Postgres one is: a client begins a transaction and runs a connection
setting (`exec`), and a transaction runs statements with numbered `?1`
placeholders over `sqlite::SqlValue`, commits and rolls back. A client's
error carries SQLite's extended result code (`sqlite::result_code` reads it
from the engine's error). `sqlite::Rusqlite` binds one rusqlite connection,
with the SQLite rusqlite bundles, behind the `rusqlite` feature, which is
off by default so a Postgres user does not compile SQLite. On a connection
in autocommit mode it begins each transaction with `BEGIN IMMEDIATE`;
inside a transaction the caller holds on the connection
(`Rusqlite::connection`) it begins a savepoint, so the operation commits or
rolls back with the caller's transaction. A transaction an operation
dropped is rolled back at once. rusqlite's calls are synchronous, so each
statement blocks the executor while SQLite runs it. `storage` and
`create_tables` refuse a SQLite older than 3.37.0, and one whose `json_each`
and `json_extract` do not work (SQLite builds them in from 3.38.0, and 3.37
has them in builds with JSON1), and `storage` turns the connection's
foreign keys on and refuses one where they stay off. A time, from the clock
when a transaction begins or stored and read back, and every integer read
back, must lie within 2^53 - 1 either side of zero, as the TypeScript
adapter holds them, so a file one adapter writes the other reads. Its tests
hold it to the SQLite vectors (`../testdata/sqlite`): its layout and its
released layout under the default names are `layout.json`'s `statements`
and `released`, and the database the TypeScript adapter wrote,
`typescript.sql`, reads back through it and the engine as
`typescript.json`.

Released rows (D139) live in one more table, `released`
(`sqlite::RELEASED_TABLE`), which is not among the layout's nine: `graph`,
`kind`, `root_id`, `entity_key`, `commit_id`, `sequence` and `data`, the
canonical JSON object of the kind's content columns, keyed by graph, kind,
root and entity key. `sqlite::released_layout(name)` gives the one
statement that creates it, `adapter.released_layout()` the adapter's own,
which is empty for a graph with no kind that names a `releasedTable`, and
`create_tables` runs it for a graph with one. `sqlite::layout` is as it
was, so a caller whose migrations hold the nine tables, as D58's Branches
does, adds the released table in a migration of its own when a graph of
its needs it; the name function is asked for `released` only then.

## The fixed layout on Postgres

`fixed::FixedLayout::with_dialect(fixed::Dialect::Postgres, descriptor,
options)` keeps a graph in the same nine tables on Postgres, writing
history itself, so it needs no trigger, which a D16 behavior may not
create (D58). `fixed::layout(Dialect::Postgres, name)` gives the
statements that create them, and `fixed::released_layout(Dialect::Postgres,
name)` the released table's. The statements are SQLite's but where the
two databases word them differently:

| What | SQLite | Postgres |
|---|---|---|
| The layout's columns | `INTEGER`, `TEXT`, `STRICT` tables | `BIGINT`, `TEXT COLLATE "C"` (so text compares and orders by bytes, as SQLite's does), no `STRICT` |
| The ref's keys to its base and head commits | declared with the ref table | `ALTER TABLE ... DROP CONSTRAINT IF EXISTS` and `ADD CONSTRAINT` after the commit table (`ref_base_commit`, `ref_head_commit`), since a key needs its table |
| A list argument: the pins an image read takes, the commits a patch read takes | `json_each(?3)` and `json_extract(p.value, '$[0]')` | `jsonb_array_elements(CAST(CAST(?3 AS TEXT) AS JSONB))` and `p.value ->> 0` |
| Whether a commit is snapshotted or tagged, as a read returns it | the condition, an integer | `CASE WHEN ... THEN 1 ELSE 0 END` |
| A parameter compared with an integer literal or a depth (`seal`, a walk's limit) | `?5` | `CAST(?5 AS BIGINT)` |
| A new ref whose name is taken | `ref_live_name` refuses it (`SQLITE_CONSTRAINT_UNIQUE`) | `ON CONFLICT (graph, root_id, name) WHERE deleted_at IS NULL DO NOTHING`, and no row is `name_taken`: an error would abort the transaction |
| A prune with no batch | `LIMIT -1` | `LIMIT NULL` |
| Binding a client | the version and JSON checks, foreign keys on | nothing |

Every parameter of the Postgres statements is `TEXT` or `BIGINT`, by its
column or a cast, and every column it reads is text or an integer, so a
client binds `SqlValue`s as text, `int8` and typed nulls. Both dialects
keep one writer per graph: `lock_ref` reads a ref as `read_ref` does,
`next_sequence` is the root's highest sequence plus 1 and `sweep_lock` is
true, so on Postgres the caller serializes a graph's writers, as D58's
engine does with a lock on its namespace.

## Inside a host's transaction

A host that holds a synchronous transaction, as D58's engine holds the
call a behavior runs in, implements `fixed::HostTx` over it: `query` and
`execute` take a statement whose placeholders are `?`, each taking the
next argument (a host on Postgres numbers them `$1`, `$2`, ...), and
return rows of `SqlValue`s; `begin`, `commit` and `rollback` bound each
engine operation, and issue nothing by default, as the TypeScript
adapter's `callerTransaction` does, so the host rolls back what a failed
operation wrote. A host that goes on after an operation fails runs each in
a savepoint instead: on Postgres a failed statement leaves the
transaction refusing the rest. `fixed::HostClient::new(&mut host)` is
then the layout's client: it rewrites each statement's numbered
placeholders to `?` with the arguments to match and runs it at once, so
its futures are ready at their first poll. It reaches the host's
transaction, which need be neither `Send` nor `Sync`, only on the thread
that bound it. `FixedLayout::bind` binds it without the SQLite checks,
whose `PRAGMA` and `sqlite_version` a behavior's transaction refuses, so
a host binds a storage per call:

```rust
use std::sync::Arc;
use superschematic_versiongraph_engine::fixed::{Dialect, FixedLayout, HostClient};
use superschematic_versiongraph_engine::{Engine, Options};

let adapter = Arc::new(FixedLayout::with_dialect(Dialect::Postgres, descriptor, options)?);
let engine = Engine::unbound(descriptor, Options { schema_epoch: 0, ..Options::default() })?;
// In each call, over the host's transaction:
let storage = adapter.bind(HostClient::new(&mut host));
let main = engine.run_on(&storage, |e| e.create_primary(actor, root, "main"))?;
```

A layout's options are fixed when it is built, so a host that keeps one
layout across its calls gives it a clock (`Options::clock`) and an id
source (`Options::ids`, each new id's 128 bits) that read the call it is
running, as D58's Branches does: its ids come from the engine's own
source, so a replay of a recording whose engine was seeded draws the
graph's ids in the order the TypeScript adapter drew them, and the content
hashes over generated keys match.

## Test

```
cargo test --features rusqlite               # the rules, the vectors, the SQLite adapter's tests, the SQLite
                                             # vectors and every scenario on SQLite, also inside a host's
                                             # transaction, and every Postgres test that has a database
make versiongraph-scenarios-rust             # from the repository root: every scenario and the SQLite adapter's
                                             # tests on SQLite, then every scenario, canonical vector rendering,
                                             # adapter and sweeper test against Postgres, and every scenario on
                                             # the fixed layout on Postgres inside a host's transaction
```

The SQLite tests need no server and run with or without a database. The
Postgres tests read `SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL` and skip
without it; `make versiongraph-scenarios-rust` runs the SQLite pass first
and then fails without it. Each Postgres test creates a schema of its own,
applies `../testdata/fixture/create.sql` and drops the schema after. The
sweeper's tests run side by side and hold and take the graph's sweep lock,
an advisory lock, which Postgres keys to the database rather than the
schema, so each creates its schema in a database of its own and drops the
database after; the variable's role must be able to create databases.

Inside a host's transaction (`tests/host.rs`, and in `tests/scenarios.rs`
every scenario again), the host is a test's own `HostTx` over plain
rusqlite or over the synchronous `postgres` crate (`tests/support/hosts.rs`),
which runs each step in a transaction of the host's and each operation in
a savepoint, and each operation runs through `Engine::run_on` with no
executor. The `postgres` client blocks on a runtime of its own, so those
tests run on none. On Postgres each scenario runs in a schema of its own
that holds the fixed layout and its released table. The runner runs the steps for `sqlite`, the
fixed layout's backend, and an sql step's `sqlite` statement, on Postgres
with its placeholders numbered `$1` and SQLite's `json_extract` and
`CASE ... WHEN 1 THEN 'true'` in Postgres's words. The Postgres test host
binds only text, `int8` and nulls and reads only text and integers, so
the layout's Postgres statements are held to that.
