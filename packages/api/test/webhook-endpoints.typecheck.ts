// Type test, checked by `bun run typecheck` (tsconfig.test.json) and never
// run: @webhookEndpointOperations takes a class, the subscriptions table,
// and the permission of whoever manages every endpoint, and goes on a class
// with no members, whose @requirePermission and rate limit apply to every
// route the set serves (#821).
import { rateLimit, requirePermission, webhookEndpointOperations } from "@superschematic/api";
import type { WebhookEndpointOperationsOptions } from "@superschematic/api";

declare abstract class McpEventSubscription {
  id: string;
}

@webhookEndpointOperations(McpEventSubscription)
export abstract class Webhooks {}

const managed: WebhookEndpointOperationsOptions = { managePermission: "webhooks.manage" };

@webhookEndpointOperations(McpEventSubscription, managed)
@requirePermission(["webhooks.use"])
@rateLimit({ requestsPerMinute: 60 })
export abstract class ManagedWebhooks {}

// @ts-expect-error the table is a class, not its name
@webhookEndpointOperations("McpEventSubscription")
export abstract class NamedByString {}

// @ts-expect-error managePermission is one permission
@webhookEndpointOperations(McpEventSubscription, { managePermission: ["webhooks.manage"] })
export abstract class ManyPermissions {}

// @ts-expect-error events is no option of the set
@webhookEndpointOperations(McpEventSubscription, { events: ["ticket.opened"] })
export abstract class UnknownOption {}

export class Methods {
  // @ts-expect-error a class decorator, not a method's
  @webhookEndpointOperations(McpEventSubscription)
  webhooks(): void {}
}
