import { Identity, Temporal } from "superscalar";
import { AutoGenerate, event, key, mcpEvents, notifier, queue } from "@superschematic/db";

// The log of the events' occurrences.
@mcpEvents("log")
export abstract class McpEventLog {}

// Who receives each event as a signed POST: an MCP client's subscription,
// which it renews, and an endpoint another system registers over REST, which
// stays (#821).
@mcpEvents("subscriptions", { endpoints: true })
export abstract class McpEventSubscription {}

// The queue of what is sent to them. A failed delivery is retried once, a
// second later, then dead.
@queue({ retries: 1, backoff: "1s", maxBackoff: "1s" })
@mcpEvents("deliveries")
export abstract class McpEventDelivery {}

// The notifier, whose worker routes each event a write raises, and bridges
// it into the log.
@notifier("inbox")
export abstract class Notice {}

@notifier("deliveries")
export abstract class Delivery {}

@notifier("routes")
export abstract class NoticeRoute {}

@queue()
@notifier("dispatch")
export abstract class NoticeWork {}

// A ticket. Opening one raises ticket.opened, and a change of its status
// ticket.changed.
@event<Ticket>({ kind: "ticket.opened", raise: { on: ["insert"] } })
@event<Ticket>({ kind: "ticket.changed", raise: { on: ["update"], fields: ["status"] } })
export abstract class Ticket {
  @key
  id: AutoGenerate<Identity.UUID>;

  title: string;

  status: string;

  createdAt: Temporal.DateTime;
}
