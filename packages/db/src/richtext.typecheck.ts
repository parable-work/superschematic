// Type-level checks of RichText and @block (#1348). Nothing imports this
// file: `bun run typecheck`, which `make ts` runs, checks it, and fails on
// an expected error (@ts-expect-error) that no longer errors.
import type { Collaborative, Relation, RichText } from "./index";
import { block } from "./index";

abstract class Invoice {
  id: string;
}

@block({ content: "none" })
abstract class InvoiceCard {
  invoice: Relation<Invoice>;
}

export abstract class Page implements Collaborative<Page, { fields: ["title", "body"] }> {
  id: string;
  title: string;
  body: RichText<{ blocks: [InvoiceCard] }>;
  summary?: RichText;
}

// @ts-expect-error a block holds nothing or blocks
@block({ content: "inline" })
export abstract class Wrong {
  text: string;
}

// @ts-expect-error blocks is a list
export type OneBlock = RichText<{ blocks: InvoiceCard }>;
