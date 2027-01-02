# Migration runner

`superschematic migrate plan` writes a plan: the ordered steps that take a
DB service's database from one version of its schema to the next (D27).
The runner applies a plan. It never computes one, so
a migration job needs the plan file and the `superschematic-migrate`
binary, not the compiler.

The runner is the Go module `github.com/parable-work/superschematic/runtime/migrate/go`,
the sixth Go module (D1, amended by D27). It holds the database drivers, so
none enters the compiler's module graph.

This file is the contract between the compiler, which writes plans, and
the runner, which reads them.

## The plan document

A plan is one JSON object. The compiler writes it in canonical form
(below); the runner accepts any JSON encoding of it.

| Member | Type | Meaning |
| --- | --- | --- |
| `version` | integer | `1`. The runner refuses any other. |
| `dialect` | string | `postgres` or `sqlite`. |
| `service` | string | The DB service the plan migrates. It keys the runner's state. |
| `from` | string | The hash of the model the plan starts from; `""` means an empty database. |
| `to` | string | The hash of the model the plan ends at. |
| `toModel` | object | The model the plan ends at. Its hash is `to`. |
| `expanded` | string | Present only when the plan has contract steps: the hash of the model the database holds between the phases, the previous model with every expand step applied. |
| `expandedModel` | object | With `expanded`: that model. Its hash is `expanded`. |
| `renames` | array of strings | The renames the plan was given, as written. Informational. |
| `steps` | array of steps | Every `expand` step, then every `contract` step. |
| `hash` | string | The plan's hash. |

A step:

| Member | Type | Meaning |
| --- | --- | --- |
| `index` | integer | The step's 1-based position in `steps`. |
| `phase` | string | `expand` or `contract`. |
| `op` | string | The operation, for people. The runner does not read it. |
| `subject` | string | The object the step changes, as a path (`table/order/column/total`). |
| `statements` | array of strings | Complete SQL statements without trailing semicolons. The runner runs each with one call, in order. A statement may contain semicolons inside a dollar-quoted body. The array may be empty: the step changes nothing and carries its hazards, and the runner logs it like any other. |
| `transactional` | boolean | Whether the step runs in one transaction. |
| `recovery` | array of strings | Absent unless `transactional` is false. Statements to run before a step that started and did not finish is run again. After the step's first statement failed they leave the schema as the step found it. |
| `foreignKeysOff` | boolean | SQLite only, absent when false. Run the step with foreign key enforcement off and check every foreign key before the commit. Only plans written before D27's amendment on foreign keys set it: the compiler now writes every SQLite step to run with enforcement on, a rebuild deferring the checks to its commit with `PRAGMA defer_foreign_keys = ON` as its first statement. D1 cannot turn enforcement off, and its driver refuses a plan that sets it. |
| `hazards` | array | The step's hazards: `id`, `class`, `subject`, `reader`, `reason`. Informational to the runner, but for each `class` on a widen-only run (Widen-only, below). |

### Canonical JSON and hashes

Canonical JSON is what Go's `encoding/json` writes for a value decoded
with `UseNumber` into `any`: compact, object members sorted by key, array
order and number literals kept, `<`, `>` and `&` in strings escaped as
`\u003c`, `\u003e` and `\u0026`. It is `ir.CanonicalJSON` in the compiler;
the runner carries its own copy of the same function, and
`go/testdata/canonical.json` holds vectors the compiler's function wrote.

A hash is the lowercase hex SHA-256 of canonical JSON:

- a model's hash is taken over the model (`toModel`, or the file `adopt`
  reads);
- a plan's hash is taken over the plan object without its `hash` member.

Before it runs anything, `apply` recomputes both and refuses a plan whose
`hash` or `to` does not match, so an edited plan is never half-applied. It
refuses an `expanded` that is not the hash of `expandedModel`, one of the
two without the other, and an `expandedModel` of another service or
dialect.
It also refuses steps it cannot run as written: an `index` that is not the
step's position, an expand step after a contract step, a SQLite step that
is not transactional, and `foreignKeysOff` on a Postgres step.

## State

The runner keeps two tables in the connection's current schema
(Postgres), which is the target schema when the run has one (A target
schema, below), or in the file (SQLite). It creates them when they are
missing. A Postgres database whose queue a scaled worker claims from
holds a third, the scaler's, `superschematic_scaler` (see Scaling).

```sql
CREATE TABLE IF NOT EXISTS superschematic_schema_state (
  service     TEXT PRIMARY KEY,
  dialect     TEXT NOT NULL,
  model_hash  TEXT NOT NULL,      -- '' while no plan has finished
  model       TEXT,               -- canonical JSON of the applied model
  plan_hash   TEXT,               -- the plan in progress, or NULL
  plan_phase  TEXT,               -- 'expanded' or 'expand' once its expand steps are done
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()   -- TEXT on SQLite
);

CREATE TABLE IF NOT EXISTS superschematic_migrations (
  plan_hash   TEXT NOT NULL,
  step        INTEGER NOT NULL,
  service     TEXT NOT NULL,
  phase       TEXT NOT NULL,
  subject     TEXT NOT NULL,
  sql_hash    TEXT NOT NULL,      -- SHA-256 of the statements joined by "\n;\n"
  started_at  TIMESTAMPTZ NOT NULL,                -- TEXT on SQLite
  finished_at TIMESTAMPTZ,                         -- TEXT on SQLite
  PRIMARY KEY (plan_hash, step)
);
```

On D1 the runner keeps a third table, the lease that stands in for a lock
(`apply`, below):

```sql
CREATE TABLE IF NOT EXISTS superschematic_lock (
  service    TEXT PRIMARY KEY,
  holder     TEXT NOT NULL,     -- host:pid:random of the runner that holds it
  expires_at TEXT NOT NULL      -- D1's time, as RFC 3339 UTC text with milliseconds
);
```

The model is stored as text, not `JSONB`, so its bytes stay canonical.
SQLite has no `now()`: its `updated_at` defaults to
`strftime('%Y-%m-%dT%H:%M:%fZ', 'now')`, and the runner writes every time
there as RFC 3339 UTC text with microseconds
(`2026-10-04T16:42:18.146632Z`).

## A target schema

A Postgres database may host many applications, each in a schema of its
own. `--schema NAME` on `apply`, `status`, `adopt` and `record`, the
`schema` member of a job's database, and `postgres.Options.Schema` name
the target schema: the one schema a run works in. Without one the runner
works as it always has, on the connection's own `search_path` and under
the service's lock alone.

- The name is checked before any SQL (`migrate.CheckSchema`): it matches
  `^[a-z_][a-z0-9_]*$`, is at most 63 bytes, does not start with `pg_` and
  is not `information_schema`. Any other name, the empty one included, is
  refused: a usage error of the command line (exit code 2), an error of
  `ReadJob`, and a `*migrate.SchemaError`, which is a refusal, from the
  driver, which checks before it connects. `public` is a valid name. The
  name is quoted as an identifier wherever SQL holds it.
- The database must hold the schema. The runner creates none: a schema
  that is missing is a name mistyped, or a schema whose owner and grants
  are the caller's to choose, and an initial plan applied to a schema made
  by mistake would leave a second copy of the application's tables. The
  driver looks the schema up in `pg_namespace` first, and refuses one
  that is not there with a `*migrate.SchemaError` whose `Missing` is
  true, before it sets or creates anything.
- The connection's `search_path` is the schema, then its extension
  schemas when it has any (Extension schemas, below), and nothing else:
  `SET search_path TO "<schema>"`, with no `public` behind it. The driver
  sets it before any other statement, and again at the start of every
  transaction (`SET LOCAL`) and of every step outside one, so a statement
  that left the session's `search_path` elsewhere does not move the next
  step. The drift check of `adopt --diff` and every unqualified name of a
  plan's statements are the schema's. `public` is never a fallback: a
  database whose `public` schema holds the same service's tables and
  state is not what a run in another schema reads.
- The runner names its own tables in the schema, whatever the
  `search_path` holds: every statement of the state tables, the log and
  the record's table on Postgres writes `"<schema>".superschematic_schema_state`,
  `"<schema>".superschematic_migrations` and `"<schema>".superschematic_runtime`,
  as it creates them, looks for them (`to_regclass('"<schema>".superschematic_schema_state')`),
  reads and writes them. A step that moves the `search_path` within its
  transaction does not move the runner's log row or its state, and a
  `public`, or an extension schema, that holds an older run's state tables
  is never read as the schema's. A job's `readState` grants are on the
  schema's tables, named so. SQLite and D1 name the tables bare, as
  before.
- The runner rewrites no SQL. A statement that names another schema
  reaches it, and so does what follows a `SET search_path` in the same
  step. The compiler's plans name a service's tables without a schema,
  so they are the target schema's. `CREATE SCHEMA IF NOT EXISTS` of a pool
  schema makes a schema beside the target schema, which two applications
  with a pool of one name would share.
- The lock is the schema's and the service's (`apply`, step 2), so runs
  in two schemas of one database do not wait for each other, and two
  runs of one service in one schema still take turns. A run without a
  target schema takes the service's lock, which is another: every run of
  a schema names it, or none does, since a run with `--schema public`
  and a run without the flag on a connection whose schema is `public`
  do not wait for each other.
- A job's `privileges` give and take back in the schema alone (Jobs,
  below).

SQLite and D1 have no schemas: `--schema` with either is refused, and so
is `inspect --schema`, which reads a SQLite file. `queue`, `scale`,
`read` and `describe` take no target schema.

### Extension schemas

With the `search_path` at the target schema alone, an extension another
schema holds is not found: `CREATE EXTENSION IF NOT EXISTS` does nothing
when the database holds the extension already, a plan's `CITEXT` column
or `gin_trgm_ops` index fails, and on a column that is already `CITEXT`
an `=` compares as text, case and all, with no error. Extension schemas
put the schemas that hold extensions on the path after the target
schema. `--extension-schema NAME`, repeatable, on every command that
takes `--schema`, the `extensionSchemas` member of a job's database and
`postgres.Options.ExtensionSchemas` name them. Keep the extensions in a
schema of their own, and give the runner and every server that opens
the target schema the same list:

```sh
psql "$DATABASE_URL" -c 'CREATE SCHEMA extensions' \
  -c 'CREATE EXTENSION citext SCHEMA extensions' -c 'CREATE EXTENSION pg_trgm SCHEMA extensions'
superschematic-migrate apply --plan plan.json --schema app --extension-schema extensions
```

- The `search_path` is the target schema, then each extension schema in
  the order given: `SET search_path TO "app", "extensions"`, and
  `SET LOCAL` the same in every transaction. `pg_catalog` stays implicit,
  and nothing else is added. `public` is on the path only when it is
  listed.
- Each name follows the target schema's rule. A name listed twice, the
  target schema's own name, and extension schemas without a target
  schema are refused, before any SQL: a usage error of the command line
  (exit code 2), an error of `ReadJob`, and a `*migrate.SchemaError`
  whose `Extension` is true from the driver, which checks
  (`migrate.CheckExtensionSchemas`) before it connects.
- The database must hold each extension schema, and each must hold
  extensions' objects alone. A plan's unqualified name that the target
  schema lacks, such as `ALTER TABLE customer` before the plan creates
  it, would reach a table of the same name in an extension schema. So
  the driver refuses, before it sets the path, a listed schema with a
  table, partitioned table, view, materialized view, sequence or foreign
  table that no extension owns (no `pg_depend` row of type `e`), naming
  the schema and its first five such relations, sorted:

  ```
  superschematic-migrate: postgres: extension schema "junk" holds 7 relation(s) no extension owns: "junk"."apple", "junk"."berry_seq", "junk"."cherry", "junk"."date", "junk"."kiwi" and 2 more; an extension schema holds extensions' objects alone, since a plan's name the target schema lacks would reach them there
  ```

  `public` with an application's tables in it is refused; a `public` that
  holds extensions' objects alone is taken. A missing extension schema is
  refused as a missing target schema is, with `Missing` true.
- The lock, a job's grants and the runner's tables stay the target
  schema's alone: the lock key is the schema's and the service's, the
  grants give nothing in an extension schema, and the state is named in
  the target schema.
- An empty list is the target schema alone, as without the flag.

## `apply`

```
superschematic-migrate apply --plan plan.json|- [--phase expand|contract|all] [--record record.json]
    [--schema NAME [--extension-schema NAME]...] [--widen-only [--allow-compensating-reverse]] [--database-url URL]
```

`--plan -` reads the plan from stdin, as a runtime environment's publish
hands it over (D117). `--record` writes runtime mode's record of the
publish in the transaction that finishes the plan (Runtime records,
below); it takes a file, since stdin is the plan's. `--schema` names the
target schema (above), and `--widen-only` holds the plan to additive
steps (Widen-only, below). `--database-url`
defaults to `$DATABASE_URL`. A
`postgres://` or `postgresql://` URL selects Postgres; a `sqlite:` URL, a
`file:` URI or a path selects a SQLite file; a
`d1://<account id>/<database id>` URL selects a Cloudflare D1 database,
reached through Cloudflare's REST API with the token in
`$CLOUDFLARE_API_TOKEN`. SQLite and D1 run `sqlite` plans. The URL must
match the plan's dialect. `--phase` defaults to `all`.

On D1 (D27, amended: SQLite rebuilds with foreign keys on, and the runner
on D1):

- D1 has no `BEGIN` or `COMMIT`. A transactional step, with its log row
  and any state change, is one REST request whose statements run as one
  batch; the log row's primary key fails a repeated or concurrent run of
  the step, and the batch with it. The state and the log are read in
  requests of their own.
- The driver posts to the database's `raw` endpoint, which returns each
  row as an array in column order. A batch is the API's
  `{"batch": [{"sql", "params"}, ...]}` form: `PRAGMA defer_foreign_keys =
  ON` first, since D1 keeps foreign keys on, then the lease's renewal, then
  the step's statements, its log row and the state change. The runner's
  `$1` placeholders go as `?1`, and every value as a string, the type the
  API documents.
- The lock of step 2 is a lease: a row of `superschematic_lock` (service,
  holder, expiry), taken with one conditional write, renewed at each step,
  released at the end, and taken over once it expires. The write inserts
  the row or takes over an expired one, and its `changes` say whether it
  took the lease. A lease lasts 2 minutes past its last renewal. A second
  runner tries again every second, for up to 10 minutes. Every batch
  renews the lease; once another runner has taken it over, the renewal
  fails, and the batch with it. The expiry is D1's clock, so two runners'
  clocks never disagree.
- A step with `transactional: false` or `foreignKeysOff` is refused before
  the lock, and nothing runs: D1 can run neither. Plans written before the
  amendment may rebuild with `foreignKeysOff`; apply those to a SQLite
  file.
- A failed batch's error names the step's index and subject and D1's
  message, and the statement that failed when D1's answer names it.
- Until the real-D1 test has passed, the driver is unverified: Cloudflare
  documents a Worker's batch as a transaction, not a REST request's.

1. Read the plan and check its version, its `hash`, its `to` and, when
   it has one, its `expanded`. With `--widen-only`, refuse a plan whose
   steps do not all widen, whatever the phase (Widen-only, below).
2. Take the lock. On Postgres, one connection holds
   `pg_advisory_lock(key)` for the whole run, where `key` is the first
   eight bytes, big-endian, of the SHA-256 of
   `superschematic_migrate:<service>`; every step runs on that connection.
   With a target schema the key is of the schema and the service: the
   first eight bytes, big-endian, of the SHA-256 of
   `superschematic_migrate_schema:<n>:<schema>:<service>`, where `<n>` is
   the schema's length in bytes, in decimal
   (`superschematic_migrate_schema:7:app_one:shop`). The length keeps two
   pairs apart whatever their names, `a` with `b_c` from `a_b` with `c`,
   and no service's key without a schema hashes the same text.
   A second runner waits. It waits by calling `pg_try_advisory_lock(key)`
   again every half second, not inside `pg_advisory_lock`: a session
   blocked there holds a snapshot, a `CREATE INDEX CONCURRENTLY` the first
   runner runs waits for that snapshot, and Postgres reports the two as a
   deadlock. On SQLite every step's transaction is `BEGIN IMMEDIATE`, and
   the checks of steps 3 and 4 are made again inside it. On D1 the runner
   holds the lease for the whole run, and a second runner waits for it.
3. Create the state tables if missing, and read the service's state row.
   No row means applied model `""` and no plan in progress.
4. Decide:
   - the row's `plan_hash` is this plan: resume it;
   - no plan is in progress and the row's `model_hash` is the plan's `to`
     (and not its `from`): the plan has been applied; say so and exit 0;
   - another plan is in progress with only its contract left, and it
     recorded its expanded model (`plan_phase` is `expanded`), and the
     row's `model_hash` is this plan's `from`: unless a contract step of
     that plan has a log row, this plan supersedes that contract. Say so,
     naming the old plan, clear `plan_hash` and `plan_phase`, and go on as
     for a plan with none in progress. The old plan's contract never runs;
     the new plan was planned from the schema the database holds, so
     whatever of it is still wanted is in the new plan. Once a contract
     step has started, the database no longer holds the expanded model:
     refuse, and say to finish the old plan;
   - another plan is in progress, its `plan_phase` is empty and no step of
     it has a log row, and the row's `model_hash` is this plan's `from`:
     this plan replaces it (#1256). A transactional step commits with its
     log row, and any other writes its row before it runs and loses it only
     when it is taken back (step 7), so a plan with no row changed nothing,
     as one whose first step existing rows refused.
     Say so, naming the old plan, and go on as for a plan with none in
     progress. A plan whose `from` and `to` are both the applied model has
     no steps, and ends with no plan in progress. On SQLite, where runs take
     turns by the step, a run whose plan was replaced before its first step
     stops and says that its plan is no longer in progress;
   - another plan is in progress: refuse, naming it and its phase. A plan
     whose `plan_phase` is `expand` has no expanded model recorded, so no
     plan supersedes it;
   - the row's `model_hash` is not the plan's `from`: refuse, naming both,
     and say to plan again from the applied model
     (`superschematic-migrate status --model`). With no applied model,
     `status --model` has nothing to print: say instead to `adopt` the
     model the database matches if it was built from `create.sql` or by
     hand, and to plan from an empty database if it is empty;
   - the row's dialect is not the plan's: refuse.
5. `--phase contract` on a plan that is not the plan in progress, or on
   the plan in progress whose expand steps have not all finished: refuse.
   Only the plan in progress has a contract to run. A plan a newer plan
   superseded may start from the database's model again (when its expand
   had nothing to do, its expanded model is its `from`), and running its
   contract then would drop what the newer plan's servers use. Refuse too
   a plan that would break a service published beside the plan's own or
   that takes a name it has, and a publish whose compiled service has
   moved (Beside a build's tables, below), as the plan starts and each
   time it resumes.
6. Record the plan as in progress (`plan_hash`) if it is not, and delete
   the log rows an earlier application of the same plan left: a plan is a
   pure function of its two models, so a database taken from A to B, back
   to A and to B again runs the same plan, with the same hash, twice.
7. Run each step of the requested phases in order, skipping a step whose
   log row has `finished_at`:
   - A transactional step: begin (on SQLite, `PRAGMA foreign_keys = OFF`
     first when `foreignKeysOff`, which only an older plan sets); on
     Postgres `SET LOCAL lock_timeout = '5s'`; run the statements; on
     SQLite with `foreignKeysOff`, run `PRAGMA foreign_key_check` and fail
     the step if it returns a row; write the log row with `started_at` and
     `finished_at`; commit; then `PRAGMA foreign_keys = ON`. The step and
     its log row commit together, so it runs once. A SQLite step otherwise
     runs with foreign keys on, as the connection has them, and the commit
     checks what the step's `PRAGMA defer_foreign_keys = ON` deferred.
   - A step that is not transactional (Postgres only): `SET lock_timeout =
     '5s'`; if its log row exists without `finished_at`, run `recovery`
     first; otherwise write the log row with `started_at`. Then run each
     statement on its own, `RESET lock_timeout`, and set `finished_at`.
     The recovery runs under the lock timeout too, since dropping an index
     waits for locks as building one does.
   - A step that is not transactional is taken back when the rows refuse it:
     its first statement fails with a SQLSTATE of class `22` or `23`, as
     `CREATE UNIQUE INDEX CONCURRENTLY` does over duplicates, and no other
     step of its phase has a log row. The runner runs `recovery` at once,
     which drops the invalid index, and deletes the step's log row, so the
     database is as the phase found it and another plan may take this one's
     place (step 4). The run still stops with the step's error. The row
     stays when an earlier run started the step, when a statement of it has
     run, when it has no `recovery`, and when the recovery fails. So does
     that of a step that failed for any other reason: an index whose name is
     taken is not the step's to drop.
   - A lock timeout (Postgres SQLSTATE `55P03`, SQLite `SQLITE_BUSY`)
     rolls the step back and retries it after 1, 2, 4, 8 and 16 seconds,
     then fails. A SQLite connection waits 5 seconds for a lock
     (`busy_timeout`) before it reports `SQLITE_BUSY`.
   - Any other error stops the run. The plan stays in progress; the next
     `apply` of the same plan resumes at that step, and while no step of it
     has a log row another plan may replace it (step 4). The error names the
     step's index, subject and the statement that failed.
8. When the last expand step finishes and the plan has contract steps:
   when the plan has `expanded`, set `plan_phase` to `expanded`,
   `model_hash` to `expanded` and `model` to `expandedModel`, in the
   transaction of that step: the database holds that schema until the
   contract runs. A plan without `expanded` (written before it existed)
   sets `plan_phase` to `expand` and leaves `model_hash` and `model` as
   they were, as a runner that predates `expanded` does for every plan.
   When the plan's last step finishes, set `model_hash` to `to`, `model`
   to `toModel` and `dialect`, and clear `plan_hash` and `plan_phase`.
   With `--record`, write the record in the same transaction, after the
   state; a failure there rolls the transaction back, as a failed step
   does.

## Widen-only

`apply --widen-only`, the `widenOnly` member of a job's database and
`Runner.WidenOnly` hold a run to plans that only widen the schema. Before
the lock, and so before any SQL, the runner reads every step of the
plan, whatever `--phase` asks for, and refuses the plan at the first
step that

- is a `contract` step, or
- carries a hazard whose class is not `blocking`: `destructive`,
  `compat`, `data-dependent`, `copy-table`, `api-breaking`, `history` or
  `raw-sql`. A class the runner does not know, which a newer compiler may
  write, is refused with them.

`blocking` is the one class a widen-only run takes: such a step holds a
lock for time that grows with the table, and removes or narrows nothing.
A step with no hazard widens.

The refusal is exit code 1 and a `*migrate.WidenOnlyError`, which is a
refusal (`errors.Is(err, migrate.ErrRefused)`). It names the plan, the
step's index and subject, and its phase or its hazard's class:

```
widen-only refuses plan <hash>: step 4 (table/customer/column/name) is a contract step; a widen-only run takes expand steps with no hazard but blocking
widen-only refuses plan <hash>: step 1 (table/order/index/order_total_key) is an expand step that carries the hazard data-dependent; a widen-only run takes expand steps with no hazard but blocking
```

Nothing has run: no lock is taken, no state table is made and no step is
logged, whatever came before the step in the plan.

The guard is a statement about the plan, not about the steps a run would
make. `--phase expand --widen-only` refuses a plan whose contract drops
something, though its expand steps all widen: running them would leave a
plan in progress that a widen-only run can never finish. For the same
reason it does not read what is left to run: a plan whose expand steps
an earlier apply already ran is refused as it would have been before
them, and the state stays as that apply left it. A plan with contract
steps is a rollout's, and a run that is not widen-only applies it.

There are no down plans: rolling back is a plan from the applied model
to an earlier one, which drops what the plan before it added, in contract
steps a widen-only run refuses. `--allow-compensating-reverse`
(`allowCompensatingReverse`, `Runner.AllowCompensatingReverse`) lets one
such plan through, for a caller that applied a plan and must undo it when
the larger change it was part of did not complete. The plan is checked as
every plan is: it starts from the applied model, or from the expanded
model of a plan whose contract is pending, which it supersedes (step 4).
The runner says that it runs as a compensating reverse, and which step a
widen-only run refuses it for.

- The exception is one run's: an apply without the flag stays widen-only.
- It needs `--widen-only`. Alone it is a usage error, an error of
  `ReadJob`, and a refusal from `Runner.Apply`.
- A plan from an empty database reverses nothing, and is still refused.
- The runner keeps the applied model and no earlier one, so it cannot
  tell a plan back from a plan onward that also drops something. The
  caller says which it is by passing the flag, and passes it for no other
  run.

## Runtime records

A runtime environment's servers (D117's runtime mode,
`runtime/engine/rust/rules-runtime`) serve each type's table through the
layout of the last publish, which they read from `superschematic_runtime`
beside the state tables. A publish's plan and its record move together:
the runner writes the record in the transaction that finishes the plan,
so a server never reads `model_hash` at the plan's `to` before the layout
it serves the new tables through. The record document:

| Member | Type | Meaning |
| --- | --- | --- |
| `version` | integer | `1`. |
| `service` | string | The DB service, the plan's. |
| `modelHash` | string | The model the plan ends at, the plan's `to`. |
| `documents` | array | The schema documents published. |
| `layout` | object | The layout document the compiler wrote for them. |
| `versions` | object | Each type's version, by name. |

The runner refuses a record of another service or another model before
it runs anything. It creates the table when it is missing (`service` the
primary key, `model_hash`, `documents`, `layout` and `versions` as text,
`published_at` the time of the write) and replaces its one row.

```
superschematic-migrate record [--model] [--schema NAME [--extension-schema NAME]...] [--database-url URL]
```

`record` prints the record a database holds (`LoadRecord`), as the
document above, and with `--model` the model the record is of, the one
`status --model` prints, each read with the other in one read-only
transaction (`Runner.LoadRecordedModel`). It refuses a database with no
record, and one whose service has a plan in progress or is at another
model than the record's. A SQLite file is opened to read it alone, and
one that does not exist is refused. `superschematic migrate export` reads
a runtime database through it, to write the compiled project a build
takes the database over with (D117). The table stays after that move: no
compiled server reads it, and no plan of a build drops it.

### Runtime event cursors

The Rust runtime reads events in the order the database accepted their
queue inserts. The `superschematic_event_log` table pairs a sequence
number with each message's queue and id, including messages created by
reference triggers. The queue owns the payload. Deleting a message removes
its index entry and leaves the remaining cursor numbers alone. Treat
cursors as opaque within a namespace. Gaps are expected, and the caller's
current row access still determines which events it can see.

For an existing PostgreSQL database, deploy the updated migration runner
and publish the current schema again before serving event reads on the
new release. A publish with no model changes runs the migration when the
index is missing. This gives the migrator responsibility for creating the
index and triggers even when the serving role has only DML grants. SQLite
upgrades a file on the first load of its runtime record.

Allow time for a one-time sort of the retained messages during this
upgrade. Schedule a cutover with producers paused and reconnect streams
afterward. The initial sort follows the previous timestamp ordering with
a deterministic tie break. If messages were pruned or had identical
timestamps, resume from an earlier checkpoint and deduplicate on replay
where necessary. Subsequent cursors survive clock changes and pruning.

### Beside a build's tables

A runtime environment may publish its service into the database of a
service a build deploys, its types with relations to the compiled ones
(#1325). The published tables then hold foreign keys and triggers on the
compiled tables, and neither service's model says so: the record's layout
does, in `borrowed`.

| Member of `borrowed` | Meaning |
| --- | --- |
| `service` | The compiled service. |
| `tables.<name>.columns` | The table's columns, each with the SQL type the compiled service's model spells. |
| `tables.<name>.pinned` | The columns the publish's foreign keys and triggers name. A table without any is only read, through another borrowed type, and may change or go. |
| `tables.<name>.by` | The published members that point at the table, `Type.member`. |

`apply` checks both ways in the transaction that starts or resumes a
plan, before it writes anything. A plan already applied is not checked.

- **A plan of the compiled service** is held to every record of another
  service that borrows from it. The plan's `toModel` must hold each table
  with pinned columns, and each pinned column with the type `columns`
  gives (case and Postgres's other names for a type do not count). On
  SQLite no step left to run may drop such a table either, whatever the
  step's subject says: SQLite changes most of a table by building it
  again, along with the tables that reference it, and the drop would run
  the `ON DELETE` actions of the published rows and take the published
  triggers with it. The refusal names the published service, its members,
  the table and column, and the way out: publish the types without the
  relation, then deploy.
- **A publish that borrows** is held to the model the state records for
  the compiled service, by the same rule: a deploy may have run since the
  publish was planned. It is refused while a phase of a plan of that
  service is part way, and when the state has no model of it. Between a
  plan's phases it runs, and the contract that would break it is then
  refused as it resumes.

The two services also share the database's one namespace of tables, views
and indexes. A build knows nothing of what is published, so its `CREATE`
of a name the published service has would fail with "already exists" and
leave the plan part way. `apply` refuses that before any step too, whether
the publish borrows or not:

- a plan of a service without a record, whose `toModel` holds a name that
  the recorded model of a service with a record holds;
- a publish (`--record`), whose `toModel` holds a name that the recorded
  model of any other service holds.

Names compare as the database compares them, so SQLite's without regard to
case. The refusal names the plan's table and the other service's, and the
way out: give one of the two types another name. The search index of types
published beside a compiled service's documents is `published_search_index`,
so both may have one; types published without them have `search_index`, and
the refusal says to publish them again beside the documents. Two builds in one database, with no record of either, are not
compared, since they may share a table on purpose. Nor is a build whose
service has the record itself: it took the database over from the runtime
environment.

The names are the ones recorded, so the tables of a plan still in progress
count once its expand phase or the plan has finished.

A database with no `superschematic_runtime` has nothing published to hold
a build's plan to. On Postgres a role that may not read the table applies
a plan of the compiled service unchecked, and the log says so. `GRANT
SELECT` on the table to the role a deploy migrates with has it checked.

On Postgres a publish that borrows holds the compiled service's lock beside
its own until its record is written, and a plan of that service waits for
it. One that borrows nothing holds its own alone, so neither it nor a build
that runs at the same moment sees the names the other takes. On SQLite each
step's transaction makes the checks again, so a record written during a
deploy stops it at its next step, as a failed step does. On D1 the checks
are requests of their own before each step's, since a batch cannot read
before it writes.

## `status`

```
superschematic-migrate status --service NAME [--model | --json] [--schema NAME [--extension-schema NAME]...] [--database-url URL]
```

Prints the applied model's hash, the plan in progress and its phase, and
the steps logged for it. With `--model` it prints only the applied model's
canonical JSON, which `superschematic migrate plan --from` takes, and fails
when no model is applied. With `--json` it prints the same status as one
JSON object, which a stack's console reads for each database (#700):
`version` (`1`), `service`, `recorded` (false, and nothing else, for a
database with no state for the service), `dialect`, `modelHash` (absent
while no model is applied), `planHash` (absent with no plan in progress)
and `planPhase` (`expand` or `expanded` once the plan's expand steps are
done, as above, and absent before), `updatedAt`, and `steps`, the plan in
progress's logged steps, each a `step`, `phase`, `subject`, `startedAt`
and, once it finished, `finishedAt`. Between a plan's phases the applied model is the
plan's `expandedModel`, the schema the database holds. `status` only reads: it creates no table, and a
database the runner never touched has no state.

## `adopt`

```
superschematic-migrate adopt --model model.json [--diff] [--schema NAME [--extension-schema NAME]...] [--database-url URL]
```

Records a model as applied without running anything, for a database built
from `create.sql` or changed by hand. The model's `service` and `dialect`
key the row, and its dialect must be the database URL's. It refuses while a
plan is in progress, and prints the hash it replaces.
`superschematic migrate plan --print-model` prints the model to adopt:
the schema's, or, with `--from-database`, the one a SQLite file built by
hand holds (Inspect, below). `--diff` leaves out what the models the state
records for the database's other services hold.

Exit codes: 0 done, 1 refused or failed, 2 usage.

## Jobs

```
superschematic-migrate job --job job.json|gs://<bucket>/<object>
```

Runs a job document: one phase of the plans of the DB services one
database server hosts, then the privileges of the servers that connect to
each (D46). A deploy on a cloud target writes the
document and the plans beside it, and a job on the target runs it: on gcp,
a Cloud Run job, which reads both from the state bucket.

| Member | Type | Meaning |
| --- | --- | --- |
| `version` | integer | `1`. |
| `phase` | string | `expand`, `contract` or `all`: the phase of each plan to run. |
| `cloudSql` | object | Optional. `instance`, the Cloud SQL instance's connection name (`project:region:name`), and `user`, the IAM database user to connect as: a service account's email without `.gserviceaccount.com`. |
| `databases` | array | The DB services, in order. |

A database:

| Member | Type | Meaning |
| --- | --- | --- |
| `service` | string | The DB service. |
| `database` | string | With `cloudSql`: the database's name on the instance. |
| `databaseUrl` | string | Without `cloudSql`: the database's URL, as `--database-url` takes it. |
| `schema` | string | Optional, Postgres only. The target schema (A target schema, above), as `--schema` takes it: the plan, the state, the record and `privileges` work in it alone. A member that is present and empty is refused. |
| `extensionSchemas` | array of strings | Optional, with `schema`. The extension schemas the `search_path` holds after it, in order, as `--extension-schema` takes them (Extension schemas, above). |
| `widenOnly` | boolean | Optional, with `plan`. Holds the plan to steps that widen, as `--widen-only` does (Widen-only, above). |
| `allowCompensatingReverse` | boolean | Optional, with `widenOnly`. Lets a planned reverse through, as `--allow-compensating-reverse` does. |
| `plan` | string | Optional. The plan whose phase to run: a path or a `gs://` URL, read relative to the job document's. |
| `record` | string | Optional, with `plan`. Runtime mode's record of a publish (Runtime records, above), read as `plan` is: the job writes it, and gives `privileges`' roles theirs, in the transaction that finishes the plan. |
| `privileges` | object | Optional. `readWrite`, the roles that read and write the DB service's tables; `readState`, optional, which gives those roles SELECT alone on `superschematic_schema_state` and `superschematic_runtime`, the reads a runtime server follows a publish by; and `engine`, optional, the engine's schema for the deployables that open the engine (D58): `schema`, the engine's schema (`engine`), `role`, the role that owns it, and `members`, the roles that open the engine. |

A service is listed once, or once for each target schema: one service in
two schemas of a database is two databases of the job, each with its own
state. A database whose plan `widenOnly` refuses fails the job there, as
a failed step does, before its privileges and the databases after it.

With `cloudSql`, the runner reaches each database through the Cloud SQL Go
connector, which dials the instance by its connection name over TLS with
an ephemeral certificate and logs in with IAM database authentication as
the account the job runs as, so there is no password. A `gs://` document
is read with application default credentials, or from
`$STORAGE_EMULATOR_HOST` when it is set, as Google's client libraries do.

After the plan's phase, `privileges` gives each `readWrite` role USAGE on
the schemas that hold the database's objects, where the job's user may
give it, SELECT, INSERT, UPDATE and DELETE on its tables, SELECT on its
views, and USAGE and SELECT on its sequences: the objects the user owns,
or a role it inherits owns, outside the system schemas and the runner's
state tables, which no extension owns. Then it takes every privilege on
those objects, and USAGE on those schemas, back from any other role the
user gave them to, all in one transaction, so the roles listed are the
roles that hold them. A role the user is granted, such as
`cloudsqlsuperuser` on Cloud SQL, keeps what it holds.
An empty `readWrite` takes every such grant back. With `readState` the
record's table is left out of those grants too, and the roles get SELECT
and nothing more on it and on the state table, which every other role
loses. A database with a `record` makes these grants in the transaction
that finishes its plan as well, so a server that follows the publish may
already read and write the plan's new tables. Only the Postgres driver
gives privileges. A database with a `schema` gives the roles the objects
of that schema and USAGE on it, and takes back only what other roles hold
there: the tables of another schema, and who may use it, stay as they
are, so each schema's job lists that schema's roles alone. `engine` names
a schema of its own, which is not the database's `schema`.

Then `engine` readies the engine's schema for the deployables that open
the engine, each as a database user of its own, in one transaction. It
creates `role`, which cannot log in, when it is missing: as the job's
user when the user may create roles, else as the first role the user is
granted that may (on Cloud SQL, `cloudsqlsuperuser`, whose `CREATEROLE`
its members do not inherit). It makes the user a member that may act as
the role, which Postgres 16 does not make a role's creator, creates
`schema` owned by the role, or gives an existing schema to it, and grants
the role to each of `members`, taking it back from any other role that
holds it but the user's own. The engine acted as its schema's owner,
so whatever any member creates there, at the engine's own
migrations or a publish, is the role's, and every member may change it
later; `readWrite`'s grants leave the schema out. In a transaction of its
own, it creates the `unaccent` extension, which the engine's Search needs
on Postgres, in `superschematic_extensions` when the database has none,
and gives the role USAGE on the schema it lives in; when the database
refuses it, the job says so and goes on, since only a publish of Search
needs it.

Exit codes: 0 done, 1 refused or failed, 2 usage. A job that fails writes
its error to stderr on a line that begins `superschematic-migrate: `,
which a gcp deploy reads from the execution's logs and reports; a failed
step's statement follows on the lines after it.

## Queues

```
superschematic-migrate queue --queue queue.json|gs://bucket/queue.json
    [--database-url URL | --cloud-sql INSTANCE --cloud-sql-user USER --database NAME]
    [--result result.json|gs://bucket/result.json]
```

Runs a queue document: one operator's operation on the dead messages of a
queue a DB service declares (`@queue`, D53): list them, make them ready
again, or delete them. `superschematic stack queue` writes the document
and runs the runner on the environment's database. It carries the
statements the compiler writes for the queue's table in its database's
dialect (`sqlutil.PostgresQueueOperatorStatements`,
`sqlutil.SQLiteQueueOperatorStatements`), so the runner writes no SQL of
its own, as it writes none of a plan's. A document of SQLite's statements
names its dialect and runs on a SQLite file or a `d1://` database (D68);
one that names none is Postgres's. A URL of another dialect than the
document's, and a Cloud SQL instance for SQLite's, are refused before the
runner connects.

| Member | Type | Meaning |
| --- | --- | --- |
| `version` | integer | `1`. |
| `service` | string | The DB service that declares the queue. |
| `queue` | string | The queue's `@queue` class. |
| `dialect` | string | `sqlite` for SQLite's statements; absent, or `postgres`, for Postgres's. |
| `operation` | string | `dead`, `retry`, `drop` or `backfill`. |
| `limit` | integer | `dead` only: how many dead messages to list at most, one or more. |
| `ids` | array | `retry` and `drop`: the IDs of the dead messages to take, UUIDs in lower case, each once. |
| `all` | boolean | `retry` and `drop`, in place of `ids`: every dead message. |
| `statements` | object | `dead`, `states`, `retry`, `retryAll`, `drop` and `dropAll`: the queue's statements. Each that takes messages by ID takes them as `$1`, a text array, on Postgres, and as `?1`, the text of a JSON array, on SQLite, where `retry` and `drop` change each message named or none and `states` answers an empty state for a message the operation would have changed. `backfill`, for `backfill` alone: one statement per table whose `@enqueueOnChange` enqueues the queue, each of which enqueues its messages and returns how many, one row on Postgres and a row of 1 per message on SQLite, which the runner adds up (D88). |

`dead` lists the oldest deaths first, in a read-only transaction. `retry`
makes each message ready again, due now, with no attempts and no claim,
its last error kept until its next failure replaces it; `drop` deletes
each. Both run in one transaction, which changes every message the
document names or, when one of them is no dead message, none, and the
runner says what each such ID is (`ready`, `claimed`, `done`, or not in
the queue). `backfill` runs each of its statements in one transaction.
The runner prints what it did as one JSON object:

```json
{"version": 1, "service": "shop-db", "queue": "OrderPlaced", "operation": "dead", "total": 1,
 "messages": [{"id": "...", "attempts": 6, "lastError": "...", "diedAt": "2026-10-19T12:00:00Z", "message": {"order_id": "..."}}]}
{"version": 1, "service": "shop-db", "queue": "OrderPlaced", "operation": "retry", "ids": ["..."]}
{"version": 1, "service": "shop-db", "queue": "OrderPlaced", "operation": "backfill", "total": 12}
```

A backfill's `total` counts the messages it enqueued, or made fresh under
`replace`. A dead listing's `total` counts every dead message, `diedAt` is RFC 3339 in UTC to the
second, and `message` holds the message's columns by their names. Exit
codes are the job's.

On gcp, `stack queue` runs it as an execution of the stack's migration
job (D68, amended): `--cloud-sql` names the instance, which the runner
reaches through the Cloud SQL Go connector as the IAM database user
`--cloud-sql-user`, as a job document's databases are reached, and
`--database` the database on it. `--result` writes the JSON object to
that Cloud Storage object, or file, in place of stdout, and prints only
where it went: a listing holds the messages' columns, which may hold
personal data, and a job's stdout and stderr go to Cloud Logging. The
object is written with `ifGenerationMatch=0`, so the runner needs only
`storage.objects.create`, and an object that exists already is refused;
a file is created with mode 0600 and must not exist. Before the operation
runs the runner reserves the place, with an empty `<object>.reserved`
marker written the same way, or by creating the file, so a runner that
may not write there fails saying the queue was not changed. The reader
of the result deletes the marker too. A write that fails after a retry
or a drop committed says the operation was applied. An error, on stderr,
names no message's columns.

## Scaling

```
superschematic-migrate scale --worker-pool projects/P/locations/R/workerPools/NAME
```

Runs one decision of the worker scaler (D53, amended;
docs/stack-model.md, section 8.8) for a Cloud Run worker pool whose
worker's settings give it a range of instances, `maxInstances` over
`instances`. The gcp target runs it every minute from a Cloud Scheduler
job, as an execution of the stack's migration job, as the migrator. It:

1. reads the pool through the Cloud Run Admin API, with application
   default credentials, and its annotation `superschematic.dev/scale`, the
   scale document the deploy wrote (`migrate.ScaleConfig`): the range, the
   worker's concurrency, the Cloud SQL instance, the IAM database user and
   database it reads the depth on, and the worker's queue tables;
2. connects to that database through the Cloud SQL Go connector, creates
   the scaler's table, `superschematic_scaler`, when it is missing, and in
   one transaction takes the pool's row `FOR UPDATE`, so overlapping runs
   decide one after the other, and counts the queues' ready and due and
   claimed messages (`migrate.DepthStatement`);
3. decides (`migrate.Decide`): desired is ceil(depth / concurrency),
   clamped to the range; over the pool's count it is set at once; under
   it, the count drops by one once desired has stayed below it for five
   minutes, and waits five minutes again before the next; a count outside
   the range goes to its bound at once;
4. sets the pool's count when the decision changes it, with
   `updateMask=scaling.manualInstanceCount`, which changes nothing else of
   the pool and makes no revision, and records the decision in the row:
   the count, desired, the depth, when desired went below and when it
   last changed the count, each time RFC 3339 text in UTC.

It prints one line, the count it keeps or sets and why. The scaler's table
is the runner's own, as its state tables are: a job gives no server
privileges on it, and drift ignores it. A run is bounded at 50 seconds.

## Describe

```
superschematic-migrate describe --statements statements.json [--database-url URL]
```

Runs a describe document, which `superschematic queries verify` and a
Postgres `migrate plan` write for a DB service's declared queries
(`@query`, D86): the service's `create.sql` and each statement its
queries run. The runner creates a database of its own on the Postgres
server the URL names (`superschematic_describe_<random>`), applies the
DDL there, prepares each statement unnamed, and prints what Postgres
described of each, then drops the database, whatever happened. The role
must be able to create a database. A URL of another dialect is refused.
The runner judges nothing: the compiler compares the description with
the types the schema declares and writes the service's `queries.lock`.

| Member | Type | Meaning |
| --- | --- | --- |
| `version` | integer | `1`. |
| `ddl` | string | The service's `create.sql`, applied as one simple-protocol query. |
| `statements` | array | `{ id, sql }`: each statement to prepare, its parameters positional. |

It prints one JSON object, each statement's description in the
document's order: its `params`, each a type, and its `columns`, each a
`name` and a type, and, for a column straight from a table's, its
`table`, `column` and whether it is `notNull`. A type is its
`format_type` (`type`, with a column's precision: `numeric(12,2)`), its
`pg_type` name (`typeName`) and an array's `element`. A statement
Postgres refuses is described by its `error`, Postgres's message with
its position and hint, and is no failure of the run.

```json
{"version": 1, "statements": [
  {"id": "totals/0", "params": [{"type": "uuid[]", "typeName": "_uuid", "element": "uuid"}],
   "columns": [{"name": "name", "type": "text", "typeName": "text", "table": "line", "column": "name", "notNull": true}]},
  {"id": "totals/1", "error": "column \"amout\" does not exist (at character 12)"}]}
```

`testdata/describe/` holds a document and a result both sides' tests
read and write.

## Inspect

```
superschematic-migrate inspect [--schema NAME [--extension-schema NAME]...] [--database-url URL]
```

`--schema` is checked as every command checks it and then refused: a
SQLite file has no schemas.

Prints what the catalog of a SQLite file holds, for `superschematic
migrate plan --from-database` (D116): the compiler reads a file built by
hand through it and turns the result into the model a plan starts from
and `adopt` records. The runner opens the file with `mode=ro` and
`PRAGMA query_only`, so it creates no file, no state table and no row,
and it refuses a file that does not exist. A URL that names no SQLite
file is a usage error. The runner judges nothing: it leaves out SQLite's
own tables (`sqlite_%`) and its own (`superschematic_%`) and reports the
rest as SQLite gives it.

It prints one JSON object, each list in name order:

| Member | Type | Meaning |
| --- | --- | --- |
| `version` | integer | `1`. |
| `tables` | array | The tables of `PRAGMA table_list`. |
| `views` | array | `{ name, sql }`: each view and the statement `sqlite_schema` keeps. |
| `triggers` | array | `{ name, table, sql }`: each trigger, the table or view it is on, and its statement. |

A table:

| Member | Type | Meaning |
| --- | --- | --- |
| `name` | string | The table. |
| `kind` | string | `table`, `virtual`, or `shadow` for a table a virtual table keeps its content in. Only a `table` has columns, indexes and foreign keys here: a virtual table's come from its module, which the runner may not hold. |
| `sql` | string | The `CREATE` statement `sqlite_schema` keeps. |
| `withoutRowid`, `strict` | boolean | The table's options; absent when false. |
| `columns` | array | The rows of `PRAGMA table_xinfo`, in order: `name`, `type` as declared, `notNull`, `default` (the expression without the parentheses an expression is written in; absent for none), `primaryKey` (the column's 1-based place in the key) and `hidden` (2 for a `VIRTUAL` generated column, 3 for a `STORED` one). |
| `indexes` | array | The rows of `PRAGMA index_list`: `name`, `unique`, `origin` (`c` for `CREATE INDEX`, `u` for a `UNIQUE` of the table's definition, `pk` for its primary key), `partial`, `sql` (absent for an index SQLite made for a constraint) and `keys`, the key rows of `PRAGMA index_xinfo`: `column` (absent for an expression and for the rowid), `expression`, `descending` and `collation`. |
| `foreignKeys` | array | The keys of `PRAGMA foreign_key_list`: `table`, `columns`, `refColumns` (absent when the key names none and so references the table's primary key), `onUpdate`, `onDelete` and `match`. |

`testdata/inspect/` holds files built by hand, each as the statements
that build it (`<name>.sql`) and its inspection (`<name>.json`), which
both sides' tests read.

## Reads

```
superschematic-migrate read --read read.json [--database-url URL]
```

Runs a read document, which the console of `superschematic stack dev`
writes (#700): a page of a table's rows or of a queue's messages. The
compiler writes its statements, as it writes a queue document's, and the
runner runs them where they cannot write: on Postgres in a `READ ONLY`
transaction, each statement under a 30-second `statement_timeout`; on
SQLite on the file opened with `mode=ro` and `PRAGMA query_only`, which
it refuses when it does not exist. A D1 database is a usage error. The
statements read no masked value: a masked column's statement reads only
whether it holds one.

The document:

| Member | Type | Meaning |
| --- | --- | --- |
| `version` | integer | `1`. |
| `service` | string | The DB service whose database it reads. |
| `dialect` | string | `sqlite` for SQLite's statements; absent for Postgres's. A database of another dialect is refused. |
| `rows` | string | The statement whose rows are read, each one column: the text of a JSON value. |
| `count` | string | Absent, or the statement that counts every row of which `rows` reads a page: one row of one integer. |
| `args` | array | The statements' parameters, each a string bound as text: `$1` or `?1` first. |

It prints one JSON object: `version`, `service`, `rows`, each row's JSON
as the statement wrote it, and `total`, the count, when the document has
one. A row that is no JSON fails the read.

`internal/console/testdata/golden/` holds the documents the console
writes for a shop's orders, their history and their queue in each
dialect, beside the `create.sql` they run on, which the runner's tests
run.

## Layout

| Path | What it holds |
| --- | --- |
| `go/` | The module. Package `migrate`: the plan and model read types, canonical JSON and the hashes, and `Runner`, which applies a plan through a `Driver` |
| `go/postgres/` | The Postgres driver, over one pgx connection |
| `go/sqlite/` | The SQLite driver, over `modernc.org/sqlite`, which is pure Go |
| `go/d1/` | The D1 driver, over Cloudflare's REST API |
| `go/cloudsql/` | The Postgres driver's dialer of a Cloud SQL instance, through the Cloud SQL Go connector |
| `go/cmd/superschematic-migrate/` | The binary |
| `go/internal/testdb/` | A database of its own for each test |
| `go/internal/d1fake/` | A fake D1 REST API over a SQLite file, for the tests |
| `go/testdata/` | Hand-written plans per dialect, and the canonical JSON vectors |
| `testdata/plans/<case>/` | The plans the compiler writes for the runner, `NN-<name>.plan.json`; `documents/` and `sqlite-documents/` are planned from schema documents (`migrate plan --request`) |
| `testdata/beside/` | A compiled service's database with a service published beside it, per dialect, and the plans and publishes each runner must run or refuse, with the refusals |
| `testdata/describe/` | A describe document and its result, which the runner's and the compiler's tests both read and write |
| `testdata/inspect/` | SQLite files built by hand, as their statements, and their inspections, which the runner's and the compiler's tests both read |

Nothing in the module needs cgo, so the binary builds with
`CGO_ENABLED=0` for any platform Go targets.

## Use

Each release attaches the binary for linux and darwin on x64 and arm64:
`superschematic-migrate_<version>_<platform>.tar.gz`, where `<platform>`
is `linux-x64`, `linux-arm64`, `darwin-x64` or `darwin-arm64`. The archive
holds the binary, this file, the license and `BUILD_COMMIT`, the commit it
was built from. The release's `SHA256SUMS` lists every archive, and each
archive has a build provenance attestation. Download one, check both, and
install it:

```sh
version=0.1.0-alpha.1
asset="superschematic-migrate_${version}_linux-x64.tar.gz"
gh release download "v$version" --repo parable-work/superschematic \
  --pattern "$asset" --pattern SHA256SUMS
sha256sum --check --ignore-missing SHA256SUMS   # macOS: shasum -a 256 --check --ignore-missing SHA256SUMS
gh attestation verify "$asset" --repo parable-work/superschematic
tar -xzf "$asset"
install "superschematic-migrate_${version}_linux-x64/superschematic-migrate" /usr/local/bin/
superschematic-migrate version
```

`superschematic-migrate version` prints the version the release stamped.
A binary built without that stamp prints the version Go recorded for the
module, or `(devel)`.

Or build the binary from a checkout:

```sh
cd runtime/migrate/go
CGO_ENABLED=0 go build -trimpath -o superschematic-migrate ./cmd/superschematic-migrate
```

Apply a plan to a local Postgres container, then read the state:

```sh
export DATABASE_URL='postgres://postgres:secret@localhost:5432/shop?sslmode=disable'
superschematic-migrate apply --plan shop.plan.json
superschematic-migrate status --service shop
```

A deploy that rolls servers out runs the two phases around the rollout. A
run that stops part-way, or a second runner that starts during the first,
is safe: the next `apply` of the same plan resumes where the last one
stopped.

```sh
superschematic-migrate apply --plan shop.plan.json --phase expand
# roll out the new servers
superschematic-migrate apply --plan shop.plan.json --phase contract
```

A rollout that fails runs no contract step, and the previous servers keep
running on the expanded schema, which the runner records as the applied
model. The next deploy plans from that model, and its plan supersedes the
pending contract: the drops it still wants are in its own contract, and a
plan back to the previous version starts from that model too.

```sh
superschematic-migrate status --service shop --model > shop.model.json
superschematic migrate plan schemas/services/shop-db --from shop.model.json --out next.plan.json
superschematic-migrate apply --plan next.plan.json --phase expand
```

SQLite takes a path, a `sqlite:` URL (`sqlite:///var/lib/shop/shop.db` is
`/var/lib/shop/shop.db`) or a `file:` URI with SQLite's URI parameters:

```sh
superschematic-migrate apply --plan shop.plan.json --database-url /var/lib/shop/shop.db
```

D1 takes `d1://<account id>/<database id>` and a Cloudflare API token
that may edit the database, in `CLOUDFLARE_API_TOKEN`. As a step of a
GitHub Actions job:

```yaml
- name: Migrate the shop database
  env:
    CLOUDFLARE_API_TOKEN: ${{ secrets.CLOUDFLARE_API_TOKEN }}
    DATABASE_URL: d1://${{ vars.CLOUDFLARE_ACCOUNT_ID }}/${{ vars.SHOP_D1_DATABASE_ID }}
  run: superschematic-migrate apply --plan shop.plan.json
```

The D1 driver is unverified until the real-D1 test (Tests, below) has
passed against a D1 database.

A release publishes no image of the runner: Cloud Run cannot pull from
GitHub's registry directly, and the stack model (D30) builds the migration
job's image itself. As a Cloud Run job, an image that holds the binary and
the plan:

```dockerfile
FROM golang:1.27.3 AS build
WORKDIR /src
COPY runtime/migrate/go/ ./
RUN CGO_ENABLED=0 go build -trimpath -o /superschematic-migrate ./cmd/superschematic-migrate

FROM gcr.io/distroless/static
COPY --from=build /superschematic-migrate /superschematic-migrate
COPY shop.plan.json /shop.plan.json
ENTRYPOINT ["/superschematic-migrate", "apply", "--plan", "/shop.plan.json"]
```

```sh
gcloud run jobs create shop-migrate --image "$IMAGE" \
  --set-secrets DATABASE_URL=shop-database-url:latest --task-timeout 30m
gcloud run jobs execute shop-migrate --wait
```

A retried task resumes the plan. The binary stops on `SIGTERM` and
`SIGINT`; a step that was running rolls back, or, outside a transaction,
runs its recovery on the next apply.

From Go, the same run is:

```go
plan, err := migrate.ReadPlan(doc)
// ...
driver, err := postgres.Open(ctx, databaseURL, postgres.Options{})
// ...
defer driver.Close(ctx)
result, err := (&migrate.Runner{Driver: driver, Log: os.Stdout}).Apply(ctx, plan, migrate.All)
```

On D1, the driver is:

```go
driver, err := d1.Open(ctx, databaseURL, d1.Options{Token: os.Getenv("CLOUDFLARE_API_TOKEN")})
```

An application in a schema of its own, held to plans that widen:

```sh
psql "$DATABASE_URL" -c 'CREATE SCHEMA app_one'
superschematic-migrate apply --plan shop.plan.json --schema app_one --widen-only
superschematic-migrate status --service shop --schema app_one
# the larger change this was part of did not complete: apply the plan back
superschematic-migrate apply --plan shop-back.plan.json --schema app_one --widen-only --allow-compensating-reverse
```

```go
driver, err := postgres.Open(ctx, databaseURL, postgres.Options{Schema: "app_one"})
// ...
runner := &migrate.Runner{Driver: driver, Log: os.Stdout, WidenOnly: true}
result, err := runner.Apply(ctx, plan, migrate.All)
var narrowing *migrate.WidenOnlyError
if errors.As(err, &narrowing) {
	// the plan's step narrowing.Index is not additive; nothing ran
}
```

## Tests

`go test ./...` in `go/` runs every test against SQLite in temporary
files, and against D1 through a fake of its REST API
(`go/internal/d1fake`) that runs each request in one SQLite transaction
with foreign keys on. With `SUPERSCHEMATIC_MIGRATE_TEST_DATABASE_URL` set
to a Postgres whose role may create databases, the tests run against
Postgres too; each creates and drops a database of its own. The tests of
a target schema (`TestPostgresTargetSchema`, `TestPostgresPublicIsNoFallback`,
`TestPostgresTargetSchemaRefused`, `TestPostgresSchemaLocks`, which runs
two applies in two schemas at once, and the command line's
`TestSchemaCommands` and `TestJobInTargetSchemas`), and of extension
schemas (`TestPostgresExtensionSchemas`, which installs `citext`,
`pg_trgm` and `pgcrypto` in a schema of its own database,
`TestPostgresExtensionSchemasRefused`,
`TestPostgresStateTablesAreNamedInTheTargetSchema` and the command
line's `TestExtensionSchemaCommands` and `TestJobWithExtensionSchemas`),
run only there.
`TestCompilerVectors` applies every case under `testdata/plans` and skips
while there is none; on D1 it skips a case with a step that turns foreign
keys off.

`TestRealD1` applies a chain with a rebuild of a referenced table to a
real D1 database, and checks the referencing rows survive. It runs only
with `SUPERSCHEMATIC_MIGRATE_TEST_D1_URL` set to the database's `d1://`
URL and `CLOUDFLARE_API_TOKEN` to a token that may edit it. The database
is scratch: the test drops the tables `customer`, `order`, `audit` and the
runner's before it starts.

```sh
SUPERSCHEMATIC_MIGRATE_TEST_D1_URL=d1://<account id>/<database id> CLOUDFLARE_API_TOKEN=... \
  go test -run TestRealD1 -v .
```
`go test -run TestFixturesAreSealed -seal` rewrites the `from`, `to`,
`expanded` and `hash` of the hand-written plans after an edit.
