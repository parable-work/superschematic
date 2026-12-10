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

/** Extracts compact 2xx JSON response shapes keyed by OpenAPI `operationId` (and normalized variants). */
export function extractOpenApiResponseShapes(
  openAPI: string | Readonly<Record<string, unknown>> | undefined
): ReadonlyMap<string, string> {
  const out = new Map<string, string>();
  if (!openAPI) return out;
  let doc: Record<string, unknown>;
  if (typeof openAPI === 'string') {
    try {
      const parsed = JSON.parse(openAPI);
      if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return out;
      doc = parsed as Record<string, unknown>;
    } catch {
      return out;
    }
  } else {
    doc = openAPI as Record<string, unknown>;
  }

  const paths = doc.paths;
  if (!paths || typeof paths !== 'object' || Array.isArray(paths)) return out;
  const components =
    doc.components &&
    typeof doc.components === 'object' &&
    !Array.isArray(doc.components) &&
    (doc.components as Record<string, unknown>).schemas &&
    typeof (doc.components as Record<string, unknown>).schemas === 'object'
      ? ((doc.components as Record<string, unknown>).schemas as Record<string, unknown>)
      : {};

  for (const pathItem of Object.values(paths as Record<string, unknown>)) {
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
      const shape = summarizeOutputSchema(appJson.schema, components);
      if (shape) {
        out.set(operationId, shape);
        out.set(operationId.toLowerCase(), shape);
      }
    }
  }
  return out;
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
  options: string | { readonly cliName?: string; readonly responseShape?: string | null } = 'api'
): string {
  const cliName = typeof options === 'string' ? options : (options.cliName ?? 'api');
  const responseShape = typeof options === 'string' ? null : (options.responseShape ?? null);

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
  return lines.join('\n');
}

/** Projects a caller-scoped list of McpTool definitions into `/ops/` VFS files. */
export function projectMcpOps(tools: readonly McpTool[], options: OpsProjectionOptions = {}): ProjectedOps {
  const areaOf = options.areaOf ?? defaultToolArea;
  const cliName = options.cliName ?? 'api';
  const openApiShapes = extractOpenApiResponseShapes(options.openAPI);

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

    const man = formatToolManPage(tool, area, { cliName, responseShape: shape });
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
  for (const area of areas) {
    const list = byArea.get(area)!;
    const lines = [
      `# /ops/${area} (${list.length} operations)`,
      '',
      `Run \`${cliName} help <handle>\` or \`cat /ops/${area}/<handle>.md\` for full parameter and response details (\`*\` = required).`,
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
  }

  return { files, areaByHandle, areas, manPages, responseShapes };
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
