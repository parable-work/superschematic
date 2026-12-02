// Generic, declarative, lazy, principal-scoped `/data` virtual filesystem
// backed strictly by an McpToolSet.
//
// Security invariant: every tool-backed mount checks `toolsByName.has(tool)`
// before registration and routes reads through `toolSet.call(tool, args)`.
// Unauthorized tools disappear from `/data` entirely, and every read obeys the
// server's RBAC, row-level @audience, Grant reach, and sealed-field rules.
// Zero backing calls execute at mount time; each file is fetched lazily on
// first access and cached for the lifetime of the session.
import type { IFileSystem, InitialFiles } from 'just-bash/browser';
import type { McpTool, McpToolSet } from '../mcp.js';
import { DynamicLazyFs, type DynamicFileRule } from './readonly-fs.js';

const textEncoder = new TextEncoder();

export interface VfsDataReadRecord {
  readonly path: string;
  readonly tool: string;
  readonly durationMs: number;
  readonly bytes: number;
  readonly rows?: number;
  readonly ok: boolean;
  readonly error?: string;
}

export interface VfsJsonBinding {
  readonly kind: 'json';
  /** Mount-relative path starting with `/` (e.g. `/metrics.json`, mounted at `/data/metrics.json`). */
  readonly path: string;
  /** Backing MCP tool handle. Skipped automatically if not in caller's authorized tool set. */
  readonly tool: string;
  readonly args?: Readonly<Record<string, unknown>>;
  readonly pretty?: boolean;
  readonly transform?: (result: unknown) => unknown;
  readonly advertise?: boolean;
}

export interface VfsJsonlBinding {
  readonly kind: 'jsonl';
  /** Mount-relative path starting with `/` (e.g. `/orders.jsonl`, mounted at `/data/orders.jsonl`). */
  readonly path: string;
  /** Backing MCP tool handle. Skipped automatically if not in caller's authorized tool set. */
  readonly tool: string;
  readonly args?: Readonly<Record<string, unknown>>;
  /** Pagination protocol: `'cursor'` (cursor/next), `'page'` (1-based page/total), or `'none'`. Defaults to `'cursor'`. */
  readonly pagination?: 'cursor' | 'page' | 'none';
  /** Parameter name for page size (`'limit'` or `'pageSize'`). Omit to skip passing a limit param. */
  readonly limitParam?: string | null;
  readonly pageSize?: number;
  readonly maxPages?: number;
  readonly maxItems?: number;
  readonly itemTransform?: (item: unknown) => unknown;
  readonly advertise?: boolean;
}

export interface VfsPatternBinding {
  readonly kind: 'pattern';
  /** Regex matched against mount-relative paths (e.g. `/^\/events\/(\d{4}-\d{2})\.jsonl$/u`). */
  readonly pattern: RegExp;
  /** Human-readable path description advertised in `/data/README.md` and `systemPrompt()`. */
  readonly advertisedPath: string;
  /** Backing MCP tool handle. Skipped automatically if not in caller's authorized tool set. */
  readonly tool: string;
  readonly format: 'json' | 'jsonl';
  /** Maps regex capture groups to tool arguments; return `null` to report ENOENT for invalid paths. */
  readonly resolveArgs: (match: RegExpMatchArray, normalizedPath: string) => Record<string, unknown> | null;
  /** Optional mount-relative paths pre-registered so `ls` discovers them lazily before read. */
  readonly prelistedPaths?: readonly string[];
  readonly pretty?: boolean;
  readonly pagination?: 'cursor' | 'page' | 'none';
  readonly limitParam?: string | null;
  readonly pageSize?: number;
  readonly maxPages?: number;
  readonly maxItems?: number;
  readonly itemTransform?: (item: unknown) => unknown;
  readonly transform?: (result: unknown) => unknown;
  /** Optional index/README file mounted alongside the pattern directory. */
  readonly readme?: { readonly path: string; readonly content: string };
}

export interface VfsStaticBinding {
  readonly kind: 'static';
  readonly path: string;
  readonly content: string;
  readonly advertise?: boolean;
}

export interface VfsLoaderBinding {
  readonly kind: 'loader';
  readonly path: string;
  /** Label recorded in `onDataRead` telemetry. */
  readonly toolLabel: string;
  readonly load: () => Promise<string | { readonly content: string; readonly rows?: number }>;
  readonly advertise?: boolean;
}

export type VfsDataBinding =
  | VfsJsonBinding
  | VfsJsonlBinding
  | VfsPatternBinding
  | VfsStaticBinding
  | VfsLoaderBinding;

export interface InferDataBindingsOptions {
  /** Tool handles to exclude from auto-projection. */
  readonly excludeTools?: ReadonlySet<string> | readonly string[];
  /** Maximum number of auto-projected files (defaults to 40). */
  readonly maxBindings?: number;
  /** Default page size for auto-projected list endpoints (defaults to 200). */
  readonly pageSize?: number;
  /** Maximum items fetched per auto-projected JSONL file (defaults to 500). */
  readonly maxItems?: number;
  /** Maximum pages fetched per auto-projected JSONL file (defaults to 5). */
  readonly maxPages?: number;
}

export interface CreateVfsDataFsOptions {
  readonly toolSet: McpToolSet;
  readonly toolsByName: ReadonlyMap<string, McpTool>;
  /** Declarative bindings to mount under `/data`. */
  readonly bindings: readonly VfsDataBinding[];
  /** Optional argument normalizer invoked before `toolSet.call`. */
  readonly normalizeArgs?: (name: string, args: Record<string, unknown>) => Record<string, unknown>;
  /** Optional result enricher invoked after `toolSet.call`. */
  readonly enrichResult?: (name: string, normalizedArgs: Record<string, unknown>, result: unknown) => unknown;
  /** Optional custom `/data/README.md` content. */
  readonly readme?: string;
  /** Optional read-only write-refusal reason surfaced in EROFS errors. */
  readonly readOnlyReason?: string;
  /** Optional telemetry callback fired whenever a lazy file executes its backing fetch. */
  readonly onDataRead?: (record: VfsDataReadRecord) => void;
}

export interface BuiltVfsDataFs {
  readonly fs: IFileSystem;
  /** Sorted list of advertised `/data/...` paths visible to this principal. */
  readonly advertisedPaths: readonly string[];
}

const DEFAULT_MAX_PAGES = 5;
const DEFAULT_MAX_ITEMS = 500;
const DEFAULT_PAGE_SIZE = 200;

function ensureLeadingSlash(path: string): string {
  return path.startsWith('/') ? path : `/${path}`;
}

function byteLengthUtf8(text: string): number {
  return textEncoder.encode(text).byteLength;
}

function extractItems(result: unknown): { items: unknown[]; next: string | null; total?: number } {
  if (Array.isArray(result)) return { items: result, next: null, total: result.length };
  if (result && typeof result === 'object') {
    const obj = result as Record<string, unknown>;
    const next = typeof obj.next === 'string' && obj.next ? obj.next : null;
    const total = typeof obj.total === 'number' ? obj.total : undefined;
    if (Array.isArray(obj.items)) {
      return { items: obj.items, next, ...(total !== undefined ? { total } : {}) };
    }
    if (Array.isArray(obj.rows)) {
      return { items: obj.rows, next, ...(total !== undefined ? { total } : {}) };
    }
  }
  return { items: [], next: null };
}

function toJsonl(items: readonly unknown[]): string {
  if (items.length === 0) return '';
  return `${items.map(item => JSON.stringify(item)).join('\n')}\n`;
}

/**
 * Automatically infers lazy `/data` bindings from a caller's read-only MCP tool catalog.
 *
 * Any read-only tool (`annotations.readOnlyHint === true`) with zero required parameters:
 * - `list_<name>` -> `/<kebab-name>.jsonl` (cursor- or page-paginated JSONL)
 * - `get_<name>`  -> `/<kebab-name>.json` (lazy JSON snapshot)
 */
export function inferDataBindings(
  tools: readonly McpTool[],
  options: InferDataBindingsOptions = {}
): readonly VfsDataBinding[] {
  const excluded = new Set(options.excludeTools ?? []);
  const maxBindings = options.maxBindings ?? 40;
  const pageSize = options.pageSize ?? DEFAULT_PAGE_SIZE;
  const maxItems = options.maxItems ?? DEFAULT_MAX_ITEMS;
  const maxPages = options.maxPages ?? DEFAULT_MAX_PAGES;

  const seenPaths = new Set<string>();
  const bindings: VfsDataBinding[] = [];
  const sorted = [...tools].sort((a, b) => a.name.localeCompare(b.name));

  for (const tool of sorted) {
    if (bindings.length >= maxBindings) break;
    if (excluded.has(tool.name)) continue;
    const annotations = tool.annotations as { readOnlyHint?: boolean } | undefined;
    if (annotations?.readOnlyHint !== true) continue;

    const schema = (tool.inputSchema && typeof tool.inputSchema === 'object' ? tool.inputSchema : {}) as {
      properties?: Record<string, unknown>;
      required?: string[];
    };
    const required = (schema.required ?? []).filter(k => k !== 'confirmationToken');
    if (required.length > 0) continue;

    const props = schema.properties ?? {};
    if (tool.name.startsWith('list_')) {
      const slug = tool.name.slice('list_'.length).replace(/_/gu, '-');
      if (!slug) continue;
      const path = `/${slug}.jsonl`;
      if (seenPaths.has(path)) continue;
      seenPaths.add(path);

      const hasCursor = 'cursor' in props;
      const hasPage = 'page' in props;
      const limitParam = 'pageSize' in props ? 'pageSize' : 'limit' in props ? 'limit' : null;
      const limitProp = limitParam ? (props[limitParam] as { maximum?: unknown } | undefined) : undefined;
      const clampedPageSize =
        typeof limitProp?.maximum === 'number' && limitProp.maximum > 0
          ? Math.min(pageSize, Math.floor(limitProp.maximum))
          : pageSize;
      const pagination: 'cursor' | 'page' | 'none' = hasCursor ? 'cursor' : hasPage ? 'page' : 'none';
      bindings.push({
        kind: 'jsonl',
        path,
        tool: tool.name,
        pagination,
        limitParam,
        pageSize: clampedPageSize,
        maxPages,
        maxItems,
      });
    } else if (tool.name.startsWith('get_')) {
      const slug = tool.name.slice('get_'.length).replace(/_/gu, '-');
      if (!slug) continue;
      const path = `/${slug}.json`;
      if (seenPaths.has(path)) continue;
      seenPaths.add(path);

      bindings.push({
        kind: 'json',
        path,
        tool: tool.name,
        pretty: true,
      });
    }
  }

  return bindings;
}

/** Builds a lazy, read-only, caller-scoped `/data` IFileSystem from declarative bindings. */
export function createVfsDataFs(options: CreateVfsDataFsOptions): BuiltVfsDataFs {
  const { toolSet, toolsByName } = options;

  const callTool = async (name: string, rawArgs: Record<string, unknown>): Promise<unknown> => {
    const normalized = options.normalizeArgs ? options.normalizeArgs(name, rawArgs) : rawArgs;
    const outcome = await toolSet.call(name, normalized);
    if ('problem' in outcome) {
      throw new Error(`HTTP ${outcome.problem.status}: ${outcome.problem.detail || outcome.problem.title}`);
    }
    if ('result' in outcome) {
      return options.enrichResult ? options.enrichResult(name, normalized, outcome.result) : outcome.result;
    }
    return { content: outcome.content };
  };

  const tracked = (
    mountPath: string,
    tool: string,
    loader: () => Promise<{ content: string; rows?: number }>
  ): (() => Promise<string>) => {
    return async () => {
      const startedAt = Date.now();
      try {
        const { content, rows } = await loader();
        options.onDataRead?.({
          path: `/data${mountPath}`,
          tool,
          durationMs: Date.now() - startedAt,
          bytes: byteLengthUtf8(content),
          ...(rows !== undefined ? { rows } : {}),
          ok: true,
        });
        return content;
      } catch (err) {
        const msg = err instanceof Error ? err.message : String(err);
        options.onDataRead?.({
          path: `/data${mountPath}`,
          tool,
          durationMs: Date.now() - startedAt,
          bytes: 0,
          ok: false,
          error: msg,
        });
        throw err;
      }
    };
  };

  const fetchJson = async (
    tool: string,
    args: Record<string, unknown>,
    pretty: boolean,
    transform?: (res: unknown) => unknown
  ): Promise<{ content: string; rows?: number }> => {
    const raw = await callTool(tool, args);
    const data = transform ? transform(raw) : raw;
    const rows = Array.isArray(data) ? data.length : undefined;
    const content = `${pretty ? JSON.stringify(data, null, 2) : JSON.stringify(data)}\n`;
    return { content, ...(rows !== undefined ? { rows } : {}) };
  };

  const fetchJsonl = async (
    tool: string,
    baseArgs: Record<string, unknown>,
    cfg: {
      readonly pagination: 'cursor' | 'page' | 'none';
      readonly limitParam: string | null;
      readonly pageSize: number;
      readonly maxPages: number;
      readonly maxItems: number;
      readonly itemTransform?: (item: unknown) => unknown;
    }
  ): Promise<{ content: string; rows: number }> => {
    const all: unknown[] = [];
    const pushItems = (items: readonly unknown[]) => {
      for (const item of items) {
        if (all.length >= cfg.maxItems) break;
        all.push(cfg.itemTransform ? cfg.itemTransform(item) : item);
      }
    };

    if (cfg.pagination === 'none') {
      const res = await callTool(tool, {
        ...baseArgs,
        ...(cfg.limitParam ? { [cfg.limitParam]: cfg.pageSize } : {}),
      });
      pushItems(extractItems(res).items);
      return { content: toJsonl(all), rows: all.length };
    }

    if (cfg.pagination === 'page') {
      for (let page = 1; page <= cfg.maxPages && all.length < cfg.maxItems; page++) {
        const res = await callTool(tool, {
          ...baseArgs,
          page,
          ...(cfg.limitParam ? { [cfg.limitParam]: cfg.pageSize } : {}),
        });
        const { items, total } = extractItems(res);
        pushItems(items);
        if (items.length < cfg.pageSize || (total !== undefined && all.length >= total)) break;
      }
      return { content: toJsonl(all), rows: all.length };
    }

    let cursor: string | null = null;
    for (let pages = 0; pages < cfg.maxPages && all.length < cfg.maxItems; pages++) {
      const res = await callTool(tool, {
        ...baseArgs,
        ...(cfg.limitParam ? { [cfg.limitParam]: cfg.pageSize } : {}),
        ...(cursor ? { cursor } : {}),
      });
      const { items, next } = extractItems(res);
      pushItems(items);
      if (!next || items.length === 0) break;
      cursor = next;
    }
    return { content: toJsonl(all), rows: all.length };
  };

  const initialFiles: InitialFiles = {};
  const dynamicRules: DynamicFileRule[] = [];
  const advertised: string[] = [];

  const register = (mountPath: string, entry: InitialFiles[string], advertise = true) => {
    const norm = ensureLeadingSlash(mountPath);
    initialFiles[norm] = entry;
    if (advertise) advertised.push(`/data${norm}`);
  };

  for (const binding of options.bindings) {
    if (binding.kind === 'static') {
      register(binding.path, binding.content, binding.advertise ?? true);
      continue;
    }

    if (binding.kind === 'loader') {
      const norm = ensureLeadingSlash(binding.path);
      register(
        norm,
        tracked(norm, binding.toolLabel, async () => {
          const out = await binding.load();
          return typeof out === 'string' ? { content: out } : out;
        }),
        binding.advertise ?? true
      );
      continue;
    }

    // Security invariant: never mount files for tools the caller cannot invoke.
    if (!toolsByName.has(binding.tool)) continue;

    if (binding.kind === 'json') {
      const norm = ensureLeadingSlash(binding.path);
      register(
        norm,
        tracked(norm, binding.tool, () =>
          fetchJson(binding.tool, { ...(binding.args ?? {}) }, binding.pretty ?? true, binding.transform)
        ),
        binding.advertise ?? true
      );
      continue;
    }

    if (binding.kind === 'jsonl') {
      const norm = ensureLeadingSlash(binding.path);
      const limitParam = binding.limitParam === undefined ? 'limit' : binding.limitParam;
      register(
        norm,
        tracked(norm, binding.tool, () =>
          fetchJsonl(binding.tool, { ...(binding.args ?? {}) }, {
            pagination: binding.pagination ?? 'cursor',
            limitParam,
            pageSize: binding.pageSize ?? DEFAULT_PAGE_SIZE,
            maxPages: binding.maxPages ?? DEFAULT_MAX_PAGES,
            maxItems: binding.maxItems ?? DEFAULT_MAX_ITEMS,
            ...(binding.itemTransform ? { itemTransform: binding.itemTransform } : {}),
          })
        ),
        binding.advertise ?? true
      );
      continue;
    }

    if (binding.kind === 'pattern') {
      const limitParam = binding.limitParam === undefined ? 'limit' : binding.limitParam;
      const loadMatch = async (match: RegExpMatchArray, normPath: string): Promise<string | null> => {
        const resolvedArgs = binding.resolveArgs(match, normPath);
        if (!resolvedArgs) return null;
        const loader = tracked(normPath, binding.tool, () =>
          binding.format === 'json'
            ? fetchJson(binding.tool, resolvedArgs, binding.pretty ?? true, binding.transform)
            : fetchJsonl(binding.tool, resolvedArgs, {
                pagination: binding.pagination ?? 'page',
                limitParam,
                pageSize: binding.pageSize ?? DEFAULT_PAGE_SIZE,
                maxPages: binding.maxPages ?? DEFAULT_MAX_PAGES,
                maxItems: binding.maxItems ?? DEFAULT_MAX_ITEMS,
                ...(binding.itemTransform ? { itemTransform: binding.itemTransform } : {}),
              })
        );
        return loader();
      };

      if (binding.readme) {
        register(binding.readme.path, binding.readme.content, false);
      }

      for (const rawPrelisted of binding.prelistedPaths ?? []) {
        const norm = ensureLeadingSlash(rawPrelisted);
        const match = binding.pattern.exec(norm);
        if (!match) continue;
        register(
          norm,
          async () => {
            const content = await loadMatch(match, norm);
            return content ?? '';
          },
          false
        );
      }

      advertised.push(
        binding.advertisedPath.startsWith('/data')
          ? binding.advertisedPath
          : `/data${ensureLeadingSlash(binding.advertisedPath)}`
      );

      dynamicRules.push({
        pattern: binding.pattern,
        load: (match, normPath) => loadMatch(match, normPath),
      });
    }
  }

  const readmeContent =
    options.readme ??
    [
      '# /data — Live Authorized Data Projection (Read-Only, Lazy)',
      '',
      'Files here are fetched lazily on first read through your authorized session (RBAC, row-level access, and field redaction enforced) and cached for this session.',
      'JSONL files hold one JSON object per line — pipe into `jq -s` for grouping/sums or `grep -i` for instant search.',
      'Note: `just-bash` `jq` does not support `--slurpfile`; run `jq -s` per file and inspect small JSON snapshots raw before projecting fields.',
      '',
      '## Available Files',
      ...(advertised.length > 0 ? advertised.map(p => `- \`${p}\``) : ['_(no `/data` snapshots available for this principal)_']),
      '',
    ].join('\n');
  register('/README.md', readmeContent, false);

  const fs = new DynamicLazyFs(
    initialFiles,
    dynamicRules,
    options.readOnlyReason ?? '/data is a read-only live projection; use the api command for writes or /tmp for scratch files'
  );

  return { fs, advertisedPaths: advertised };
}
