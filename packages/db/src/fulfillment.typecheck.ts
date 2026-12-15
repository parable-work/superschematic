// Check the public wrappers both in composition and at the config boundary.
import type { EffectiveDates, ExternalAction, Holds, Relation, Stock, Waitlist, Workflow } from "./index";

export abstract class Product implements
  Stock<Product, { permission: "stock.adjust" }>,
  EffectiveDates<Product, { valueType: "integer"; writePermission: "price.edit" }>
{
  id: string;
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
    offerPermission: "stock.promote";
    offerMs: 60000;
  }>,
  ExternalAction<Claim, {
    recovery: "query";
    requestPermission: "shipment.request";
    workerPermission: "shipment.send";
    reviewPermission: "shipment.review";
  }>
{
  id: string;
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
  }>;
}

// @ts-expect-error The claimant must be a field on the claim.
type BadClaimant = Waitlist<Claim, { claimant: "buyer"; offered: "offered"; accepted: "accepted"; released: "released"; offerPermission: "stock.promote"; offerMs: 60000 }>;
// @ts-expect-error Intervals must use a supported value type.
type BadPrice = EffectiveDates<Product, { valueType: "money"; writePermission: "price.edit" }>;
// @ts-expect-error Recovery requires an explicit provider strategy.
type BadRecovery = ExternalAction<Claim, { recovery: "blind"; requestPermission: "ask"; workerPermission: "send"; reviewPermission: "review" }>;

export type Refused = BadClaimant | BadPrice | BadRecovery;
