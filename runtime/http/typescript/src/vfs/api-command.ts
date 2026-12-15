// Custom `api` command for just-bash wired directly into an McpToolSet.
// Supports:
//   api list [query]
//   api help <handle>
//   api <handle> '{"arg":"val"}'
//   api <handle> --arg val --flag --no-flag --items a,b
//   api <handle> --fields id,customer.name --compact
//   api <handle> --count
//   api call <handle> ...
//   echo '{"arg":"val"}' | api <handle>
//
// Preserves RBAC, row-level @audience, Grant reach, input validation,
// @autonomy gates, and HTTP 428 confirmation_required / approval_required
// (exiting with code 2 and structured JSON on stdout).
import { defineCommand, type CustomCommand } from 'just-bash/browser';
import type { McpTool, McpToolSet } from '../mcp.js';
import { formatToolManPage, summarizeToolParams, type ProjectedOps } from './ops-projection.js';

export interface ApiPresentationOptions {
  /** Projected field paths (top-level or dotted nested paths, e.g. `id`, `customer.name`). */
  readonly fields?: readonly string[];
  /** Return only the count of items (plus `total` when present on an envelope). */
  readonly count?: boolean;
  /** Emit compact JSONL (one JSON object per line) for arrays/envelopes, or compact single-line JSON for objects. */
  readonly compact?: boolean;
}

export type ExtractApiPresentationResult =
  | {
      readonly ok: true;
      readonly argv: string[];
      readonly options: ApiPresentationOptions;
    }
  | {
      readonly ok: false;
      readonly error: string;
    };

export interface ApiOutputFormatResult {
  /** Transformed payload (projected object/array/envelope, count summary, or original payload). */
  readonly value: unknown;
  /** Formatted stdout text (JSON or JSONL when `compact` is enabled on arrays/envelopes). */
  readonly stdout: string;
}

const ENVELOPE_ARRAY_KEYS = ['items', 'data', 'results', 'records', 'rows'] as const;
const BLOCKED_PATH_SEGMENTS = new Set(['__proto__', 'constructor', 'prototype']);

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
  readonly call: (args: Readonly<Record<string, unknown>>) => Promise<unknown>;
}

/** Structured RFC 9457-style problem error a `VfsExtraApiTool` may throw (e.g. HTTP 428 approval/confirmation or 403 gate denial). */
export class VfsExtraToolProblemError extends Error {
  readonly problem: Readonly<Record<string, unknown>> & {
    readonly status: number;
    readonly title: string;
    readonly detail?: string;
    readonly code?: string;
    readonly approval?: string;
  };

  constructor(
    problem: Readonly<Record<string, unknown>> & {
      readonly status: number;
      readonly title: string;
      readonly detail?: string;
      readonly code?: string;
      readonly approval?: string;
    }
  ) {
    super(problem.detail || problem.title || `HTTP ${problem.status}`);
    this.name = 'VfsExtraToolProblemError';
    this.problem = problem;
  }
}

export interface ApiCommandOptions {
  /** Backing caller-scoped MCP tool set. */
  readonly toolSet: McpToolSet;
  /** Caller-visible tools indexed by handle. */
  readonly toolsByName: ReadonlyMap<string, McpTool>;
  /** Projected `/ops` metadata (for `api list` and `api help`). */
  readonly ops: ProjectedOps;
  /** Optional non-MCP helper tools exposed alongside the MCP catalog. */
  readonly extraTools?: ReadonlyMap<string, VfsExtraApiTool>;
  /** Optional argument normalizer before invoking `toolSet.call` (e.g. default parameters). */
  readonly normalizeArgs?: (name: string, args: Record<string, unknown>) => Record<string, unknown>;
  /** Optional result enricher after invoking `toolSet.call` (e.g. attaching relative URLs). */
  readonly enrichResult?: (name: string, normalizedArgs: Record<string, unknown>, result: unknown) => unknown;
  /** Optional telemetry hook fired on every invocation. */
  readonly onCall?: (record: VfsApiCallRecord) => void;
  /** CLI command name (defaults to `api`). */
  readonly commandName?: string;
}

type JsonSchemaObj = {
  type?: string | string[];
  properties?: Record<string, JsonSchemaObj>;
  items?: JsonSchemaObj;
};

function kebabToCamel(s: string): string {
  return s.replace(/-([a-zA-Z0-9])/gu, (_, ch: string) => ch.toUpperCase());
}

function resolvePropName(rawFlag: string, props: Record<string, JsonSchemaObj>): string {
  if (rawFlag in props) return rawFlag;
  const camel = kebabToCamel(rawFlag);
  if (camel in props) return camel;
  const snake = rawFlag.replace(/-/gu, '_');
  if (snake in props) return snake;
  const lowerMap = new Map(Object.keys(props).map(k => [k.toLowerCase(), k]));
  return lowerMap.get(camel.toLowerCase()) ?? lowerMap.get(rawFlag.toLowerCase()) ?? camel;
}

function primaryType(schema: JsonSchemaObj | undefined): string | null {
  if (!schema) return null;
  if (Array.isArray(schema.type)) {
    const nonNull = schema.type.find(t => t !== 'null');
    return nonNull ?? null;
  }
  return typeof schema.type === 'string' ? schema.type : null;
}

function coerceScalar(raw: string, schema: JsonSchemaObj | undefined): unknown {
  if (raw === 'null') return null;
  const typ = primaryType(schema);
  if (typ === 'boolean') {
    if (raw === 'true' || raw === '1' || raw === 'yes') return true;
    if (raw === 'false' || raw === '0' || raw === 'no') return false;
  }
  if (typ === 'integer' || typ === 'number') {
    const n = Number(raw);
    if (Number.isFinite(n)) return n;
  }
  if (typ === 'object' || (!typ && (raw.startsWith('{') || raw.startsWith('[')))) {
    try {
      return JSON.parse(raw);
    } catch {
      return raw;
    }
  }
  if (typ === 'array') {
    if (raw.startsWith('[')) {
      try {
        const parsed = JSON.parse(raw);
        if (Array.isArray(parsed)) return parsed;
      } catch {
        // Fall through to comma-separated list parsing.
      }
    }
    return raw
      .split(',')
      .map(part => part.trim())
      .filter(Boolean)
      .map(part => coerceScalar(part, schema?.items));
  }
  return raw;
}

/**
 * Parses `api <handle> ...` CLI arguments into a JSON object matching the tool's inputSchema.
 * Accepts a JSON object argument, piped stdin JSON, POSIX `--flag value`, `--flag=value`,
 * `--bool-flag`, `--no-bool-flag`, negative integers, and comma-separated or repeated array flags.
 */
export function parseApiCliArgs(
  argv: readonly string[],
  stdin: string,
  inputSchema: unknown
): { ok: true; args: Record<string, unknown> } | { ok: false; error: string } {
  const schemaObj = (inputSchema && typeof inputSchema === 'object' ? inputSchema : {}) as JsonSchemaObj;
  const props = schemaObj.properties ?? {};

  const trimmedStdin = stdin.trim();
  if (argv.length === 0) {
    if (!trimmedStdin) return { ok: true, args: {} };
    try {
      const parsed = JSON.parse(trimmedStdin);
      if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
        return { ok: false, error: 'stdin must be a JSON object' };
      }
      return { ok: true, args: parsed as Record<string, unknown> };
    } catch (err) {
      return { ok: false, error: `invalid JSON on stdin: ${err instanceof Error ? err.message : String(err)}` };
    }
  }

  const out: Record<string, unknown> = {};
  let i = 0;
  if (argv[0]!.trim().startsWith('{')) {
    try {
      const parsed = JSON.parse(argv[0]!);
      if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
        return { ok: false, error: 'JSON argument must be an object' };
      }
      Object.assign(out, parsed as Record<string, unknown>);
      i = 1;
    } catch (err) {
      return { ok: false, error: `invalid JSON argument: ${err instanceof Error ? err.message : String(err)}` };
    }
  } else if (trimmedStdin.startsWith('{')) {
    try {
      const parsed = JSON.parse(trimmedStdin);
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        Object.assign(out, parsed as Record<string, unknown>);
      }
    } catch {
      // Ignore non-JSON stdin when explicit flags were passed.
    }
  }

  for (; i < argv.length; i++) {
    const token = argv[i]!;
    if (!token.startsWith('--')) {
      return {
        ok: false,
        error: `unexpected positional argument ${JSON.stringify(token)}; pass --flag value or a JSON object`,
      };
    }
    const body = token.slice(2);
    if (!body) continue;

    const eqIdx = body.indexOf('=');
    const rawKey = eqIdx >= 0 ? body.slice(0, eqIdx) : body;
    const inlineVal = eqIdx >= 0 ? body.slice(eqIdx + 1) : undefined;

    if (inlineVal === undefined && rawKey.startsWith('no-')) {
      const candidate = resolvePropName(rawKey.slice(3), props);
      if (primaryType(props[candidate]) === 'boolean') {
        out[candidate] = false;
        continue;
      }
    }

    const propKey = resolvePropName(rawKey, props);
    const propSchema = props[propKey];
    const pType = primaryType(propSchema);

    let rawVal: string | undefined = inlineVal;
    if (rawVal === undefined) {
      const next = argv[i + 1];
      if (pType === 'boolean' && (next === undefined || (next.startsWith('--') && !/^-\d/u.test(next)))) {
        out[propKey] = true;
        continue;
      }
      if (next === undefined) {
        return { ok: false, error: `flag --${rawKey} requires a value` };
      }
      rawVal = next;
      i++;
    }

    const coerced = coerceScalar(rawVal, propSchema);
    if (pType === 'array') {
      const incoming = Array.isArray(coerced) ? coerced : coerced === null ? null : [coerced];
      if (incoming === null) {
        out[propKey] = null;
      } else if (Array.isArray(out[propKey])) {
        (out[propKey] as unknown[]).push(...incoming);
      } else {
        out[propKey] = incoming;
      }
    } else {
      out[propKey] = coerced;
    }
  }

  return { ok: true, args: out };
}

function isPlainObject(val: unknown): val is Record<string, unknown> {
  return val !== null && typeof val === 'object' && !Array.isArray(val);
}

function hasOwn(obj: Record<string, unknown>, key: string): boolean {
  return Object.prototype.hasOwnProperty.call(obj, key);
}

function findEnvelopeArrayKey(obj: Record<string, unknown>): (typeof ENVELOPE_ARRAY_KEYS)[number] | null {
  for (const key of ENVELOPE_ARRAY_KEYS) {
    if (Array.isArray(obj[key])) return key;
  }
  return null;
}

function parseBoolFlagValue(raw: string): boolean | null {
  const lower = raw.trim().toLowerCase();
  if (lower === 'true' || lower === '1' || lower === 'yes') return true;
  if (lower === 'false' || lower === '0' || lower === 'no') return false;
  return null;
}

/**
 * Extracts built-in output-shaping flags (`--fields`, `--select`, `--count`, `--compact`)
 * from `argv`, leaving all operation arguments untouched.
 *
 * Collision-safe: any flag whose exact name is declared in `inputSchema.properties` is
 * NOT consumed as a built-in CLI flag and is forwarded to `parseApiCliArgs` instead.
 */
export function extractApiPresentationFlags(
  argv: readonly string[],
  inputSchema: unknown
): ExtractApiPresentationResult {
  const schemaObj = (inputSchema && typeof inputSchema === 'object' ? inputSchema : {}) as JsonSchemaObj;
  const props = schemaObj.properties ?? {};

  const canFields = !hasOwn(props, 'fields');
  const canSelect = !hasOwn(props, 'select');
  const canCount = !hasOwn(props, 'count');
  const canCompact = !hasOwn(props, 'compact');

  const remaining: string[] = [];
  const fields: string[] = [];
  const seenFields = new Set<string>();
  let count = false;
  let compact = false;

  const addFields = (rawVal: string, flagName: string): string | null => {
    const parts = rawVal
      .split(',')
      .map(s => s.trim())
      .filter(Boolean);
    if (parts.length === 0) {
      return `flag --${flagName} requires at least one field name`;
    }
    for (const part of parts) {
      if (!seenFields.has(part)) {
        seenFields.add(part);
        fields.push(part);
      }
    }
    return null;
  };

  for (let i = 0; i < argv.length; i++) {
    const token = argv[i]!;
    if (i === 0 && token.trim().startsWith('{')) {
      remaining.push(token);
      continue;
    }
    if (!token.startsWith('--') || token.length === 2) {
      remaining.push(token);
      continue;
    }
    const body = token.slice(2);
    const eqIdx = body.indexOf('=');
    const rawKey = eqIdx >= 0 ? body.slice(0, eqIdx) : body;
    const inlineVal = eqIdx >= 0 ? body.slice(eqIdx + 1) : undefined;

    if ((rawKey === 'fields' && canFields) || (rawKey === 'select' && canSelect)) {
      let val = inlineVal;
      if (val === undefined) {
        const next = argv[i + 1];
        if (next === undefined || (next.startsWith('--') && !/^-\d/u.test(next))) {
          return { ok: false, error: `flag --${rawKey} requires a comma-separated list of field names` };
        }
        val = next;
        i++;
      }
      const err = addFields(val, rawKey);
      if (err) return { ok: false, error: err };
      continue;
    }

    if (rawKey === 'count' && canCount) {
      if (inlineVal === undefined) {
        count = true;
      } else {
        const parsed = parseBoolFlagValue(inlineVal);
        if (parsed === null) {
          return { ok: false, error: `flag --count expects a boolean value, got ${JSON.stringify(inlineVal)}` };
        }
        count = parsed;
      }
      continue;
    }

    if (rawKey === 'compact' && canCompact) {
      if (inlineVal === undefined) {
        compact = true;
      } else {
        const parsed = parseBoolFlagValue(inlineVal);
        if (parsed === null) {
          return { ok: false, error: `flag --compact expects a boolean value, got ${JSON.stringify(inlineVal)}` };
        }
        compact = parsed;
      }
      continue;
    }

    remaining.push(token);
  }

  const options: ApiPresentationOptions = {
    ...(fields.length > 0 ? { fields } : {}),
    ...(count ? { count: true } : {}),
    ...(compact ? { compact: true } : {}),
  };
  return { ok: true, argv: remaining, options };
}

function projectObject(obj: Record<string, unknown>, fields: readonly string[]): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  for (const rawField of fields) {
    const field = rawField.trim();
    if (!field) continue;
    if (!BLOCKED_PATH_SEGMENTS.has(field) && hasOwn(obj, field)) {
      out[field] = obj[field];
      continue;
    }
    if (!field.includes('.')) continue;
    const segments = field.split('.').filter(Boolean);
    if (segments.length === 0 || segments.some(s => BLOCKED_PATH_SEGMENTS.has(s))) continue;

    let cur: unknown = obj;
    let found = true;
    for (let i = 0; i < segments.length - 1; i++) {
      if (!isPlainObject(cur)) {
        found = false;
        break;
      }
      const seg = segments[i]!;
      if (!hasOwn(cur, seg)) {
        found = false;
        break;
      }
      cur = cur[seg];
    }
    const last = segments[segments.length - 1]!;
    if (!found || !isPlainObject(cur) || !hasOwn(cur, last)) continue;

    let dest: Record<string, unknown> = out;
    let canWrite = true;
    for (let i = 0; i < segments.length - 1; i++) {
      const seg = segments[i]!;
      const existing = dest[seg];
      if (existing === undefined) {
        const nextObj: Record<string, unknown> = {};
        dest[seg] = nextObj;
        dest = nextObj;
      } else if (isPlainObject(existing)) {
        const cloned = { ...existing };
        dest[seg] = cloned;
        dest = cloned;
      } else {
        canWrite = false;
        break;
      }
    }
    if (canWrite) {
      dest[last] = cur[last];
    }
  }
  return out;
}

function projectPayload(payload: unknown, fields: readonly string[]): unknown {
  if (fields.length === 0) return payload;
  if (Array.isArray(payload)) {
    return payload.map(item => (isPlainObject(item) ? projectObject(item, fields) : item));
  }
  if (isPlainObject(payload)) {
    const envKey = findEnvelopeArrayKey(payload);
    if (envKey) {
      const arr = payload[envKey] as unknown[];
      const fieldRoots = fields.map(f => f.trim().split('.')[0]!).filter(Boolean);
      const explicitlyTargetsEnvelopeKey = fieldRoots.includes(envKey);
      const allRootsOnOuterAndNoneOnItems =
        !explicitlyTargetsEnvelopeKey &&
        arr.length > 0 &&
        fieldRoots.length > 0 &&
        fieldRoots.every(r => hasOwn(payload, r)) &&
        arr.every(el => !isPlainObject(el) || fieldRoots.every(r => !hasOwn(el, r)));
      if (!explicitlyTargetsEnvelopeKey && !allRootsOnOuterAndNoneOnItems) {
        return {
          ...payload,
          [envKey]: arr.map(item => (isPlainObject(item) ? projectObject(item, fields) : item)),
        };
      }
    }
    return projectObject(payload, fields);
  }
  return payload;
}

/**
 * Pure output-shaping helper for `api <handle>` results.
 * Applies `--count`, `--fields`/`--select` projection (including dotted nested paths and
 * list envelopes), and `--compact` JSONL formatting.
 */
export function applyApiOutputTransform(
  payload: unknown,
  opts: ApiPresentationOptions = {}
): ApiOutputFormatResult {
  if (opts.count) {
    let countValue: { readonly count: number; readonly total?: number };
    if (Array.isArray(payload)) {
      countValue = { count: payload.length };
    } else if (payload === null || payload === undefined) {
      countValue = { count: 0 };
    } else if (isPlainObject(payload)) {
      const envKey = findEnvelopeArrayKey(payload);
      if (envKey) {
        const arr = payload[envKey] as unknown[];
        countValue = {
          count: arr.length,
          ...(typeof payload.total === 'number' ? { total: payload.total } : {}),
        };
      } else {
        countValue = { count: 1 };
      }
    } else {
      countValue = { count: 1 };
    }
    return { value: countValue, stdout: `${JSON.stringify(countValue)}\n` };
  }

  const transformed =
    opts.fields && opts.fields.length > 0 ? projectPayload(payload, opts.fields) : payload;

  if (opts.compact) {
    if (Array.isArray(transformed)) {
      const stdout =
        transformed.length === 0 ? '' : `${transformed.map(item => JSON.stringify(item)).join('\n')}\n`;
      return { value: transformed, stdout };
    }
    if (isPlainObject(transformed)) {
      const envKey = findEnvelopeArrayKey(transformed);
      if (envKey) {
        const arr = transformed[envKey] as unknown[];
        const stdout = arr.length === 0 ? '' : `${arr.map(item => JSON.stringify(item)).join('\n')}\n`;
        return { value: transformed, stdout };
      }
    }
    return { value: transformed, stdout: `${JSON.stringify(transformed)}\n` };
  }

  return { value: transformed, stdout: `${JSON.stringify(transformed)}\n` };
}

function isToolMarkedUntrusted(tool: McpTool): boolean {
  const meta = tool._meta as Readonly<Record<string, unknown>> | undefined;
  return meta?.untrusted === true;
}

function isPayloadMarkedUntrusted(payload: unknown): boolean {
  return isPlainObject(payload) && payload.untrusted === true;
}

/** Creates the virtual `api` CLI command backed by an McpToolSet. */
export function createApiCommand(options: ApiCommandOptions): CustomCommand {
  const cmdName = options.commandName ?? 'api';
  const extras = options.extraTools ?? new Map<string, VfsExtraApiTool>();

  const lookupTool = (name: string): { kind: 'mcp'; tool: McpTool } | { kind: 'extra'; extra: VfsExtraApiTool } | null => {
    const extra = extras.get(name);
    if (extra) return { kind: 'extra', extra };
    const mcp = options.toolsByName.get(name);
    if (mcp) return { kind: 'mcp', tool: mcp };
    return null;
  };

  return defineCommand(cmdName, async (args, ctx) => {
    if (args.length === 0 || args[0] === '--help' || args[0] === '-h') {
      const help = [
        'Usage:',
        `  ${cmdName} list [keyword]             List available operations (tab-separated with params)`,
        `  ${cmdName} help <handle>              Show parameters, response shape, and examples`,
        `  ${cmdName} <handle> [--param val...]  Call an operation with CLI flags`,
        `  ${cmdName} <handle> '{"param":val}'   Call an operation with JSON`,
        `  echo '{...}' | ${cmdName} <handle>    Call an operation with JSON from stdin`,
        '',
        'Built-in output-shaping flags (skipped if the operation defines the same parameter):',
        '  --fields a,b.c | --select a,b.c  Project specific fields (supports nested dotted paths; repeatable)',
        '  --count                          Return only the item count (and total when present)',
        '  --compact                        Emit compact JSONL (1 object/line) for arrays/envelopes',
        '',
        'Browse all operation docs under /ops/ or run: grep -i <keyword> /ops/INDEX.tsv',
      ].join('\n');
      return { stdout: `${help}\n`, stderr: '', exitCode: 0 };
    }

    const sub = args[0]!;

    if (sub === 'list') {
      const filter = args.slice(1).join(' ').trim().toLowerCase();
      const indexText = options.ops.files['/ops/INDEX.tsv'] ?? '';
      const rows = indexText.split('\n').filter(Boolean);
      const filtered = filter
        ? [rows[0]!, ...rows.slice(1).filter(line => line.toLowerCase().includes(filter))]
        : rows;
      return { stdout: `${filtered.join('\n')}\n`, stderr: '', exitCode: 0 };
    }

    if (sub === 'help') {
      const handle = args[1];
      if (!handle) {
        return { stdout: '', stderr: `Usage: ${cmdName} help <handle>\n`, exitCode: 1 };
      }
      const existing = options.ops.manPages.get(handle);
      if (existing) return { stdout: existing, stderr: '', exitCode: 0 };
      const found = lookupTool(handle);
      if (!found) {
        return {
          stdout: '',
          stderr: `Unknown operation "${handle}". Search with: grep -i "${handle}" /ops/INDEX.tsv\n`,
          exitCode: 1,
        };
      }
      const tool = found.kind === 'mcp' ? found.tool : found.extra.tool;
      const area = options.ops.areaByHandle.get(handle) ?? 'general';
      const responseShape = options.ops.responseShapes.get(handle) ?? null;
      return { stdout: formatToolManPage(tool, area, { cliName: cmdName, responseShape }), stderr: '', exitCode: 0 };
    }

    // Transparently allow `api call <handle> ...` when no tool itself is named `call`.
    const effectiveArgs = sub === 'call' && args.length >= 2 && !lookupTool('call') ? args.slice(1) : args;
    const handle = effectiveArgs[0]!;
    const found = lookupTool(handle);
    if (!found) {
      const q = handle.toLowerCase();
      const allNames = [...options.toolsByName.keys(), ...extras.keys()];
      const suggestions = allNames.filter(n => n.includes(q) || q.includes(n)).slice(0, 5);
      const hint =
        suggestions.length > 0
          ? ` Did you mean: ${suggestions.join(', ')}?`
          : ' Search available tools with: grep -i <keyword> /ops/INDEX.tsv';
      options.onCall?.({ tool: handle, args: {}, durationMs: 0, ok: false, status: 404, error: `Unknown tool ${handle}` });
      return { stdout: '', stderr: `${cmdName}: unknown operation "${handle}".${hint}\n`, exitCode: 1 };
    }

    const tool = found.kind === 'mcp' ? found.tool : found.extra.tool;
    const rest = effectiveArgs.slice(1);
    if (rest.length === 1 && (rest[0] === '--help' || rest[0] === '-h')) {
      const area = options.ops.areaByHandle.get(handle) ?? 'general';
      const responseShape = options.ops.responseShapes.get(handle) ?? null;
      return {
        stdout: options.ops.manPages.get(handle) ?? formatToolManPage(tool, area, { cliName: cmdName, responseShape }),
        stderr: '',
        exitCode: 0,
      };
    }

    const paramSig = summarizeToolParams(tool, 12);
    const stdinRaw = ctx.stdin ? String(ctx.stdin) : '';
    const stdinUtf8 = stdinRaw
      ? new TextDecoder().decode(Uint8Array.from(stdinRaw, ch => ch.charCodeAt(0) & 0xff))
      : '';
    const extracted = extractApiPresentationFlags(rest, tool.inputSchema);
    if (!extracted.ok) {
      options.onCall?.({ tool: handle, args: {}, durationMs: 0, ok: false, status: 400, error: extracted.error });
      return {
        stdout: '',
        stderr: `${cmdName} ${handle}: ${extracted.error}\nValid params (*=required): ${paramSig}\n`,
        exitCode: 1,
      };
    }
    const presentation = extracted.options;
    const parsed = parseApiCliArgs(extracted.argv, stdinUtf8, tool.inputSchema);
    if (!parsed.ok) {
      options.onCall?.({ tool: handle, args: {}, durationMs: 0, ok: false, status: 400, error: parsed.error });
      return {
        stdout: '',
        stderr: `${cmdName} ${handle}: ${parsed.error}\nValid params (*=required): ${paramSig}\n`,
        exitCode: 1,
      };
    }

    const startedAt = Date.now();
    const toolUntrusted = isToolMarkedUntrusted(tool);
    try {
      if (found.kind === 'extra') {
        const result = await found.extra.call(parsed.args);
        const durationMs = Date.now() - startedAt;
        const untrusted = toolUntrusted || isPayloadMarkedUntrusted(result);
        options.onCall?.({
          tool: handle,
          args: parsed.args,
          durationMs,
          ok: true,
          status: 200,
          ...(untrusted ? { untrusted: true } : {}),
        });
        const formatted = applyApiOutputTransform(result, presentation);
        return { stdout: formatted.stdout, stderr: '', exitCode: 0 };
      }

      const normalized = options.normalizeArgs ? options.normalizeArgs(handle, parsed.args) : parsed.args;
      const outcome = await options.toolSet.call(handle, normalized);
      const durationMs = Date.now() - startedAt;

      if ('problem' in outcome) {
        const p = outcome.problem;
        const untrusted = isPayloadMarkedUntrusted(p);
        options.onCall?.({
          tool: handle,
          args: normalized,
          durationMs,
          ok: false,
          status: p.status,
          error: p.detail || p.title,
          ...(untrusted ? { untrusted: true } : {}),
        });
        if (p.status === 428) {
          return {
            stdout: `${JSON.stringify(p)}\n`,
            stderr: `${cmdName} ${handle}: confirmation required (HTTP 428): ${p.detail || p.title}\n`,
            exitCode: 2,
          };
        }
        return {
          stdout: '',
          stderr: `${cmdName} ${handle}: HTTP ${p.status} ${p.title}${p.detail ? ` — ${p.detail}` : ''}\nValid params (*=required): ${paramSig} (full docs: "${cmdName} help ${handle}")\n`,
          exitCode: 1,
        };
      }

      const rawResult = 'result' in outcome ? outcome.result : { content: outcome.content };
      const payload =
        'result' in outcome
          ? options.enrichResult
            ? options.enrichResult(handle, normalized, outcome.result)
            : outcome.result
          : rawResult;

      const untrusted = toolUntrusted || isPayloadMarkedUntrusted(rawResult) || isPayloadMarkedUntrusted(payload);
      options.onCall?.({
        tool: handle,
        args: normalized,
        durationMs,
        ok: true,
        status: 200,
        ...(untrusted ? { untrusted: true } : {}),
      });
      const formatted = applyApiOutputTransform(payload, presentation);
      return { stdout: formatted.stdout, stderr: '', exitCode: 0 };
    } catch (err) {
      const durationMs = Date.now() - startedAt;
      if (err instanceof VfsExtraToolProblemError) {
        const p = err.problem;
        const untrusted = isPayloadMarkedUntrusted(p);
        options.onCall?.({
          tool: handle,
          args: parsed.args,
          durationMs,
          ok: false,
          status: p.status,
          error: p.detail || p.title,
          ...(untrusted ? { untrusted: true } : {}),
        });
        if (p.status === 428) {
          return {
            stdout: `${JSON.stringify(p)}\n`,
            stderr: `${cmdName} ${handle}: confirmation required (HTTP 428): ${p.detail || p.title}\n`,
            exitCode: 2,
          };
        }
        return {
          stdout: '',
          stderr: `${cmdName} ${handle}: HTTP ${p.status} ${p.title}${p.detail ? ` — ${p.detail}` : ''}\n`,
          exitCode: 1,
        };
      }
      const msg = err instanceof Error ? err.message : String(err);
      options.onCall?.({ tool: handle, args: parsed.args, durationMs, ok: false, status: 500, error: msg });
      return { stdout: '', stderr: `${cmdName} ${handle}: ${msg}\n`, exitCode: 1 };
    }
  });
}
