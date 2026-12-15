import { Identity } from "superscalar";
import { AutoGenerate, EffectiveDates, ExternalAction, Holds, Relation, Stock, Waitlist, Workflow, key } from "@superschematic/db";

export abstract class Product implements
  Stock<Product, { permission: "stock.adjust" }>,
  EffectiveDates<Product, { valueType: "integer"; writePermission: "price.edit" }> {
  @key id: AutoGenerate<Identity.UUID>;
  sku: string;
}
export abstract class Claim implements
  Holds<Claim, { holds: { unit: { link: "stock"; quantity: 1 } };
    takeOn: ["offered"]; commitOn: ["accepted"]; releaseOn: ["released"] }>,
  Waitlist<Claim, { claimant: "customer"; offered: "offered"; accepted: "accepted"; released: "released";
    offerPermission: "stock.promote"; offerMs: 60000 }>,
  ExternalAction<Claim, { recovery: "query"; requestPermission: "shipment.request";
    workerPermission: "shipment.send"; reviewPermission: "shipment.review" }> {
  @key id: AutoGenerate<Identity.UUID>;
  customer: string;
  stock: Relation<Product, { onDelete: "RESTRICT" }>;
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
