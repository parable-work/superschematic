---
title: Compute columns with Formulas
description: Declare fields a named function computes from other fields of the row, formula fields among them, from linked rows and from the rows that point at it, and settle them in dependency order.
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

A `where` names string, number, boolean and enum fields. `gt`, `gte`,
`lt` and `lte` take a number or a string field, and an operand of the
same kind. A boolean and an enum have no order. A date and a date-time
field are not taken yet.

Each of these is refused, and the refusal names the set, the field and
the test:

| Mistake | Refused by |
| --- | --- |
| A test `where` does not have, an empty object of tests, `gt: true`, an `isNull` that is no boolean, an `in` that is no list | the build, a define and a publish, as the config's shape |
| `gt`, `gte`, `lt` or `lte` on a boolean or an enum field | the build, and a publish in development mode |
| `gt`, `gte`, `lt` or `lte` on a number field with a string operand, or on a string field with a number | the build, and a publish in development mode |

A write of a set's row that moves it into or out of the condition makes
the fields that read the set stale on the row it points at, whichever
test it crossed. A write that leaves the row on the same side changes
nothing a set holds, and flags nothing.

A `where` has no `or`, and no condition on a path: it reads the set's
own rows and nothing they link to.

What makes a field stale depends on which kind of input moved:

| What was written | When the field shows stale |
| --- | --- |
| The row itself | in the same command, as before |
| A row of a set (created, updated, deleted, or moved to another parent) | when the runner next runs the set table's change queue, which sets `hasStale` on the row it points at, and on the row it pointed at before |
| A row a path reaches | at the next read of the row: `stale` is judged against the linked row as it is, and `hasStale` moves at the row's next write |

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
    { "name": "quantity", "typeRef": { "name": "number" } },
    { "name": "unitPrice", "typeRef": { "name": "number" } },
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

`@superschematic/formulas` runs a source in a QuickJS sandbox compiled
to WebAssembly. A function sees its inputs and JavaScript's built-ins
and nothing else: no network, no file, no clock, no `Math.random`, no
`eval`, and globals it cannot change, so the same inputs give the same
value. A call that runs past its budget, grows past its memory limit or
returns what JSON cannot hold fails with the class `timeout`, `memory`
or `result`.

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
source compiles. It does not check the source against the types of the
fields it reads. A value the field's type refuses settles as an error of
class `invalid`.

A host without an evaluator refuses to define a field that gives its
source: the Rust development server, runtime mode, and the TypeScript
host without the `formulas` option. The build refuses a Go or a Rust
API server over a table with such a field.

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
- A TypeScript source has its types removed, not checked.
- A field that names a function is still your implementation's to
  settle with `pending` and `settle`, and so is a field that waits on
  one.
- Nothing computes the rows again when a source changes. A compiled
  server has no publish. Each row is stale by its hash and settles at
  its next write. To settle the rows sooner, sweep them from your
  implementation with `staleFormulas`.
- The build checks no source. One that does not compile settles as an
  error of class `compile` at a row's write.

The evaluator's package is not published yet. Set the naming file's
[`[paths] formulas_typescript`](/superschematic/reference/naming/#pathsformulas_typescript)
to a checkout's `runtime/formulas/typescript` and build it there with
`bun install && bun run build`. Without the key the build writes such a
server no Dockerfile and says why. Generated CI does not build the
package yet.

A server, a job or a worker that an environment places on Cloudflare
Workers is refused over such a database: a Workers bundle carries no
evaluator yet. Run it in a container, or name a function for the field.

Repositories you open yourself take the evaluator the same way:
`createOrm(pool, { formulas: evaluator })`, with `formulasCaller` for
who settles.

## Limits

A config holds up to 64 formula fields of up to 16 inputs each, and up
to 16 sets, each read by at least one field. A set's `where` holds up
to 8 fields, each a string, a number, a boolean or an enum, with a
value or its tests; it has no `or` and no condition on a path.
A set reads at most 10,000 rows, and one handed as `fields`
hands at most 1,000 rows of up to 16 fields. Every write of a row
reads its sets again, so a row with large sets costs more to write.
A lookup of a row by a field's value and the row before in an order
are not inputs yet. A formula is a column's: a row whose function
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
