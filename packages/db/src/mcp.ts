const noopClassDecorator: ClassDecorator = () => {};

/**
 * The backing parts of the MCP Tasks extension (`io.modelcontextprotocol/tasks`, SEP-2663):
 * - `"tasks"`: durable task state table (`status`, `inputRequests`, `result`, `error`, `expiresAt`).
 * - `"work"`: transactional `@queue` draining background task execution and resumption.
 */
export type MCPTasksPart = "tasks" | "work";

/**
 * Marks a DB class as one of the MCP Tasks extension's backing tables (`@mcpTasks("tasks")` or
 * `@queue() @mcpTasks("work")`). The compiler fills each part's fields and indexes automatically.
 */
export function mcpTasks(_part: MCPTasksPart): ClassDecorator {
  return noopClassDecorator;
}

/**
 * The backing parts of the MCP Events extension (`io.modelcontextprotocol/events`, SEP-3415):
 * - `"log"`: append-only event log table backing `events/poll` and cursor catch-up.
 * - `"subscriptions"`: opt-in webhook subscriptions table holding encrypted Standard Webhooks secrets and TTLs.
 * - `"deliveries"`: opt-in transactional `@queue` draining outbound Standard Webhooks POST deliveries.
 */
export type MCPEventsPart = "log" | "subscriptions" | "deliveries";

/**
 * Marks a DB class as one of the MCP Events extension's backing tables (`@mcpEvents("log")`,
 * `@mcpEvents("subscriptions")`, or `@queue() @mcpEvents("deliveries")`). The compiler fills each
 * part's fields and indexes automatically.
 */
export function mcpEvents(_part: MCPEventsPart): ClassDecorator {
  return noopClassDecorator;
}
