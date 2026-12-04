import { useCredential, type CredentialProvider, type CredentialUse, type InjectionRunner, type InjectionTarget } from './credentials.js';
import type { ModelMessage, ModelToolCall } from './model.js';

/*
The program a sandbox instance runs for an agent run (D158), the other side
of the dispatcher's agent routes. It reads what the dispatcher gave the
instance: AGENT_ENDPOINT, AGENT_RUN_ID, AGENT_CREDENTIALS (references alone)
and the secret AGENT_RUN_TOKEN. Each turn it posts the tool results it has
to <endpoint>/turn, where the app's model provider completes the turn with
the run's tools, meters it against the budget and writes the transcript, so
the instance holds no model key and no budget of its own. Each tool call it
runs through the run's MCP endpoint (<endpoint>/mcp) as the run's token, or,
for a tool the sandbox runs itself, in process. A call an approval holds
(428 approval_required) is tried again until it runs, is denied, or
approvalWaitMs passes. A credential a tool needs is resolved here, with
useCredential: its value goes to the runner that uses it (a request's
header, a browser's field) and never to the endpoint, the model or a log;
the endpoint is told the reference, the provider, the target and the time.
When the model ends its turns, the runner reports the outcome at
<endpoint>/finish and exits; the dispatcher's watch ends the run.

Nothing here imports pg or Hono: it runs in any sandbox with fetch.
*/

/** Request executed out-of-process by the dispatcher's credential broker. */
export interface BrokeredFetchRequest {
  readonly ref: string;
  readonly url: string;
  readonly method?: string;
  readonly headers?: Readonly<Record<string, string>>;
  readonly body?: string;
  readonly headerName?: string;
  readonly toolCallId?: string;
}

/** Redacted response returned by the out-of-process credential broker. */
export interface BrokeredFetchResponse {
  readonly status: number;
  readonly headers: Readonly<Record<string, string>>;
  readonly body: string;
  readonly untrusted: true;
}

/** What a tool the sandbox runs is given. */
export interface SandboxToolContext {
  /** Resolves a reference the run holds into target and hands the value to runner, recording the use with the run. */
  useCredential(ref: string, target: InjectionTarget, runner: InjectionRunner): Promise<CredentialUse>;
  /** Executes a credentialed HTTP request out-of-process via the dispatcher's broker so secret values never enter the sandbox. */
  brokeredFetch?(request: BrokeredFetchRequest): Promise<BrokeredFetchResponse>;
  /** The run's credential references, as AGENT_CREDENTIALS gave them. */
  readonly credentials: readonly { readonly ref: string; readonly site?: string; readonly header?: string; readonly selector?: string }[];
  /** Whether outbound internet egress is permitted for this run. */
  readonly enableInternet?: boolean;
}

/** A tool the sandbox runs in process. */
export type SandboxToolHandler = (input: Readonly<Record<string, unknown>>, ctx: SandboxToolContext) => Promise<unknown>;

/** What runAgentInstance takes. */
export interface AgentInstanceOptions {
  /** The instance's environment: process.env. */
  readonly env: Readonly<Record<string, string | undefined>>;
  readonly fetch?: typeof fetch;
  /** The credential provider the instance resolves references through, and its name for the record. */
  readonly credentials?: { readonly provider: CredentialProvider; readonly name: string };
  /** The tools the sandbox runs itself, by name. */
  readonly tools?: Readonly<Record<string, SandboxToolHandler>>;
  /** How long a call waits for its approval, in milliseconds; 60000 unless set. */
  readonly approvalWaitMs?: number;
  /** How often a waiting call is tried again, in milliseconds; 1000 unless set. */
  readonly pollMs?: number;
  /** The most turns it takes; AGENT_MAX_TURNS or 50 unless set. */
  readonly maxTurns?: number;
}

/** What a run of the instance came to. */
export interface AgentInstanceResult {
  readonly outcome: 'done' | 'failed' | 'stopped' | 'waiting';
  readonly turns: number;
  readonly summary: string;
  /** Approval ID awaiting a decision when outcome is 'waiting' (durably suspended). */
  readonly approvalId?: string;
  /** Ephemeral Action ID awaiting submission when outcome is 'waiting' (durably suspended). */
  readonly actionId?: string;
}

const sleep = (ms: number) => new Promise(resolve => setTimeout(resolve, ms));

/** The JSON-RPC answer of an MCP endpoint: its body, or the data of the one message event it streams. */
function rpcBody(text: string): unknown {
  const data = text
    .split(/\r?\n/u)
    .filter(line => line.startsWith('data:'))
    .map(line => line.slice(5).trim())
    .join('');
  return JSON.parse(data || text);
}

async function readProblemDetail(response: Response, fallbackPrefix: string): Promise<string> {
  const text = await response.text().catch(() => '');
  try {
    const parsed = JSON.parse(text) as { detail?: string; message?: string; title?: string };
    const detail = parsed.detail || parsed.message || parsed.title;
    if (detail) return `${fallbackPrefix}: ${detail}`;
  } catch {
    // Response is not JSON.
  }
  return text ? `${fallbackPrefix}: ${text.slice(0, 500)}` : fallbackPrefix;
}

async function readTurnCompletion(response: Response): Promise<{ content: string; toolCalls: ModelToolCall[]; stop: string; error?: string }> {
  const contentType = (response.headers.get('content-type') ?? '').toLowerCase();
  if (!contentType.includes('text/event-stream')) {
    return (await response.json()) as { content: string; toolCalls: ModelToolCall[]; stop: string };
  }
  const text = await response.text();
  let eventName = '';
  for (const line of text.split(/\r?\n/u)) {
    if (line.startsWith('event:')) eventName = line.slice(6).trim();
    else if (line.startsWith('data:')) {
      const raw = line.slice(5).trim();
      if (!raw) continue;
      if (eventName === 'done') return JSON.parse(raw) as { content: string; toolCalls: ModelToolCall[]; stop: string };
      if (eventName === 'error') {
        const err = JSON.parse(raw) as { detail?: string; message?: string };
        return { content: '', toolCalls: [], stop: 'end', error: err.detail ?? err.message ?? 'model_failed' };
      }
    } else if (line.trim() === '') {
      eventName = '';
    }
  }
  throw new Error('SSE turn stream ended without a done event');
}

/** Runs an agent run's turns inside its sandbox instance until the model ends them or the run is stopped. */
export async function runAgentInstance(options: AgentInstanceOptions): Promise<AgentInstanceResult> {
  const env = options.env;
  const endpoint = (env.AGENT_ENDPOINT ?? '').replace(/\/+$/u, '');
  const token = env.AGENT_RUN_TOKEN ?? '';
  if (!endpoint || !token) throw new Error('runAgentInstance: AGENT_ENDPOINT and AGENT_RUN_TOKEN are the instance\'s');
  const envMaxTurns = env.AGENT_MAX_TURNS !== undefined ? Number(env.AGENT_MAX_TURNS) : NaN;
  const maxTurns = options.maxTurns ?? (Number.isFinite(envMaxTurns) && envMaxTurns > 0 ? Math.floor(envMaxTurns) : 50);
  const call = options.fetch ?? globalThis.fetch;
  const credentials = JSON.parse(env.AGENT_CREDENTIALS ?? '[]') as SandboxToolContext['credentials'];
  const post = async (path: string, body: unknown): Promise<Response> =>
    call(`${endpoint}/${path}`, { method: 'POST', headers: { authorization: `Bearer ${token}`, 'content-type': 'application/json', accept: 'application/json, text/event-stream' }, body: JSON.stringify(body) });

  const enableInternet = env.AGENT_ENABLE_INTERNET === '0' ? false : env.AGENT_ENABLE_INTERNET === '1' ? true : undefined;
  const ctx: SandboxToolContext = {
    credentials,
    ...(enableInternet !== undefined ? { enableInternet } : {}),
    async useCredential(ref, target, runner) {
      if (!options.credentials && target.kind !== 'fill') {
        throw new Error('the instance has no credential provider; use brokeredFetch (POST /credential-fetch) for credentialed HTTP requests');
      }
      const hashIdx = ref.lastIndexOf('#');
      const baseRef = hashIdx > 0 ? ref.slice(0, hashIdx) : ref;
      if (options.credentials) {
        if (!credentials.some(c => c.ref === ref || c.ref === baseRef)) throw new Error(`the run holds no credential ${ref}`);
        return useCredential({
          provider: options.credentials.provider,
          providerName: options.credentials.name,
          ref,
          target,
          runner,
          record: async use => {
            await post('credential', { ref: use.ref, provider: use.provider, target: use.target, usedAt: use.usedAt.toISOString() });
          },
        });
      }
      if (target.kind !== 'fill') {
        throw new Error('the instance has no credential provider; use brokeredFetch (POST /credential-fetch) for credentialed HTTP requests');
      }
      if (!credentials.some(c => c.ref === ref || c.ref === baseRef) && !target.field) {
        throw new Error(`the run holds no credential ${ref}`);
      }
      const response = await post('credential-fill', {
        ref,
        site: target.site,
        selector: target.selector,
        ...(target.frameSelector ? { frameSelector: target.frameSelector } : {}),
        ...(target.field ? { field: target.field } : {}),
      });
      if (!response.ok) throw new Error(await readProblemDetail(response, `credential-fill failed (${response.status})`));
      const payload = (await response.json()) as { ref?: string; provider?: string; value?: string };
      if (typeof payload.value !== 'string') throw new Error('credential-fill returned no value');
      await runner.fill(target.selector, payload.value, target.frameSelector ? { frameSelector: target.frameSelector } : undefined);
      return {
        ref,
        provider: payload.provider ?? 'broker',
        target,
        usedAt: new Date(),
      };
    },
    async brokeredFetch(request) {
      const response = await post('credential-fetch', request);
      if (!response.ok) throw new Error(await readProblemDetail(response, `credential-fetch failed (${response.status})`));
      return (await response.json()) as BrokeredFetchResponse;
    },
  };

  let rpc = 0;
  const mcp = async (name: string, args: unknown): Promise<{ text: string; problem?: { status?: number; code?: string } }> => {
    const response = await post('mcp', { jsonrpc: '2.0', id: ++rpc, method: 'tools/call', params: { name, arguments: args ?? {} } });
    if (response.status === 401) return { text: 'the run has ended', problem: { status: 401, code: 'unauthorized' } };
    const body = rpcBody(await response.text()) as { result?: { content?: { text?: string }[]; isError?: boolean; structuredContent?: { status?: number; code?: string } }; error?: { message?: string } };
    if (body.error) return { text: body.error.message ?? 'tool error', problem: { status: 400 } };
    const text = body.result?.content?.map(c => c.text ?? '').join('') ?? '';
    if (!body.result?.isError) return { text };
    let problem: { status?: number; code?: string } = body.result?.structuredContent ?? {};
    try {
      problem = { ...(JSON.parse(text) as { status?: number; code?: string }), ...problem };
    } catch {
      // A tool error whose text is no problem document.
    }
    return { text, problem };
  };

  const gateLocal = async (name: string, args: unknown, toolCallId: string): Promise<{ allowed: boolean; strictGate: boolean; text?: string }> => {
    const until = Date.now() + (options.approvalWaitMs ?? 60_000);
    for (;;) {
      const response = await post('gate', { tool: name, input: args ?? {}, phase: 'pre', toolCallId });
      const text = await response.text().catch(() => '');
      let parsed: { allowed?: boolean; status?: number; code?: string } = {};
      try {
        parsed = JSON.parse(text) as typeof parsed;
      } catch {
        // Non-JSON body.
      }
      if (response.status === 428) {
        if (Date.now() > until) return { allowed: false, strictGate: true, text: text || JSON.stringify({ status: 428, code: 'approval_required' }) };
        await sleep(options.pollMs ?? 1000);
        continue;
      }
      if (!response.ok || parsed.allowed === false) {
        return { allowed: false, strictGate: true, text: text || JSON.stringify({ status: response.status, code: parsed.code ?? 'forbidden' }) };
      }
      return { allowed: true, strictGate: parsed.allowed === true };
    }
  };

  const runTool = async (toolCall: ModelToolCall): Promise<string> => {
    const local = options.tools?.[toolCall.name];
    if (local) {
      const gated = await gateLocal(toolCall.name, toolCall.input, toolCall.id);
      if (!gated.allowed) return gated.text ?? JSON.stringify({ status: 403, code: 'forbidden' });
      try {
        const result = await local((toolCall.input ?? {}) as Record<string, unknown>, ctx);
        if (gated.strictGate) {
          await post('gate', { tool: toolCall.name, input: toolCall.input ?? {}, phase: 'post', toolCallId: toolCall.id, outcome: 'done' });
        }
        return JSON.stringify(result);
      } catch (err) {
        if (gated.strictGate) {
          await post('gate', { tool: toolCall.name, input: toolCall.input ?? {}, phase: 'post', toolCallId: toolCall.id, outcome: 'failed' });
        }
        return JSON.stringify({ error: err instanceof Error ? err.message : String(err) });
      }
    }
    const until = Date.now() + (options.approvalWaitMs ?? 60_000);
    for (;;) {
      const answer = await mcp(toolCall.name, toolCall.input);
      if (answer.problem?.status !== 428 || Date.now() > until) return answer.text;
      await sleep(options.pollMs ?? 1000);
    }
  };

  const messages: ModelMessage[] = [];
  let summary = '';
  for (let turn = 1; turn <= maxTurns; turn++) {
    const response = await post('turn', { messages });
    messages.length = 0;
    if (response.status === 409 || response.status === 401) return { outcome: 'stopped', turns: turn - 1, summary };
    if (!response.ok) {
      const failureSummary = await readProblemDetail(response, `the turn answered ${response.status}`);
      await post('finish', { outcome: 'failed', summary: failureSummary });
      return { outcome: 'failed', turns: turn, summary: failureSummary };
    }
    const completion = await readTurnCompletion(response);
    if (completion.error) {
      const failureSummary = `model_failed: ${completion.error}`;
      await post('finish', { outcome: 'failed', summary: failureSummary });
      return { outcome: 'failed', turns: turn, summary: failureSummary };
    }
    summary = completion.content;
    if (completion.toolCalls.length === 0) {
      await post('finish', { outcome: 'done', summary });
      return { outcome: 'done', turns: turn, summary };
    }
    for (const toolCall of completion.toolCalls) {
      messages.push({ role: 'tool', toolCallId: toolCall.id, toolName: toolCall.name, content: await runTool(toolCall) });
    }
  }
  const exhaustedSummary = summary
    ? `${summary}\nstopped after reaching maxTurns (${maxTurns})`
    : `stopped after reaching maxTurns (${maxTurns})`;
  await post('finish', { outcome: 'failed', summary: exhaustedSummary });
  return { outcome: 'failed', turns: maxTurns, summary: exhaustedSummary };
}
