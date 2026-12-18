// Type-level checks of Ordered<C> (#1316). Nothing imports this file:
// `bun run typecheck`, which `make ts` runs, checks it, and fails on an
// expected error (@ts-expect-error) that no longer errors.
import type { Ordered, OrderedConfig, Relation } from "./index";

abstract class Sheet {
  id: string;
  name: string;
}

// The field's type is the position, or null on a row made before the
// table composed Ordered, which a repository's row keeps as it keeps a
// Numbering's string | null. With no config the whole table is one order.
export abstract class Row {
  id: string;
  sheet: Relation<Sheet>;
  rank: Ordered<{ within: "sheet" }>;
  pinned: Ordered;
}

const unplaced: Row["rank"] = null;
const placed: Row["rank"] = "V";
const whole: Row["pinned"] = "k";
const plain: OrderedConfig = {};
const grouped: OrderedConfig = { within: "sheet" };

// within is a name, and the config names no other member.
// @ts-expect-error within names a field or a relation
type Listed = Ordered<{ within: ["sheet"] }>;
// @ts-expect-error an Ordered config names no other member
const unknownMember: OrderedConfig = { within: "sheet", by: "title" };
