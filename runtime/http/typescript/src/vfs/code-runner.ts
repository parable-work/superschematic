// Core sandboxed TypeScript Code Mode execution runner for `@superschematic/http-runtime/vfs`.
//
// Enforces all superschematic security invariants centrally across any `VfsCodeExecutor` backend:
// - Caller-scoped McpToolSet authorization (RBAC, @audience, Grant reach, @autonomy)
// - Concurrency semaphore + per-run total/write API call budgets
// - Uncatchable fail-fast abort on HTTP 428 confirmation/approval with full mutation receipt
// - Untrusted data taint propagation (including tainting `/tmp/` files written by tainted scripts)
// - Telemetry recording (`VfsCodeExecutionRecord` + `VfsApiCallRecord`)
//
// Zero `node:*` or `bun:*` imports — compatible with Node, Bun, and Cloudflare Workers.
import type { McpTool, McpToolSet } from '../mcp.js';
import { VfsExtraToolProblemError, type VfsApiCallRecord, type VfsExtraApiTool } from './api-command.js';
import { byteLengthUtf8, isSecretTmpPath } from './spill.js';
import {
  createPortableTsCompiler,
  type VfsTsCompiler,
  type VfsTypeCheckDiagnostic,
} from './ts-compiler.js';

export const DEFAULT_CODE_MAX_API_CALLS = 50;
export const DEFAULT_CODE_MAX_WRITE_CALLS = 20;
export const DEFAULT_CODE_MAX_CONCURRENT_API_CALLS = 6;
export const DEFAULT_CODE_TIMEOUT_MS = 30_000;
export const DEFAULT_CODE_MEMORY_LIMIT_BYTES = 64 * 1024 * 1024;
const MIN_CODE_TIMEOUT_MS = 250;
const MAX_CODE_TIMEOUT_MS = 300_000;
const MAX_SCRIPT_WRITE_BYTES = 2 * 1024 * 1024;

export interface VfsCodeHostBridge {
  /** Calls an authorized MCP tool (or extraTool) with concurrency, budget, taint, and 428 abort handling. */
  callApi(handle: string, args: unknown, signal: AbortSignal): Promise<unknown>;
  /** Sandboxed VFS operations enforcing read-only mounts, secret-path filters, quotas, and taint tracking. */
  readonly vfs: {
    readText(path: string): Promise<string>;
    readJson(path: string): Promise<unknown>;
    readJsonl(path: string): Promise<unknown[]>;
    writeText(path: string, content: string): Promise<void>;
    list(dirPath: string): Promise<string[]>;
    exists(path: string): Promise<boolean>;
  };
  /** Bounded async pause (clamped 0..15000ms), aborted cleanly when the script aborts or times out. */
  sleep(ms: number, signal?: AbortSignal): Promise<void>;
  /** Authorized tools exposed as `api.<name>` / `tools.<name>` inside the sandbox. */
  readonly tools: readonly {
    readonly name: string;
    readonly description?: string;
    readonly mode: 'read' | 'ask' | 'write';
  }[];
}

export interface VfsCodeExecuteRequest {
  readonly jsCode: string;
  /** Original TypeScript source (provided for executors with `nativeTypeScript: true`). */
  readonly tsSource: string;
  readonly entryPath: string;
  readonly args: readonly string[];
  readonly stdin: string;
  readonly timeoutMs: number;
  readonly memoryLimitBytes: number;
  readonly signal: AbortSignal;
  readonly bridge: VfsCodeHostBridge;
}

export interface VfsCodeExecutorResult {
  readonly ok: boolean;
  readonly stdout: string;
  readonly stderr: string;
  readonly returnValue?: unknown;
  readonly error?: {
    readonly kind: 'script' | 'timeout' | 'aborted' | 'sandbox';
    readonly name?: string;
    readonly message: string;
    readonly stack?: string;
  };
}

export interface VfsCodeExecutor {
  readonly name: string;
  /** True when the executor is a capability-only VM safe under `bash_secret_wall` (e.g. QuickJS-WASM). */
  readonly secretWallSafe: boolean;
  /** True when the executor executes TypeScript natively without JS compilation (e.g. Node 24 / Bun 1.4). */
  readonly nativeTypeScript?: boolean;
  execute(request: VfsCodeExecuteRequest): Promise<VfsCodeExecutorResult>;
  close?(): Promise<void>;
}

export interface VfsCodeMutationRecord {
  readonly tool: string;
  readonly args: Readonly<Record<string, unknown>>;
  readonly ok: boolean;
  readonly status?: number;
  readonly durationMs: number;
  readonly error?: string;
}

export interface VfsCodeConfirmationRequired {
  readonly tool: string;
  readonly args: Readonly<Record<string, unknown>>;
  readonly problem: Readonly<Record<string, unknown>>;
}

export interface VfsCodeExecutionRecord {
  readonly entryPath: string;
  readonly executor: string;
  readonly checkOnly: boolean;
  readonly ok: boolean;
  readonly exitCode: number;
  readonly durationMs: number;
  readonly apiCallCount: number;
  readonly writeCallCount: number;
  readonly mutations: readonly VfsCodeMutationRecord[];
  readonly untrusted: boolean;
  readonly confirmationRequired?: VfsCodeConfirmationRequired;
  readonly error?: string;
}

export interface VfsCodeRunRequest {
  /** VFS path under `/tmp/` or `/scripts/` to execute (mutually exclusive with `code`, or serves as filename label). */
  readonly path?: string;
  /** Inline TypeScript/JavaScript source code to execute. */
  readonly code?: string;
  /** Arguments exposed as `args` inside the script. */
  readonly args?: readonly string[];
  /** UTF-8 stdin exposed as `stdin` inside the script. */
  readonly stdin?: string;
  /** When true, only compile/check the script without executing it. */
  readonly checkOnly?: boolean;
  /** Per-call wall-clock timeout override (clamped to session ceiling). */
  readonly timeoutMs?: number;
  /** Optional external abort signal. */
  readonly signal?: AbortSignal;
}

export interface VfsCodeRunResult {
  readonly ok: boolean;
  /** 0 = success, 1 = compile/runtime/budget error, 2 = HTTP 428 confirmation/approval required, 124 = timeout. */
  readonly exitCode: number;
  readonly entryPath: string;
  readonly stdout: string;
  readonly stderr: string;
  readonly returnValue?: unknown;
  readonly diagnostics: readonly VfsTypeCheckDiagnostic[];
  readonly apiCallCount: number;
  readonly writeCallCount: number;
  readonly mutations: readonly VfsCodeMutationRecord[];
  readonly confirmationRequired?: VfsCodeConfirmationRequired;
  readonly durationMs: number;
  readonly untrusted: boolean;
}

export interface VfsCodeRunnerOptions {
  readonly executor: VfsCodeExecutor;
  readonly compiler?: VfsTsCompiler;
  readonly toolSet: McpToolSet;
  readonly toolsByName: ReadonlyMap<string, McpTool>;
  readonly extraTools?: ReadonlyMap<string, VfsExtraApiTool>;
  readonly normalizeArgs?: (name: string, args: Record<string, unknown>) => Record<string, unknown>;
  readonly enrichResult?: (name: string, normalizedArgs: Record<string, unknown>, result: unknown) => unknown;
  readonly readVfsFile: (path: string) => Promise<string | undefined>;
  readonly listVfsDir: (dirPath: string) => Promise<string[]>;
  readonly existsVfsPath: (path: string) => Promise<boolean>;
  readonly writeTmpFile: (path: string, content: string) => Promise<void>;
  readonly markUntrusted: () => void;
  readonly markUntrustedTmpPath: (path: string) => void;
  readonly isPathUntrusted?: (path: string) => boolean;
  readonly maxApiCalls?: number;
  readonly maxWriteCalls?: number;
  readonly maxConcurrentApiCalls?: number;
  readonly timeoutMs?: number;
  readonly memoryLimitBytes?: number;
  /** Optional hook notified around every MCP call made from inside Code Mode (e.g. for pi-runner 428 handling). */
  readonly onApiCall?: (record: VfsApiCallRecord) => void;
  readonly onExecution?: (record: VfsCodeExecutionRecord) => void;
}

function clampInt(value: number | undefined, fallback: number, min: number, max: number): number {
  if (typeof value !== 'number' || !Number.isFinite(value)) return fallback;
  return Math.max(min, Math.min(max, Math.floor(value)));
}

function normalizeAbsolutePath(rawPath: string): string | null {
  if (typeof rawPath !== 'string' || !rawPath.trim()) return null;
  if (rawPath.includes('\0') || rawPath.includes('\\')) return null;
  const withSlash = rawPath.trim().startsWith('/') ? rawPath.trim() : `/${rawPath.trim()}`;
  const segs = withSlash.split('/');
  const out: string[] = [];
  for (const seg of segs) {
    if (!seg || seg === '.') continue;
    if (seg === '..') return null;
    out.push(seg);
  }
  return `/${out.join('/')}`;
}

function createSemaphore(limit: number): <T>(fn: () => Promise<T>) => Promise<T> {
  let active = 0;
  const queue: (() => void)[] = [];
  return async <T>(fn: () => Promise<T>): Promise<T> => {
    if (active >= limit) {
      await new Promise<void>(resolve => queue.push(resolve));
    }
    active++;
    try {
      return await fn();
    } finally {
      active--;
      const next = queue.shift();
      if (next) next();
    }
  };
}

function isPlainObject(val: unknown): val is Record<string, unknown> {
  return val !== null && typeof val === 'object' && !Array.isArray(val);
}

function isToolReadOnly(tool: McpTool): boolean {
  return (tool.annotations as { readOnlyHint?: boolean } | undefined)?.readOnlyHint === true;
}

function isToolMarkedUntrusted(tool: McpTool): boolean {
  const meta = tool._meta as Readonly<Record<string, unknown>> | undefined;
  return meta?.untrusted === true;
}

function isPayloadMarkedUntrusted(payload: unknown): boolean {
  return isPlainObject(payload) && payload.untrusted === true;
}

function toolModeOf(tool: McpTool): 'read' | 'ask' | 'write' {
  if (isToolReadOnly(tool)) return 'read';
  const meta = tool._meta as Readonly<Record<string, unknown>> | undefined;
  if (meta?.invocationPolicy === 'ask') return 'ask';
  return 'write';
}

export function formatDiagnostics(diagnostics: readonly VfsTypeCheckDiagnostic[]): string {
  return diagnostics.map(d => `${d.file}:${d.line}:${d.column} [${d.severity}] ${d.message}`).join('\n');
}

export interface VfsCodeRunner {
  readonly executorName: string;
  readonly compilerName: string;
  readonly secretWallSafe: boolean;
  check(request: Pick<VfsCodeRunRequest, 'path' | 'code'>): Promise<{
    readonly ok: boolean;
    readonly entryPath: string;
    readonly diagnostics: readonly VfsTypeCheckDiagnostic[];
  }>;
  run(request: VfsCodeRunRequest): Promise<VfsCodeRunResult>;
  close(): Promise<void>;
}

/**
 * Creates the VFS TypeScript Code Mode runner backed by a pluggable `VfsCodeExecutor`
 * and `VfsTsCompiler`.
 */
export function createVfsCodeRunner(options: VfsCodeRunnerOptions): VfsCodeRunner {
  const compiler = options.compiler ?? createPortableTsCompiler();
  const extras = options.extraTools ?? new Map<string, VfsExtraApiTool>();
  const maxApiCalls = clampInt(options.maxApiCalls, DEFAULT_CODE_MAX_API_CALLS, 1, 2_000);
  const maxWriteCalls = clampInt(options.maxWriteCalls, DEFAULT_CODE_MAX_WRITE_CALLS, 0, 1_000);
  const maxConcurrentApiCalls = clampInt(options.maxConcurrentApiCalls, DEFAULT_CODE_MAX_CONCURRENT_API_CALLS, 1, 32);
  const defaultTimeoutMs = clampInt(options.timeoutMs, DEFAULT_CODE_TIMEOUT_MS, MIN_CODE_TIMEOUT_MS, MAX_CODE_TIMEOUT_MS);
  const memoryLimitBytes = clampInt(
    options.memoryLimitBytes,
    DEFAULT_CODE_MEMORY_LIMIT_BYTES,
    4 * 1024 * 1024,
    512 * 1024 * 1024
  );

  const lookupTool = (name: string): { kind: 'mcp'; tool: McpTool } | { kind: 'extra'; extra: VfsExtraApiTool } | null => {
    const extra = extras.get(name);
    if (extra) return { kind: 'extra', extra };
    const mcp = options.toolsByName.get(name);
    if (mcp) return { kind: 'mcp', tool: mcp };
    return null;
  };

  const advertisedTools = [
    ...[...options.toolsByName.values()].map(t => ({
      name: t.name,
      ...(t.description ? { description: t.description } : {}),
      mode: toolModeOf(t),
    })),
    ...[...extras.values()]
      .filter(e => !options.toolsByName.has(e.tool.name))
      .map(e => ({
        name: e.tool.name,
        ...(e.tool.description ? { description: e.tool.description } : {}),
        mode: toolModeOf(e.tool),
      })),
  ];

  const resolveEntrySource = async (
    req: Pick<VfsCodeRunRequest, 'path' | 'code'>
  ): Promise<{ readonly ok: true; readonly entryPath: string; readonly source: string } | { readonly ok: false; readonly entryPath: string; readonly error: string }> => {
    if (typeof req.code === 'string' && req.code.length > 0) {
      const label = req.path ? (normalizeAbsolutePath(req.path) ?? '/tmp/<inline>.ts') : '/tmp/<inline>.ts';
      return { ok: true, entryPath: label, source: req.code };
    }
    if (!req.path || !req.path.trim()) {
      return { ok: false, entryPath: '/tmp/<inline>.ts', error: 'either path (under /tmp/ or /scripts/) or code is required' };
    }
    const normalized = normalizeAbsolutePath(req.path);
    if (!normalized || (!normalized.startsWith('/tmp/') && !normalized.startsWith('/scripts/'))) {
      return {
        ok: false,
        entryPath: req.path,
        error: `script path ${JSON.stringify(req.path)} must live under /tmp/ or /scripts/`,
      };
    }
    if (normalized.startsWith('/tmp/') && isSecretTmpPath(normalized)) {
      return {
        ok: false,
        entryPath: normalized,
        error: `refusing to execute secret-like path ${normalized}`,
      };
    }
    const content = await options.readVfsFile(normalized);
    if (content === undefined) {
      return { ok: false, entryPath: normalized, error: `script not found: ${normalized}` };
    }
    return { ok: true, entryPath: normalized, source: content };
  };

  const check: VfsCodeRunner['check'] = async req => {
    const resolved = await resolveEntrySource(req);
    if (!resolved.ok) {
      return {
        ok: false,
        entryPath: resolved.entryPath,
        diagnostics: [{ file: resolved.entryPath, line: 1, column: 1, severity: 'error', message: resolved.error }],
      };
    }
    const compiled = await compiler.compile({
      entryPath: resolved.entryPath,
      source: resolved.source,
      readVfsFile: options.readVfsFile,
      checkOnly: true,
    });
    return {
      ok: compiled.ok,
      entryPath: resolved.entryPath,
      diagnostics: compiled.diagnostics,
    };
  };

  const run: VfsCodeRunner['run'] = async req => {
    const startedAt = Date.now();
    const resolved = await resolveEntrySource(req);
    if (!resolved.ok) {
      const durationMs = Date.now() - startedAt;
      const rec: VfsCodeExecutionRecord = {
        entryPath: resolved.entryPath,
        executor: options.executor.name,
        checkOnly: Boolean(req.checkOnly),
        ok: false,
        exitCode: 1,
        durationMs,
        apiCallCount: 0,
        writeCallCount: 0,
        mutations: [],
        untrusted: false,
        error: resolved.error,
      };
      options.onExecution?.(rec);
      return {
        ok: false,
        exitCode: 1,
        entryPath: resolved.entryPath,
        stdout: '',
        stderr: `${resolved.error}\n`,
        diagnostics: [{ file: resolved.entryPath, line: 1, column: 1, severity: 'error', message: resolved.error }],
        apiCallCount: 0,
        writeCallCount: 0,
        mutations: [],
        durationMs,
        untrusted: false,
      };
    }

    let runUntrusted = false;
    const writtenTmpPaths = new Set<string>();
    const markRunUntrusted = (): void => {
      runUntrusted = true;
      options.markUntrusted();
      for (const p of writtenTmpPaths) {
        options.markUntrustedTmpPath(p);
      }
    };

    if (options.isPathUntrusted?.(resolved.entryPath)) {
      markRunUntrusted();
    }

    // Compile / typecheck + resolve relative VFS imports.
    const compiled = await compiler.compile({
      entryPath: resolved.entryPath,
      source: resolved.source,
      readVfsFile: async depPath => {
        const content = await options.readVfsFile(depPath);
        if (content !== undefined && options.isPathUntrusted?.(depPath)) {
          markRunUntrusted();
        }
        return content;
      },
      checkOnly: Boolean(req.checkOnly),
    });

    if (!compiled.ok || !compiled.jsCode) {
      const durationMs = Date.now() - startedAt;
      const errText = formatDiagnostics(compiled.diagnostics) || 'TypeScript compilation failed';
      options.onExecution?.({
        entryPath: resolved.entryPath,
        executor: options.executor.name,
        checkOnly: Boolean(req.checkOnly),
        ok: false,
        exitCode: 1,
        durationMs,
        apiCallCount: 0,
        writeCallCount: 0,
        mutations: [],
        untrusted: runUntrusted,
        error: errText,
      });
      return {
        ok: false,
        exitCode: 1,
        entryPath: resolved.entryPath,
        stdout: '',
        stderr: `${errText}\n`,
        diagnostics: compiled.diagnostics,
        apiCallCount: 0,
        writeCallCount: 0,
        mutations: [],
        durationMs,
        untrusted: runUntrusted,
      };
    }

    if (req.checkOnly) {
      const durationMs = Date.now() - startedAt;
      options.onExecution?.({
        entryPath: resolved.entryPath,
        executor: options.executor.name,
        checkOnly: true,
        ok: true,
        exitCode: 0,
        durationMs,
        apiCallCount: 0,
        writeCallCount: 0,
        mutations: [],
        untrusted: runUntrusted,
      });
      return {
        ok: true,
        exitCode: 0,
        entryPath: resolved.entryPath,
        stdout: `OK: ${resolved.entryPath} compiled cleanly (${compiler.name})\n`,
        stderr: '',
        diagnostics: compiled.diagnostics,
        apiCallCount: 0,
        writeCallCount: 0,
        mutations: [],
        durationMs,
        untrusted: runUntrusted,
      };
    }

    const effectiveTimeoutMs = clampInt(
      req.timeoutMs !== undefined ? Math.min(req.timeoutMs, defaultTimeoutMs) : defaultTimeoutMs,
      defaultTimeoutMs,
      MIN_CODE_TIMEOUT_MS,
      defaultTimeoutMs
    );

    const execAbort = new AbortController();
    const onExternalAbort = (): void => {
      execAbort.abort(req.signal?.reason ?? new Error('aborted'));
    };
    if (req.signal?.aborted) {
      execAbort.abort(req.signal.reason ?? new Error('aborted'));
    } else {
      req.signal?.addEventListener('abort', onExternalAbort, { once: true });
    }

    const withSemaphore = createSemaphore(maxConcurrentApiCalls);
    let apiCallCount = 0;
    let writeCallCount = 0;
    const mutations: VfsCodeMutationRecord[] = [];
    let pendingConfirmation: VfsCodeConfirmationRequired | undefined;

    const bridge: VfsCodeHostBridge = {
      tools: advertisedTools,
      callApi: async (handle, rawArgs, callSignal) => {
        if (pendingConfirmation || execAbort.signal.aborted || callSignal.aborted) {
          throw new Error(pendingConfirmation ? 'Execution halted: HTTP 428 confirmation required' : 'Execution aborted');
        }
        const found = lookupTool(handle);
        if (!found) {
          throw new Error(`Unknown or unauthorized operation "${handle}"`);
        }
        const tool = found.kind === 'mcp' ? found.tool : found.extra.tool;
        const readOnly = isToolReadOnly(tool);
        if (apiCallCount >= maxApiCalls) {
          throw new Error(`API call budget exceeded (maxApiCalls=${maxApiCalls})`);
        }
        if (!readOnly && writeCallCount >= maxWriteCalls) {
          throw new Error(`Write call budget exceeded (maxWriteCalls=${maxWriteCalls})`);
        }
        apiCallCount++;
        if (!readOnly) writeCallCount++;

        const argObj: Record<string, unknown> =
          rawArgs === undefined || rawArgs === null
            ? {}
            : isPlainObject(rawArgs)
              ? { ...rawArgs }
              : (() => {
                  throw new Error(`api.${handle} expects an object argument (got ${Array.isArray(rawArgs) ? 'array' : typeof rawArgs})`);
                })();

        return withSemaphore(async () => {
          if (pendingConfirmation || execAbort.signal.aborted || callSignal.aborted) {
            throw new Error(pendingConfirmation ? 'Execution halted: HTTP 428 confirmation required' : 'Execution aborted');
          }
          const callStart = Date.now();
          const toolUntrusted = isToolMarkedUntrusted(tool);
          if (toolUntrusted) markRunUntrusted();

          try {
            if (found.kind === 'extra') {
              try {
                const res = await found.extra.call(argObj);
                const durationMs = Date.now() - callStart;
                const untrusted = toolUntrusted || isPayloadMarkedUntrusted(res);
                if (untrusted) markRunUntrusted();
                options.onApiCall?.({
                  tool: handle,
                  args: argObj,
                  durationMs,
                  ok: true,
                  status: 200,
                  ...(untrusted ? { untrusted: true } : {}),
                });
                if (!readOnly) {
                  mutations.push({ tool: handle, args: argObj, ok: true, status: 200, durationMs });
                }
                return res;
              } catch (extraErr) {
                if (extraErr instanceof VfsExtraToolProblemError) {
                  const p = extraErr.problem;
                  const durationMs = Date.now() - callStart;
                  const untrusted = toolUntrusted || isPayloadMarkedUntrusted(p);
                  if (untrusted) markRunUntrusted();
                  options.onApiCall?.({
                    tool: handle,
                    args: argObj,
                    durationMs,
                    ok: false,
                    status: p.status,
                    error: p.detail || p.title,
                    ...(untrusted ? { untrusted: true } : {}),
                  });
                  if (p.status === 428) {
                    if (!pendingConfirmation) {
                      pendingConfirmation = { tool: handle, args: argObj, problem: p };
                    }
                    execAbort.abort(new Error(`HTTP 428 confirmation required for ${handle}`));
                    throw new Error(`HTTP 428 confirmation required for ${handle}: ${p.detail || p.title}`);
                  }
                  if (!readOnly) {
                    mutations.push({
                      tool: handle,
                      args: argObj,
                      ok: false,
                      status: p.status,
                      durationMs,
                      error: p.detail || p.title,
                    });
                  }
                  throw new Error(`HTTP ${p.status} ${p.title}${p.detail ? ` — ${p.detail}` : ''}`);
                }
                throw extraErr;
              }
            }

            const normalized = options.normalizeArgs ? options.normalizeArgs(handle, argObj) : argObj;
            const outcome = await options.toolSet.call(handle, normalized);
            const durationMs = Date.now() - callStart;

            if ('problem' in outcome) {
              const p = outcome.problem as Record<string, unknown> & { status: number; title: string; detail?: string };
              const untrusted = isPayloadMarkedUntrusted(p);
              if (untrusted) markRunUntrusted();
              options.onApiCall?.({
                tool: handle,
                args: normalized,
                durationMs,
                ok: false,
                status: p.status,
                error: p.detail || p.title,
                ...(untrusted ? { untrusted: true } : {}),
              });

              if (p.status === 428) {
                // Uncatchable abort: record confirmation payload and immediately terminate the VM.
                if (!pendingConfirmation) {
                  pendingConfirmation = { tool: handle, args: normalized, problem: p };
                }
                execAbort.abort(new Error(`HTTP 428 confirmation required for ${handle}`));
                throw new Error(`HTTP 428 confirmation required for ${handle}: ${p.detail || p.title}`);
              }

              if (!readOnly) {
                mutations.push({
                  tool: handle,
                  args: normalized,
                  ok: false,
                  status: p.status,
                  durationMs,
                  error: p.detail || p.title,
                });
              }
              throw new Error(`HTTP ${p.status} ${p.title}${p.detail ? ` — ${p.detail}` : ''}`);
            }

            const rawResult = 'result' in outcome ? outcome.result : { content: outcome.content };
            const payload =
              'result' in outcome
                ? options.enrichResult
                  ? options.enrichResult(handle, normalized, outcome.result)
                  : outcome.result
                : rawResult;

            const untrusted = toolUntrusted || isPayloadMarkedUntrusted(rawResult) || isPayloadMarkedUntrusted(payload);
            if (untrusted) markRunUntrusted();
            options.onApiCall?.({
              tool: handle,
              args: normalized,
              durationMs,
              ok: true,
              status: 200,
              ...(untrusted ? { untrusted: true } : {}),
            });
            if (!readOnly) {
              mutations.push({ tool: handle, args: normalized, ok: true, status: 200, durationMs });
            }
            return payload;
          } catch (err) {
            if (!pendingConfirmation && !readOnly) {
              const msg = err instanceof Error ? err.message : String(err);
              const alreadyRecorded = mutations.some(m => m.tool === handle && m.error === msg);
              if (!alreadyRecorded) {
                mutations.push({
                  tool: handle,
                  args: argObj,
                  ok: false,
                  durationMs: Date.now() - callStart,
                  error: msg,
                });
              }
            }
            throw err;
          }
        });
      },
      vfs: {
        readText: async rawPath => {
          const norm = normalizeAbsolutePath(rawPath);
          if (!norm) throw new Error(`Invalid VFS path: ${JSON.stringify(rawPath)}`);
          if (norm.startsWith('/tmp/') && isSecretTmpPath(norm)) {
            throw new Error(`EACCES: reading secret-like path "${norm}" is refused`);
          }
          const content = await options.readVfsFile(norm);
          if (content === undefined) {
            throw new Error(`ENOENT: no such file '${norm}'`);
          }
          if (options.isPathUntrusted?.(norm)) {
            markRunUntrusted();
          }
          return content;
        },
        readJson: async rawPath => {
          const text = await bridge.vfs.readText(rawPath);
          return JSON.parse(text);
        },
        readJsonl: async rawPath => {
          const text = await bridge.vfs.readText(rawPath);
          return text
            .split(/\r?\n/u)
            .map(line => line.trim())
            .filter(Boolean)
            .map(line => JSON.parse(line));
        },
        writeText: async (rawPath, content) => {
          const norm = normalizeAbsolutePath(rawPath);
          if (!norm || !norm.startsWith('/tmp/') || norm === '/tmp/') {
            throw new Error(`EROFS: scripts may only write files under /tmp/ (got ${JSON.stringify(rawPath)})`);
          }
          if (isSecretTmpPath(norm)) {
            throw new Error(`EACCES: writing secret-like path "${norm}" is refused`);
          }
          const text = typeof content === 'string' ? content : String(content);
          if (byteLengthUtf8(text) > MAX_SCRIPT_WRITE_BYTES) {
            throw new Error(`EFBIG: file "${norm}" exceeds max script write size (${MAX_SCRIPT_WRITE_BYTES} bytes)`);
          }
          await options.writeTmpFile(norm, text);
          writtenTmpPaths.add(norm);
          if (runUntrusted) {
            options.markUntrustedTmpPath(norm);
          }
        },
        list: async rawDir => {
          const norm = normalizeAbsolutePath(rawDir) ?? '/';
          return options.listVfsDir(norm);
        },
        exists: async rawPath => {
          const norm = normalizeAbsolutePath(rawPath);
          if (!norm) return false;
          if (norm.startsWith('/tmp/') && isSecretTmpPath(norm)) return false;
          return options.existsVfsPath(norm);
        },
      },
      sleep: async (rawMs, callSignal) => {
        const ms = typeof rawMs === 'number' && Number.isFinite(rawMs) ? Math.max(0, Math.min(15_000, Math.floor(rawMs))) : 0;
        if (ms <= 0) return;
        if (execAbort.signal.aborted || callSignal?.aborted) {
          throw new Error('Execution aborted');
        }
        await new Promise<void>((resolve, reject) => {
          const onAbort = (): void => {
            clearTimeout(timer);
            reject(new Error('Execution aborted'));
          };
          const timer = setTimeout(() => {
            execAbort.signal.removeEventListener('abort', onAbort);
            callSignal?.removeEventListener('abort', onAbort);
            resolve();
          }, ms);
          execAbort.signal.addEventListener('abort', onAbort, { once: true });
          callSignal?.addEventListener('abort', onAbort, { once: true });
        });
      },
    };

    try {
      const execResult = await options.executor.execute({
        jsCode: compiled.jsCode,
        tsSource: resolved.source,
        entryPath: resolved.entryPath,
        args: req.args ?? [],
        stdin: req.stdin ?? '',
        timeoutMs: effectiveTimeoutMs,
        memoryLimitBytes,
        signal: execAbort.signal,
        bridge,
      });

      const durationMs = Date.now() - startedAt;

      // Check uncatchable HTTP 428 first — even if the script tried to catch the rejection.
      if (pendingConfirmation) {
        const problemJson = JSON.stringify(pendingConfirmation.problem);
        const detail =
          typeof pendingConfirmation.problem.detail === 'string'
            ? pendingConfirmation.problem.detail
            : typeof pendingConfirmation.problem.title === 'string'
              ? pendingConfirmation.problem.title
              : 'confirmation required';
        const stdout = execResult.stdout
          ? `${execResult.stdout}${execResult.stdout.endsWith('\n') ? '' : '\n'}${problemJson}\n`
          : `${problemJson}\n`;
        const stderr = `${execResult.stderr}${execResult.stderr && !execResult.stderr.endsWith('\n') ? '\n' : ''}run_ts ${pendingConfirmation.tool}: confirmation required (HTTP 428): ${detail}\n`;
        options.onExecution?.({
          entryPath: resolved.entryPath,
          executor: options.executor.name,
          checkOnly: false,
          ok: false,
          exitCode: 2,
          durationMs,
          apiCallCount,
          writeCallCount,
          mutations: [...mutations],
          untrusted: runUntrusted,
          confirmationRequired: pendingConfirmation,
          error: detail,
        });
        return {
          ok: false,
          exitCode: 2,
          entryPath: resolved.entryPath,
          stdout,
          stderr,
          diagnostics: compiled.diagnostics,
          apiCallCount,
          writeCallCount,
          mutations: [...mutations],
          confirmationRequired: pendingConfirmation,
          durationMs,
          untrusted: runUntrusted,
        };
      }

      if (!execResult.ok) {
        const isTimeout = execResult.error?.kind === 'timeout';
        const exitCode = isTimeout ? 124 : 1;
        const errMsg = execResult.error
          ? `${execResult.error.name ? `${execResult.error.name}: ` : ''}${execResult.error.message}${execResult.error.stack ? `\n${execResult.error.stack}` : ''}`
          : 'Script execution failed';
        const stderr = execResult.stderr
          ? `${execResult.stderr}${execResult.stderr.endsWith('\n') ? '' : '\n'}${errMsg}\n`
          : `${errMsg}\n`;
        options.onExecution?.({
          entryPath: resolved.entryPath,
          executor: options.executor.name,
          checkOnly: false,
          ok: false,
          exitCode,
          durationMs,
          apiCallCount,
          writeCallCount,
          mutations: [...mutations],
          untrusted: runUntrusted,
          error: execResult.error?.message ?? 'Script execution failed',
        });
        return {
          ok: false,
          exitCode,
          entryPath: resolved.entryPath,
          stdout: execResult.stdout,
          stderr,
          diagnostics: compiled.diagnostics,
          apiCallCount,
          writeCallCount,
          mutations: [...mutations],
          durationMs,
          untrusted: runUntrusted,
        };
      }

      options.onExecution?.({
        entryPath: resolved.entryPath,
        executor: options.executor.name,
        checkOnly: false,
        ok: true,
        exitCode: 0,
        durationMs,
        apiCallCount,
        writeCallCount,
        mutations: [...mutations],
        untrusted: runUntrusted,
      });

      return {
        ok: true,
        exitCode: 0,
        entryPath: resolved.entryPath,
        stdout: execResult.stdout,
        stderr: execResult.stderr,
        ...(execResult.returnValue !== undefined ? { returnValue: execResult.returnValue } : {}),
        diagnostics: compiled.diagnostics,
        apiCallCount,
        writeCallCount,
        mutations: [...mutations],
        durationMs,
        untrusted: runUntrusted,
      };
    } finally {
      req.signal?.removeEventListener('abort', onExternalAbort);
    }
  };

  return {
    executorName: options.executor.name,
    compilerName: compiler.name,
    secretWallSafe: options.executor.secretWallSafe,
    check,
    run,
    close: async () => {
      await options.executor.close?.();
    },
  };
}
