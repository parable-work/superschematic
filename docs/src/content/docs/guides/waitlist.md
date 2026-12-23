---
title: Offer returned inventory with Waitlist
description: Let customers queue for one unit of Stock and accept an expiring offer backed by a real hold.
sidebar:
  order: 4.73
---

Alice tries to reserve the last ticket. It has already sold, so she
chooses to join the waitlist. Bob joins next. When a ticket becomes
available, Alice gets a minute to accept. If she declines or misses the
deadline, the ticket becomes available to Bob.

## Define the claim and its stock

Create one claim per request. The claim has a to-one relation to a
[Stock table](/superschematic/guides/commerce/) and a field that identifies
the claimant. Waitlist uses the resource and Workflow selected by Holds.

```ts
import { Identity } from "superscalar";
import { AutoGenerate, Holds, Relation, Stock, Waitlist, Workflow, key } from "@superschematic/db";

export abstract class Product implements Stock<Product, {
  permission: "inventory.adjust";
}> {
  @key id: AutoGenerate<Identity.UUID>;
  sku: string;
}

export abstract class Claim implements
  Holds<Claim, {
    holds: { unit: { link: "stock"; quantity: 1 } };
    takeOn: ["offered"];
    commitOn: ["accepted"];
    releaseOn: ["released"];
  }>,
  Waitlist<Claim, {
    claimant: "customer";
    offered: "offered";
    accepted: "accepted";
    released: "released";
    offerPermission: "queue.promote";
    offerMs: 60000;
  }>
{
  @key id: AutoGenerate<Identity.UUID>;
  customer: string;
  stock: Relation<Product>;
  status: Workflow<{
    states: ["draft", "offered", "accepted", "released"];
    transitions: [
      { from: "draft"; to: "offered" },
      { from: "draft"; to: "released" },
      { from: "offered"; to: "accepted" },
      { from: "offered"; to: "released" }
    ];
    outcomes: { released: "neutral" };
  }>;
}
```

Use these four transitions with the state names you choose. Keep both
release transitions open to the expiry worker. Other guards on the claim
must also allow release. If the type has several Workflows, set
`Holds.status` to the Workflow field to use.

A claim takes exactly one unit. Stock must have backorders disabled.
Multi-unit requests and Calendar intervals need a different allocation
policy. Queue order applies within one claim table and resource. Route all
competing requests through that table to preserve the order.

Install Waitlist on an empty claim table. Publishing refuses to add it
to a type with existing rows. For a SQL migration, finish existing
reservations first and direct new requests to a fresh claim table.
Keep the resource relation and Workflow selection fixed while requests
are active. Use the rules host for claim writes so the queue, holds and
deadlines stay together.

## Reserve or join

1. Create a claim with the customer's subject and product. Call
   `reserve` as that customer. It succeeds only if no earlier claim is
   waiting and the product has a unit to hold.
2. After an `unavailable` or `waitlist_order` refusal, ask whether the
   customer wants to wait. Call `join` separately. The refused command
   saved no entry.
3. Use `getWaitlist` to show the claim's state, ticket and any deadline.
   Both the claimant and a caller with `offerPermission` can inspect it.

A waiting claim stays in the initial Workflow state. Its Waitlist result
looks like `{"state":"waiting","position":2}`. The position is a stable
ticket number per resource. It increases in commit order, even when two
joins have the same timestamp. Successful direct reservations also use
a ticket. The number stays the same when someone ahead leaves.

One customer can have one waiting or offered claim per resource. During
that time the customer and resource fields cannot change, and the row
cannot be deleted. Use Waitlist operations for these transitions.
Direct Workflow moves and `Holds.retakeHolds` are refused.

## Promote the next claim

Run a [behavior worker](/superschematic/guides/api-routes/#a-tables-deadlines-timers-and-its-worker)
for the claim table to handle events and deadlines. Give the promoter
`queue.promote` and access to the queued claims.

- On `promotionRequested`, call `offer` on the **claim in the payload**.
  For example, `{"claim":"b","position":2}` may arrive on Alice's
  release event while the offer belongs to Bob.
- On `unavailable`, retain the head claim for a retry after replenishment.
  Receiving stock alone does not run the promoter. A fresh `offer` checks
  queue order and stock again. A stale delivery for a claim that has left
  the queue cannot reserve a second unit.
- On `offered`, notify the claimant. The offer and the hold commit
  together. Its payload contains `position` and `expiresAt` in epoch
  milliseconds. If another claim is waiting, promotion is requested for
  it too, so several available units can be offered in order.

The customer can `accept` strictly before `expiresAt` to commit the
unit, `decline` an offer, or `withdraw` a waiting or offered claim. At
the deadline, acceptance returns `offer_expired` even if the worker is
late. The expiry worker releases the hold. A late decline or withdrawal
can also complete expiry. The release and its promotion request commit
in one transaction, so a refusal on the next claim leaves the unit free.

A waiting or offered claim cannot be deleted. Withdraw it first. A claim
that was deleted after it left the queue does not join it again when it is
restored.

## Run the scenario

From the repository root, run the [simulator](/superschematic/guides/behavior-simulation/).

```sh
bin/superschematic simulate runtime/engine/rust/rules-testkit/examples/waitlist.json --explain
```

The scenario tries an offer before stock arrives, refuses an attempt to
skip Alice, expires her offer and commits Bob's. The last stock read shows
zero on hand and zero held. Running the deadline worker again does nothing.
