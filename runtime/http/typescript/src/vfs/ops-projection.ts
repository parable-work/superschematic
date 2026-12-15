// Projects any caller-scoped McpTool list into a greppable, man-page-style
// /ops/ virtual filesystem tree:
//   /ops/INDEX.tsv           (handle\tarea\tmode\tparams\ttitle\tsummary)
//   /ops/<area>/INDEX.md     (table of operations in that area)
//   /ops/<area>/<handle>.md  (compact CLI usage + flattened parameters + response shape + guidance)
//
// Domain-agnostic runtime primitive: groups operations automatically by schema
// namespace or handle stem, strips repetitive UUID/FilterBy schema noise, and
// extracts compact JSON response shapes from tool.outputSchema or OpenAPI 3.x.
import type { McpTool } from '../mcp.js';

const FILTER_OPERATOR_KEYS = new Set([
  'eq',
  'ne',
  'in',
  'notIn',
  'gt',
  'gte',
  'lt',
  'lte',
  'isNull',
  'contains',
  'startsWith',
]);
const BOILERPLATE_UUID_DESC = /^UUID v4 with automatic base62 encoding/iu;
const HANDLE_VERB_PREFIX_RE =
  /^(?:list|get|read|find|search|fetch|create|add|new|update|edit|patch|set|delete|remove|archive|restore|cancel|close|open|approve|deny|submit|confirm|complete|skip|move|assign|unassign|run|start|stop|export|import|sync|link|unlink|attach|detach|send|post)_/u;
const HTTP_METHODS = ['get', 'post', 'put', 'patch', 'delete', 'head', 'options'] as const;

export interface OpsProjectionOptions {
  /** Optional custom classifier mapping an McpTool to a directory slug under `/ops/<area>/`. */
  readonly areaOf?: (tool: McpTool) => string;
  /** CLI binary name shown in examples (defaults to `api`). */
  readonly cliName?: string;
  /** Optional OpenAPI 3.x document (JSON string or object) used to document response shapes. */
  readonly openAPI?: string | Readonly<Record<string, unknown>>;
  /** When true, also emit lazy TypeScript declarations (`/ops/runtime.d.ts`, `/ops/<area>/types.d.ts`, `/ops/api.d.ts`) and TypeScript usage hints. */
  readonly includeTypes?: boolean;
}

export interface ProjectedOps {
  /** Map of absolute VFS paths (e.g. `/ops/INDEX.tsv`, `/ops/orders/list_orders.md`) to UTF-8 text. */
  readonly files: Record<string, string>;
  /** Resolved area slug per tool handle. */
  readonly areaByHandle: ReadonlyMap<string, string>;
  /** Distinct sorted area names. */
  readonly areas: readonly string[];
  /** Quick lookup of rendered man-page by handle. */
  readonly manPages: ReadonlyMap<string, string>;
  /** Compact response shape summary per tool handle when available from outputSchema or OpenAPI. */
  readonly responseShapes: ReadonlyMap<string, string>;
  /** Paths of generated TypeScript declaration files when `includeTypes` is enabled. */
  readonly typeFiles: readonly string[];
}

function sanitizeSlug(raw: string): string {
  const slug = raw
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9_-]+/gu, '-')
    .replace(/^-+|-+$/gu, '');
  return slug || 'general';
}

/**
 * Infers a concise, domain-agnostic `/ops/<area>/` directory slug for any MCP tool:
 * 1. Explicit `_meta['superschematic/namespace']` or `_meta.area`
 * 2. Namespace prefix from `_meta.operation` (e.g. `orders.listOrders` -> `orders`)
 * 3. First noun stem after stripping a leading CRUD verb (e.g. `list_orders` -> `orders`)
 * 4. Fallback: `general`
 */
export function defaultToolArea(tool: McpTool): string {
  const meta = (tool._meta as Record<string, unknown> | undefined) ?? {};
  const explicitNs = meta['superschematic/namespace'] ?? meta.area ?? meta.namespace;
  if (typeof explicitNs === 'string' && explicitNs.trim()) {
    return sanitizeSlug(explicitNs);
  }
  const op =
    typeof meta.operation === 'string'
      ? meta.operation
      : typeof (tool as { operation?: unknown }).operation === 'string'
        ? String((tool as { operation?: unknown }).operation)
        : '';
  if (op.includes('.')) {
    const ns = op.slice(0, op.indexOf('.'));
    if (ns.trim()) return sanitizeSlug(ns);
  }
  const lower = tool.name.toLowerCase();
  const stripped = lower.replace(HANDLE_VERB_PREFIX_RE, '');
  if (stripped && stripped !== lower) {
    const parts = stripped.split('_').filter(Boolean);
    if (parts.length > 0) return sanitizeSlug(parts[0]!);
  }
  const underscoreIdx = lower.indexOf('_');
  if (underscoreIdx > 0) {
    return sanitizeSlug(lower.slice(0, underscoreIdx));
  }
  return 'general';
}

function toolMode(tool: McpTool): 'read' | 'ask' | 'write' {
  const annotations = tool.annotations as { readOnlyHint?: boolean } | undefined;
  const meta = tool._meta as Record<string, unknown> | undefined;
  if (annotations?.readOnlyHint === true) return 'read';
  if (meta?.invocationPolicy === 'ask') return 'ask';
  return 'write';
}

function singleLine(text: string | undefined, maxLen = 160): string {
  if (!text) return '';
  const cleaned = text.replace(/\s+/gu, ' ').replace(/\t/gu, ' ').trim();
  return cleaned.length <= maxLen ? cleaned : `${cleaned.slice(0, maxLen - 1).trimEnd()}…`;
}

function summarizeSchemaType(raw: unknown): string {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return 'any';
  const obj = raw as Record<string, unknown>;
  if (Array.isArray(obj.enum)) {
    const vals = obj.enum.filter(v => v !== null).map(v => JSON.stringify(v));
    if (vals.length > 0 && vals.length <= 8) return `enum(${vals.join('|')})`;
    if (vals.length > 8) return `enum(${vals.slice(0, 6).join('|')}|…+${vals.length - 6})`;
  }
  if (typeof obj['x-superschematic-scalar'] === 'string') {
    const scalar = obj['x-superschematic-scalar'];
    if (scalar === 'Identity.UUID') return 'uuid';
    if (scalar === 'Temporal.Date') return 'date(YYYY-MM-DD)';
    if (scalar === 'Temporal.DateTime') return 'datetime(ISO)';
    if (scalar === 'Finance.Currency') return 'currency(ISO)';
    if (scalar === 'Finance.SignedMoney' || scalar === 'Finance.Money') return 'int(minor)';
  }
  const typeVal = obj.type;
  if (Array.isArray(typeVal)) {
    const nonNull = typeVal.filter(t => t !== 'null');
    const nullable = typeVal.includes('null');
    const base = nonNull.length === 1 ? String(nonNull[0]) : nonNull.join('|');
    if (base === 'array') {
      const inner = summarizeSchemaType(obj.items);
      return nullable ? `${inner}[] | null` : `${inner}[]`;
    }
    return nullable ? `${base} | null` : base;
  }
  if (typeVal === 'array') {
    return `${summarizeSchemaType(obj.items)}[]`;
  }
  if (typeVal === 'object') {
    if (obj.properties && typeof obj.properties === 'object' && !Array.isArray(obj.properties)) {
      const keys = Object.keys(obj.properties as Record<string, unknown>);
      if (keys.length > 0 && keys.length <= 6) return `object{${keys.join(',')}}`;
      if (keys.length > 6) return `object{${keys.slice(0, 5).join(',')},…+${keys.length - 5}}`;
    }
    return 'object';
  }
  if (Array.isArray(obj.oneOf) && obj.oneOf.length >= 2) {
    const opBranch = obj.oneOf.find(b => {
      if (!b || typeof b !== 'object' || Array.isArray(b)) return false;
      const props = (b as Record<string, unknown>).properties;
      if (!props || typeof props !== 'object' || Array.isArray(props)) return false;
      const keys = Object.keys(props);
      return keys.length > 0 && keys.every(k => FILTER_OPERATOR_KEYS.has(k));
    }) as Record<string, unknown> | undefined;
    if (opBranch) {
      const scalarBranch = obj.oneOf.find(b => b !== opBranch);
      const ops = Object.keys((opBranch.properties as Record<string, unknown>) ?? {});
      return `${summarizeSchemaType(scalarBranch)} | {${ops.join(',')}}`;
    }
    return obj.oneOf.map(summarizeSchemaType).join(' | ');
  }
  return typeof typeVal === 'string' ? typeVal : 'any';
}

function compactPropDescription(raw: unknown): string {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return '';
  const obj = raw as Record<string, unknown>;
  const parts: string[] = [];
  if (typeof obj.description === 'string' && obj.description.trim() && !BOILERPLATE_UUID_DESC.test(obj.description.trim())) {
    parts.push(singleLine(obj.description, 140));
  }
  const ref = obj['x-superschematic-reference'] as { options?: string; target?: string } | undefined;
  if (ref?.options) {
    parts.push(`ref:${ref.target ?? ''} via ${ref.options}`);
  }
  if (obj.type === 'object' && obj.properties && typeof obj.properties === 'object' && !Array.isArray(obj.properties)) {
    const entries = Object.entries(obj.properties as Record<string, unknown>);
    const isFilterObj = entries.some(([, v]) => {
      if (!v || typeof v !== 'object' || Array.isArray(v)) return false;
      return Array.isArray((v as Record<string, unknown>).oneOf);
    });
    if (isFilterObj && entries.length > 0) {
      const fieldSummaries = entries.slice(0, 12).map(([k, v]) => `${k}(${summarizeSchemaType(v)})`);
      parts.push(`Filter fields: ${fieldSummaries.join(', ')}${entries.length > 12 ? `, …+${entries.length - 12}` : ''}`);
    }
  }
  return parts.join(' ').replace(/\|/gu, '\\|');
}

function exampleValueFor(name: string, raw: unknown): unknown {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return '<val>';
  const obj = raw as Record<string, unknown>;
  if (Array.isArray(obj.enum)) {
    const first = obj.enum.find(v => v !== null);
    if (first !== undefined) return first;
  }
  const scalar = obj['x-superschematic-scalar'];
  if (scalar === 'Temporal.Date') return name.toLowerCase().includes('start') || name === 'from' ? '2026-01-01' : '2026-01-31';
  if (scalar === 'Finance.Currency') return 'USD';
  if (scalar === 'Identity.UUID') return '<uuid>';
  const t = Array.isArray(obj.type) ? obj.type.find(x => x !== 'null') : obj.type;
  if (t === 'boolean') return name.toLowerCase().includes('include') ? true : false;
  if (t === 'integer' || t === 'number') return 25;
  if (t === 'array') return [];
  if (t === 'object') return {};
  return `<${name}>`;
}

function resolveRef(
  schema: unknown,
  components: Record<string, unknown>,
  seen = new Set<string>(),
  depth = 0
): Record<string, unknown> | null {
  if (!schema || typeof schema !== 'object' || Array.isArray(schema) || depth > 5) return null;
  const obj = schema as Record<string, unknown>;
  if (typeof obj.$ref === 'string' && obj.$ref.startsWith('#/components/schemas/')) {
    const refName = obj.$ref.slice('#/components/schemas/'.length);
    if (seen.has(refName)) return { type: refName };
    const target = components[refName];
    if (!target || typeof target !== 'object') return { type: refName };
    const nextSeen = new Set(seen);
    nextSeen.add(refName);
    return resolveRef(target, components, nextSeen, depth + 1);
  }
  return obj;
}

/** Summarizes a JSON Schema (outputSchema or OpenAPI 2xx response) into a compact shape string for jq guidance. */
export function summarizeOutputSchema(
  schema: unknown,
  components: Record<string, unknown> = {},
  depth = 0
): string | null {
  const resolved = resolveRef(schema, components);
  if (!resolved) return null;
  const typeVal = Array.isArray(resolved.type) ? resolved.type.find(t => t !== 'null') : resolved.type;

  if (typeVal === 'array') {
    const item = resolveRef(resolved.items, components);
    if (item?.properties && typeof item.properties === 'object' && !Array.isArray(item.properties)) {
      const keys = Object.keys(item.properties as Record<string, unknown>);
      const shown = keys.slice(0, 14);
      const more = keys.length > shown.length ? `, …+${keys.length - shown.length}` : '';
      return `Array<{ ${shown.join(', ')}${more} }>`;
    }
    return `Array<${summarizeSchemaType(item ?? resolved.items)}>`;
  }

  if (resolved.properties && typeof resolved.properties === 'object' && !Array.isArray(resolved.properties)) {
    const entries = Object.entries(resolved.properties as Record<string, unknown>);
    if (entries.length === 0) return '{}';
    const maxFields = depth === 0 ? 12 : 6;
    const parts = entries.slice(0, maxFields).map(([k, v]) => {
      if (depth === 0) {
        const rv = resolveRef(v, components);
        if (rv) {
          const rvType = Array.isArray(rv.type) ? rv.type.find(t => t !== 'null') : rv.type;
          if (rvType === 'array') {
            const inner = summarizeOutputSchema(rv, components, depth + 1);
            if (inner) return `${k}: ${inner}`;
          }
          if (rv.properties && typeof rv.properties === 'object' && !Array.isArray(rv.properties)) {
            const nestedKeys = Object.keys(rv.properties as Record<string, unknown>);
            if (nestedKeys.length > 0 && nestedKeys.length <= 6) {
              return `${k}: { ${nestedKeys.join(', ')} }`;
            }
            if (nestedKeys.length > 6) {
              return `${k}: { ${nestedKeys.slice(0, 5).join(', ')}, …+${nestedKeys.length - 5} }`;
            }
          }
        }
      }
      return k;
    });
    const more = entries.length > maxFields ? `, …+${entries.length - maxFields}` : '';
    return `{ ${parts.join(', ')}${more} }`;
  }

  if (typeof typeVal === 'string') return typeVal;
  return null;
}

function parseOpenApiDoc(
  openAPI: string | Readonly<Record<string, unknown>> | undefined
): { readonly paths: Record<string, unknown>; readonly components: Record<string, unknown> } | null {
  if (!openAPI) return null;
  let doc: Record<string, unknown>;
  if (typeof openAPI === 'string') {
    try {
      const parsed = JSON.parse(openAPI);
      if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return null;
      doc = parsed as Record<string, unknown>;
    } catch {
      return null;
    }
  } else {
    doc = openAPI as Record<string, unknown>;
  }
  const paths = doc.paths;
  if (!paths || typeof paths !== 'object' || Array.isArray(paths)) return null;
  const components =
    doc.components &&
    typeof doc.components === 'object' &&
    !Array.isArray(doc.components) &&
    (doc.components as Record<string, unknown>).schemas &&
    typeof (doc.components as Record<string, unknown>).schemas === 'object'
      ? ((doc.components as Record<string, unknown>).schemas as Record<string, unknown>)
      : {};
  return { paths: paths as Record<string, unknown>, components };
}

interface ExtractedOpenApiResponse {
  readonly schema: unknown;
  readonly components: Record<string, unknown>;
}

function extractOpenApiResponseSchemaMap(
  openAPI: string | Readonly<Record<string, unknown>> | undefined
): ReadonlyMap<string, ExtractedOpenApiResponse> {
  const out = new Map<string, ExtractedOpenApiResponse>();
  const parsed = parseOpenApiDoc(openAPI);
  if (!parsed) return out;
  const { paths, components } = parsed;

  for (const pathItem of Object.values(paths)) {
    if (!pathItem || typeof pathItem !== 'object' || Array.isArray(pathItem)) continue;
    for (const method of HTTP_METHODS) {
      const op = (pathItem as Record<string, unknown>)[method];
      if (!op || typeof op !== 'object' || Array.isArray(op)) continue;
      const opObj = op as Record<string, unknown>;
      const operationId = typeof opObj.operationId === 'string' ? opObj.operationId.trim() : '';
      if (!operationId) continue;
      const responses = opObj.responses as Record<string, unknown> | undefined;
      if (!responses || typeof responses !== 'object') continue;
      const okResp = (responses['200'] ?? responses['201'] ?? responses['202']) as Record<string, unknown> | undefined;
      const content = okResp?.content as Record<string, unknown> | undefined;
      const appJson = content?.['application/json'] as Record<string, unknown> | undefined;
      if (!appJson?.schema) continue;
      const entry: ExtractedOpenApiResponse = { schema: appJson.schema, components };
      out.set(operationId, entry);
      out.set(operationId.toLowerCase(), entry);
    }
  }
  return out;
}

/** Extracts compact 2xx JSON response shapes keyed by OpenAPI `operationId` (and normalized variants). */
export function extractOpenApiResponseShapes(
  openAPI: string | Readonly<Record<string, unknown>> | undefined
): ReadonlyMap<string, string> {
  const out = new Map<string, string>();
  const schemaMap = extractOpenApiResponseSchemaMap(openAPI);
  for (const [key, entry] of schemaMap) {
    const shape = summarizeOutputSchema(entry.schema, entry.components);
    if (shape) out.set(key, shape);
  }
  return out;
}

function resolveToolOutputSchema(
  tool: McpTool,
  openApiSchemas: ReadonlyMap<string, ExtractedOpenApiResponse>
): ExtractedOpenApiResponse | null {
  const meta = (tool._meta as Record<string, unknown> | undefined) ?? {};
  const explicit = tool.outputSchema ?? meta['superschematic/output-schema'];
  if (explicit) {
    return { schema: explicit, components: {} };
  }
  const op =
    typeof meta.operation === 'string'
      ? meta.operation
      : typeof (tool as { operation?: unknown }).operation === 'string'
        ? String((tool as { operation?: unknown }).operation)
        : '';
  if (op) {
    const direct = openApiSchemas.get(op) ?? openApiSchemas.get(op.toLowerCase());
    if (direct) return direct;
    const dot = op.lastIndexOf('.');
    if (dot >= 0) {
      const tail = op.slice(dot + 1);
      const byTail = openApiSchemas.get(tail) ?? openApiSchemas.get(tail.toLowerCase());
      if (byTail) return byTail;
    }
  }
  const camel = tool.name.replace(/_([a-z0-9])/gu, (_, ch: string) => ch.toUpperCase());
  return openApiSchemas.get(camel) ?? openApiSchemas.get(camel.toLowerCase()) ?? null;
}

function resolveToolResponseShape(tool: McpTool, openApiShapes: ReadonlyMap<string, string>): string | null {
  const meta = (tool._meta as Record<string, unknown> | undefined) ?? {};
  const explicit = tool.outputSchema ?? meta['superschematic/output-schema'];
  if (explicit) {
    const shape = summarizeOutputSchema(explicit);
    if (shape) return shape;
  }
  const op =
    typeof meta.operation === 'string'
      ? meta.operation
      : typeof (tool as { operation?: unknown }).operation === 'string'
        ? String((tool as { operation?: unknown }).operation)
        : '';
  if (op) {
    const direct = openApiShapes.get(op) ?? openApiShapes.get(op.toLowerCase());
    if (direct) return direct;
    const dot = op.lastIndexOf('.');
    if (dot >= 0) {
      const tail = op.slice(dot + 1);
      const byTail = openApiShapes.get(tail) ?? openApiShapes.get(tail.toLowerCase());
      if (byTail) return byTail;
    }
  }
  // Fallback: match snake_case tool handle to camelCase operationId (e.g. list_orders -> listOrders).
  const camel = tool.name.replace(/_([a-z0-9])/gu, (_, ch: string) => ch.toUpperCase());
  return openApiShapes.get(camel) ?? openApiShapes.get(camel.toLowerCase()) ?? null;
}

const VALID_TS_IDENT_RE = /^[A-Za-z_$][A-Za-z0-9_$]*$/u;

function tsPropKey(name: string): string {
  return VALID_TS_IDENT_RE.test(name) ? name : JSON.stringify(name);
}

function toPascalIdent(raw: string): string {
  const parts = raw
    .split(/[^A-Za-z0-9]+/u)
    .filter(Boolean)
    .map(p => p.charAt(0).toUpperCase() + p.slice(1));
  const joined = parts.join('') || 'Tool';
  return /^[0-9]/u.test(joined) ? `T${joined}` : joined;
}

/** Converts a JSON Schema fragment into a readable TypeScript type expression for `/ops/<area>/types.d.ts`. */
export function jsonSchemaToTsType(
  raw: unknown,
  components: Record<string, unknown> = {},
  depth = 0,
  seen = new Set<string>()
): string {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw) || depth > 5) return 'unknown';
  const obj = raw as Record<string, unknown>;
  if (typeof obj.$ref === 'string' && obj.$ref.startsWith('#/components/schemas/')) {
    const refName = obj.$ref.slice('#/components/schemas/'.length);
    if (seen.has(refName)) return 'unknown';
    const target = components[refName];
    if (!target || typeof target !== 'object') return 'unknown';
    const nextSeen = new Set(seen);
    nextSeen.add(refName);
    return jsonSchemaToTsType(target, components, depth + 1, nextSeen);
  }
  if (Array.isArray(obj.enum) && obj.enum.length > 0) {
    return obj.enum.map(v => JSON.stringify(v)).join(' | ');
  }
  if ('const' in obj) {
    return JSON.stringify(obj.const);
  }
  if (Array.isArray(obj.oneOf) && obj.oneOf.length > 0) {
    return obj.oneOf.map(b => jsonSchemaToTsType(b, components, depth + 1, seen)).join(' | ');
  }
  if (Array.isArray(obj.anyOf) && obj.anyOf.length > 0) {
    return obj.anyOf.map(b => jsonSchemaToTsType(b, components, depth + 1, seen)).join(' | ');
  }
  if (Array.isArray(obj.allOf) && obj.allOf.length > 0) {
    return obj.allOf.map(b => jsonSchemaToTsType(b, components, depth + 1, seen)).join(' & ');
  }

  const rawType = obj.type;
  if (Array.isArray(rawType)) {
    const nonNull = rawType.filter(t => t !== 'null');
    const nullable = rawType.includes('null');
    const parts = nonNull.map(t => jsonSchemaToTsType({ ...obj, type: t }, components, depth, seen));
    const joined = parts.length > 0 ? parts.join(' | ') : 'unknown';
    return nullable ? `(${joined}) | null` : joined;
  }

  if (rawType === 'string') return 'string';
  if (rawType === 'number' || rawType === 'integer') return 'number';
  if (rawType === 'boolean') return 'boolean';
  if (rawType === 'null') return 'null';
  if (rawType === 'array') {
    const inner = jsonSchemaToTsType(obj.items, components, depth + 1, seen);
    return inner.includes(' ') || inner.includes('|') || inner.includes('&') ? `Array<${inner}>` : `${inner}[]`;
  }
  if (rawType === 'object' || (obj.properties && typeof obj.properties === 'object' && !Array.isArray(obj.properties))) {
    const props = obj.properties as Record<string, unknown> | undefined;
    if (!props || typeof props !== 'object' || Array.isArray(props) || Object.keys(props).length === 0) {
      if (obj.additionalProperties && typeof obj.additionalProperties === 'object') {
        return `Record<string, ${jsonSchemaToTsType(obj.additionalProperties, components, depth + 1, seen)}>`;
      }
      return 'Record<string, unknown>';
    }
    const reqSet = new Set(Array.isArray(obj.required) ? obj.required.map(String) : []);
    const entries = Object.entries(props).filter(([k]) => k !== 'confirmationToken');
    const fields = entries.map(([k, v]) => {
      const opt = reqSet.has(k) ? '' : '?';
      return `${tsPropKey(k)}${opt}: ${jsonSchemaToTsType(v, components, depth + 1, seen)}`;
    });
    return `{ ${fields.join('; ')} }`;
  }
  return 'unknown';
}

/** Renders the ambient `/ops/runtime.d.ts` file describing globals inside VFS TypeScript Code Mode scripts. */
export function renderRuntimeDeclarations(): string {
  return [
    '// Ambient runtime declarations for VFS TypeScript Code Mode scripts.',
    '// Inspect per-area API signatures under /ops/<area>/types.d.ts or /ops/api.d.ts.',
    '',
    'declare interface VfsScriptFs {',
    '  /** Read a UTF-8 file from any readable VFS path (/data, /ops, /skills, /context, /artifacts, /memory, /scripts, /tmp). */',
    '  readText(path: string): Promise<string>;',
    '  /** Read and JSON.parse a VFS file. */',
    '  readJson<T = unknown>(path: string): Promise<T>;',
    '  /** Read a newline-delimited JSONL VFS file into an array of parsed objects. */',
    '  readJsonl<T = unknown>(path: string): Promise<T[]>;',
    '  /** Write a UTF-8 file strictly under /tmp/ (read-only mounts and secret-like paths are rejected). */',
    '  writeText(path: string, content: string): Promise<void>;',
    '  /** List entry names inside a VFS directory. */',
    '  list(dirPath: string): Promise<string[]>;',
    '  /** Return true if a VFS path exists (triggers lazy mounts like /data and /scripts). */',
    '  exists(path: string): Promise<boolean>;',
    '}',
    '',
    'declare const vfs: VfsScriptFs;',
    '/** CLI arguments passed to the script (like process.argv.slice(2)). */',
    'declare const args: readonly string[];',
    '/** UTF-8 stdin piped into the script (empty string when none). */',
    'declare const stdin: string;',
    '/** Metadata for every authorized tool available on `api` / `tools`. */',
    'declare const ALL_TOOLS: ReadonlyArray<{ readonly name: string; readonly description?: string }>;',
    '',
    '/** Bounded async pause (0–15000 ms); prefer `api.browser({ action: "wait_for", ... })` when waiting for UI state. */',
    'declare function sleep(ms: number): Promise<void>;',
    'declare function text(value: unknown): void;',
    'declare function exit(): never;',
    '',
  ].join('\n');
}

function renderAreaTypesFile(
  area: string,
  tools: readonly McpTool[],
  openApiSchemas: ReadonlyMap<string, ExtractedOpenApiResponse>
): string {
  const areaPascal = toPascalIdent(area);
  const lines: string[] = [
    `// Generated TypeScript declarations for /ops/${area} (${tools.length} authorized operations).`,
    `// Usage in scripts: const res = await api.<handle>(params);`,
    '',
  ];
  const methodLines: string[] = [];

  for (const tool of tools) {
    const pascal = toPascalIdent(tool.name);
    const inputTypeName = `${pascal}Input`;
    const outputTypeName = `${pascal}Output`;
    const mode = toolMode(tool);
    const meta = (tool._meta as Record<string, unknown> | undefined) ?? {};
    const untrusted = meta.untrusted === true;
    const schema = (tool.inputSchema && typeof tool.inputSchema === 'object' ? tool.inputSchema : {}) as {
      properties?: Record<string, unknown>;
      required?: string[];
    };
    const propEntries = Object.entries(schema.properties ?? {}).filter(([k]) => k !== 'confirmationToken');
    const reqSet = new Set((schema.required ?? []).filter(k => k !== 'confirmationToken'));
    const hasRequired = propEntries.some(([k]) => reqSet.has(k));

    if (propEntries.length === 0) {
      lines.push(`export type ${inputTypeName} = Record<string, never>;`);
    } else {
      lines.push(`export interface ${inputTypeName} {`);
      for (const [k, propSchema] of propEntries) {
        const desc = compactPropDescription(propSchema);
        if (desc) {
          lines.push(`  /** ${desc.replace(/\*\//gu, '* /')} */`);
        }
        const opt = reqSet.has(k) ? '' : '?';
        lines.push(`  ${tsPropKey(k)}${opt}: ${jsonSchemaToTsType(propSchema)};`);
      }
      lines.push('}');
    }

    const outSchema = resolveToolOutputSchema(tool, openApiSchemas);
    const outType = outSchema ? jsonSchemaToTsType(outSchema.schema, outSchema.components) : 'unknown';
    lines.push(`export type ${outputTypeName} = ${outType};`, '');

    const summary = singleLine(tool.description ?? tool.title ?? tool.name, 140).replace(/\*\//gu, '* /');
    const tags = [`@mode ${mode}`, ...(untrusted ? ['@untrusted'] : [])].join(' ');
    methodLines.push(`  /** ${summary} (${tags}) */`);
    const paramPart = propEntries.length === 0 ? `params?: ${inputTypeName}` : `params${hasRequired ? '' : '?'}: ${inputTypeName}`;
    methodLines.push(`  ${tsPropKey(tool.name)}(${paramPart}): Promise<${outputTypeName}>;`);
  }

  lines.push(`export interface ${areaPascal}Api {`, ...methodLines, '}', '');
  return lines.join('\n');
}

function renderRootApiTypesFile(areas: readonly string[], byArea: ReadonlyMap<string, readonly McpTool[]>): string {
  const lines: string[] = [
    '// Root API declarations across all authorized areas.',
    '// For detailed input/output types of one area, read /ops/<area>/types.d.ts.',
    '',
  ];
  for (const area of areas) {
    const pascal = toPascalIdent(area);
    lines.push(`import type { ${pascal}Api } from './${area}/types.d.ts';`);
  }
  lines.push('');
  const merged = areas.length > 0 ? areas.map(a => `${toPascalIdent(a)}Api`).join(' & ') : 'Record<string, never>';
  lines.push(`export type WorkspaceApi = ${merged};`, '');
  lines.push('declare global {');
  lines.push('  /** Authorized MCP operations callable inside VFS TypeScript Code Mode scripts. */');
  lines.push('  const api: WorkspaceApi;');
  lines.push('  /** Alias for `api`. */');
  lines.push('  const tools: WorkspaceApi;');
  lines.push('}', '');
  lines.push('// Areas:');
  for (const area of areas) {
    const handles = (byArea.get(area) ?? []).map(t => t.name).join(', ');
    lines.push(`//   /ops/${area}/types.d.ts — ${handles}`);
  }
  lines.push('');
  return lines.join('\n');
}

/** Formats a compact parameter signature for `/ops/INDEX.tsv` and error hints (`*` = required). */
export function summarizeToolParams(tool: McpTool, maxParams = 8): string {
  const schema = (tool.inputSchema && typeof tool.inputSchema === 'object' ? tool.inputSchema : {}) as {
    properties?: Record<string, unknown>;
    required?: string[];
  };
  const required = new Set((schema.required ?? []).filter(k => k !== 'confirmationToken'));
  const propNames = Object.keys(schema.properties ?? {}).filter(k => k !== 'confirmationToken');
  if (propNames.length === 0) return '-';
  const reqNames = propNames.filter(k => required.has(k));
  const optNames = propNames.filter(k => !required.has(k));
  const ordered = [...reqNames.map(k => `${k}*`), ...optNames];
  if (ordered.length <= maxParams) return ordered.join(',');
  return `${ordered.slice(0, maxParams).join(',')},+${ordered.length - maxParams}`;
}

/** Renders a concise, agent-friendly man-page for a single MCP tool. */
export function formatToolManPage(
  tool: McpTool,
  area: string,
  options: string | { readonly cliName?: string; readonly responseShape?: string | null; readonly includeTypes?: boolean } = 'api'
): string {
  const cliName = typeof options === 'string' ? options : (options.cliName ?? 'api');
  const responseShape = typeof options === 'string' ? null : (options.responseShape ?? null);
  const includeTypes = typeof options === 'string' ? false : options.includeTypes === true;

  const mode = toolMode(tool);
  const meta = (tool._meta as Record<string, unknown> | undefined) ?? {};
  const guidance = meta['superschematic/operation-guidance'] as
    | { useWhen?: string; doNotUseWhen?: string; success?: string }
    | undefined;
  const schema = (tool.inputSchema && typeof tool.inputSchema === 'object' ? tool.inputSchema : {}) as {
    properties?: Record<string, unknown>;
    required?: string[];
  };
  const required = new Set((schema.required ?? []).filter(k => k !== 'confirmationToken'));
  const props = Object.entries(schema.properties ?? {}).filter(([k]) => k !== 'confirmationToken');

  const lines: string[] = [
    `# ${tool.name} — ${tool.title ?? tool.name}`,
    '',
    `- **Area:** \`${area}\``,
    `- **Mode:** \`${mode}\`${mode === 'ask' ? ' (requires explicit confirmation; first call returns exit 2 / HTTP 428 confirmationToken)' : ''}`,
  ];
  if (responseShape) {
    lines.push(`- **Returns:** \`${responseShape}\``);
  }
  const limitsSummary = formatMetaLimits(meta['superschematic/limits']);
  if (limitsSummary) {
    lines.push(`- **Limits:** ${limitsSummary}`);
  }
  const boundariesSummary = formatMetaBoundaries(meta['superschematic/boundaries']);
  if (boundariesSummary) {
    lines.push(`- **Boundaries:** ${boundariesSummary}`);
  }

  if (tool.description) {
    lines.push('', tool.description.trim());
  }
  if (guidance?.useWhen) lines.push('', `**Use when:** ${guidance.useWhen.trim()}`);
  if (guidance?.doNotUseWhen) lines.push(`**Do not use when:** ${guidance.doNotUseWhen.trim()}`);

  lines.push('', '## Parameters', '');
  if (props.length === 0) {
    lines.push('_(no parameters)_');
  } else {
    lines.push('| Param | Req | Type | Notes |', '| --- | --- | --- | --- |');
    for (const [key, propSchema] of props) {
      const req = required.has(key) ? 'yes' : 'no';
      const typ = summarizeSchemaType(propSchema).replace(/\|/gu, '\\|');
      const desc = compactPropDescription(propSchema);
      lines.push(`| \`${key}\` | ${req} | \`${typ}\` | ${desc} |`);
    }
  }

  lines.push('', '## Usage', '', '```bash');
  if (props.length === 0) {
    lines.push(`${cliName} ${tool.name}`);
  } else {
    const reqEntries = props.filter(([k]) => required.has(k));
    const sampleEntries = (reqEntries.length > 0 ? reqEntries : props.slice(0, 3)).slice(0, 4);
    const flags = sampleEntries
      .map(([k, s]) => {
        const val = exampleValueFor(k, s);
        const text = typeof val === 'string' ? val : JSON.stringify(val);
        return `--${k} ${/[\s{}[\]]/u.test(text) ? `'${text}'` : text}`;
      })
      .join(' ');
    lines.push(`${cliName} ${tool.name} ${flags}`);
    const sampleJson: Record<string, unknown> = {};
    for (const [k, s] of sampleEntries) sampleJson[k] = exampleValueFor(k, s);
    lines.push(`${cliName} ${tool.name} '${JSON.stringify(sampleJson)}'`);
  }
  lines.push('```', '');
  if (includeTypes) {
    const sampleJson: Record<string, unknown> = {};
    const reqEntries = props.filter(([k]) => required.has(k));
    const sampleEntries = (reqEntries.length > 0 ? reqEntries : props.slice(0, 3)).slice(0, 4);
    for (const [k, s] of sampleEntries) sampleJson[k] = exampleValueFor(k, s);
    const callExpr =
      props.length === 0
        ? `await api.${tool.name}()`
        : `await api.${tool.name}(${JSON.stringify(sampleJson)})`;
    lines.push(`**TypeScript:** \`${callExpr}\` (types: \`/ops/${area}/types.d.ts\`)`, '');
  }
  return lines.join('\n');
}

/** Projects a caller-scoped list of McpTool definitions into `/ops/` VFS files. */
export function projectMcpOps(tools: readonly McpTool[], options: OpsProjectionOptions = {}): ProjectedOps {
  const areaOf = options.areaOf ?? defaultToolArea;
  const cliName = options.cliName ?? 'api';
  const includeTypes = options.includeTypes === true;
  const openApiSchemas = extractOpenApiResponseSchemaMap(options.openAPI);
  const openApiShapes = new Map<string, string>();
  for (const [key, entry] of openApiSchemas) {
    const shape = summarizeOutputSchema(entry.schema, entry.components);
    if (shape) openApiShapes.set(key, shape);
  }

  const files: Record<string, string> = {};
  const areaByHandle = new Map<string, string>();
  const manPages = new Map<string, string>();
  const responseShapes = new Map<string, string>();
  const byArea = new Map<string, McpTool[]>();

  const sorted = [...tools].sort((a, b) => a.name.localeCompare(b.name));
  const tsvRows: string[] = ['handle\tarea\tmode\tparams\ttitle\tsummary'];

  for (const tool of sorted) {
    const area = areaOf(tool);
    areaByHandle.set(tool.name, area);
    const list = byArea.get(area) ?? [];
    list.push(tool);
    byArea.set(area, list);

    const shape = resolveToolResponseShape(tool, openApiShapes);
    if (shape) responseShapes.set(tool.name, shape);

    const man = formatToolManPage(tool, area, { cliName, responseShape: shape, includeTypes });
    manPages.set(tool.name, man);
    files[`/ops/${area}/${tool.name}.md`] = man;
    tsvRows.push(
      [
        tool.name,
        area,
        toolMode(tool),
        summarizeToolParams(tool),
        singleLine(tool.title ?? tool.name, 60),
        singleLine(tool.description, 140),
      ].join('\t')
    );
  }

  files['/ops/INDEX.tsv'] = `${tsvRows.join('\n')}\n`;

  const areas = [...byArea.keys()].sort();
  const typeFiles: string[] = [];
  for (const area of areas) {
    const list = byArea.get(area)!;
    const lines = [
      `# /ops/${area} (${list.length} operations)`,
      '',
      `Run \`${cliName} help <handle>\` or \`cat /ops/${area}/<handle>.md\` for full parameter and response details (\`*\` = required).`,
      ...(includeTypes ? [`TypeScript declarations: \`/ops/${area}/types.d.ts\`.`] : []),
      '',
      '| Handle | Mode | Params | Summary |',
      '| --- | --- | --- | --- |',
      ...list.map(
        t =>
          `| \`${t.name}\` | ${toolMode(t)} | \`${summarizeToolParams(t, 6)}\` | ${singleLine(t.description ?? t.title, 100).replace(/\|/gu, '\\|')} |`
      ),
      '',
    ];
    files[`/ops/${area}/INDEX.md`] = lines.join('\n');
    if (includeTypes) {
      const areaTypesPath = `/ops/${area}/types.d.ts`;
      files[areaTypesPath] = renderAreaTypesFile(area, list, openApiSchemas);
      typeFiles.push(areaTypesPath);
    }
  }

  if (includeTypes) {
    files['/ops/runtime.d.ts'] = renderRuntimeDeclarations();
    files['/ops/api.d.ts'] = renderRootApiTypesFile(areas, byArea);
    typeFiles.unshift('/ops/runtime.d.ts', '/ops/api.d.ts');
  }

  return { files, areaByHandle, areas, manPages, responseShapes, typeFiles };
}

function formatMetaLimits(raw: unknown): string {
  if (!raw || typeof raw !== 'object') return '';
  const lim = raw as Record<string, unknown>;
  const parts: string[] = [];
  if (typeof lim.rateLimitPerMinute === 'number' && lim.rateLimitPerMinute > 0) {
    const key = typeof lim.rateLimitKey === 'string' && lim.rateLimitKey ? ` (${lim.rateLimitKey})` : '';
    parts.push(`rate limit ${lim.rateLimitPerMinute}/min${key}`);
  }
  if (typeof lim.timeoutSeconds === 'number' && lim.timeoutSeconds > 0) {
    parts.push(`timeout ${lim.timeoutSeconds}s`);
  }
  if (typeof lim.maxBodyBytes === 'number' && lim.maxBodyBytes > 0) {
    parts.push(`max body ${lim.maxBodyBytes} bytes`);
  }
  if (typeof lim.taskTtlSeconds === 'number' && lim.taskTtlSeconds > 0) {
    parts.push(`task TTL ${lim.taskTtlSeconds}s`);
  }
  if (typeof lim.taskPollIntervalMs === 'number' && lim.taskPollIntervalMs > 0) {
    parts.push(`poll ${lim.taskPollIntervalMs}ms`);
  }
  return parts.join(', ');
}

function formatMetaBoundaries(raw: unknown): string {
  if (!raw || typeof raw !== 'object') return '';
  const b = raw as Record<string, unknown>;
  const parts: string[] = [];
  if (typeof b.autonomyClass === 'string' && b.autonomyClass) {
    const mode = typeof b.autonomyMode === 'string' && b.autonomyMode ? ` (${b.autonomyMode})` : '';
    parts.push(`autonomy \`${b.autonomyClass}\`${mode}`);
  }
  if (b.confirmationRequired === true) {
    parts.push('human confirmation required');
  }
  if (b.requireOwnership === true) {
    parts.push('ownership check');
  }
  if (Array.isArray(b.requiredPermissions) && b.requiredPermissions.length > 0) {
    const perms = b.requiredPermissions.map(p => `\`${String(p)}\``).join(', ');
    parts.push(`permissions: ${perms}`);
  }
  return parts.join('; ');
}
