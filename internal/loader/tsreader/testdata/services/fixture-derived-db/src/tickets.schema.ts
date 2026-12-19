import { Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { AutoGenerate, Comments, Derived, Relation, key } from "@superschematic/db";

export enum Category {
  Billing = "billing",
  Shipping = "shipping",
  Other = "other"
}

// An organization, and a customer of it: the rows a ticket's urgency reads
// through the ticket's relations (#650).
export abstract class Org {
  @key
  id: AutoGenerate<Identity.UUID>;

  region: Nullable<string>;
}

export abstract class Customer {
  @key
  id: AutoGenerate<Identity.UUID>;

  tier: Nullable<string>;

  org: Nullable<Relation<Org, { onDelete: "SET NULL" }>>;
}

export abstract class Ticket
  implements
    Derived<Ticket, {
      fields: {
        category: { from: ["subject", "body"]; instruction: "Classify the ticket."; model: "standard" };
        summary: { from: ["body"]; instruction: "Summarize it in one sentence."; model: "simple" };
        // Inputs of linked rows, by a path of to-one relations (#650).
        urgency: { from: ["subject", "customer.tier", "customer.org.region"]; instruction: "How urgent is it?"; model: "standard" };
      };
      permission: "tickets.derive";
    }>
{
  @key
  id: AutoGenerate<Identity.UUID>;

  subject: string;

  body: Nullable<string>;

  customer: Nullable<Relation<Customer, { onDelete: "SET NULL" }>>;

  category: Nullable<Category>;

  summary: Nullable<string>;

  urgency: Nullable<string>;
}

export abstract class Note implements Comments<Note, {}> {
  @key
  id: AutoGenerate<Identity.UUID>;

  text: string;
}
