// Isolated Node.js script execution sandbox for analytical & coding profiles.
//
// Enforces Node's native `--permission` model, strict `bash_secret_wall` profile
// and raw-credential refusals, full environment scrubbing, default-deny outbound
// network egress preload, `--max-old-space-size`, wall-clock timeout with
// process-group SIGKILL containment, and bounded stdout/stderr capture via
// `readCapped`.
//
// IMPORTANT: Uses `node:*` built-ins; NEVER import this module at runtime from
// Cloudflare Workers bundles (`src/vfs/*`, `src/agents.ts`, `src/providers/index.ts`,
// `src/providers/sandbox-tools.ts`, `src/d1.ts`). Import via `./node-script` export
// or dynamic `await import('./node-script.js')` from Node/Bun sandbox runners.
import { spawn } from 'node:child_process';
import { constants as fsConstants } from 'node:fs';
import { access, chmod, lstat, mkdir, mkdtemp, readdir, readFile, realpath, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { delimiter, dirname, join, resolve, sep } from 'node:path';
import { Readable } from 'node:stream';
import type { CapabilityProfile } from './sandbox.js';
import { readCapped } from '../read-capped.js';
import type { VfsCodeExecuteRequest, VfsCodeExecutor, VfsCodeExecutorResult } from '../vfs/code-runner.js';
import type { VfsVirtualCommand, VfsVirtualCommandResult } from '../vfs/commands.js';
import { byteLengthUtf8, isSecretTmpPath } from '../vfs/spill.js';
import type { SandboxToolPack } from './sandbox-tools.js';

export const NODE_SCRIPT_ALLOWED_PROFILES = ['readonly', 'coding'] as const;
export type NodeScriptAllowedProfile = (typeof NODE_SCRIPT_ALLOWED_PROFILES)[number];

const DEFAULT_TIMEOUT_MS = 8_000;
const MIN_TIMEOUT_MS = 250;
const MAX_TIMEOUT_MS = 30_000;

const DEFAULT_MAX_MEMORY_MB = 128;
const MIN_MAX_MEMORY_MB = 16;
const MAX_MAX_MEMORY_MB = 512;

const DEFAULT_MAX_OUTPUT_BYTES = 256 * 1024;
const MIN_MAX_OUTPUT_BYTES = 1_024;
const MAX_MAX_OUTPUT_BYTES = 2 * 1024 * 1024;

const MAX_MATERIALIZE_FILE_BYTES = 2 * 1024 * 1024;
const MAX_MATERIALIZE_TOTAL_BYTES = 8 * 1024 * 1024;
const MAX_SYNC_BACK_FILE_BYTES = 256 * 1024;
const MAX_SYNC_BACK_TOTAL_BYTES = 1024 * 1024;

/** Returns true only for `'readonly'` and `'coding'` capability profiles. */
export function isNodeScriptProfileAllowed(profile: string | undefined | null): profile is NodeScriptAllowedProfile {
  if (typeof profile !== 'string') return false;
  const normalized = profile.trim().toLowerCase();
  return normalized === 'readonly' || normalized === 'coding';
}

export interface RunIsolatedNodeScriptOptions {
  readonly capabilityProfile: CapabilityProfile | string | undefined;
  /** Inline JavaScript or TypeScript source code to execute. */
  readonly code?: string;
  /** Script path under `/tmp/` (e.g. `/tmp/analyze.mjs` or `analyze.mjs`), resolved from `tmpFiles`. */
  readonly scriptPath?: string;
  /** CLI arguments forwarded to the script as `process.argv.slice(2)`. */
  readonly args?: readonly string[];
  /** Optional UTF-8 stdin piped to the script before EOF. */
  readonly stdin?: string;
  /** Virtual `/tmp/` files materialized into the ephemeral sandbox `tmp/` dir before execution. */
  readonly tmpFiles?: Readonly<Record<string, string>>;
  /** Read-only virtual `/data/` snapshot files materialized into a read-only `data/` dir (`VFS_DATA_DIR`). */
  readonly dataSnapshots?: Readonly<Record<string, string>>;
  /** Wall-clock timeout in ms (default `8_000`, clamped `250..30_000`). */
  readonly timeoutMs?: number;
  /** V8 heap cap passed to `--max-old-space-size` in MiB (default `128`, clamped `16..512`). */
  readonly maxMemoryMb?: number;
  /** Maximum bytes captured from stdout and stderr each (default `256 KiB`, clamped `1 KiB..2 MiB`). */
  readonly maxOutputBytes?: number;
  /** Whether the script may write inside its ephemeral `tmp/` dir (default `true`). */
  readonly allowTmpWrite?: boolean;
  /** Whether outbound network APIs remain unblocked in the preload guard (default `false`). */
  readonly allowNetwork?: boolean;
  /** When `true`, refuses execution immediately with `bash_secret_wall`. */
  readonly hasRawCredentials?: boolean;
  /** Node binary to spawn (default `'node'`, never `process.execPath` which may be `bun`). */
  readonly nodeBinary?: string;
  /** Optional abort signal to terminate the sandboxed process group early. */
  readonly signal?: AbortSignal;
}

export interface IsolatedNodeScriptResult {
  readonly exitCode: number;
  readonly stdout: string;
  readonly stderr: string;
  readonly timedOut: boolean;
  readonly outputCapped: boolean;
  readonly durationMs: number;
  readonly refused?: {
    readonly code: 'bash_secret_wall' | 'profile_not_allowed';
    readonly reason: string;
  };
  /** Small newly written or modified non-secret files under `tmp/` synced back after execution. */
  readonly writtenTmpFiles?: Readonly<Record<string, string>>;
}

export interface NodeScriptVfsCommandOptions {
  readonly capabilityProfile: CapabilityProfile | string | undefined;
  readonly name?: string;
  readonly timeoutMs?: number;
  readonly maxMemoryMb?: number;
  readonly maxOutputBytes?: number;
  readonly maxInlineChars?: number;
  readonly allowTmpWrite?: boolean;
  readonly allowNetwork?: boolean;
  readonly hasRawCredentials?: boolean;
  readonly nodeBinary?: string;
  readonly readTmpFiles?: () => Promise<Readonly<Record<string, string>>>;
  readonly writeTmpFiles?: (files: Readonly<Record<string, string>>) => Promise<void>;
  readonly readDataSnapshots?: () => Promise<Readonly<Record<string, string>>>;
}

export interface NodeScriptSandboxToolOptions {
  readonly capabilityProfile: CapabilityProfile | string | undefined;
  readonly toolName?: string;
  readonly timeoutMs?: number;
  readonly maxMemoryMb?: number;
  readonly maxOutputBytes?: number;
  readonly allowTmpWrite?: boolean;
  readonly allowNetwork?: boolean;
  readonly hasRawCredentials?: boolean;
  readonly nodeBinary?: string;
  readonly readTmpFiles?: () => Promise<Readonly<Record<string, string>>>;
  readonly writeTmpFiles?: (files: Readonly<Record<string, string>>) => Promise<void>;
  readonly readDataSnapshots?: () => Promise<Readonly<Record<string, string>>>;
}

function clampInt(value: number | undefined, fallback: number, min: number, max: number): number {
  if (typeof value !== 'number' || !Number.isFinite(value)) return fallback;
  return Math.max(min, Math.min(max, Math.floor(value)));
}

function normalizeSandboxRelPath(rawPath: string, prefix: '/tmp/' | '/data/', label: string): string {
  if (typeof rawPath !== 'string' || rawPath.trim().length === 0) {
    throw new Error(`Invalid ${label} path: path must be a non-empty string`);
  }
  if (rawPath.includes('\0') || rawPath.includes('\\')) {
    throw new Error(`Invalid ${label} path ${JSON.stringify(rawPath)}: illegal characters`);
  }
  let stripped = rawPath.trim();
  if (stripped.startsWith(prefix)) {
    stripped = stripped.slice(prefix.length);
  } else if (stripped.startsWith('./')) {
    stripped = stripped.slice(2);
  } else if (stripped.startsWith('/')) {
    // Reject absolute paths outside the expected mount prefix (e.g. `/etc/passwd` when prefix is `/tmp/`).
    throw new Error(`Invalid ${label} path ${JSON.stringify(rawPath)}: path must be relative or under ${prefix}`);
  }
  const segments = stripped.split('/');
  const clean: string[] = [];
  for (const seg of segments) {
    if (seg === '') continue;
    if (seg === '..' || seg === '.') {
      throw new Error(`Invalid ${label} path ${JSON.stringify(rawPath)}: path traversal is not allowed`);
    }
    clean.push(seg);
  }
  if (clean.length === 0) {
    throw new Error(`Invalid ${label} path ${JSON.stringify(rawPath)}: missing filename`);
  }
  return clean.join('/');
}

function assertInsideRoot(rootDir: string, relPosixPath: string, label: string): string {
  const full = resolve(rootDir, ...relPosixPath.split('/'));
  if (full !== rootDir && !full.startsWith(`${rootDir}${sep}`)) {
    throw new Error(`Invalid ${label} path ${JSON.stringify(relPosixPath)}: escapes sandbox directory`);
  }
  return full;
}

function buildNetworkGuardSource(): string {
  return `'use strict';
const makeNetError = () => {
  const err = new Error('EACCES: network egress is disabled in isolated node script sandbox');
  err.code = 'EACCES';
  return err;
};
const blockSync = () => { throw makeNetError(); };
const blockAsync = () => Promise.reject(makeNetError());

const lockGlobal = (name, value) => {
  try {
    Object.defineProperty(globalThis, name, {
      value,
      writable: false,
      configurable: false,
      enumerable: true,
    });
  } catch {
    try { globalThis[name] = value; } catch {}
  }
};

lockGlobal('fetch', blockAsync);
lockGlobal('WebSocket', function WebSocket() { throw makeNetError(); });
lockGlobal('EventSource', function EventSource() { throw makeNetError(); });

const patchMethod = (target, prop, fn) => {
  if (!target || !(prop in target)) return;
  try {
    Object.defineProperty(target, prop, {
      value: fn,
      writable: false,
      configurable: false,
    });
  } catch {
    try { target[prop] = fn; } catch {}
  }
};

const net = require('node:net');
patchMethod(net, 'connect', blockSync);
patchMethod(net, 'createConnection', blockSync);
if (net.Socket && net.Socket.prototype) {
  patchMethod(net.Socket.prototype, 'connect', blockSync);
}

const http = require('node:http');
patchMethod(http, 'request', blockSync);
patchMethod(http, 'get', blockSync);

const https = require('node:https');
patchMethod(https, 'request', blockSync);
patchMethod(https, 'get', blockSync);

try {
  const http2 = require('node:http2');
  patchMethod(http2, 'connect', blockSync);
} catch {}

const tls = require('node:tls');
patchMethod(tls, 'connect', blockSync);
if (tls.TLSSocket && tls.TLSSocket.prototype) {
  patchMethod(tls.TLSSocket.prototype, 'connect', blockSync);
}

const dgram = require('node:dgram');
patchMethod(dgram, 'createSocket', blockSync);

const dns = require('node:dns');
for (const method of [
  'lookup', 'lookupService', 'resolve', 'resolve4', 'resolve6', 'resolveAny',
  'resolveCname', 'resolveCaa', 'resolveMx', 'resolveNaptr', 'resolveNs',
  'resolvePtr', 'resolveSoa', 'resolveSrv', 'resolveTxt', 'reverse',
]) {
  patchMethod(dns, method, blockSync);
}
if (dns.promises) {
  for (const key of Object.keys(dns.promises)) {
    if (typeof dns.promises[key] === 'function') {
      patchMethod(dns.promises, key, blockAsync);
    }
  }
}
if (dns.Resolver && dns.Resolver.prototype) {
  for (const key of Object.getOwnPropertyNames(dns.Resolver.prototype)) {
    if (key !== 'constructor' && typeof dns.Resolver.prototype[key] === 'function') {
      patchMethod(dns.Resolver.prototype, key, blockSync);
    }
  }
}

const moduleMod = require('node:module');
if (typeof moduleMod.syncBuiltinESMExports === 'function') {
  moduleMod.syncBuiltinESMExports();
}
`;
}

async function resolveExecutablePath(binary: string): Promise<string> {
  if (binary.includes('/') || binary.includes('\\')) return binary;
  const pathEnv = process.env.PATH ?? '';
  for (const dir of pathEnv.split(delimiter).filter(Boolean)) {
    const candidate = join(dir, binary);
    try {
      await access(candidate, fsConstants.X_OK);
      return candidate;
    } catch {
      // Continue scanning parent PATH.
    }
  }
  return binary;
}

async function restoreWritableTree(dirPath: string): Promise<void> {
  try {
    await chmod(dirPath, 0o700);
  } catch {
    return;
  }
  let entries;
  try {
    entries = await readdir(dirPath, { withFileTypes: true });
  } catch {
    return;
  }
  for (const entry of entries) {
    const full = join(dirPath, entry.name);
    if (entry.isSymbolicLink()) continue;
    if (entry.isDirectory()) {
      await restoreWritableTree(full);
    } else {
      await chmod(full, 0o600).catch(() => undefined);
    }
  }
}

async function makeReadOnlyTree(dirPath: string): Promise<void> {
  const entries = await readdir(dirPath, { withFileTypes: true });
  for (const entry of entries) {
    const full = join(dirPath, entry.name);
    if (entry.isSymbolicLink()) continue;
    if (entry.isDirectory()) {
      await makeReadOnlyTree(full);
    } else {
      await chmod(full, 0o444);
    }
  }
  await chmod(dirPath, 0o555);
}

async function readNodeStreamCapped(
  stream: Readable | null,
  maxBytes: number
): Promise<{ readonly text: string; readonly capped: boolean }> {
  if (!stream) return { text: '', capped: false };
  let seen = 0;
  let capped = false;
  const webReadable = new ReadableStream<Uint8Array>({
    async start(controller) {
      try {
        for await (const chunk of stream) {
          const bytes =
            chunk instanceof Uint8Array
              ? chunk
              : typeof chunk === 'string'
                ? new TextEncoder().encode(chunk)
                : new Uint8Array(chunk as ArrayBufferLike);
          if (capped) continue;
          if (seen + bytes.byteLength <= maxBytes) {
            seen += bytes.byteLength;
            controller.enqueue(bytes);
          } else {
            const remaining = maxBytes - seen;
            if (remaining > 0) {
              controller.enqueue(bytes.subarray(0, remaining));
            }
            seen = maxBytes;
            capped = true;
          }
        }
        controller.close();
      } catch (err) {
        controller.error(err);
      }
    },
  });
  try {
    const bytes = await readCapped(webReadable, maxBytes);
    if (bytes === undefined) {
      return { text: '', capped: true };
    }
    return { text: new TextDecoder().decode(bytes), capped };
  } catch {
    return { text: '', capped };
  }
}

async function collectWrittenTmpFiles(
  tmpDir: string,
  initialFiles: ReadonlyMap<string, string>
): Promise<Record<string, string>> {
  const out: Record<string, string> = {};
  let totalBytes = 0;

  const walk = async (currentDir: string, relPrefix: string): Promise<void> => {
    let entries;
    try {
      entries = await readdir(currentDir, { withFileTypes: true });
    } catch {
      return;
    }
    entries.sort((a, b) => a.name.localeCompare(b.name));
    for (const entry of entries) {
      const full = join(currentDir, entry.name);
      let st;
      try {
        st = await lstat(full);
      } catch {
        continue;
      }
      if (st.isSymbolicLink()) continue;
      const rel = relPrefix ? `${relPrefix}/${entry.name}` : entry.name;
      if (st.isDirectory()) {
        await walk(full, rel);
        continue;
      }
      if (!st.isFile()) continue;
      if (isSecretTmpPath(`/tmp/${rel}`)) continue;
      if (st.size > MAX_SYNC_BACK_FILE_BYTES) continue;
      let content: string;
      try {
        content = await readFile(full, 'utf8');
      } catch {
        continue;
      }
      if (initialFiles.get(rel) === content) continue;
      const bytes = byteLengthUtf8(content);
      if (bytes > MAX_SYNC_BACK_FILE_BYTES || totalBytes + bytes > MAX_SYNC_BACK_TOTAL_BYTES) continue;
      out[rel] = content;
      totalBytes += bytes;
    }
  };

  await walk(tmpDir, '');
  return out;
}

function killProcessGroup(pid: number | undefined, fallbackKill: () => void): void {
  if (typeof pid === 'number' && pid > 0) {
    try {
      process.kill(-pid, 'SIGKILL');
      return;
    } catch {
      // Fallback to direct child kill when process group already exited or differs.
    }
  }
  try {
    fallbackKill();
  } catch {
    // Already exited.
  }
}

/**
 * Executes an inline JS/TS snippet or `/tmp/` script inside an isolated Node.js
 * subprocess hardened with `--permission`, scrubbed environment, default-deny
 * network preload, heap cap, wall-clock timeout, process-group SIGKILL, and
 * `readCapped`-bounded output streams.
 *
 * Strictly enforces `bash_secret_wall`: only `'readonly'` and `'coding'` profiles
 * without raw credentials are permitted.
 */
export async function runIsolatedNodeScript(options: RunIsolatedNodeScriptOptions): Promise<IsolatedNodeScriptResult> {
  const startedAt = Date.now();
  const normalizedProfile = typeof options.capabilityProfile === 'string' ? options.capabilityProfile.trim().toLowerCase() : '';

  if (options.hasRawCredentials === true) {
    const reason = 'isolated node script execution is refused when raw credentials are present without an out-of-process credentialBroker';
    return {
      exitCode: 1,
      stdout: '',
      stderr: `bash_secret_wall: ${reason}\n`,
      timedOut: false,
      outputCapped: false,
      durationMs: 0,
      refused: { code: 'bash_secret_wall', reason },
    };
  }

  if (!isNodeScriptProfileAllowed(normalizedProfile)) {
    const isSecretWall = normalizedProfile === 'credentialed' || normalizedProfile === 'browser';
    const code = isSecretWall ? 'bash_secret_wall' : 'profile_not_allowed';
    const reason = isSecretWall
      ? `isolated node script execution is forbidden on the "${normalizedProfile}" capabilityProfile (bash_secret_wall)`
      : `isolated node script execution is only permitted on "readonly" or "coding" profiles (got "${normalizedProfile || 'none'}")`;
    return {
      exitCode: 1,
      stdout: '',
      stderr: `${code}: ${reason}\n`,
      timedOut: false,
      outputCapped: false,
      durationMs: 0,
      refused: { code, reason },
    };
  }

  const hasCode = typeof options.code === 'string';
  const hasScriptPath = typeof options.scriptPath === 'string' && options.scriptPath.trim().length > 0;
  if (!hasCode && !hasScriptPath) {
    return {
      exitCode: 1,
      stdout: '',
      stderr: 'node-script: either code or scriptPath is required\n',
      timedOut: false,
      outputCapped: false,
      durationMs: Date.now() - startedAt,
    };
  }

  if (options.signal?.aborted) {
    return {
      exitCode: 1,
      stdout: '',
      stderr: 'node-script: aborted before execution\n',
      timedOut: false,
      outputCapped: false,
      durationMs: Date.now() - startedAt,
    };
  }

  const timeoutMs = clampInt(options.timeoutMs, DEFAULT_TIMEOUT_MS, MIN_TIMEOUT_MS, MAX_TIMEOUT_MS);
  const maxMemoryMb = clampInt(options.maxMemoryMb, DEFAULT_MAX_MEMORY_MB, MIN_MAX_MEMORY_MB, MAX_MAX_MEMORY_MB);
  const maxOutputBytes = clampInt(options.maxOutputBytes, DEFAULT_MAX_OUTPUT_BYTES, MIN_MAX_OUTPUT_BYTES, MAX_MAX_OUTPUT_BYTES);
  const allowTmpWrite = options.allowTmpWrite ?? true;
  const allowNetwork = options.allowNetwork ?? false;
  const nodeBinary = options.nodeBinary ?? 'node';

  // Validate all caller-supplied paths & byte budgets before touching disk.
  let totalMaterializedBytes = 0;
  const validatedTmpFiles = new Map<string, string>();
  if (options.tmpFiles) {
    for (const [rawPath, content] of Object.entries(options.tmpFiles)) {
      const rel = normalizeSandboxRelPath(rawPath, '/tmp/', 'tmpFiles');
      if (isSecretTmpPath(`/tmp/${rel}`)) continue;
      const bytes = byteLengthUtf8(content);
      if (bytes > MAX_MATERIALIZE_FILE_BYTES) {
        throw new Error(`tmpFiles entry ${JSON.stringify(rawPath)} exceeds max file size (${MAX_MATERIALIZE_FILE_BYTES} bytes)`);
      }
      totalMaterializedBytes += bytes;
      if (totalMaterializedBytes > MAX_MATERIALIZE_TOTAL_BYTES) {
        throw new Error(`Materialized sandbox files exceed max total budget (${MAX_MATERIALIZE_TOTAL_BYTES} bytes)`);
      }
      validatedTmpFiles.set(rel, content);
    }
  }

  const validatedDataFiles = new Map<string, string>();
  if (options.dataSnapshots) {
    for (const [rawPath, content] of Object.entries(options.dataSnapshots)) {
      const rel = normalizeSandboxRelPath(rawPath, '/data/', 'dataSnapshots');
      const bytes = byteLengthUtf8(content);
      if (bytes > MAX_MATERIALIZE_FILE_BYTES) {
        throw new Error(`dataSnapshots entry ${JSON.stringify(rawPath)} exceeds max file size (${MAX_MATERIALIZE_FILE_BYTES} bytes)`);
      }
      totalMaterializedBytes += bytes;
      if (totalMaterializedBytes > MAX_MATERIALIZE_TOTAL_BYTES) {
        throw new Error(`Materialized sandbox files exceed max total budget (${MAX_MATERIALIZE_TOTAL_BYTES} bytes)`);
      }
      validatedDataFiles.set(rel, content);
    }
  }

  const normalizedScriptRel = !hasCode && hasScriptPath ? normalizeSandboxRelPath(options.scriptPath!, '/tmp/', 'scriptPath') : null;
  if (normalizedScriptRel && !validatedTmpFiles.has(normalizedScriptRel)) {
    return {
      exitCode: 1,
      stdout: '',
      stderr: `node-script: script not found in /tmp/: /tmp/${normalizedScriptRel}\n`,
      timedOut: false,
      outputCapped: false,
      durationMs: Date.now() - startedAt,
    };
  }

  const rawSandboxRoot = await mkdtemp(join(tmpdir(), 'ss-node-script-'));
  const sandboxRoot = await realpath(rawSandboxRoot);
  const tmpDir = join(sandboxRoot, 'tmp');
  const guardDir = join(sandboxRoot, 'guard');
  const dataDir = validatedDataFiles.size > 0 ? join(sandboxRoot, 'data') : null;

  let childPid: number | undefined;
  let childExited = false;
  let childKillFn: (() => void) | undefined;

  try {
    await mkdir(tmpDir, { recursive: true });
    await mkdir(guardDir, { recursive: true });
    if (dataDir) {
      await mkdir(dataDir, { recursive: true });
    }

    // Materialize /tmp/ files inside tmpDir.
    for (const [rel, content] of validatedTmpFiles) {
      const target = assertInsideRoot(tmpDir, rel, 'tmpFiles');
      await mkdir(dirname(target), { recursive: true });
      await writeFile(target, content, 'utf8');
    }

    // Materialize read-only /data/ snapshots inside dataDir and lock permissions.
    if (dataDir) {
      for (const [rel, content] of validatedDataFiles) {
        const target = assertInsideRoot(dataDir, rel, 'dataSnapshots');
        await mkdir(dirname(target), { recursive: true });
        await writeFile(target, content, 'utf8');
      }
      await makeReadOnlyTree(dataDir);
    }

    // Materialize read-only guard preload & inline entry script inside guardDir.
    const guardFlags: string[] = [];
    if (!allowNetwork) {
      const guardPath = join(guardDir, 'guard.cjs');
      await writeFile(guardPath, buildNetworkGuardSource(), 'utf8');
      guardFlags.push('--require', guardPath);
    }

    let entryScriptPath: string;
    if (hasCode) {
      const inlineBytes = byteLengthUtf8(options.code!);
      if (inlineBytes > MAX_MATERIALIZE_FILE_BYTES) {
        throw new Error(`Inline script code exceeds max size (${MAX_MATERIALIZE_FILE_BYTES} bytes)`);
      }
      entryScriptPath = join(guardDir, 'entry.ts');
      await writeFile(entryScriptPath, options.code!, 'utf8');
    } else {
      entryScriptPath = assertInsideRoot(tmpDir, normalizedScriptRel!, 'scriptPath');
    }

    // Lock guardDir read-only so sandboxed code can never modify the preload or entry script.
    await makeReadOnlyTree(guardDir);

    const allowFsReadFlags = [`--allow-fs-read=${tmpDir}`, `--allow-fs-read=${guardDir}`];
    if (dataDir) {
      allowFsReadFlags.push(`--allow-fs-read=${dataDir}`);
    }
    const allowFsWriteFlags = allowTmpWrite ? [`--allow-fs-write=${tmpDir}`] : [];

    const nodeArgs = [
      '--permission',
      ...allowFsReadFlags,
      ...allowFsWriteFlags,
      `--max-old-space-size=${maxMemoryMb}`,
      ...guardFlags,
      entryScriptPath,
      ...(options.args ?? []),
    ];

    const resolvedBinary = await resolveExecutablePath(nodeBinary);
    const childEnv: Record<string, string> = {
      PATH: '',
      HOME: tmpDir,
      TMPDIR: tmpDir,
      NODE_ENV: 'production',
      NO_COLOR: '1',
      VFS_TMP_DIR: tmpDir,
      ...(dataDir ? { VFS_DATA_DIR: dataDir } : {}),
    };

    const child = spawn(resolvedBinary, nodeArgs, {
      cwd: tmpDir,
      detached: true,
      env: childEnv,
      stdio: ['pipe', 'pipe', 'pipe'],
    });
    childPid = child.pid;
    childKillFn = () => {
      child.kill('SIGKILL');
    };

    let timedOut = false;
    let spawnError: Error | null = null;

    const closePromise = new Promise<{ code: number | null; signal: NodeJS.Signals | null }>(resolveClose => {
      child.once('error', err => {
        spawnError = err;
        childExited = true;
        resolveClose({ code: 1, signal: null });
      });
      child.once('close', (code, signal) => {
        childExited = true;
        resolveClose({ code, signal });
      });
    });

    const onAbort = (): void => {
      if (!childExited) {
        killProcessGroup(childPid, () => child.kill('SIGKILL'));
      }
    };
    options.signal?.addEventListener('abort', onAbort, { once: true });

    const timer = setTimeout(() => {
      if (!childExited) {
        timedOut = true;
        killProcessGroup(childPid, () => child.kill('SIGKILL'));
      }
    }, timeoutMs);

    try {
      if (child.stdin) {
        child.stdin.on('error', () => undefined);
        if (options.stdin !== undefined && options.stdin.length > 0) {
          child.stdin.write(options.stdin, 'utf8');
        }
        child.stdin.end();
      }

      const [stdoutRes, stderrRes, exitInfo] = await Promise.all([
        readNodeStreamCapped(child.stdout, maxOutputBytes),
        readNodeStreamCapped(child.stderr, maxOutputBytes),
        closePromise,
      ]);

      const durationMs = Date.now() - startedAt;
      if (spawnError !== null) {
        const errMsg = (spawnError as Error).message || String(spawnError);
        return {
          exitCode: 1,
          stdout: stdoutRes.text,
          stderr: stderrRes.text ? `${stderrRes.text}\n${errMsg}\n` : `${errMsg}\n`,
          timedOut: false,
          outputCapped: stdoutRes.capped || stderrRes.capped,
          durationMs,
        };
      }

      const exitCode = timedOut ? 124 : typeof exitInfo.code === 'number' ? exitInfo.code : 1;
      const stderrText =
        timedOut && !stderrRes.text.includes('timed out')
          ? `${stderrRes.text}${stderrRes.text && !stderrRes.text.endsWith('\n') ? '\n' : ''}node-script: execution timed out after ${timeoutMs}ms\n`
          : stderrRes.text;

      const writtenTmpFiles = allowTmpWrite ? await collectWrittenTmpFiles(tmpDir, validatedTmpFiles) : undefined;

      return {
        exitCode,
        stdout: stdoutRes.text,
        stderr: stderrText,
        timedOut,
        outputCapped: stdoutRes.capped || stderrRes.capped,
        durationMs,
        ...(writtenTmpFiles && Object.keys(writtenTmpFiles).length > 0 ? { writtenTmpFiles } : {}),
      };
    } finally {
      clearTimeout(timer);
      options.signal?.removeEventListener('abort', onAbort);
    }
  } finally {
    if (!childExited && childKillFn) {
      killProcessGroup(childPid, childKillFn);
    }
    await restoreWritableTree(guardDir);
    if (dataDir) {
      await restoreWritableTree(dataDir);
    }
    await rm(sandboxRoot, { recursive: true, force: true }).catch(() => undefined);
  }
}

/**
 * Creates a composable VFS virtual CLI command (default `'node'`) that executes
 * scripts inside `runIsolatedNodeScript(...)`, syncing `/tmp/` files and optional
 * `/data/` snapshots cleanly without leaking host secrets or filesystem access.
 */
export function createNodeScriptVfsCommand(options: NodeScriptVfsCommandOptions): VfsVirtualCommand {
  const name = options.name ?? 'node';
  const configuredTimeoutMs = options.timeoutMs;
  const maxOutputBytes = clampInt(options.maxOutputBytes, DEFAULT_MAX_OUTPUT_BYTES, MIN_MAX_OUTPUT_BYTES, MAX_MAX_OUTPUT_BYTES);

  const usageText = [
    `Usage: ${name} /tmp/<script.mjs|ts> [args...]`,
    `       ${name} -e "<code>" [args...]`,
    `       echo "<code>" | ${name}`,
    '',
    'Options:',
    '  -e, --eval <code>       Execute inline JavaScript or TypeScript code',
    '  --data </data/file>     Mount a read-only /data/ VFS file into VFS_DATA_DIR (repeatable)',
    '  --timeout <ms>          Override execution timeout in ms',
    '  -h, --help              Show this help message',
    '',
    'Sandbox notes: cwd is /tmp (VFS_TMP_DIR), read-only snapshots live in VFS_DATA_DIR,',
    'host filesystem, child processes, inherited env vars, and outbound network are blocked.',
  ].join('\n');

  return {
    name,
    description: 'Run an isolated Node.js JS/TS script (--permission, no host fs/network/secrets) over /tmp and /data snapshots.',
    usage: '[-e "<code>" | /tmp/<script.mjs|ts>] [--data /data/<file>] [args...]',
    execute: async (args, ctx): Promise<VfsVirtualCommandResult> => {
      let evalCode: string | undefined;
      let scriptPath: string | undefined;
      const scriptArgs: string[] = [];
      const requestedDataPaths: string[] = [];
      let requestedTimeoutMs: number | undefined;
      let parsingFlags = true;

      for (let i = 0; i < args.length; i++) {
        const token = args[i]!;
        if (!parsingFlags) {
          scriptArgs.push(token);
          continue;
        }
        if (token === '--') {
          parsingFlags = false;
          continue;
        }
        if (token === '-h' || token === '--help') {
          return { stdout: `${usageText}\n`, stderr: '', exitCode: 0 };
        }
        if (token === '-e' || token === '--eval' || token.startsWith('--eval=')) {
          const val = token.startsWith('--eval=') ? token.slice('--eval='.length) : args[++i];
          if (val === undefined) {
            return { stdout: '', stderr: `${name}: flag ${token} requires a script string\n`, exitCode: 1 };
          }
          evalCode = val;
          // Remaining tokens are forwarded verbatim as script CLI args.
          parsingFlags = false;
          continue;
        }
        if (token === '--data' || token.startsWith('--data=')) {
          const val = token.startsWith('--data=') ? token.slice('--data='.length) : args[++i];
          if (!val) {
            return { stdout: '', stderr: `${name}: flag --data requires a /data/... path\n`, exitCode: 1 };
          }
          requestedDataPaths.push(val);
          continue;
        }
        if (token === '--timeout' || token.startsWith('--timeout=')) {
          const val = token.startsWith('--timeout=') ? token.slice('--timeout='.length) : args[++i];
          const parsed = val !== undefined ? Number(val) : NaN;
          if (!Number.isFinite(parsed) || parsed <= 0) {
            return { stdout: '', stderr: `${name}: invalid --timeout value ${JSON.stringify(val)}\n`, exitCode: 1 };
          }
          requestedTimeoutMs = Math.floor(parsed);
          continue;
        }
        if (token.startsWith('-') && token.length > 1) {
          return { stdout: '', stderr: `${name}: unknown option ${JSON.stringify(token)}\n${usageText}\n`, exitCode: 1 };
        }
        scriptPath = token;
        parsingFlags = false;
      }

      let stdinForScript = ctx.stdin;
      if (evalCode === undefined && scriptPath === undefined) {
        if (ctx.stdin.trim().length > 0) {
          evalCode = ctx.stdin;
          stdinForScript = '';
        } else {
          return { stdout: '', stderr: `${name}: script path, -e <code>, or piped stdin script is required\n${usageText}\n`, exitCode: 1 };
        }
      }

      const tmpFiles: Record<string, string> = {};
      const loadedTmp = options.readTmpFiles ? await options.readTmpFiles() : ctx.listTmpFiles ? await ctx.listTmpFiles() : {};
      for (const [k, v] of Object.entries(loadedTmp)) {
        tmpFiles[k] = v;
      }

      let normalizedScript: string | undefined;
      if (evalCode === undefined && scriptPath !== undefined) {
        const candidate =
          scriptPath.startsWith('/tmp/') || !scriptPath.startsWith('/')
            ? scriptPath
            : scriptPath;
        normalizedScript = normalizeSandboxRelPath(candidate, '/tmp/', 'scriptPath');
        if (!(normalizedScript in tmpFiles) && ctx.readFile) {
          const direct = await ctx.readFile(`/tmp/${normalizedScript}`);
          if (direct !== undefined) {
            tmpFiles[normalizedScript] = direct;
          }
        }
      }

      const dataSnapshots: Record<string, string> = {};
      if (options.readDataSnapshots) {
        const preloaded = await options.readDataSnapshots();
        for (const [k, v] of Object.entries(preloaded)) {
          dataSnapshots[k] = v;
        }
      }
      for (const rawDataPath of requestedDataPaths) {
        const rel = normalizeSandboxRelPath(rawDataPath, '/data/', 'dataSnapshots');
        if (ctx.readFile) {
          const content = await ctx.readFile(`/data/${rel}`);
          if (content === undefined) {
            return { stdout: '', stderr: `${name}: data snapshot not found: /data/${rel}\n`, exitCode: 1 };
          }
          dataSnapshots[rel] = content;
        }
      }

      const effectiveTimeoutMs =
        requestedTimeoutMs !== undefined && configuredTimeoutMs !== undefined
          ? Math.min(requestedTimeoutMs, configuredTimeoutMs)
          : requestedTimeoutMs ?? configuredTimeoutMs;

      const res = await runIsolatedNodeScript({
        capabilityProfile: options.capabilityProfile,
        ...(evalCode !== undefined ? { code: evalCode } : { scriptPath: normalizedScript }),
        ...(scriptArgs.length > 0 ? { args: scriptArgs } : {}),
        ...(stdinForScript ? { stdin: stdinForScript } : {}),
        ...(Object.keys(tmpFiles).length > 0 ? { tmpFiles } : {}),
        ...(Object.keys(dataSnapshots).length > 0 ? { dataSnapshots } : {}),
        ...(effectiveTimeoutMs !== undefined ? { timeoutMs: effectiveTimeoutMs } : {}),
        ...(options.maxMemoryMb !== undefined ? { maxMemoryMb: options.maxMemoryMb } : {}),
        maxOutputBytes,
        ...(options.allowTmpWrite !== undefined ? { allowTmpWrite: options.allowTmpWrite } : {}),
        ...(options.allowNetwork !== undefined ? { allowNetwork: options.allowNetwork } : {}),
        ...(options.hasRawCredentials !== undefined ? { hasRawCredentials: options.hasRawCredentials } : {}),
        ...(options.nodeBinary ? { nodeBinary: options.nodeBinary } : {}),
      });

      if (res.writtenTmpFiles && Object.keys(res.writtenTmpFiles).length > 0) {
        if (options.writeTmpFiles) {
          await options.writeTmpFiles(res.writtenTmpFiles);
        } else if (ctx.writeTmpFile) {
          for (const [rel, content] of Object.entries(res.writtenTmpFiles)) {
            await ctx.writeTmpFile(`/tmp/${rel}`, content);
          }
        }
      }

      let stdout = res.stdout;
      let stderr = res.stderr;
      if (res.outputCapped) {
        stderr = `${stderr}${stderr && !stderr.endsWith('\n') ? '\n' : ''}[${name}: output capped at ${maxOutputBytes} bytes]\n`;
      }
      if (options.maxInlineChars !== undefined && stdout.length > options.maxInlineChars) {
        const spilled = await ctx.spillOutput(stdout, { path: '', maxPreviewChars: options.maxInlineChars });
        stdout = spilled.preview;
      }

      return {
        stdout,
        stderr,
        exitCode: res.exitCode,
      };
    },
  };
}

/**
 * Creates a `SandboxToolPack` exposing `run_script` for direct invocation from
 * `runPiAgentInstance` on `'readonly'` or `'coding'` profiles.
 */
export interface NodeIpcCodeExecutorOptions {
  /** Required capability profile (`'readonly'` or `'coding'`; refused on `'credentialed'`/`'browser'` via `bash_secret_wall`). */
  readonly capabilityProfile: CapabilityProfile | string | undefined;
  /** When `true`, refuses execution immediately with `bash_secret_wall`. */
  readonly hasRawCredentials?: boolean;
  /** Node binary to spawn (default `'node'`). Node 24+ executes TypeScript directly. */
  readonly nodeBinary?: string;
  /** Max captured bytes per output stream (default 256 KiB). */
  readonly maxOutputBytes?: number;
}

/**
 * Optional Node 24+ native-TypeScript `VfsCodeExecutor` backed by a hardened
 * `node --permission` subprocess communicating with `VfsCodeHostBridge` over
 * Node's dedicated IPC channel (`stdio: ['pipe', 'pipe', 'pipe', 'ipc']`).
 *
 * Strictly enforces `bash_secret_wall` (`secretWallSafe: false`): only allowed
 * on `'readonly'` and `'coding'` profiles without raw credentials.
 */
export function createNodeIpcCodeExecutor(options: NodeIpcCodeExecutorOptions): VfsCodeExecutor {
  const nodeBinary = options.nodeBinary ?? 'node';
  const maxOutputBytes = clampInt(options.maxOutputBytes, DEFAULT_MAX_OUTPUT_BYTES, MIN_MAX_OUTPUT_BYTES, MAX_MAX_OUTPUT_BYTES);

  return {
    name: 'node-permission-ipc',
    secretWallSafe: false,
    nativeTypeScript: true,
    async execute(request: VfsCodeExecuteRequest): Promise<VfsCodeExecutorResult> {
      const normalizedProfile = typeof options.capabilityProfile === 'string' ? options.capabilityProfile.trim().toLowerCase() : '';
      if (options.hasRawCredentials === true || !isNodeScriptProfileAllowed(normalizedProfile)) {
        return {
          ok: false,
          stdout: '',
          stderr: '',
          error: {
            kind: 'sandbox',
            name: 'SecretWallError',
            message: `bash_secret_wall: node-permission-ipc executor is only permitted on "readonly" or "coding" profiles without raw credentials (got "${normalizedProfile || 'none'}")`,
          },
        };
      }

      const rawSandboxRoot = await mkdtemp(join(tmpdir(), 'ss-node-code-'));
      const sandboxRoot = await realpath(rawSandboxRoot);
      const guardDir = join(sandboxRoot, 'guard');
      let childPid: number | undefined;
      let childExited = false;
      let childKillFn: (() => void) | undefined;

      try {
        await mkdir(guardDir, { recursive: true });
        const guardPath = join(guardDir, 'guard.cjs');
        await writeFile(guardPath, buildNetworkGuardSource(), 'utf8');

        const toolNames = request.bridge.tools.map(t => t.name);
        const toolListMeta = request.bridge.tools.map(t => ({
          name: t.name,
          ...(t.description ? { description: t.description } : {}),
        }));

        // Wrap user code inside an async runner using Node's native IPC channel.
        const harnessPath = join(guardDir, 'entry.mjs');
        const harnessSource = [
          'const pending = new Map();',
          'let nextId = 1;',
          'process.on("message", msg => {',
          '  if (!msg || typeof msg !== "object") return;',
          '  const slot = pending.get(msg.id);',
          '  if (!slot) return;',
          '  pending.delete(msg.id);',
          '  if (msg.ok) slot.resolve(msg.value);',
          '  else slot.reject(new Error(msg.error || "Host RPC failed"));',
          '});',
          'function rpc(kind, name, payload) {',
          '  return new Promise((resolve, reject) => {',
          '    const id = nextId++;',
          '    pending.set(id, { resolve, reject });',
          '    process.send({ id, kind, name, payload });',
          '  });',
          '}',
          `const toolNames = ${JSON.stringify(toolNames)};`,
          'const apiObj = Object.create(null);',
          'for (const name of toolNames) {',
          '  apiObj[name] = (arg) => rpc("api", name, arg);',
          '}',
          'const api = Object.freeze(apiObj);',
          'const tools = api;',
          `const ALL_TOOLS = Object.freeze(${JSON.stringify(toolListMeta)});`,
          'const vfs = Object.freeze({',
          '  readText: (p) => rpc("vfs", "readText", [p]),',
          '  readJson: (p) => rpc("vfs", "readJson", [p]),',
          '  readJsonl: (p) => rpc("vfs", "readJsonl", [p]),',
          '  writeText: (p, c) => rpc("vfs", "writeText", [p, c]),',
          '  list: (p) => rpc("vfs", "list", [p]),',
          '  exists: (p) => rpc("vfs", "exists", [p]),',
          '});',
          `const args = Object.freeze(${JSON.stringify([...request.args])});`,
          `const stdin = ${JSON.stringify(request.stdin)};`,
          'const text = (v) => console.log(typeof v === "string" ? v : JSON.stringify(v));',
          'let exitedEarly = false;',
          'const exit = () => { exitedEarly = true; throw Object.assign(new Error("__VFS_EXIT__"), { __vfsExit: true }); };',
          'async function __main() {',
          request.jsCode,
          '}',
          'try {',
          '  const returnValue = await __main();',
          '  process.send({ type: "done", ok: true, returnValue });',
          '} catch (err) {',
          '  if (err && err.__vfsExit && exitedEarly) {',
          '    process.send({ type: "done", ok: true });',
          '  } else {',
          '    process.send({ type: "done", ok: false, error: { name: err?.name || "Error", message: err?.message || String(err), stack: err?.stack } });',
          '    process.exitCode = 1;',
          '  }',
          '} finally {',
          '  if (typeof process.disconnect === "function") process.disconnect();',
          '}',
        ].join('\n');

        await writeFile(harnessPath, harnessSource, 'utf8');
        await makeReadOnlyTree(guardDir);

        const maxMemoryMb = clampInt(
          Math.ceil(request.memoryLimitBytes / (1024 * 1024)),
          DEFAULT_MAX_MEMORY_MB,
          MIN_MAX_MEMORY_MB,
          MAX_MAX_MEMORY_MB
        );
        const timeoutMs = clampInt(request.timeoutMs, DEFAULT_TIMEOUT_MS, MIN_TIMEOUT_MS, 120_000);
        const resolvedBinary = await resolveExecutablePath(nodeBinary);

        const child = spawn(
          resolvedBinary,
          [
            '--permission',
            `--allow-fs-read=${guardDir}`,
            `--max-old-space-size=${maxMemoryMb}`,
            '--require',
            guardPath,
            harnessPath,
          ],
          {
            cwd: guardDir,
            detached: true,
            env: {
              PATH: '',
              HOME: guardDir,
              TMPDIR: guardDir,
              NODE_ENV: 'production',
              NO_COLOR: '1',
            },
            stdio: ['pipe', 'pipe', 'pipe', 'ipc'],
          }
        );
        childPid = child.pid;
        childKillFn = () => child.kill('SIGKILL');
        child.stdin?.end();

        type NodeIpcDoneMessage =
          | { readonly ok: true; readonly returnValue?: unknown }
          | { readonly ok: false; readonly error?: { readonly name?: string; readonly message: string; readonly stack?: string } };
        let timedOut = false;
        let doneMsg: NodeIpcDoneMessage | null = null;

        child.on('message', (rawMsg: unknown) => {
          if (!rawMsg || typeof rawMsg !== 'object') return;
          const msg = rawMsg as Record<string, unknown>;
          if (msg.type === 'done') {
            doneMsg = msg as unknown as NodeIpcDoneMessage;
            return;
          }
          const id = msg.id;
          const kind = msg.kind;
          const name = String(msg.name ?? '');
          const payload = msg.payload;
          const reply = (ok: boolean, valueOrErr: unknown): void => {
            if (childExited || !child.connected) return;
            try {
              child.send(ok ? { id, ok: true, value: valueOrErr } : { id, ok: false, error: String(valueOrErr) });
            } catch {
              // Child already disconnected.
            }
          };
          (async () => {
            if (kind === 'api') {
              const value = await request.bridge.callApi(name, payload, request.signal);
              reply(true, value);
            } else if (kind === 'vfs') {
              const arr = Array.isArray(payload) ? payload : [];
              switch (name) {
                case 'readText':
                  reply(true, await request.bridge.vfs.readText(String(arr[0] ?? '')));
                  break;
                case 'readJson':
                  reply(true, await request.bridge.vfs.readJson(String(arr[0] ?? '')));
                  break;
                case 'readJsonl':
                  reply(true, await request.bridge.vfs.readJsonl(String(arr[0] ?? '')));
                  break;
                case 'writeText':
                  await request.bridge.vfs.writeText(String(arr[0] ?? ''), String(arr[1] ?? ''));
                  reply(true, null);
                  break;
                case 'list':
                  reply(true, await request.bridge.vfs.list(String(arr[0] ?? '/')));
                  break;
                case 'exists':
                  reply(true, await request.bridge.vfs.exists(String(arr[0] ?? '')));
                  break;
                default:
                  reply(false, `Unknown vfs method "${name}"`);
              }
            } else {
              reply(false, `Unknown RPC kind "${String(kind)}"`);
            }
          })().catch(err => {
            reply(false, err instanceof Error ? err.message : String(err));
          });
        });

        const closePromise = new Promise<{ code: number | null }>((resolveClose) => {
          child.once('error', () => {
            childExited = true;
            resolveClose({ code: 1 });
          });
          child.once('close', code => {
            childExited = true;
            resolveClose({ code });
          });
        });

        const onAbort = (): void => {
          if (!childExited) killProcessGroup(childPid, () => child.kill('SIGKILL'));
        };
        if (request.signal.aborted) {
          onAbort();
        } else {
          request.signal.addEventListener('abort', onAbort, { once: true });
        }

        const timer = setTimeout(() => {
          if (!childExited) {
            timedOut = true;
            killProcessGroup(childPid, () => child.kill('SIGKILL'));
          }
        }, timeoutMs);

        try {
          const [stdoutRes, stderrRes, exitInfo] = await Promise.all([
            readNodeStreamCapped(child.stdout, maxOutputBytes),
            readNodeStreamCapped(child.stderr, maxOutputBytes),
            closePromise,
          ]);
          if (timedOut) {
            return {
              ok: false,
              stdout: stdoutRes.text,
              stderr: stderrRes.text,
              error: { kind: 'timeout', message: `node-permission-ipc timed out after ${timeoutMs}ms` },
            };
          }
          if (request.signal.aborted) {
            return {
              ok: false,
              stdout: stdoutRes.text,
              stderr: stderrRes.text,
              error: { kind: 'aborted', message: 'Execution aborted' },
            };
          }
          const finalDone = doneMsg as NodeIpcDoneMessage | null;
          if (finalDone && finalDone.ok) {
            return {
              ok: true,
              stdout: stdoutRes.text,
              stderr: stderrRes.text,
              ...(finalDone.returnValue !== undefined ? { returnValue: finalDone.returnValue } : {}),
            };
          }
          if (finalDone && !finalDone.ok) {
            return {
              ok: false,
              stdout: stdoutRes.text,
              stderr: stderrRes.text,
              error: {
                kind: 'script',
                ...(finalDone.error?.name ? { name: finalDone.error.name } : {}),
                message: finalDone.error?.message ?? 'Script failed',
                ...(finalDone.error?.stack ? { stack: finalDone.error.stack } : {}),
              },
            };
          }
          return {
            ok: exitInfo.code === 0,
            stdout: stdoutRes.text,
            stderr: stderrRes.text,
            ...(exitInfo.code !== 0
              ? { error: { kind: 'script', message: stderrRes.text.trim() || `Exited with code ${String(exitInfo.code)}` } }
              : {}),
          };
        } finally {
          clearTimeout(timer);
          request.signal.removeEventListener('abort', onAbort);
        }
      } finally {
        if (!childExited && childKillFn) {
          killProcessGroup(childPid, childKillFn);
        }
        await restoreWritableTree(guardDir);
        await rm(sandboxRoot, { recursive: true, force: true }).catch(() => undefined);
      }
    },
  };
}

export function createNodeScriptSandboxTool(options: NodeScriptSandboxToolOptions): SandboxToolPack {

  const toolName = options.toolName ?? 'run_script';
  const description =
    'Execute a short JavaScript or TypeScript calculation/transformation script in an isolated Node.js --permission sandbox ' +
    '(no host filesystem, no child processes, no inherited env secrets, no network egress by default). ' +
    'Files in tmpFiles are materialized in cwd (VFS_TMP_DIR); read-only snapshots in dataSnapshots are mounted at VFS_DATA_DIR.';
  const inputSchema: Record<string, unknown> = {
    type: 'object',
    properties: {
      code: {
        type: 'string',
        description: 'Inline JavaScript or TypeScript source code to execute.',
      },
      scriptPath: {
        type: 'string',
        description: 'Path under /tmp/ (e.g. /tmp/analyze.mjs or analyze.mjs) resolved from tmpFiles.',
      },
      args: {
        type: 'array',
        items: { type: 'string' },
        description: 'Optional CLI arguments forwarded to process.argv.slice(2).',
      },
      stdin: {
        type: 'string',
        description: 'Optional UTF-8 standard input piped to the script.',
      },
      tmpFiles: {
        type: 'object',
        additionalProperties: { type: 'string' },
        description: 'Optional /tmp/ scratch files materialized into cwd before execution.',
      },
      dataSnapshots: {
        type: 'object',
        additionalProperties: { type: 'string' },
        description: 'Optional read-only /data/ snapshot files materialized into VFS_DATA_DIR.',
      },
      timeoutMs: {
        type: 'number',
        description: 'Optional wall-clock timeout in milliseconds (clamped to 250..30000).',
      },
    },
  };

  return {
    definitions: [
      {
        name: toolName,
        description,
        inputSchema,
        class: 'read',
        untrusted: false,
      },
    ],
    schemas: {
      [toolName]: { description, inputSchema },
    },
    handlers: {
      [toolName]: async input => {
        const code = typeof input.code === 'string' ? input.code : undefined;
        const scriptPath = typeof input.scriptPath === 'string' ? input.scriptPath : undefined;
        const args = Array.isArray(input.args) ? input.args.map(v => String(v)) : undefined;
        const stdin = typeof input.stdin === 'string' ? input.stdin : undefined;
        const reqTimeout = typeof input.timeoutMs === 'number' && Number.isFinite(input.timeoutMs) ? input.timeoutMs : undefined;
        const effectiveTimeoutMs =
          reqTimeout !== undefined && options.timeoutMs !== undefined
            ? Math.min(reqTimeout, options.timeoutMs)
            : reqTimeout ?? options.timeoutMs;

        const tmpFiles: Record<string, string> = {};
        if (options.readTmpFiles) {
          Object.assign(tmpFiles, await options.readTmpFiles());
        }
        if (input.tmpFiles && typeof input.tmpFiles === 'object' && !Array.isArray(input.tmpFiles)) {
          for (const [k, v] of Object.entries(input.tmpFiles as Record<string, unknown>)) {
            if (typeof v === 'string') tmpFiles[k] = v;
          }
        }

        const dataSnapshots: Record<string, string> = {};
        if (options.readDataSnapshots) {
          Object.assign(dataSnapshots, await options.readDataSnapshots());
        }
        if (input.dataSnapshots && typeof input.dataSnapshots === 'object' && !Array.isArray(input.dataSnapshots)) {
          for (const [k, v] of Object.entries(input.dataSnapshots as Record<string, unknown>)) {
            if (typeof v === 'string') dataSnapshots[k] = v;
          }
        }

        const res = await runIsolatedNodeScript({
          capabilityProfile: options.capabilityProfile,
          ...(code !== undefined ? { code } : {}),
          ...(scriptPath !== undefined ? { scriptPath } : {}),
          ...(args !== undefined ? { args } : {}),
          ...(stdin !== undefined ? { stdin } : {}),
          ...(Object.keys(tmpFiles).length > 0 ? { tmpFiles } : {}),
          ...(Object.keys(dataSnapshots).length > 0 ? { dataSnapshots } : {}),
          ...(effectiveTimeoutMs !== undefined ? { timeoutMs: effectiveTimeoutMs } : {}),
          ...(options.maxMemoryMb !== undefined ? { maxMemoryMb: options.maxMemoryMb } : {}),
          ...(options.maxOutputBytes !== undefined ? { maxOutputBytes: options.maxOutputBytes } : {}),
          ...(options.allowTmpWrite !== undefined ? { allowTmpWrite: options.allowTmpWrite } : {}),
          ...(options.allowNetwork !== undefined ? { allowNetwork: options.allowNetwork } : {}),
          ...(options.hasRawCredentials !== undefined ? { hasRawCredentials: options.hasRawCredentials } : {}),
          ...(options.nodeBinary ? { nodeBinary: options.nodeBinary } : {}),
        });

        if (res.writtenTmpFiles && Object.keys(res.writtenTmpFiles).length > 0 && options.writeTmpFiles) {
          await options.writeTmpFiles(res.writtenTmpFiles);
        }

        return {
          exitCode: res.exitCode,
          stdout: res.stdout,
          stderr: res.stderr,
          timedOut: res.timedOut,
          outputCapped: res.outputCapped,
          durationMs: res.durationMs,
          ...(res.refused ? { refused: res.refused } : {}),
          ...(res.writtenTmpFiles && Object.keys(res.writtenTmpFiles).length > 0
            ? { writtenTmpFiles: Object.keys(res.writtenTmpFiles) }
            : {}),
        };
      },
    },
  };
}
