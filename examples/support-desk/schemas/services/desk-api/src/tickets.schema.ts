import { Generic, Identity, Temporal } from "superscalar";
import { Nullable, Validate, display, docs as fieldDocs, strictJSON } from "@superschematic/schema";
import {
  Authenticated,
  FilterBy,
  HttpMethod,
  SearchQuery,
  SortBy,
  behaviorOperations,
  docs,
  mcp,
  paginated,
  requirePermission,
  rest,
  source,
  subscribable,
  tableOperation
} from "@superschematic/api";
import { Customer, Ticket, TicketComment, TicketPriority, User } from "@desk/desk-db";

// A person who may be assigned a ticket.
@display({ noun: "Agent", plural: "Agents", titleField: "name" })
@source(User)
export abstract class AgentView {
  id: Identity.UUID;
  name: Identity.Name;
}

@source(Customer)
export abstract class TicketCustomerView {
  id: Identity.UUID;
  name: string;
}

// A ticket, with the names of its customer and its assignee: the generated
// handler reads both relations in one query.
@display({ noun: "Ticket", plural: "Tickets", titleField: "subject" })
@source(Ticket)
export abstract class TicketView {
  id: Identity.UUID;
  customerId: Identity.UUID;
  customer: TicketCustomerView;
  subject: string;
  body: string;
  priority: TicketPriority;
  // open, pending, solved or closed.
  status: string;
  assigneeId: Nullable<Identity.UUID>;
  assignee: Nullable<AgentView>;
  // everyone, or private: its opener alone.
  audience: string;
  createdAt: Temporal.DateTime;
  // Null on a ticket that came from the old helpdesk.
  createdBy: Nullable<Identity.UUID>;
  updatedAt: Temporal.DateTime;
  // The row's version, which a client sends back as If-Match with its write.
  _version: Generic.Int64;
}

// A member's comment is what an agent reads of it in the tool's arguments; its
// title is its label in the site's generated form.
@source(Ticket)
export abstract class OpenTicketInput {
  // The customer who wrote in.
  @fieldDocs({ title: "Customer" })
  customerId: Identity.UUID;
  // The request in a few words.
  subject: Validate<string, { minLength: 1; maxLength: 200 }>;
  // What the customer wrote.
  @fieldDocs({ title: "Request" })
  body: Validate<string, { minLength: 1; maxLength: 20000 }>;
  // normal unless set.
  priority: Nullable<TicketPriority>;
  // Who works on it. Nobody unless set.
  @fieldDocs({ title: "Assignee" })
  assigneeId: Nullable<Identity.UUID>;
  // everyone unless set, or private.
  @fieldDocs({ title: "Who sees it" })
  audience: Nullable<Validate<string, { pattern: "^(everyone|private)$" }>>;
}

@source(Ticket)
export abstract class UpdateTicketInput {
  // The request in a few words.
  subject: Nullable<Validate<string, { minLength: 1; maxLength: 200 }>>;
  // What the customer wrote.
  body: Nullable<Validate<string, { minLength: 1; maxLength: 20000 }>>;
  // How soon it needs an answer.
  priority: Nullable<TicketPriority>;
  // Who works on it, or null for nobody.
  assigneeId: Nullable<Identity.UUID>;
}

@source(TicketComment)
export abstract class TicketCommentView {
  id: Identity.UUID;
  ticketId: Identity.UUID;
  body: string;
  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
}

@source(TicketComment)
export abstract class AddCommentInput {
  // What to say.
  body: Validate<string, { minLength: 1; maxLength: 20000 }>;
}

@strictJSON
export abstract class SolveTicketInput {
  // The last reply, which says how the request was settled.
  reply: Validate<string, { minLength: 1; maxLength: 20000 }>;
}

@mcp({ reads: "auto", writes: "ask" })
export class Tickets extends Authenticated {
  // The tickets the caller may read, the last changed first, searched by
  // their subject.
  @rest(HttpMethod.GET, "tickets")
  @requirePermission(["tickets.read"])
  @paginated({ defaultLimit: 25, maxLimit: 100, defaultSort: "-updatedAt" })
  @tableOperation()
  // The route also streams the page again when a ticket changes: the site's
  // list reads it so, through the generated hook useListTicketsPages.
  @subscribable()
  listTickets(
    q: SearchQuery<Validate<string, { maxLength: 100 }>>,
    sort: SortBy<TicketView, ["updatedAt", "createdAt"]>,
    filter: FilterBy<TicketView, ["status", "priority", "assigneeId", "customerId", "createdAt"]>
  ): TicketView[] {
    throw new Error("schema declaration only");
  }

  // One ticket.
  @rest(HttpMethod.GET, "tickets/{id}")
  @requirePermission(["tickets.read"])
  @tableOperation()
  getTicket(id: Identity.UUID): TicketView {
    throw new Error("schema declaration only");
  }

  // Opens a ticket for a customer.
  @rest(HttpMethod.POST, "tickets")
  @requirePermission(["tickets.write"])
  @tableOperation()
  openTicket(input: OpenTicketInput): TicketView {
    throw new Error("schema declaration only");
  }

  // Changes a ticket's subject, body, priority or assignee.
  @rest(HttpMethod.PATCH, "tickets/{id}")
  @requirePermission(["tickets.write"])
  @tableOperation()
  updateTicket(id: Identity.UUID, input: UpdateTicketInput): TicketView {
    throw new Error("schema declaration only");
  }

  // Deletes a ticket and its comments.
  @rest(HttpMethod.DELETE, "tickets/{id}")
  @requirePermission(["tickets.delete"])
  @tableOperation()
  deleteTicket(id: Identity.UUID): TicketView {
    throw new Error("schema declaration only");
  }

  // Solves the ticket with a last reply. This one is written by hand, in
  // typescript/desk-api: it writes a comment and moves the ticket in one
  // transaction, so there is never one without the other, and no
  // declaration says that. It is a tool because it declares @docs and @mcp.
  @rest(HttpMethod.POST, "tickets/{id}/solve")
  @requirePermission(["tickets.write"])
  @docs({
    title: "Solve a ticket",
    description: "Adds a last reply to an open or pending ticket and moves it to solved, both or neither.",
    capability: "tickets.solve",
    lifecycle: "active",
    visibility: "public"
  })
  @mcp({ handle: "solve_ticket", invocationPolicy: "ask" })
  solveTicket(id: Identity.UUID, input: SolveTicketInput): TicketView {
    throw new Error("schema declaration only");
  }
}

// Serves the Workflow's transition: POST ticket/{id}/status/transition,
// sdk.ticket.status.transition and the tool ticket_status_transition. The
// permission of each move is the Workflow's own.
@behaviorOperations(Ticket, { mcp: { writeInvocationPolicy: "ask" } })
@requirePermission(["tickets.write"])
export abstract class TicketActions {}

@mcp({ reads: "auto", writes: "ask" })
export class Comments extends Authenticated {
  // A ticket's comments, the oldest first.
  @rest(HttpMethod.GET, "tickets/{ticketId}/comments")
  @requirePermission(["tickets.read"])
  @paginated({ defaultLimit: 50, maxLimit: 100, defaultSort: "createdAt" })
  @tableOperation()
  listComments(ticketId: Identity.UUID, sort: SortBy<TicketCommentView, ["createdAt"]>): TicketCommentView[] {
    throw new Error("schema declaration only");
  }

  // Adds a comment to a ticket. A comment is never changed or deleted.
  @rest(HttpMethod.POST, "tickets/{ticketId}/comments")
  @requirePermission(["tickets.write"])
  @mcp({ handle: "add_comment", invocationPolicy: "auto", additive: true })
  @tableOperation()
  addComment(ticketId: Identity.UUID, input: AddCommentInput): TicketCommentView {
    throw new Error("schema declaration only");
  }
}

export class Agents extends Authenticated {
  // The people a ticket may be assigned to, by name.
  @rest(HttpMethod.GET, "agents")
  @requirePermission(["tickets.read"])
  @paginated({ defaultLimit: 100, maxLimit: 100, defaultSort: "name" })
  @tableOperation()
  listAgents(sort: SortBy<AgentView, ["name"]>): AgentView[] {
    throw new Error("schema declaration only");
  }
}
