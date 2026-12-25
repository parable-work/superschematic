import { intersectPermissions, type Principal } from './auth.js';
import { mcpToolCallResult, type McpCallOutcome, type McpToolSet, type RouterMcpBridgeContext } from './mcp.js';
import type { McpTaskCaller, McpTaskErrorPayload } from './mcp-tasks.js';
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

A task runs with no more than its creator could do. The endpoint records
the creating caller's principal in callerJson: its subject, the calling
service's deployable, and its permissions as the call was granted them,
an API key's narrowed among them, with its kind, grants and teams. The
call runs as that principal. principalOf, when given, looks the subject
up again (identityTaskPrincipal: the user's roles now), and the call runs
with only the permissions both hold, so a role revoked since takes
effect and nothing is gained. A task whose row records no callerJson
fails: it never runs with no principal or a broader one.

On a tenant-scoped database (tenancy.defaultScoped, #1269) the work queue
is tenant-scoped, so each message's row keeps the tenant of the
tools/call that made the task, and the worker restores it before it hands
the message over (runWorker, and the generated worker's claim). Every
step here then runs in that tenant: the task is loaded and recorded there
(the task set names the active tenant), principalOf reads the roles the
subject holds in it, and the tool's route runs in it, since a generated
router keeps a tenant already active rather than resolving one from the
call's request, which has no host of a tenant's. principalOf refuses a
task whose tenant is gone, or whose subject is no longer a member of it
(identityTaskPrincipal), and the task fails with that reason and runs
nothing. With no tenant, a task of a tenant-scoped table is refused
(NoTenantError), and its message fails as any handler's error does.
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

/**
 * The principal a task's subject holds now, from its caller (the
 * callerSubject column) and what the task recorded of it: null when it
 * cannot be looked up, and the recorded principal then bounds the call
 * alone. Throw to fail the task, for a user since disabled. The runner
 * narrows what it answers to the recorded permissions.
 */
export type McpTaskPrincipalOf = (caller: string, recorded: McpTaskCaller) => Principal | null | Promise<Principal | null>;

export { intersectPermissions };

/**
 * The principal a task runs as: what its creator held (recorded), and,
 * when current is the subject's principal now, no more than it holds now
 * either. Null for a task its creator called with no principal.
 */
export function mcpTaskPrincipal(recorded: McpTaskCaller, current: Principal | null): Principal | null {
  if (recorded.subject === null) return null;
  const base: Principal = {
    subject: recorded.subject,
    permissions: [...recorded.permissions],
    ...(recorded.kind !== undefined ? { kind: recorded.kind } : {}),
    ...(recorded.actingFor !== undefined ? { actingFor: recorded.actingFor } : {}),
    ...(recorded.grants !== undefined ? { grants: recorded.grants } : {}),
    ...(recorded.teams !== undefined ? { teams: recorded.teams } : {}),
    ...(recorded.guest ? { guest: true } : {}),
  };
  if (!current) return base;
  // A grant or a team reaches rows: keep of the current ones only those
  // the creator had, and the creator's where the lookup names none.
  const grants =
    current.grants === undefined ? recorded.grants : recorded.grants === undefined ? current.grants : current.grants.filter(g => recorded.grants!.some(r => r.id === g.id));
  const teams = current.teams === undefined ? recorded.teams : recorded.teams === undefined ? undefined : current.teams.filter(t => recorded.teams!.includes(t));
  const { grants: _grants, teams: _teams, links: _links, ...rest } = current;
  return {
    ...rest,
    subject: recorded.subject,
    permissions: intersectPermissions(recorded.permissions, current.permissions),
    ...(current.kind === undefined && recorded.kind !== undefined ? { kind: recorded.kind } : {}),
    ...(current.actingFor === undefined && recorded.actingFor !== undefined ? { actingFor: recorded.actingFor } : {}),
    ...(grants !== undefined ? { grants } : {}),
    ...(teams !== undefined ? { teams } : {}),
    // A guest of either time is one: the flag is added and never taken off (#1360).
    ...(recorded.guest || current.guest ? { guest: true } : {}),
  };
}

/**
 * How a server's task worker looks a task's subject up: the
 * implementation's mcpTaskPrincipal export, when it has one, made with
 * deps, and fallback otherwise (identityTaskPrincipal for an API that
 * signs its users in with the identity runtime). The runner narrows what
 * it answers to the permissions the task recorded.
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
  /** The principal a task's subject holds now, which narrows the recorded one; the recorded one alone by default. */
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
      const recorded = task.callerPrincipal;
      if (!recorded || typeof recorded !== 'object' || !Array.isArray(recorded.permissions)) {
        await tasks.fail(key, errorPayload(INTERNAL_ERROR, "the task records no caller's principal (callerJson), so it does not run"));
        return;
      }
      let principal: Principal | null;
      try {
        principal = mcpTaskPrincipal(recorded, recorded.subject === null ? null : ((await options.principalOf?.(task.caller, recorded)) ?? null));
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
