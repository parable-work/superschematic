import { Identity, Temporal } from "superscalar";
import { AutoGenerate, event, key, mcpEvents, mcpTasks, notifier, queue } from "@superschematic/db";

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

// The webhook subscriptions of the MCP endpoint's events, whose signing
// secrets are sealed with the database's field keys.
@mcpEvents("subscriptions")
export abstract class McpEventSubscription {}

// The queue of the webhooks' deliveries. A failed delivery is retried
// once, a second later, then dead.
@queue({ retries: 1, backoff: "1s", maxBackoff: "1s" })
@mcpEvents("deliveries")
export abstract class McpEventDelivery {}

// The notifier, whose worker routes each event a write raises, and bridges
// it into the MCP event log.
@notifier("inbox")
export abstract class Notice {}

@notifier("deliveries")
export abstract class Delivery {}

@notifier("routes")
export abstract class NoticeRoute {}

@queue()
@notifier("dispatch")
export abstract class NoticeWork {}

// A ticket, which the endpoint's tool reads and its event reports. A
// change of its status raises ticket.changed.
@event<Ticket>({ kind: "ticket.changed", raise: { on: ["update"], fields: ["status"] } })
export abstract class Ticket {
  @key
  id: AutoGenerate<Identity.UUID>;

  title: string;

  status: string;

  createdAt: Temporal.DateTime;
}
