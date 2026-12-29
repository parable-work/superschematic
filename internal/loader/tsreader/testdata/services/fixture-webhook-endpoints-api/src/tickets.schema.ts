import { Identity } from "superscalar";
import { Secret } from "@superschematic/schema";
import {
  Authenticated,
  HttpMethod,
  mcpEvent,
  mcpEvents,
  requirePermission,
  rest,
  source,
  tableOperation,
  webhookEndpointOperations,
  worker
} from "@superschematic/api";
import { envVars } from "@superschematic/schema-config";
import { McpEventSubscription, NoticeWork, Ticket } from "@schemas/fixture-webhook-endpoints-db";

// The keys of fixture-webhook-endpoints-db's sealed fields (D85): the
// signing secrets.
@envVars
export abstract class WebhookEndpointsKeys {
  WEBHOOK_ENDPOINTS_FIELD_KEYS: Secret<string>;
}

// A ticket as the API answers it, and as an event sends it.
@source(Ticket)
export abstract class TicketView {
  id: Identity.UUID;
  title: string;
  status: string;
}

// What a caller sets to open a ticket.
@source(Ticket)
export abstract class CreateTicketInput {
  title: string;
  status: string;
}

// What a caller may change of a ticket.
@source(Ticket)
export abstract class UpdateTicketInput {
  title?: string;
  status?: string;
}

export class Tickets extends Authenticated {
  // Opens a ticket.
  @requirePermission(["tickets.write"])
  @rest(HttpMethod.POST, "tickets")
  @tableOperation()
  createTicket(input: CreateTicketInput): TicketView {
    throw new Error("schema declaration only");
  }

  // Changes a ticket.
  @requirePermission(["tickets.write"])
  @rest(HttpMethod.PATCH, "tickets/{id}")
  @tableOperation()
  updateTicket(id: Identity.UUID, input: UpdateTicketInput): TicketView {
    throw new Error("schema declaration only");
  }
}

// The tickets' events, for a caller who may read tickets.
@mcpEvents(Ticket)
export class TicketEvents {
  // One takes a filter, by a ticket's status.
  @requirePermission(["tickets.read"])
  @mcpEvent({
    name: "ticket.changed",
    event: "ticket.changed",
    description: "A ticket's status changed.",
    modes: ["poll", "push", "webhook"]
  })
  changed(status?: string): TicketView {
    throw new Error("schema declaration only");
  }

  // One takes none.
  @requirePermission(["tickets.read"])
  @mcpEvent({
    name: "ticket.opened",
    event: "ticket.opened",
    modes: ["webhook"]
  })
  opened(): TicketView {
    throw new Error("schema declaration only");
  }
}

// The webhook endpoints: a URL another system registers for one of the
// events above. A caller who may use webhooks keeps its own, and one who may
// manage them sees and stops everyone's.
@webhookEndpointOperations(McpEventSubscription, { managePermission: "webhooks.manage" })
@requirePermission(["webhooks.use"])
export abstract class Webhooks {}

// The notifier's queue: the generated worker hands each message to the
// notifier, which routes it and bridges its event into the log.
@worker({ queue: NoticeWork })
export abstract class Notify {}
