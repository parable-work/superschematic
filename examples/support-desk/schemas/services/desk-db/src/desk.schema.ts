import { Contact, Identity, Temporal } from "superscalar";
import { Default, Nullable, Validate } from "@superschematic/schema";
import { AutoGenerate, Relation, Workflow, audience, index, key, notifyChanges, optimistic, searchField, unique } from "@superschematic/db";
import { User } from "./people.schema";

export enum TicketPriority {
  Low = "low",
  Normal = "normal",
  Urgent = "urgent"
}

// Who a ticket is for: the person or company that wrote in.
export abstract class Customer {
  @key
  id: AutoGenerate<Identity.UUID>;

  @searchField
  name: Validate<string, { minLength: 1; maxLength: 200 }>;

  // No two customers share one.
  @unique
  email: Contact.Email;

  company: Nullable<Validate<string, { minLength: 1; maxLength: 200 }>>;

  createdAt: Temporal.DateTime;
  updatedAt: Temporal.DateTime;
}

// A customer's request.
//
// @optimistic: the row carries a _version, which the site sends back as
// If-Match, so two people who edit one ticket do not lose each other's work.
// @notifyChanges: a write wakes the lists that show the ticket.
// @audience: a ticket is everyone's unless its opener makes it private.
// Every read keeps to that, the report's :audience(t) among them, so no
// handler filters by hand.
@optimistic
@audience<Ticket>({ owner: "createdBy" })
@notifyChanges<Ticket>()
@index<Ticket>(["customer"])
@index<Ticket>(["status", "updatedAt"])
export abstract class Ticket {
  @key
  id: AutoGenerate<Identity.UUID>;

  customer: Relation<Customer, { onDelete: "RESTRICT" }>;

  @searchField
  subject: Validate<string, { minLength: 1; maxLength: 200 }>;

  body: Validate<string, { minLength: 1; maxLength: 20000 }>;

  priority: Default<TicketPriority, "normal">;

  assignee: Nullable<Relation<User, { onDelete: "SET NULL" }>>;

  // Only the Workflow's transition moves it: the build leaves status out of
  // every create and update. A closed ticket is reopened by a lead.
  status: Workflow<{
    states: ["open", "pending", "solved", "closed"];
    transitions: [
      { from: ["open", "pending"]; to: ["open", "pending", "solved"] },
      { from: "solved"; to: "open" },
      { from: "solved"; to: "closed"; permission: "tickets.close" },
      { from: "closed"; to: "open"; permission: "tickets.reopen" }
    ];
    finished: { solved: "success"; closed: "success" };
  }>;

  // The ticket's number in the helpdesk it was imported from.
  @unique
  importRef: Nullable<Validate<string, { minLength: 1; maxLength: 64 }>>;

  createdAt: Temporal.DateTime;
  // The write's own caller. Null on an imported ticket: a job is no one.
  createdBy: Nullable<Identity.UUID>;
  updatedAt: Temporal.DateTime;
  updatedBy: Nullable<Identity.UUID>;
}

// What someone wrote on a ticket. Whoever may read the ticket reads it.
@audience<TicketComment>({ inheritFrom: "ticket" })
@index<TicketComment>(["ticket", "createdAt"])
export abstract class TicketComment {
  @key
  id: AutoGenerate<Identity.UUID>;

  ticket: Relation<Ticket, { onDelete: "CASCADE" }>;

  body: Validate<string, { minLength: 1; maxLength: 20000 }>;

  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
}
