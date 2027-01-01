import type { McpCallOutcome, McpTool, McpToolSet } from '../mcp.js';

type VfsToolProblem = Readonly<Record<string, unknown>> & {
  readonly status: number;
  readonly title: string;
  readonly detail?: string;
  readonly code?: string;
  readonly approval?: string;
};

export interface VfsApiCallRecord {
  readonly tool: string;
  readonly args: Readonly<Record<string, unknown>>;
  readonly durationMs: number;
  readonly ok: boolean;
  readonly status?: number;
  readonly error?: string;
  readonly untrusted?: boolean;
}

export interface VfsExtraApiTool {
  readonly tool: McpTool;
  readonly call: (args: Readonly<Record<string, unknown>>, signal?: AbortSignal) => Promise<unknown>;
}

/** Structured RFC 9457-style problem error a `VfsExtraApiTool` may throw (e.g. HTTP 428 approval/confirmation or 403 gate denial). */
export class VfsExtraToolProblemError extends Error {
  constructor(readonly problem: VfsToolProblem) {
    super(problem.detail || problem.title || `HTTP ${problem.status}`);
    this.name = 'VfsExtraToolProblemError';
  }
}

// Existing two-argument MCP implementations also satisfy this interface.
export interface VfsToolSet extends McpToolSet {
  call(name: string, args: Readonly<Record<string, unknown>>, signal?: AbortSignal): Promise<McpCallOutcome>;
}

export interface VfsToolDispatchOptions {
  readonly toolSet: VfsToolSet;
  readonly toolsByName: ReadonlyMap<string, McpTool>;
  readonly extraTools?: ReadonlyMap<string, VfsExtraApiTool>;
  /** Apply defaults before invoking an MCP tool. Extra tools receive raw arguments. */
  readonly normalizeArgs?: (name: string, args: Record<string, unknown>) => Record<string, unknown>;
  /** Enrich a structured MCP result, leaving content blocks untouched. */
  readonly enrichResult?: (name: string, normalizedArgs: Record<string, unknown>, result: unknown) => unknown;
}

export function toolMode(tool: McpTool): 'read' | 'ask' | 'write' {
  if (tool.annotations?.readOnlyHint === true) return 'read';
  return tool._meta?.invocationPolicy === 'ask' ? 'ask' : 'write';
}

function markedUntrusted(value: unknown): boolean {
  return !!value && typeof value === 'object' && !Array.isArray(value) && 'untrusted' in value && value.untrusted === true;
}

type VfsToolResult = {
  readonly tool: string;
  readonly args: Record<string, unknown>;
  readonly readOnly: boolean;
  readonly durationMs: number;
  readonly untrusted: boolean;
} & (
  | { readonly ok: true; readonly payload: unknown }
  | { readonly ok: false; readonly problem: VfsToolProblem }
  | { readonly ok: false; readonly exception: unknown }
);

export function apiCallRecord(result: VfsToolResult): VfsApiCallRecord {
  const { tool, args, durationMs, ok, untrusted } = result;
  const record = { tool, args, durationMs, ok, ...(untrusted ? { untrusted } : {}) };
  if (result.ok) return { ...record, status: 200 };
  if ('problem' in result) {
    const p = result.problem;
    return { ...record, status: p.status, error: p.detail || p.title };
  }
  const err = result.exception;
  return { ...record, status: 500, error: err instanceof Error ? err.message : String(err) };
}

/** The CLI, Code Mode and lazy data files share caller-scoped tool dispatch. */
export function createVfsToolDispatcher(options: VfsToolDispatchOptions) {
  const lookup = (name: string) => {
    const extra = options.extraTools?.get(name);
    const tool = extra?.tool ?? options.toolsByName.get(name);
    if (!tool) return null;
    return { tool, extra, readOnly: toolMode(tool) === 'read', untrusted: tool._meta?.untrusted === true };
  };

  const call = async (name: string, args: Record<string, unknown>, signal?: AbortSignal): Promise<VfsToolResult> => {
    const found = lookup(name);
    if (!found) throw new Error(`Unknown or unauthorized operation "${name}"`);
    const start = Date.now();
    const details = (payload: unknown, raw?: unknown) => ({
      tool: name,
      args,
      readOnly: found.readOnly,
      durationMs: Date.now() - start,
      untrusted: found.untrusted || markedUntrusted(payload) || markedUntrusted(raw),
    });
    try {
      signal?.throwIfAborted();
      if (found.extra) {
        const payload = await found.extra.call(args, signal);
        return { ...details(payload), ok: true, payload };
      }
      if (options.normalizeArgs) args = options.normalizeArgs(name, args);
      const result = await options.toolSet.call(name, args, signal);
      if ('problem' in result) return { ...details(result.problem), ok: false, problem: result.problem };
      if ('content' in result) return { ...details(result), ok: true, payload: { content: result.content } };
      const raw = result.result;
      const payload = options.enrichResult ? options.enrichResult(name, args, raw) : raw;
      return { ...details(payload, raw), ok: true, payload };
    } catch (exception) {
      if (exception instanceof VfsExtraToolProblemError) {
        return { ...details(exception.problem), ok: false, problem: exception.problem };
      }
      return { ...details(exception), ok: false, exception };
    }
  };
  return { lookup, call };
}
