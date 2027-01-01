import type { VfsCodeHostBridge } from './code-runner.js';

interface VfsScriptGlobal {
  readonly name: `vfs.${keyof VfsCodeHostBridge['vfs']}` | 'sleep';
  readonly doc: string;
  readonly signature: string;
  /** Multiple arguments are passed together as an array by both executors. */
  readonly spread?: boolean;
  call(bridge: VfsCodeHostBridge, raw: unknown, signal: AbortSignal): Promise<unknown>;
}

/** Host functions shared by /ops/runtime.d.ts, QuickJS and the Node IPC allowlist. */
export const VFS_SCRIPT_GLOBALS: readonly VfsScriptGlobal[] = [
  {
    name: 'vfs.readText',
    doc: '/** Read a UTF-8 file from any readable VFS path (/data, /ops, /skills, /context, /artifacts, /memory, /scripts, /tmp). */',
    signature: '(path: string): Promise<string>;',
    call: (bridge, raw) => bridge.vfs.readText(String(raw ?? '')),
  },
  {
    name: 'vfs.readJson',
    doc: '/** Read and JSON.parse a VFS file. */',
    signature: '<T = unknown>(path: string): Promise<T>;',
    call: (bridge, raw) => bridge.vfs.readJson(String(raw ?? '')),
  },
  {
    name: 'vfs.readJsonl',
    doc: '/** Read a newline-delimited JSONL VFS file into an array of parsed objects. */',
    signature: '<T = unknown>(path: string): Promise<T[]>;',
    call: (bridge, raw) => bridge.vfs.readJsonl(String(raw ?? '')),
  },
  {
    name: 'vfs.writeText',
    doc: '/** Write a UTF-8 file strictly under /tmp/ (read-only mounts and secret-like paths are rejected). */',
    signature: '(path: string, content: string): Promise<void>;',
    spread: true,
    call: (bridge, raw) => {
      const args = Array.isArray(raw) ? raw : [];
      return bridge.vfs.writeText(String(args[0] ?? ''), String(args[1] ?? ''));
    },
  },
  {
    name: 'vfs.list',
    doc: '/** List entry names inside a VFS directory. */',
    signature: '(dirPath: string): Promise<string[]>;',
    call: (bridge, raw) => bridge.vfs.list(String(raw ?? '/')),
  },
  {
    name: 'vfs.exists',
    doc: '/** Return true if a VFS path exists (triggers lazy mounts like /data and /scripts). */',
    signature: '(path: string): Promise<boolean>;',
    call: (bridge, raw) => bridge.vfs.exists(String(raw ?? '')),
  },
  {
    name: 'sleep',
    doc: '/** Bounded async pause (0-15000 ms). Prefer `api.browser({ action: "wait_for", ... })` when waiting for UI state. */',
    signature: '(ms: number): Promise<void>;',
    call: (bridge, raw, signal) => bridge.sleep(Number(raw ?? 0), signal),
  },
];
