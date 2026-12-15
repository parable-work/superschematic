// QuickJS-WASM `VfsCodeExecutor` adapters backed by `@earendil-works/pi-codemode`.
//
// - `createQuickJsCodeExecutor`: runs scripts in a Node/Bun worker-thread QuickJS-WASM VM
//   with zero ambient authority (`secretWallSafe: true`).
// - `createPortableQuickJsCodeExecutor`: wraps `RemoteCodemodeSandbox` or `InlineCodemodeSandbox`
//   from `@earendil-works/pi-codemode/portable` (Cloudflare Workers / Durable Objects / browsers).
import type {
  CodemodeResult,
  CodemodeSandboxBase,
  CodemodeSandboxOptions,
  CodemodeTool,
} from '@earendil-works/pi-codemode';
import type {
  CodemodeRemote,
  CodemodeWasmModule,
} from '@earendil-works/pi-codemode/portable';
import type {
  VfsCodeExecuteRequest,
  VfsCodeExecutor,
  VfsCodeExecutorResult,
  VfsCodeHostBridge,
} from '../vfs/code-runner.js';

export interface QuickJsCodeExecutorOptions {
  /** Optional compiled `quickjs-wasi/quickjs.wasm` module (for bundled Node/Bun hosts). */
  readonly wasm?: CodemodeWasmModule | Promise<CodemodeWasmModule>;
  /** Optional worker entrypoint URL/specifier (for bundled Node/Bun hosts). */
  readonly workerUrl?: string | URL;
  /** Optional worker admission limiter forwarded to `CodemodeSandbox`. */
  readonly acquireWorker?: CodemodeSandboxOptions['acquireWorker'];
  /** Optional worker lifecycle callback forwarded to `CodemodeSandbox`. */
  readonly onWorkerStarted?: CodemodeSandboxOptions['onWorkerStarted'];
}

export interface PortableQuickJsCodeExecutorOptions {
  /** Remote sandbox Worker / Durable Object binding or factory (recommended on Cloudflare Workers). */
  readonly remote?: CodemodeRemote | (() => CodemodeRemote);
  /** Pre-compiled QuickJS WASM module for `InlineCodemodeSandbox` when `remote` is not provided. */
  readonly wasm?: CodemodeWasmModule | Promise<CodemodeWasmModule>;
  /** Optional interrupt budget for `InlineCodemodeSandbox`. */
  readonly interruptBudget?: number;
}

function buildBridgeToolsAndGlobals(bridge: VfsCodeHostBridge): {
  readonly tools: CodemodeTool[];
  readonly globals: CodemodeTool[];
} {
  const tools: CodemodeTool[] = bridge.tools.map(t => ({
    name: t.name,
    ...(t.description ? { description: t.description } : {}),
    execute: (args, ctx) => bridge.callApi(t.name, args, ctx.signal),
  }));

  const globals: CodemodeTool[] = [
    {
      name: 'vfs.readText',
      execute: raw => bridge.vfs.readText(typeof raw === 'string' ? raw : String(raw ?? '')),
    },
    {
      name: 'vfs.readJson',
      execute: raw => bridge.vfs.readJson(typeof raw === 'string' ? raw : String(raw ?? '')),
    },
    {
      name: 'vfs.readJsonl',
      execute: raw => bridge.vfs.readJsonl(typeof raw === 'string' ? raw : String(raw ?? '')),
    },
    {
      name: 'vfs.writeText',
      spread: true,
      execute: raw => {
        const arr = Array.isArray(raw) ? raw : [];
        return bridge.vfs.writeText(String(arr[0] ?? ''), String(arr[1] ?? ''));
      },
    },
    {
      name: 'vfs.list',
      execute: raw => bridge.vfs.list(typeof raw === 'string' ? raw : String(raw ?? '/')),
    },
    {
      name: 'vfs.exists',
      execute: raw => bridge.vfs.exists(typeof raw === 'string' ? raw : String(raw ?? '')),
    },
    {
      name: 'sleep',
      execute: (raw, ctx) => bridge.sleep(typeof raw === 'number' ? raw : Number(raw ?? 0), ctx.signal),
    },
  ];

  return { tools, globals };
}

function safeJsonLiteral(value: unknown): string {
  return JSON.stringify(value).replace(/\u2028/gu, '\\u2028').replace(/\u2029/gu, '\\u2029');
}

function wrapCodeWithPrelude(request: VfsCodeExecuteRequest): string {
  // Single-line prelude keeps relative line offsets trivial and avoids store size limits on large stdin.
  const prelude = `const api = tools; const args = Object.freeze(${safeJsonLiteral([...request.args])}); const stdin = ${safeJsonLiteral(request.stdin)};`;
  return `${prelude}\n${request.jsCode}`;
}

function mapCodemodeResult(res: CodemodeResult): VfsCodeExecutorResult {
  const stdoutLines: string[] = [];
  for (const item of res.output) {
    if (item.type === 'text') {
      stdoutLines.push(item.text);
    }
  }
  const stdout = stdoutLines.length > 0 ? `${stdoutLines.join('\n')}\n` : '';
  if (res.ok) {
    return {
      ok: true,
      stdout,
      stderr: '',
      ...(res.value !== undefined ? { returnValue: res.value } : {}),
    };
  }
  return {
    ok: false,
    stdout,
    stderr: '',
    error: {
      kind: res.error.kind,
      ...(res.error.name ? { name: res.error.name } : {}),
      message: res.error.message,
      ...(res.error.stack ? { stack: res.error.stack } : {}),
    },
  };
}

/**
 * Creates a QuickJS-WASM `VfsCodeExecutor` running in an isolated Node/Bun worker thread
 * via `@earendil-works/pi-codemode`. Safe across all capability profiles (`secretWallSafe: true`).
 */
export function createQuickJsCodeExecutor(options: QuickJsCodeExecutorOptions = {}): VfsCodeExecutor {
  const activeSandboxes = new Set<CodemodeSandboxBase>();

  return {
    name: 'quickjs-wasm',
    secretWallSafe: true,
    nativeTypeScript: false,
    async execute(request: VfsCodeExecuteRequest): Promise<VfsCodeExecutorResult> {
      const { CodemodeSandbox } = await import('@earendil-works/pi-codemode');
      const { tools, globals } = buildBridgeToolsAndGlobals(request.bridge);
      const sandbox = new CodemodeSandbox({
        tools,
        globals,
        timeoutMs: request.timeoutMs,
        memoryLimitBytes: request.memoryLimitBytes,
        ...(options.wasm !== undefined ? { wasm: options.wasm } : {}),
        ...(options.workerUrl !== undefined ? { workerUrl: options.workerUrl } : {}),
        ...(options.acquireWorker ? { acquireWorker: options.acquireWorker } : {}),
        ...(options.onWorkerStarted ? { onWorkerStarted: options.onWorkerStarted } : {}),
      });
      activeSandboxes.add(sandbox);
      try {
        const res = await sandbox.execute(wrapCodeWithPrelude(request), {
          timeoutMs: request.timeoutMs,
          signal: request.signal,
        });
        return mapCodemodeResult(res);
      } finally {
        activeSandboxes.delete(sandbox);
        await sandbox.close().catch(() => undefined);
      }
    },
    async close(): Promise<void> {
      await Promise.all([...activeSandboxes].map(sb => sb.close().catch(() => undefined)));
      activeSandboxes.clear();
    },
  };
}

/**
 * Creates a Workers-portable QuickJS-WASM `VfsCodeExecutor` via `@earendil-works/pi-codemode/portable`
 * (`RemoteCodemodeSandbox` when `remote` is provided, or `InlineCodemodeSandbox` with `wasm`).
 */
export function createPortableQuickJsCodeExecutor(options: PortableQuickJsCodeExecutorOptions): VfsCodeExecutor {
  if (!options.remote && !options.wasm) {
    throw new Error('createPortableQuickJsCodeExecutor requires either `remote` or `wasm`');
  }
  const activeSandboxes = new Set<CodemodeSandboxBase>();

  return {
    name: options.remote ? 'quickjs-wasm-remote' : 'quickjs-wasm-inline',
    secretWallSafe: true,
    nativeTypeScript: false,
    async execute(request: VfsCodeExecuteRequest): Promise<VfsCodeExecutorResult> {
      const mod = await import('@earendil-works/pi-codemode/portable');
      const { tools, globals } = buildBridgeToolsAndGlobals(request.bridge);
      const sandbox: CodemodeSandboxBase = options.remote
        ? new mod.RemoteCodemodeSandbox({
            remote: typeof options.remote === 'function' ? options.remote : () => options.remote as CodemodeRemote,
            tools,
            globals,
            timeoutMs: request.timeoutMs,
            memoryLimitBytes: request.memoryLimitBytes,
          })
        : new mod.InlineCodemodeSandbox({
            wasm: options.wasm!,
            tools,
            globals,
            timeoutMs: request.timeoutMs,
            memoryLimitBytes: request.memoryLimitBytes,
            ...(options.interruptBudget !== undefined ? { interruptBudget: options.interruptBudget } : {}),
          });
      activeSandboxes.add(sandbox);
      try {
        const res = await sandbox.execute(wrapCodeWithPrelude(request), {
          timeoutMs: request.timeoutMs,
          signal: request.signal,
        });
        return mapCodemodeResult(res);
      } finally {
        activeSandboxes.delete(sandbox);
        await sandbox.close().catch(() => undefined);
      }
    },
    async close(): Promise<void> {
      await Promise.all([...activeSandboxes].map(sb => sb.close().catch(() => undefined)));
      activeSandboxes.clear();
    },
  };
}
