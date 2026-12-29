import { mcpEvents, notifier, queue } from "@superschematic/db";

// The way from a raised event to another system. The build fills each class.

// What happened.
@mcpEvents("log")
export abstract class IssueEventLog {}

// Who is told: the endpoints another system registers over REST (#821), and
// the subscriptions of MCP clients.
@mcpEvents("subscriptions", { endpoints: true })
export abstract class IssueEventSubscription {}

// What is sent to them, and how often a delivery is tried: eight times more
// after the first, over about three hours.
@queue({ retries: 8, backoff: "1m", maxBackoff: "1h" })
@mcpEvents("deliveries")
export abstract class IssueEventDelivery {}

// The notifier, whose worker reads each raised event and writes it to the log.
// Its other work, telling people, is guides/notifications.
@notifier("inbox")
export abstract class Notice {}

@notifier("deliveries")
export abstract class NoticeDelivery {}

@notifier("routes")
export abstract class NoticeRoute {}

@queue()
@notifier("dispatch")
export abstract class NoticeWork {}
