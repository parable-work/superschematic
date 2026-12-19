import { Identity } from "superscalar";
import { AutoGenerate, Formulas, key } from "@superschematic/db";

// A line of an order whose computed fields are formulas (#1314). subtotal,
// total and halved give their source, which a host with an evaluator
// runs: total reads subtotal, so the two are a chain, and its source is
// TypeScript, whose types the evaluator takes out; halved throws past a
// hundred, and a caller may write it over its source. discount names its
// function, which the implementation settles and no evaluator runs.
export abstract class Line implements Formulas<Line, {
  fields: {
    subtotal: { from: ["quantity", "unitPrice"]; source: "({ quantity, unitPrice }) => quantity * unitPrice" };
    total: {
      from: ["subtotal", "taxRate"];
      source: "({ subtotal, taxRate }: { subtotal: number; taxRate?: number }): number => subtotal * (1 + (taxRate ?? 0))";
    };
    halved: {
      from: ["quantity"];
      source: "({ quantity }) => { if (quantity > 100) throw new Error('too many'); return quantity / 2; }";
      overridable: true;
    };
    discount: { from: ["subtotal"]; function: "lines.discount" };
  };
  permission: "lines.compute";
}> {
  @key
  id: AutoGenerate<Identity.UUID>;
  label: string;
  quantity: number;
  unitPrice: number;
  taxRate?: number;
  subtotal?: number;
  total?: number;
  halved?: number;
  discount?: number;
}
