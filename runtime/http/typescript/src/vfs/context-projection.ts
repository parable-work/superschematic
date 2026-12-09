// Read-only `/context/` virtual mount for `./vfs` sessions.
// Eliminates turn-1 boilerplate by surfacing task prompt, target records,
// run metadata, and caller-supplied app context documents under `/context/`.
// Zero `node:*` imports — compatible with Node, Bun, and Cloudflare Workers.
import { InMemoryFs, type FsStat, type InitialFiles } from 'just-bash/browser';
import { ReadOnlyFs } from './readonly-fs.js';

type ReadFileOpts = Parameters<ReadOnlyFs['readFile']>[1];

export interface VfsContextBudgetSnapshot {
  readonly elapsedSeconds?: number;
  readonly maxSeconds?: number;
  readonly remainingSeconds?: number;
  readonly turnsUsed?: number;
  readonly maxTurns?: number;
  readonly remainingTurns?: number;
  readonly inputTokens?: number;
  readonly outputTokens?: number;
  readonly pacing?: 'fast' | 'balanced' | 'thorough';
  readonly [k: string]: unknown;
}

export type VfsContextBudgetProvider =
  | VfsContextBudgetSnapshot
  | (() => VfsContextBudgetSnapshot | Promise<VfsContextBudgetSnapshot>);

export interface VfsContextTarget {
  readonly table: string;
  readonly key: string;
  readonly title?: string;
  readonly [k: string]: unknown;
}

export interface VfsContextRunMeta {
  readonly runId?: string;
  readonly agent?: string;
  readonly channel?: string;
  readonly timezone?: string;
  readonly limits?: Readonly<Record<string, unknown>>;
  readonly [k: string]: unknown;
}

export interface VfsContextConfig {
  /** Initial task prompt (and/or verbatim user request); mounted at `/context/task.md`. */
  readonly task?: string;
  /** Optional verbatim user request; combined cleanly into `/context/task.md` when provided. */
  readonly userRequest?: string;
  /** When true, reading `/context/task.md` marks the active `exec()` call as untrusted. */
  readonly untrustedTask?: boolean;
  /** Target records for this run; mounted at `/context/targets.json`. */
  readonly targets?: readonly VfsContextTarget[];
  /** Run metadata and limits; mounted at `/context/run.json`. */
  readonly run?: VfsContextRunMeta;
  /** Live or static resource budget snapshot; mounted at `/context/budget.json` and re-evaluated on every read when a function is provided. */
  readonly budget?: VfsContextBudgetProvider;
  /** Caller-supplied read-only context documents mounted at `/context/app/<safeName>.json`. */
  readonly app?: Readonly<Record<string, unknown>>;
  /** Optional hook fired on every read of `/context/task.md` (including cached re-reads). */
  readonly onTaskRead?: () => void;
  /** Optional custom EROFS write-refusal reason. */
  readonly readOnlyReason?: string;
}

export interface BuiltVfsContextFs {
  readonly fs: ReadOnlyFs;
  /** Sorted `/context/...` paths mounted for this session. */
  readonly advertisedPaths: readonly string[];
  /** Concise single-snippet summary of `/context/task.md` for `systemPrompt()`. */
  readonly taskPreview?: string;
  /** Mirrors `config.untrustedTask === true`. */
  readonly untrustedTask: boolean;
}

const DEFAULT_TASK_PREVIEW_MAX_CHARS = 280;

function normalizeMountPath(path: string): string {
  const parts = path.split('/').filter(seg => seg.length > 0 && seg !== '.');
  const out: string[] = [];
  for (const seg of parts) {
    if (seg === '..') out.pop();
    else out.push(seg);
  }
  return `/${out.join('/')}`;
}

function formatTaskMarkdown(task?: string, userRequest?: string): string | undefined {
  const cleanTask = task?.trim() ?? '';
  const cleanUserRequest = userRequest?.trim() ?? '';
  if (!cleanTask && !cleanUserRequest) return undefined;
  if (cleanTask && cleanUserRequest) {
    return `# Task\n\n${cleanTask}\n\n## User Request\n\n${cleanUserRequest}\n`;
  }
  if (cleanTask) {
    return `${cleanTask}\n`;
  }
  return `# User Request\n\n${cleanUserRequest}\n`;
}

function buildTaskPreview(markdown: string, maxChars = DEFAULT_TASK_PREVIEW_MAX_CHARS): string | undefined {
  const lines = markdown
    .split('\n')
    .map(l => l.trim())
    .filter(Boolean);
  if (lines.length === 0) return undefined;
  const bodyLines = lines.filter(l => !/^#{1,2}\s+(?:Task|User Request)$/iu.test(l));
  const chosen = bodyLines.length > 0 ? bodyLines : lines;
  const collapsed = chosen.join(' ').replace(/\s+/gu, ' ').trim();
  if (!collapsed) return undefined;
  if (collapsed.length <= maxChars) return collapsed;
  return `${collapsed.slice(0, Math.max(1, maxChars - 3)).trimEnd()}...`;
}

/**
 * Sanitizes an `/context/app/<key>` document key so it stays strictly inside
 * `/context/app/` as a single safe `.json` filename with no path traversal.
 * Returns `null` if the key has no safe characters left (e.g. `..`, `/`, `""`).
 */
export function sanitizeContextAppKey(rawKey: string): string | null {
  const trimmed = rawKey.trim().replace(/\0/gu, '');
  if (!trimmed) return null;
  const withoutExt = trimmed.replace(/\.json$/iu, '');
  if (!withoutExt) return null;
  const cleaned = withoutExt
    .replace(/\.\.+/gu, '_')
    .replace(/[^a-zA-Z0-9._-]+/gu, '_')
    .replace(/_+/gu, '_')
    .replace(/^[._-]+|[._-]+$/gu, '');
  if (!cleaned || cleaned === '.' || cleaned === '..') return null;
  return `${cleaned}.json`;
}

function isDirectCleanKey(rawKey: string, sanitizedFilename: string): boolean {
  const trimmed = rawKey.trim();
  const base = sanitizedFilename.slice(0, -'.json'.length);
  return trimmed === base || trimmed.toLowerCase() === sanitizedFilename.toLowerCase();
}

function stringifyJsonPretty(value: unknown): string {
  const serialized = value === undefined ? 'null' : JSON.stringify(value, null, 2);
  return `${serialized ?? 'null'}\n`;
}

const textEncoder = new TextEncoder();

class ContextFs extends ReadOnlyFs {
  constructor(
    inner: InMemoryFs,
    private readonly onTaskRead: (() => void) | undefined,
    private readonly budgetProvider: (() => VfsContextBudgetSnapshot | Promise<VfsContextBudgetSnapshot>) | undefined,
    reason: string
  ) {
    super(inner, reason);
  }

  private async renderLiveBudget(): Promise<string> {
    const snap = await this.budgetProvider!();
    return stringifyJsonPretty(snap);
  }

  override async readFile(path: string, options?: ReadFileOpts): Promise<string> {
    const norm = normalizeMountPath(path);
    if (norm === '/budget.json' && this.budgetProvider) {
      return this.renderLiveBudget();
    }
    const content = await super.readFile(path, options);
    if (norm === '/task.md') {
      this.onTaskRead?.();
    }
    return content;
  }

  override async readFileBuffer(path: string): Promise<Uint8Array> {
    const norm = normalizeMountPath(path);
    if (norm === '/budget.json' && this.budgetProvider) {
      return textEncoder.encode(await this.renderLiveBudget());
    }
    const buf = await super.readFileBuffer(path);
    if (norm === '/task.md') {
      this.onTaskRead?.();
    }
    return buf;
  }

  override async stat(path: string): Promise<FsStat> {
    const st = await super.stat(path);
    if (normalizeMountPath(path) === '/budget.json' && this.budgetProvider) {
      const bytes = textEncoder.encode(await this.renderLiveBudget());
      return { ...st, size: bytes.byteLength };
    }
    return st;
  }

  override async lstat(path: string): Promise<FsStat> {
    const st = await super.lstat(path);
    if (normalizeMountPath(path) === '/budget.json' && this.budgetProvider) {
      const bytes = textEncoder.encode(await this.renderLiveBudget());
      return { ...st, size: bytes.byteLength };
    }
    return st;
  }
}

/**
 * Builds a read-only `/context/` virtual filesystem containing run task context,
 * target records, run metadata, and caller-supplied app context JSON documents.
 */
export function createVfsContextFs(config: VfsContextConfig): BuiltVfsContextFs {
  const files: InitialFiles = {};
  const advertisedPaths: string[] = [];

  const taskMd = formatTaskMarkdown(config.task, config.userRequest);
  let taskPreview: string | undefined;
  if (taskMd !== undefined) {
    files['/task.md'] = taskMd;
    advertisedPaths.push('/context/task.md');
    taskPreview = buildTaskPreview(taskMd);
  }

  if (config.targets !== undefined) {
    files['/targets.json'] = stringifyJsonPretty(config.targets);
    advertisedPaths.push('/context/targets.json');
  }

  if (config.run !== undefined) {
    files['/run.json'] = stringifyJsonPretty(config.run);
    advertisedPaths.push('/context/run.json');
  }

  const budgetProvider = typeof config.budget === 'function' ? config.budget : undefined;
  if (config.budget !== undefined) {
    files['/budget.json'] = budgetProvider ? '{}\n' : stringifyJsonPretty(config.budget);
    advertisedPaths.push('/context/budget.json');
  }

  if (config.app !== undefined) {
    const entries = Object.entries(config.app)
      .map(([rawKey, value]) => ({ rawKey, value, safe: sanitizeContextAppKey(rawKey) }))
      .filter((e): e is { rawKey: string; value: unknown; safe: string } => e.safe !== null)
      .sort((a, b) => {
        // Give direct clean keys precedence over sanitized keys on name collision, then sort deterministically.
        const aClean = isDirectCleanKey(a.rawKey, a.safe) ? 0 : 1;
        const bClean = isDirectCleanKey(b.rawKey, b.safe) ? 0 : 1;
        if (aClean !== bClean) return aClean - bClean;
        return a.rawKey.localeCompare(b.rawKey);
      });

    const usedNames = new Set<string>();
    const appPaths: string[] = [];
    for (const entry of entries) {
      let filename = entry.safe;
      if (usedNames.has(filename)) {
        const stem = filename.slice(0, -'.json'.length);
        let suffix = 2;
        while (usedNames.has(`${stem}_${suffix}.json`)) suffix++;
        filename = `${stem}_${suffix}.json`;
      }
      usedNames.add(filename);
      const mountPath = `/app/${filename}`;
      files[mountPath] = stringifyJsonPretty(entry.value);
      appPaths.push(`/context${mountPath}`);
    }
    appPaths.sort();
    advertisedPaths.push(...appPaths);
  }

  const mem = new InMemoryFs(files);
  const fs = new ContextFs(
    mem,
    config.onTaskRead,
    budgetProvider,
    config.readOnlyReason ?? '/context is read-only run context; use /tmp for scratch files'
  );

  return {
    fs,
    advertisedPaths,
    ...(taskPreview !== undefined ? { taskPreview } : {}),
    untrustedTask: config.untrustedTask === true,
  };
}
