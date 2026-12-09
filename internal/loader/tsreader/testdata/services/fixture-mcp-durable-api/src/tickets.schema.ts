import { Identity } from "superscalar";
import { Secret } from "@superschematic/schema";
import {
  Authenticated,
  HttpMethod,
  mcp,
  mcpEvent,
  mcpEvents,
  requirePermission,
  rest,
  source,
  tableOperation,
  worker
} from "@superschematic/api";
import { envVars } from "@superschematic/schema-config";
import { NoticeWork, Ticket } from "@schemas/fixture-mcp-durable-db";

// The keys of fixture-mcp-durable-db's sealed fields (D85): the webhook
// subscriptions' signing secrets.
@envVars
export abstract class McpDurableKeys {
  MCP_DURABLE_FIELD_KEYS: Secret<string>;
}

// A ticket as the API answers it.
@source(Ticket)
export abstract class TicketView {
  id: Identity.UUID;
  title: string;
  status: string;
}

export class Tickets extends Authenticated {
  // One ticket, for a caller who may read tickets. Its tool runs as a task
  // when the client asks for one, which the server runs in process: the
  // API declares no @worker of the tasks' work queue.
  @requirePermission(["tickets.read"])
  @mcp({ handle: "get_ticket", task: { mode: "optional", pollIntervalMs: 1500, ttlSeconds: 3600 } })
  @rest(HttpMethod.GET, "tickets/{id}")
  @tableOperation()
  getTicket(id: Identity.UUID): TicketView {
    throw new Error("schema declaration only");
  }
}


// A ticket's change, which the database's @event raises and the notifier
// bridges into the MCP event log, for a caller who may read tickets: by
// poll, stream or a signed webhook.
@mcpEvents(Ticket)
export class TicketEvents extends Authenticated {
  @requirePermission(["tickets.read"])
  @mcpEvent({
    name: "ticket.changed",
    event: "ticket.changed",
    description: "A ticket's status changed.",
    modes: ["poll", "push", "webhook"]
  })
  changed(): TicketView {
    throw new Error("schema declaration only");
  }
}

// The notifier's queue: the generated worker hands each message to the
// notifier, which routes it and bridges its event into the log.
@worker({ queue: NoticeWork })
export abstract class Notify {}
