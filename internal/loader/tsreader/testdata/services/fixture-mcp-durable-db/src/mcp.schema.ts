import { Identity, Temporal } from "superscalar";
import { AutoGenerate, key, mcpEvents, mcpTasks, queue } from "@superschematic/db";

// The MCP endpoint's tasks: the build fills their fields.
@mcpTasks("tasks")
export abstract class McpTask {}

// The queue of the tasks' work, which starts, resumes and cancels them.
@queue()
@mcpTasks("work")
export abstract class McpTaskWork {}

// The log of the MCP endpoint's events' occurrences.
@mcpEvents("log")
export abstract class McpEventLog {}

// A ticket, which the endpoint's tool reads and its event reports.
export abstract class Ticket {
  @key
  id: AutoGenerate<Identity.UUID>;

  title: string;

  status: string;

  createdAt: Temporal.DateTime;
}
