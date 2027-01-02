---
title: Runtime mode
description: Run schemas that change while the environment runs, with each type in the table a build writes for it. A publish plans the migration from the model the database recorded, refuses what you did not allow, and applies it through the migration runner.
sidebar:
  order: 6.6
---

Runtime mode is for an environment that cannot generate and compile code,
such as a hosted builder whose schemas a person or an agent edits while it
runs. A change has to take effect with no generator, no compiler of the
generated code and no CI between the edit and the running app. The rows
matter, so each type lives in its own table.

It is one of three modes
([D117](https://github.com/parable-work/superschematic/issues/590)):

| Mode | Rows live in | A schema change is |
|------|--------------|--------------------|
| [development](/superschematic/guides/development-mode/) | fixed tables, each row's fields one JSON column | a publish that writes rows and takes effect at once |
| runtime | the type's own table, as a build writes it | a publish that plans DDL and applies it |
| compiled | the type's own table | a migration plan a deploy applies |

The schemas are the same in all three. A runtime database cannot be told
from a compiled project's: its tables are the ones sqlgen writes for the
same classes, so a project moves on to compiled with no data migration.

## What is built

Runtime mode is the Rust crate `superschematic-rules-runtime` in the
engine's Cargo workspace, `runtime/engine/rust`. It serves the same
request handler as development mode, `superschematic-rules-handler`, over
a SQLite file or, with its `postgres` feature, a Postgres database. A
publish's plan runs in process by default, or in a job on another
machine, as gcp's migration job runs a deploy's (see
[A runner that is a job](#a-runner-that-is-a-job)).

The environment carries two binaries and nothing else of the toolchain:

- `superschematic`, whose planner a publish runs (`migrate plan
  --request`). It reads the documents and plans with sqlgen's model and
  D27's diff, as a build does. No generator and no language toolchain
  runs.
- `superschematic-migrate`, the Go runner, which applies a Postgres plan.
  A SQLite plan is applied in process by the Rust runner.

`Binaries` names them. By default they are `$SUPERSCHEMATIC_BIN` and
`$SUPERSCHEMATIC_MIGRATE_BIN`, else `superschematic` and
`superschematic-migrate` on `PATH`.

```rust
use serde_json::json;
use superschematic_rules::Caller;
use superschematic_rules_runtime::{Publish, Runtime};

let mut runtime = Runtime::open("tasks.db")?;   // or Runtime::postgres(url)
let documents = vec![json!({
    "name": "tasks-db", "kind": "DB",
    "types": { "Task": { "name": "Task", "role": "DBTable", "fields": [
        { "name": "title", "typeRef": { "name": "string" }, "required": true }
    ]}}
})];
runtime.publish(&Publish::of(documents))?;
let me = Caller::new("alice", Vec::<String>::new());
let task = runtime.answer(&me, &json!({
    "kind": "create", "type": "Task", "data": { "title": "Sand the desk" }
}))?;
```

## Schemas

A publish takes the database's schema documents whole: every document of
one DB service, each as `superschematic format --to=json` writes it. A
model is a database's, not a type's, so you cannot publish one type on its
own, and two tables that refer to each other arrive together. The
handler's `define` and its `publish` of one type are refused in runtime
mode.

Each table the documents define is a type the handler serves. Its fields,
relations, unique fields and behaviors read as they do in development
mode. Its rows live in its table: a field is a column, a relation a
foreign key, a behavior's fields columns of the table, and its
collections sub-tables beside it.

A table may declare
[`@audience`](/superschematic/guides/api-routes/#a-tables-audience), and
the handler holds each of its rows to it (see
[Rows only some callers see](#rows-only-some-callers-see)). It may declare
`@searchable`, `@references` and `@attachments` too (see
[Search](#search) and [References and files](#references-and-files)).

Development mode's General documents publish as they are, each an
instance type and its behaviors. They publish as the tables `format
--to=ts` writes them as: each instance type a table, keyed by `id` where
it marks no key, its Workflow the field `status: Workflow<{ ... }>`, and
its other behaviors ones the table implements
([General documents](/superschematic/reference/migrations/#general-documents)).
The documents become one DB service's: `Publish::service` names it, else
it is the name they share. So `examples/engine-notes`' schema publishes as
the service `notes`, and `engine-jobs`' three as the service you name:

```rust
runtime.publish(&Publish::of(documents).service("jobs-db"))?;
```

The record keeps the documents as published, and the handler reads them
as development mode does, so a type's fields, uses and operations are the
same in both modes. A config names the Workflow as its field, `status`,
in both: a Reactions change of `status` and a Reactions `status` of
`status`. Lowering rewrites no config, and the qualified `Workflow.status`
and the use `Workflow` are refused in development mode as in the plan.
A `@display` that labels the Workflow's states and transitions, or lists
`Workflow.status` among its summary fields, publishes on the table, and
Rollups' `Workflow.status` reads the field.

## A publish is a migration

A publish does five things:

1. It reads the model the database recorded, from the runner's state
   table (`superschematic_schema_state`).
2. It asks the planner for the plan from that model to the documents'
   model, and for the layout document the handler serves the tables
   through. A database's first plan starts from an empty database.
3. It refuses a plan whose `from` is not the recorded model, with both
   models named (`409 conflict`, class `PlanBaselineError`), and a plan
   with a `destructive` or `data-dependent` hazard the publish does not
   allow (`incompatible_change`, class `PlanHazardError`), with each
   hazard's id. It also asks each behavior whether its config may change
   (see [A behavior's config](#a-behaviors-config)).
4. The environment's runner applies the plan, expand and contract back to
   back, never over a serving connection: the Rust runner on a connection
   of its own to a SQLite file, `superschematic-migrate apply --plan -`
   beside a Postgres database, or a job.
5. The runner records the documents and the layout next to the model, in
   `superschematic_runtime`, one row per database, in the transaction
   that finishes the plan (`apply --record`). No server reads the plan's
   model before the layout it serves the new tables through.

A rename reads as a drop and an add until the publish says otherwise.
Name the renames you mean, as `--rename` takes them, and the plan renames
the column in place and keeps its values:

```rust
runtime.publish(&Publish::of(documents).rename("task.title=task.summary"))?;
```

A drop deletes data, so it is refused until you allow its hazard by its
id:

```rust
runtime.publish(&Publish::of(documents).allow("destructive:table/task/column/estimate"))?;
```

A compatibility hazard (`compat`) is never refused. No server built
against the old columns is left running: the handler reads its layout
from the record, not from generated code.

A platform that cannot spawn the planner, a Worker say, has the plan made
where the compiler is, by a CLI or the platform's own service, and sends
it with the schemas in `planned`, beside its layout. The publish holds it
to the database it meets as it holds its own plans, and holds what the
schemas' formulas and derivations read of other tables to the compiler's
rules itself.

### A behavior's config

The rows of a table were written under the config its behaviors had. So
a publish asks each behavior's own rule before it changes that config,
for every type the database already holds (#1320):

- A behavior whose config the documents change is asked, whether its
  table holds rows or not.
- A behavior the documents add to a type, or take off one, is asked only
  when the table holds a row.
- A behavior with no rule of its own allows no change of its config, and
  neither joins nor leaves a table with rows. Checklist, Evidence,
  ExternalAction, Moderation and Waitlist have none.

[Formulas](/superschematic/guides/formulas/) allows any change.
[Ordered](/superschematic/guides/ordered/#change-the-config) joins and
leaves a table with rows, and keeps `within` while the table has rows.
[Tree](/superschematic/guides/tree/#change-the-config) does the same with
`parent`.
A [declarative behavior](/superschematic/reference/declarative-behaviors/#a-config-change)
says its rule in `configChange`.

A change a rule refuses refuses the publish whole
(`409 incompatible_change`, class `PlanConfigChangeError`), whether its plan
has steps or none, and nothing is applied. Each change is listed with the
type, the behavior, both configs and the rule's reason:

```json
{
  "code": "incompatible_change",
  "class": "PlanConfigChangeError",
  "message": "the publish makes config changes a behavior's rule refuses: behavior Ordered on field rank of type Row cannot change its config from {\"within\":\"sheet\"} to {}: the instances hold positions within sheet, which stays while there are instances: within the whole table two of them may hold one position",
  "details": { "changes": [{ "path": "Row.behaviors.rank", "message": "behavior Ordered on field rank of type Row cannot change its config from ..." }] }
}
```

A plan of the same documents answers the same refusal, so ask for the
plan to find out before you publish. No hazard id allows such a change.
[Development mode](/superschematic/guides/development-mode/#publishing-with-no-compatibility-rule)
asks no behavior: its publish has no compatibility rule.

A type the publish renames is asked about as the type it was. The table
that keeps the rows says which type that is: a rename the publish names
(`line=item`), a table name the renamed type keeps, or a table the plan
renames under the type's own name. So a rename with a change of config is
refused or allowed as that change is with no rename, and the refusal
names the type's new name. A table the documents drop and add under
another name, with no rename named, is another table.

A renamed column is not followed into a config that names its field.
Formulas allows that change, and `stale` lists the renamed formula field
and the fields that read a renamed input. Ordered refuses it for its
`within` while the table has rows, and a behavior with no rule refuses it
always.

### A publish that migrates nothing

A change of what a behavior is configured with changes no table: the
function a [formula](/superschematic/guides/formulas/) names, say, or its
`revision`. The planner answers such documents with a plan of no step,
from the model the database is at to the same model. The server then
skips steps 4 and 5. It writes the documents, the layout and each type's
next version to `superschematic_runtime` in one transaction, with no
runner, and answers `"migrated": false`. A server whose runner is a job
starts no execution for it. Where the server's database role may not
write the record, the runner applies the plan as any other, and the
answer is `"migrated": true`. Each behavior's rule for its config is
asked first, as it is for a plan with steps.

If another publish is recorded while this one is checked, this one is
refused (`409 conflict`, class `PlanBaselineError`). Publish again.

A plan and a publish also answer what moves besides the tables:

```json
{
  "steps": [],
  "changed": ["Line"],
  "stale": [
    { "type": "Line", "use": "Formulas", "fields": ["subtotal"], "rows": 1204 }
  ]
}
```

`changed` lists the types whose definition differs from the recorded
one. `stale` lists what each behavior says its config's change makes
stale, by type and use, and how many rows the table holds. A type the
publish renames is listed under its new name.
Formulas names the formula fields whose formula the documents add or
change: every row holds such a field stale after the publish. Ask for the
plan to read the count before you publish, and
[try the draft on a few rows](#try-a-draft-on-rows) to read what it
computes.

### Formulas that give their source

A [formula](/superschematic/guides/formulas/#give-a-formula-its-source)
may give its function's source in place of a name. A server runs one
when it is given an evaluator:

```rust
let evaluator = std::sync::Arc::new(superschematic_formulas::Evaluator::new()?);
let runtime = Runtime::postgres(url)?.with_formulas(evaluator);
```

- **A publish checks each source** the documents give. One that does not
  compile, is not a function, or
  [does not fit the types of its fields](/superschematic/guides/formulas/#check-a-source-against-its-fields)
  refuses the publish and its plan, with the field, the line and the
  column. The planner checks the types. One older than the check leaves
  them unchecked.
- **A write settles the row** in its own transaction, as the server's
  runner with the permission the config names.
- **A publish answers first**, and the server that made it then computes
  the rows of each changed type again, a page of 100 rows each time it
  runs its queues, each row in a transaction of its own. Requests and
  other changes run between the pages.
- **A server that follows a publish** reads the source in the same
  transaction as the row. It never settles by the old one.
- **A server with no evaluator** refuses to publish a source, and serves
  no database whose published types give one. Give every server of the
  environment one before the first such publish.

What is left to compute is kept in the server's memory. If the server
stops before it is done, a row that is left is computed at its next
write, or by `runtime.recalculate(namespace, type)`, which goes through a
type's rows again. `runtime.is_recalculating(namespace)` says whether
pages are left.

### Try a draft on rows

A plan computes a few rows with the sources its documents give, before
anything is published. Give it `sample`, the number of rows of each type,
from 1 to 20:

```json
{"kind": "plan", "documents": [ ... ], "sample": 2}
```

Each `stale` entry whose formulas give a source, or read one that does,
then has `samples`:

```json
{
  "type": "Line", "use": "Formulas", "fields": ["subtotal"], "rows": 1204,
  "samples": [
    { "key": "1BvX...", "fields": {
        "subtotal": { "value": 54, "was": 27 },
        "total": { "value": 59, "was": 32 } } },
    { "key": "1CqP...", "fields": {
        "subtotal": { "error": { "class": "threw", "message": "Error: no price" } },
        "total": { "error": { "class": "input", "message": "subtotal, which it reads, failed", "input": "subtotal" } } } }
  ]
}
```

- **The rows** are the first in key order that a list by the plan's
  caller answers. A deleted row is not among them. A caller who may not
  list the type gets the entry without `samples`.
- **A row is settled as a write settles it**, by the same core and
  evaluator, in dependency order: a formula that reads another draft
  formula reads the draft's value. `value` is what the draft computes, and
  `was` is what the row holds now, absent when it holds none. `error` is
  the error a settle records.
- **What a formula reads of other rows** is what they hold now. Only the
  row before is read as the sample computed it, when it is in the sample.
  A running total over a longer list adds to the total the row before
  holds.
- **A field a settle would not compute here is left out**: one that names
  a function, one that waits on such a field, one a person typed over, and
  one the row already holds as the draft's own formula settled it.
- **A field that reads what the caller may not is left out**, with its
  error, and so is each field computed from it: a type the access policy
  refuses the caller, a row whose `@audience` does not hold the caller,
  and a `Secret<T>` or an `Encrypted<T>` field.
- **A plan that changes the type's table**, or a table its formulas read,
  cannot run the draft before it is applied. The entry then has
  `samplesSkipped`, the reason, in place of `samples`.

Nothing is written: no row, version, event, message or deadline. The plan
begins no transaction and takes no lock of the database for a sample, so
other servers go on writing. This server answers its next request once the
plan is done, and the evaluator bounds each call. A `sample` that is no
whole number from 1 to 20 is refused with 400, and so is a publish given
one.

## Every server follows a publish

Each request reads, in its own transaction, the model the database is
at and the versions its record holds. When either has moved since the
last request, it reads the record again. So every server of the
environment follows a publish, whichever server made it, with no
restart, and that includes a publish that moved no model.

- A request holds the database's one writer from its start: `BEGIN
  IMMEDIATE` on SQLite, and on Postgres an advisory lock that a publish
  in process holds too. On Postgres a request waits while such a publish
  runs, then reads the new layout. A publish whose runner is a job holds
  no lock: the plan in progress, which the runner records before its
  first step, keeps the requests off.
- A plan in progress serves no request. A request that meets one, as a
  server in another process can between the runner's steps on SQLite, is
  refused as `busy`.
- A step that fails, such as a `data-dependent` step you allowed over rows
  that violate it, stops the publish. The plan stays in progress, and the
  database serves no request until a publish of the same documents
  resumes it, once the rows are fixed. When it changed nothing, because the
  rows refused its first step, a publish of other documents may take its
  place.

## Secret fields

A row is answered without its `Secret<T>` and `Encrypted<T>` fields, and no
filter, sort, group, measure or lookup takes one, as in development mode
([Secret fields](/superschematic/guides/development-mode/#secret-fields)).
The column holds the value, so code that needs it reads the table.

## Lists, unique fields and relations in SQL

Development mode answers a list, a unique field and a relation from every
row of the type. Runtime mode asks the type's table in a query of its own
for each, with the same answers:

- A list's filter is the ORMs' grammar: an operation per field (`eq`,
  `ne`, `in`, `notIn`, `ilike`, `gt`, `gte`, `lt`, `lte`, `between`,
  `isNull`), a member named for a to-one relation holding the target's
  filter, `allOf`, `anyOf` and the query string's `$query`. It becomes the
  query's condition, a relation's as an `EXISTS` over the target's table.
- A sort orders by its fields, a field with no value last in either
  direction, then by the key in the first field's direction. A page is the
  rows after the cursor's sort values and key, and one row past it says
  whether more follow.
- A unique field's check reads the rows that hold its values, under a
  partial unique index's `where` too, and a delete reads the rows each
  relation into the type reaches.
- A behavior's read of other rows, a relation's linked row, the rows that
  hold a value, a page of rows or whether any row matches (Dependencies'
  blockers, Pool's members), is a query of its own too (#590), not a read
  of every row of the type.
- An [aggregate](/superschematic/guides/development-mode/#groups-and-totals)
  is one `GROUP BY` over the rows the filter keeps (#1318): each key as
  its column compares, a bucket as the day, the week or the month of the
  wall time in the request's zone, the measures folded by the database,
  and a page as the groups after the cursor's keys. The bucket is the
  handler's own on SQLite, a function the connection registers.
- A [lookup](/superschematic/guides/development-mode/#lookups) is the
  read a unique field's check makes: the rows that hold the key's values
  (#1315). Each column is compared as it is, so the unique index answers
  it and the table is not scanned.

A value compares as its column does in either database: an instant by its
time, a UUID by its value, a number by its value, and text by code point,
under the `C` collation on Postgres. A value that is not of the field's
kind matches nothing, and `ne` and `notIn` keep a row whose field holds no
value. `ilike` is the handler's own on SQLite, a function the connection
registers. A cursor whose values are not of their fields' kinds is
refused, in either mode.

## Soft deletes

A table with a `deletedAt` field is soft-deletable, as a build's is. It
serves its live rows alone: a get, a list, a filter through a relation, a
unique field's check and an update find no row whose `deletedAt` holds a
time. A delete stamps `deletedAt` with the database's clock and moves the
row's version on, and keeps its sub-table rows, as the compiled adapter
does. It reaches no row that points at it, since a foreign key fires on a
delete and not on an update. A create of a deleted row's key is a
`conflict`, and a relation to it is refused as a row that does not exist.

A behavior may take more rows of the type along with a delete. They are
stamped with the same time, in the same transaction, and the answer's
`deleted` names the ones the caller may read (#1360).

A restore clears the stamp and brings back the row with what its delete
took along. Over HTTP it is `POST .../instances/{id}/restore`, in a batch
an item of kind `restore`, and over MCP `<type>_restore_deleted`. It takes
an optional merge patch of the row's own fields, for a unique value
another row took since, and answers the restored row. It is held to what
an update is: the access policy, the type's validation, its unique fields
and its relations. A live row, a row purged since and a key no row holds
are `not_found`.

A list with `?deleted=true` answers the deleted rows in place of the live
ones, the last deleted first unless it is given a sort. A row another
row's delete took along is not listed: the row it went with stands for
it.

Development mode keeps no deleted row, whatever the type declares. A
delete there is for good, a restore is `not_found` and the list of
deleted rows is empty.

## Rows only some callers see

A type whose table declares
[`@audience`](/superschematic/guides/api-routes/#a-tables-audience) gives
each row who may read it, comment on it and change it, by the rule a
compiled server keeps (#1325). The access policy decides first, for the
type, and the audience then narrows it to the caller's rows. Its
decorator reads the same in both modes: `inheritFrom`, `default`,
`agents`, [`levels`](/superschematic/guides/api-routes/#read-comment-edit),
`sharePermission` and `operationLevels`.

The plan writes the columns, indexes and triggers a build writes, and the
database resolves each row's audience, through its parents where it
inherits. A publish that gives a table with rows an audience, or changes
one, resolves every row in the plan's own steps, as a migration does.

An audience that names a
[`queue`](/superschematic/guides/api-routes/#a-parent-with-very-many-children)
is passed down after the parent's write, as a compiled server's worker
passes it down: the [background](#the-background) takes the queue's
messages and resolves each parent's rows 500 at a time, each batch a
transaction. Until it has run, a page keeps the audience it had. A folder
made private shows its pages to whom it showed them, and one made public
hides them, in a read of one row, a list and a count alike. A host that
drains after each request, the default, closes that window before it
answers the write, as far as [one request's background](#the-background)
reaches.

- **Reads.** A get, a lookup, a list, an aggregate, a filter through a
  relation and the values a behavior computes answer the rows the caller
  may read. A list, a lookup and an aggregate are held in their query, so
  a page is full and a count counts no other row. A row the caller may
  not read is the `404` of a key no row holds.
- **Writes.** Whoever reads a row of a table without levels may write it.
  On a table with levels an update, a delete or a restore needs the last
  one, and a behavior's operation the level its declaration or
  `operationLevels` gives. A caller who reads the row and lacks the
  level is answered `403 forbidden`, with the level in `details.needs`.
  Changing whom a row is shared with, its owner included, needs its
  owner or an editor who holds `sharePermission`, and is otherwise a
  `403` whose `details.needs` is `share`.
- **Relations.** A write that points a row at one its caller may not read
  is refused as one that points at no row. A create under the row an
  audience inherits from, and a move there, need that row's last level.
- **What a refusal names.** A unique key held by a row the caller may not
  read is a `conflict` that names the fields and not the row. A delete
  that such a row restricts does not name it, and the answer to a delete
  leaves out the rows it took with it that the caller could not read.
- **Operations of the table.** They read the caller's rows, and a row one
  writes must be a row the caller may write. An operation of the
  namespace reads the caller's rows too. One that writes is refused to
  every caller but `system` where a type that composes its behavior
  declares an audience.
- **Events and signals.** A page and a stream carry the events of rows
  the caller may read as the rows stand at the read, and none of a row
  that is gone. `next`, `more` and `after=head` count those alone. A
  cursor is a place in the whole queue, so a gap between two says that
  the queue holds events of other rows, and no more. A signal reaches the
  streams of callers who may read its row.

`effectiveAudience`, `effectiveAgents` and the later levels' lists are
the database's. `describe` marks them `readOnly`, the tools' inputs leave
them out, and a write that gives one changes nothing.

### Who the caller is

An audience names principals by their UUIDs, so what the host passes as
the `Caller` decides which rows it reads:

- `subject` is the caller's own id. One that is no UUID, such as a
  service's name, is named by no audience: it reads the rows everyone may
  and no other. Give a service that must read more a UUID and name it in
  the rows, or a team's.
- `teams` lists the ids of the teams it belongs to. Runtime mode resolves
  no [team](/superschematic/guides/api-routes/#teams), since it runs no
  authenticator. Your host reads them, teams of teams included, when it
  builds the caller:

  ```rust
  let caller = Caller::new(user_id, permissions).in_teams(team_ids);
  ```

- `kind` says whether it is an `agent`. An agent run also holds what its
  `acting_for` holds, as far as each row's agent access goes. Set it from
  what your host verified. An `Acting-For` header that names a subject
  the host did not is refused to an agent run without the permission
  `actFor`, in a namespace where a type declares an audience.
- `kind` is also `guest`, for someone outside the organisation, and `link`,
  for a share link with nobody signed in. `everyone` is every member, and
  neither of these ([Public rows, guests and share
  links](#public-rows-guests-and-share-links)).
- The background's own caller, `system`, runs the deadlines and the
  change queue and reads and writes every row, as a compiled server's
  jobs do. Authenticate no caller under that name.

An owner is the type's own field, `createdBy` unless the decorator names
another. A create that gives no `createdBy` stamps the caller's subject.
One that names another principal gives the row away.

### Public rows, guests and share links

An `@audience` with `public` or `links` publishes too (#1360), and its rows
are read as a compiled server reads them
([Sharing](/superschematic/guides/sharing/)). Your host does what a
compiled server's authenticator and `/sharing` routes do:

- It makes the share links, and finds the ones a request carries. Put each
  one's id among the caller's `teams`, whoever is signed in. For a request
  with a link and nobody signed in, give a caller of the kind `link`.
- It marks a guest with the kind `guest`, and an agent run that acts for
  one with `acting_for_kind`.
- It gives every request a `subject`, a visitor's to a public page too.

A caller of the kind `link` reads only the types whose audience has
`links`. It changes no row's own fields, whatever level the link has,
since everyone who holds the link is one caller.

### What is refused

[Development mode](/superschematic/guides/development-mode/) takes no type
with an audience: it keeps rows in JSON columns, where no trigger resolves
one. Add the decorator when you publish to runtime mode. A [move with
rows](#from-development-mode-with-its-rows) gives each row the
declaration's default, or the audience its own `audience` and
`audienceNamed` fields give.

## Search

A publish takes a [`@searchable`](/superschematic/guides/database-tables/#search-across-tables)
table (#1325). Its plan writes the index, the triggers and the queue a
build writes, on Postgres and SQLite, and the server searches the index
with a build's own statements:

| Request | Route | Tool |
|---------|-------|------|
| `{"kind": "search", "q", "tables"?, "scope"?, "limit"?, "offset"?}` | `GET /namespaces/{namespace}/search?q&tables&scope&limit&offset` | `search` |

It answers what `search_tables` answers in a compiled server: the hits,
best first, each with its `table`, `key`, `title`, the text that `matched`,
a `snippet` and its `place`, then the `total` and whether there are `more`.
A list in the query string is comma-separated or repeated. Runtime mode
re-ranks by no embedding.

- **Who finds a row.** A hit is a read of its row. A type the
  [access policy](/superschematic/guides/development-mode/#the-access-policy)
  refuses the caller is left out, and the statement itself reads each row:
  it is there, it is live, and its audience lets the caller in, as the row
  holds it and not as the index copied it. So the total, the places and
  the pages count no other row, and a change of an audience holds at once.
- **What is not indexed yet.** The index follows a row's text once the
  [background](#the-background) has taken its message. Until then the row
  is found by the text it had, and only where its type has no audience, or
  by `system`: a caller an audience holds is not given it, since the index
  may still hold text from before the row was shared.
- **Rows that are there already.** A table with rows that becomes
  searchable is indexed by the background, 20 rows of each table a round,
  where a build asks you to call `reindex_search`. One searched by other
  fields is indexed again the same way, and found by its old text
  meanwhile. `Runtime::reindex_search_in` has every row of a namespace
  indexed again.

A `@searchable` table that is `@tenantScoped` is refused at the publish,
since a caller of runtime mode names no tenant.

## References and files

A publish takes [`@references`](/superschematic/guides/database-tables/#references-and-files-on-any-row)
and `@attachments` (#1325). Its plan writes the sub-tables, the triggers
and the queues a build writes, on Postgres and SQLite, and the server runs
a build's own statements over them. Each request is a route below
`/namespaces/{namespace}/schemas/{type}/instances/{id}`, or a request with
the route's members beside its `type` and `id`:

| Request | Route | Members | Tool |
|---------|-------|---------|------|
| `references` | `GET .../references` | | `<type>_references` |
| `addReference` | `POST .../references` | `to` (`{table, key}`), `role` | `<type>_add_reference` |
| `removeReference` | `POST .../references/remove` | `to`, `role`; no `role` removes every role | |
| `backlinks` | `GET .../backlinks?limit` | `limit` | `<type>_backlinks` |
| `attachments` | `GET .../files` | | `<type>_attachments` |
| `beginUpload` | `POST .../files` | `name`, `mediaType`, `size`, `sha256`, `caption` | |
| `completeUpload` | `POST .../files/{file}/complete` | `file` | |
| `download` | `GET .../files/{file}` | `file` | |
| `captionAttachment` | `PATCH .../files/{file}` | `file`, `caption` | |
| `fileAttachment` | `POST .../files/{file}/file` | `file`, `to`, `move`, `role` | |
| `removeAttachment` | `DELETE .../files/{file}` | `file` | |

They answer what a build's
[`@rowFeatureOperations`](/superschematic/guides/api-routes/#a-tables-references-and-files)
answer, and a rule of the declaration's is a 422 whose `code` is the
rule's (`table_not_allowed`, `too_many`, `media_type`, `row_full`,
`mismatch` and the rest). A build's `mentions` and `access` have no route
here.

- **Who reads and who writes.** The access policy answers for the row's
  type first, and then the row's audience. Listing is a read of the row.
  Adding and removing are a write of it, which needs the type's last
  level. Filing a file writes the row it is of and the row it goes to.
- **What is left out.** A reference to a row the caller may not read, and
  a backlink from one, are left out, whether the policy refuses the type
  or the audience the row. Only the owner of a row whose audience is not
  everyone is told how many backlinks are `hidden`, and nothing else of
  them. A type the policy refuses the caller is no table a reference may
  point at. A file's `filedFrom` is given to who reads the row it names.
- **When a target goes.** Its delete clears the references to it, and
  each is an event of the row that held it: `use` is `references`, `kind`
  is `cleared`, and the payload has `to` and `role`. A caller is given it
  when it reads that row and the policy lets it read the type of the row
  deleted. Where that type has an audience, only `system` is, since no row
  is left to say whom it was shared with.

### The files' bucket

The host passes in the bucket its rows' files are kept in, any
`Bucket` of the Rust HTTP runtime:

```rust
use superschematic_rules_runtime::{bucket, Runtime};

let files = bucket::open(&connection)?; // or your own Arc<dyn Bucket>
let mut runtime = Runtime::open("shop.db")?.with_bucket(files);
```

A publish that declares `@attachments` is refused on a server with no
bucket, and names the types. Every server that serves the files needs one.
All its objects are below `attachments/`, those of every namespace.

- **An upload** is a pending file and a URL the browser PUTs the bytes to.
  `completeUpload` reads the object back from the bucket and holds what is
  there to the size, the SHA-256 and the media type the upload declared.
  The file is ready only then, and one whose bytes differ is removed.
- **A URL** is for one method of one object, and works for 15 minutes.
  A caller asks for it as a read or a write of the row. An audience that
  narrows afterwards holds the next request at once, and leaves a URL
  given before working until it expires.
- **An object goes** once no file names it: the background deletes it
  after a file is removed or its row deleted, and after an upload that was
  never completed, an hour after its URL expired. This runs in `run_due`
  alone and not after a request, so call `run_due` from a loop of your own.
  A publish that drops `@attachments` leaves the objects in the bucket, as
  a build's migration does.

The server asks the bucket while it serves other requests, and holds the
caller to the row again once the bytes are read.

Runtime mode runs no file processor. A publish with `derivatives`,
`sanitize.stripExif` or `sanitize.canonicalizeMp4` is refused, no text is
read from a file, and none has a preview. The bucket is a plain one, not
a content-addressed one (D142). As for a search, a `@tenantScoped` table
with either decorator is refused.

## A runner that is a job

On a platform whose migration runner is a job, such as gcp's migration
job (D46), a publish gives its plan to a `JobRunner` in place of applying
it in process:

```rust
use std::time::Duration;
use superschematic_rules_runtime::{Directory, JobDatabase, JobRunner, ProcessLaunch, Runtime};

let jobs = JobRunner::new(
    Directory("/var/lib/runtime/bucket".into()),          // where the job reads its documents
    ProcessLaunch { migrate: "superschematic-migrate".into() },
    JobDatabase::Url("postgres://migrator@db/tasks".into()), // how the job reaches the database
)
.with_servers(["tasks-api"])                               // the servers' database roles
.with_wait(Duration::from_secs(600), Duration::from_secs(2));
let mut runtime = Runtime::postgres("postgres://tasks-api@db/tasks")?.with_plan_runner(jobs);
```

1. The publish checks its plan as it does in process, then writes three
   documents into the job's store, under
   `superschematic/migrations/runtime/<service>/<plan hash>/`: the plan,
   its record, and a job document that names both beside it, the
   database, and the servers' roles. The plan never goes on stdin.
2. It starts an execution of the job (`Launch`), which runs
   `superschematic-migrate job --job <reference>`.
3. It polls the model the database records until it is the plan's `to`,
   with no plan in progress and the publish's record, or until the
   execution reports a failure, which the publish returns with the
   runner's own error line, or until the wait's timeout, which it returns
   as `busy` (`PlanTimeoutError`). It holds no lock while it waits.

The job writes the record, and gives each server role its privileges on
the plan's new tables, in the transaction that finishes the plan. A
server that follows the publish may already read and write them.

A [plan of no step](#a-publish-that-migrates-nothing) starts no job when
the server's role may write `superschematic_runtime`. The grants
`with_servers` gives let a server read that table and not write it
([Server roles](#server-roles)), so there the job still takes the plan.

`JobStore`, `Launch` and `Execution` are the platform's half. `Directory`
and `ProcessLaunch` keep the documents in a directory and run the job as a
process of the same machine. On gcp, `extensions/gcp`'s `RunRuntimeJob`
uploads such a directory to the state bucket and runs an execution of the
stack's migration job with it, reporting the runner's error from Cloud
Logging when it fails.

## Server roles

A server never runs DDL. On Postgres the job connects as the migrator,
which owns the tables, and gives each server role D46's grants: USAGE on
the schema, SELECT, INSERT, UPDATE and DELETE on the tables, and USAGE and
SELECT on the sequences. With them it gives SELECT alone on the runner's
state table and on `superschematic_runtime`, which a server reads to
follow a publish (`readState` in the job document). A role the job no
longer lists loses them. A server whose role may not create tables opens
a database no publish has reached yet, and reads its record once the
first job writes it.

## The plan as a route and a tool

`Runtime::plan` answers what a publish would apply, without applying it:
the service, the models it goes from and to, each step in order with its
phase, operation, subject, statements and hazards, every hazard, the ids
of those a publish refuses, and whether it applies as asked.

`Runtime::answer` takes a request as JSON, as a route or a tool hands it
over. `{"kind": "plan", ...}` and `{"kind": "publish", ...}` take a
publish's members (`documents`, `renames`, `allow`, `planned`), a plan
also takes `sample`, which
[tries its formulas on rows](#try-a-draft-on-rows), and every other kind
is the handler's request. `superschematic_rules_runtime::tools()`
lists the `plan` and `publish` tools with their input schemas, for an MCP
server to list beside the handler's. Over HTTP, `Runtime::http` mounts
`POST /namespaces/{namespace}/plan`, `POST /namespaces/{namespace}/publish`,
and the handler's `/namespaces/{namespace}/...` routes (defaulting to
`default`; any valid 1 to 128 character ASCII namespace is isolated per
namespace, and invalid namespaces are refused with `400 bad_request`).

```json
{"kind": "plan", "documents": [ ... ], "renames": ["task.title=task.summary"]}
```

A [batch](/superschematic/guides/development-mode/#batches) is among
them: `POST /namespaces/{namespace}/batch` and the `batch` tool apply
several writes of rows in the request's one database transaction, each
item's statements run before the next item reads, and an item refused
rolls the transaction back.

The host asks an access policy before each request, as development mode
does, in the same JSON (`Runtime::with_policy`,
[The access policy](/superschematic/guides/development-mode/#the-access-policy)),
and stamps `createdBy` and `deletedBy` where a type declares them
(#590). With the `server` feature, `superschematic_rules_runtime::server::router(runtime,
options)` is an axum router over the same routes, with the event and
signal stream as server-sent events and the MCP endpoint, whose tools
are the caller's live types' beside `plan` and `publish`. A tool that
asks runs only once the person confirms the call, as in
[development mode](/superschematic/guides/development-mode/#confirming-a-tool-that-asks).
The tools carry the core's invocation policy, or an extension's that the
host gives with `Runtime::with_invocation_policy`; `plan` and `publish`
take its default.
The server's key is drawn when it starts and its claims kept in its
process, so servers that share a database pass one key and a shared store
with `Options::with_confirmations`.

## The tables

The plan writes the tables a build writes, and the runner keeps its two
state tables beside them. Runtime mode adds one table of its own:

| Table | What it holds |
|-------|---------------|
| `superschematic_schema_state` | the runner's: the model the database is at, and the plan in progress |
| `superschematic_migrations` | the runner's: the log of each plan's steps |
| `superschematic_runtime` | the documents of the last publish, the layout document the planner wrote for them, each type's version and the model they belong to, which the runner writes with the plan's last step |

`superschematic_runtime` stays when the database moves to compiled mode
(see below). No compiled server reads it, and no plan of a build drops it,
since it is not in a build's model. It says which publish the tables came
from, and `superschematic-migrate record` still prints it.

A behavior's queues are the build's too. A table whose writes its
behaviors hear has a change trigger, which writes each write to its
change queue.

### The background

The host runs the background after each request, or when you call
`run_due` with `Drain::WhenAsked`. It runs the change queue and the
deadlines due, and then what a build's generated workers run (#1325):

| Queue | What its messages do |
|-------|----------------------|
| an `@audience`'s `queue` | resolve the rows below a parent whose audience changed |
| a `@searchable`'s `queue` | write a row's part of the search index, or delete it with the row |
| an `@attachments`' `released` | delete an object of the bucket no file names, in `run_due` alone |

A `@references` table's `cleared` queue is left to its readers: its
messages are the [events](#references-and-files) of the rows that held the
references, and the background takes none.

It takes these messages with a compiled worker's own statements, by the
database's clock. A message whose work fails is tried again after the
queue's backoff, and is dead once its retries are spent, so the queue's
arguments mean what they mean in a build. Several servers share a queue,
and any of them may take a message.

A request is answered once its background has run, which takes at most
five rounds of these queues, 20 messages of each a round. What is left
waits for the next request or for `run_due`, which runs until nothing is
due. The changes and the deadlines due run again between two pieces of
this work, each batch of 500 rows among them, so a long one holds up
neither. Where one parent has very many rows, drain when asked and call
`run_due` from a loop of your own: a message that has started is
finished.

## Beside a build's tables

One database can hold both kinds of table: those a build made, whose
operations a person wrote, and those of the types people publish while it
runs (#1325). In a workspace the pages may be a compiled table and each
team's record types published ones, where a record belongs to a page.

Each of the two services keeps its own model and its own migrations. The
published types may point at the compiled tables, and the compiled service
knows nothing of them.

### Point at a compiled table

Give the host every schema document of the compiled service, each as
`superschematic format --to=json` writes it:

```rust
let pages: Vec<serde_json::Value> = serde_json::from_str(include_str!("pages-db.json"))?;
let mut runtime = Runtime::postgres(url)?.with_beside(pages)?;
```

A published type then names a compiled type as it names one of its own:

```json
{ "name": "Record", "role": "DBTable",
  "audience": { "owner": "owner", "inheritFrom": "page" },
  "fields": [
    { "name": "owner", "typeRef": { "name": "Identity.UUID" }, "required": true },
    { "name": "title", "typeRef": { "name": "string" }, "required": true },
    { "name": "page", "typeRef": { "name": "Page" }, "required": true,
      "relation": { "type": "Page", "onDelete": "CASCADE" } }
  ] }
```

It may point at one in three ways:

| Member | What the publish makes |
|--------|------------------------|
| a to-one or a many-to-many relation | a foreign key from the published table, with the `onDelete` you give |
| an `@audience`'s `inheritFrom` | the key, and a trigger on the compiled table that passes its audience on |
| a table that `@references` lists | a trigger on the compiled table that clears the references to a deleted row |

- **Deploy first.** The compiled service's deploy comes before the publish
  that points at it, and the documents are those of the deployed version.
  A publish of any other is refused, and says so.
- **Only the publishing host needs the documents.** A server that only
  serves reads what it needs from the record. No request can name them.
- **An inherited audience agrees with its parent.** Give the published type
  the same `levels`, `public` and `links` as the compiled one. `links`
  then names the compiled service's class of share links.
- **A `@references` without a list** covers the published service's own
  tables. Name a compiled type to have it covered.

The plan refuses, by name, what a publish could not keep true:

- a behavior, a formula or a derived field that reads a compiled row, since
  nothing tells the runtime when that row changes;
- a list of compiled rows whose table would have to hold the published
  type's key;
- a relation to a `@tenantScoped` table, since a caller of runtime mode
  names no tenant;
- a type, a table or an index that has the name of one of the other
  service's.

The published types have a search index of their own, so one search covers
one service's rows.

### What a caller reads of a compiled row

A published row points at the compiled rows its caller may read, by the
compiled type's own `@audience`. Any other row is one that is not there,
for a relation written and for a filter through one. A row the compiled
service deleted softly is not there either.

A record that inherits its page's audience has it at once. When the
compiled server changes whom a page is for, the trigger resolves the
page's records in the same transaction.

Runtime mode never writes a compiled row, and takes no request of a
compiled type but the backlinks of one row, where a published type may
reference it. Your compiled server serves the rest.

### Write to both in one transaction

A compiled Rust server can write a row of its own and a published row in
one transaction, over the database connection its repositories use:

```rust
let tx = database.transaction_with_behavior(TransactionBehavior::Immediate)?;
tx.execute("INSERT INTO invoice (id, total) VALUES ('i1', 120)", [])?;
let within = runtime.answer_within(HostTransaction::Sqlite(&tx), "", &me,
    &json!({ "kind": "create", "type": "Order", "data": { "title": "Desk" } }))?;
let order = within.response?;   // a refusal drops tx, and the invoice with it
tx.commit()?;
runtime.committed(within.after)?;
```

- `answer_within` takes a request as JSON and `request_within` a typed one.
  Neither commits. On Postgres, pass `HostTransaction::Postgres(&tx)`.
- A refused request leaves nothing of itself in the transaction, and you
  may still commit the rest.
- Call `committed` after the commit. It runs the queues and sends the
  signals. After a rollback, drop `after`.
- Ask that runtime nothing else between the first request and the commit:
  it would wait for the lock your transaction holds.
- A plan, a publish and a request for a file's bucket are refused there.

Open a SQLite transaction with `BEGIN IMMEDIATE`, on a connection with
`foreign_keys` on. A Postgres one is `READ COMMITTED`, on a multi-threaded
tokio runtime.

A server in another language has no such call. Write the compiled row
first and the published one after it, and make the second safe to repeat.

### Deploy the compiled service

Its deploys need no restart of the runtime. A column that goes, or changes
type, stops being a field of the compiled type, and a filter on it is
refused. A new one is a field from the next publish on.

A deploy that would break what is published is refused before its first
step, by the migration runner:

- one that drops, renames or retypes a column the published tables need: a
  key they point at, or an audience they inherit;
- on SQLite, one that rebuilds such a table. SQLite changes most of a table
  by making it again, and the drop would run the `onDelete` of every
  published row;
- one that makes such a table `@tenantScoped`, since a caller of runtime
  mode names no tenant;
- one that adds a table with the name of a published one.

For the first three, the refusal names the published members. Publish the
types without them, deploy, then publish them again. A publish without a
relation drops its column, so copy the keys first if you need them. For the
last, give one of the two types another name.

A deploy may also change whom its rows let in. Until the next publish, the
published types take the narrower of the two readings:

- A page that may no longer be public is its members' alone, and a share
  link opens nothing where the type no longer takes links.
- A page made public is there for a guest only after the next publish.
- Where a type gains levels it did not have, no request writes a row that
  inherits from it.

One change is not narrowed. A field the deploy makes `Secret<T>` stays one a
filter may name until the next publish.

So publish again after such a deploy, with the documents of the version you
deployed. A plan or a publish with those of another version is refused.

### Roles on Postgres

The triggers run as whoever writes the compiled row, so the two services'
roles need something of each other's tables:

| Role | Needs |
|------|-------|
| the compiled server's | `SELECT` and `UPDATE` on a published table that inherits an audience from its own; `SELECT` and `DELETE` on the references that point at it, and `INSERT` on their `cleared` queue |
| the runtime server's | `SELECT` on the compiled tables it points at, and on `superschematic_schema_state` |
| the one a publish migrates with | to own the compiled tables it points at, or hold `SELECT`, `REFERENCES` and `TRIGGER` on them |
| the one a deploy migrates with | `SELECT` on `superschematic_runtime` |

Without the last one the runner cannot see what is published. It logs that
and applies the deploy unchecked, so grant it. Without one of the compiled
server's, its write fails and changes nothing.

It is simplest to migrate both services with one role, which then owns
every table. A migration job gives the roles it names their privileges on
every table its own role owns, and takes them from every other, so name
both servers in both jobs. With a role each, the one that did not make the
runner's `superschematic_schema_state` and `superschematic_migrations` needs
`SELECT`, `INSERT` and `UPDATE` on the first, and `SELECT`, `INSERT`,
`UPDATE` and `DELETE` on the second.

### Tables that do not point at each other

The two kinds of table can also share a database with no relation between
them. Pass `with_beside` all the same: the plan then refuses a name both
services would use, and gives the published search index a table of its
own. Your host joins the rows:

- **A row in two halves.** Give the compiled row and the published one the
  same id. The compiled half holds what your operations read, and the
  published half the fields a person added.
- **Whom a row is for.** Read the compiled row as its caller first, by the
  compiled server, and ask the runtime for the published one only if it is
  there. The published type's own audience knows nothing of the other.
- **One search over both.** Read the published types' [event
  stream](/superschematic/guides/development-mode/#the-event-stream) with a worker,
  and write each row's text to a compiled `@searchable` table with the id
  of its page. A search there finds both, a moment after each change.

## Moving between modes

A project moves one way, development to runtime to compiled, and its
schemas move unchanged.

### From development mode, with its rows

A development store moves with a publish of its schemas to an empty
runtime database, whose first plan starts from an empty database.
`Runtime::publish_from` takes the store, any development store:
`superschematic-rules-dev`'s `SqliteStore` over a file, which the
TypeScript library writes too, or its `PgStore`. `superschematic-dev move`
runs it from the command line
([Moving to runtime mode](/superschematic/guides/development-mode/#moving-to-runtime-mode)).

Before moving rows, inspect the default namespace of a development SQLite
file with `superschematic-dev move --preview --db dev.db`. This reads the
file in a read-only transaction and opens no runtime database. Rust callers
can use `preview_replay(&mut dev, &declarations)` with a development store
and the Behavior declarations it uses.

The JSON report gives the row count, key and own fields for each live
type. Each entry in `reset` identifies a Behavior use whose state starts
fresh on create. Check `subRows` for revision history or messages,
`armedDeadlines` for pending deadlines, and `rowsWithHolder` for leases
with a recorded holder, including ones still awaiting expiry processing.
Shared tables are listed by name. A warning flags Blueprint creates that
can stamp child rows again. The preview runs no creates, so the actual
move still determines which rows pass validation.

```rust
let mut dev = superschematic_rules_dev::SqliteStore::open("dev.db", &Declarations::ported())?;
let moved = runtime.publish_from(&mut dev, &Publish::default().service("jobs-db"))?;
// moved["rows"] is {"replayed": 12, "refused": [{"type": "Job", "id": "...", "code": "invalid_instance", "message": "..."}]}
```

1. It refuses a runtime database a publish has reached.
2. It publishes the schemas the publish gives, or else the ones the
   store's types are live at, each document once.
3. It replays each row as a create through its type's rules, as the
   host's runner, after the rows its relations point at. A row carries its
   own fields and its id alone: a behavior's state starts fresh. Where a
   type declares an audience, the replay runs as `system`, so no row is
   held to the runner's.
4. It lists each row the runtime refused with its refusal, and the rest
   move. The answer is the publish's, with `rows`.

The store is read in a transaction that is rolled back, and is left as it
was. A create that makes rows, as Blueprint's stamps a job per step, makes
them again when its row replays, beside the rows it made in development
mode. A publish of the store's schemas with no rows is
`publish(&Publish::of(development_documents(&mut dev)?))`.

### To compiled mode

Runtime to compiled moves no rows. `superschematic migrate export` writes
the DB service a build takes the database over with: its
`schema.config.ts`, its schema files in TypeScript, as the tables `format
--to=ts` writes, and `model.json`, the model the database recorded
([Export a runtime database](/superschematic/reference/migrations/#export-a-runtime-database)):

```bash
superschematic migrate export --database-url runtime.db --out schemas/services/jobs-db
superschematic migrate plan schemas/services/jobs-db --dialect sqlite --from schemas/services/jobs-db/model.json
```

The build's first plan, from the recorded model, is empty unless the
compiler changed, and the generated servers take the tables over as they
are. The export reads the database through the runner's `record`
command, since the compiler holds no database driver. Clients move to the
generated routes.

A service whose types [point at a build's
tables](#beside-a-builds-tables) is not exported, since a build resolves a
relation within one service. The refusal names the members that point.
Write those types into the compiled service's own schemas, or publish them
without the members first.

## What is left

- A runtime environment on gcp: its server process, the job's documents
  written to the state bucket from it and the job's execution started
  from it, and a run against Google Cloud.
- Runtime mode from TypeScript: `@superschematic/rules-handler`
  ([From TypeScript](/superschematic/guides/development-mode/#from-typescript))
  serves development mode alone, with no table store, record or publish.
  The Go library (`runtime/rules-handler/go`) serves development mode's
  host loop and store alone so far; runtime mode in Go and the Python
  library are later steps.
- A move of rows into a database that holds rows, or of a behavior's
  state; a row of a cycle of relations, which is refused; and rows a
  create makes again beside the ones it made in development mode.
- Beside a build's tables: a compiled type whose rows hold a published
  type's key, a behavior or a formula that reads a compiled row, one
  search over both services' tables, and an export of types that point at
  a compiled service.
