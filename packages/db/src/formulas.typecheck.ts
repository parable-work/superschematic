// Type-level checks of Formulas<T, C> (#1312, #1313, #1315). Nothing imports this
// file: `bun run typecheck`, which `make ts` runs, checks it, and fails on
// an expected error (@ts-expect-error) that no longer errors.
import type { Formulas, FormulasOn, FormulaSetOn } from "./index";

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
// A field a caller may write over its function (#1319).
const overridable: FormulasOn<Line> = {
  fields: { subtotal: { from: ["quantity", "unitPrice"], function: "lines.subtotal", overridable: true } },
  permission: "lines.compute",
};
// @ts-expect-error overridable is true or false
const overridableText: FormulasOn<Line> = { fields: { subtotal: { from: ["quantity"], function: "f", overridable: "yes" } }, permission: "p" };

// Beyond the row (#1315): a path of to-one relations to a field, which
// starts at a relation of the table, and a set the config declares, read
// by its name.
export abstract class Customer {
  id: string;
  tier?: string;
}

export abstract class Order
  implements
    Formulas<Order, {
      sets: {
        amounts: { schema: "OrderLine"; link: "order"; fold: "sum"; field: "amount" };
        goods: { schema: "OrderLine"; link: "order"; where: { kind: "goods"; billable: true }; fields: ["amount", "quantity"] };
      };
      fields: {
        total: { from: ["amounts", "shipping", "customer.tier"]; function: "orders.total" };
        units: { from: ["goods", "total"]; source: "({ goods }) => goods.length" };
      };
      permission: "orders.compute";
    }>
{
  id: string;
  customer?: Customer;
  shipping?: number;
  total?: number;
  units?: number;
}

const beyond: FormulasOn<Order, "amounts"> = {
  sets: { amounts: { schema: "OrderLine", link: "order", fold: "count" } },
  fields: { total: { from: ["amounts", "customer.tier"], function: "orders.total" } },
  permission: "orders.compute",
};
// @ts-expect-error owner is no field of Order, so no path starts at it
const unknownPath: FormulasOn<Order> = { fields: { total: { from: ["owner.tier"], function: "f" } }, permission: "p" };
// @ts-expect-error lines is no set the config declares
const unknownSet: FormulasOn<Order, "amounts"> = { sets: { amounts: { schema: "OrderLine", link: "order", fold: "count" } }, fields: { total: { from: ["lines"], function: "f" } }, permission: "p" };
// @ts-expect-error a count reads no field
const countOfField: FormulaSetOn = { schema: "OrderLine", link: "order", fold: "count", field: "amount" };
// @ts-expect-error a sum reads a field
const sumOfNone: FormulaSetOn = { schema: "OrderLine", link: "order", fold: "sum" };
// @ts-expect-error a set is folded or handed as fields, never both
const foldAndFields: FormulaSetOn = { schema: "OrderLine", link: "order", fold: "count", fields: ["amount"] };
// @ts-expect-error a set is folded or handed as fields
const neither: FormulaSetOn = { schema: "OrderLine", link: "order" };
// @ts-expect-error a where holds a string, a number or a boolean, or the tests of a field
const whereList: FormulaSetOn = { schema: "OrderLine", link: "order", fold: "count", where: { kind: ["goods"] } };
// A where's tests are the ORM's filter's (#1315): a bare value is an eq, and a field takes several.
const whereTests: FormulaSetOn = {
  schema: "OrderLine",
  link: "order",
  fold: "count",
  where: { kind: { in: ["goods", "fee"] }, amount: { gte: 10, lt: 100 }, quantity: { ne: 0 }, note: { isNull: true }, billable: true },
};
// @ts-expect-error between is no test of a where
const whereUnknownTest: FormulaSetOn = { schema: "OrderLine", link: "order", fold: "count", where: { amount: { between: [1, 2] } } };
// @ts-expect-error an order is of a number or a string, and a boolean has none
const whereOrderOfBoolean: FormulaSetOn = { schema: "OrderLine", link: "order", fold: "count", where: { billable: { gt: true } } };
// @ts-expect-error a field's tests hold one test or more
const whereNoTest: FormulaSetOn = { schema: "OrderLine", link: "order", fold: "count", where: { amount: {} } };
// @ts-expect-error isNull takes a boolean
const whereIsNullText: FormulaSetOn = { schema: "OrderLine", link: "order", fold: "count", where: { note: { isNull: "yes" } } };

// An or, a relation's field and the text of a date-time (#1315).
const whereOr: FormulaSetOn = {
  schema: "OrderLine",
  link: "order",
  fold: "count",
  where: { "product.category": "tea" },
  or: [{ billable: true }, { shipped: { gte: "2026-01-31T09:00:00Z" } }],
};
// @ts-expect-error or is a list of conditions
const orOfOne: FormulaSetOn = { schema: "OrderLine", link: "order", fold: "count", or: { billable: true } };

// A row of another table found by a unique key, and the row before this one
// (#1315), each read by a field under the name the config gives it.
export abstract class Entry
  implements
    Formulas<Entry, {
      lookups: { rate: { schema: "Rate"; key: { currency: "currency" } } };
      before: { previous: "position" };
      fields: { balance: { from: ["previous.balance", "amount", "rate.value"]; function: "ledger.balance" } };
      permission: "ledger.compute";
    }>
{
  id: string;
  position: number;
  currency: string;
  amount: number;
  balance?: number;
}

// @ts-expect-error a lookup's key is taken from a field of the table
const lookupOfNoField: FormulasOn<Entry, never, "rate"> = { lookups: { rate: { schema: "Rate", key: { currency: "money" } } }, fields: { balance: { from: ["rate.value"], function: "f" } }, permission: "p" };
// @ts-expect-error a row is read by one of its fields
const wholeRow: FormulasOn<Entry, never, "previous"> = { before: { previous: "position" }, fields: { balance: { from: ["previous"], function: "f" } }, permission: "p" };

export abstract class Unlisted
  implements
    // @ts-expect-error rate is no lookup the config declares
    Formulas<Unlisted, { fields: { total: { from: ["rate.value"]; function: "f" } }; permission: "p" }>
{
  id: string;
  total?: number;
}

export abstract class Unread
  implements
    // @ts-expect-error a set a field reads is one the config declares
    Formulas<Unread, { fields: { total: { from: ["amounts"]; function: "f" } }; permission: "p" }>
{
  id: string;
  total?: number;
}
