import { Identity } from "superscalar";
import {
  Authenticated,
  HttpMethod,
  mcp,
  requirePermission,
  rest,
  source,
  tableOperation
} from "@superschematic/api";
import { Ticket } from "@schemas/fixture-mcp-durable-db";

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

