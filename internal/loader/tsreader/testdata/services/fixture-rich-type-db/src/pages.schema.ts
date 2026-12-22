import { Generic, Identity } from "superscalar";
import { Validate } from "@superschematic/schema";
import { AutoGenerate, Collaborative, Relation, RichText, block, key } from "@superschematic/db";

export enum PanelTone {
  Info = "info",
  Warning = "warning"
}

export abstract class Invoice {
  @key id: AutoGenerate<Identity.UUID>;
  number: string;
}

// An invoice shown in a page: whole in itself, and a reference to the row.
@block({ content: "none" })
export abstract class InvoiceCard {
  invoice: Relation<Invoice>;
  note?: Validate<string, { maxLength: 20 }>;
}

// A panel that holds blocks, with an attribute of each other kind.
@block({ content: "blocks" })
export abstract class Panel {
  tone: PanelTone;
  columns?: Validate<Generic.Int64, { min: 1, max: 4 }>;
  ratio?: number;
  pinned?: boolean;
  labels?: Validate<string[], { listMax: 3 }>;
  backup?: Relation<Invoice>;
}

// A page a write replaces whole.
export abstract class Memo {
  @key id: AutoGenerate<Identity.UUID>;
  title: string;
  body: RichText<{ blocks: [InvoiceCard, Panel] }>;
  // The standard blocks alone, and none until someone writes it.
  summary?: RichText;
}

// A page its editors write together (#697).
export abstract class SharedPage implements Collaborative<SharedPage, { fields: ["title", "body"] }> {
  @key id: AutoGenerate<Identity.UUID>;
  title: string;
  body?: RichText<{ blocks: [InvoiceCard] }>;
}
