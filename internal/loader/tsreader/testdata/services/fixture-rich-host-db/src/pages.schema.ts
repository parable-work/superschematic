import { Identity, Temporal } from "superscalar";
import { AutoGenerate, Collaborative, Relation, RichText, audience, block, key, unique } from "@superschematic/db";

export abstract class HostInvoice {
  @key id: AutoGenerate<Identity.UUID>;
  number: string;
}

@block({ content: "none" })
export abstract class HostInvoiceCard {
  invoice: Relation<HostInvoice>;
}

// A page its editors write together, its readers comment on, and whose title
// the database holds to one page: an edit may be valid and still be refused
// when it commits (#697, #1348).
@audience<HostPage>({ default: "private", levels: ["read", "comment", "edit"] })
export abstract class HostPage implements Collaborative<HostPage, { fields: ["title", "body"] }> {
  @key id: AutoGenerate<Identity.UUID>;
  @unique title: string;
  body?: RichText<{ blocks: [HostInvoiceCard] }>;
  createdBy: Identity.UUID;
  updatedAt: Temporal.DateTime;
}
