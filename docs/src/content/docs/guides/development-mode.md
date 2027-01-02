---
title: Development mode
description: Work out a schema against sample rows. Development mode keeps a project's tables in fixed tables of JSON, in a SQLite file or in memory, so a publish takes effect at once and may rename, retype, remove and tighten.
sidebar:
  order: 6.5
---

Development mode is for working out a schema. You change the schema every
few minutes, make a handful of sample rows, and look at whether the shape
is right. A publish takes effect at once. It needs no migration, no
generator and no compiler.

It is one of three modes
([D117](https://github.com/parable-work/superschematic/issues/590)).
Development keeps rows as JSON. Runtime gives each type its own table,
whose DDL a publish plans. Compiled is the build: generated code, CI and a
deploy. The schemas are the same in all three, so a schema you work out
here moves on to the other two unchanged.

Development mode is not where an application's data goes. It promises a
table's answers, not a table's speed: every list reads every row of its
type. Nothing refuses you for putting real data in it, but nothing tunes
it for volume either.

## What is built

Development mode is two Rust crates in the engine's Cargo workspace,
`runtime/engine/rust`, and a TypeScript library over the first. Nothing is
published yet, so a server depends on them by path from a checkout.

- `superschematic-rules-handler` is the request handler. It is pure: a
  request and its caller go in, and the reads it needs, a response and the
  writes to apply come out. It does no I/O, as the behaviors' core it
  embeds does none.
- `superschematic-rules-dev` is its store over SQLite: a file, or a
  database in memory that goes with its process. With its `postgres`
  feature it keeps the same tables in a schema of a Postgres database
  (`Dev::postgres(url, schema)`). With its `server` feature it serves the
  handler's routes over HTTP, and its `superschematic-dev` binary is a
  server you run.
- `@superschematic/rules-handler` (`runtime/rules-handler/typescript`) is
  the request handler built for WebAssembly, with the host loop, the same
  store over SQLite, in a Postgres schema and on Cloudflare D1, the routes
  and the event stream in TypeScript. See
  [From TypeScript](#from-typescript).
- `runtime/rules-handler/go` (package `ruleshandler`) is the request
  handler's static archive driven over the same C ABI from Go, with the
  host loop (`Serve`, `RunDue`) and the same store over SQLite
  (`OpenSqlite`); `scripts/rules-handler-archive.sh` builds the archive.
  Its routes, event stream and tools are its next step.

The Python library and the prebuilt image are later steps.

```rust
use serde_json::json;
use superschematic_rules::Caller;
use superschematic_rules_dev::Dev;
use superschematic_rules_handler::Request;

let mut dev = Dev::open("notes.db")?;            // or Dev::memory()
let me = Caller::new("alice", ["orders"]);
let order = json!({
    "name": "Order",
    "fields": [{ "name": "title", "typeRef": { "name": "string" }, "required": true }],
    "behaviors": [{ "name": "Workflow", "field": "status", "config": {
        "states": ["draft", "paid"],
        "transitions": [{ "from": "draft", "to": "paid" }]
    }}]
});
dev.request(&me, &Request::Define { document: order })?;
dev.request(&me, &Request::Publish { type_name: "Order".into(), discard: false })?;
let row = dev.request(&me, &Request::Create {
    type_name: "Order".into(),
    data: json!({ "title": "Desk" }).as_object().cloned().unwrap(),
    params: Default::default(),
})?;
// row is { "id": "...", "title": "Desk", "status": "draft", "statusEnteredAt": "...", "_version": 1 }
```

## Schemas

A schema is a document in the JSON data form `superschematic format
--to=json` writes. Its instance type is the type named like the document,
or its only type. A document may also be the type itself, with `name`,
`fields` and `behaviors`.

- A field's type is a primitive, a builtin scalar the handler knows
  (`Identity.UUID`, `Temporal.DateTime`, `Temporal.Date`, `Generic.Int64`,
  `Generic.JSON` and the like), or a scalar, an enum or a type the
  document declares.
- A row holds a member of an enum by its value, `email` for
  `Email = "email"`, and a field with `validateIn` holds those members alone.
- `required`, `unique`, `default` and the validate rules (`validateMaxLength`,
  `validateMin` and the rest) hold each write, as a table's columns and
  their checks hold them.
- A type that declares
  [`@audience`](/superschematic/guides/api-routes/#a-tables-audience) is
  refused at define: development mode holds no row to one.
  [Runtime mode](/superschematic/guides/runtime-mode/#rows-only-some-callers-see)
  does, so add the decorator when you publish there. A store in which an
  earlier release published such a type answers no request about rows
  until a version without it is published.
- A link by a `value`, or one that holds fields equal on both rows (`within`),
  is refused at define: the core finds the row by its key, and compares no
  fields of two rows
  ([Database tables](/superschematic/guides/database-tables/#fields-that-both-rows-hold-equal)).
- A unique index that holds the deleted rows too (`includeDeleted`) is refused
  at define, in runtime mode too: a unique value is looked for among the live
  rows
  ([Database tables](/superschematic/guides/database-tables/#a-unique-index-and-deleted-rows)).
- A type that declares `@searchable`, `@references` or `@attachments` is
  refused at define, since each keeps tables of its own beside the rows.
  Add the decorator when you publish to runtime mode.
- A type that declares
  [`@check`](/superschematic/guides/modeling-types/#a-rule-over-several-fields)
  is refused at define, in runtime mode too: neither holds a row to one yet.
- The field marked `key` is the row's key. With none, the key is `id`, a
  UUID the host makes.
- A field with `relation` holds its target's key under `<field>Id`
  (`projectId`). Its target must be a published type.
- A behavior entry with `field` is anchored on that field, as
  `status: Workflow<{ ... }>` is. One with no field is anchored on the
  type, as `implements` is. A General schema's behaviors read this way, so
  `@behavior` documents run unchanged.
- An entry with no field, of a behavior whose declaration names a value
  field, is anchored on a field of that name, as the table `format
  --to=ts` writes the schema as has it (D117). A General schema's
  Workflow is the field `status`, its use is `status`, and a type with a
  `status` field of its own is refused. Numbering's is `label`, and
  Ordered's is `position`.

A behavior's fields read as a table's columns do. A field use's value is
the field itself (`status`), and its other fields follow the field's name
(`statusEnteredAt`). A type use's fields follow the behavior's storage key
(`leaseHolder`, `commentsMessages`). Only the behavior's operations change
them.

The behaviors ported onto the core run here: Workflow, Reactions,
Constants, StateRules, Approvals, Timers, Lease, Presence, Budget, Retries,
Seats, Reconcile, Schedules, Pool, Rollups, Dependencies, Numbering,
Revisions, Comments, Derived and Provenance, commerce's Stock, Holds,
Calendar and Payments
([Selling and booking](/superschematic/guides/commerce/)), Blueprint,
[Formulas](/superschematic/guides/formulas/),
[Ordered](/superschematic/guides/ordered/) and
[Tree](/superschematic/guides/tree/).
Development mode keeps no deleted rows, so a delete of a Tree's row deletes
the rows below it for good, whether or not its config has `trash`.

`examples/engine-notes` and `examples/engine-jobs` run on development mode
alone. `test/notes.dev.test.ts` serves the notes schema with
`@superschematic/rules-handler` over a SQLite file, and
`test/notes.dev-server.test.ts` serves that file with
`superschematic-dev`. `test/jobs.dev.test.ts` serves the jobs'
`schemas/dev` with `@superschematic/rules-handler`.

A get and a list also show the fields a behavior computes at a read,
which no row holds. They are named as the use's other fields are:
Rollups' `rollupsValues`, Dependencies' `dependenciesBlocked`, Revisions'
`revisionsPendingProposals`, Timers' `timersDeadlines`. Rollups and
Dependencies read other rows to compute theirs, and the read sees them as
they stand. `describe` lists them under `computed`.

- Numbering's counts are the type's as a whole, not a row's. A create
  reads its count and writes it held to the version it read, so two
  creates never take one number. A delete leaves a gap.
- Revisions' `approve` writes the row's own fields. The write is held to
  the type's fields, relations and unique keys as an update is, so a
  patch the type refuses is kept as a proposal and its approval is
  refused with `422 invalid_instance` or `409 conflict`.
- Comments' writes are beside the row: a post, an edit or a reaction
  writes its messages, edits and reactions, and its conversation's row of
  the type's shared table, and moves no version of the row.
- A Comments reply may stream as it is written: `begin` holds its place,
  `appendDraft` adds to its draft and sends the `draft` signal (see the
  event stream below), and `finish` posts it. A draft its author leaves
  idle for `composeTimeoutMs` is interrupted by its own deadline, keeping
  what was written. `commentsComposing` names who is writing.
- Each caller has a read marker: `markRead` moves it and `follow` follows
  or stops following a thread, both asked of the policy as reads.
  `commentsUnread` is the caller's own count, and `listMessages` answers
  the caller's `readUpTo`. A message that comes to stand records a
  delivery for each subject it mentions and each follower of its thread.
- Comments' `inbox` is no operation of the core's: the in-app inbox is the
  notifier's (D153), which a table's mentions and replies reach as events
  ([#713](https://github.com/parable-work/superschematic/issues/713)).
  Claiming and settling deliveries, search and `moveAnchor` wait for the
  core.
- Derived's pulls and settles run on the type as a whole. A derived
  field's output, the JSON Schema its value is held to, comes from the
  type's fields: an enum's values and a primitive's type.
- Formulas' `hasStale` and `hasError` are owned fields of each row, which
  a list filters on as `formulasHasStale` and `formulasHasError`. A formula
  field's output comes from the type's fields, as a derived field's does,
  and a formula field that is `required` is refused at define. A formula
  that [gives its source](/superschematic/guides/formulas/#give-a-formula-its-source)
  is defined only on a host with an evaluator, which settles such fields
  in the write's transaction: the TypeScript host given `formulas`, the
  Rust one given `with_formulas`, and the Go one given
  `ServeOptions.Formulas`. `superschematic-dev` has one when it is built
  with the `formulas` feature.
- Provenance's `inReview` is an owned field of each row, which a list
  filters on as `Provenance.inReview`.
- Blueprint's create stamps a row of the child type per step of its
  template, in the create's unit, each through the child's own create
  with its relation to the row and its blockers. A refusal of any child
  refuses the create. A child's key is a UUID the core draws. The
  child type's own fields are not held at that create, as a create
  request's are. `blueprintChildren` is computed at a read: the child rows
  that point at the row. It takes inline steps alone.

## Requests

| Request | What it does |
|---------|--------------|
| `define` | Reads a document and keeps it as the type's draft. The core checks every behavior's config. |
| `publish` | Makes the draft the type's next version. See below. |
| `describe` | The live version: the key, each field with the filters and sorts it takes and whether it is [secret](#secret-fields), the owned fields, each use with its operations, sub-tables and events. |
| `get`, `create`, `update`, `delete` | A row. An update is a merge patch. |
| `restore` | Brings back a deleted row. Runtime mode keeps deleted rows and development mode does not. See [Soft deletes](/superschematic/guides/runtime-mode/#soft-deletes). |
| `lookup` | The one row a unique key's values name. See [Lookups](#lookups). |
| `list` | A page of rows a filter keeps, in a sort's order. |
| `operation` | A behavior's operation of a row. With no use named, the one use that declares the operation. |
| `tableOperation` | A behavior's operation of the table as a whole, such as Pool's `pick`. |
| `batch` | Several creates, updates, upserts, deletes, restores and operations of rows, applied in order, all of them or none. See [Batches](#batches). |
| `aggregate` | The rows a filter keeps, folded into groups by up to three fields, each with its measures. See [Groups and totals](#groups-and-totals). |
| `types` | The live types the caller may read, each with its version. |
| `tools` | The MCP tools the caller may call. See below. |

The host's runner hands the handler the deadlines that fall due and the
writes a behavior hears, each as a request of its own. `Dev` runs them
after each request, or when you call `run_due` with `Drain::WhenAsked`.

## Running it as a server

`superschematic-dev` serves development mode over HTTP. Build it from a
checkout, in `runtime/engine/rust`:

```bash
cargo run -p superschematic-rules-dev --features server --bin superschematic-dev -- --db dev.db
```

| Flag | What it does |
|------|--------------|
| `--db FILE` | The SQLite file. With `--memory`, or with neither, a database in memory. |
| `--listen ADDR` | Where it listens. `127.0.0.1:4500` unless given. |
| `--policy JSON` | The access policy, or `@FILE` for one in a file. `"allowAll"` unless given. |
| `--as SUBJECT` | The caller of a request that names none. `developer` unless given; `--as ""` names none. |
| `--permissions P1,P2` | The `--as` caller's permissions. |
| `--postgres URL --schema NAME` | A schema of a Postgres database, with the `postgres` feature. |

A request's caller is the subject the `X-Superschematic-Subject` header
names, with the permissions `X-Superschematic-Permissions` lists, or the
`--as` caller. With neither, the request is `401 unauthorized`. Anyone who
reaches the server is whoever they say, so keep it on your own machine.

The server runs the queues after each request and the deadlines each
second. A Rust host of its own mounts the same routes with
`superschematic_rules_dev::server::router`, and authenticates as it
likes.

## Moving to runtime mode

A schema worked out here moves on to runtime mode with a publish of the
same schemas to a runtime database
([Runtime mode](/superschematic/guides/runtime-mode/)). Its first plan
starts from an empty database. `superschematic-dev move` makes that
publish from a store:

```bash
cargo run -p superschematic-rules-dev --features server --bin superschematic-dev -- \
  move --db dev.db --to runtime.db --service jobs-db --rows
```

| Flag | What it does |
|------|--------------|
| `--db FILE` | The development store's SQLite file, which a TypeScript store may have written too. |
| `--postgres URL --schema NAME` | A store in a schema of a Postgres database, with the `postgres` feature. |
| `--to FILE\|URL` | The runtime database: a SQLite file, or a `postgres://` URL with the `postgres` feature. |
| `--service NAME` | The DB service the schemas publish as. The name they share unless given. |
| `--rows` | Replay the store's rows too. |
| `--allow HAZARD` | A hazard the publish allows, by its id; repeatable. |

The schemas are each type's live version. A General schema publishes as
the tables `format --to=ts` writes it as: the instance type a table, keyed
by `id` where it marks no key, its Workflow the field `status`, and its
other behaviors ones the table implements. The rows the store holds and
the store itself are left as they are.

Sample rows stay behind unless `--rows` asks for them. Then each row is
replayed as a create through its type's rules, as the runtime host's
runner:

- A row carries its own fields and its id, and nothing a behavior keeps.
  A Workflow starts in its initial state, a Numbering takes the next
  number, and comments, leases and deadlines do not move.
- A row is created after the rows its relations point at. A row of a
  cycle of relations is refused as its create refuses it.
- A create runs its type's rules, so a create that makes other rows, such
  as Blueprint's steps, makes them again beside the replayed ones.
- A row the runtime refuses is listed under `rows.refused` with its
  refusal, and the rest move.

Rows replay only into an empty runtime database, one no publish has
reached. The command prints the publish's answer as JSON, with `rows`:
how many were replayed and the ones refused. A Rust host calls
`Runtime::publish_from` with any store.

## Routes

The routes are the engine's, under `/namespaces/{namespace}`. Any valid
`{namespace}` (1 to 128 ASCII letters, digits, `-`, `_`, or `.`, excluding `.`
and `..`; `default` when unspecified) is routed and isolated: schemas, rows,
sub-tables, shared tables, deadlines, change queues, event streams, signals,
access policies and MCP endpoints are kept strictly separate per namespace, so
a server can map each tenant to its own namespace. An invalid namespace is
refused with `400 bad_request`.

| Method | Path | What it does |
|--------|------|--------------|
| `GET` | `/namespaces/{namespace}/schemas` | The live types the caller may read in `{namespace}`. |
| `POST` | `/namespaces/{namespace}/schemas` | Defines a type from a schema document in `{namespace}`. |
| `GET` | `/namespaces/{namespace}/schemas/{type}` | The live version's document. |
| `GET` | `/namespaces/{namespace}/schemas/{type}/describe` | The live version as development mode runs it. |
| `POST` | `/namespaces/{namespace}/schemas/{type}/publish` | Publishes the draft. `?discard=true` deletes the rows it fails; a body's `renames` names the field renames it means. |
| `GET` | `/namespaces/{namespace}/schemas/{type}/instances` | A page of rows. `?deleted=true` answers the deleted ones. |
| `POST` | `/namespaces/{namespace}/schemas/{type}/instances` | A create: `{ "id"?, "data", "behaviors"? }`, `behaviors` being each use's create parameters. |
| `GET` | `/namespaces/{namespace}/schemas/{type}/instances/{id}` | A row. |
| `PATCH` | `/namespaces/{namespace}/schemas/{type}/instances/{id}` | An update, as `application/merge-patch+json`. |
| `DELETE` | `/namespaces/{namespace}/schemas/{type}/instances/{id}` | A delete. |
| `POST` | `/namespaces/{namespace}/schemas/{type}/instances/{id}/restore` | A restore of a deleted row, its body a merge patch or none. |
| `POST` | `/namespaces/{namespace}/schemas/{type}/instances/{id}/operations/{operation}` | A behavior's operation of a row. |
| `POST` | `/namespaces/{namespace}/schemas/{type}/operations/{operation}` | A behavior's operation of the table. |
| `POST` | `/namespaces/{namespace}/schemas/{type}/instances/{id}/signals/{behavior}/{name}` | A caller's signal about a row, its data the body. `204`. |
| `POST` | `/namespaces/{namespace}/behaviors/{behavior}/operations/{operation}` | A behavior's operation of the namespace as a whole. |
| `POST` | `/namespaces/{namespace}/batch` | Several writes of rows as one request: `{ "items": [...] }`. See [Batches](#batches). |
| `GET` | `/namespaces/{namespace}/schemas/{type}/aggregate` | Groups of rows and their measures. See [Groups and totals](#groups-and-totals). |
| `GET` | `/namespaces/{namespace}/schemas/{type}/lookup` | The row a unique key's values name: `?key=<JSON>`. See [Lookups](#lookups). |
| `GET` | `/namespaces/{namespace}/events` | The namespace's event queue, with signals beside it on `signals=1`. |
| `POST` | `/namespaces/{namespace}/mcp` | The namespace's MCP endpoint. |

A success is the envelope `{ "data", "meta": { "requestId" } }`. A row
carries its version as its `ETag`, and a create answers `201` with the
row's `Location`. A refusal is an RFC 9457 problem with the refusal's
`code` and its `details`. An operation is named by its name, which the
type's one use that declares it answers. Where two uses declare it, name
it `<use>.<operation>`. An update, a delete, a restore and an operation take the
`Preconditions` header, a JSON object of each use's entry by its id.

They take `If-Match` too, the row's `ETag` (#590): `If-Match: "3"` writes
only while the row is at version 3, and a row at another version is `412
precondition_failed`. `*` names no version. A weak or a non-numeric tag
matches no version, and a malformed header, or two, is `400`.

`Acting-For: <subject>` names the subject the caller acts for (D77,
#590), as the engine reads it: the access policy sees it as `actingFor`,
and `"permission"` asks the caller to hold `actFor` beside the question's
own permission. A caller may not act for itself, and a value with a comma
or white space in it is `400`.

A list takes its filters in the query string, as the generated servers
read them:

- `filter[title]=Desk` is equality, and `filter[estimate][gte]=4` names
  an operation: `eq`, `ne`, `in`, `notIn`, `gt`, `gte`, `lt`, `lte`,
  `contains` and `isNull`. A value is read as its field's type. `in` and
  `notIn` take a list separated by commas.
- `where` takes the filter grammar below as JSON, a relation's filter
  and `anyOf` among it.
- `sort=-estimate,title` sorts, `-` descending. `limit` and `cursor` page.

The router has no transport under it
(`superschematic_rules_handler::http`): `route` reads a method, a path, a
query, headers and a body as a request, and `respond` writes the answer.
`Dev::http` runs both in one call.

## Batches

`POST /namespaces/{namespace}/batch` takes several writes of rows as one
request (#1317), which is what a paste, a fill down or an import of a
sheet is:

```json
{ "items": [
  { "kind": "create", "type": "Line", "data": { "sheetId": "s1", "quantity": 2 } },
  { "kind": "update", "type": "Line", "id": "l7", "patch": { "quantity": 4 }, "expectedVersion": 3 },
  { "kind": "delete", "type": "Line", "id": "l9" },
  { "kind": "operation", "type": "Line", "id": "l2", "operation": "moveToStart", "params": {} }
] }
```

| Item | Its members |
|------|-------------|
| `create` | `type`, `data`, and `id` and `behaviors` as the create route reads them. |
| `update` | `type`, `id`, `patch`, a merge patch. |
| `upsert` | `type`, `key`, the fields of one unique key as a lookup names them, `data`, the row's other fields, and `behaviors` for a row it creates. |
| `delete` | `type`, `id`. |
| `restore` | `type`, `id`, and `patch`, a merge patch, if the row changes as it comes back. |
| `operation` | `type`, `id`, `operation` and `params`. To select a use, give its id in `use` or qualify the operation as `<use>.<operation>`. |

An update, a delete, a restore and an operation take `expectedVersion`, the row's
version as `If-Match` names it, and `preconditions`.

An `upsert` updates the row that holds its key's values, with `data` as a
merge patch, and creates a row with the key's values and `data` when none
does. It answers with the row. It passes what the update or the create
passes, and the policy is asked both to read the type and to write it. A
row that holds the values and that the caller may not read is refused as
the create of a second row with them is, `409 conflict`.

- **All of them or none.** The items apply in order in one transaction.
  The first item refused refuses the batch with that item's own code and
  status, a message that names it, `batch item 4 (create Sheet): ...`,
  and its index as `details.item`. Nothing the items before it wrote is
  kept.
- **Each item is checked as itself.** The access policy is asked about
  each item as it is about the request alone, and each item passes the
  type's validation, its unique fields, its relations and its behaviors'
  rules. A batch may not write what its items could not.
- **One answer.** The answer's `results` holds each item's answer in the
  items' order: a create's, an update's, an upsert's or a restore's row, a delete's `deleted`, an
  operation's own answer.
- **Later items read earlier ones.** A row a batch creates is there for
  the items after it: a line may name a sheet the batch made, and rows
  added to an `Ordered` table stand in the order of their items.
- **Formulas settle once.** A host with a formula evaluator settles the
  rows the batch left stale after the last item, in the same transaction,
  and the result of a create, an update or an upsert is its row as the
  settle left it.
- **A bound.** A batch holds at most 1,000 items, and a larger one is
  `400`. The body limit is the server's own.

A batch holds writes of rows alone: a read, a define, a publish and an
operation of a table are requests of their own.

On D1, which has no interactive transaction, a batch is one unit: every
item reads the rows as they were before the batch. An item that reads
what an item before it writes, such as a line on a sheet the same batch
creates, or a second row of a type with a unique field or an `Ordered`
field, is refused as `400 invalid_argument`, with the item named, and the
batch writes nothing. Send such items in a batch of their own, after the
one they read.

## Groups and totals

`GET /namespaces/{namespace}/schemas/{type}/aggregate` folds the rows a
list's filter keeps into groups and answers each group's measures
(#1318), which is what a sheet's totals row, its group headers and a
pivot of it are:

```text
GET /namespaces/default/schemas/Expense/aggregate
    ?groupBy=status,paidAt:month
    &measures=n:count,total:sum:amount
    &timeZone=America/New_York
    &filter[amount][gt]=0
```

```json
{ "groups": [
    { "key": { "status": "draft", "paidAt": "2026-02" }, "measures": { "n": 2, "total": 15 } },
    { "key": { "status": "draft", "paidAt": null }, "measures": { "n": 1, "total": 100 } },
    { "key": { "status": "filed", "paidAt": "2026-03" }, "measures": { "n": 1, "total": 20.5 } }
  ],
  "next": null }
```

- **Keys.** `groupBy` names up to three fields, separated by commas: a
  field of the type, its key, or a field a behavior keeps in the row
  (`status`, `statusEnteredAt`). A row with no value of a field is in the
  group whose key is `null`. With no field the answer is one group, the
  totals, and it is one group over no row too.
- **Buckets.** A date-time or a date takes `:day`, `:week` or `:month`,
  and keys by the day (`2026-03-01`), the Monday of the week
  (`2026-02-23`) or the month (`2026-03`) it falls in. A date-time is read
  in `timeZone`, an IANA name, and in UTC when the request names none. A
  date is read as it is.
- **Measures.** `measures` names each as `name:op` or `name:op:field`.
  `count` counts the rows, or with a field the rows that hold a value of
  it. `sum` and `avg` take a number. `min` and `max` take a number, a
  date-time, a date or text. Over no value `count` and `sum` are `0` and
  the others `null`. A request takes at most 16, and with none it answers
  `count`.
- **Filter.** `filter[...]` and `where` are a list's, a relation's filter
  among them.
- **Order and pages.** The groups read in their keys' order, each key as
  its field sorts and `null` last. `limit` and `cursor` page them as they
  page a list, and `next` is the cursor of the page after.
- **Refusals.** A field that is a list or JSON, a field a behavior
  computes at a read (`timersDeadlines`), a bucket of a field that is no
  date, a sum of text and a time zone that is none are `400
  invalid_argument`.

The access policy is asked what it is asked about a list: a caller who
may not read the type's rows reads no total of them.

A sum and a mean are added as double-precision numbers, so the last digit
of a sum of many fractions may differ between two stores. A sum that is a
whole number below 2<sup>53</sup> is exact.

Development mode folds the rows it read, as it reads every row to answer
a list. Runtime mode asks the type's table in one `GROUP BY`
([runtime mode](/superschematic/guides/runtime-mode/#lists-unique-fields-and-relations-in-sql)).

## Lookups

`GET /namespaces/{namespace}/schemas/{type}/lookup` reads the one row a
unique key's values name (#1315), where a get reads it by its key:

```text
GET /namespaces/default/schemas/Model/lookup?key={"slug":"acme/small"}
GET /namespaces/default/schemas/Model/lookup?key={"source":"crm","externalId":42}
```

- **The key.** `key` is a JSON object, percent-encoded in a URL. It names
  exactly the fields of one unique key of the type: a field marked
  `unique`, the fields of a unique index, or the type's own key. A unique
  index over two fields takes both.
- **The values.** Each value is one a write of the field takes, and is
  read as a write stores it: a UUID in either form, an instant in any
  offset.
- **The answer.** The row as a get answers it, with its version as its
  `ETag`. No row that holds the values is `404 not_found`.
- **Refusals.** A key that names no unique key, a secret field, a field
  that holds JSON, a unique index with a `where` and a value of the wrong
  type are `400 invalid_argument`. The message names the field and lists
  the type's unique keys.

The access policy is asked what it is asked about a get: a caller who may
not read the type's rows reads none by a unique key.

Development mode finds the row among the rows it read. Runtime mode asks
the type's table for it by the unique index
([runtime mode](/superschematic/guides/runtime-mode/#lists-unique-fields-and-relations-in-sql)).

## From TypeScript

`@superschematic/rules-handler` mounts the handler in a TypeScript server
you write by hand. It is the Rust handler built for WebAssembly, behind a
JSON ABI that imports nothing (`runtime/engine/rust/rules-handler-wasm`).
The module reads no clock and draws no random number: the library gives
each request its time and a fresh UUID. Build it from a checkout, in
`runtime/rules-handler/typescript`, with `bun install && bun run build`,
which needs cargo and the `wasm32-unknown-unknown` target.

```ts
import { devCallers } from '@superschematic/rules-handler';
import { openDev } from '@superschematic/rules-handler/sqlite';

const dev = await openDev('dev.db', {                // or ':memory:'
  authenticate: devCallers({ subject: 'developer' }),
});
const me = { subject: 'alice', permissions: ['orders'] };
await dev.request(me, { kind: 'define', document: order });
await dev.request(me, { kind: 'publish', type: 'Order' });
const row = await dev.request(me, { kind: 'create', type: 'Order', data: { title: 'Desk' } });
// row is { id: '...', title: 'Desk', status: 'draft', statusEnteredAt: '...', _version: 1 }

Bun.serve({ fetch: request => dev.http(request) });
setInterval(() => dev.runDue(), 1000);
```

- `dev.request(caller, request, namespace?)` runs one request in `namespace`
  (`'default'` when omitted). A request is the
  handler's, with the type as `type` and a use as `use`: `{ kind: 'list',
  type: 'Order', filter, sort, limit }`. Its answer is typed by its kind.
  A refusal rejects with a `RefusalError`, whose `refusal` carries the
  code, the status, the class, the message and the details.
- `dev.http(request)` serves the routes above over the Fetch API's
  `Request` and `Response`, routing any valid `/namespaces/{namespace}` path.
  The event stream is a stream of server-sent
  events. `prefix` mounts the routes under a path.
- `authenticate` reads a request's caller. `devCallers()` reads the
  `X-Superschematic-Subject` and `X-Superschematic-Permissions` headers,
  with an optional caller for a request that names none. Without a caller
  a request is `401`.
- The change queue runs after each request. Deadlines fall due on the
  clock, so call `dev.runDue()` (across all namespaces, or `dev.runDue(namespace)`
  for one) on a timer, or pass `drain: 'whenAsked'`
  and call it yourself.
- `policy` takes the access policy above, in the same JSON.
- `dev.tools(caller, namespace?)` and `dev.callTool(caller, name, args, namespace?)`
  are the MCP tools for `namespace` (`'default'` when omitted). The MCP endpoint
  needs a transport: pass `mcp` with a `serve`
  that answers a request over the caller's tools, such as `serveMcp` of
  `@superschematic/http-runtime/mcp`. Without one, the endpoint is `404`.
  The tool set names the tools that ask (`confirms`, an entry's
  `confirm: true`), and the transport confirms their calls with the
  `McpConfirmations` the host gives `serveMcp`, scoped to the namespace.
  Without them a call of such a tool is refused and runs nothing.

The store keeps the tables `superschematic-rules-dev` keeps, so a file
either host wrote, the other opens. `@superschematic/rules-handler/sqlite`
opens it on `bun:sqlite`. The package's entry imports nothing and runs in
Bun, Node, Workers and a browser: `new SqliteStore(connection, layout)`
takes any synchronous SQLite connection whose statements bind positional
parameters, such as `node:sqlite`'s `DatabaseSync`, and `new Dev(handler,
store)` serves it. `serve` and `runDue` are the host loop alone, over a
store of your own.

A store whose reads and writes answer promises, Postgres, D1 or a
browser's, is an `AsyncStore`, and `AsyncDev` serves it as `Dev` serves a
synchronous one, one transaction at a time, with `serveAsync` and
`runDueAsync` the host loop over it (#590). `MemoryStore` keeps the
layout in memory with no SQLite at all, for a test, a Worker or a
browser.

`@superschematic/rules-handler/postgres` keeps the store in a schema of a
Postgres database, with the tables and the statements of
`superschematic-rules-dev`'s `PgStore`, so a schema either host wrote, the
other serves: `superschematic-dev --postgres URL --schema NAME` and the
library can take turns on one. It connects with `pg`, an optional peer
dependency, and runs in Bun and Node. Each request's transaction takes the
schema's advisory lock first, the key `PgStore` takes, so a request of
either host waits for the other's.

```ts
import { openDev } from '@superschematic/rules-handler/postgres';

const dev = await openDev(process.env.DATABASE_URL!, { schema: 'superschematic_dev' });
```

`PostgresStore.open(connection, schema, layout)` takes a connection of
your own, such as a `PoolClient` held for the store's life.

`@superschematic/rules-handler/d1` keeps the store in a Cloudflare D1
database, with the tables a SQLite file holds, and imports nothing, so a
Worker bundles it. A Worker imports the handler's module, which it reads
no file to find:

```ts
import handlerWasm from '@superschematic/rules-handler/superschematic_rules_handler_wasm.wasm';
import { loadHandler, type AsyncDev } from '@superschematic/rules-handler';
import { openDev } from '@superschematic/rules-handler/d1';

let dev: Promise<AsyncDev> | undefined;
const opened = (db: D1Database) => (dev ??= loadHandler(handlerWasm).then(handler => openDev(db, { handler })));

export default {
  async fetch(request: Request, env: { DB: D1Database }) {
    return (await opened(env.DB)).http(request);
  },
  // A Cron Trigger runs the deadlines as they fall due.
  async scheduled(_event: unknown, env: { DB: D1Database }) {
    await (await opened(env.DB)).runDue();
  },
};
```

D1 has no interactive transaction, so a request on D1 holds no writer
from its start. It runs as the behaviors' adapter runs on D1: its reads
come first, and its unit is one batch, which begins by reading each of
the request's reads again and fails whole when one answers otherwise,
and holds each write that must change one row to having changed it. A
request whose rows another request moved runs again from fresh reads,
and after eight runs it is refused as `busy`.

A read carries a column's JSON text into the handler as it is, so a number
wider than a double reaches it unrounded. A write's values come back
through `JSON.parse` unless you pass a `codec` that keeps them.

`runtime/rules-handler/typescript/examples/serve.ts` is a server on
`Bun.serve`. The package's tests replay every rules transcript through the
library, run `superschematic-rules-dev`'s store session to the same
answers on SQLite, in memory, on D1 and on Postgres, and read SQLite files
and Postgres schemas across the library and `superschematic-dev` both
ways. A workerd fixture runs the session over `MemoryStore` and over
workerd's own D1 in a Worker.

## The access policy

The handler asks an access policy before each request a caller makes. It
is the engine's policy, in the same JSON, so a policy written for the
engine works here:

- `"allowAll"` allows everything. It is the default.
- `"permission"` allows an action on a type to a caller holding
  `<type>.<action>`, such as `Order.write`.
- `{ "rules": [...] }` is a list of rules. The first rule that matches a
  question decides it, and a question no rule matches is refused.

```json
{"rules": [
  {"subject": "mallory", "allow": false},
  {"action": ["define", "publish"], "require": "schemas.{action}"},
  {"action": "write", "operation": "transition", "require": "{schema}.move"},
  {"require": "{schema}.{action}"}
]}
```

A rule matches on `action`, `operation`, `schema`, `namespace` and
`subject`, and decides with `allow` or `require`. In `require`,
`{schema}`, `{action}`, `{namespace}` and `{operation}` stand for the
question's.

- `define` and `publish` ask about the type they name. A define asks once
  its document reads.
- `describe`, a get, a list and a read of the event queue ask `read`.
  A filter through a relation asks it of the type the relation reaches
  too.
- A create, an update, a delete and a restore ask `write`.
- A behavior's operation asks `write` or `read`, as its declaration says,
  and names itself as `operation`.
- The change queue and the deadlines run as the subject `system`, which
  holds every permission, so `"allowAll"` and `"permission"` let it
  through and a rule that names `"subject": "system"` decides for it
  (#590).

The policy is asked before anything is read, so a type that does not
exist is refused to a caller who may not read it. A refusal is
`403 forbidden`, naming the active namespace: `bob may not write Order in
namespace tenant-a` (or `namespace default` on the default namespace). The
behaviors' own permissions still apply after the policy allows a request.
Cross-type behavior reads also check the policy against the active namespace.

With `Dev`, pass it with `with_policy`. With the server, pass `--policy`.

An operation of the namespace as a whole is asked of the policy as `{ action, behavior, operation }`, with no schema.
A rule decides it only when it names the behavior
(`"behavior": ["Comments"]`, or `true`), so a rule written for types
grants none. `"permission"` lets one that reads through, and asks
`<behavior>.<operation>` of one that writes. It runs over the types that
compose the behavior and that the caller may read, each asked of the
policy as a read.

An operation that writes only the caller's own state says so in its
declaration (`"asks": "read"`), and is asked as a read: a reader may
mark a row read.

## The event stream

The events behaviors emit, such as Schedules' `run`, are kept in order per
namespace. `GET /namespaces/{namespace}/events` (for example
`/namespaces/default/events`) reads that namespace's events as a page,
`{ "events", "next", "more" }`. It takes `after` (a cursor, or `head`),
`schema`, `instanceId`, `behavior`, `kind` and `limit`. A read of every
type keeps only the types the caller may read, and never crosses namespaces.

With `Accept: text/event-stream` it is a stream of server-sent events.
Each event is one message: `id:` is its cursor and `data:` the event. Once
the stream has caught up it sends a `ready` event, then each event as it
is written, and a heartbeat comment while nothing comes. A client that
reconnects sends `Last-Event-ID` and resumes after it.

A write the server makes, a request's or its runner's, wakes its streams
once it commits, so an event or a signal reaches them at once. A stream also reads the queue
every 200 milliseconds (`Options::poll`), which finds what another
process writes over the same Postgres schema. Runtime mode's server
streams the same way.

### Signals

A signal is a message about one row that the server delivers to the
streams open on the same namespace and keeps nowhere: a Comments draft's next
chunk, or a reader typing. A stream opened with `signals=1` sends each signal
its filters keep, in that namespace and on a type its caller may read, once it
has caught up:

```text
event: signal
data: {"namespace":"default","schema":"Note","instanceId":"launch","behavior":"Comments","name":"draft","data":{"message":2,"offset":0,"text":"Ships "},"from":"bob","at":1795407183572}
```

A signal has no `id:`, so a reconnect never replays one. It is sent once
the request that made it commits, at most once, and in no order with the
events. A stream holds up to 256 for a slow client and drops the oldest.
Open the stream before you read, so no chunk falls between the read and
the stream.

A behavior declares its signals and who sends each. Comments' `typing`
and `viewing` are a caller's, sent with `POST
.../instances/{id}/signals/Comments/typing`, which the policy is asked
about as a read with the operation `signal:typing`. Its `draft` is
`appendDraft`'s alone, and a caller's send of one is `403`. The server
keeps no rate limit on signals, and a second process over one Postgres
schema hears none of this one's.

## MCP

`POST /namespaces/{namespace}/mcp` (for example `/namespaces/default/mcp`) is
an MCP endpoint over the streamable HTTP transport, stateless, scoped to
`{namespace}`, as the generated servers serve theirs. Its tools are made from
the live types of that namespace, as the engine makes its own:

- `<type>_create`, `<type>_get`, `<type>_list`, `<type>_update` and
  `<type>_delete`, such as `order_create`;
- one tool per operation a type's uses declare, such as
  `task_transition`;
- `batch`, several of those writes as one call ([Batches](#batches)),
  listed for a caller who may write a live type;
- `<type>_aggregate`, the type's groups and totals
  ([Groups and totals](#groups-and-totals)), listed for a caller who may
  read the type;
- `<type>_lookup`, the row a unique key's values name
  ([Lookups](#lookups)), listed for a type with a unique key beside its
  own;
- `list_schemas`, `describe_schema`, `define_schema` and
  `publish_schema`, so an agent can work a schema out with you.

Updates, deletes, restores (`<type>_restore_deleted` where available)
and row operations accept the same optional `expectedVersion` and
`preconditions` as a batch item. For example, call `line_update` with
`{ "id": "l7", "patch": { "quantity": 4 }, "expectedVersion": 3 }`
to change the quantity only if the line is still at version 3. A stale
version returns `412 precondition_failed`. Supply behavior preconditions
by use id, such as `"preconditions": { "Lease": { "token": 3 } }`.

The row tools now reject unknown arguments and enforce the required
`data` on a create and `patch` on an update. A restore's `patch` stays
optional. The tool name already selects the type and, for operations,
the use and operation. Omit these from the arguments.

The engine has no tool that publishes. Development mode has one, since
publishing is what it is for. A tool the access policy refuses the caller
is not listed. A call that is refused answers a tool error whose
structured content is the problem.

### Confirming a tool that asks

Each tool's `_meta` carries its invocation policy, `invocationPolicy`
(D93). An operation's tool takes it from its behavior's declaration, and
every other tool is `"auto"`, as a compiled API's table and behavior
operations are unless its `@mcp` says otherwise. A tool whose policy is
`"ask"` runs only once the person confirms the call, the same way a
generated server's endpoint runs it
([Confirming a tool that asks](/superschematic/reference/mcp-tools/#confirming-a-tool-that-asks)):

- a 2026-07-28 client that elicits forms gets `input_required`, and its
  retry with `accept` runs the call;
- any other client gets a tool error, `428 confirmation_required`, whose
  `details` hold `summary`, `confirmationToken` and `expiresAt`, and the
  same call with `confirmationToken` added runs;
- `tools/list` lists the optional `confirmationToken` argument for each
  such tool;
- a confirmation binds the namespace, the tool, the caller and the exact
  arguments, expires after ten minutes and redeems once. One that does
  not redeem asks again and says why: `invalid`, `expired`, `mismatch` or
  `used`;
- a call whose arguments make no request is refused at once, and no one
  is asked.

Development mode has no registry of its own, so by default it reads the
core's policy. A host whose project's compiler registers an extension's
policy hands it over with the declarations, as the registry holds it:
`Declarations::with_invocation_policy` in Rust, or the second argument of
`declare` in `@superschematic/rules-handler`:

```json
{"extension": "acme", "key": "confirm", "values": ["never", "always"],
 "default": "never", "confirm": ["always"]}
```

Every tool then carries its value under that key (`_meta: {"confirm":
"always"}`), a tool whose declaration names none takes the policy's
default, and a tool asks when its value is one the policy confirms, or,
with no `confirm` listed, any value but the default. A policy the
registry would refuse is refused.

A value the policy does not know, such as an extension's `"always"` read
under the core's policy, asks too: it asks before more calls rather than
fewer. None of the core's behaviors declares an operation that asks, so
with them alone no tool asks. `define_schema` and `publish_schema` take
the policy's default, `"auto"` under the core's.

`superschematic-dev` signs its confirmations with a key of 32 random
bytes it draws when it starts, and keeps their claims in its process. A
token is good on the process that gave it, and none survives a restart.
An embedding host passes its own `Confirmations` with
`Options::with_confirmations`. Runtime mode's server confirms the same
way.

## Secret fields

A row is answered without its `Secret<T>` and `Encrypted<T>` fields, in
development mode and in runtime mode, whoever asks:

- A write takes the field as any other, and a tool's input schema marks it
  `writeOnly`.
- A get, a lookup, a list and the row a write answers leave it out.
  `describe` lists the field with `"secret": true`, no filters and no sort.
- No read is asked by it. A filter, a relation's filter, a sort, a group, a
  measure and a lookup that name it are refused with `400
  invalid_argument`. A conflict over a unique one names the field and not
  its value.
- Revisions keeps it, so a restore puts it back and an approval writes it.
  A revision's `data` and a proposal's `patch` are answered without it, and
  a proposal names the secret fields it changes in `secrets`.
- It is refused as a Tree's `label`, a Collaborative field, an input of a
  formula or of a derivation, the `within` of an Ordered field, a rollup's
  `field` or `link`, and the title, the body or the scope of a
  `@searchable`, as a build refuses it.

Code that needs the value, to call another service say, reads it from the
database.

## A table's answers

- A unique field refuses a second holder, with `409 conflict`. A unique
  key with a field of no value holds nothing, as NULLs are distinct.
- A relation refuses an id no row has. Deleting its target deletes the
  rows that point at it, as the foreign key sqlgen writes does
  (`CASCADE`). A relation's `onDelete` may say `SET NULL` or `RESTRICT`.
  A plain ID that a foreign key holds is refused and deleted in the same way.
- A list's filter takes the ORMs' grammar: each field's operations (`eq`,
  `ne`, `in`, `notIn`, `ilike`, `gt`, `gte`, `lt`, `lte`, `between`,
  `isNull`), a relation's name holding its target's filter, `allOf` and
  `anyOf`. `ne` and `notIn` keep a row whose field holds no value.
- A sort orders by fields, a field with no value last, and the key breaks
  ties. A page's `next` is the cursor of its last row.

## Publishing with no compatibility rule

A publish in development mode may rename, retype, remove and tighten. The
engine's rule that a new version may only add does not apply. No
behavior is asked whether its config may change either: a config changes
in any way the define check takes. Runtime mode's publish asks each
behavior's rule
([A behavior's config](/superschematic/guides/runtime-mode/#a-behaviors-config)).

- A field the version removes goes, and so do its values. A rename is a
  removal and an addition unless the publish names it (below).
- A use the version removes goes with its owned fields, its sub-table rows,
  its shared tables' rows and its deadlines. Numbering added again counts
  from 1.
- A stored row the version no longer describes fails it: a value of the
  wrong type, a required field with no value, a value past a bound, a
  relation to a row that does not exist, a unique value two rows hold, or
  no value for a value field a new use adds.

A publish that leaves a row failing changes nothing. It answers
`409 conflict`, class `StoredRowsError`, and lists each row with what it
fails:

```json
{
  "code": "conflict",
  "class": "StoredRowsError",
  "message": "type Note: version 4 does not describe 1 stored row: n1 (/title: title must be at most 5 characters long); publish it with discard to delete them",
  "details": { "version": 4, "rows": [{ "type": "Note", "id": "n1", "issues": [{ "path": "/title", "rule": "maxLength", "message": "title must be at most 5 characters long" }] }] }
}
```

Publish again with `discard: true` to delete those rows in the publish's
transaction, with the rows their delete reaches through a relation. The
answer lists what it discarded.

### Renames

Name the renames you mean, as runtime mode's publish and `--rename` take
them, and a renamed field keeps its values. A field's rename is
`Type.old=Type.new`, both sides the type published:

```json
{"kind": "publish", "type": "Note", "renames": ["Note.title=Note.summary"]}
```

Each row's `title` moves to `summary`, and the version holds it as it
holds any value. The route takes the same `renames` in its body, and
`publish_schema` as an argument. A rename is refused, with
`invalid_argument`, where the live version has no field of the old name,
the new version has no field of the new name, the new version still has
the old one, or the live version already has the new one. A type's publish
keeps its name, so the type itself cannot be renamed: a type of another
name is another type. A rename names the type's own fields, not a
behavior's.

## The layout

The store creates its tables when it opens, and none after, each partitioned by
`namespace` (defaulting to `'default'`):
`dev_schema_versions`, `dev_schema_drafts`, `dev_instances` (a namespace and
schema column, the own fields as one JSON column and the owned fields as
another), one `dev_sub_<behavior>` per behavior that keeps sub-tables of
a row, `dev_shared` (the rows of the tables a use keeps for the type as a
whole, such as Numbering's counts, each with a version of its own),
`dev_deadlines`, `dev_events` and `dev_changes`. The crates' tests replay
every recorded scenario of the ported behaviors over it, on SQLite, on
Postgres and in memory. The TypeScript library's stores keep the same
tables: on SQLite and D1 SQLite's, in a Postgres schema `PgStore`'s.
