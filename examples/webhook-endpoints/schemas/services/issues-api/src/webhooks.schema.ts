import { mcpEvent, mcpEvents, requirePermission, webhookEndpointOperations, worker } from "@superschematic/api";
import { Issue, IssueEventDelivery, IssueEventSubscription, IssueStatus, NoticeWork } from "@issues/issues-db";
import { IssueView } from "./issues.schema";

// What another system may be told. The result is the data it is sent, and the
// argument is the filter it may give.
@mcpEvents(Issue)
export class IssueEvents {
  @requirePermission(["issues.read"])
  @mcpEvent({ name: "issue.opened", event: "issue.opened", description: "An issue was opened.", modes: ["webhook"] })
  opened(): IssueView {
    throw new Error("schema declaration only");
  }

  @requirePermission(["issues.read"])
  @mcpEvent({ name: "issue.changed", event: "issue.changed", description: "An issue's title or status changed.", modes: ["webhook"] })
  changed(status?: IssueStatus): IssueView {
    throw new Error("schema declaration only");
  }
}

// The endpoints' routes. The build writes all thirteen.
@webhookEndpointOperations(IssueEventSubscription, { managePermission: "webhooks.manage" })
@requirePermission(["webhooks.use"])
export abstract class Webhooks {}

// Writes each raised event to the log, and queues a delivery for each endpoint
// that hears of it.
@worker({ queue: NoticeWork })
export abstract class Notify {}

// Signs each delivery and posts it.
@worker({ queue: IssueEventDelivery, concurrency: 4 })
export abstract class SendWebhooks {}
