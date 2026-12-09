import type { Principal } from './auth.js';
import { mcpToolCallResult, type McpCallOutcome, type McpToolSet, type RouterMcpBridgeContext } from './mcp.js';
import type { McpTaskErrorPayload } from './mcp-tasks.js';
import type { SqlMcpTaskStore } from './mcp-tasks-sql.js';
import { uuidText } from './mcp-sql.js';

/*
The worker of a @queue() @mcpTasks("work") queue (SEP-2663, #1106): each
message is a step of a task the durable task set (mcp-tasks-sql.ts)
wrote. start and resume run the task's tool call, through the API's
router in process (the generated mcpBridge), as the task's caller, and
record what it answered: a result, a tool error among them, completes the
task, and a call that throws fails it with a JSON-RPC error. cancel needs
nothing more: tasks/cancel recorded the cancellation with the message.
prune deletes the tasks past their expiry.

While the call runs the runner looks at the task every checkIntervalMs: a
task cancelled meanwhile aborts the call's request, and its answer is not
recorded. A step of a task that is gone, expired or no longer working is
dropped. A message whose call was cut short by the worker's end comes
back once its claim expires, and the call runs again: a tool of an
@idempotent operation, called with its idempotencyKey argument, answers a
repeat what the first call answered (D140).

The caller is the task's callerSubject, as the endpoint wrote it: the
principal's subject and the calling service's deployable, as JSON.
principalOf makes the principal the call runs as from it; with none the
call runs with no principal, which a route that needs a caller refuses.
*/

/** The principal's subject and the calling service's deployable a task's caller names, each null for none. */
export function mcpTaskCallerOf(caller: string): { readonly subject: string | null; readonly deployable: string | null } {
  try {
    const parsed: unknown = JSON.parse(caller);
    if (Array.isArray(parsed)) {
      return {
        subject: typeof parsed[0] === 'string' ? parsed[0] : null,
        deployable: typeof parsed[1] === 'string' ? parsed[1] : null,
      };
    }
  } catch {
    // A caller another endpoint wrote as its bare subject.
  }
  return { subject: caller === '' ? null : caller, deployable: null };
}

/** How the principal a task runs as is made from its caller. */
export type McpTaskPrincipalOf = (caller: string) => Principal | null | Promise<Principal | null>;

/**
 * The principal a server's task worker runs each task as: the
 * implementation's mcpTaskPrincipal export, when it has one, made with
 * deps, and fallback otherwise (identityTaskPrincipal for an API that
 * signs its users in with the identity runtime).
 */
export async function mcpTaskPrincipalOf<D>(implementation: object, deps: D, fallback?: McpTaskPrincipalOf): Promise<McpTaskPrincipalOf | undefined> {
  const own = (implementation as { mcpTaskPrincipal?: unknown }).mcpTaskPrincipal;
  if (own === undefined) return fallback;
  if (typeof own !== 'function') throw new Error('the implementation exports mcpTaskPrincipal, which is no function (deps) => (caller) => principal');
  const made: unknown = await (own as (deps: D) => unknown)(deps);
  if (typeof made !== 'function') throw new Error('the implementation\'s mcpTaskPrincipal(deps) answered no function (caller) => principal');
  return made as McpTaskPrincipalOf;
}

/** The tool results the endpoint answers, as a task's result keeps them. */
export type McpTaskCallResult = (outcome: McpCallOutcome) => Record<string, unknown>;

export interface McpTaskRunnerOptions {
  /** The durable task set the endpoint writes. */
  readonly tasks: SqlMcpTaskStore;
  /** The tools as one caller is served them: the generated mcpBridge(router). */
  readonly tools: (context: RouterMcpBridgeContext) => McpToolSet;
  /** What a call's outcome is as a tool result; what tools/call answers (mcpToolCallResult) by default. */
  readonly resultOf?: McpTaskCallResult;
  /** The principal a task's caller runs as; none by default. */
  readonly principalOf?: McpTaskPrincipalOf;
  /** How often a running call's task is looked at for a cancellation, in milliseconds; 1000 by default. */
  readonly checkIntervalMs?: number;
  /** How many expired tasks a prune deletes at most. */
  readonly pruneLimit?: number;
  readonly now?: () => number;
}

/** What a worker hands each message to, and prunes with. */
export interface McpTaskRunner {
  /** Runs one message of the work queue: McpTaskWorkMessage, as the queue's generated type carries it. */
  handle(message: { readonly taskId: string; readonly action: string }, signal?: AbortSignal): Promise<void>;
  prune(limit: number): Promise<number>;
}

const INVALID_PARAMS = -32602;
const INTERNAL_ERROR = -32603;

/** The handler of a @queue() @mcpTasks("work") queue's messages. */
export function mcpTaskRunner(options: McpTaskRunnerOptions): McpTaskRunner {
  const { tasks } = options;
  const now = options.now ?? (() => Date.now());
  const checkIntervalMs = Math.max(10, options.checkIntervalMs ?? 1000);
  return {
    prune: limit => tasks.prune(limit),
    async handle(message, signal) {
      if (message.action === 'prune') {
        await tasks.prune(options.pruneLimit ?? 1000);
        return;
      }
      if (message.action === 'cancel') return;
      const key = uuidText(message.taskId);
      const task = await tasks.load(key);
      if (!task || task.expiresAtMs <= now() || task.status !== 'working') return;
      let principal: Principal | null;
      try {
        principal = (await options.principalOf?.(task.caller)) ?? null;
      } catch (error) {
        await tasks.fail(key, errorPayload(INTERNAL_ERROR, `the task's caller could not be established: ${messageOf(error)}`));
        return;
      }
      const controller = new AbortController();
      const abort = () => controller.abort(signal?.reason);
      signal?.addEventListener('abort', abort, { once: true });
      let cancelled = false;
      let timer: ReturnType<typeof setTimeout> | undefined;
      const watch = async (): Promise<void> => {
        try {
          const current = await tasks.load(key);
          if (!current || current.status !== 'working' || current.expiresAtMs <= now()) {
            cancelled = true;
            controller.abort(new Error('the task is no longer working'));
            return;
          }
        } catch {
          // Looked at again at the next tick.
        }
        if (!controller.signal.aborted) timer = setTimeout(() => void watch(), checkIntervalMs);
      };
      timer = setTimeout(() => void watch(), checkIntervalMs);
      try {
        const set = options.tools({
          principal,
          request: new Request('http://mcp.internal/', { signal: controller.signal }),
          requestId: `mcp-task-${task.taskId}`,
        });
        let outcome: McpCallOutcome;
        try {
          outcome = await set.call(task.tool, task.args);
        } catch (error) {
          if (cancelled) return;
          // The worker is stopping: the message goes back and runs again.
          if (signal?.aborted) throw error;
          const code = (error as { name?: string })?.name === 'McpUnknownToolError' ? INVALID_PARAMS : INTERNAL_ERROR;
          await tasks.fail(key, errorPayload(code, messageOf(error)));
          return;
        }
        if (cancelled) return;
        await tasks.complete(key, (options.resultOf ?? mcpToolCallResult)(outcome));
      } finally {
        clearTimeout(timer);
        signal?.removeEventListener('abort', abort);
      }
    },
  };
}

function errorPayload(code: number, message: string): McpTaskErrorPayload {
  return { code, message };
}

function messageOf(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}
