// Type-level checks of Formulas<T, C> (#1312, #1313). Nothing imports this
// file: `bun run typecheck`, which `make ts` runs, checks it, and fails on
// an expected error (@ts-expect-error) that no longer errors.
import type { Formulas, FormulasOn } from "./index";

// The carrier imposes no members: a table implements it with its own
// fields alone, and its first type argument is the table itself. An order
// line whose subtotal a function computes from its quantity and price, and
// whose total another computes from that subtotal.
export abstract class Line
  implements
    Formulas<Line, {
      fields: {
        subtotal: { from: ["quantity", "unitPrice"]; function: "lines.subtotal" };
        total: { from: ["subtotal", "taxRate"]; function: "lines.total"; revision: "2" };
      };
      permission: "lines.compute";
    }>
{
  id: string;
  quantity: number;
  unitPrice: number;
  taxRate: number;
  subtotal?: number;
  total?: number;
}

const formulas: FormulasOn<Line> = {
  fields: { subtotal: { from: ["quantity", "unitPrice"], function: "lines.subtotal" } },
  permission: "lines.compute",
};

// A formula field and its inputs are the table's own fields.
// @ts-expect-error weight is no field of Line
const unknownField: FormulasOn<Line> = { fields: { weight: { from: ["quantity"], function: "f" } }, permission: "p" };
// @ts-expect-error discount is no field of Line
const unknownInput: FormulasOn<Line> = { fields: { subtotal: { from: ["discount"], function: "f" } }, permission: "p" };
// A field that gives its source names no function (#1314).
const sourced: FormulasOn<Line> = {
  fields: { subtotal: { from: ["quantity", "unitPrice"], source: "({ quantity, unitPrice }) => quantity * unitPrice" } },
  permission: "lines.compute",
};
// @ts-expect-error a formula names a function or gives its source, never both
const both: FormulasOn<Line> = { fields: { subtotal: { from: ["quantity"], function: "f", source: "() => 1" } }, permission: "p" };
// @ts-expect-error a formula names its function or gives its source
const noFunction: FormulasOn<Line> = { fields: { subtotal: { from: ["quantity"] } }, permission: "p" };
// @ts-expect-error a host needs a permission
const noPermission: FormulasOn<Line> = { fields: {} };
