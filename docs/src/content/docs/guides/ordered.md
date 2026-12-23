---
title: Keep rows in an order a person sets
description: Give a table's rows a position each, move one with one write, and read them back in that order.
sidebar:
  order: 4.74
---

A sheet has rows, and a person drags one above another. The order is
theirs: no column of the row decides it. Ordered keeps a position on
each row, gives a new row the end of its group, and moves a row by
writing that row alone.

## Declare the order

```ts
import { Identity } from "superscalar";
import { AutoGenerate, Ordered, Relation, key } from "@superschematic/db";

export abstract class Row {
  @key id: AutoGenerate<Identity.UUID>;
  sheet: Relation<Sheet>;
  title: string;
  rank: Ordered<{ within: "sheet" }>;
}
```

`rank` is the row's position. `within` names an own field or a to-one
relation of the table, and each of its values is a group ordered among
its own rows: here, each sheet's. Rows whose `within` holds no value are
a group too. Leave the config out, `rank: Ordered`, for one order over
the whole table.

A type defined in development or runtime mode lists the same use under
`behaviors`:

```json
{ "name": "Ordered", "field": "rank", "config": { "within": "sheet" } }
```

The build and the core refuse a `within` that names no field of the
table. The build and a define also refuse one that holds a list, a map
or JSON, and one that is `Secret<T>`.

## What a position is

A position is an order key: text of digits and letters that sorts by
code point, with a key between any two. The first row of a group takes
`V`. A row put at an end takes a step past it (`V0001`, `V0002`), so the
keys of rows added one after another stay five characters or fewer. A
row moved between two others takes the key halfway between theirs
(`V0000V`), and no other row is renumbered. A key grows by a character
about every six moves into one place.

The column is the field's own (`rank`), `TEXT COLLATE "C"` on Postgres
so SQL orders it the way the keys were made, with a plain index. A row
made before the table composed Ordered holds `null` until a move or
[`arrange`](#arrange-a-whole-group) places it, and reads after the rows
that hold a position.

Only the use's operations change a position. A create or an update that
gives `rank` is refused:

```text
Row: rank: rank is behavior Ordered's field: only its operations change it
```

## Move a row

| Operation | Parameters | What it does |
| --- | --- | --- |
| `moveBefore` | `{ id }` | Puts the row directly before the row `id` of its group. |
| `moveAfter` | `{ id }` | Puts the row directly after the row `id` of its group. |
| `moveToStart` | `{}` | Puts the row before every row of its group. |
| `moveToEnd` | `{}` | Puts the row after every row of its group. |

Each answers `{ position }`, the row's new position. A move beside a row
that leaves the row where it is writes nothing. A move names another row
of the same group: a row of another sheet is refused, and so is a row
that holds no position yet.

In development and runtime mode an operation is a `POST` to the row:

```sh
curl -X POST "$API/namespaces/default/schemas/Row/instances/$ROW/operations/moveBefore" \
  -H 'content-type: application/json' -d '{"id": "'$OTHER'"}'
```

A create puts its row at the end of its group. An update that changes
what `within` holds moves the row to the end of the group it joins. A
delete leaves the other rows' positions as they were.

On a table with `deletedAt`, a restored row keeps its position. When a
live row has taken it since, the restored row goes directly after that
one. A row restored into another group goes to its end.

On a table that composes [Tree](/superschematic/guides/tree/) with
`order`, `moveTo` changes the group and the place in it at once.

## Arrange a whole group

`arrange` is the table's operation. It takes every row of one group, in
the order wanted, and gives new positions to the fewest rows that make
it so:

```json
{ "ids": ["r3", "r1", "r2"], "within": "8Qm…" }
```

`within` is the group's value, a sheet's id here, `null` for the rows
that hold none, and absent when the config names no `within`. The answer
lists the rows it moved, `{ "moved": [{ "id", "position" }] }`. Rows
already in the order wanted keep their positions, so dragging one row
writes one row, and a list already in order writes none. A row with no
position is given one.

`arrange` is refused a row that is not of the group, a row listed twice
and a list that leaves a row of the group out. It takes up to 10,000
rows.

## Read the rows in order

A list of the type with no `sort` reads its rows in this order: by what
`within` holds, then by position, then by key, a page at a time. A row
with no position comes after the rows of its group that have one, and
the rows whose `within` holds no value come last. A list that gives a
`sort` is sorted as it says. Sort or filter on the field by its name
(`rank`) like any column.

This holds in development and runtime mode and in a generated API
server, in Go, TypeScript and Rust, on Postgres and on SQLite. A
generated list route that declares no `SortBy` reads in this order. One
that declares a `SortBy` reads in the caller's sort or its `defaultSort`
([Pages](/superschematic/guides/api-routes/#pages)).

A generated repository does the same: `FindPage` (`findPage`,
`find_page`) with no sort reads the table's order, where any other
table's reads by key. So does an include that limits the rows of each
parent and gives no order, in Go on Postgres and in TypeScript. A text
or enum `within` is compared by code point, whatever the column's
collation, so every mode reads one order. `within` orders the page
without being a sort field: no caller sorts by a relation. `FindMany`
with no order still returns rows in no set order.

In a generated server the cursor is still the last row's key. In this
order a cursor whose row was deleted is refused, as in any order by a
column other than the key. A cursor issued before a deploy that brings
this order pages in the new order from that row on, so start such a list
again from its first page.

## Two moves at once

Each group keeps one row of the use's own table (`row_rank_ends`): the
lowest and the highest position the group has given. Every placement
writes it held to the version it read, so of two placements in one group
at once, one runs again against what the other wrote, and two rows never
take one position. Placements in different groups do not wait on one
another.

The core keeps no unique index on the position. Raw SQL that writes the
column runs none of these rules. Add an index of your own to hold it
there:

```ts
@index<Row>(["sheet", "rank"], { unique: true })
```

## Change the config

Ordered can be added to a table with rows, and removed from one. A row
made before then holds no position until a move or `arrange` places it.
While the table has rows, `within` stays: positions given within each
sheet are not unique across the table. Runtime mode's publish, and its
plan, refuse such a change
([A behavior's config](/superschematic/guides/runtime-mode/#a-behaviors-config)).
Development mode's publish asks no behavior.

## Limits

`moveBefore` and `moveAfter` read the row named and its one neighbor on
the side the row goes to, not the rows of the group. Runtime mode and a
generated server find the neighbor with one read on the position's
index. That index holds the position alone, so the read passes rows of
other groups whose positions lie between the two. Development mode finds
the neighbor among the table's rows.
`moveToStart`, `moveToEnd` and a create read one row. `arrange` reads
its whole group.

## Try the scenario

Run the [simulator](/superschematic/guides/behavior-simulation/) from the
repository root. The scenario covers creates at the end of a sheet, a
move that writes one row and one that writes none, a refused move
beside a row of another sheet, a refused write of the position, an
arrange and a row that changes sheet.

```sh
cd runtime/engine/rust
cargo run --locked -p superschematic-rules-testkit --bin superschematic-simulate -- \
  rules-testkit/examples/ordered.json --explain
```
