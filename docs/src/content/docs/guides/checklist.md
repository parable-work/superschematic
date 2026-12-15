---
title: Gate a release with Checklist
description: Require named checks before a Workflow transition and invalidate the checks affected by an edit.
sidebar:
  order: 4.715
---

A release needs a successful QA run and published release notes. If the
artifact changes, QA has to run again. Editing the title can leave both
checks intact. Checklist keeps the latest answer for each requirement and
reports which items still block each destination.

## Declare the requirements

```ts
import { Identity } from "superscalar";
import { AutoGenerate, Checklist, Workflow, key } from "@superschematic/db";

export abstract class Release implements Checklist<Release, {
  items: {
    qa: { permission: "release.qa"; resetOn: ["artifact"] };
    notes: {};
  };
  gates: { released: ["qa", "notes"] };
  frozenIn: ["released"];
}> {
  @key id: AutoGenerate<Identity.UUID>;
  title: string;
  artifact: string;
  status: Workflow<{
    states: ["draft", "released"];
    transitions: [{ from: "draft"; to: "released" }];
  }>;
}
```

Each gate names a destination state and the items required to enter it.
A gate cannot cover the initial state. If the table has several Workflows,
set `status` to the field whose Workflow supplies the states. Each
`resetOn` entry must name a readable field owned by this table.

## Record and inspect a check

Call `recordCheck` on the release with the result and its supporting
evidence. The host supplies the caller and timestamp.

```json
{ "item": "qa", "complete": true, "evidence": "Run 481 passed on artifact v1" }
```

An item with a permission requires it to record or withdraw the check.
To withdraw, send `complete: false` with the reason in `evidence`.
Both `recordCheck` and the read-only `getChecklist` return the same shape.

```json
{
  "checks": [
    { "item": "qa", "actor": "bob", "changedAt": 4, "complete": true, "evidence": "Run 481 passed on artifact v1" }
  ],
  "missing": { "released": ["notes"] }
}
```

A transition to `released` now fails with `checks_missing` and the
outstanding names. When a covered field changes, the affected check
becomes incomplete and gains an `invalidatedAt` timestamp. Restoring the
previous value later still requires a new check. Once released, the
`frozenIn` rule refuses edits to the checks or their inputs with
`checks_closed`.

Checklist stores one record per item. For several independent signers,
compose Approvals as well. To pin the version of another row and keep
review history, use [Evidence](/superschematic/guides/evidence/).

## Try the scenario

Run the [simulator](/superschematic/guides/behavior-simulation/) from the
repository root. The scenario covers a denied QA attempt, withdrawal,
an edit and revert, a second test run and a frozen release.

```sh
cd runtime/engine/rust
cargo run --locked -p superschematic-rules-testkit --bin superschematic-simulate -- \
  rules-testkit/examples/checklist.json --explain
```
