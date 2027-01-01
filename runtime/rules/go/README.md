# The behaviors' core (Go)

`github.com/parable-work/superschematic/runtime/rules/go` is the pure core
of the behaviors (D103, #587) for Go, and the one adapter
every Go caller runs it through. Package `rules` binds
`libsuperschematic_rules.a`, the native build of
`runtime/engine/rust/rules-wasm` (`superschematic-rules` with every behavior
ported onto it), through cgo, over the same JSON C ABI the wasm32 module
`@superschematic/rules` loads. `runtime/engine/rust/rules/README.md` is the
contract's prose; `contract.go` mirrors its JSON as
`runtime/rules/typescript/src/contract.ts` does.

```
binding.go           RunJSON, DeclarationsJSON, CheckJSON over the C ABI; Core, Native, Error, Declaration
document.go          the converter of a RichText document (#1348): DocumentFromMarkdown, DocumentToMarkdown
contract.go          the core's JSON: TypeSpec, Command, Preconditions, Action, Answers, Step, Outcome, ChangeSet, RowWrite
layout.go            the layout document internal/generator/behaviorlayout writes: Layout, ParseLayout, MustParseLayout
store.go             Store, the caller's transaction: Dialect, LockMode, Statement
adapter.go           Host, Execute, RunOperation, RunTableOperation, RunCreate, RunUpdate, RunDelete, RunRestore, PrepareCreate, ReadRow
walks.go             the walks above and below a row (#1360): one recursive query each, and the check of one made under a lock
held.go              the writes held to a version (#1360): deletes, restores and purges of one kind grouped into statements of at most 98 bound values
subtables.go         a use's sub-table rows: the subRows read, the change set's writes, ReadSubRows
condition.go         a subRows read's condition (#588) as SQL clauses over a sub-table's columns
deadlines.go         a table's deadline queue: arms and clears, the spend, RunDeadline, Deadline, Claim, ReadDeadlines
changes.go           a table's change queue: RunChange, Change, ChangeRun, the trigger's images converted, the linked and holding reads, a gone row's deletes
events.go            a table's event queue (D104): a change set's events written, SpendEvent, EventRun, ReadQueuedEvents, QueuedEvent
rows.go              the read across a table (D104): one page of a type's live rows, each own field equal names held to its value, and each row's rows of the sub-tables it names; the neighbor read (#1316): the one row next before or after a value in a use's string field's order
formulas.go          a host with an evaluator of formulas' sources (#1314): FormulaRunner, FormulaSettling, SettleFormulasWith, the settle of the rows a unit left stale
convert.go           core JSON to column values and back, the UUID base62 codec (D79), TimeOfMillis
refusal.go           Refusal, Code, AsRefusal, IsNotFound, Internal, BusyRefusal
postgres/            package postgres: a Store over a pgx transaction, and NewTenantStore (#923)
sqlite/              package sqlite: a Store over a database/sql transaction, any driver, and NewTenantStore (#923)
include/             superschematic_rules.h, the C ABI's header
internal/rulestest/  the tests' databases: a SQLite file, a Postgres schema, @optimistic's triggers
```

The root package imports the standard library alone; `postgres` imports
pgx, and `sqlite` `database/sql` (the tests use `modernc.org/sqlite`).

## The archive

The package links `lib/<goos>_<goarch>/libsuperschematic_rules.a`, which
`make rules-archive` (`scripts/rules-archive.sh`) builds with the toolchain
`tools.env` names and stages there, beside a stamp of its digest
(`archive_stamp_<goos>_<goarch>.go`, gitignored) that puts the archive's
content into the package's build ID. The cgo flags name that directory, so
inside this checkout, and in a generated module that replaces this one
with the checkout's path, nothing more is needed. Outside it, put the
directory in `CGO_LDFLAGS`:

```
CGO_LDFLAGS="$(scripts/rules-archive.sh --print)" go test ./...
```

A Go server links it beside superscalar's and the version graph's
archives; `scripts/link-check.sh` proves the three link into one binary,
each defining its own C functions alone. No prebuilt archive
is published yet (D82), so the build needs cargo.

## The core

`Native()` is the archive's core, with every behavior ported so far. The
archive builds it once per process, the first time any operation runs,
and every goroutine shares it: each call is a cgo call that copies its
input in place and its output out, releasing the core's buffer with
`rules_free`, so it is safe for concurrent use. `Core` is an interface
(`Run`, `Declarations`, `Check`) so a test can script one. An input the
core cannot read is an `*Error` (`invalid_json`, `invalid_input`); a
command it refuses is a step, `Step.Done.Refused`, never an error.

`DocumentFromMarkdown(markdown, schema)` reads Markdown to the JSON of a
`RichText` document (#1348) and never fails on a text.
`DocumentToMarkdown(document, schema, options)` writes one as the
`Collaborative` behavior's text form has it, with each block's id when
`options.IDs` is set, and its `*Error` (`invalid_input`) names the problems
of a value that is no document. `schema` is the field's JSON Schema
(`types.PageBodyRichText.Schema()`), for the field's own blocks and
references; nil knows the standard blocks alone.

## The adapter

`Execute` runs one command inside the caller's transaction, the host loop
of the core's README ("The host loop", "The adapter"), and holds no
behavior's name: the layout maps the core's logical names onto tables and
columns. A `Host` is per transaction: its `Core` (nil is `Native()`), its
`Layout`, its `Store`, and the clock and request ids the wrappers build
commands with.

- It checks each type of the layout once per core, the first time a
  command runs on that core over it (`Core.Check`), as `rules.ts` keeps
  the check per core and layout; a type whose spec the core refuses
  refuses every command on it with that refusal.
- It gives a command a request id, kept for every run, and a create with
  no id a key: a UUID's base62 for a UUID key, a UUID's text for a string
  key, and `invalid_argument` for any other.
- It refuses a create or update whose own fields name an owned field by
  its IR name (`invalid_instance`, rule `owned`), and leaves the anchor
  field to the core, which refuses it in its own words.
- It answers a `row` read with `ReadRow` (a soft-deletable table's live
  rows alone, each column converted to the core's JSON, a NULL absent, the
  layout's `audit` fields, `createdBy` (D104), among the row's own fields,
  each converted as an own column is, which no write sets),
  `hasRows` from the table, `spec` from the layout, and `subRows` from the
  use's sub-table in the layout (`Use.Tables`), in key order, with a
  clause for each test of the read's condition that maps onto a column
  (#588, `condition.go`; the core applies the rest), one page of it
  (#1360) by `ORDER BY` the key's code points, either way round, past
  `After`, with a `LIMIT` when every test of the condition maps and with no
  column `Without` names, and `count` (#587)
  as `SELECT COUNT(*)` with the same clauses, a test that does not map
  refused as `internal`, each
  recording the locks held when it was made; it takes each lock once. It
  answers a `linked` read with one page of a type's rows whose own field
  holds a key, in key order, live rows alone, `LIMIT limit + 1` for
  `more`, a type the layout lacks answering none and a field that is no
  own field of it refused as `internal`. It answers a `holding` read
  (D104) as a linked read, with one page of a type's rows whose use's
  owned field holds a value, by the layout's column of the use's field,
  the value bound as a command's value of it is, a use or field the
  layout lacks refused as `internal`. It answers a `rows` read (D104) as a
  linked read, with one page of a type's live rows each own field `equal`
  names holding its value, bound as a command's own value of the field is,
  `IS NULL` for a null, a UUID field's value that is no UUID matching no
  row, each row with its rows of each sub-table `tables` names, read by one
  query per sub-table per page, an empty list for a row that has none. It
  answers a `rowsAsCaller` read (#1260, Pool's pick) as that read with
  `Host.RowsFilter`'s conditions in its `WHERE`, before the `LIMIT`, or
  `Host.ReadFilter`'s when it has none. It
  answers a `neighbor` read (#1316) as a linked read of one row or none:
  the live row whose use's string field holds the nearest value before or
  after a value, by the column's bytes, among the rows `equal` keeps and no
  key of `except`, in one read on that column's index; a field that is no
  string column is `internal`. On
  SQLite (fenced locks) the unit checks each read made under a lock before
  it writes (#893): a row still at the version read or still absent, a
  page of a `linked`, `holding`, `rows` or `rowsAsCaller` read still the
  rows it was, each
  at its version, with none inserted before its end, a `neighbor` read
  still the row it found at its version, or none (#1360), a `count` read
  still the number counted, and a `subRows` read
  held to its row's version, or, for a use that writes beside its rows
  (Comments'), to the exact sub-table rows and values read, a page of one
  over the rows of the page alone (#1360). A page of a
  table with no version column (D152) is refused as `internal`, and so is
  a `subRows` read under a lock whose row the run did not read under it.
- It answers a `row` read with `Deleted`, and the `above` and `below` walks,
  from soft-deleted rows as well as live ones (#1360), a walk in one
  recursive query that ends on a cycle, and checks a walk made under a lock
  on SQLite by walking again in the unit. A read with `AsCaller` and `Write`
  goes by `Host.WriteFilter`; a host with a `ReadFilter` and no
  `WriteFilter` refuses it as `internal`.
- It hands the core a command's `Preconditions` (D16, D104), each use's
  entry by its use id (`{"Lease": {"token": 3}}`), as the command presents
  them, or as `ExecuteOptions.Preconditions` gives them to a command that
  presents none; the core checks them before it reads the row of an
  update, a delete, a restore or an operation, and refuses any other command that
  presents one. Nothing of the adapter's reads an entry.
- It applies a change set as one unit (`Store.Apply`): a create's insert
  after a check that the table holds no row of the key (`conflict`), an
  update's set and `_version = _version + 1`, a delete, each held to its
  key, the version the change set expects and, for a soft-deletable
  table, the row's being live; and a restore and a purge (#1360), each held
  to its key, its version and the row's being soft-deleted. Every row of the
  command's type a delete takes is stamped with `SoftDelete`'s columns,
  not the command's own alone. A unit that finds a row moved applies
  nothing, and the command runs again from fresh state, `MaxAttempts` (8)
  times, before it is refused as `busy`. After the row writes come a
  deadline command's spend of its arming or a change command's of its
  claimed message (deleted after the row writes), the sub-table rows (an insert
  `ON CONFLICT (row, key) DO NOTHING`, an update and a delete, each held to
  one row), the events, for a row the change set deletes or purges every
  message of the row and, on a hard delete and a purge, its sub-table rows,
  and last the deadline changes, messages of the layout's
  `Table.Deadlines` (an arm deletes the key's messages, a dead one among
  them, and inserts one due at its time; a clear deletes them), so the
  purge a soft delete arms on its row stays; a deleted row's sub-table
  writes, and the deadline changes of a row no longer there, are skipped. A row a change command found gone (`RowGone`) is
  applied in the row writes' place with two `NOT EXISTS` deletes: its
  deadline messages unless a live row of the key exists (those `Keeps` names
  unless any row of it does), and its sub-table
  rows unless any row of the key does. A run still asking after
  `MaxRounds` (256) is `internal`, as are a kind of read, step, outcome or
  write the adapter does not know, and a type the layout lacks. A change
  set's events (`Cx::emit`, D104) are written to their row's table's event
  queue (the layout's `Events`) in the unit, after the sub-table rows and
  before the deadline changes, each with the command's time, and kept when
  the row is deleted; one of a row whose table keeps no event queue is
  `internal`, nothing applied.

Every refusal, the core's or the adapter's, is a `*Refusal` (`Code`,
`Status`, `Class`, `Message`, `Details`), in TypeScript's adapter's words
(`runtime/http/typescript/src/rules.ts`), which `errors.As`, `AsRefusal`
and `IsNotFound` read through any wrap; a failure of the database is the
driver's error, wrapped, but one a store wraps as `ErrBusy` (SQLite's
`SQLITE_BUSY`), which is refused as `busy`.

The wrappers build the command: `RunOperation` returns an operation's
result, `RunCreate` the key, `RunUpdate`, `RunDelete` and `RunRestore`
nothing. `RunRestore` brings a soft-deleted row back with a patch of its own
fields (#1360).
`RunTableOperation` returns the result of an operation of a table as a
whole (D104), a command without a row, which names no key and presents no
preconditions; each row its calls write is held to its version, and one
that writes no row applies nothing.
`ExecuteOptions.OwnColumns` binds a repository's encoding of the command's
own row's own columns in place of the change set's (audit stamps among
them), `SoftDelete` the columns a delete stamps in place of deleting,
`RestoreClears` the columns a restore clears beside the soft-delete column
(a repository's `deleted_by`), and
`Preconditions` the caller's preconditions, which a generated repository
takes from `orm.WithPreconditions` for every command it runs through the
core (`PrepareCreate` presents them too, for the core to refuse).
`PrepareCreate` runs a create to its change set and applies nothing,
returning the owned fields an upsert's insert binds. `ReadSubRows` reads a
use's sub-table rows of a row, and `ReadDeadlines` its armed deadlines (a
transcript's `expect`, a test's).

## Deadlines

`RunDeadline(ctx, host, type, Deadline, caller, *Claim, *ExecuteOptions)`
runs a due deadline (`Deadline{Key, UseID, Name, At, Payload}`, the key in
the core's form) at the later of the host's clock and `At`, so a worker
whose clock lags the database's never runs one before it falls due, its
row write stamped as the options say (nil for none), and returns a
`*DeadlineRun`: `Ran` with its `Result`, or nothing run, `Why` saying why
(`WhyClaimLost`, `WhyGone`, `WhyVetoed`). With a worker's claim (`Claim{ID, Token}`),
the unit deletes the claimed message by its id and token, held to one row,
right after the command's row write and before its deadline changes, so an
arming the fired command makes again survives the spend. A unit that does
not apply reads the claim: one no longer held (another command armed or
cleared the deadline, or a lease ran out and another claim holds it) is
`claim lost`, nothing applied; one still held runs again. Without a claim
the arming is read before each run, as `Execute` reads it for a deadline
command: none armed at `At` is refused `not_found`, one not due yet
`invalid_argument`, in the reference host's words, and the unit spends the
live message armed at `At`. A core `not_found` whose row or use is gone
(the table holds no live row of the key, nor a soft-deleted one for a
deadline that purges, #1360, or the layout no such use) spends
the arming in a unit of its own and is `gone`, with the core's refusal;
any other refusal, a `not_found` of something else a rule reached among
them, is the error, nothing applied. With a claim, a `vetoed` refusal (a
guard holding the fire) releases the message instead: ready again, due in
`VetoedRetrySeconds` (60), its claim cleared and the attempt the claim
counted given back, in the store's transaction, nothing of the run
applied; the run is `WhyVetoed` with the refusal, or `claim lost` when the
release changes no row. A fire a guard keeps holding so comes back every
minute, and its sub-table row stays pending; without a claim the veto is
the error. Whether a deadline is still armed is this check, never the
core's. A generated Go
ORM's repository wraps it as `RunDeadline(ctx, message, claim)` in its
transaction, naming the actor to a `@versioned` table's history when
`Host.Purges(type, useID, name)` says the deadline purges, and a generated API's behavior worker calls that for each
claimed message. Values passed as
`any` are what `encoding/json` writes: a date-time as epoch milliseconds,
a UUID as its base62 wire form; `TimeOfMillis` reads a date-time back.

## Changes

`RunChange(ctx, host, type, Change, caller, *Claim, *ExecuteOptions)` runs
a message of a table's change queue, as its trigger wrote it, through the
core's change command (D103), at the host's clock. `Change{Key, Write, At,
Before, After}` holds the row's key, in the core's form or its column's (a
UUID's base62 or hyphenated text), the write (`insert`, `update` or
`delete`; anything else is refused as `internal`), its time in epoch
milliseconds, and the row's columns before and after it, each a JSON object
by column or null. Each image is mapped by the layout: an own column to the
core's own field, each use's owned column to that use's field by declared
name, other members ignored, each value converted as a row read converts
the column (on Postgres as `jsonb_build_object` wrote it, a timestamp with
the session's offset among them; on SQLite TEXT, INTEGER, REAL and a
boolean's 0 or 1, and an image the driver hands back as TEXT parsed first),
a null absent. It returns a `*ChangeRun`: `Ran` with its `Result`, or
nothing run with `Why` `claim lost`. A row that is gone completes its
message: the core writes `RowGone`, whose deletes take its deadline
messages, and its sub-table rows on a hard delete. With a worker's claim
the unit deletes the claimed message of the table's change queue
(`Table.Changes`) by its id and token, held to one row, after the fenced row
writes and before the sub-table rows and deadlines; a unit that does not
apply because the claim no longer holds the message is `claim lost`, and
one that does not apply for a row that moved runs again. Without a claim
nothing is spent. A refusal, or a failure of the database, is the error,
nothing applied, for the worker to fail the message (D68's backoff, then
dead). A generated Go ORM's repository of a table whose layout has
`changes` wraps it as `RunChange(ctx, message, claim)` in its transaction,
and a generated API's behavior worker calls that for each claimed message
of its table's change queue, beside its deadline queue.

## Events

A change set's events (D104) are messages of the event queue of their
row's table (`Table.Events`): the row's key, bound as its table's key
binds, the use, the kind, the command's time in epoch milliseconds and the
payload's JSON, NULL for none. On Postgres each insert's `due_at` and
`created_at` are the statement's `clock_timestamp()`, so one transaction's
events of a row keep their order in the queue's claim; on SQLite the
table's defaults stamp them to the millisecond. `SpendEvent(ctx, host,
type, *Claim)` spends a worker's claim of a message of a type's event queue
in the caller's transaction, deleting it by its id and token, held to one
row, and returns an `*EventRun`: `Ran`, or nothing spent with `Why` `claim
lost`; without a claim nothing is spent. The handler runs in the same
transaction after it, so its writes and the completion commit together. A
type whose table keeps no event queue is `internal`. `ReadQueuedEvents(ctx,
host, type)` reads a type's messages in the order written (`created_at`,
then `id` on Postgres and the rowid on SQLite, whose one command's events
share a millisecond), each a `QueuedEvent{Key, UseID, Kind, At, Payload}`
with the key in the core's form; a table with no event queue has none. A
generated Go ORM's repository of a table whose layout has `events` wraps
the spend as `RunEvent(ctx, event, claim, handle)`, which runs `handle`
with a `TxInterface` over the same transaction, and a generated API's
behavior worker calls it for each claimed message, handing the event to
the API's Workers method of its use and kind.

## Formulas that give their source

`SettleFormulasWith(runner, subject)` gives every `Host` of the process an
evaluator of formulas' sources (#1314), a `FormulaRunner`:
`runtime/formulas/go`'s `Evaluator`, which this module does not require. A
generated server, job or worker whose database has such a formula calls it
once, before it serves; the first call holds. `Host.Formulas` gives one
host its own.

A command that leaves a row with a stale formula of a type that gives a
source then settles the row in the command's own transaction, after its
unit, as that subject with the permission the type's config names. The
settle stamps the row's `updatedAt`. A create, an update, a restore, an
operation, a deadline and a change settle alike, and an upsert, which
applies no change set, settles nothing.

A source that fails (an error that is a `FormulaFailure`) settles its field
with the error. A settle the core refuses, and an evaluator that cannot
run, leave the row stale, and the write stands. A settle the database
refuses fails the command, since the transaction may commit nothing.
Without an evaluator a row stays stale until a host with one, or your own
code, settles it.

## The stores

| | `postgres.NewStore(tx)` | `sqlite.NewStore(tx)` |
|---|---|---|
| transaction | a `pgx.Tx` (or `*pgx.Conn` in one) | a `*sql.Tx` (or `*sql.Conn` in one) |
| placeholders | `$n` | `?n` |
| unit | the savepoint `rules_apply`, rolled back to and released when a row moved, a check failed or a statement failed | the same savepoint |
| check | `SELECT (<condition>) AS held` | `SELECT CASE WHEN (<condition>) THEN 1 ELSE 0 END` |
| lock | `pg_advisory_xact_lock(hashtextextended(key, 0))`, held until the transaction ends (`LocksHeld`) | none: the unit begins with a check of each read made under a lock, a row still at its version or still absent, a table that still has rows or none, a page still the rows it was (`LocksFenced`, [The adapter](#the-adapter)) |
| date-time | `TIMESTAMPTZ`, a `time.Time` | text, as `Date.prototype.toISOString` writes it |
| UUID | hyphenated text | hyphenated text |
| list (the layout's `list`, an `@audience` table's ids, D156) | an array, `uuid[]` or `text[]`, which pgx reads as a `[]any` and is bound as a `[]*string` of each element's text, a UUID hyphenated; a `jsonb` list, its JSON | the JSON text of the list, a UUID hyphenated |

Over a `@tenantScoped` schema, `postgres.NewTenantStore(tx,
tenantTables, resolve)` and `sqlite.NewTenantStore(...)` wrap the store so
every statement that touches a table of the layout's `tenantTables` keeps
to the tenant `resolve` reads from the context (#923, #1087): an insert
stamps `tenant_id`, an update, a delete, a select, a join and a subquery
filter by it, a `WHERE` with an `OR` parenthesized, and on Postgres a
lock's key is prefixed with the tenant. A context with no tenant fails
closed; under system bypass reads, updates and deletes run unscoped, and
an insert still needs a tenant. The generated Go ORM opens its behaviors'
store this way, so isolation holds under a role that bypasses row level
security and on SQLite.

`Host.ReadFilter` keeps a read the core makes as the command's caller (a
`row` or `linked` read with `asCaller`: a Comments ref block's row,
Rollups' view, #1037, #1087) to the rows the context's caller may read:
it answers the conditions to add to the read's `WHERE` and appends their
values. The generated ORM sets it from the table's access conditions; nil
adds none. `Host.RowsFilter` does the same for a read across a table as
the command's caller (`rowsAsCaller`: the members Pool's pick chooses
among, #1260); nil keeps it by `ReadFilter`. The generated ORM's keeps to
the context's principal, and with none to the caller the command runs as,
by its subject, its kind, whom it acts for and its teams. A host with
neither answers every row.

A store wraps one transaction and is not shared across goroutines.
Postgres's version column moves in `@optimistic`'s `BEFORE UPDATE` trigger,
SQLite's in an `AFTER UPDATE` trigger guarded by `WHEN NEW._version =
OLD._version`; the adapter's update moves it itself, so a trigger moves it
once.

On SQLite, begin the transaction IMMEDIATE: `_txlock=immediate` in the DSN
makes `BeginTx` begin one in `modernc.org/sqlite` and in
`mattn/go-sqlite3`. It then holds SQLite's one writer from its start, so
two commands on one database run one after the other, the second reading
what the first committed. A DEFERRED transaction, `database/sql`'s
default, reads a snapshot another connection may commit past before the
unit: the unit's checks pass on that snapshot, and its write is refused
with `SQLITE_BUSY`, which the store wraps as `rules.ErrBusy` and the
adapter refuses as `busy` (503), nothing written, for the caller to roll
back and try again.

## A hand-written server

```go
func ship(ctx context.Context, pool *pgxpool.Pool, layout *rules.Layout, id string) (json.RawMessage, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	host := rules.Host{Layout: layout, Store: rulespostgres.NewStore(tx)}
	caller := rules.Caller{Subject: "sam", Permissions: []string{"orders.ship"}}
	result, err := rules.RunOperation(ctx, host, "Order", id, "status", "transition", map[string]string{"to": "shipped"}, caller, nil)
	if err != nil {
		// A *rules.Refusal carries its HTTP status: vetoed 409, forbidden 403, not_found 404, busy 503.
		return nil, err
	}
	return result, tx.Commit(ctx)
}
```

The layout is the document `internal/generator/behaviorlayout` writes; a
generated Go ORM embeds it as `RulesLayout` and runs its repositories
through this package.

`Host.Wake`, when set, wakes a behavior worker's queues (D145, D151):
once a command's unit has applied, before the transaction commits, the
adapter calls it once per queue with the `@queue` class of the event
queue of each event, the deadline queue of each deadline armed due within
`WakeHorizon` (five minutes) of the command's time, and the change queue
of each row written, whose trigger writes the message. A generated ORM
gives it what its `OnEnqueue` was given, the HTTP runtime's
`wake.Notifier`'s `Enqueued`.

A behavior's owned columns are read-only in a generated repository's
inputs, but nothing here, and no trigger or check, refuses a raw SQL write
of one: an operator who needs to repair a row can (D103), and the next
command reads what the write left, the write having moved the row's
version.

## Tests

```
make rules-archive
cd runtime/rules/go
go test -race -count=1 ./...
```

The binding's tests run each operation of the C ABI, and the native
core's `Run` and `Check` from 64 goroutines at once (its `Declarations`
are read once and kept); the contract's tests hold each type to the
core's JSON; the adapter's tests (`rules.test.ts`'s and
`rules-store.test.ts`'s cases) run on a SQLite file and on Postgres, over
the archive's core and over cores a test scripts; each store's tests hold
its unit, checks and lock to the statements it sends; `deadlines_test.go`
holds the arm, the clear, the spend with and without a claim, a lost claim,
a moved row and a gone one, and the vetoed release
(`TestRunDeadlineReleasesAVetoedFire`, over a scripted core whose deadline
command is vetoed); `changes_test.go` holds the trigger's images converted
(a Postgres timestamp with an offset, SQLite's 0 and 1, SQLite's JSON
text, a hyphenated UUID, null and absent), the linked read (paging, live
rows, a type the layout lacks), a gone row's deletes (a soft-deleted row
keeps its sub-table rows, a row that came back keeps everything) and
`RunChange` with a claim (ran, claim lost, a refusal leaving the message
claimed) and without one; `audit_test.go` holds the audit read
(`TestReadRowHoldsTheAuditFields`: the select list's order, a UUID in
base62, a NULL absent, the core's row and linked reads holding `createdBy`,
and a write that names it refused) and an operation the core answers with
no write writing nothing (`TestAnOperationTheCoreAnswersWithNoWriteWritesNothing`:
no statement, no stamp, `_version` and `enteredAt` unmoved), on SQLite and
on Postgres; `lists_test.go` holds a table's list columns
(`TestAListColumnReadsAndWritesAsAList`: a list of UUIDs and one of
strings read as JSON lists, a UUID in base62, an empty list and a NULL
one, the core's write of each bound as the column holds it, a list of
UUIDs that holds none refused, and an operation of the core over the
row), on SQLite and on Postgres; `sign_offs_test.go` holds a table whose only sub-table keeps
no deadline or change queue, Approvals' beside Constants and StateRules
(`TestASubTableWithNoQueueIsWrittenAndReadAsTheCoreSays`: its rows
inserted, read, updated and deleted, a hard delete removing them, a
read-only operation writing nothing, the audit `createdBy` read for a
StateRules `by`, and boolean and number columns read as JSON, SQLite's 0
and 1 as a boolean), on SQLite and on Postgres; `preconditions_test.go` holds
a table that implements Lease beside Retries (D104): the command's
preconditions as an update, a delete, an operation, a create and a
prepared create present them, from the options or their own
(`TestACommandPresentsTheCallersPreconditions`), the holding read (paging,
live rows, a number compared as its integer column holds it, a type the
layout lacks, a use or field it lacks, under a lock), owned columns and
sub-table rows of every declared type, a Generic.Int64 read back as a JSON
number and a Generic.JSON one as its JSON, and a deadline cleared and
armed again in one change set
(`TestOwnedColumnsAndSubTableRowsOfEveryDeclaredTypeRoundTrip`), and, on
the archive's core, a malformed precondition refused as
`PreconditionsError` before the row is read, a stale token vetoed and the
current one going through (`TestThePreconditionsReachTheCoresLease`), on
SQLite and on Postgres; `rows_test.go` holds the read across a table
(`TestTheCoreReadsATablesRows`: equality on a string, a UUID in either
form and a null, a UUID field's value that is no UUID, paging, a
soft-deleted row left out, sub-table rows with a row that has none, and
the refusal under a lock on SQLite), the same read as the caller
(`TestAReadAcrossATableAsTheCallerReadsTheRowsTheReadFilterKeeps`, by
`Host.RowsFilter` too) and a
command without a row (`TestATableOperationRunsWithNoRow`: a read-only one writing nothing and a
writing one's rows fenced), on SQLite and on Postgres; `neighbor_test.go`
holds the neighbor read (#1316, `TestTheCoreReadsARowsNeighborInAFieldsOrder`:
the nearest row on each side by the column's bytes, a tie by key, `equal`
and `except`, a soft-deleted row and a row that holds no value left out,
and its refusals). `transcript_test.go`
replays the 26 transcripts in `runtime/engine/testdata/rules` on SQLite
and on Postgres, as the TypeScript adapter does:
`core-workflow.transcript.json`, 96 steps (34 commands, 61 checks, one raw
write); `core-timers.transcript.json`, 138 steps (85 commands, 12 of them
deadlines and 29 changes, and 53 checks);
`core-reactions.transcript.json`, 618 steps (504 commands, 266 of them
changes, and 114 checks); `core-reactions-changes.transcript.json`, 62
steps (48 commands, 24 of them changes, and 14 checks);
`core-constants.transcript.json`, 49 steps (26 commands and 23 checks);
`core-staterules.transcript.json`, 88 steps (49 commands and 39 checks);
`core-approvals.transcript.json`, 146 steps (113 commands, 86 of them
operations and 5 changes, and 33 checks); the work queue's, on the core
(D104): `core-lease.transcript.json`, 474 steps (354 commands, 3 of them
deadlines, 86 presenting Lease's token as their precondition and 8
expireHolder's commands without a row, and 120 checks);
`core-presence.transcript.json`, 141 steps (89 commands, 8 of them
deadlines, and 52 checks); `core-budget.transcript.json`, 495 steps
(331 commands and 164 checks); `core-retries.transcript.json`, 250 steps
(196 commands and 54 checks); and the hand-written
`core-workflow-principals.transcript.json` (D104, D113), 101 steps (63
commands, each compared with its row's `expect.version`, and 38 checks),
`core-freezes-and-sign-offs.transcript.json` (D104), 115 steps (75
commands, each compared with its row's `expect.version`, and 40 checks),
`core-retries-waits.transcript.json` (D104), 158 steps (118 commands, 9
of them deadlines and 24 presenting a precondition, each compared with its
row's `expect.version`, and 40 checks), and
`core-periods-and-presence.transcript.json` (D104), 77 steps (52
commands, one a deadline, each compared with its row's `expect.version`,
and 25 checks); and those of the behaviors only the core implements,
`core-seats.transcript.json` (D104), 88 steps (66 commands, Seats'
takes, leaves and lists among them and four repeats answered unchanged,
each compared with its row's `expect.version`, and 22 checks), and
`core-reconcile.transcript.json` (D104), 58 steps (36 commands, two of
them the stale deadline, each compared with its row's `expect.version`,
and 22 checks), whose Workflow and Reconcile are anchored on fields, and
`core-schedules.transcript.json` (D104), 161 steps (131 commands, 19 of
them deadlines and 10 changes, each compared with its row's
`expect.version`, 29 checks and one raw write), and
`core-pool.transcript.json` (D104), 82 steps (65 commands, 22 of them
picks, commands without a row whose `expect` holds a result or a refusal,
its others and its events, 4 of them recheck deadlines with their events
and one a repeat answered unchanged, each command on a row compared with
its row's `expect.version`, and 17 checks); and those of Rollups and
Dependencies (D104's step 4), `core-rollups.transcript.json`, 180 steps
(108 commands, the gate's `not_held` among their refusals, and 72
checks), and `core-dependencies.transcript.json`, 266 steps (159
commands, the blockers kept as sub-table rows, and 107 checks); and
those of Numbering and Revisions (D103's step 4),
`core-numbering.transcript.json`, 104 steps (58 commands, each create's
number taken from a shared table of counts, and 46 checks),
`core-lease-numbering.transcript.json`, 14 steps (8 commands and 6
checks), and `core-revisions.transcript.json`, 112 steps (75 commands,
each approval an operation's write of the row's own fields, and 37
checks); those of Comments (D103's step 4),
`core-comments.transcript.json`, 238 steps (203 commands, each message,
edit and reaction a sub-table row and each write beside the row, and 35
checks), and `core-comments-beside.transcript.json`, 25 steps (19
commands, each compared with its row's `expect.version`, which a write
beside the row leaves, and 6 checks); and that of Derived and Provenance
(D73 on D103's step 4), `core-derived-provenance.transcript.json`, 75
steps (49 commands and 26 checks), each command held to its
`expect.events` by reading every event queue of its database back after
it and deleting what it read; each held to a floor of its step count, its `expect.others`
compared on every command step, with 0 mismatches each. Each command runs over a layout of every
type live in its database, each at the version the scenario last made
live, since a step names its own type's version alone. The Postgres cases read `SUPERSCHEMATIC_RULES_TEST_DATABASE_URL`,
each in a schema of its own, and skip without it, saying so.
