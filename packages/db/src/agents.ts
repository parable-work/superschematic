/** The parts of the agent orchestration (D158), each a class the build fills. */
export type AgentsPart = "definitions" | "runs" | "requests" | "policies" | "approvals" | "controls" | "actions" | "memory";

/**
 * Execution mode for an agent definition or run (#930):
 * - `"turn-loop"`: default D158 server-mediated turn loop (`ModelProvider` + polling `SandboxProvider`).
 * - `"acp-session"`: ACP (Agent Client Protocol) JSON-RPC stdio bridge over the API's `/api/mcp` endpoint.
 * - `"remote-body"`: zero-backchannel remote agent launched one-way via `RemoteAgentLauncher`;
 *   requires `maxLifetimeSeconds` as a hard substrate TTL backstop.
 */
export type AgentExecutionMode = "turn-loop" | "acp-session" | "remote-body";

export const AGENT_EXECUTION_MODES: readonly AgentExecutionMode[] = ["turn-loop", "acp-session", "remote-body"];

/** Lifecycle configuration for `"remote-body"` agent definitions and runs (#930). */
export interface RemoteBodyAgentConfig {
  readonly executionMode: "remote-body";
  /** Seconds of inactivity before the remote body gracefully self-reaps. */
  readonly idleShutdownSeconds?: number;
  /** Mandatory substrate-level hard TTL backstop in seconds (e.g. K8s activeDeadlineSeconds). */
  readonly maxLifetimeSeconds: number;
  /** Converge concurrent launches for the same agentId to a single live body. */
  readonly singleInstance?: boolean;
}

/**
 * Marks a class as one of the agent orchestration's tables (D158). The
 * build adds each of its part's fields the class does not declare, so a
 * class may add its own: the controls a Budget over `budgetLimit`, the
 * runs Lease and Retries over a Workflow `status`.
 *
 * - `definitions`: an agent, a `@versioned` table: its name, purpose,
 *   instructions, role (each agent is its own principal), tools,
 *   credential references, model, provider slots, execution mode
 *   (`turn-loop`, `acp-session`, `remote-body`), lifecycle limits
 *   (`idleShutdownSeconds`, `maxLifetimeSeconds`, `singleInstance`) and
 *   per-run limits.
 * - `runs`: a run's record: its trigger, the definition version it ran,
 *   its execution mode and lifecycle parameters, scope, reads, writes,
 *   messages, approvals, cost and outcome.
 * - `requests`: the dispatcher's queue, a `@queue` class.
 * - `policies`: auto, tell or ask per agent and per operation or class.
 * - `approvals`: what an ask holds: the exact parameters and their hash.
 * - `controls`: one row per agent and one for every agent: the stop
 *   switch and the budget.
 * - `actions` (optional): ephemeral dynamic secure UI links (`/a/<id>`)
 *   persisted durably in Postgres/D1 for multi-replica deployments.
 * - `memory` (optional): two-tier durable agent memory (hot `core` index
 *   and cold named slugs) scoped by `(agentId, scopeKey, slug)` with
 *   fail-closed hydration and optional `@versioned` CAS history.
 *
 * ```ts
 * @versioned @agents("definitions") export abstract class Agent {}
 * @agents("runs") export abstract class AgentRun {}
 * @queue() @agents("requests") export abstract class AgentRunRequest {}
 * ```
 */
export function agents(_part: AgentsPart): ClassDecorator {
  return () => {};
}
