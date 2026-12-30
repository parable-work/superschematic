---
title: Compute columns with Formulas
description: Declare fields a named function computes from other fields of the row, formula fields among them, from linked and looked-up rows, from the rows that point at it and from the row before it, and settle them in dependency order.
sidebar:
  order: 4.73
---

An order line has a quantity, a unit price and a tax rate. Its subtotal
is the quantity times the price, and its total is the subtotal plus tax.
Formulas keeps both as columns of the table, knows which are out of date
after a write, and takes the values your code computes in the order the
fields depend on one another.

The behaviors' core runs no function. A formula names its function, and
a host you write maps that name to code, in TypeScript or any language.
The core decides what is stale, in what order to compute it, and whether
a value may be written. A formula may instead
[give its source](#give-a-formula-its-source), a JavaScript or
TypeScript function kept with the schema, which a host with an
evaluator runs for you.

## Declare the formulas

```ts
import { Identity } from "superscalar";
import { AutoGenerate, Formulas, key } from "@superschematic/db";

export abstract class Line implements Formulas<Line, {
  fields: {
    subtotal: { from: ["quantity", "unitPrice"]; function: "lines.subtotal" };
    total: { from: ["subtotal", "taxRate"]; function: "lines.total" };
  };
  permission: "lines.compute";
}> {
  @key id: AutoGenerate<Identity.UUID>;
  quantity: number;
  unitPrice: number;
  taxRate: number;
  subtotal?: number;
  total?: number;
}
```

A formula field is an own field of the table, so a list filters and
sorts on it like any column. It must be optional: it holds no value
until its function is settled. Each `from` entry names an own field of
the same table, and may name another formula field. It may also read
[beyond the row](#read-beyond-the-row). A General schema
composes the same config with `@behavior("Formulas", { ... })`, and a
type defined in development or runtime mode lists it under `behaviors`.

The build and the core refuse a config in which a field reads itself,
reads a field the table lacks, or reads a `Secret<T>` field, and one
whose formulas read one another in a circle:

```text
type Line: behavior Formulas config: fields: subtotal reads total reads
subtotal: formulas that read one another in a circle have no order to
compute in
```

## What is stale

The core hashes each formula field's function name, revision, output
schema and inputs. A field is stale while that hash differs from the one
it was last settled under, and while a formula field it reads is stale.
Every write of the row updates two stored flags in the same command:
`hasStale` and `hasError`. A read of the row adds three computed fields:
`stale`, the names in dependency order, `errors`, by field, and
`overridden`, by field.

A caller cannot write a formula field. A create that gives one a value,
and an update that would change one, is refused at the field with the
rule `formula`, unless the config marks the field `overridable`
([Let a person type over a formula](#let-a-person-type-over-a-formula)).

## Compute and settle

A host holding the config's permission reads what is pending for a row:

```json
{
  "basis": "d572ef5c403d9dedacf9b5015b657e0f7b73847b16f10e38361c80b7106513fc",
  "items": [
    { "field": "subtotal", "function": "lines.subtotal",
      "inputs": { "quantity": 2, "unitPrice": 5 },
      "awaits": [], "failed": [], "output": { "type": ["number", "null"] } },
    { "field": "total", "function": "lines.total",
      "inputs": { "taxRate": 0.5 },
      "awaits": ["subtotal"], "failed": [], "output": { "type": ["number", "null"] } }
  ]
}
```

The items come in dependency order. `total` awaits `subtotal`, so the
host computes `subtotal` first and passes its result to `lines.total` in
place of the input it awaits. It then settles the whole chain in one
call, with the basis it read:

```json
{ "basis": "d572ef5c...", "values": { "subtotal": 10, "total": 15 } }
```

```json
{ "settled": ["subtotal", "total"], "failed": [], "skipped": [], "stale": [] }
```

`settle` takes the fields in dependency order. After each value it
judges every field that reads it again, so the recalculation stops where
a value did not move: if `subtotal` settles to the value it already
held, `total` is fresh and needs no value. A value for a field that
still awaits another is skipped with the reason `awaits`.

The basis is a hash of the config's formulas and of every input no
formula computes. If an input moved after the host read it, `settle` is
refused with the code `moved` and nothing is written; the host reads
what is pending again. Two hosts that settle the same basis write the
same values, and the second's are skipped as `fresh`.

`staleFormulas`, an operation of the table, lists the rows whose
`hasStale` flag is set, a page at a time, each as `pending` answers it.

## Read beyond the row

An order's total is the sum of its lines plus shipping, and a gold
customer pays no shipping. Neither the lines nor the customer's tier is
a field of the order. A formula reads them by declaring them:

```ts
export abstract class Order implements Formulas<Order, {
  sets: {
    amounts: { schema: "Line"; link: "order"; fold: "sum"; field: "amount" };
    wares: { schema: "Line"; link: "order"; where: { kind: "goods" }; fields: ["amount", "quantity"] };
  };
  fields: {
    total: { from: ["amounts", "shipping", "customer.tier"]; function: "orders.total" };
    units: { from: ["wares"]; function: "orders.units" };
  };
  permission: "orders.compute";
}> {
  @key id: AutoGenerate<Identity.UUID>;
  customer?: Customer;
  shipping?: number;
  total?: number;
  units?: number;
}
```

A `from` entry with a dot is a path: to-one relations, then a field of
the row they reach. `customer.tier` reads the customer's tier, and
`customer.account.rate` follows two relations. A relation that is not
set, and a row that is gone, give no value.

A set is the rows of another table that point at this row through a
to-one relation, `link`. `where` keeps the rows that meet a condition
on their own fields; see [A set's `where`](#a-sets-where). A set is one
of two things:

| Config | What the function is handed |
| --- | --- |
| `fold: "count"` | the number of rows |
| `fold: "sum" \| "min" \| "max"` with `field` | one number over a number field; `sum` of no rows is 0, `min` and `max` of none give no value |
| `fields: [...]` | a list of objects with those fields, in key order |

Each is an input under the name `from` gives it, so `pending` answers
`{ "amounts": 33, "shipping": 5, "customer.tier": "gold" }` for `total`.

### A set's `where`

`where` names own fields of the set's table. A row is in the set when
every field named passes. A field takes a value, which it must equal,
or an object of tests, spelled as the ORM's filter spells them:

```ts
where: { kind: "goods"; amount: { gte: 10; lt: 100 }; note: { isNull: true } }
```

| Test | A row passes when the field |
| --- | --- |
| a bare value, or `eq` | has a value equal to it |
| `ne` | has no value equal to it; a field with no value passes |
| `gt`, `gte`, `lt`, `lte` | has a value ordered so against it |
| `in` | has a value equal to one of a list, of up to 64; an empty list filters nothing |
| `isNull` | has no value (`true`), or has one (`false`) |

Numbers compare by value, so `1` equals `1.0`. Strings order by code
point, which puts `"B"` before `"a"`. A field with no value passes no
`eq`, `in`, `gt`, `gte`, `lt` or `lte`.

A `where` names string, number, boolean, enum, date and date-time
fields. `gt`, `gte`, `lt` and `lte` take a number, a string, a date or a
date-time field, and an operand of the same kind. A boolean and an enum
have no order.

A date's operand is its text, `"2026-01-31"`, and compares by the day. A
date-time's is its text with its zone, `"2026-01-31T09:00:00Z"`, and
compares by the instant, so two texts of one instant are equal.

A member may name a field of the row one to-one relation of the set's
table reaches:

```ts
where: { "product.category": "tea"; shipped: { gte: "2026-01-01T00:00:00Z" } }
```

A relation that is not set, and a row that is gone, hold no value.

`or` lists up to 8 conditions of the same shape. A row is in the set
when it meets the `where`, if there is one, and at least one of them:

```ts
goods: {
  schema: "Line"; link: "order"; fold: "sum"; field: "amount";
  where: { kind: "goods" };
  or: [{ billable: true }, { "product.category": "tea" }];
}
```

An `or` holds no `or` of its own.

Each of these is refused, and the refusal names the set, the field and
the test:

| Mistake | Refused by |
| --- | --- |
| A test `where` does not have, an empty object of tests, `gt: true`, an `isNull` that is no boolean, an `in` that is no list | the build, a define and a publish, as the config's shape |
| `gt`, `gte`, `lt` or `lte` on a boolean or an enum field | the build, and a publish in development mode |
| `gt`, `gte`, `lt` or `lte` on a number field with a string operand, or on a string field with a number | the build, and a publish in development mode |
| Any test of a date or a date-time field whose operand is no such text | the build, and a publish in development mode |
| A path of two relations, or through a relation or to a field the types do not have | the build, and a publish in development mode |

A write of a set's row that moves it into or out of the condition makes
the fields that read the set stale on the row it points at, whichever
test it crossed. A write that leaves the row on the same side changes
nothing a set holds, and flags nothing.

What makes a field stale depends on which kind of input moved:

| What was written | When the field shows stale |
| --- | --- |
| The row itself | in the same command, as before |
| A row of a set (created, updated, deleted, or moved to another parent) | when the runner next runs the set table's change queue, which sets `hasStale` on the row it points at, and on the row it pointed at before |
| A row a path reaches, in `from` or in a `where` | at the next read of the row: `stale` is judged against the linked row as it is, and `hasStale` moves at the row's next write |
| A row [a lookup](#look-a-row-up-by-a-key) reads, or one whose key changes | when the runner next runs that table's change queue, on the rows whose fields hold the key it has now or had before |
| [The row before](#read-the-row-before) (written, moved or deleted) | when the runner next runs this table's change queue, on the row after the place it left and the row after the place it took |

One write may concern many rows: every line that looks one price up. A
change is then worked off 100 rows at a time, and its message waits its
turn again between them, so other changes run in between.

No row is found from a linked row's write, so `staleFormulas` reads
every row of a table whose config has a path, instead of reading
`hasStale` by index. Prefer a set to a path where the data allows it on
a large table.

The build holds the config to the other tables: a path's relations and
field exist, a set's `link` is a to-one relation to this table, the
fields a set reads exist and a `sum`, `min` or `max` reads a number,
a `where`'s tests fit their fields,
none is a `Secret<T>` field, and no formulas read one another in a
circle through another table. A set's table composes at least one
behavior, so that it keeps a change queue. In development mode a
publish makes the same checks against the published types, and a set
whose type is not published yet reads no rows until it is.

### Look a row up by a key

A line holds a product's code and a region, and no relation to the row
that holds the price. A lookup finds that row by its unique key:

```ts
export abstract class Line implements Formulas<Line, {
  lookups: { price: { schema: "Price"; key: { sku: "sku"; region: "region" } } };
  fields: {
    amount: { from: ["quantity", "price.unit"]; function: "lines.amount" };
  };
  permission: "lines.compute";
}> {
  @key id: AutoGenerate<Identity.UUID>;
  sku: string;
  region: string;
  quantity: number;
  amount?: number;
}
```

`key` names each field of the other table's key with the field of this
table that holds its value. Together they are the table's `@key` or
every field of one unique index of it, so a lookup finds one row or none.
An index with a condition or over an expression is no such key. `from`
reads a field of the row found, by the lookup's name and a dot. A key
field that holds no value finds no row, and no row gives no value.

- A lookup stays in the row's tenant and leaves out soft-deleted rows.
- The looked-up table composes at least one behavior, as a set's does,
  so that it keeps a change queue.
- A key is taken from what the row holds, and never from a formula
  field. It holds a string, a number, a boolean, an enum's value or an
  id. A lookup by the table's `@key` takes a text one.
- The build adds an index over the fields a lookup takes its key from,
  so a write of a price finds the lines that read it.

### Read the row before

A ledger's balance is the balance of the entry before plus this entry's
amount. `before` names an [Ordered](/superschematic/guides/ordered/)
field of the table, and the input reads the row next before this one in
its order:

```ts
export abstract class Entry implements Formulas<Entry, {
  before: { previous: "position" };
  fields: {
    balance: { from: ["previous.balance", "amount"]; function: "ledger.balance" };
  };
  permission: "ledger.compute";
}> {
  @key id: AutoGenerate<Identity.UUID>;
  account: Account;
  position: Ordered<{ within: "account" }>;
  amount: number;
  balance?: number;
}
```

The row before is the nearest one in the same group (`within`), of the
rows that are not soft-deleted. The first row of a group has none, and
its inputs hold no value. Write the function for that:
`(previous ?? 0) + amount`. The build adds an index over the group and the
position, so the read finds the one row.

A formula may read itself on the row before, as `balance` does. It then
waits for that row: `pending` names the input under `awaits` until the row
before is settled, and `staleFormulas` leaves out a row that only waits.
Each settle is a write that the next row hears, so a running total
settles in order, one row at a time, two messages of the queue a row. A
change at the head of a long group takes as long as the group is, and
changes of other tables run between its rows. It stops where a value did
not move.

That is the one circle a config may hold. Formulas that read one another
in a circle through a relation, a set or a lookup are refused, whether
the row before is on the way or not.

### What a formula shows of another row

The core reads the rows an input names by the rule the config states,
not by what the caller may read. What the function gives is a column of
this row, and whoever reads the row reads it. So a formula over linked
rows, a set or a lookup may tell a reader something of a row they may
not see: declare the inputs with that in mind.

A caller chooses which row a relation names, and a write of a relation to
a row they may not see is refused. Nothing holds a lookup's key or a
row's place in an order so. A lookup of a table that declares
[`@audience`](/superschematic/guides/api-routes/#a-tables-audience), and a `before` on a table
that declares one, are therefore refused by the build, a define and a
publish, and so is an `@audience` added later to a table that is looked
up or has a `before`.

No input, no key and no condition reads a `Secret<T>` or an
`Encrypted<T>` field.

## When a function fails

A host reports a failure instead of a value:

```json
{ "basis": "79af60db...", "errors": { "subtotal": { "class": "RangeError", "message": "quantity must be positive" } } }
```

The field settles with no value and the error, and every field that
reads it settles the same way, with the class `input`. A value the
field's type refuses settles as an error of class `invalid`. The same
inputs are not asked for again; a moved input makes the chain stale.

A set with more rows than a formula reads gives no value either:
`pending` lists it under the item's `failed`, and a settle fails the
field with the class `input` and the set's name. See [Limits](#limits).

## Let a person type over a formula

A cell of a spreadsheet takes a value typed over its formula. A formula
field does when its config marks it `overridable` (#1319):

```ts
subtotal: { from: ["quantity", "unitPrice"]; function: "lines.subtotal"; overridable: true };
```

A caller's create or update of that field is then written, not refused:

- **The write holds.** The field is no longer stale, `pending` and
  `staleFormulas` leave it out, and a settle that offers a value for it
  skips it with the reason `overridden`. Its own inputs may move and it
  does not follow them.
- **What reads it reads the value written.** A field that reads it is
  stale after the write and is computed from it, as from any input.
- **The row says so.** The computed field `overridden` holds who wrote
  each such field and when, by field: `{ "subtotal": { "by": "alice",
  "at": 1772323220000 } }`. The stored `settled` record of the field is
  that alone.
- **A write of no value is an override too.** The cell is the person's,
  and empty.
- **A stale value is not settled over it.** The value written is in the
  basis, so a host that read `pending` before the write is refused
  `moved` after it.

`recompute` gives the field back to its function:

```json
{ "fields": ["subtotal"] }
```

It answers `{ "recomputed": ["subtotal"] }`. The field is stale again,
with what reads it, and holds the value written until a settle computes
it anew. With no `fields` it gives back every overridden field of the
row, and a field that is not overridden is left as it is. It is a write
of the row and needs no permission of the formulas: who typed over a
cell may clear what they typed.

Mark the fields a person should be able to write, and no others. A
field that is not marked still refuses the write, so a stray edit does
not silently stop a column. An override outlasts a config that no
longer marks its field: only `recompute` ends one.

## Show errors and overrides in a view

A read of the row computes `errors` and `overridden` for the use. A
`@source` view of the table shows them as fields of its own with
`@computed`
([What a view holds](/superschematic/guides/api-routes/#what-a-view-holds)),
typed by the config's formula fields:

```ts
abstract class FormulaError {
  class?: string;
  message: string;
  input?: string;
}

abstract class LineErrors {
  subtotal?: FormulaError;
  total?: FormulaError;
}

@source("orders-db.Line")
export abstract class LineView {
  id: Identity.UUID;
  subtotal?: number;
  total?: number;
  @computed("formulas.errors") errors: LineErrors;
  @computed("formulas.overridden") overridden: Generic.JSON;
}
```

A reader then tells an empty cell from a failed one (`errors.subtotal`)
and a person's value from the function's (`overridden.subtotal`). The
build holds each declared type to the record the config gives, a member
per formula field and none required, and `Generic.JSON` holds either.
To list the rows with a failed field, filter on the stored `hasError`.
In development and runtime mode a row's read carries them as
`formulasErrors` and `formulasOverridden`. The API's generated UI
package links each formula field of the view's record to these members,
and reads one cell's state with `formulaCell`
([A formula field's state](/superschematic/guides/static-sites/#a-formula-fields-state)).

## Change a function

The core compares function names and never sees their bodies. When a
function's body changes, move the formula's `revision`:

```ts
total: { from: ["subtotal", "taxRate"]; function: "lines.total"; revision: "2" };
```

Every row's `total` is then stale at its next read. The stored
`hasStale` flag moves at a row's write, so list those rows once with
`staleFormulas` and `all: true`, which reads every row. Do the same
after adding Formulas to a table that has rows.

## Give a formula its source

A type defined while a server runs has no code to name. Its formula
gives `source` in place of `function`: one JavaScript or TypeScript
function of an object of its inputs, up to 8,192 bytes, kept with the
schema and versioned with it.

```json
{
  "name": "Line",
  "fields": [
    { "name": "quantity", "typeRef": { "name": "number" }, "required": true },
    { "name": "unitPrice", "typeRef": { "name": "number" }, "required": true },
    { "name": "subtotal", "typeRef": { "name": "number" } }
  ],
  "behaviors": [{
    "name": "Formulas",
    "config": {
      "permission": "lines.compute",
      "fields": {
        "subtotal": {
          "from": ["quantity", "unitPrice"],
          "source": "({ quantity, unitPrice }) => quantity * unitPrice"
        }
      }
    }
  }]
}
```

A field has a function or a source, never both. An edit of the source
makes the field stale like a moved `revision`, and `pending` gives the
source in place of the function's name.

A host runs a source in a QuickJS sandbox compiled to WebAssembly:
`@superschematic/formulas` in TypeScript, the crate
`superschematic-formulas` in Rust and the module `runtime/formulas/go` in
Go. All three run one engine, so a source gives the same value in each,
to the last bit. A function sees its inputs and JavaScript's built-ins
and nothing else: no network, no file, no clock, no `Math.random`, no
`eval`, and globals it cannot change, so the same inputs give the same
value. A call that runs past its budget, grows past its memory limit or
returns what JSON cannot hold fails with the class `timeout`, `memory`
or `result`. The budget is a count of steps, 200,000,000 unless the host
says otherwise, so a source stops at the same place on every machine.

Give development mode's TypeScript host the evaluator:

```ts
import { openFormulaEvaluator } from "@superschematic/formulas/node";
import { openDev } from "@superschematic/rules-handler/sqlite";

const dev = await openDev("dev.db", { formulas: await openFormulaEvaluator() });
```

With it:

- A define checks each source. One that does not compile, or is not a
  function, is refused with the evaluator's reason.
- A write that leaves a row stale settles the row's sources in the same
  transaction, so a create and an update answer with the values. On D1,
  which has no interactive transaction, the settle is a second batch.
- The host settles as its runner, holding the permission the config
  names. Who writes a row needs none.
- A publish computes the type's rows again, since a source may have
  changed. Pass `recalculate: "whenAsked"` to call `dev.recalculate(type)`
  yourself.
- A field that names a function is still yours to settle, and so is a
  field that waits on one.

A TypeScript source needs `stripTypes` in the evaluator's options, a
function that removes the type annotations. The evaluator checks that a
source compiles. Development mode has no compiler of schemas, so it does
not check the source against the types of the fields it reads: a value
the field's type refuses settles as an error of class `invalid`. A
[build and a publish in runtime mode](#check-a-source-against-its-fields)
do check them.

A host without an evaluator refuses to define or publish a field that
gives its source: the TypeScript host without the `formulas` option, and
[a Rust host](#rust-hosts) or [a Go host](#go-hosts) given none.

A generated TypeScript server takes one and settles it. A server, a job
or a worker whose database has a formula that gives its source depends
on `@superschematic/formulas`, makes the evaluator once when it starts,
and opens its repositories with it:

- A create, an update and a behavior operation that leave a row stale
  settle the row's sources in the same transaction, so the write answers
  with the values. On D1 the settle is a second batch.
- The server settles as `<api>/Formulas`, the subject a behavior worker
  of the API named `Formulas` would have, holding the permission the
  config names. Who writes a row needs none.
- A source that fails settles as the field's error, and the write
  stands. A settle the core refuses leaves the row stale, and the write
  stands too.
- A TypeScript source has its types removed when it runs. `check` and
  `build` [check them](#check-a-source-against-its-fields).
- A field that names a function is still your implementation's to
  settle with `pending` and `settle`, and so is a field that waits on
  one.
- Nothing computes the rows again when a source changes. A compiled
  server has no publish. Each row is stale by its hash and settles at
  its next write. To settle the rows sooner, sweep them from your
  implementation with `staleFormulas`.
- The build refuses a source with a syntax or a type error.

The evaluator's package is not published yet. Set the naming file's
[`[paths] formulas_typescript`](/superschematic/reference/naming/#pathsformulas_typescript)
to a checkout's `runtime/formulas/typescript` and build it there with
`bun install && bun run build`. Without the key the build writes such a
server no Dockerfile and says why. With it, the server's image builds the
package in its build stage, and
[generated CI](/superschematic/guides/stacks/#generated-ci)'s `check`
builds it before it installs the workspace, so a pull request type-checks
the server against it.

A server, a job or a worker that an environment places on
[Cloudflare Workers](/superschematic/guides/stacks/#deploy-to-cloudflare) runs the
same sources. Its bundle carries the engine as a WebAssembly module of its
own, `superschematic_formulas_quickjs.wasm`, 735 kB of the 64 MiB
Cloudflare allows a Worker. An isolate makes one evaluator, on its first
request or firing, and keeps it. The step budget and the memory limit are
the ones every host has. A source at its limit holds 32 MiB of the 128 MB
Cloudflare gives an isolate, and a source that loops uses the Worker's CPU
time until its budget stops it, about 0.3 seconds on a laptop. A Worker
whose database has no such formula carries no engine.

An API's [standalone bundle](/superschematic/reference/standalone-bundle/#bundlemjs)
carries the engine too. Its `formulas` namespace makes the evaluator,
which the host opens the bundle's repositories with.

Repositories you open yourself take the evaluator the same way:
`createOrm(pool, { formulas: evaluator })`, with `formulasCaller` for
who settles.

### Check a source against its fields

`superschematic check` and `superschematic build` type-check each source,
JavaScript or TypeScript, and so does a publish in
[runtime mode](/superschematic/guides/runtime-mode/#formulas-that-give-their-source).
An error names the table, the field, and the line and column in the
source:

```
schemas/services/shop-db/src/shop.schema.json: error: type Line: behavior Formulas config: fields: subtotal's source, line 1, column 41: 'unitPrice' is possibly 'undefined'.
```

The check holds a source to what the host hands it, and its answer to the
formula field's type:

- An input a row may lack may be `undefined`: a field that is not
  `required`, a path, a value read by key or from the row before, and the
  `min` or `max` of a set. Give it a default,
  `({ quantity, unitPrice = 0 }) => quantity * unitPrice`, or test it.
- An input another source computes may be `undefined` only when that source
  can answer none. One a named function computes, or a person may type
  over, always may.
- An enum is its values, so a source answers one of them, not any string.
- A decimal column is `string | number` on a generated server, whose
  database driver may hand its text: write `Number(price)`. In runtime
  mode it is a number.
- A date-time is a number of milliseconds on a generated server and ISO
  text in runtime mode, both as an input and as the answer. An answer is
  a time of the years 1 to 9999, and a part of a millisecond is dropped.
- A field of a number scalar takes a number, whatever the scalar's name.
  One of whole numbers, such as `Finance.Money`, takes no fraction: a
  source rounds, or its field fails with the class `invalid`.
- An object, a map and a list are values, not their JSON text, on every
  database: from the row, a path, a set, a row read by key and the row
  before.
- A field that holds any JSON is `any`.
- A source may answer `null` or nothing, which leaves the field empty.
- The library is JavaScript's own, without what the sandbox lacks: `Date`
  and `Intl` are errors, and so are `fetch` and `document`.

JavaScript need declare no types: a parameter the check knows no type of
is `any`. A schema with no source starts no type checker.

### Rust hosts

The Rust hosts of development mode, of runtime mode and a generated Rust
server run the same sources by the same rules: a define and a publish
check that each source compiles, a write settles in its own transaction
as the host, and a publish computes the type's rows again. The Rust
evaluator runs JavaScript alone. It takes no TypeScript source, and says
so.

The evaluator is a crate a host takes when it wants one. A host without
it compiles none of the engine:

```rust
use std::sync::Arc;
use superschematic_formulas::Evaluator;

let evaluator = Arc::new(Evaluator::new()?);
let dev = superschematic_rules_dev::Dev::open("dev.db")?.with_formulas(evaluator.clone());
let runtime = superschematic_rules_runtime::Runtime::open("shop.db")?.with_formulas(evaluator);
```

`superschematic-dev` built with the `formulas` feature has one:

```sh
cargo run -p superschematic-rules-dev --features server,formulas \
  --bin superschematic-dev -- --db dev.db
```

[Runtime mode](/superschematic/guides/runtime-mode/#formulas-that-give-their-source)
says how a publish computes rows again while the servers go on. A plan
there can
[try a draft's sources on a few rows](/superschematic/guides/runtime-mode/#try-a-draft-on-rows)
before it is published.

A generated Rust server, job or worker whose database has a formula that
gives its source depends on the evaluator, starts it once before it
serves, and settles as a generated TypeScript server does. A process that
serves several APIs settles as the first of them whose database has such
a formula. Set the naming file's
[`[paths] formulas_rust`](/superschematic/reference/naming/#pathsformulas_rust)
and `rules_adapter_rust` to a checkout's crates; the build refuses such a
server while either is unset.

### Go hosts

The Go host of development mode and a generated Go server run the same
sources by the same rules. The evaluator is a Go module,
`github.com/parable-work/superschematic/runtime/formulas/go`, which links
no C. It runs JavaScript alone, as the Rust one does. A development host
refuses a TypeScript source at its define, and a generated server settles
one as an error of class `compile`.

Give the host the evaluator:

```go
import (
	formulas "github.com/parable-work/superschematic/runtime/formulas/go"
	ruleshandler "github.com/parable-work/superschematic/runtime/rules-handler/go"
)

evaluator, err := formulas.New()
if err != nil {
	return err
}
options := ruleshandler.ServeOptions{
	Formulas: &ruleshandler.FormulaSettling{Evaluator: evaluator},
}
outcome, err := ruleshandler.Serve(ctx, store, request, rc, options)
```

A publish through `Serve` does not compute the type's rows again. Call
`ruleshandler.Recalculate` with the same options after it. Until then each
row settles at its next write.

A generated Go server, job or worker whose database has a formula that
gives its source depends on the evaluator, starts it once before it
serves, and settles as a generated TypeScript server does. A process that
serves several APIs settles as the first of them whose database has such
a formula. In a checkout, set the naming file's
[`[paths] formulas_go`](/superschematic/reference/naming/#pathsformulas_go)
to its `runtime/formulas/go`. Without the key, a build from a checkout
writes such a server no Dockerfile and says why.

The engine is WebAssembly, which the module compiles to machine code on
amd64 and arm64 machines that run Linux, macOS, Windows, FreeBSD or
NetBSD. On any other it interprets it: the values are the same, and a
source takes some forty to a hundred times as long.

## Limits

A config holds up to 64 formula fields of up to 16 inputs each, and up
to 16 sets, 16 lookups and 4 rows before, each read by at least one
field. A set's `where` holds up to 8 fields, each with a value or its
tests, and its `or` up to 8 such conditions.
A set reads at most 10,000 rows, and one handed as `fields`
hands at most 1,000 rows of up to 16 fields. Every write of a row
reads its sets again, so a row with large sets costs more to write.
A lookup of a table that declares `@audience`, and the row before on
such a table, are not inputs. A formula is a column's: a row whose function
differs is another column, or an input the function branches on, and a
cell of any type is not a formula's to give. A named function runs in your host, outside the
command that changed an input, so a row can be read while stale; check
`stale` or filter on `hasStale`.

## Try the scenario

Run the [simulator](/superschematic/guides/behavior-simulation/) from the
repository root. The scenario covers a refused write of a formula
field, a chain settled by one call, a moved basis, a recalculation that
stops early and a failed function. It also covers an order that reads
its customer through a path and its lines as a set, and a value typed
over a formula.

```sh
cd runtime/engine/rust
cargo run --locked -p superschematic-rules-testkit --bin superschematic-simulate -- \
  rules-testkit/examples/formulas.json --explain
```
