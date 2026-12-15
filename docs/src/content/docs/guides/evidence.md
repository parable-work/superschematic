---
title: Review source versions with Evidence
description: Require a fresh review of cited sources before a Workflow transition and keep a history of earlier reviews.
sidebar:
  order: 4.72
---

A reviewer checks a decision against two source documents. Another writer
edits one document before the decision goes live. Evidence checks both
sources again when someone tries to publish and blocks the transition until
a reviewer checks the new version.

## Declare the source and the gate

Use an empty Evidence config on each source table. On the decision, list
the source types reviewers may cite, the states that require reviewed
evidence and the permission needed to record a review.

```ts
import { Identity } from "superscalar";
import { AutoGenerate, Evidence, Workflow, key } from "@superschematic/db";

export abstract class Source implements Evidence<Source, {}> {
  @key id: AutoGenerate<Identity.UUID>;
  text: string;
}

export abstract class Decision implements Evidence<Decision, {
  schemas: ["Source"];
  gatedStates: ["published"];
  reviewPermission: "docs.review";
}> {
  @key id: AutoGenerate<Identity.UUID>;
  status: Workflow<{
    states: ["draft", "published"];
    transitions: [{ from: "draft"; to: "published" }];
  }>;
}
```

A decision must start outside the gated states. If the type has several
Workflows, set `status` to the use ID of the one to guard. For a named
Workflow state, the gate uses the destination's category. Workflow
rejects a conflicting `to` before the gate runs.

## Record a review

1. Read the source row as the reviewer. Keep its key, `evidenceOrigin`
   and `_version` together with the content the reviewer sees.
2. After checking the content, invoke `cite` on the **decision**. Pass
   `{ schema: "Source", id: source.id, origin: source.evidenceOrigin, version: source._version }`.
   If the row changed during review, read and review it again.
3. Invoke Workflow's `transition` with `{ to: "published" }`. The caller
   must be able to read every cited source, even if a different person
   recorded the reviews.

The gate requires at least one citation. For each cited type and key, the
most recent review must match the current row. A changed version, deleted
row, hidden row or missing review produces the same `review_required` veto.
Reusing the key of a deleted source starts a new origin, even when the
version starts again at one.

A reviewer can call `listStale` on the decision. Its `needsReview` flag
covers all these cases. The `items` list includes only changed sources
that caller can still read. After reviewing the updated content, call
`revalidate` with the same four parameters as `cite`, using the new
version and origin. Each successful call appends a numbered entry to the
decision's `reviews` sub-table, recording who reviewed which source version
and when. The history lasts until the decision is deleted. All three
operations require `reviewPermission`.

The check runs with the transition. Later source edits do not move a
published decision back to draft. Route source writes through the rules
host so writers and reviewers take the same source locks. A direct SQL
writer can bypass those locks.

## Try a publication race

Run the [simulator](/superschematic/guides/behavior-simulation/) from the
repository root.

```sh
bin/superschematic simulate runtime/engine/rust/rules-testkit/examples/evidence.json --explain
```

The fifth step attempts to publish after an edit. Its refusal has an
empty `rows` list. After the second review, the last step moves the
decision to `published`.
