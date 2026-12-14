// Standard-looking VFS Code Mode tools (`read_file`, `write_file`, `edit_file`, `run_ts`,
// `save_script`, `delete_script`) and the composable `ts` virtual CLI command for `just-bash`.
//
// Zero `node:*` or `bun:*` imports — compatible with Node, Bun, and Cloudflare Workers.
import type { ModelTool } from '../providers/model.js';
import type { VfsCodeRunner, VfsCodeRunResult } from './code-runner.js';
import { formatDiagnostics } from './code-runner.js';
import type { VfsVirtualCommand, VfsVirtualCommandResult } from './commands.js';
import {
  validateScriptSlug,
  VfsScriptError,
  type BuiltVfsScriptsFs,
  type VfsScriptsConfig,
} from './scripts-projection.js';
import { byteLengthUtf8, isSecretTmpPath } from './spill.js';

export interface VfsToolCallResult {
  readonly ok: boolean;
  readonly text: string;
  readonly untrusted: boolean;
  readonly exitCode?: number;
  readonly confirmationRequired?: VfsCodeRunResult['confirmationRequired'];
  readonly data?: unknown;
}

export interface VfsCodeToolNames {
  readonly readFile: string;
  readonly writeFile: string;
  readonly editFile: string;
  readonly runTs: string;
  readonly saveScript: string;
  readonly deleteScript: string;
}

export function resolveVfsCodeToolNames(prefix = ''): VfsCodeToolNames {
  return {
    readFile: `${prefix}read_file`,
    writeFile: `${prefix}write_file`,
    editFile: `${prefix}edit_file`,
    runTs: `${prefix}run_ts`,
    saveScript: `${prefix}save_script`,
    deleteScript: `${prefix}delete_script`,
  };
}

export interface CreateVfsCodeToolsOptions {
  readonly runner: VfsCodeRunner;
  readonly toolNames: VfsCodeToolNames;
  readonly readFile: (path: string) => Promise<{ readonly content?: string; readonly untrusted: boolean }>;
  readonly writeTmpFile: (path: string, content: string) => Promise<void>;
  readonly maxOutputChars: number;
  readonly maxWriteBytes?: number;
  readonly scripts?: {
    readonly config: VfsScriptsConfig;
    readonly mount: BuiltVfsScriptsFs;
  };
}

export interface BuiltVfsCodeTools {
  readonly definitions: readonly ModelTool[];
  readonly names: ReadonlySet<string>;
  call(name: string, input: Readonly<Record<string, unknown>>): Promise<VfsToolCallResult>;
}

const DEFAULT_MAX_WRITE_BYTES = 1024 * 1024;

function normalizeTmpPath(rawPath: string): string | null {
  if (typeof rawPath !== 'string' || !rawPath.trim()) return null;
  if (rawPath.includes('\0') || rawPath.includes('\\')) return null;
  const trimmed = rawPath.trim();
  const withPrefix = trimmed.startsWith('/tmp/') ? trimmed : trimmed.startsWith('/') ? null : `/tmp/${trimmed}`;
  if (!withPrefix) return null;
  const segs = withPrefix.split('/');
  const clean: string[] = [];
  for (const seg of segs) {
    if (!seg || seg === '.') continue;
    if (seg === '..') return null;
    clean.push(seg);
  }
  if (clean.length < 2 || clean[0] !== 'tmp') return null;
  return `/${clean.join('/')}`;
}

function normalizeReadablePath(rawPath: string): string | null {
  if (typeof rawPath !== 'string' || !rawPath.trim()) return null;
  if (rawPath.includes('\0') || rawPath.includes('\\')) return null;
  const trimmed = rawPath.trim();
  const withSlash = trimmed.startsWith('/') ? trimmed : `/${trimmed}`;
  const segs = withSlash.split('/');
  const clean: string[] = [];
  for (const seg of segs) {
    if (!seg || seg === '.') continue;
    if (seg === '..') return null;
    clean.push(seg);
  }
  return `/${clean.join('/')}`;
}

function formatRunResultText(res: VfsCodeRunResult, maxChars: number): string {
  const parts: string[] = [];
  if (res.stdout.trimEnd()) {
    parts.push(res.stdout.trimEnd());
  }
  if (res.returnValue !== undefined) {
    const serialized =
      typeof res.returnValue === 'string' ? res.returnValue : JSON.stringify(res.returnValue, null, 2);
    parts.push(`[returnValue]\n${serialized}`);
  }
  if (res.stderr.trimEnd()) {
    parts.push(`[stderr]\n${res.stderr.trimEnd()}`);
  }
  if (res.mutations.length > 0) {
    const summary = res.mutations.map(m => ({
      tool: m.tool,
      args: m.args,
      ok: m.ok,
      ...(m.status !== undefined ? { status: m.status } : {}),
      ...(m.error ? { error: m.error } : {}),
    }));
    parts.push(`[mutations (${res.mutations.length})]\n${JSON.stringify(summary)}`);
  }
  if (res.confirmationRequired) {
    parts.push(
      `[confirmationRequired (HTTP 428) for ${res.confirmationRequired.tool}]\n${JSON.stringify(res.confirmationRequired.problem)}`
    );
  }
  if (res.exitCode !== 0) {
    parts.push(`[exitCode: ${res.exitCode}]`);
  }
  const combined = parts.join('\n\n').trim() || (res.ok ? '(no output)' : `[exitCode: ${res.exitCode}]`);
  if (combined.length <= maxChars) return combined;
  const omitted = combined.length - maxChars;
  return `${combined.slice(0, Math.max(0, maxChars - 80))}\n... [truncated ${omitted} chars]`;
}

/** Builds the standard-looking VFS Code Mode `ModelTool` definitions and dispatcher. */
export function createVfsCodeTools(options: CreateVfsCodeToolsOptions): BuiltVfsCodeTools {
  const names = options.toolNames;
  const maxWriteBytes = options.maxWriteBytes ?? DEFAULT_MAX_WRITE_BYTES;

  const definitions: ModelTool[] = [
    {
      name: names.readFile,
      description:
        'Read a file from the virtual workspace (/ops/, /data/, /skills/, /context/, /artifacts/, /memory/, /scripts/, or /tmp/) with optional 1-indexed line slicing.',
      inputSchema: {
        type: 'object',
        required: ['path'],
        properties: {
          path: { type: 'string', description: 'Absolute VFS path (e.g. /ops/orders/types.d.ts or /tmp/reconcile.ts).' },
          startLine: { type: 'integer', minimum: 1, description: 'Optional 1-indexed start line (inclusive).' },
          endLine: { type: 'integer', minimum: 1, description: 'Optional 1-indexed end line (inclusive).' },
        },
      },
    },
    {
      name: names.writeFile,
      description:
        'Write or overwrite a UTF-8 file under /tmp/ in the virtual workspace (e.g. /tmp/reconcile.ts). Use this instead of bash heredocs for clean TypeScript authoring.',
      inputSchema: {
        type: 'object',
        required: ['path', 'content'],
        properties: {
          path: { type: 'string', description: 'Destination path under /tmp/ (e.g. /tmp/reconcile.ts).' },
          content: { type: 'string', description: 'Full UTF-8 file contents.' },
        },
      },
    },
    {
      name: names.editFile,
      description:
        'Apply a targeted exact search-and-replace edit to an existing file under /tmp/ without rewriting the entire file.',
      inputSchema: {
        type: 'object',
        required: ['path', 'oldText', 'newText'],
        properties: {
          path: { type: 'string', description: 'Existing file path under /tmp/.' },
          oldText: { type: 'string', description: 'Exact text snippet to find.' },
          newText: { type: 'string', description: 'Replacement text.' },
          replaceAll: { type: 'boolean', description: 'Replace every occurrence (defaults to false, requiring a unique match).' },
        },
      },
    },
    {
      name: names.runTs,
      description:
        'Compile and execute a TypeScript file under /tmp/ or /scripts/ (or inline code) inside the capability-isolated sandbox with live `api.<handle>(params)` and `vfs.*` bindings. Use checkOnly: true to verify syntax/imports before running.',
      inputSchema: {
        type: 'object',
        properties: {
          path: { type: 'string', description: 'Path to a saved TypeScript script under /tmp/ or /scripts/.' },
          code: { type: 'string', description: 'Inline TypeScript source to run (omit when running a saved file by path).' },
          args: { type: 'array', items: { type: 'string' }, description: 'Optional CLI arguments exposed as `args` inside the script.' },
          stdin: { type: 'string', description: 'Optional UTF-8 stdin exposed as `stdin` inside the script.' },
          checkOnly: { type: 'boolean', description: 'Compile/validate without executing.' },
          timeoutMs: { type: 'integer', minimum: 250, description: 'Optional execution timeout override in ms.' },
        },
      },
    },
  ];

  if (options.scripts) {
    definitions.push(
      {
        name: names.saveScript,
        description:
          'Persist a verified TypeScript script into durable /scripts/<slug>.ts so future runs and recurring jobs can reuse it. Compiles and validates before saving.',
        inputSchema: {
          type: 'object',
          required: ['slug', 'description'],
          properties: {
            slug: { type: 'string', description: 'Script slug (lowercase letters, digits, -, _, /; e.g. daily-reconcile or lib/format).' },
            path: { type: 'string', description: 'Source file path under /tmp/ to persist (either path or code is required).' },
            code: { type: 'string', description: 'Inline TypeScript source to persist (either path or code is required).' },
            description: { type: 'string', description: 'Concise description shown in /scripts/INDEX.tsv.' },
            usage: { type: 'string', description: 'Optional CLI usage hint (e.g. --since YYYY-MM-DD).' },
            expectedVersion: { type: 'integer', minimum: 0, description: 'Optional optimistic CAS version check.' },
          },
        },
      },
      {
        name: names.deleteScript,
        description: 'Delete a saved TypeScript script from durable /scripts/.',
        inputSchema: {
          type: 'object',
          required: ['slug'],
          properties: {
            slug: { type: 'string', description: 'Script slug to delete (e.g. daily-reconcile).' },
            expectedVersion: { type: 'integer', minimum: 1, description: 'Optional optimistic CAS version check.' },
          },
        },
      }
    );
  }

  const nameSet = new Set(definitions.map(d => d.name));

  const call = async (name: string, input: Readonly<Record<string, unknown>>): Promise<VfsToolCallResult> => {
    if (name === names.readFile) {
      const rawPath = typeof input.path === 'string' ? input.path : '';
      const norm = normalizeReadablePath(rawPath);
      if (!norm) {
        return { ok: false, text: `Invalid path: ${JSON.stringify(rawPath)}`, untrusted: false, exitCode: 1 };
      }
      if (norm.startsWith('/tmp/') && isSecretTmpPath(norm)) {
        return { ok: false, text: `EACCES: reading secret-like path "${norm}" is refused`, untrusted: false, exitCode: 1 };
      }
      const res = await options.readFile(norm);
      if (res.content === undefined) {
        return { ok: false, text: `ENOENT: file not found: ${norm}`, untrusted: res.untrusted, exitCode: 1 };
      }
      const lines = res.content.split('\n');
      const start =
        typeof input.startLine === 'number' && Number.isFinite(input.startLine)
          ? Math.max(1, Math.floor(input.startLine))
          : 1;
      const end =
        typeof input.endLine === 'number' && Number.isFinite(input.endLine)
          ? Math.min(lines.length, Math.max(start, Math.floor(input.endLine)))
          : lines.length;
      const sliced = lines
        .slice(start - 1, end)
        .map((line, idx) => `${start + idx}: ${line}`)
        .join('\n');
      const header = `File: ${norm} (lines ${start}-${end} of ${lines.length})\n`;
      const full = `${header}${sliced}`;
      const text =
        full.length <= options.maxOutputChars
          ? full
          : `${full.slice(0, Math.max(0, options.maxOutputChars - 80))}\n... [truncated ${full.length - options.maxOutputChars} chars; pass startLine/endLine to narrow]`;
      return { ok: true, text, untrusted: res.untrusted, exitCode: 0 };
    }

    if (name === names.writeFile) {
      const rawPath = typeof input.path === 'string' ? input.path : '';
      const norm = normalizeTmpPath(rawPath);
      if (!norm) {
        return {
          ok: false,
          text: `EROFS: ${names.writeFile} only writes under /tmp/ (got ${JSON.stringify(rawPath)})`,
          untrusted: false,
          exitCode: 1,
        };
      }
      if (isSecretTmpPath(norm)) {
        return {
          ok: false,
          text: `EACCES: writing secret-like path "${norm}" is refused`,
          untrusted: false,
          exitCode: 1,
        };
      }
      const content = typeof input.content === 'string' ? input.content : '';
      const bytes = byteLengthUtf8(content);
      if (bytes > maxWriteBytes) {
        return {
          ok: false,
          text: `EFBIG: "${norm}" (${bytes} bytes) exceeds max write size (${maxWriteBytes} bytes)`,
          untrusted: false,
          exitCode: 1,
        };
      }
      await options.writeTmpFile(norm, content);
      const lineCount = content.length === 0 ? 0 : content.split('\n').length;
      return {
        ok: true,
        text: `Wrote ${norm} (${bytes} bytes, ${lineCount} lines)`,
        untrusted: false,
        exitCode: 0,
        data: { path: norm, bytes, lines: lineCount },
      };
    }

    if (name === names.editFile) {
      const rawPath = typeof input.path === 'string' ? input.path : '';
      const norm = normalizeTmpPath(rawPath);
      if (!norm) {
        return {
          ok: false,
          text: `EROFS: ${names.editFile} only edits files under /tmp/ (got ${JSON.stringify(rawPath)})`,
          untrusted: false,
          exitCode: 1,
        };
      }
      if (isSecretTmpPath(norm)) {
        return {
          ok: false,
          text: `EACCES: editing secret-like path "${norm}" is refused`,
          untrusted: false,
          exitCode: 1,
        };
      }
      const oldText = typeof input.oldText === 'string' ? input.oldText : '';
      const newText = typeof input.newText === 'string' ? input.newText : '';
      if (!oldText) {
        return { ok: false, text: 'oldText must be a non-empty string', untrusted: false, exitCode: 1 };
      }
      const existing = await options.readFile(norm);
      if (existing.content === undefined) {
        return { ok: false, text: `ENOENT: file not found: ${norm}`, untrusted: existing.untrusted, exitCode: 1 };
      }
      const firstIdx = existing.content.indexOf(oldText);
      if (firstIdx < 0) {
        return {
          ok: false,
          text: `oldText not found in ${norm}; read the file first to verify exact text`,
          untrusted: existing.untrusted,
          exitCode: 1,
        };
      }
      const replaceAll = input.replaceAll === true;
      let updated: string;
      let count = 1;
      if (replaceAll) {
        const parts = existing.content.split(oldText);
        count = parts.length - 1;
        updated = parts.join(newText);
      } else {
        const secondIdx = existing.content.indexOf(oldText, firstIdx + oldText.length);
        if (secondIdx >= 0) {
          return {
            ok: false,
            text: `oldText matched multiple locations in ${norm}; provide more surrounding context or pass replaceAll: true`,
            untrusted: existing.untrusted,
            exitCode: 1,
          };
        }
        updated = `${existing.content.slice(0, firstIdx)}${newText}${existing.content.slice(firstIdx + oldText.length)}`;
      }
      const bytes = byteLengthUtf8(updated);
      if (bytes > maxWriteBytes) {
        return {
          ok: false,
          text: `EFBIG: edited "${norm}" (${bytes} bytes) exceeds max write size (${maxWriteBytes} bytes)`,
          untrusted: existing.untrusted,
          exitCode: 1,
        };
      }
      await options.writeTmpFile(norm, updated);
      return {
        ok: true,
        text: `Edited ${norm} (${count} replacement${count === 1 ? '' : 's'}, ${bytes} bytes)`,
        untrusted: existing.untrusted,
        exitCode: 0,
        data: { path: norm, replacements: count, bytes },
      };
    }

    if (name === names.runTs) {
      const args = Array.isArray(input.args) ? input.args.map(String) : undefined;
      const runResult = await options.runner.run({
        ...(typeof input.path === 'string' && input.path.trim() ? { path: input.path } : {}),
        ...(typeof input.code === 'string' && input.code.length > 0 ? { code: input.code } : {}),
        ...(args ? { args } : {}),
        ...(typeof input.stdin === 'string' ? { stdin: input.stdin } : {}),
        ...(input.checkOnly === true ? { checkOnly: true } : {}),
        ...(typeof input.timeoutMs === 'number' ? { timeoutMs: input.timeoutMs } : {}),
      });
      return {
        ok: runResult.ok,
        text: formatRunResultText(runResult, options.maxOutputChars),
        untrusted: runResult.untrusted,
        exitCode: runResult.exitCode,
        ...(runResult.confirmationRequired ? { confirmationRequired: runResult.confirmationRequired } : {}),
        data: runResult,
      };
    }

    if (name === names.saveScript && options.scripts) {
      try {
        const slug = validateScriptSlug(typeof input.slug === 'string' ? input.slug : '');
        const description = typeof input.description === 'string' ? input.description.trim() : '';
        if (!description) {
          return { ok: false, text: 'description is required when saving a script', untrusted: false, exitCode: 1 };
        }
        let code = typeof input.code === 'string' ? input.code : '';
        let sourceUntrusted = false;
        let checkEntryPath = `/scripts/${slug}.ts`;
        if (!code && typeof input.path === 'string' && input.path.trim()) {
          const norm = normalizeTmpPath(input.path);
          if (!norm) {
            return {
              ok: false,
              text: `path must point to a file under /tmp/ (got ${JSON.stringify(input.path)})`,
              untrusted: false,
              exitCode: 1,
            };
          }
          const loaded = await options.readFile(norm);
          if (loaded.content === undefined) {
            return { ok: false, text: `ENOENT: script source not found: ${norm}`, untrusted: loaded.untrusted, exitCode: 1 };
          }
          code = loaded.content;
          sourceUntrusted = loaded.untrusted;
          checkEntryPath = norm;
        }
        if (!code.trim()) {
          return { ok: false, text: 'either path (under /tmp/) or non-empty code is required', untrusted: sourceUntrusted, exitCode: 1 };
        }

        // Compile/syntax-check before persisting.
        const checked = await options.runner.check({ path: checkEntryPath, code });
        if (!checked.ok) {
          return {
            ok: false,
            text: `Refusing to save script "${slug}" due to compilation errors:\n${formatDiagnostics(checked.diagnostics)}`,
            untrusted: sourceUntrusted,
            exitCode: 1,
          };
        }

        await options.scripts.config.beforeMutate?.('save', slug);
        const saved = await options.scripts.config.store.save(options.scripts.config.scope, {
          slug,
          code,
          description,
          ...(typeof input.usage === 'string' && input.usage.trim() ? { usage: input.usage.trim() } : {}),
          ...(typeof input.expectedVersion === 'number' ? { expectedVersion: Math.floor(input.expectedVersion) } : {}),
          ...(options.scripts.config.runId !== undefined ? { updatedByRunId: options.scripts.config.runId } : {}),
          verified: true,
        });
        await options.scripts.mount.invalidate(slug);
        return {
          ok: true,
          text: JSON.stringify({
            saved: true,
            path: `/scripts/${saved.slug}.ts`,
            slug: saved.slug,
            version: saved.version,
            bytes: saved.bytes,
            verified: saved.verified === true,
          }),
          untrusted: sourceUntrusted,
          exitCode: 0,
          data: saved,
        };
      } catch (err) {
        if (err instanceof VfsScriptError) {
          return {
            ok: false,
            text: `${err.code}: ${err.message}`,
            untrusted: false,
            exitCode: err.status === 428 ? 2 : 1,
          };
        }
        return {
          ok: false,
          text: err instanceof Error ? err.message : String(err),
          untrusted: false,
          exitCode: 1,
        };
      }
    }

    if (name === names.deleteScript && options.scripts) {
      try {
        const slug = validateScriptSlug(typeof input.slug === 'string' ? input.slug : '');
        await options.scripts.config.beforeMutate?.('delete', slug);
        const deleted = await options.scripts.config.store.delete(options.scripts.config.scope, slug, {
          ...(typeof input.expectedVersion === 'number' ? { expectedVersion: Math.floor(input.expectedVersion) } : {}),
          ...(options.scripts.config.runId !== undefined ? { updatedByRunId: options.scripts.config.runId } : {}),
        });
        await options.scripts.mount.invalidate(slug);
        return {
          ok: true,
          text: JSON.stringify({ deleted, slug }),
          untrusted: false,
          exitCode: 0,
          data: { deleted, slug },
        };
      } catch (err) {
        if (err instanceof VfsScriptError) {
          return {
            ok: false,
            text: `${err.code}: ${err.message}`,
            untrusted: false,
            exitCode: err.status === 428 ? 2 : 1,
          };
        }
        return {
          ok: false,
          text: err instanceof Error ? err.message : String(err),
          untrusted: false,
          exitCode: 1,
        };
      }
    }

    return { ok: false, text: `Unknown VFS tool: ${name}`, untrusted: false, exitCode: 1 };
  };

  return { definitions, names: nameSet, call };
}

/**
 * Creates the composable `ts` virtual CLI command inside `just-bash` so models can also
 * execute TypeScript scripts inside bash pipelines (`cat /data/orders.jsonl | ts /tmp/agg.ts`).
 */
export function createTsCommand(
  runner: VfsCodeRunner,
  options: { readonly name?: string } = {}
): VfsVirtualCommand {
  const name = options.name ?? 'ts';
  const usageText = [
    `Usage: ${name} [/tmp/<script.ts> | /scripts/<slug>.ts] [args...]`,
    `       ${name} -e "<code>" [args...]`,
    `       ${name} --check </tmp/script.ts | /scripts/slug.ts>`,
    '',
    'Options:',
    '  -e, --eval <code>    Execute inline TypeScript code',
    '  --check              Compile/validate without executing',
    '  --timeout <ms>       Override execution timeout in ms',
    '  -h, --help           Show this help message',
  ].join('\n');

  return {
    name,
    description:
      'Execute a TypeScript script (/tmp/*.ts, /scripts/*.ts, or -e inline) in the capability-isolated sandbox with live `api.*` and `vfs.*` bindings.',
    usage: '[-e "<code>" | --check | /tmp/<script.ts> | /scripts/<slug>.ts] [args...]',
    execute: async (argv, ctx): Promise<VfsVirtualCommandResult> => {
      let evalCode: string | undefined;
      let scriptPath: string | undefined;
      let checkOnly = false;
      let timeoutMs: number | undefined;
      const scriptArgs: string[] = [];
      let parsingFlags = true;

      for (let i = 0; i < argv.length; i++) {
        const token = argv[i]!;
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
        if (token === '--check') {
          checkOnly = true;
          continue;
        }
        if (token === '-e' || token === '--eval' || token.startsWith('--eval=')) {
          const val = token.startsWith('--eval=') ? token.slice('--eval='.length) : argv[++i];
          if (val === undefined) {
            return { stdout: '', stderr: `${name}: flag ${token} requires a code string\n`, exitCode: 1 };
          }
          evalCode = val;
          parsingFlags = false;
          continue;
        }
        if (token === '--timeout' || token.startsWith('--timeout=')) {
          const raw = token.startsWith('--timeout=') ? token.slice('--timeout='.length) : argv[++i];
          const n = Number(raw);
          if (!raw || !Number.isFinite(n) || n < 250) {
            return { stdout: '', stderr: `${name}: invalid --timeout value ${JSON.stringify(raw)}\n`, exitCode: 1 };
          }
          timeoutMs = Math.floor(n);
          continue;
        }
        if (token.startsWith('-') && token.length > 1) {
          return { stdout: '', stderr: `${name}: unknown option ${JSON.stringify(token)}\n${usageText}\n`, exitCode: 1 };
        }
        scriptPath = token;
        parsingFlags = false;
      }

      if (!evalCode && !scriptPath) {
        return { stdout: '', stderr: `${name}: script path or -e "<code>" is required\n${usageText}\n`, exitCode: 1 };
      }

      const res = await runner.run({
        ...(scriptPath ? { path: scriptPath } : {}),
        ...(evalCode ? { code: evalCode } : {}),
        ...(scriptArgs.length > 0 ? { args: scriptArgs } : {}),
        ...(ctx.stdin ? { stdin: ctx.stdin } : {}),
        ...(checkOnly ? { checkOnly: true } : {}),
        ...(timeoutMs !== undefined ? { timeoutMs } : {}),
      });

      let stdout = res.stdout;
      if (res.ok && res.returnValue !== undefined && !stdout.trim()) {
        stdout =
          typeof res.returnValue === 'string'
            ? `${res.returnValue}\n`
            : `${JSON.stringify(res.returnValue)}\n`;
      }
      return {
        stdout,
        stderr: res.stderr,
        exitCode: res.exitCode,
        untrusted: res.untrusted,
      };
    },
  };
}
