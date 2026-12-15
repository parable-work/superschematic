---
title: Recover an uncertain provider result with ExternalAction
description: Claim one durable request, keep its idempotency key across attempts, and recover if the provider succeeds before the adapter records a receipt.
---

An account provider creates an account and the adapter crashes before
recording the reply. Sending the request again could create a second
account. ExternalAction keeps the request on a row and makes the missing
reply an explicit `unknown` outcome. A worker, a provider lookup or an
operator can resolve that outcome according to the provider's guarantees.

## Declare one intent per row

```ts
import { Identity } from "superscalar";
import { AutoGenerate, ExternalAction, key } from "@superschematic/db";

export abstract class Provision implements ExternalAction<Provision, {
  recovery: "query";
  leaseMs: 60000;
  requestPermission: "provision.request";
  workerPermission: "provision.send";
  reviewPermission: "provision.resolve";
}> {
  @key id: AutoGenerate<Identity.UUID>;
}
```

Use a stable row ID for one business action. Give the adapter only the
worker permission. Reserve the review permission for trusted operators.
Each caller needs a named subject of at most 256 UTF-8 bytes.
The lease defaults to one minute and accepts 1,000 through 86,400,000
milliseconds. Choose a duration long enough for the adapter's timeout
and the commit of its report.

Call `requestAction` with `{ request: { account: "desk-42" } }`. The
commit saves the immutable request and queues `dispatch` with a generated
`key` and `attempt: 1`. Repeating the same request on the same row, even
with a different JSON property order, returns the current status without
another dispatch. A different request on that row receives `intent_exists`.
A second row represents independent work.

## Commit the claim before contacting the provider

Run the table's Behavior worker for both deadlines and events. The
adapter owns the provider connection. Use the event's row key to find
the row and its **payload key** as the stable provider operation ID.

1. Call `claimAction` with the dispatch payload `{ key, attempt }`.
   Commit the claim. It returns the saved request and `leaseUntil` in
   epoch milliseconds. A duplicate dispatch that receives
   `stale_attempt` has no send to perform.
2. After that commit, send the saved request with the same provider key
   on every attempt. Stop work if the claim has expired. The database
   lease cannot cancel a call already in flight at the provider.
3. As the same worker subject, call `reportAction` with `key`, `attempt`,
   `outcome`, an optional provider `reference` and a `receipt`. Use
   `succeeded` or `failed` only for a definitive result. Both require a
   receipt and queue `actionCompleted`. For a lost connection or an
   ambiguous response use `unknown`. Its receipt is optional.

[Event sinks](/superschematic/reference/event-sinks/#delivery) run inside
the event transaction and may repeat. A sink can hand the ticket to a
durable job. Keep the provider call outside the transaction that claims
the attempt. If the adapter crashes without reporting, the deadline
worker records `unknown` and emits `actionUnknown`. A late report gets
`stale_attempt` at the exact lease boundary, even if the deadline worker
has yet to run. Read `getAction` to check what committed.

## Recover an unknown result

The initial request pins the recovery policy. Changing the table's
configuration affects new intents. Each recovery operation takes the
current `key` and `attempt`. A retry queues another `dispatch` with the
same key and a higher attempt number.

| Policy | What to do |
| --- | --- |
| `idempotent` | Call `retryAction` only while the provider guarantees deduplication for this key. Use the same request and key on every send. |
| `query` | Look up the provider's result. Call `reconcileAction` with its `outcome`, `receipt` and optional `reference`. A definitive success or failure closes the intent. Only `absent` authorizes a new send. |
| `manual` | An operator investigates, then calls `resolveAction` with `decision` set to `succeeded`, `failed` or `retry`, plus a `receipt` documenting the decision and an optional `reference`. |

A missing record from an eventually consistent lookup is inconclusive.
Use `absent` only if the provider guarantees the earlier send cannot
still take effect. Leave ambiguous results unknown. An operator can
resolve any policy. After 16 sends, no further send is allowed. The
unknown event directs the case to manual review.

ExternalAction authorizes a new attempt when explicitly asked. Use
Retries to pace job attempts and Reconcile to track provider state in a
Workflow when needed. Neither changes the recovery policy.

## Inspect the result

Any of the three configured permissions allows `getAction`. It returns
`idle` before a request, then `pending`, `claimed`, `unknown`, `succeeded`
or `failed`. Its history preserves each holder, lease, outcome and
recovery decision, including the operator's identity. The request body
is returned only by a successful claim. Use nonempty JSON objects up to
16 KiB for requests and 2 KiB for receipts. Provider references can have
up to 256 characters. Keep credentials outside the row and receipts.

The row cannot be deleted through the core while an action is pending,
claimed or unknown. Deleting a completed row also deletes its history.
Keep the row for as long as callers might need to repeat the request or
inspect the receipt.

## Simulate a lost acknowledgment

Run the [simulator](/superschematic/guides/behavior-simulation/) from the
repository root.

```sh
bin/superschematic simulate runtime/engine/rust/rules-testkit/examples/external-action.json --explain
```

The adapter claims attempt one and sends no report. Its lease expires.
A blind retry gets `recovery_required`. The next step supplies a
successful provider lookup. The final request returns the saved receipt
without creating a second dispatch. The simulation performs no network I/O.
