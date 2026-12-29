/*
Compile-time checks for the MCP events' backing tables, and the webhook
endpoints the subscriptions table keeps (#821). Checked by `bun run
typecheck`, never run.
*/

import { queue } from "./decorators";
import { mcpEvents } from "./mcp";
import type { MCPEventsPart } from "./mcp";

@mcpEvents("log")
export abstract class McpEventLog {}

@mcpEvents("subscriptions")
export abstract class McpEventSubscription {}

@mcpEvents("subscriptions", { endpoints: true })
export abstract class WebhookSubscription {}

@queue()
@mcpEvents("deliveries")
export abstract class McpEventDelivery {}

// @ts-expect-error the log keeps no endpoints
@mcpEvents("log", { endpoints: true })
export abstract class EndpointsOnTheLog {}

// @ts-expect-error endpoints is true or false
@mcpEvents("subscriptions", { endpoints: "on" })
export abstract class EndpointsByString {}

// @ts-expect-error owner is no option of the table
@mcpEvents("subscriptions", { owner: true })
export abstract class UnknownOption {}

declare const part: MCPEventsPart;

// A part a variable names takes no options.
mcpEvents(part);
