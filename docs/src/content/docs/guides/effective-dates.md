---
title: Schedule prices and policies with EffectiveDates
description: Look up a price by business date, correct a past interval, and keep the exact version used at checkout.
---

A merchant approves a price increase today for February 1. A January 31
order still costs $12.99. A February 1 order costs $13.99. If the
merchant later corrects the first six days of February to $11.99, a receipt for the
completed order should still show $13.99.

**EffectiveDates** keeps a schedule on each row and resolves a business
date when asked. No worker needs to run at midnight. For the separate
question of what the database contained when someone made an edit, see
[versioned tables](/superschematic/reference/versioned-tables/).

## Use one row per business key

Attach the Behavior to the row that identifies a price, such as a product
in one currency. All callers editing that price must use the same row.
Two different rows have independent schedules.

```ts
import { Identity } from "superscalar";
import { AutoGenerate, EffectiveDates, key } from "@superschematic/db";

export abstract class Price implements EffectiveDates<Price, {
  valueType: "integer";
  writePermission: "price.edit";
  readPermission: "price.read";
}> {
  @key id: AutoGenerate<Identity.UUID>;
}
```

Use `integer` for minor currency units such as cents. It accepts whole
numbers in the JavaScript safe integer range. Other options are `number`,
`string`, `boolean` and `object`. For example, an object can hold a return
policy such as `{"refund":{"days":30}}`. The object option checks the
outer type. Validate its specific fields in your application.

`writePermission` is required. Set `readPermission` to restrict date and
version lookups. If omitted, anyone who can read the row can perform
those lookups. Publishing a change to `valueType` or removing EffectiveDates
requires an empty table so existing versions remain readable.

## Schedule a change

Dates use `YYYY-MM-DD` with years 0001 through 9999. Choose the business
date in the relevant market before calling the Behavior. An interval
includes `from` and excludes `until`. Omitting `until` on `schedule` leaves
the interval open.

1. Call `schedule` with `{"from":"2027-01-01","value":1299}`. Keep the
   returned `version` string, shown below as `v1`.
2. A second `schedule` for February would overlap the open interval and
   return `interval_overlap`. Instead, call `supersede` with
   `{"version":"v1","from":"2027-02-01","value":1399}`, substituting
   the actual version.
3. Call `resolveAt` with `{"date":"2027-02-01"}`. The result includes the
   price that starts that day. Here and below, version IDs are shortened
   for readability.

```json
{
  "found": true,
  "active": true,
  "interval": { "version": "v2", "from": "2027-02-01", "value": 1399 }
}
```

If the price already has a known end, you can also schedule an adjacent
interval starting on that exact date. A date in a gap returns
`{"found":false}`. Handle that case explicitly at checkout.

## Keep a receipt through corrections

Store the business key, the business date and the returned `interval`
on the order when committing the purchase. Use that snapshot to render
the receipt. The application owns this step. Keeping a copy also protects
the receipt if someone deletes the price row and its history.

To correct just the first six days of February, call `supersede` with
the following parameters.

```json
{ "version": "v2", "from": "2027-02-01", "until": "2027-02-07", "value": 1199 }
```

The edit replaces only dates inside the named active interval. Leaving
out `until` inherits the original end. The result contains the replacement
`interval` and a `retained` array of new version IDs for any untouched
prefix and suffix, in date order.

| Lookup after correction | Result |
| --- | --- |
| `resolveAt` on January 31 | 1299 |
| `resolveAt` on February 1 | 1199 |
| `resolveAt` on February 7 | 1399 |
| `getEffectiveVersion` with `{"version":"v2"}` | The original 1399 snapshot with `active: false` |

`cancel` takes `{"version":"…"}` and retires that entire interval. It
leaves a gap. It never revives an earlier price. Both cancellation and
correction retain the original snapshot for version lookups.

Writers lock the business key before reading intervals and commit
changes with the owning row. An overlapping schedule or an edit to an
already retired version fails without changing the schedule. If you get
`inactive_version`, resolve the date again and review the replacement
before retrying.

## Replay the example

From the repository root, run the price changes, correction, pinned
lookup and cancellation against the simulator.

```sh
make simulator
superschematic simulate runtime/engine/rust/rules-testkit/examples/effective-dates.json --explain
```
