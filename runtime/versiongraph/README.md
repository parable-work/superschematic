# Version-graph core

The version-graph core composes, merges, diffs, hashes and validates trees
of versioned rows, makes the order keys that place a row among its
siblings, and reads a tree written at an older schema epoch as a newer one
reads it (D17, D19, D32 and D137). It is one Rust crate
with no IO, clock or randomness. Its operations take one JSON document and
return one. A graph descriptor tells it which columns of each kind's rows
play which role, so it holds no per-kind code.

```
rust/               superschematic-versiongraph: the core and its C ABI (rlib, staticlib, cdylib)
go/                 the Go binding (package versiongraph) over the static archive or WebAssembly module
go/canonical/       package canonical: Postgres renderings to canonical rows, plain Go
go/storage/         package storage: the storage adapter interface the engine runs over, plain Go
go/engine/          package engine: the Go engine, every graph operation over a storage adapter and the binding
go/postgres/        package postgres: the Postgres storage adapter, with a pgx binding
go/sqlite/          package sqlite: the SQLite storage adapter, with database/sql bindings
rust-engine/        superschematic-versiongraph-engine: the Rust engine, storage traits and Postgres adapter
typescript/         @superschematic/versiongraph: the wasm32-unknown-unknown build with typed operations, and the
                    TypeScript engine (./engine), its Postgres adapter (./postgres), its SQLite adapter (./sqlite)
                    and the facade base (./facade)
python/             superschematic-versiongraph (module superschematic_versiongraph): the Python binding, a PyO3
                    extension over the core built with maturin, with typed operations, and the Python engine
                    (engine), its Postgres adapter (postgres) and the facade base (facade)
testdata/vectors/   the core's contract as vectors: {name, op, input, expect}
testdata/canonical/ the canonical row contract as vectors: {cases} per class, {rows}
testdata/fixture/   the scenarios' graph: fixture-version-graph-db's descriptor and Postgres DDL
testdata/scenarios/ the engines' contract as scenarios: {name, description, roots, steps}
testdata/sqlite/    the SQLite adapters' contract: the layout, a file the TypeScript adapter wrote, and its reads
```

This page is the contract. The vectors are its executable form: the Rust
tests, the Go binding, the TypeScript package's tests and the Python
package's tests run every core vector, and package `canonical`, the Rust
engine's module `canonical` and the Python package's module `canonical`
run every canonical vector. The scenarios are the engines' contract: the
Go, TypeScript, Rust and Python engines run every one through their
Postgres adapters and through their SQLite adapters. The SQLite vectors
are the SQLite adapters' contract, which the TypeScript package's, the Go
module's, the Rust engine's and
the Python package's tests check. The package's
types for this contract are `typescript/src/contract.ts`.

## Descriptor

The descriptor is version 3. The core refuses any other version with
`invalid_descriptor`, version 2 included: a version 2 descriptor does not
say what each kind's history keeps, and reading it as keeping everything
forever would be wrong for a kind that prunes or leaves columns out. A
descriptor without `version` is version 1, which nothing has shipped.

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
      "kind": "step",
      "table": "step",
      "historyTable": "step_history",
      "key": "entity_key",
      "id": "id",
      "ref": "ref_id",
      "root": "recipe_id",
      "tombstone": "deleted_on_ref",
      "version": "_version",
      "author": "updated_by",
      "parent": { "key": "parent_step_key", "kind": "step" },
      "order": "position",
      "units": { "timings": "keyed", "inputs": "jsonSchema" },
      "excluded": ["created_at", "created_by", "updated_at", "recipe_id"],
      "history": { "retentionDays": 365, "exclude": ["created_by"], "actor": "updated_by" },
      "columns": {
        "_version": "integer", "created_at": "dateTime", "created_by": "uuid",
        "deleted_on_ref": "boolean", "entity_key": "uuid", "id": "uuid",
        "inputs": "json", "parent_step_key": "uuid", "position": "integer",
        "recipe_id": "uuid", "ref_id": "uuid", "timings": "json",
        "title": "string", "updated_at": "dateTime", "updated_by": "uuid"
      }
    },
    {
      "kind": "cover",
      "table": "cover", "historyTable": "cover_history",
      "key": "entity_key", "id": "id", "ref": "ref_id", "root": "recipe_id",
      "tombstone": "deleted_on_ref", "version": "_version",
      "singleton": true,
      "excluded": ["recipe_id"],
      "history": { "exclude": [] },
      "columns": {
        "_version": "integer", "deleted_on_ref": "boolean", "entity_key": "uuid",
        "id": "uuid", "photo_url": "string", "recipe_id": "uuid", "ref_id": "uuid",
        "tags": "string[]"
      }
    }
  ]
}
```

The Go ORM generator builds each graph's descriptor from the IR and writes
it twice: as the constant `<Name>GraphDescriptor` beside the generated
facade (`versiongraph_<name>.go`) in the ORM package, and as
`versiongraph/<name>.json` in the Go types module.

| Member | Meaning |
|---|---|
| `version` | `3`. |
| `graph` | Optional. The graph's name; the core does not read it. |
| `root` | The graph root's `table` and its `key` column. |
| `refTable`, `commitTable`, `patchTable`, `releaseTable`, `snapshotTable` | The tables of the graph's refs, commits, patches, release pointers and snapshot entries. Each is non-empty; the core does not read them. |
| `kinds[].kind` | The kind's name: the tree member that holds its rows. Unique. |
| `table`, `historyTable` | The table that holds the kind's rows, and the one that holds their history images. |
| `releasedTable` | Optional. The table that holds the released tree's rows of the kind (D139), which a storage adapter rewrites at each release ([Released rows](#released-rows)). Non-empty when present; the core does not read it. |
| `key` | The entity key column: the logical identity rows are matched on. Its value is a non-empty string. |
| `id` | The row id column. |
| `ref` | The column naming the ref the row was written on. |
| `root` | Optional for the core, which does not read it; a storage adapter needs it. The column holding the graph root's key, which the adapter writes on every row. |
| `tombstone` | A `boolean` column; `true` marks the row as the entity's delete. Absent or `null` is `false`. |
| `version` | The row version column. |
| `author` | Optional. The column naming who wrote the row; conflicts report it. |
| `parent` | Optional. `key` is a column holding the parent row's entity key (a string, or `null` for none), with the class of the parent kind's `key` column, and `kind` is the parent's kind, which may be the kind itself. |
| `order` | Optional. The column that orders siblings: an `integer` column, or a `string` column of order keys ([Order](#order)). |
| `singleton` | Optional, default `false`. At most one live row. |
| `units` | Optional. A conflict unit per column: `atomic` (the default), `keyed` or `jsonSchema`. `keyed` and `jsonSchema` need a `json` column. |
| `unit` | Optional. `"entity"` makes the whole entity one conflict unit ([merge](#merge)). Such a kind names no group and no `keyed` or `jsonSchema` column. Any other value, `null` included, is refused. |
| `groups` | Optional. Groups of columns that merge as one conflict unit each, `{"<group>": ["<column>", ...]}` ([merge](#merge)). A group's name is not empty and is no column of the kind, since its path is `/<group>`; it holds at least one column; each of its columns is content, `atomic`, and in no other group, and is listed once. |
| `excluded` | Optional. Columns that are not content: audit columns and the graph's own columns. |
| `history` | What the kind's history keeps (below). Required. |
| `columns` | Every column of the kind's table, with its value class (below). Every column another member names must be here. |

The role columns (`key`, `id`, `ref`, `root`, `tombstone`, `version`,
`author`) must be distinct and are never content. Every other column of a
row is content unless it is excluded. Only content is compared, merged,
diffed and hashed, so two rows with equal content are the same version
whatever their ids, refs, versions and audit columns say; a content column a
row lacks is `null` to the core ([Trees and rows](#trees-and-rows)). Role
columns may also be listed in `excluded`. The `parent` key and `order`
columns must be content, and a unit may only name a content column. Unknown
members are refused, and so is an empty table or column name.

`history` holds what the sql generator's history trigger and prune
function hold for the kind's table, for a storage adapter that writes
history itself rather than through triggers (D32). The generator computes
both from the same code (`sqlutil.VersionedHistory`), so they never
disagree. The Postgres adapters do not read it, since their triggers and
prune functions hold the same facts.

| Member | Meaning |
|---|---|
| `retentionDays` | Optional. How many days of history pruning keeps, `@versioned({ retentionDays })`: an integer from 1 to 2147483647, the largest Postgres `INTEGER`, which the prune function's `retention_days` is. Absent for no retention, and then nothing is pruned. |
| `exclude` | The columns every history image leaves out, `@versioned({ exclude })`, in the order it names them; `[]` for none. Each is a column of the kind that is not content (it is `excluded` or the `author`) and is not one of the role columns a history image is found and read by (`key`, `id`, `ref`, `root`, `tombstone`, `version`), and none is named twice. |
| `actor` | Optional. The column a delete's image names its actor in: `deleted_by` when the kind has it, else `updated_by`. Absent when the kind has neither, or when that column is in `exclude`, since a delete's image leaves it out too. It is a column of the kind, not in `exclude`, and not one of those role columns; it may be the `author`. |

The core checks `history` against the kind's columns and does not read it
otherwise. An unknown member is refused, and so is a `null` member.

The tables and the value classes are for a storage adapter, which builds its
statements from them and normalizes each row it reads (below). The core
checks that they are there and fit the roles; it does not check a row's
values against their classes, and a row may carry a column `columns` lacks.

### Value classes

A value class names the rule that gives a value's canonical JSON (below).
The generator derives it from two things: what the schema runtime's JSON
for the field's type is (`runtime/schema`, D12 and D14), and the SQL type
the sql generator stores the column as, which is the scalar's `sql` type
mapping or, without one, the type its traits or primitive infer. An
element whose scalar is stored as `JSONB` is `json`, whatever JSON it
holds. Otherwise a string stored as `UUID`, `TIMESTAMPTZ`, `DATE`, `TIME`,
`INTERVAL`, `NUMERIC` or `DECIMAL` is `uuid`, `dateTime`, `date`, `time`,
`duration` or `decimal`, and one stored as `TEXT`, `VARCHAR`, `CITEXT` or
`INET` is `string`; an enum stored as `TEXT` is `enum`; an integer or a
number stored as `BIGINT`, `INTEGER` or `SMALLINT` is `integer`, and one
stored as `DOUBLE PRECISION`, `REAL`, `NUMERIC` or `DECIMAL` is `number`; a
boolean stored as `BOOLEAN` is `boolean`; and a JSON array stored as
`vector(n)` is `vector`. A map is stored as `JSONB` and is
`json`. A to-one relation holds its target's key and has its class. A list
(`T[]`) adds `[]` to its element's class and a list of lists (`T[][]`)
adds `[][]`. A `@jsonField` value and a list of lists are stored in a
`JSONB` column and hold the schema runtime's JSON: an object type or a
JSON value there is `json`, and any other element has the class it would
have in a column of its own (a list of lists of `Generic.Int64` is
`integer[][]`). Any other pair has no rule and a graph member with one
fails generation, naming the field and the SQL type: a JSON scalar stored
as `TEXT` (an `Embedding.Vector` without `dimensions`),
a JSON object stored as `POINT` (`Geo.Location`), a string stored as the
`BIGINT` a duration's name infers, and an object type without
`@jsonField`.

## Trees and rows

A tree is `{"<kind>": [row, ...]}`. A kind the descriptor lacks is refused;
a missing kind has no rows. A row is a canonical row (below): a JSON object
keyed by column name, the same whether a storage adapter read it live or
from a history image, so a live row and its history image compare and hash
the same. Numbers keep the digits they were written with, so a `numeric`
wider than a double survives.

A row whose tombstone is `true` is a delete. Everywhere but `compose`, a
tombstone row and an absent row are the same deleted state.

A kind's content columns are the descriptor's `columns` less the role
columns and `excluded`. A row that lacks one holds it as `null` wherever the
core compares, merges, diffs or hashes content. After a kind gains a
column, the history images written before the change lack it while the live
rows read it as `null` (Postgres's `ADD COLUMN` without a `DEFAULT` gives an
existing row `null`), and both are the same content, so adding a column
moves no hash, comparison, patch or merge on any backend. A column added
with a `DEFAULT` is outside this rule: on Postgres the existing rows read
the default while the images written before lack the column, which the
core reads as `null`. The default is a value, and a value is content, so a
ref and its head commit hash differently and a save of a row as its base
holds it is a change. Add the column without a default, and write its values
through the graph. A role or excluded column a row lacks is nothing, as it
is when the row has it. A column a row carries that `columns` lacks is
content unless it is a role or excluded column, but it is not read as
`null` where another row lacks it, and it is hashed as the row holds it,
`null` included, as compare, merge and diff read it: only a declared
content column's `null` hashes as absent.

`compose` returns each row as its input gave it. The rows `diff` and
`merge` return are the ones an engine writes back, and a storage adapter
keeps a row's stored value for a column a write lacks, so each of them
carries every content column the descriptor declares, `null` where its input
row lacked one. Otherwise a revert to a commit written before the gain would
write the commit's image, which lacks the column, over a row that holds a
value there, and the value would stay.

### Order

A kind's order column is `integer` or `string`, and its class says which
every row of the kind holds. Rows sort by order and then by entity key, so
two rows of one parent may hold one order, and the entity key settles them.

An integer order must be an integer inside +/-(2^53-1), the integers a
JavaScript number holds exactly; outside it, a browser would sort rows
differently from the server. An integer of any width outside the range, even
one too wide for 64 bits, is out of range; a number with a fraction or an
exponent is not an integer.

A string order is an order key (D137): one or more characters of
`0-9A-Za-z`, compared by its bytes, so a digit sorts before an uppercase
letter and that before a lowercase one, and a key sorts before every key it
begins (`A` before `A0`). Any other string, an empty one, `null` and an
absent column are refused as `invalid_row`. A key has no range. A row placed
between two others takes a key between theirs, which
[`order_keys`](#order_keys) makes, so an insert writes one row where an
integer order renumbers every later sibling. Two refs that each insert into
one gap make the same key; merged, the two rows keep it, and no finding or
conflict says so.

## Canonical rows

A canonical row is a JSON object keyed by column name. Each value is the
schema runtime's JSON for the field's type, in one canonical form per value
class, so a content hash does not depend on the database that stored the
row (D19). A storage adapter normalizes what its database returns, live rows
and history images alike, and hands the core only canonical rows.
`null` is `null` in every class.

For Postgres, a live row is `to_jsonb(row)` and a history image is the JSONB
the history trigger stored from `to_jsonb(NEW)`; each is rendered as text in
the session's settings (a `timestamptz` in the session's time zone, an
`interval` in `IntervalStyle` `postgres`, the default). One rule per class
turns a value from that rendering into its canonical JSON:

| Class | Canonical JSON | From Postgres |
|---|---|---|
| `string` | The JSON string, escaped as the core's canonical JSON escapes: `"` and `\`, `\b` `\f` `\n` `\r` `\t` by name, any other control character as `\u00xx` in lowercase hex, everything else as it is. | Any JSON string. An `inet` is the text Postgres renders for it: IPv6 in lowercase with zeros compressed, and a single host without its prefix length (`2001:DB8::0001/128` is `2001:db8::1`; `10.1.2.3/8` keeps its `/8`). |
| `enum` | The member's value, as a `string`. | Any JSON string. |
| `integer` | The integer's digits, exactly however wide, with an optional minus and no leading zeros; `-0` is `0`. | A JSON number with no fraction or exponent (`bigint` renders so). |
| `number` | The number's exact decimal value in the layout of ECMAScript's `Number::toString`: plain digits while the decimal point falls within 21 digits of the first and no more than six zeros follow it, else one digit, a fraction and a signed exponent (`1e+21`, `1.5e-7`); no trailing zeros (`1.50` is `1.5`); `-0` is `0`. For a double, this is the text `JSON.stringify` and Go's `encoding/json` write. Digits are never rounded. | Any JSON number. `to_jsonb` renders a `double precision` as a `numeric`, never with an exponent (`1e300` as 301 digits); `NaN` and infinities, which it renders as strings, are refused. |
| `boolean` | `true` or `false`. | A JSON boolean. |
| `uuid` | The scalar core's canonical form: base62 of the UUID's 128 bits (`0123456789A-Za-z`), with the nil UUID as `"0"`. | The hyphenated form, in either case, or base62 (a JSON value the ORM stored). |
| `dateTime` | RFC 3339 in UTC with `Z`, the fraction of a second without trailing zeros and left out when zero: Go's `RFC3339Nano` of the UTC time (`2026-09-01T10:00:00.12Z`). | RFC 3339 with an offset, which may carry seconds (`+00:17:30`). The offset follows the session's time zone, so an image written under another zone normalizes to the same value. A year outside 0000-9999, `BC`, `infinity`, a time without an offset and an offset of a day or more (`+24:00`) are refused. |
| `date` | `YYYY-MM-DD`. | `YYYY-MM-DD`; `BC`, `infinity` and a day that does not exist are refused. |
| `time` | `HH:MM:SS` on a 24-hour clock, the fraction of a second without trailing zeros and left out when zero: what Postgres renders for a `time`. | `HH:MM:SS` with an optional fraction, and the other forms the scalar accepts, which a JSON value the ORM stored keeps as written: `HH:MM` (`10:00` is `10:00:00`) and a 12-hour clock (`2:30 pm` is `14:30:00`, `12:05 am` is `00:05:00`), each read as Postgres reads it into a `time`. The scalar has no fraction, but a `time` column written past it can hold one, which is kept. `24:00:00`, which the scalar refuses, is refused. |
| `duration` | The scalar core's canonical form: under a second, the largest of `ms`, `us` and `ns` that holds it whole (`500ms`, `1500us`); from a second, hours and minutes when present, then seconds with their fraction (`1h30m0s`, `1m30s`, `1.5s`); `0s` for zero. | Interval text (`01:30:00`, `1 day 02:00:00`, `-1 days +02:00:00`), where a day is 24 hours, or a duration string (`1h30m0s`, `1.5ms`, a JSON value the ORM stored). Months and years, which have no fixed length, are refused. |
| `decimal` | The exact decimal in plain notation as a JSON string: an optional `-` (never `+`, never `-0`), no leading zeros except a single `0`, and no trailing fraction zeros (`"1.5"`, `"0"`, `"-2.25"`). Digits are never rounded and never take an exponent. | A JSON number, which `to_jsonb` of `NUMERIC` writes plainly and an epoch step's constant may write with an exponent (`5e-7` is `"0.0000005"`), or a plain decimal JSON string. `NaN`, infinities, a string with an exponent and an exponent past 131072 either way are refused. |
| `vector` | A JSON array of finite numbers (`[0.5,-1,2]`), each formatted as `number`, with no whitespace. | pgvector's text string (`"[0.5,-1,2]"`) or a JSON array of finite numbers. `NaN`, infinities and non-number elements are refused. |
| `json` | The JSON value with object members sorted by key (by code point, not jsonb's order by length), no whitespace, strings as `string`, and every number as `number`. | Any JSON value. |
| `<class>[]`, `<class>[][]` | A JSON array of the element class's canonical values, or of such arrays. A null element is refused (D12). | A native array renders as a JSON array; a list of lists is JSONB. |

A canonical row's members are sorted by column name. A column the row has
and the descriptor's `columns` lacks is refused; a declared column the row
lacks (a history image leaves out a `@versioned({ exclude })` column, and
one taken before its kind gained a column lacks that column) stays absent,
and the core reads it as `null` when it is content; the content hash leaves
out a declared content column that is `null`, so the row hashes as the row
that holds it `null` and as the row did before its kind declared the
column.

An image an [epoch step](#schema-epochs) stands above may have an older
shape, so an adapter reads it as it was recorded (`RecordedImages`), by the
classes the engine gives it: each column's is the class of the column the
steps leave its value in (#1254). A column they give no class, and a value
its class refuses, keep the JSON history holds, in the class `json`'s form,
and every other value is canonical. The engine hands the rows to the core's
`upgrade`, and then reads each by its kind's columns under the rules above.

`testdata/canonical` holds the vectors: one file per element class,
`{"cases": [{"name", "class", "sql"?, "timeZone"?, "postgres", "canonical"}]}`,
with `"error"` (why, not compared) in place of `canonical` for a value the
rule refuses, and `rows.json`, `{"rows": [{"name", "columns", "sql",
"timeZone"?, "postgres", "canonical"}]}`, where a refused row also has
`recorded`, the row as `RecordedImages` reads it. `postgres` is the value as it
appears in `to_jsonb` of a row that holds `sql` under the session time zone
`timeZone` (UTC when absent), or with no `sql` JSON that `to_jsonb` never
renders, and `canonical` is the exact text of its
canonical JSON. Package `canonical` in the Go module
(`go/canonical`: `Postgres(class, value)`, `PostgresRow(columns, row)` and
`RecordedRow(columns, row)`) implements the rules and runs every vector, and
checks each `postgres` with `sql` against a real Postgres when `SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL`
names one; the TypeScript package's `canonicalValue`, `canonicalRow` and
`canonicalRecordedRow` (`typescript/src/canonical.ts`) and the Python
package's `canonical_value`, `canonical_row` and `canonical_recorded_row`
(`python/superschematic_versiongraph/canonical.py`) do the same.

## Operations

Every output is deterministic: object members are sorted by name, so a
tree lists its kinds by name rather than in descriptor order; rows sort by
order (an integer by its value, an order key by its bytes) and then entity
key; and lists sort by kind, entity key and path.

### compose

Input `{"descriptor", "base", "overlay"}`, output `{"tree", "findings"}`.

Lays one ref's rows (`overlay`) over a base tree by entity key. A live
overlay row replaces the base row. A tombstone removes the entity, in the
overlay or in the base. A removed entity removes its descendants through the
winning rows' parent keys, including children added under it later. A row
whose parent is absent without having been removed is kept and reported as an
`absent_parent` finding. The tree has every kind of the descriptor and no
tombstones.

### merge

Input `{"descriptor", "base", "ours", "theirs", "resolutions"?}`, output
`{"merged", "conflicts", "entities"}`.

A three-way merge per entity, then per unit:

- An entity changed on one side only takes that side, including a delete.
  Equal changes agree. Deleted on both sides agrees.
- An edit against a delete conflicts at path `""` (the whole entity).
- Two different edits of a live entity, or two different adds of one entity
  key, merge unit by unit. A unit changed differently on both sides
  conflicts; an add has no base, so every unit is absent in it.
- Two different edits, or two different adds, of an entity whose kind is
  one unit (`"unit": "entity"`) conflict at path `""`, as an edit against a
  delete does.
- On every side, a content column a row lacks is `null`, so absent and
  `null` are one value in every unit: a side that never set a column the
  base lacks does not conflict with a side that sets it. A `keyed` or
  `jsonSchema` column a row lacks is the JSON value `null`.

Units, and their paths (JSON Pointers into the row):

| Unit | Path | Merges |
|---|---|---|
| `atomic` | `/<column>` | The whole value. |
| a group | `/<group>` | The group's columns together. Its value on a side is the object of its columns' values there, `{"<column>": value, ...}`, each column the row lacks as `null`; in an add's base the group is absent. Two sides that change the group differently conflict, whichever of its columns each changed, so no merge takes one column of a group from one side and another from the other. |
| the entity | `""` | The whole row, for a kind whose `unit` is `entity`. |
| `keyed` | `/<column>/<key>` | Each top-level key of an object. When a side's value is not an object, the column is one unit. A `null` or absent base is an empty object. |
| `jsonSchema` | `/<column>/...` | A JSON Schema object: each entry of `properties` is a schema node of its own, recursively (`/<column>/properties/<name>`); each name's membership in `required` is a boolean unit; every other keyword is atomic (`/<column>/<keyword>`). A `null` or absent base node is an empty object. |

In a JSON Schema, removing a property conflicts with a concurrent edit under
it, and so does retyping one: a node whose `type` or `$ref` one side changed
merges only when the other side left the node alone or made the same change.
A membership unit never conflicts. The merged `required` keeps ours' order,
then the names only theirs added.

A conflict is `{"kind", "entityKey", "path", "base"?, "ours"?, "theirs"?,
"columns"?, "oursAuthor"?, "theirsAuthor"?}`. `base`, `ours` and `theirs`
are the unit's values, each left out where the unit is absent; for path
`""` they are whole rows as the input gave them, left out on a deleted
side. A content column a row lacks is reported as `null`, so a unit is
absent only in an add's base, or as a key or property a JSON value lacks.
`columns` lists the columns that ours and theirs hold differently, sorted,
on a group's conflict and on a conflict of two edits of an entity that is
one unit; no other conflict has it, an edit against a delete included. The
authors are each side's `author` column, tombstones included.

`resolutions` settle conflicts by unit path:
`{"kind", "entityKey", "path", "take"}` takes the unit from `"base"`,
`"ours"` or `"theirs"` (a unit absent there is removed), and
`{"kind", "entityKey", "path", "value"}` gives the value (JSON `null` is a
value). A whole-entity conflict takes a side. A group's value is an object
of each of the group's columns and no other member; any other value is
refused as `invalid_resolution`, and taking `"base"` for a group both
sides added leaves its columns `null`. A resolution must match a
conflict of this merge exactly, so one that names a column of a group, or a
column of an entity that is one unit, matches none; one that does not is
refused, as are two for one unit. A resolved row is checked like an input row, so a resolution that
leaves the order column missing, not an integer, or for a string order not
an order key, is refused as `invalid_row`, and an integer outside the range
as `order_out_of_range`. Taking `"base"` for the order of an entity both
sides added is such a resolution: an add has no base value.

The order column is one atomic unit like any other, whichever its class: a
move on one side merges with an edit of another unit on the other, and two
moves of one entity to different orders conflict at `/<order column>`.

`merged` is a tree of every entity's result: the winning row, a winning
delete's tombstone when that side has one, or, for a unit-level merge, ours'
row with the merged content. Each row of `merged` carries every content
column the descriptor declares, `null` where the input row it came from
lacked one (a unit a resolution took from an add's base included). A
conflicted entity is not in it, so apply `merged` only when `conflicts` is
empty. `entities` lists every entity as `{"kind", "entityKey", "side",
"deleted"?}`: `side` is `ours` when the result equals ours (nothing to write
onto ours), `theirs` when it equals theirs, `merged` when it equals neither,
and `conflict` when a conflict is left; `deleted` is `true` when the result
is a delete. The merge does not check the singleton rule or parent edges
across entities; run `validate` on the result.

### diff

Input `{"descriptor", "from", "to"}`, output `{"changes"}`.

Each change is `{"kind", "entityKey", "operation", "row"?}`. An entity live
only in `to` is an `ADD` and one live in both with different content an
`UPDATE`, both with `to`'s row. A content column absent on one side and
`null` on the other is no difference. A change's row carries every content
column the descriptor declares, `null` where `to`'s row lacks one, since an
engine writes it back (a revert, a rebase). One live only in `from` is a
`DELETE`, with `to`'s tombstone row when it has one.

### content_hash

Input `{"descriptor", "tree"}`, output `{"contentHash"}`: SHA-256, as
lowercase hex, of the canonical JSON (object keys sorted by code point, no
insignificant whitespace, numbers as written) of

```
{"<kind>": [{"entityKey": "...", "content": {<content columns>}}, ...], ...}
```

with each kind's live rows sorted by entity key. The content holds each
content column the descriptor declares whose value is not `null`, and each
content column the row carries that the descriptor does not declare, as the
row holds it. A declared content column that is `null` is left out, and so
is one the row lacks, which the core reads as `null`. So a row that lacks a
declared content column hashes as the row with it `null`, a ref's composed
tree and its head commit's tree hash the same whichever rows carry the
column, and a column a kind gains moves no hash: each row written before it
lacks it or holds it `null`, so under the descriptor that declares it a
tree hashes as it did under the descriptor before, and a commit written
before the gain materializes to the hash it recorded. An undeclared
column's `null` is content, as compare, merge and diff read it, so two
trees hash the same exactly when `diff` finds no change between them. A
value moves the hash, a `DEFAULT` Postgres writes into the existing rows
included. Only a row's own members are left out: a `null` inside a `json`
value is content, and a live row whose every content column is `null` still
hashes as a row. Tombstone rows are left out, as are kinds with no live
rows, so a delete hashes as an absence and a kind added to the descriptor
does not move existing hashes.

### validate

Input `{"descriptor", "tree"}`, output `{"findings"}`, empty for a valid
tree. It checks, per kind: one row per entity key (`duplicate_entity_key`),
at most one live row of a singleton kind (`singleton`, with no `entityKey`),
every live row's parent live in the tree (`absent_parent`), no parent cycles
(`parent_cycle`, one per entity on a cycle), and every integer order in
range (`order_out_of_range`). Equal orders under one parent are no finding.
A finding is `{"code", "kind", "entityKey"?, "message"}`.

### order_keys

Input `{"before"?, "after"?, "count"}`, output `{"keys"}`. It takes no
descriptor.

Makes `count` order keys that sort strictly between `before` and `after`,
lowest first. A bound that is absent or `null` is the start or the end.
`count` is an integer from 0 to 1000000.

Read as the digits of a base 62 fraction (`0` is 0, `z` is 61), a key that
is below another by value is below it by its bytes. The keys are the
fractions that divide the gap between the bounds' values evenly: with `n`
keys wanted, the core takes the fewest digits at which more than `n` steps
of that last digit lie between the bounds, and key `i` (from 1) is the
lower bound, cut to those digits, plus `floor(i * steps / (n + 1))` steps.
Trailing zeros are then dropped, so each key is as short as it can be and
no key made here ends in `0`. One key between the start and the end is `V`;
three are `F`, `V` and `k`; one between `V` and `W` is `VV`.

A gap whose bounds have one value holds no such fraction: `after` not above
`before`, or `after` being `before` followed by zeros (`A` and `A0`), or an
`after` of zeros alone with no `before`. It is refused as `no_order_key`.
Keys made here never meet that, since none ends in `0`; a key written by
hand can. A key appended after the last one halves what is left of the gap
to the end, so a list built only by appends gains a character about every
six rows; `order_keys` for the whole list, saved once, spaces it evenly
again.

### arrange

Input `{"descriptor", "tree", "kind", "parent"?, "keys"}`, output `{"rows"}`.

`keys` are the entity keys of one parent's live children of `kind` in
`tree`, in the order wanted: the rows of the kind whose parent key is
`parent`, or that have none when `parent` is absent or `null`. `rows` are
the children that need a new order key to read in that order, each as an
engine writes it back (every content column the descriptor declares, with
the new key in the order column), in the order wanted.

The core keeps the longest run of children already in order, the longest
subsequence of `keys` whose rows rise by order key and then entity key (of
several, the one a patience sort finds, which the vectors pin), and gives
each run of other children keys between its kept neighbors' with
`order_keys`. When no key lies between two kept neighbors, which hold one
value, the later neighbor gives its key up and the run takes keys up to the
next kept one. A list already in order returns no rows.

The kind's order must be a string: an integer order, or none, is refused as
`order_not_a_key`, since a caller saves an integer order itself. `keys` must
be exactly the parent's live children, each once: a key that is not one, a
tombstoned child, a child left out, a key twice, or a `parent` for a kind
without a parent edge is refused as `invalid_arrangement`.

### upgrade

Input `{"descriptor", "epochs", "from", "to", "tree"}`, output `{"tree"}`.

Reads a tree whose rows were written at schema epoch `from` as epoch `to`
reads them ([Schema epochs](#schema-epochs)). `epochs` are the graph's
epoch steps, listed in rising epoch order, each epoch once and each at most
`to`: a step `{"epoch", "kinds": {"<kind>": [transform, ...]}}` says how a
row written before `epoch` reads at it. `upgrade` applies, in epoch order,
each step above `from` and at most `to`, and each kind's transforms in the
order listed, to every row of the kind, tombstones included; then it reads
the result as a tree of the descriptor, which `compose` would accept, and
returns it with every kind of the descriptor and its rows in the core's
order. With no step in range it returns the rows as given.

A transform is an object of one member:

| Transform | A row of the kind |
|---|---|
| `{"rename": {"from", "to"}}` | that holds `from` holds its value under `to` instead, over any value `to` held. A row without `from` is left alone. |
| `{"drop": {"column"}}` | loses the column. |
| `{"fill": {"column", "value"}}` | that lacks the column or holds it `null` holds `value` there. `value` is not `null`. |
| `{"map": {"column", "values": [[old, new], ...]}}` | whose column equals an `old`, as JSON (a number as written, so `1.0` is not `1`), holds that pair's `new` instead. The first pair that matches wins and is applied once, so `[["a","b"],["b","a"]]` swaps. Each `old` is listed once. |

A transform names a column of the row as it stands when the transform runs,
so a step reads the shape the step before it left, and a rename can bring an
old name to the descriptor's parent key or order column, which `upgrade`
reads only after every step has run. No transform names a role column (the
kind's `key`, `id`, `ref`, `root`, `tombstone`, `version` or `author`):
history and pins find a row by them. A kind is never renamed, split or
merged by a step.

`upgrade` reads forward only. `from` above `to` is refused as
`invalid_request`: `drop` and `fill` lose what a row held and `map` may fold
two values into one, so no step has an inverse. Every other malformed step
or transform is `invalid_transform`, and a kind the descriptor lacks
`unknown_kind`. `from` and `to` are integers from 0 to 2^53-1, a commit's
`schema_epoch`.

## Errors

A refused input returns `{"error": {"code", "message"}}`. `code` is stable;
`message` names the offending part of the input.

| Code | When |
|---|---|
| `invalid_json` | The input is not JSON. |
| `invalid_request` | The input is not an object, a member is missing or unknown, or a tree is not an object of arrays. |
| `invalid_descriptor` | The descriptor is malformed, is not version 3, or breaks a rule above. |
| `unknown_kind` | A tree names a kind the descriptor lacks. |
| `invalid_row` | A row is not an object, or its key, tombstone, parent key or order has the wrong type, or its string order is not an order key. |
| `duplicate_entity_key` | Two rows of a kind share an entity key (every operation but `validate`, which reports it). |
| `order_out_of_range` | An integer order outside +/-(2^53-1) (every operation but `validate`, which reports it). |
| `no_order_key` | `order_keys` bounds with no key between them. |
| `order_not_a_key` | `arrange` of a kind whose order is not a string. |
| `invalid_arrangement` | `arrange` keys that are not exactly the parent's live children. |
| `invalid_transform` | An `upgrade` epoch step or transform is malformed, out of order, above `to`, or names a role column. |
| `invalid_resolution` | A resolution is malformed, names an unknown kind, or repeats a unit. |
| `unmatched_resolution` | A resolution matches no conflict of the merge. |
| `internal` | The core panicked (a bug). |

## Engine and storage

An engine runs a graph's operations (D19): create a primary line, branch,
save, arrange, commit, seal, merge, rebase, revert, release, released,
materialize, compose, diff, history, entity history, discard and sweep. It
drives the core through its
language's binding and reaches storage only through a storage adapter,
which holds the transaction of each operation and returns canonical rows.

Every engine keeps the same rules. A branch makes a change set of a ref
whose base is the ref's head, or the commit the caller names (#1040): a
commit of the ref's root, read after the ref, so a change set can start at
an older commit, compose to that commit's tree and merge three ways
against it. A base that does not exist is `not_found` and one of another
root `root_mismatch`; the engine does not check that the ref's head
descends from it, as revert does not of the commit it reverts to. A
primary line takes writes only from
merge. A release of a graph with a kind that names a `releasedTable` also
rewrites that kind's released rows of the root, in the release's
transaction ([Released rows](#released-rows)). Arrange (D137) writes through a change set as save does: it composes
the ref, asks the core's `arrange` which of one parent's children need a new
order key, writes each as the ref's own row, and moves the ref's version,
also when nothing moved. Each engine also offers the core's `order_keys`,
which reads no storage. EntityHistory (D138) lists the commits of a root's
primary line that changed one entity, newest first, each with the
operation of its patch of the entity (`ADD`, `UPDATE` or `DELETE`): the
engine reads the root's primary lines from the adapter (`PrimaryRefs`: its
refs with no parent that are not discarded, in the order they were
created), each line's commits as History does, at most the walk ceiling of
them, and the entity's patches among those commits (`EntityPatches`). Each
entry but a `DELETE`'s holds the entity's row as of its commit (#1038):
the row version the commit's patch pins, read from history by the commit's
own epoch and through every epoch step above it, which is the row the
commit's tree holds. A line's rows are one read for the commits no epoch
step stands above (`Images`), and one for the commits each step is the
first above (`RecordedImages`); one that would read no row is not made. An entry whose row version history no longer holds has no row,
and a commit of a newer epoch than the engine's is `schema_epoch`. It
reads no tree, takes no actor, and lists nothing for a root with no
primary line or an entity no commit of one changed. A root's release pointer names a tagged commit and is fenced by its
version (0 for the first release); a release writes no member rows. A
rebase merges the parent's head into a change set against its base, keeps
as rows only the entities that differ from the new base, moves the base
and commits after the previous head. A commit is snapshotted when it is
tagged, released, or `snapshotEvery` commits past the nearest snapshot on
its chain, counted from before the chain's first commit, and a
materialize reads the nearest snapshot's pins with the later commits'
patches over them. A sweep takes the graph's sweep lock or reports itself
skipped; then it discards idle change sets (when asked), deletes the
member rows of refs discarded longer ago than the grace, prunes history
past retention, and leaves discarded refs in the audit trail. Normal
commits write their own snapshots. For repairs after data loss or a
change in snapshot policy, request a pass with `backfillSnapshots` (Go
`BackfillSnapshots`, Rust and Python `backfill_snapshots`). This scans
commit history and writes any missing snapshots. Leave it disabled on
recurring sweeps to avoid reading all commits on every tick.

The Go engine is package `engine`,
over the interface in package `storage`; package `postgres` is its Postgres
adapter, which builds its statements from the descriptor and needs each
kind's `root`, and package `sqlite` its SQLite adapter (below). The
TypeScript engine, storage interface and Postgres adapter are
`typescript/src/engine.ts`, `storage.ts` and `postgres.ts`.
The TypeScript engine's operations are written once, as generators that
yield each storage call, and two drivers run them (D32): `Engine` awaits
each call over `Storage` and `Tx`, whose methods return promises, and
`SyncEngine` makes each call over `SyncStorage` and `SyncTx`, which have
the same methods returning their values, for a database whose driver
blocks, as SQLite's does under D16's engine. Either driver throws a failed
call's error back into the operation, so the operation handles it the same
way under both (a sweep's discard of a ref that moved, say). A `SyncEngine`
returns each operation's value, throws its error, and has no `runSweeper`;
`initSync` instantiates the core it runs on without awaiting. The
Rust engine is the crate in `rust-engine/`, over its `Storage` and `Tx`
traits, with its Postgres adapter in module `postgres` and the canonical
rules in module `canonical`. Its operations are `async`; `Engine::on` runs
them over a storage the caller lends, which may borrow a transaction the
caller holds, and `Engine::run_on` runs one synchronously, polling it once
(`ready`), over a storage whose futures are always ready, as the fixed
layout's inside a host's transaction are (below). That is the Rust
engine's counterpart of `SyncEngine`, which D58's engine runs Branches
with. The Python engine, storage protocol and
Postgres adapter are the modules `engine`, `storage` and `postgres` of
`python/superschematic_versiongraph`. Every Postgres adapter takes the
sweep lock under the same key, so sweepers in different languages exclude
each other. The TypeScript package also has a SQLite adapter,
`typescript/src/sqlite.ts`, which `SyncEngine` runs over (below), and
so do the Go module, in package `sqlite`, the Rust engine, in module
`sqlite`, and the Python package, in
`python/superschematic_versiongraph/sqlite.py`.

Every id an engine takes or returns is a UUID in its canonical form. Each
write takes an actor, and each write through a ref the ref's expected
version. An engine's errors have stable codes, shared by every language:

| Code | When |
|---|---|
| `not_found` | A ref or commit that does not exist, or a discarded ref. |
| `version_conflict` | A write through a ref at another version than the one given. |
| `name_taken` | A new ref whose root already has a live ref of that name. |
| `no_actor` | A write with no actor. |
| `ref_sealed` | A write through a sealed ref. |
| `nothing_to_commit` | A commit of a ref that composes to its last commit's tree (or its base's). |
| `walk_ceiling` | A commit walk past the engine's ceiling (default 4096). |
| `schema_epoch` | A commit from a newer schema epoch than the engine's, or one whose tree holds a row a commit of an older epoch pinned, with an epoch step between them, or one whose rows the epoch steps leave in another shape than their kind's ([Schema epochs](#schema-epochs)). |
| `entity_not_found` | A delete of an entity the ref does not hold, or an unset of an override it does not have. |
| `history_missing` | A row version a commit pins that history no longer holds. |
| `invalid_tree` | A commit whose tree `validate` finds wrong. |
| `root_mismatch` | Two refs, or a ref and a commit, of different roots. |
| `merge_into_itself` | A merge whose source is its target. |
| `primary_merge_only` | A save, arrange, commit, seal or revert on a primary line. |
| `not_tagged` | A release of a commit that is not tagged. |
| `no_parent` | A rebase of a primary line. |
| `import_forbidden` | A write that names a time on an engine with no import permission, or from a caller whose permissions do not cover it ([Write times](#write-times)). |
| `invalid_time` | A write's time that is not a date-time with an offset, is more than 2^53 - 1 microseconds from the Unix epoch, is after the engine's clock, or is before the time of the commit it follows or, for a merge, of its source's head ([Write times](#write-times)). |

An input the core refuses keeps the core's code (`unmatched_resolution`,
`invalid_arrangement`, `order_not_a_key`, `no_order_key`), and so do epoch
steps an engine is given that the core refuses (`invalid_transform`).

### Write times

A save, a commit and a merge may name the time they are written at
(#1043), so an import of history made in another system writes each row
and each commit at the time it happened, and nothing is backdated in SQL
afterwards. No other operation takes a time. A write that names none is
at the storage's clock, as every write was before.

An engine may be given an import permission, the permission a write that
names a time needs (`importPermission` in TypeScript's `EngineOptions`).
Save takes two optional values, and commit and merge take them beside
their message and tag (`at` and `permissions` in TypeScript's
`SaveOptions` and `CommitOptions`):

| Value | Meaning |
|---|---|
| the time (`at`) | The time the write is written at, as text: a date-time with an offset. Absent or empty, the write names no time. |
| the permissions (`permissions`) | The names of the permissions the caller holds. The engine reads them only when the write names a time. |

What is written at the time:

| Write | Takes the time |
|---|---|
| save | Every row the save writes: each upsert's row, and the row each delete writes to delete its entity on the ref. An unset writes no row. |
| commit | The commit, as its `created_at` (a commit's `createdAt`), and every row the commit writes onto its ref at an epoch boundary ([Schema epochs](#schema-epochs)). |
| merge | The commit on the target, every row the merge writes onto the target, and every row its commit writes there at an epoch boundary. |

A row written at a time takes it as its `updated_at`, and as its
`created_at` when the write creates the ref's row of the entity; an update
of the ref's existing row keeps its `created_at`, as without a time. A
kind without those columns keeps no time. Nothing else takes the time: a
ref's own `updated_at` and each history image's `recorded_at` are the
storage's clock, so retention counts from when an image was written.

The engine holds a write that names a time to these rules, in this order,
and refuses it at the first it breaks, before it writes anything:

1. **The permission.** An engine with no import permission refuses the
   write as `import_forbidden`, whatever permissions the write passes.
   Otherwise one of the write's permissions must cover the engine's import
   permission, or the write is `import_forbidden`. A granted permission
   covers a required one when they are equal, or when the required one is
   the granted one, a dot, and more: `recipes` and `recipes.import` cover
   `recipes.import`, and `recipesx`, `recipe`, `recipes.imp`,
   `recipes.import.steps` and the empty name do not. It is the rule the
   HTTP runtime holds a route's permissions to. A write with no
   permissions holds none.
2. **The form.** The time is read as the canonical `dateTime` rule reads a
   value ([Canonical rows](#canonical-rows)): RFC 3339 with an offset, `Z`
   or numeric. Anything else is `invalid_time`: text that is no date-time,
   a time without an offset, a date alone, a day that does not exist. The
   time is kept to the microsecond, the precision the adapters store:
   digits past it are dropped, not rounded. From here on the time is the
   canonical `dateTime` of that microsecond, which the adapter is handed
   and every read returns (`2002-03-04T07:06:07.123456+02:00` is
   `2002-03-04T05:06:07.123456Z`, and `10.1234569Z` is `10.123456Z`).
3. **The range.** A time more than 2^53 - 1 microseconds from the Unix
   epoch, before `1684-07-28T00:12:25.259009Z` or after
   `2255-06-05T23:47:34.740991Z`, is `invalid_time` on every backend: the
   SQLite layout keeps a time as microseconds that a JavaScript number
   holds exactly.
4. **The clock.** A time after the engine's clock, the host's current time
   to the microsecond, is `invalid_time`; a time equal to it is taken.
   Nothing is written in the future, so a later write at the clock's time
   is never before it.
5. **The commit it follows**, for a commit and a merge. A commit is never
   older than the commit it follows: a time before the time of the commit
   the new one is written on is `invalid_time`, and a time equal to it is
   taken. That commit is the ref's head, or the ref's base when the ref
   has no commit of its own; a ref with neither, as for a root's first
   commit, has none, and this rule does not hold the write. For a merge
   the ref is the target, and the time is also not before the time of the
   source's head, when the source has one.

Rules 1 to 4 read no storage. The engine checks them before the write's
transaction begins, after the write's actor: a write with no actor is
`no_actor` first. Rule 5 is checked in the transaction, once the write has
read its refs and before it reads a tree or writes: so after `not_found`,
`version_conflict`, `ref_sealed`, `primary_merge_only`, `root_mismatch`
and `merge_into_itself`, and before `nothing_to_commit`, `invalid_tree`
and a merge's conflicts. A refused write writes nothing and leaves its
ref's version where it was.

A write that names no time is untouched by all of this. Its permissions
are not read, an engine with no import permission runs it, it makes the
storage calls it made before, and its rows and its commit are at the
storage's clock. Its time is not compared with any commit's, so a commit
may follow it only at a time the clock has reached: a commit that names a
time before a parent written at the clock is refused by rule 5.

The storage adapter contract carries the time in two writes, and both
adapters, Postgres and SQLite, keep it:

| Write | The time | The adapter |
|---|---|---|
| the row write (`RowWrite`, taken by `upsertRow`) | Optional (`at`). | With a time, writes it where it wrote its clock: into the row's `updated_at`, and into its `created_at` when it inserts the ref's row of the entity. An update keeps the stored `created_at`. It records the write's history image at its clock. |
| the commit write (`NewCommit`, taken by `insertCommit`) | Optional (`createdAt`). | With a time, writes it as the commit's `created_at` and returns it as the commit's time. |

Each time is a canonical `dateTime` to the microsecond, which the engine
has checked. Without one, the adapter writes its clock with the
statements it ran before. The Postgres adapters pass the time as a
`timestamptz` parameter where the row's statement had `now()`, and name
`created_at` in the commit's insert, which otherwise takes the column's
default. The SQLite adapters write the canonical `dateTime` into the
member row's `data`, as they write their clock's, and the commit's
`created_at` as its microseconds; given a time that is no date-time with
an offset, or one outside 2^53 - 1 microseconds of the epoch, which no
engine hands them, they refuse the write.

The scenarios `import_times` and `import_no_permission` run each rule
through every engine on every backend.

### Schema epochs

A graph's schema epoch and its epoch steps
(`@versionGraph({ schemaEpoch, epochs })`) are the engine's:
every commit records it, and a read refuses a commit from a newer epoch.
The epoch rises when a version changes a member's content columns in a way
a row written before cannot be read as written: a rename, a retype, a value
that now means something else. The epoch steps (D17, D19, D32) are the
core's [`upgrade`](#upgrade) steps, which an engine is given beside its
epoch (`Options.Epochs` in Go, `epochs` in TypeScript and Python,
`Engine::with_epochs` in Rust) and checks through the core when it is
built: each step says how a row written before its epoch reads at it, and
none is above the engine's epoch. A generated facade gives its engine the
steps its schema declares (#1254), which the build holds to the same rules.

A tree's rows are history images, and history keeps each image as it was
written. A migration changes the live rows (a rename or retype by `ALTER
TABLE`, a value by an `UPDATE` the author writes), never the images, as the
migration plan's `history` hazard says. So a step describes what happened
to the rows' shape, the engine reads every image through it, and the live
rows are the migration's: the engine reads a ref's own rows as the current
epoch's, untransformed.

**Reading forward.** A tree is read at its commit's epoch: materialize
reads the images the commit pins and, when a step lies above the commit's
epoch, has the core's `upgrade` read them from the commit's epoch to the
engine's. The steps read each image as history recorded it
(`RecordedImages`), each column by the class of the column the steps above
the commit's epoch leave its value in, found when the engine is built by
following their renames from the last step to the first. So a column has one
canonical form for every step to name, whatever a later step renames it to
and whatever column has its old name since (#1254). The engine reads each
constant a step writes, a `fill`'s value and a `map`'s new ones, by the
class its column has at that step, and hands the core the steps so read: a
later step's `map` finds a decimal filled with the number `1.5` as `"1.5"`,
as it finds one an image holds. A column a step drops, and a value the class
it ends in refuses, is history's JSON, so on Postgres a step names an old
`uuid` by its hyphens and an old `numeric` as a number. The steps do not say
what class a column had before a retype, so the form an earlier step's `map`
finds is the class it has now: a `map` of a column that may be retyped lists
each value in both forms. What the steps leave is then read by the kind's
columns, and a row left with a column the kind lacks, or a value its class
refuses, is `schema_epoch`.
Compose, diff, merge, rebase, revert and release read every tree
through materialize, so the three trees of a merge, and the two of a diff,
are all at the engine's epoch whatever epochs their commits are from. A
commit's recorded `contentHash` is its tree's hash at its own epoch; once a
step lies between, materialize returns the hash of the tree as the engine's
epoch reads it.

**Writing at an epoch.** For a tree to read at its commit's epoch, every
row version the commit pins must have been written at that epoch, and a
commit pins the ref's own rows and rows its tree reads through from its
base or its last commit, which may be older. So a commit is an epoch
boundary when the ref's last commit (or its base, with none), or the
commit the ref's own rows were written since (its head, else its base, as
they were before the operation: a rebase's previous base), is from an
older epoch with a step between, or there is none and the graph has a
step. A boundary writes every live entity of the ref's tree again onto the
ref, as the engine's epoch reads it, so each has an image written at the
engine's epoch; its patches pin those rows, and it is snapshotted with them,
so no read of it or of a later commit walks past it to an older epoch.
When only the ref's base is from such an epoch, as for a change set
branched before the epoch rose whose first commit since was a boundary, a
commit writes onto the ref each row it pins that reads through from the
base (an entity whose own row was unset) before pinning it. A merge's
commit on the target and a rebase's on the change set follow the same
rules. A commit with nothing to commit writes nothing, and the next commit
that has something is the boundary. A boundary costs one write per entity
of the ref's tree, once per ref per epoch; a graph without steps never
writes one, and a root's first commit in a graph with steps is one,
since nothing bounds when its rows were written.

**What stays refused.** A commit from a newer epoch than the engine's is
`schema_epoch`, as before: reading back is not sound, since a step may drop
or fold values, an older binary does not know the steps declared after it,
and a commit written over a newer chain would pin rows of an older shape
under a newer tree. A tree whose rows were pinned by commits of different
epochs with a step between them is `schema_epoch` too: an engine without
the step wrote it past the epoch with no boundary (an epoch raised before
its step was declared), and no epoch reads all of its rows right. A row the
steps leave in another shape than its kind's is `schema_epoch`. A step
never renames, splits or merges a kind, or names a role column.

**Steps across engines.** The steps are one JSON document read by one
implementation, the core's, so the Go, TypeScript, Rust and Python engines
read a tree the same way. The `upgrade` vectors pin each transform, and
the scenario `schema_epochs` runs a step, a migration of the live rows, a
boundary, a base row written again, a merge into a primary line of an older
epoch and both refusals through every engine on every backend;
`schema_epochs_rename` reads rows of an older shape, with a column
renamed, one dropped and values of another class, and refuses a row its
steps leave in that shape; `schema_epochs_classes` reads commits of
three epochs, with columns mapped at one step and renamed at the next, a
column renamed from a name a column of another class has since, and
decimals `json` writes with an exponent; and `schema_epochs_constants` maps
at one step the constants the step before it writes in another form.

### Released rows

A kind whose descriptor names a `releasedTable` keeps the rows of each
root's released tree in that table (D139), so what is released can be
indexed, searched, joined and paged without walking commits. Release owns
the rows. In its transaction, before it moves the pointer, the engine reads
the commit the root's release names; after the move it diffs that commit's
tree against the new one's with the core's `diff` and hands each such kind
its part to the adapter's `WriteReleased` (`writeReleased`,
`write_released`): the rows of the entities added or changed, and the keys
of the ones deleted. An entity the release did not change keeps the row an
earlier release wrote, with that release's commit and sequence, which after
a rollback can be a later release than the pointer names. A root's
first release has no commit before it, so it writes the whole tree; a
release of the commit already released does too, after deleting the root's
rows, which rebuilds them when a kind gains a `releasedTable` after its
roots were released, or when the table was written by hand. A release that
is refused (a stale version, an untagged commit) writes nothing, and a
graph with no such kind reads and writes nothing more than before. Sweep
leaves the tables alone.

On Postgres the released table is a table of the schema, as the sql
generator writes it for `@graphMember({ released: true })`: the kind's
content columns under their names and with their types, the kind's `root`
column, which references the root and is deleted with it, its `key`
column, `commit_id`, `sequence`, and a row id of its own, with a unique
index on the root and the entity key. The adapter writes a release's rows
in one statement, each column from the canonical row as it writes a member
row's, and takes the content columns from the descriptor: the kind's
`columns` less its role columns and `excluded`.

On SQLite the fixed layout has no table per kind, so released rows live in
one more table, `released`, which is not among the layout's nine: a graph
needs it only when a kind names a `releasedTable`. The released layout
function (`sqliteReleasedLayout`, `ReleasedLayout`, `released_layout`)
returns its one statement, and `createTables` runs it for such a graph.

| Table | Columns | Keys and indexes |
|---|---|---|
| `released` | `graph`, `kind`, `root_id`, `entity_key`, `commit_id`, `sequence`, `data` | primary key `(graph, kind, root_id, entity_key)`; `commit_id` references a commit |

`data` is the canonical JSON object of the kind's content columns, a
column the row lacks as `null`. The adapter refuses a release's commit that
is another graph's or another root's, as it does the pointer's; on
Postgres the engine has checked the commit's root, and the table's foreign
keys hold the rest. A name function is asked to name `released` only by
the released layout function and by an adapter of a graph that keeps
released rows, so a host that names the layout's nine tables alone, as a
D16 behavior does, serves every other graph unchanged. The layout has no
root table, so nothing deletes a root's released rows with it: they stay
until a release rewrites them.

### SQLite

The SQLite adapter (D32, `@superschematic/versiongraph/sqlite`) holds every
graph in one fixed layout of tables, the same for every graph, rather than
in tables generated per graph, so a caller with fixed migrations, such as a
D16 behavior, can hold one. It implements `SyncStorage` and `SyncTx`, since
SQLite's drivers in bun and Node block, and only `SyncEngine` runs over it.
It reads from the descriptor only the kinds, their role columns (the root
among them), their columns' value classes and their `history`; the tables
the descriptor names are the Postgres adapter's.

The layout is nine `STRICT` tables, so a value of the wrong type is refused
rather than stored. A function the caller gives names each table and each
index from its local name below, and the default puts `graph_` before it.
Every row carries its graph's name (`graph`), an option of the adapter, so
one file holds several graphs, and every statement is scoped to it. An id
is `TEXT` holding a UUID in its canonical form; a version, a sequence and a
tombstone are `INTEGER`; the times of refs, commits, release pointers and
history images are `INTEGER` microseconds since the Unix epoch, which the
adapter returns as canonical date-times.

| Table | Columns | Keys and indexes |
|---|---|---|
| `ref` | `id`, `graph`, `root_id`, `parent_ref_id`, `base_commit_id`, `head_commit_id`, `name`, `sealed_at`, `created_at`, `created_by`, `updated_at`, `updated_by`, `deleted_at`, `deleted_by`, `_version` | `parent_ref_id` references a ref, `base_commit_id` and `head_commit_id` a commit; `ref_live_name`: unique `(graph, root_id, name)` among refs not deleted |
| `ref_history` | `history_id`, `graph`, `id`, `_version`, `operation`, `data`, `recorded_at` | `ref_history_version`: unique `(id, _version)` |
| `commit` | `id`, `graph`, `root_id`, `ref_id`, `parent_commit_id`, `message`, `schema_epoch`, `content_hash`, `sequence`, `created_at`, `created_by` | `ref_id` references a ref, `parent_commit_id` a commit; `commit_sequence`: unique `(graph, root_id, sequence)` |
| `patch` | `id`, `graph`, `commit_id`, `entity_kind`, `entity_key`, `entity_id`, `entity_version`, `operation` | `commit_id` references a commit; `patch_entity`: unique `(commit_id, entity_kind, entity_key)`; `patch_pin`: `(entity_id, entity_version)` |
| `snapshot_entry` | `id`, `graph`, `commit_id`, `entity_kind`, `entity_key`, `entity_id`, `entity_version` | `commit_id` references a commit; `snapshot_entry_entity`: unique `(commit_id, entity_kind, entity_key)`; `snapshot_entry_pin`: `(entity_id, entity_version)` |
| `release` | `id`, `graph`, `root_id`, `commit_id`, `created_at`, `created_by`, `updated_at`, `updated_by`, `_version` | `commit_id` references a commit; `release_root`: unique `(graph, root_id)` |
| `release_history` | as `ref_history` | `release_history_version`: unique `(id, _version)` |
| `member` | `id`, `graph`, `kind`, `entity_key`, `ref_id`, `root_id`, `tombstone`, `_version`, `data` | `ref_id` references a ref; `member_entity`: unique `(graph, kind, ref_id, entity_key)` |
| `member_history` | `history_id`, `graph`, `kind`, `id`, `_version`, `operation`, `data`, `recorded_at` | `member_history_version`: unique `(id, _version)`; `member_history_recorded`: `(graph, kind, recorded_at)` |

A member row holds its kind's role columns (id, entity key, ref, root,
tombstone, version) as columns and every other column the descriptor
declares as one canonical JSON object, `data`; read back, it is the
kind's canonical row, keyed by the descriptor's column names, with every
column the kind declares: one the stored row lacks, because the kind
gained it after the row was written, reads as `null`, as a Postgres row
reads a column added after it. An image reads as it was stored: one taken
before the kind gained a column lacks it, and the core reads it as `null`.
`RecordedImages` reads the stored JSON by the classes it is given, as the
Postgres adapter does, since a column may have another class than the one it
was stored by. Foreign keys
check every edge inside the layout, immediately: a ref is written before a
commit of it, and its head moves to a commit only once the commit is
written. There is no root table, so no key checks a root; the adapter
refuses a write whose ref or commit is another graph's, or another root's.
`sqliteLayout(name)` returns the statements that create the layout, one
statement each (`CREATE TABLE IF NOT EXISTS` or `CREATE [UNIQUE] INDEX IF
NOT EXISTS`) with no trigger and no transaction control, for a caller that
runs its own migrations, and `createTables` runs them.

The adapter writes history in the statements of the transaction that
changes a row, as the sql generator's triggers do on Postgres. `_version`
starts at 1 and every update sets it to the old version plus 1. An insert
or an update writes the row's image at its new version, with operation
`INSERT` or `UPDATE`; a delete writes the row's image at the old version
plus 1, with operation `DELETE` and the kind's `history.actor` column, when
it has one, set to the delete's actor. A member's image is its canonical
row less the kind's `history.exclude` columns, so it hashes as the live row
does. A ref's image and a release pointer's are JSON objects of their
columns, each id in its canonical form and each time a canonical
date-time; the release pointer's history is the release log.

A transaction reads its time once from a clock (the system clock, in
milliseconds, unless the caller gives one), and every write in it, history
images included, takes that time, as Postgres's `now()` does; a row write
and a commit write that name a time of their own
([Write times](#write-times)) keep it in the row's `created_at` and
`updated_at` and in the commit's `created_at`, and nowhere else. The adapter
generates every id Postgres takes from `gen_random_uuid()`: a version-4
UUID, in its canonical form, for each new ref, commit, release pointer,
patch, snapshot entry, row, history image and entity key a row lacks. It
canonicalizes each value it writes by its class with the canonical rules,
so what it stores reads back with no rules of its own. It writes a row's
ref, root, tombstone, actor and time itself and never its id or version;
a column the row lacks keeps its stored value on an update, and is `null`
on an insert, since the layout knows no column's default.

On a connection of its own, the adapter turns the connection's foreign
keys on when it is bound, begins each transaction with `BEGIN IMMEDIATE`,
which takes the file's write lock at once, and runs a transaction begun
inside another as a savepoint, at the outer one's time. With
`callerTransaction` it runs inside the transaction its caller holds and
issues no transaction control at all, as a D16 behavior's `sql` requires:
every statement it runs passes D16's checks for a behavior's SQL. Either
way one writer holds the file, so `lockRef` reads a ref as `readRef` does,
`nextSequence` reads the root's highest sequence plus 1, and `sweepLock`
reports true. A name already taken is `ref_live_name`'s
`SQLITE_CONSTRAINT_UNIQUE`. `prune` deletes a kind's images older than its
`history.retentionDays`, or the argument when it is not 0, keeping each
row's newest image and every image a patch or a snapshot pins, at most a
batch of them, oldest first; a kind without `retentionDays` prunes
nothing.

`createTables` and binding the adapter refuse a SQLite older than 3.37.0,
the first with `STRICT` tables, and one that cannot run `json_each` and
`json_extract`, which its reads take lists through (built in from 3.38.0,
and in 3.37 with JSON1); its statements need nothing later than that
(`RETURNING` came in 3.35.0). On a connection of its own the adapter reads
the version with `sqlite_version()`. In the caller's transaction it checks
the JSON functions only, since D16 refuses a behavior's statement that
names `sqlite_version`, and D16's engine, whose own tables are `STRICT`,
needs 3.37.0 already. A check that passes is kept, so it runs once: by
client on a connection of the adapter's own, and by layout (its tables'
names) in the caller's transaction, since a host such as `Branches` binds a
new adapter over a new client for each call. The second assumes one
SQLite library serves every connection that uses a layout name in the
process, as D16's engine does; another library without the JSON functions
under the same names would fail at its first `json_each` statement, with
SQLite's own error. A check that fails is not kept. Every language's SQLite
adapter refuses the same.

The adapter reaches SQLite through `SqliteClient`: `run`, `get` and `all`
with positional parameters for numbered placeholders (`?1`), returning
plain rows and `undefined` for no row, and an error carrying SQLite's
extended result code as a number in `code`, as D16's driver's do, plus
`exec`, which it calls only for transaction control and connection
settings. `nodeSqlite` and `bunSqlite` bind an open `node:sqlite`
`DatabaseSync` and an open `bun:sqlite` `Database`, using only the methods
they call, so no entry imports either module.

The Python package's SQLite adapter (`superschematic_versiongraph.sqlite`)
is this one, statement for statement (but that it writes patches, snapshot
entries and released rows 100 to a statement) and stored form for stored
form, so a file either writes the other reads; `python/README.md` has its use. Its
`Client` holds the transactions, as the Python Postgres adapter's does:
`sqlite_client` binds a `sqlite3.Connection` opened with
`isolation_level=None` (or `autocommit=True`), issues `BEGIN IMMEDIATE`
itself, and runs a transaction begun inside another, or inside one its
caller holds, as a savepoint; there is no mode without transaction control,
since no D16 engine runs in Python. It turns the connection's foreign keys
on, and refuses a SQLite older than 3.37.0, the first with `STRICT` tables,
or one without `json_each` and `json_extract`. Its system clock is
`time.time_ns()` in whole microseconds. Before Python 3.11 the sqlite3
module's errors carry no result code, so `is_unique_violation` reads a
taken name from SQLite's message ("UNIQUE constraint failed"). Its tests
hold it to the vectors below (`python/tests/test_sqlite_vectors.py`).

The Go adapter, package `sqlite`, ports the TypeScript one statement for
statement: the same layout under the same name function, the same stored
forms and the same rules, so a file one writes reads the same through the
other. It is a `storage.Storage` the Go engine runs over, and reaches
SQLite through `Client` and `Conn`, the shape of package `postgres`'s seam
with `?1` placeholders. `DB`, `DBConn` and `DBTx` bind a `database/sql`
pool, connection and transaction; the package imports no driver, so the
caller picks one (its tests use `modernc.org/sqlite`). Over a pool, each
transaction holds one connection for its whole length, so give the pool's
connections a busy timeout (`modernc.org/sqlite`, which sets none, takes
`?_pragma=busy_timeout(5000)` in the DSN), or a transaction that finds
the write lock held fails `SQLITE_BUSY` at once; open a file, since over a
pool `:memory:` gives each connection a database of its own; and nest a
transaction with the outer one's context, since one begun with a fresh
context takes another connection and, under `SetMaxOpenConns(1)`, waits
for one until its context ends. Over a pool or a
connection, each transaction turns the connection's foreign keys on and
begins with `BEGIN IMMEDIATE`, and one begun with the context another's
function was given is a savepoint on the same connection, at the outer
one's time. Inside a `database/sql` transaction the caller holds, each is
a savepoint, as `postgres.Pgx` runs inside a pgx transaction. `Storage`
refuses a connection whose foreign keys are off, a SQLite older than
3.37.0 (`MinVersion`), which `STRICT` needs, and one without the
statements' `json_each` and `json_extract`, built in from 3.38.0 and in
3.37 with JSON1. A name already taken is SQLite's extended result code
2067, which the adapter reads from the driver's error through its
`Code() int`, as `modernc.org/sqlite`'s has, or through
`Options.ResultCode` for a driver that carries it otherwise. A transaction
refuses a clock (`Options.Clock`, microseconds) outside ±(2^53 − 1), and a
read refuses a stored integer outside that range, a time, a version, a
sequence, a schema epoch or an entity version, since the TypeScript
adapter can read neither.

`testdata/sqlite` holds the vectors every language's SQLite adapter is
held to, so a file one adapter writes reads the same in another's; its
README gives each file's shape. `layout.json` is the layout's statements
under the default names, which `sqliteLayout()` returns exactly.
`typescript.sql` is a database the TypeScript adapter wrote, as plain SQL:
the layout's statements, then one `INSERT` per row, one statement per line.
It loads with foreign keys off, since a ref and its head commit name each
other, and every key holds once it has loaded. It holds two graphs of one
root, with every stored form: a primary line, change sets, a sealed one, a
discarded draft, tagged and untagged commits, patches of every operation,
snapshots, a release moved to a second tagged commit, rows of every kind
with a tasting of every value class, a tombstone, a DELETE image that
names the actor of the unset that removed its row, and a kind that gains a
content column partway, so its earlier rows read the column as `null`, its
earlier images lack it, and a commit recorded before the gain materializes
to the hash it recorded. `typescript.json` is
what that file reads back as through an adapter opened with each graph's
name: each ref's `readRef`, rows, `compose` and `history`, each commit's
`readCommit`, `materialize`, patches and snapshot, each root's `released`,
and every history image, with each row as its exact canonical text. A
script in the TypeScript tests writes the database, with the fixture's
descriptor, a fixed clock and ids from a seeded generator, so it writes the
same file each run; the TypeScript tests check that the file reads as
`typescript.json` through both bindings, that one graph reads none of
another's, and that the script still writes both files, and
`UPDATE_SQLITE_VECTORS=1` rewrites them.
The Go adapter's tests check them too: its layout is `layout.json`, and
`typescript.sql` reads through it and the Go engine as `typescript.json`,
with nothing of one graph read through another's adapter.

The Rust engine's adapter is module `sqlite` of `rust-engine/`, the same
layout, statements and stored forms over the `Storage` and `Tx` traits. It
reaches SQLite through `sqlite::Client`, a two-trait seam as its Postgres
one is, whose errors carry the extended result code; `sqlite::Rusqlite`
binds one rusqlite connection, with the SQLite rusqlite bundles, behind the
crate's `rusqlite` feature. It begins with `BEGIN IMMEDIATE` on a connection
in autocommit mode and with a savepoint inside a transaction the caller
holds on it, and reads its clock, in microseconds, once per transaction it
begins. It refuses a SQLite older than 3.37.0, and one whose `json_each`
and `json_extract` fail a probe, and a time outside 2^53 - 1 microseconds
either side of the epoch, from its clock or read back, as the TypeScript
adapter does. Its tests hold it to the vectors: its layout's statements
are `layout.json`'s; `typescript.sql` reads back through it and the Rust
engine as `typescript.json`, with nothing of one graph read through
another's; and the script that wrote `typescript.sql`, run through it with
the same clock and seeded ids, writes `typescript.sql` byte for byte.

The Rust adapter is module `fixed`'s layout on SQLite (`sqlite::Adapter`
is `fixed::FixedLayout`), and the layout runs on Postgres too
(`Dialect::Postgres`, D58): the same nine tables and stored forms, with
no trigger, which a D16 behavior may not create, so D58's Branches keeps
its graphs in its own tables on either database. Its Postgres statements
are SQLite's but where the two word them differently: `BIGINT` and
`TEXT COLLATE "C"` (bytes compare as SQLite's do) without `STRICT`, and
the ref's keys to its commits added after the commit table; lists read
with `jsonb_array_elements` where SQLite uses `json_each` and
`json_extract`; a snapshot or tag flag as `CASE WHEN ... THEN 1 ELSE 0
END`; a cast to `BIGINT` for a parameter Postgres would type `integer`;
a taken name as an insert that does nothing on the conflict, since an
error aborts a Postgres transaction; a prune with no batch as a null
`LIMIT`; and no version check or foreign keys pragma. Every parameter
there is `TEXT` or `BIGINT` and every column read text or an integer. As
on SQLite, the layout has one writer per graph, which on Postgres its
caller keeps. A host that holds a synchronous transaction implements
`fixed::HostTx` over it (statements with `?` placeholders, rows of SQL
values, and around each operation nothing by default, as
`callerTransaction`, or a savepoint), and `fixed::HostClient` makes it
the layout's client, whose futures are ready at once. The Rust tests run
every scenario through it inside a host's transaction, on SQLite over
plain rusqlite and on Postgres over the synchronous `postgres` crate, with
`Engine::run_on` and no executor.

## Scenarios

`testdata/scenarios` holds one scenario per file, named by its `name`:
`{"name", "description", "roots", "importPermission"?, "columns"?,
"steps": [step, ...]}`. A runner runs on
one backend. The backends a scenario may name are `postgres` and `sqlite`;
every runner runs on `postgres`, and every runner on `sqlite` too. A
backend names a layout: `postgres` the sql generator's tables, and
`sqlite` the SQLite adapter's fixed layout, which the Rust runner also
runs every scenario on inside a host's transaction, on SQLite and on
Postgres, each as `sqlite`; on Postgres it runs an sql step's `sqlite`
statement with its placeholders numbered `$1`, a member SQLite reads with
`json_extract(data, '$.name')` as `CAST(data AS JSONB) ->> 'name'`, and a
truth it writes with `CASE a = b WHEN 1 THEN 'true' WHEN 0 THEN 'false'
END` as the boolean cast to text.
On Postgres a runner applies `testdata/fixture/create.sql` to an empty
schema and builds its engine and Postgres adapter from
`testdata/fixture/recipe.json`; on SQLite the TypeScript, Rust and Python
runners create the SQLite adapter's layout, under its default names, in an
in-memory database and build their engine (TypeScript's `SyncEngine`) and
the SQLite adapter, graph `recipe`, from the same descriptor, and the Go
runner creates it in a file of its own and runs each scenario twice, once
on the adapter's own transactions over a `database/sql` pool and once
inside transactions it holds, under another name function. Either way the
engine runs at schema epoch 1 and snapshot interval 3, the fixture graph's;
the runner seeds the scenario's roots and runs each step in order. It reads
the whole scenario before the first step, and refuses one with an unknown
member or one that breaks a rule below.

`roots` lists the roots the scenario uses, in order: at least one, each a
name and named once (`["Bread", "Soup"]`). Before the first step a runner
seeds them as its backend needs. On Postgres it inserts, in one statement,
a `recipe` row per root whose `id` is the root, whose `title` is the root's
name and whose `created_by` is `Cook`, so `recipe_ref.root_id`'s foreign
key finds it; a root the scenario does not list has no row. On SQLite it
seeds nothing, since the layout has no root table.

`importPermission` is the import permission of every engine the runner
builds for the scenario ([Write times](#write-times)), the one a step's
`walkCeiling`, `schemaEpoch`, `epochs` or `snapshotEvery` runs it on
included: a non-empty name. A scenario without the member, or with it
`null`, runs on engines with no import permission, as every scenario did
before the member existed. The engines read the host's clock.

`columns` are columns the scenario's graph declares beside the fixture's,
by kind, each with its value class (`{"tasting": {"weight": "decimal"}}`): a
runner adds them to the descriptor it builds the adapter and every engine
from, and refuses a kind the fixture lacks. The fixture's DDL has no such
column, so on Postgres the scenario adds each to its table with an `sql`
step before any write.

A step is `{"op", ...arguments, "expect"?}`. `as` names the ref or commit a
step returns, and later steps name it: `ref`, `from`, `source` and `target`
name refs (`from` names commits for `diff`), and `commit`, `toCommit` and
`to` name commits. `id:<uuid>` names an id no step returned. A write's
`actor` is `"Cook"` unless the step gives one (`""` is none), and its
`version` is the named ref's version as the last step that returned the
ref left it, unless the step gives one; a `release` step's is the root's
pointer's version as the last release left it, 0 before any. `walkCeiling`,
`schemaEpoch`, `epochs` and `snapshotEvery` run the step on an engine with
that ceiling, epoch, epoch steps (the core's `upgrade` steps) or interval;
the others keep the fixture's. Entity keys, roots and
actors are UUIDs written in their canonical form, which reads as a word
(`"Mix"`, `"Bread"`).

A `save`, a `commit` and a `merge` step may name the time the write is
written at (`at`, text, passed to the engine as written) and the
permissions its caller holds (`permissions`, a list of text, which may be
empty). The runner passes each only when the step has it: a step without
`at` names no time, and one without `permissions` holds none. A `null`
member is an absent one. A runner refuses an `at` that is not text and
`permissions` that are not a list of text. The scenarios' times are fixed
instants long past, so the clock rule refuses only the ones written far in
the future.

A step may list the backends that run it (`backends`): a non-empty list of
known backends, each named once. A runner skips a step whose list leaves
out its own backend; a step without the member, or with it `null`, runs on
every backend. The sweep scenario's `holdSweepLock`, `releaseSweepLock` and
the sweep between them that expects to be skipped run on `postgres` only,
since under SQLite's one writer no transaction can hold the lock while a
sweep runs.

| `op` | Arguments | Runs |
|---|---|---|
| `createPrimary` | `root`, `name` | CreatePrimary |
| `branch` | `from`, `name`, `base` (a commit; absent for the head of `from`) | Branch |
| `save` | `ref`, `edits`: `{"<kind>": {"upsert": [row], "delete": [key], "unset": [key]}}`, `at`, `permissions` | Save |
| `arrange` | `ref`, `kind`, `parent` (an entity key; absent for the rows with no parent), `keys` (entity keys, in the order wanted) | Arrange |
| `commit` | `ref`, `message`, `tag`, `at`, `permissions` | Commit |
| `seal` | `ref` | Seal |
| `merge` | `source`, `target`, `resolutions` (the core's), `message`, `tag`, `at`, `permissions` | Merge |
| `rebase` | `ref`, `resolutions` | Rebase |
| `revert` | `ref`, `toCommit` | Revert |
| `release` | `root`, `commit` | Release |
| `released` | `root` | Released |
| `sweep` | `sweep`: `{discardGraceSeconds, abandonAfterSeconds, pruneBatch, backfillSnapshots}`, each optional | Sweep |
| `holdSweepLock`, `releaseSweepLock` | | Take the graph's sweep lock in a transaction of another connection, and end it |
| `materialize` | `commit` | Materialize |
| `compose` | `ref` | Compose |
| `diff` | `from`, `to` | Diff |
| `history` | `ref` | History |
| `entityHistory` | `root`, `kind`, `key` (an entity key) | EntityHistory |
| `discard` | `ref` | Discard |
| `rows` | `ref`, `kind` | The adapter's rows of the ref, by entity key |
| `patches` | `commit` | The adapter's patches of the commit, by kind and entity key |
| `snapshot` | `commit` | The adapter's snapshot entries of the commit, by kind and entity key |
| `sql` | `statement`: `{"<backend>": "<statement>"}`, `args`: `[{"uuid"} or {"ref"} or {"commit"}]`, each as hyphenated text on Postgres and in its canonical form on SQLite | The runner's backend's statement on the scenario's database; with `rows` expected, a query whose rows the step returns. The released scenario reads the fixture's `part_released` so, and `graph_released` on SQLite |

An `sql` step's `statement` is an object of one statement per backend,
`{"postgres": "...", "sqlite": "..."}`; a `null` statement is none. On any
step that has one, a runner refuses a plain string, a statement for a
backend it does not know, and a statement that is not text (`null`
included). It refuses an `sql` step it runs that has no statement for its
backend, so no step is skipped silently; a step it skips needs none. Every
`sql` step gives both, but one that lists its backends: the enqueue
scenario's read the queues the fixture's graph enqueues its commits and its
releases on (D138), by triggers the sql generator writes, which the fixed
layout does not have. A `postgres` statement numbers its placeholders `$1`
and takes UUIDs hyphenated; a `sqlite` statement is written against the
SQLite adapter's layout under its default names (`graph_ref`,
`graph_member_history`), numbers its placeholders `?1` and takes UUIDs in
their canonical form, as the layout stores them.

`expect` holds what the step must return; a step without `error` must
succeed.

| Member | Checks |
|---|---|
| `error` | The step fails with this code. |
| `ref` | The returned ref: `version`, `name`, `sealed`, and `parent`, `base` and `head` by name (`null` for none). |
| `commit` | The commit written, `null` for none: `ref`, `parent` by name, `message`, `sequence` (`null` untagged), `schemaEpoch`, `createdAt` (the commit's time, as its canonical `dateTime`, compared as text), `contentHash` or `contentHashOf` (the hash a named commit recorded). |
| `saved`, `tree` | Save's or Arrange's rows, or a read's tree: every kind with rows, each kind's rows in order, and each row's listed columns (a listed `null` also matches an absent column). A row's `created_at` and `updated_at` are columns like any other, each a canonical `dateTime`. |
| `contentHash`, `contentHashOf` | A read's content hash. |
| `findings`, `conflicts`, `changes` | Compose's findings, a merge's conflicts, a diff's changes: in order, each with its listed members, a listed member compared whole (a conflict's `columns`, say). A merge left conflicts only when the step lists them. |
| `commits` | History's commits, by name, newest first. |
| `entityHistory` | EntityHistory's entries, in order and exactly: each `{"commit", "operation", "row"?}`, the commit by name. A listed `row` is compared with the entry's by its listed columns, as a tree's row is, and a `null` one says the entry has none; an entry that lists none is not checked for one. |
| `rows`, `patches`, `snapshot` | The listed rows, patches or snapshot entries, in order, each with its listed members; a patch is `{kind, entityKey, operation, entityVersion}` and a snapshot entry `{kind, entityKey, entityVersion}`. An `sql` step's rows are the statement's, in the order it returns them, each an object of its columns read as text, so the statement casts what it selects (a history image's actor, say, mapped to a name with `CASE`); on SQLite, where a column keeps its type, a column that is not text or `NULL` is refused. |
| `release` | The release pointer a release or released step returns: `commit` by name and `version`. |
| `report` | A sweep's report, with its listed members: `skipped`, `abandoned`, `collectedRefs`, `collectedRows` and `pruned` (by kind, nonzero counts only) and `snapshots`. |

## C ABI

The native library and the wasm module export the same functions:

```c
int32_t vg_compose(const uint8_t *in_ptr, size_t in_len, uint8_t **out_ptr, size_t *out_len);
int32_t vg_merge(...);   /* same signature */
int32_t vg_diff(...);
int32_t vg_content_hash(...);
int32_t vg_validate(...);
int32_t vg_order_keys(...);
int32_t vg_arrange(...);
int32_t vg_upgrade(...);
void vg_free(uint8_t *ptr, size_t len);
/* wasm32 only */
uint8_t *vg_alloc(size_t len);
void vg_dealloc(uint8_t *ptr, size_t len);
```

An operation reads `in_len` bytes of JSON at `in_ptr` and writes its output
document's pointer and length through `out_ptr` and `out_len`. It returns 0
with the operation's output, 1 with an error document, or 2 when an out
pointer is null, writing nothing. Release each output with `vg_free`. A wasm
host allocates its input and the two out slots with `vg_alloc` and releases
them with `vg_dealloc`. `go/include/versiongraph.h` is the header. The
Python binding and the Rust engine do not go through it: they call the
crate's Rust API, and the binding returns the same documents. The exports
are the crate's default `ffi` feature; the Rust engine depends on the core
without it, so an archive that links the Rust engine (the behavior
engine's, D58) leaves `vg_*` to `libsuperschematic_versiongraph.a`, and a
Go binary that links both defines each once.

## Build and test

```
make versiongraph            # static archive for Go with cgo
make versiongraph-wasm       # WebAssembly module for Go with CGO_ENABLED=0
make rust                    # fmt, clippy (native and wasm32) and cargo test, then cargo test again with serde_json's preserve_order
make ts                      # among the TypeScript packages: the wasm build, the package, every vector through it
make python                  # among the Python packages: the binding's unit tests, the PyO3 extension, every vector through the package
cd runtime/versiongraph/go && go test ./...
SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL=postgres://... go test ./canonical  # the canonical vectors against Postgres
UPDATE_VECTORS=1 cargo test  # in rust/: rewrite every vector's expect; review the diff
UPDATE_SQLITE_VECTORS=1 bun test test/sqlite-vectors.test.ts  # in typescript/, after bun run build: rewrite testdata/sqlite; review the diff
make versiongraph-scenarios  # every scenario through the Go engine and the SQLite adapter, with the adapter's tests and the SQLite vectors, then through the Postgres adapter
make versiongraph-scenarios-ts  # every scenario through SyncEngine and the SQLite adapter, and the SQLite vectors, then through the TypeScript engine and its Postgres adapter, each operation replayed through SyncEngine; a gained column end to end on each backend
make versiongraph-scenarios-rust  # every scenario through the Rust engine and its SQLite adapter, also inside a host's transaction, with the adapter's tests and the SQLite vectors; then every scenario and canonical vector through its Postgres adapter, and every scenario on the fixed layout on Postgres inside a host's transaction
make versiongraph-scenarios-python  # every scenario through the Python engine and its SQLite adapter, and the SQLite vectors, then every scenario and canonical vector through its Postgres adapter
```

The scenarios, the adapter's tests and the canonical vectors' Postgres
check run against the Postgres that
`SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL` names, each in a schema of
its own, and skip without it. The sweep lock is an advisory lock, and
Postgres keys an advisory lock to the database, not to a schema, so the Go
and Rust tests that hold or take it while other tests run beside them
(`go test` runs packages side by side, and a Rust test binary runs its
tests side by side) each create a database of their own and drop it after;
the variable's role must be able to create databases.
`make versiongraph-scenarios`, `make versiongraph-scenarios-ts`,
`make versiongraph-scenarios-rust` and `make versiongraph-scenarios-python`
fail without it. The scenarios on SQLite, the SQLite adapters' tests and
the SQLite vectors need no server and run with or without it, and
`make versiongraph-scenarios`, `make versiongraph-scenarios-ts`,
`make versiongraph-scenarios-rust` and
`make versiongraph-scenarios-python` run them before they check for the
variable. The fixture is the
compiler's output for `fixture-version-graph-db`, and a compiler test
(`go test ./internal/generator -run TestVersionGraphScenarioFixtureIsCurrent`)
fails when the checked-in copy is stale; `-update` rewrites it.

superscalar turns on `serde_json`'s `preserve_order` feature, and Cargo
unifies it into every crate of a build that uses superscalar, so the core
and the Rust engine never rely on a `serde_json` map's order: the content
hash and the canonical rules sort object keys themselves. `make rust` runs
both crates' tests a second time with the feature on, the Rust engine's
with its `rusqlite` feature on both times.

With cgo, the Go binding links `libsuperschematic_versiongraph.a` from
`go/lib/<goos>_<goarch>`, which `make versiongraph` stages; the Makefile
also puts that directory in `CGO_LDFLAGS`, as it does superscalar's. A
consumer outside this checkout sets `-L<dir>` in `CGO_LDFLAGS` the same way.

### Go without cgo

Build from the repository root. Use the Rust toolchain in `tools.env`.
The WebAssembly build uses the core's Cargo.lock and the same ABI as the
native build. The package API, engine and storage adapters are unchanged.

```sh
rustup target add wasm32-unknown-unknown --toolchain "$(sed -n 's/^RUST_VERSION=//p' tools.env)"
make versiongraph-wasm
cd runtime/versiongraph/go
CGO_ENABLED=0 go test -count=1 ./...
CGO_ENABLED=1 go test -race -tags versiongraph_wasm -run '^TestWasm' .
```

Without Cargo, the build fetches the same verified module as the TypeScript
package. Use `scripts/versiongraph-wasm.sh --prebuilt` to request that module
explicitly. Both paths stage `go/lib/superschematic_versiongraph.wasm`.
Go embeds those bytes at build time. Run the target again when the Rust
core changes. For a separate Go module, point its `replace` directive at the
built `runtime/versiongraph/go` checkout. The module zip omits build products.

The first operation compiles the embedded core with wazero. Concurrent calls
share that code and borrow independent instances, up to the smaller of
`GOMAXPROCS` and four. Each instance can grow to 256 MiB of linear memory.
An operation that exceeds this limit returns an error. The binding discards
instances after a trap or when their memory grows beyond 16 MiB.
