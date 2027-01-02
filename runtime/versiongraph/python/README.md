# Version graph (Python)

`superschematic-versiongraph` (module `superschematic_versiongraph`) is the
version graph for Python (D17 and D19): the core
(`runtime/versiongraph/rust`) as a PyO3 extension module built with
maturin, with typed `compose`, `merge`, `diff`, `content_hash`, `validate`,
`order_keys` and `arrange` over its JSON contract
(`runtime/versiongraph/README.md`); the
engine, which runs every graph operation over a storage adapter; its
Postgres adapter and its SQLite adapter (D32); and the base of the typed
facade pygen generates per graph. It runs on CPython 3.9 and newer; one abi3 wheel per platform serves
them all.

| Path | Holds |
| --- | --- |
| `src/lib.rs` | The crate `superschematic-versiongraph-python`: the extension module `superschematic_versiongraph._native`, whose `run(operation, input)` takes the JSON input as bytes and returns `(ok, output)` with the core's output or error document. It calls the core natively, with the GIL released. PyO3 is its dependency, not the core's. |
| `superschematic_versiongraph/__init__.py` | `VersionGraph`, the module-level operations, `run` and `VersionGraphError`. |
| `superschematic_versiongraph/contract.py` | The contract's types, as `TypedDict`s and `Literal`s, every member named as the contract names it. |
| `superschematic_versiongraph/engine.py` | `Engine`: create_primary, branch, save, arrange, commit, seal, merge, rebase, revert, release, released, materialize, compose, diff, history, entity_history, discard, sweep and run_sweeper, ported from the Go engine with its rules and error codes; and `order_keys`, the Go engine's `OrderKeys`. |
| `superschematic_versiongraph/storage.py` | The storage protocol the engine runs over (`Storage`, `Tx`) and the values it takes and returns, `ReleasedWrite` among them: what a release hands `Tx.write_released` for a kind that keeps its released rows (D139). |
| `superschematic_versiongraph/errors.py` | The named errors, each with its stable `code`, and `error_code`. |
| `superschematic_versiongraph/canonical.py` | The canonical row rules, ported from the Go module's package `canonical`. |
| `superschematic_versiongraph/exactjson.py` | The JSON reader and writer rows travel through, which keep every number's digits. |
| `superschematic_versiongraph/postgres.py` | `PostgresAdapter`, which builds its statements from the descriptor at run time, a kind's released table's among them, its `Client` protocol, and `psycopg_client`, the psycopg 3 binding. |
| `superschematic_versiongraph/sqlite.py` | `SqliteAdapter`, which holds every graph in one fixed layout of tables, `sqlite_layout`, `released_layout` for the table of released rows, its `Client` protocol, `is_unique_violation`, and `sqlite_client`, the binding over the standard library's `sqlite3`. |
| `superschematic_versiongraph/facade.py` | `VersionGraphFacade`, which each generated `<Name>Graph` extends: the engine's operations with typed trees and edits, `arrange`, `order_keys` and `entity_history` among them, a merge's conflicts and resolutions named by field, and the types it returns. |
| `tests/` | Every core vector through the package, the binding's own tests, every scenario and canonical vector through the engine and each adapter, and the adapters', the sweeper's and the facade's own tests. |

## Use the core

```python
import superschematic_versiongraph as vg

result = vg.compose({"descriptor": descriptor, "base": base, "overlay": overlay})
tree, findings = result["tree"], result["findings"]
merged = vg.merge({"descriptor": descriptor, "base": base, "ours": ours, "theirs": theirs})
changes = vg.diff({"descriptor": descriptor, "from": base, "to": tree})["changes"]
content_hash = vg.content_hash({"descriptor": descriptor, "tree": tree})["contentHash"]
keys = vg.order_keys({"after": "V", "count": 2})["keys"]  # ["A", "K"], two keys below "V"
moved = vg.arrange({"descriptor": descriptor, "tree": tree, "kind": "part", "parent": parent, "keys": wanted})["rows"]

try:
    vg.validate({"descriptor": descriptor, "tree": {"recipe_step": []}})
except vg.VersionGraphError as error:
    print(error.code)  # "unknown_kind"
```

- The operations are synchronous. Inputs and outputs are plain dicts and
  lists, keyed as the contract names them; `contract.py` types them.
- A refused input raises `VersionGraphError` with the contract's `code` and
  the core's `message`.
- `run(operation, json)` takes JSON text or bytes and returns the output
  document as text, for a caller with its own JSON handling. An operation
  the core does not have raises `ValueError`.
- The module-level functions use `json`, which keeps an integer's digits
  but reads a number with a fraction or an exponent as a float. For rows
  whose numbers a double does not hold, build a
  `VersionGraph(loads=..., dumps=...)` with a codec that keeps them, or use
  `run`.

## Use the engine

```python
import psycopg
from superschematic_versiongraph.engine import Engine, KindEdits
from superschematic_versiongraph.postgres import PostgresAdapter, psycopg_client

connection = psycopg.connect(url, autocommit=True)
adapter = PostgresAdapter(descriptor)
engine = Engine(descriptor, adapter.storage(psycopg_client(connection)), schema_epoch=1, snapshot_every=32)
main = engine.create_primary(actor, root, "main")
draft = engine.branch(actor, main.id, "draft")
saved = engine.save(actor, draft.id, draft.version, {"step": KindEdits(upsert=[row_json])})
committed = engine.commit(actor, draft.id, saved.ref.version)
```

- The engine is synchronous and takes the Go engine's arguments in the same
  order, in snake case, with the actor first on every write. Every id is a
  UUID, read in its canonical form (base62) or hyphenated, and returned
  canonical.
- A canonical row is JSON text: a tree is `Dict[str, List[str]]`, and a
  conflict's values, a change's row and a resolution's `value` are JSON
  text, so a wide integer or numeric keeps its digits.
- The named errors are exceptions with the stable `code` every language's
  engine shares; `error_code(err)` returns it, or the core's code.
- `branch(actor, from_ref, name, base=None)` creates a change set of
  `from_ref`. Its base is `from_ref`'s head, or the commit `base` names: a
  commit of `from_ref`'s root, so a change set can start at an older commit
  and merge three ways against it. A `base` that does not exist is
  `not_found`, and another root's `root_mismatch`; `None` and `""` are
  none.
- `save(actor, ref, version, edits, *, at=None, permissions=())`, `commit`
  and `merge` may name the time they are written at (#1043;
  `runtime/versiongraph/README.md`, "Write times"), for an import of
  history made elsewhere: `at`, a date-time with an offset, and
  `permissions`, the permissions the caller holds. `save` takes them as
  keyword arguments, and `commit` and `merge` in `CommitOptions`, beside
  `message` and `tag`. The engine takes a time only when it was built with
  `import_permission` (`Engine(..., import_permission="recipes.import")`)
  and one of the permissions covers it, as `recipes` covers
  `recipes.import`; otherwise the write is `ImportForbiddenError`
  (`import_forbidden`). A time that is no date-time with an offset, is
  more than 2^53 - 1 microseconds from the Unix epoch, is after the
  engine's clock, or is before the time of the commit the new one follows
  is `InvalidTimeError` (`invalid_time`). A save's rows take the time as
  their `updated_at`, and as their `created_at` when the save creates
  them; a commit takes it as its `created_at`, and a merge as its commit's
  and as the time of the rows it writes onto its target. Without `at`
  (`None` or `""`) nothing changes, and `permissions` is not read.
  `Engine(..., clock=...)` gives the engine the clock it holds a time to,
  a function that returns whole microseconds since the Unix epoch, when
  its storage has one of its own, as the SQLite adapter's `clock`; absent
  is the system clock. The storage protocol carries the time as
  `RowWrite.at` and `NewCommit.created_at`, each `None` by default, and
  `canonical.date_time_micros` and `canonical.micros_date_time` turn a
  date-time into microseconds and back.
- A `Conflict` names its unit by `path`: a column (`/<column>`), an entry
  of a keyed or JSON Schema column, a group of columns the descriptor
  declares (`/<group>`), whose values are objects of the group's columns,
  or the whole entity (`""`), whose values are rows, for an edit against a
  delete and for two edits of a kind whose `unit` is `"entity"`. `columns`
  lists the columns of a group, or of an entity that is one unit, that
  ours and theirs hold differently, and is `None` for any other conflict.
  A `Resolution` names the conflict's `path`: a group's `value` is an
  object of each of its columns, and the whole entity takes a side.
- A kind whose order is a string key (D137) is put in order by
  `engine.arrange(actor, ref, version, kind, parent, keys)`: `keys` are the
  entity keys of every live child of `parent` (`None` for the rows with no
  parent) in the order wanted. It writes a new order key for each child
  outside the longest run already in order, as the ref's own row, and
  returns what `save` returns. The core's refusals keep their codes:
  `invalid_arrangement` for a list that is not the parent's live children,
  `order_not_a_key` for a kind ordered by an integer or by nothing.
  `order_keys(before, after, count)`, a function of the module, makes the
  keys a save places new rows with: `count` keys strictly between two
  others, `None` for the start or the end.
- `entity_history(root, kind, key)` lists the commits of a root's primary
  line that changed one entity, newest first, each an `EntityChange`: the
  commit, what it did to the entity (`ADD`, `UPDATE` or `DELETE`) and
  `row`, the entity's canonical row as of the commit, as JSON text
  (D138). The row is the row version the commit's patch pins, read from
  history as the engine's epoch reads it, which is the row the commit's
  tree holds; it is `None` for a `DELETE`, and for a row version history
  no longer holds, which is no error. It reads the line's commits, at most
  the walk ceiling of them, the entity's patches among them and, in one
  read, the row versions they pin, and no tree. A root with several
  primary lines lists each line's, in the order the lines were created; a
  change set's own commits are not in it.
- `release(actor, root, commit, version)` moves a root's release pointer
  to a tagged commit. For each kind whose descriptor names a
  `releasedTable` (D139) it also rewrites the root's rows in that table, in
  the same transaction: it reads the commit released before, diffs that
  commit's tree against the new one's with the core's `diff`, and hands the
  adapter's `write_released` the rows added or changed and the keys
  deleted, with the new commit and its sequence. A root's first release
  writes the whole tree, and so does a release of the commit already
  released, after clearing the root's rows. A release that is refused
  writes nothing, a graph with no such kind reads and writes nothing more,
  and `sweep` leaves the tables alone. On Postgres the table is the one
  the sql generator writes (`<member>_released`): the kind's root and
  entity key columns, its content columns under their names, `commit_id`
  and `sequence`.
- `run_sweeper(interval, options, on_pass, stop)` runs a sweep now and then
  every `interval` (a `timedelta`) until the `threading.Event` `stop` is
  set, and returns. A pass under way finishes first.
- psycopg 3 is the `postgres` extra (`superschematic-versiongraph[postgres]`).
  No module imports it until `psycopg_client` is called. Its client runs
  each statement through a raw cursor and reads every column as the text
  Postgres wrote, so psycopg's type adaptation touches no value. Over a
  connection it runs one transaction at a time, as a savepoint when the
  caller holds a transaction on it; over a `psycopg_pool.ConnectionPool`
  each transaction takes a connection of its own.

The generated facade (`<module>/versiongraph_<name>.py` in a Python types
package whose schema declares a graph) wraps the engine with typed trees
and edits; "Use the engine from Python" in the version graphs reference
shows it. It names what the engine names by column by the typed value's
field, by its JSON name (`contentHash`, not the column `content_hash` nor
the attribute `content_hash`), as an edit and a tree's row do:

- `merge` and `rebase` return a `TypedMergeResult`, whose conflicts are
  `TypedConflict`s. A conflict's `path` names its field
  (`/contentHash`, `/timings/bake`), a group (`/rating`) or the whole
  entity (`""`), and `fields` is the engine's `columns`, each as its
  field. A column's `base`, `ours` and `theirs` are the engine's. A
  group's are the object of its fields, each number as written, a to-one
  relation among them as the object that holds its key, as an upsert
  takes one. The whole entity's are its row keyed by field as a tree's
  row is, its to-one relations left out, so the kind's model reads it
  (`Note.model_validate_json(conflict.ours)`).
- A `Resolution`'s `path` is a conflict's: it is read by field, and by
  column too, so a path the engine reported still settles its conflict. A
  group's `value` is an object keyed by field, or by column.
- `branch(from_ref, name, base=None)` takes the engine's base commit.
- A facade's graph names the permission a write that names a time needs
  (`FacadeGraph.import_permission`, `""` for none), which the facade
  gives its engine. `save(ref, version, edits, *, at=None, permissions=())`
  passes its time and its caller's permissions through, and `commit` and
  `merge` pass their `CommitOptions`' `at` and `permissions`; the facade
  keeps no permissions of its own.
- A facade's graph names the epoch steps its schema declares, as JSON
  (`FacadeGraph.epochs`, `""` for none), which the facade builds its
  engine with.
- `entity_history` returns `TypedEntityChange`s, whose `row` is the typed
  value of the entity as of the commit, as a tree of the commit holds it
  (the kind's model), and `None` where the engine's is.

## Use the engine on SQLite

```python
import sqlite3
from superschematic_versiongraph.engine import Engine
from superschematic_versiongraph.sqlite import SqliteAdapter, sqlite_client

connection = sqlite3.connect("recipes.sqlite", isolation_level=None)
client = sqlite_client(connection)
adapter = SqliteAdapter(descriptor, graph="recipe")
adapter.create_tables(client)
engine = Engine(descriptor, adapter.storage(client), schema_epoch=1, snapshot_every=32)
```

- The SQLite adapter is the TypeScript package's
  (`runtime/versiongraph/README.md`, "SQLite"), statement for statement
  (but that it writes patches, snapshot entries and released rows 100 to a
  statement) and stored form for stored form, so a file one writes the
  other reads: nine
  `STRICT` tables, the same for every graph, each row carrying its graph's
  name, history written in the statements that change a row, and every
  value stored canonical. It reads only the descriptor's kinds.
- A graph with a kind that keeps its released rows (D139) has a tenth
  table, `released`, which is not among the layout's nine:
  `released_layout(table_name)` returns its one statement, and
  `create_tables` runs it only for such a graph. The name function is
  asked for `released` only by `released_layout` and by an adapter of such
  a graph, so one that names the nine tables alone serves every other. A row is one entity of a
  kind of a root: `graph`, `kind`, `root_id`, `entity_key`, the release's
  `commit_id` and `sequence`, and `data`, the canonical JSON object of the
  kind's content columns (its `columns` less its role columns, its author
  and `excluded`), sorted by name, a column the row lacks as `null`.
  `write_released` refuses a release's commit that is another graph's or
  another root's, as `write_release` does.
- `SqliteAdapter(descriptor, graph=..., table_name=..., clock=...)`:
  `table_name` names each table and index from its local name
  (`default_table_name`, `graph_` before it, when absent), and `clock`
  gives a transaction's time in whole microseconds since the Unix epoch
  (the system clock, `time.time_ns() // 1000`, when absent), inside
  +/-(2^53-1). A transaction reads it once, when it begins: on a
  connection of its own once `BEGIN IMMEDIATE` holds the write lock, and
  inside a transaction the caller holds once its savepoint is set; one
  begun inside another takes the outer one's time. A stored integer outside
  +/-(2^53-1), which the TypeScript adapter does not read, is refused.
  `sqlite_layout(table_name)` lists the layout's statements, and
  `released_layout(table_name)` the released table's, for a caller that
  runs its own migrations, and `create_tables` runs them, reading the clock
  once as every transaction does.
- `sqlite_client(connection)` binds an open `sqlite3.Connection`, which
  must be opened with `isolation_level=None` (or `autocommit=True` from
  Python 3.12) so the module never begins a transaction on its own: the
  client issues `BEGIN IMMEDIATE`, `SAVEPOINT`, `RELEASE`, `COMMIT` and
  `ROLLBACK` itself. It refuses a SQLite older than 3.37.0
  (`MIN_SQLITE_VERSION`, the first with `STRICT` tables) or one without
  the JSON functions, and turns the connection's foreign keys on, which
  SQLite ignores inside a transaction.
- Each transaction begins with `BEGIN IMMEDIATE`, which waits for the
  file's write lock as long as the connection's `timeout` says and then
  fails with SQLite's busy error. One begun inside another, or while the
  caller holds a transaction on the connection, is a savepoint of it, so
  the graph's writes commit or roll back with the caller's. Over one
  connection the client runs one transaction at a time; bind one client
  per connection.
- A name already taken is `name_taken`, from the unique index on live
  refs' names. `is_unique_violation` reads that refusal: by the error's
  `sqlite_errorcode` (2067) from Python 3.11, and before it, when the
  sqlite3 module's errors carry no code, by SQLite's words for it.
- Rows travel as JSON text read by `exactjson`, so a number keeps its
  digits from the row written to every row read; no value goes through a
  `float`.

## Development

```
cd runtime/versiongraph/python
uv run pytest -q                            # builds the extension with maturin, then the tests
uv run --python 3.9 --isolated pytest -q    # the same on the 3.9 floor
make python                                 # from the repository root: both, with cargo fmt and clippy
make versiongraph-scenarios-python          # from the repository root: the SQLite pass, then the Postgres tests
```

uv builds the package with maturin into `.venv` and rebuilds it when the
binding's or the core's Rust sources change (`[tool.uv] cache-keys`). The
build needs cargo and the toolchain `tools.env`'s `RUST_VERSION` names,
which the crate declares as its `rust-version`. `make` exports it as
`RUSTUP_TOOLCHAIN`; for a bare `uv run`, export `RUSTUP_TOOLCHAIN` yourself
or make that toolchain rustup's default. `tests/test_vectors.py` runs
every vector in `runtime/versiongraph/testdata/vectors` as JSON text
through `run` and
through the typed operations with an exact codec, comparing each output
with the vector's `expect`, member order and number digits included, and
through the module-level operations when `json` reads the vector without
loss. It also checks every vector's input and output against the types
in `contract.py` and fails when a member or literal there appears in no
vector. `tests/test_binding.py` checks the errors, that many calls do not
grow the process, and that the core runs with the GIL released.
`tests/test_engine.py` checks the engine's rules that need no database,
that `order_keys` makes the core's keys and what `entity_history` reads
of storage and returns of it, `tests/test_import_times.py` checks the time
a save, a commit and a merge may name where the scenarios do not reach
(which permissions cover the import permission, the engine's clock, the
range a time is held to, what a refusal costs, and that permissions
without a time change no storage call), over the SQLite adapter in memory,
and `tests/test_scenarios.py` reads every scenario file and checks the
scenario format's rules without one. The SQLite tests need no database
server and run everywhere the others do, on Python 3.9 too:
`tests/test_scenarios.py` runs every scenario through the engine and the
SQLite adapter, in an in-memory database, and `tests/test_sqlite.py` holds
the adapter's own rules: the version fences, a taken name, the history it
writes, the time a row write and a commit write name, `STRICT` tables and foreign keys, two graphs in one file, the name
function, the clock, its ids, a second connection's wait for the write
lock, savepoints and the caller's transaction, a number's digits end to
end, every canonical vector as a round trip, the released table and what
`write_released` writes into it and refuses, a root's primary lines and
an entity's patches and history, and what the binding refuses. `tests/test_sqlite_vectors.py` holds the adapter to the shared
SQLite vectors (`runtime/versiongraph/testdata/sqlite`): its layout and
its released table are `layout.json`'s, the database the TypeScript
adapter wrote reads back as `typescript.json` byte for byte, one graph
reads none of another's, and the TypeScript script replayed through this
adapter writes `typescript.sql` byte for byte.

The Postgres tests need `SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL` and
skip without it; `make versiongraph-scenarios-python` runs the SQLite pass
first, then fails without it.
`tests/test_scenarios.py` runs every scenario in
`runtime/versiongraph/testdata/scenarios` through the engine and the
adapter, each in a schema of its own holding the fixture's DDL.
`tests/test_canonical.py` runs every canonical vector through the rules and
checks each rendering against Postgres. `tests/test_adapter.py`,
`tests/test_sweeper.py` and `tests/test_facade.py` hold the adapter's, the
sweeper's and the facade's own rules: a ref lock another transaction waits
for, the version fences, the sweep lock, a prune that keeps pinned images,
the time a row write and a commit write name, the rows `write_released` writes into a kind's released table, a root's
primary lines and an entity's patches and history,
the psycopg client's savepoint and pool, a pass skipped while the lock is
held, an idle draft written during a pass, a relation written as its
target's key, a parent's children arranged through the facade, an
entity's history with each entry's row, a change set branched at an older
commit, a merge's conflicts and resolutions named by field, and a write's
time and permissions passed through the facade.
`tests/test_facade.py` also checks, without a database, how the facade
names a conflict and reads a resolution, and that it gives its engine the
graph's import permission.

The reference page is "Version graphs" in the docs site
(`docs/src/content/docs/reference/version-graphs.md`).
