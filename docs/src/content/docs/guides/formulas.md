---
title: Compute columns with Formulas
description: Declare fields a named function computes from other fields of the row, formula fields among them, and settle them in dependency order.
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
the same table, and may name another formula field. A General schema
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
`hasStale` and `hasError`. A read of the row adds two computed fields:
`stale`, the names in dependency order, and `errors`, by field.

A caller cannot write a formula field. A create that gives one a value,
and an update that would change one, is refused at the field with the
rule `formula`.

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

## When a function fails

A host reports a failure instead of a value:

```json
{ "basis": "79af60db...", "errors": { "subtotal": { "class": "RangeError", "message": "quantity must be positive" } } }
```

The field settles with no value and the error, and every field that
reads it settles the same way, with the class `input`. A value the
field's type refuses settles as an error of class `invalid`. The same
inputs are not asked for again; a moved input makes the chain stale.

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
API server over a table with such a field. A generated TypeScript
server takes one, and its implementation settles it with
`@superschematic/formulas` and the `pending` and `settle` operations.

## Limits

A config holds up to 64 formula fields of up to 16 inputs each. A
formula reads its own row: an input through a relation, a range of
other rows and an aggregate are not inputs yet. A named function runs in
your host, outside the command that changed an input, so a row can be
read while stale; check `stale` or filter on `hasStale`.

## Try the scenario

Run the [simulator](/superschematic/guides/behavior-simulation/) from the
repository root. The scenario covers a refused write of a formula
field, a chain settled by one call, a moved basis, a recalculation that
stops early and a failed function.

```sh
cd runtime/engine/rust
cargo run --locked -p superschematic-rules-testkit --bin superschematic-simulate -- \
  rules-testkit/examples/formulas.json --explain
```
