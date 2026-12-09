import { Identity } from "superscalar";
import {
  Authenticated,
  HttpMethod,
  mcp,
  rest,
  source,
  tableOperation,
  worker
} from "@superschematic/api";
import { McpTaskWork, Ticket } from "@schemas/fixture-mcp-durable-db";

// A ticket as the API answers it.
@source(Ticket)
export abstract class TicketView {
  id: Identity.UUID;
  title: string;
  status: string;
}

export class Tickets extends Authenticated {
  // One ticket. Its tool runs as a task when the client asks for one.
  @mcp({ handle: "get_ticket", task: { mode: "optional", pollIntervalMs: 1500, ttlSeconds: 3600 } })
  @rest(HttpMethod.GET, "tickets/{id}")
  @tableOperation()
  getTicket(id: Identity.UUID): TicketView {
    throw new Error("schema declaration only");
  }
}

// The worker of the tasks' work queue: the generated wiring runs each
// task through the implementation's task runner.
@worker({ queue: McpTaskWork })
export abstract class RunMcpTasks {}
