import type { Agents, Autonomy, GateOutcome, IfcEgressOutcome, OperationClass } from './agents.js';
import { MemoryError } from './agents-memory.js';
import { VfsScriptError } from './agents-scripts.js';
import type { Principal } from './auth.js';
import type { McpCallOutcome } from './mcp.js';
import type { ProblemBody } from './problem.js';

type Args = Readonly<Record<string, unknown>>;
type Allowed = Extract<GateOutcome, { run: true }>;
type Denied = Extract<GateOutcome, { run: false }> | Extract<IfcEgressOutcome, { allowed: false }>;
type Egress = Omit<Parameters<Agents['checkEgress']>[1], 'operation' | 'operationClass'>;
type ToolSource = 'custom' | 'bridge' | 'memory' | 'script';

interface Policy {
  class: OperationClass;
  mode?: Autonomy;
  forceAsk?: boolean;
  /** Bind the approval to normalized arguments, but audit the original call. */
  params?: Args;
  egress?: boolean | Egress;
  /** message_party applies autonomy at send time, after the egress check. */
  egressOnly?: boolean;
}

interface GuardContext {
  gate: (principal: Principal, name: string, args: Args, policy: Policy) => Promise<GateOutcome>;
  checkEgress: Agents['checkEgress'];
  recordCall: (runId: string, name: string, args: unknown, outcome: string, counts: Args, ref?: string) => Promise<void>;
  acted: (runId: string, name: string, extra?: Args) => Promise<void>;
  redactText: (text: string) => string;
}

export function toolProblem(status: number, code: string, detail: string, extra: Args = {}): { problem: ProblemBody } {
  return { problem: { type: 'about:blank', title: code, status, detail, code, ...extra } };
}

function refusal(denied: Denied, includeDeclassification: boolean) {
  return toolProblem(denied.status, denied.code, denied.detail, {
    ...(denied.approval ? { approval: denied.approval } : {}),
    ...(includeDeclassification && 'declassification' in denied && denied.declassification
      ? { declassification: denied.declassification } : {}),
  });
}

function failureOf(source: ToolSource, err: unknown): { status: number; code: string } {
  if (source === 'memory' || source === 'script') {
    if ((source === 'memory' && err instanceof MemoryError) || (source === 'script' && err instanceof VfsScriptError)) {
      return { status: err.status, code: err.code };
    }
    return { status: 500, code: `${source}_error` };
  }
  const explicit = (err as { status?: unknown } | null)?.status;
  let status = 500;
  if (typeof explicit === 'number') status = explicit;
  else if (source === 'custom' && err instanceof Error) {
    if (err.name === 'AccessRefusedError') status = 403;
    if (err.name === 'NotFoundError') status = 404;
  }
  return { status, code: status === 404 ? 'not_found' : status === 403 ? 'forbidden' : 'failed' };
}

export function createToolGuard(ctx: GuardContext) {
  /** The generated router owns its audit trail. Agent tools and routes record refusals here. */
  const check = async (principal: Principal, name: string, args: Args, policy: Policy, runId?: string): Promise<Allowed | ReturnType<typeof toolProblem>> => {
    const deny = async (outcome: Denied) => {
      if (runId !== undefined) await ctx.recordCall(runId, name, args, outcome.code, {}, outcome.approval);
      return refusal(outcome, runId !== undefined);
    };
    if (policy.egress) {
      const egress = await ctx.checkEgress(principal, {
        operation: name, operationClass: policy.class,
        ...(policy.egress === true ? { params: args } : policy.egress),
      });
      if (!egress.allowed) return deny(egress);
      if (policy.egressOnly) return { run: true, mode: 'auto' } as const;
    }
    const result = await ctx.gate(principal, name, policy.params ?? args, {
      class: policy.class,
      ...(policy.mode ? { mode: policy.mode } : {}),
      ...(policy.forceAsk ? { forceAsk: true } : {}),
    });
    return result.run ? result : deny(result);
  };

  /** A local operation is recorded as allowed before the sandbox performs it. */
  const route = async (principal: Principal, runId: string, name: string, args: Args, policy: Policy) => {
    const result = await check(principal, name, args, policy, runId);
    if ('problem' in result) return Response.json(result.problem, { status: result.problem.status });
    if (result.mode === 'tell') await ctx.acted(runId, name);
    return result;
  };

  const forTools = (principal: Principal, runId: string) => {
    const record = (name: string, args: unknown, outcome: string, counts: Args, ref?: string) =>
      ctx.recordCall(runId, name, args, outcome, counts, ref);
    const guard = (name: string, args: Args, policy: Policy) => check(principal, name, args, policy, runId);
    const acted = (name: string, extra?: Args) => ctx.acted(runId, name, extra);

    /** Complete the common MCP path. Tools with custom accounting use guard directly. */
    const guarded = async (
      name: string,
      args: Args,
      policy: Policy & { source: ToolSource; untrusted?: boolean },
      execute: () => Promise<McpCallOutcome>
    ): Promise<McpCallOutcome> => {
      const allowed = await guard(name, args, policy);
      if ('problem' in allowed) return allowed;
      try {
        const outcome = await execute();
        if ('problem' in outcome) {
          await record(name, args, `failed ${outcome.problem.status}`, {});
          return outcome;
        }
        const counter = policy.class === 'read' ? 'reads' : policy.class === 'messageParty' ? 'messagesSent' : 'writes';
        await record(name, args, 'done', { [counter]: 1, ...(policy.untrusted ? { untrusted: 1 } : {}) });
        if (allowed.mode === 'tell') await acted(name);
        if (policy.untrusted && 'result' in outcome) return { result: { untrusted: true, content: outcome.result } };
        return outcome;
      } catch (err) {
        const { status, code } = failureOf(policy.source, err);
        await record(name, args, `failed ${status}`, {});
        return toolProblem(status, code, ctx.redactText(err instanceof Error ? err.message : String(err)));
      }
    };
    return { guard, guarded, acted, record };
  };

  return { check, forTools, route };
}
