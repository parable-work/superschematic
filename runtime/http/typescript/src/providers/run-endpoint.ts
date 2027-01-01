import type { SteeringDirective } from '../agents.js';
import { useCredential } from './credentials.js';
import type { AgentInstanceOptions, BrokeredFetchResponse, SandboxToolContext } from './agent-runner.js';
import type { ModelCompletion } from './model.js';

interface RunEndpointOptions {
  readonly endpoint: string;
  readonly token: string;
  readonly fetch?: typeof fetch;
  readonly signal?: AbortSignal;
}

export interface RunTurn extends Omit<ModelCompletion, 'providerState' | 'usage'> {
  readonly usage?: ModelCompletion['usage'];
  readonly pendingSteering?: readonly SteeringDirective[];
  readonly latestSteeringSeq?: number;
  readonly error?: string;
}

interface McpProblem {
  readonly status?: number;
  readonly title?: string;
  readonly code?: string;
  readonly approval?: string;
  readonly detail?: string;
}

export type RunEndpoint = ReturnType<typeof createRunEndpoint>;

export async function readProblemDetail(response: Response, fallbackPrefix: string): Promise<string> {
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

export function safeJsonParse<T>(raw: string | undefined): T | undefined {
  if (!raw) return undefined;
  try {
    return JSON.parse(raw) as T;
  } catch {
    return undefined;
  }
}

// Decode only one event at a time. Leaving the loop at a terminal event
// cancels the response even if the server keeps the connection open.
async function* readEvents(response: Response, signal?: AbortSignal) {
  signal?.throwIfAborted();
  const reader = response.body?.getReader();
  if (!reader) return;
  const cancel = () => { void reader.cancel().catch(() => undefined); };
  signal?.addEventListener('abort', cancel, { once: true });
  const decoder = new TextDecoder();
  let buffer = '';
  let event = '';
  let data: string[] = [];
  try {
    for (;;) {
      const { done, value } = await reader.read();
      signal?.throwIfAborted();
      buffer += done ? decoder.decode() + '\n\n' : decoder.decode(value, { stream: true });
      for (;;) {
        const nl = buffer.indexOf('\n');
        if (nl < 0) break;
        const line = buffer.slice(0, nl).replace(/\r$/u, '');
        buffer = buffer.slice(nl + 1);
        if (line.startsWith('event:')) event = line.slice(6).trim();
        else if (line.startsWith('data:')) data.push(line.slice(5).trimStart());
        else if (!line) {
          if (data.length) {
            signal?.throwIfAborted();
            yield { event, data: data.join('\n') };
          }
          event = '';
          data = [];
        }
      }
      if (done) return;
    }
  } finally {
    signal?.removeEventListener('abort', cancel);
    cancel();
    reader.releaseLock();
  }
}

function isStream(response: Response): boolean {
  return (response.headers.get('content-type') ?? '').toLowerCase().includes('text/event-stream');
}

/** Run-scoped transport for both sandbox runners. Approval policy and suspension stay with each runner. */
export function createRunEndpoint(options: RunEndpointOptions) {
  const call = options.fetch ?? globalThis.fetch;
  const authorization = `Bearer ${options.token}`;
  const signalFor = (signal?: AbortSignal) =>
    signal && options.signal && signal !== options.signal ? AbortSignal.any([options.signal, signal]) : signal ?? options.signal;

  const get = async (path: string): Promise<Response> => {
    options.signal?.throwIfAborted();
    return call(`${options.endpoint}/${path}`, {
      method: 'GET',
      headers: { authorization, accept: 'application/json' },
      ...(options.signal ? { signal: options.signal } : {}),
    });
  };

  const post = async (path: string, body: unknown, extraHeaders?: Readonly<Record<string, string>>, callSignal?: AbortSignal): Promise<Response> => {
    const signal = signalFor(callSignal);
    signal?.throwIfAborted();
    return call(`${options.endpoint}/${path}`, {
      method: 'POST',
      headers: { authorization, 'content-type': 'application/json', accept: 'application/json, text/event-stream', ...extraHeaders },
      body: JSON.stringify(body),
      ...(signal ? { signal } : {}),
    });
  };

  const sleep = async (ms: number, callSignal?: AbortSignal): Promise<void> => {
    const signal = signalFor(callSignal);
    signal?.throwIfAborted();
    await new Promise<void>((resolve, reject) => {
      const onAbort = () => {
        clearTimeout(timer);
        reject(signal?.reason);
      };
      const timer = setTimeout(() => {
        signal?.removeEventListener('abort', onAbort);
        resolve();
      }, ms);
      signal?.addEventListener('abort', onAbort, { once: true });
    });
  };

  const readRpc = async (response: Response, callSignal?: AbortSignal): Promise<unknown> => {
    if (!isStream(response)) {
      // Some MCP transports omit the event-stream content type on their single message.
      const text = await response.text();
      if (!/^data:/mu.test(text)) return JSON.parse(text);
      response = new Response(text);
    }
    for await (const { event, data } of readEvents(response, signalFor(callSignal))) {
      if (!event || event === 'message') return JSON.parse(data);
    }
    throw new Error('MCP stream ended without a message');
  };

  let rpcId = 0;
  const mcpCall = async (
    name: string,
    args: unknown,
    signal?: AbortSignal
  ): Promise<{ text: string; untrusted: boolean; problem?: McpProblem }> => {
    const response = await post('mcp', { jsonrpc: '2.0', id: ++rpcId, method: 'tools/call', params: { name, arguments: args ?? {} } }, undefined, signal);
    if (response.status === 401) return { text: 'the run has ended', untrusted: false, problem: { status: 401, title: 'unauthorized', code: 'unauthorized' } };
    const body = await readRpc(response, signal) as {
      result?: { content?: { text?: string }[]; isError?: boolean; structuredContent?: Record<string, unknown> };
      error?: { message?: string };
    };
    if (body.error) return { text: body.error.message ?? 'tool error', untrusted: false, problem: { status: 400, title: 'error', detail: body.error.message ?? 'tool error' } };
    const text = body.result?.content?.map(c => c.text ?? '').join('') ?? '';
    const structured = body.result?.structuredContent;
    if (!body.result?.isError) {
      const parsed = safeJsonParse<{ untrusted?: boolean }>(text);
      return { text, untrusted: Boolean(structured?.untrusted || parsed?.untrusted) };
    }
    const problem = { ...safeJsonParse<McpProblem>(text), ...structured };
    return { text, untrusted: false, problem };
  };

  const gate = async (name: string, args: unknown, toolCallId: string, signal?: AbortSignal) => {
    const response = await post('gate', { tool: name, input: args ?? {}, phase: 'pre', toolCallId }, undefined, signal);
    const text = await response.text().catch(() => '');
    signalFor(signal)?.throwIfAborted();
    const parsed = safeJsonParse<{
      allowed?: boolean;
      code?: string;
      detail?: string;
      approval?: string;
      untrusted?: boolean;
    }>(text) ?? {};
    return { ok: response.ok, status: response.status, text, parsed };
  };

  const readTurn = async (
    response: Response,
    onEvent?: (name: string, data: Record<string, unknown>) => void,
    callSignal?: AbortSignal
  ): Promise<RunTurn> => {
    const signal = signalFor(callSignal);
    signal?.throwIfAborted();
    if (!isStream(response)) {
      const turn = await response.json() as RunTurn;
      onEvent?.('start', {});
      return turn;
    }
    for await (const { event, data } of readEvents(response, signal)) {
      if (event === 'done') return JSON.parse(data) as RunTurn;
      const parsed = safeJsonParse<Record<string, unknown>>(data);
      if (!parsed) continue;
      if (event === 'error') {
        const error = String(parsed.detail ?? parsed.message ?? 'model_failed');
        return { content: '', toolCalls: [], stop: 'end', error };
      }
      onEvent?.(event, parsed);
    }
    throw new Error('SSE turn stream ended before done');
  };

  return { get, post, mcpCall, readRpc, gate, readTurn, sleep };
}

/** The credential list can grow as the Pi runner receives new grants. */
export function createSandboxToolContext(
  post: RunEndpoint['post'],
  credentials: SandboxToolContext['credentials'],
  provider: AgentInstanceOptions['credentials'],
  enableInternet?: boolean
): SandboxToolContext {
  return {
    credentials,
    ...(enableInternet !== undefined ? { enableInternet } : {}),
    async useCredential(ref, target, runner) {
      const hashIdx = ref.lastIndexOf('#');
      const baseRef = hashIdx > 0 ? ref.slice(0, hashIdx) : ref;
      if (provider) {
        if (!credentials.some(c => c.ref === ref || c.ref === baseRef)) throw new Error(`the run holds no credential ${ref}`);
        return useCredential({
          provider: provider.provider,
          providerName: provider.name,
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
}
