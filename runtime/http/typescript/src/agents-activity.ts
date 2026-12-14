/*
Semantic activity-feed projection (`Verb -> Object -> Outcome`) over AgentRun
transcripts, VfsSessionMetrics, AgentApproval rows, and Lease/checkpoint state (#943).

Pure, deterministic, transport-agnostic, and viewer-audience-safe.
*/

import { modelContentText, type ModelContentBlock } from './providers/model.js';
import type { VfsSessionMetrics } from './vfs/index.js';

export type ActivityClass =
  | 'message'
  | 'api_op'
  | 'file_edit'
  | 'bash'
  | 'approval'
  | 'error'
  | 'plan'
  | 'thought'
  | 'lifecycle'
  | 'generic'
  | 'suppressed';

export type ActivitySalience = 'loud' | 'normal' | 'quiet' | 'suppressed';

export type ActivityStatus = 'pending' | 'running' | 'waiting' | 'succeeded' | 'failed' | 'denied';

export interface ActivityObject {
  readonly label: string;
  readonly table?: string;
  readonly key?: string;
}

export interface ActivityItem {
  /** Stable ID for in-place UI updates (correlated by toolCallId, approvalId, or entry seq). */
  readonly id: string;
  readonly class: ActivityClass;
  readonly salience: ActivitySalience;
  /** Current lifecycle state; mutated in place rather than duplicated. */
  readonly status: ActivityStatus;
  /** Concise outcome-first sentence: e.g. "Cancelled order #1042 -> succeeded". */
  readonly headline: string;
  /** Structured verb/object/outcome components for rich UI rendering and i18n. */
  readonly verb: string;
  readonly object: ActivityObject;
  readonly outcome?: string;
  readonly startedAt: string;
  readonly finishedAt?: string;
  readonly durationMs?: number;
  /** Progressive disclosure: raw redacted args, stdout/stderr, diff, approval details on demand. */
  readonly detail?: Readonly<Record<string, unknown>>;
}

export type ActivityLiveStateKind =
  | 'waiting_for_model'
  | 'waiting_for_approval'
  | 'waiting_for_subagent'
  | 'waiting_for_action'
  | 'waiting_for_reply'
  | 'running'
  | 'idle'
  | 'timed_out'
  | 'done';

export interface ActivityLiveState {
  readonly state: ActivityLiveStateKind;
  readonly label: string;
  readonly since?: string;
  readonly approvalId?: string;
  readonly actionId?: string;
  readonly subagentRunIds?: readonly string[];
}

export interface ActivityOperationMeta {
  readonly handle: string;
  readonly title?: string;
  readonly verb?: string;
  readonly table?: string;
  readonly readOnly?: boolean;
}

export interface ActivitySchemaDisplay {
  /** Map of MCP/VFS operation handle -> display metadata from @docs / @display. */
  readonly operations?: Readonly<Record<string, ActivityOperationMeta>>;
  /** Map of table name -> singular display label. */
  readonly tables?: Readonly<Record<string, string>>;
  /**
   * Viewer-scoped row title lookup (keyed by `${table}:${key}`):
   * - string: resolved title the viewer is permitted by @audience to see
   * - null: viewer lacks @audience access (projection falls back to "restricted record")
   */
  readonly resolvedLabels?: Readonly<Record<string, string | null>>;
}

export interface ActivityTranscriptEntry {
  readonly at?: string;
  readonly kind: string;
  readonly role?: string;
  readonly content?: string | readonly ModelContentBlock[];
  readonly thinking?: string;
  readonly toolCallId?: string;
  readonly toolCalls?: readonly { readonly id: string; readonly name: string; readonly input: unknown }[];
  readonly model?: string;
  readonly usage?: unknown;
  readonly providerState?: unknown;
  readonly tool?: string;
  readonly args?: unknown;
  readonly outcome?: string;
  readonly untrusted?: boolean;
  readonly ref?: string;
}

export interface ActivityApprovalRow {
  readonly id: string;
  readonly operation: string;
  readonly operationClass?: string;
  readonly params?: unknown;
  readonly summary?: string;
  readonly state: string;
  readonly requestedAt?: string | Date;
  readonly decidedBy?: string | null;
  readonly decidedVia?: string | null;
  readonly decidedAt?: string | Date | null;
}

export interface ActivityRunRecord {
  readonly id: string;
  readonly status: string;
  readonly outcome?: string | null;
  readonly detail?: string | null;
  readonly agentName?: string;
  readonly waitingFor?: string | null;
  readonly input?: Readonly<Record<string, unknown>> | null;
  readonly createdAt?: string | Date;
  readonly startedAt?: string | Date | null;
  readonly endedAt?: string | Date | null;
  readonly leaseHeartbeatAt?: string | Date | null;
  readonly leaseExpiresAt?: string | Date | null;
}

export interface ActivityViewerPrincipal {
  readonly subject?: string;
  readonly kind?: string;
  readonly permissions?: readonly string[];
  /** Optional set of `${table}:${key}` keys the viewer is allowed to inspect; when set, unlisted targets render as "restricted record". */
  readonly visibleRecords?: ReadonlySet<string>;
}

export interface ProjectRunActivityInput {
  readonly run: ActivityRunRecord;
  readonly transcript: readonly ActivityTranscriptEntry[];
  readonly approvals?: readonly ActivityApprovalRow[];
  readonly vfsMetrics?: VfsSessionMetrics;
  readonly schemaDisplay?: ActivitySchemaDisplay;
  readonly viewerPrincipal?: ActivityViewerPrincipal;
  readonly includeSuppressed?: boolean;
  readonly raw?: boolean;
  readonly limit?: number;
  readonly before?: string;
  readonly maxDetailBytes?: number;
  readonly redact?: (value: unknown) => unknown;
  readonly now?: Date;
}

export interface ProjectRunActivityResult {
  readonly runId: string;
  readonly items: readonly ActivityItem[];
  readonly liveState: ActivityLiveState;
  readonly nextBefore?: string;
  readonly total: number;
  readonly rawTranscript?: readonly ActivityTranscriptEntry[];
}

export const DEFAULT_MAX_ACTIVITY_DETAIL_BYTES = 8192;

const textEncoder = new TextEncoder();

const MESSAGE_TOOLS = new Set(['message_party', 'message_user', 'comments_post', 'reply', 'ask_principal', 'report_to_coordinator']);
const FILE_EDIT_TOOLS = new Set([
  'file_attachment',
  'write',
  'edit',
  'write_file',
  'edit_file',
  'vfs_write_file',
  'vfs_edit_file',
  'save_script',
  'delete_script',
  'vfs_save_script',
  'vfs_delete_script',
  'script_save',
  'script_delete',
  'memory_set',
  'memory_patch',
  'memory_delete',
]);
const BASH_TOOLS = new Set(['bash', 'vfs_bash', 'shell', 'exec', 'terminal']);
const CODE_RUN_TOOLS = new Set(['run_ts', 'vfs_run_ts']);
const PLAN_TOOLS = new Set(['todo', 'todo_write', 'update_plan', 'checklist']);
const READ_ONLY_BUILTIN_TOOLS = new Set([
  'search',
  'web_search',
  'places_search',
  'list_attachments',
  'read_attachment',
  'read_file',
  'vfs_read_file',
  'script_list',
  'script_get',
  'memory_list',
  'memory_get',
  'search_tools',
  'discover_tools',
  'link_reference',
]);

const REFUSAL_STATUSES = new Set([403, 409, 422, 428]);

function isoOf(value: string | Date | null | undefined, fallback: string): string {
  if (!value) return fallback;
  if (value instanceof Date) return value.toISOString();
  return String(value);
}

function durationBetween(start?: string, end?: string): number | undefined {
  if (!start || !end) return undefined;
  const s = Date.parse(start);
  const e = Date.parse(end);
  if (!Number.isFinite(s) || !Number.isFinite(e) || e < s) return undefined;
  return e - s;
}

function defaultRedact(value: unknown): unknown {
  if (typeof value === 'string') {
    return value
      .replace(/grant_[A-Za-z0-9._-]+/gu, '[REDACTED]')
      .replace(/Bearer\s+[A-Za-z0-9._~+/=-]+/giu, 'Bearer [REDACTED]');
  }
  if (Array.isArray(value)) return value.map(v => defaultRedact(v));
  if (value && typeof value === 'object') {
    const out: Record<string, unknown> = {};
    for (const [k, v] of Object.entries(value as Record<string, unknown>)) {
      if (k === 'providerState' || k === 'authorization' || k === 'token' || k === 'secret' || k === 'password') {
        out[k] = '[REDACTED]';
      } else {
        out[k] = defaultRedact(v);
      }
    }
    return out;
  }
  return value;
}

function capDetail(detail: Record<string, unknown> | undefined, maxBytes: number): Record<string, unknown> | undefined {
  if (!detail || Object.keys(detail).length === 0) return undefined;
  const serialized = JSON.stringify(detail);
  if (textEncoder.encode(serialized).byteLength <= maxBytes) return detail;
  // Shrink largest string fields first, then fall back to a truncated preview envelope.
  const copy: Record<string, unknown> = { ...detail };
  for (const key of Object.keys(copy)) {
    const val = copy[key];
    if (typeof val === 'string' && val.length > 512) {
      copy[key] = `${val.slice(0, 512)}… [truncated]`;
    }
  }
  if (textEncoder.encode(JSON.stringify(copy)).byteLength <= maxBytes) {
    return { ...copy, _truncated: true };
  }
  const preview = serialized.slice(0, Math.max(128, Math.floor(maxBytes * 0.75)));
  return { _truncated: true, preview: `${preview}…` };
}

const API_PRESENTATION_VALUE_FLAGS = new Set(['fields', 'select']);
const API_PRESENTATION_BOOL_FLAGS = new Set(['count', 'compact']);

function isSimpleSingleApiCommand(command: string): { readonly handle: string; readonly args: Record<string, unknown> } | null {
  const trimmed = command.trim();
  if (!trimmed) return null;
  // Compound shell commands (pipes, chains, redirections, subshells) stay `bash`!
  if (/[|;&<>`$()]|\n/u.test(trimmed)) return null;
  const tokens = trimmed.match(/(?:[^\s"']+|"[^"]*"|'[^']*')+/gu);
  if (!tokens || tokens.length < 2) return null;
  if (tokens[0] !== 'api') return null;
  let idx = 1;
  if (tokens[idx] === 'call') idx += 1;
  const handle = tokens[idx];
  if (!handle || handle === 'list' || handle === 'help' || handle.startsWith('-')) return null;
  const args: Record<string, unknown> = {};
  for (let i = idx + 1; i < tokens.length; i++) {
    const tok = tokens[i]!;
    if (tok.startsWith('{') || tok.startsWith("'{" ) || tok.startsWith('"{')) {
      const unquoted = tok.replace(/^['"]|['"]$/gu, '');
      try {
        const parsed = JSON.parse(unquoted);
        if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
          Object.assign(args, parsed);
        }
      } catch {
        // Ignore unparseable JSON snippet.
      }
      continue;
    }
    if (tok.startsWith('--')) {
      const stripped = tok.slice(2);
      const eqIdx = stripped.indexOf('=');
      const rawFlag = eqIdx > 0 ? stripped.slice(0, eqIdx) : stripped;
      if (API_PRESENTATION_VALUE_FLAGS.has(rawFlag)) {
        if (eqIdx < 0) {
          const next = tokens[i + 1];
          if (next && !next.startsWith('--')) i += 1;
        }
        continue;
      }
      if (API_PRESENTATION_BOOL_FLAGS.has(rawFlag)) {
        continue;
      }
      if (eqIdx > 0) {
        const k = camelCase(stripped.slice(0, eqIdx));
        args[k] = unquote(stripped.slice(eqIdx + 1));
      } else if (stripped.startsWith('no-')) {
        args[camelCase(stripped.slice(3))] = false;
      } else {
        const k = camelCase(stripped);
        const next = tokens[i + 1];
        if (next && !next.startsWith('--')) {
          args[k] = unquote(next);
          i += 1;
        } else {
          args[k] = true;
        }
      }
    }
  }
  return { handle, args };
}

function extractApiHandlesInCompoundCommand(command: string): string[] {
  const handles: string[] = [];
  const re = /(?:^|[|;&\n]\s*)api\s+(?:call\s+)?([a-zA-Z0-9_.-]+)/gu;
  for (const m of command.matchAll(re)) {
    const h = m[1];
    if (h && h !== 'list' && h !== 'help' && !handles.includes(h)) handles.push(h);
  }
  return handles;
}

function camelCase(s: string): string {
  return s.replace(/-([a-z])/gu, (_, c: string) => c.toUpperCase());
}

function unquote(s: string): string {
  if ((s.startsWith('"') && s.endsWith('"')) || (s.startsWith("'") && s.endsWith("'"))) {
    return s.slice(1, -1);
  }
  return s;
}

function humanizeHandle(handle: string): { readonly verb: string; readonly target: string; readonly readOnly: boolean } {
  const parts = handle.replace(/[.-]/gu, '_').split('_').filter(Boolean);
  if (parts.length === 0) return { verb: 'Called', target: handle, readOnly: false };
  const first = parts[0]!.toLowerCase();
  const last = parts[parts.length - 1]!.toLowerCase();
  const verbMap: Record<string, { verb: string; readOnly: boolean }> = {
    get: { verb: 'Read', readOnly: true },
    list: { verb: 'Listed', readOnly: true },
    find: { verb: 'Searched', readOnly: true },
    search: { verb: 'Searched', readOnly: true },
    read: { verb: 'Read', readOnly: true },
    fetch: { verb: 'Fetched', readOnly: true },
    create: { verb: 'Created', readOnly: false },
    add: { verb: 'Added', readOnly: false },
    update: { verb: 'Updated', readOnly: false },
    edit: { verb: 'Edited', readOnly: false },
    patch: { verb: 'Patched', readOnly: false },
    delete: { verb: 'Deleted', readOnly: false },
    remove: { verb: 'Removed', readOnly: false },
    cancel: { verb: 'Cancelled', readOnly: false },
    approve: { verb: 'Approved', readOnly: false },
    deny: { verb: 'Denied', readOnly: false },
    send: { verb: 'Sent', readOnly: false },
    post: { verb: 'Posted', readOnly: false },
    submit: { verb: 'Submitted', readOnly: false },
    refund: { verb: 'Refunded', readOnly: false },
    archive: { verb: 'Archived', readOnly: false },
    assign: { verb: 'Assigned', readOnly: false },
  };
  if (verbMap[first]) {
    const rest = parts.slice(1).join(' ');
    return { verb: verbMap[first]!.verb, target: rest || handle, readOnly: verbMap[first]!.readOnly };
  }
  if (verbMap[last]) {
    const rest = parts.slice(0, -1).join(' ');
    return { verb: verbMap[last]!.verb, target: rest || handle, readOnly: verbMap[last]!.readOnly };
  }
  return { verb: 'Ran', target: handle, readOnly: false };
}

function singularize(word: string): string {
  const trimmed = word.trim();
  if (trimmed.endsWith('ies') && trimmed.length > 4) return `${trimmed.slice(0, -3)}y`;
  if (trimmed.endsWith('s') && !trimmed.endsWith('ss') && trimmed.length > 3) return trimmed.slice(0, -1);
  return trimmed;
}

function isKnownApiOp(name: string, schemaDisplay?: ActivitySchemaDisplay): boolean {
  if (schemaDisplay?.operations && name in schemaDisplay.operations) return true;
  // Standard schema-generated MCP CRUD/action tool handles follow verb_noun or noun_verb naming.
  return /^(?:get|list|create|update|delete|patch|cancel|approve|deny|refund|archive|submit|send|post)_[a-z0-9_]+$|^[a-z0-9]+_(?:get|list|create|update|delete|patch|cancel|approve|deny|refund|archive|submit|send|post)$/iu.test(
    name
  );
}

function extractTargetKey(args: unknown): string | undefined {
  if (!args || typeof args !== 'object' || Array.isArray(args)) return undefined;
  const rec = args as Record<string, unknown>;
  for (const candidate of ['id', 'key', 'orderId', 'slug', 'recordId', 'targetKey']) {
    const val = rec[candidate];
    if (typeof val === 'string' && val.trim()) return val.trim();
    if (typeof val === 'number' && Number.isFinite(val)) return String(val);
  }
  return undefined;
}

function resolveObjectLabel(params: {
  readonly baseLabel: string;
  readonly table?: string;
  readonly key?: string;
  readonly schemaDisplay?: ActivitySchemaDisplay;
  readonly viewerPrincipal?: ActivityViewerPrincipal;
}): ActivityObject {
  const { baseLabel, table, key, schemaDisplay, viewerPrincipal } = params;
  if (table && key) {
    const refKey = `${table}:${key}`;
    if (viewerPrincipal?.visibleRecords && !viewerPrincipal.visibleRecords.has(refKey)) {
      return { label: 'restricted record', table };
    }
    if (schemaDisplay?.resolvedLabels && refKey in schemaDisplay.resolvedLabels) {
      const resolved = schemaDisplay.resolvedLabels[refKey];
      if (resolved === null) {
        return { label: 'restricted record', table };
      }
      return { label: resolved, table, key };
    }
    const tableLabel = schemaDisplay?.tables?.[table] ?? singularize(table);
    return { label: `${tableLabel} #${key}`, table, key };
  }
  if (key) {
    return { label: `${singularize(baseLabel)} #${key}`, ...(table ? { table } : {}), key };
  }
  return { label: baseLabel, ...(table ? { table } : {}) };
}

function parseToolOutcome(rawText: string): {
  readonly isError: boolean;
  readonly denied: boolean;
  readonly status?: number;
  readonly summary: string;
  readonly parsed?: Record<string, unknown>;
} {
  const trimmed = rawText.trim();
  if (!trimmed) return { isError: false, denied: false, summary: 'succeeded' };
  let parsed: Record<string, unknown> | undefined;
  try {
    const obj = JSON.parse(trimmed);
    if (obj && typeof obj === 'object' && !Array.isArray(obj)) {
      parsed = obj as Record<string, unknown>;
    }
  } catch {
    // Plain text tool output.
  }

  if (parsed) {
    const status = typeof parsed.status === 'number' ? parsed.status : undefined;
    const isErrorFlag = Boolean(parsed.isError || parsed.error || (status !== undefined && status >= 400));
    if (status !== undefined && REFUSAL_STATUSES.has(status)) {
      const code = typeof parsed.code === 'string' ? parsed.code : typeof parsed.title === 'string' ? parsed.title : `HTTP ${status}`;
      return {
        isError: true,
        denied: status === 403 || status === 428,
        status,
        summary: `refused (${status} ${code})`,
        parsed,
      };
    }
    if (isErrorFlag) {
      const msg =
        typeof parsed.detail === 'string'
          ? parsed.detail
          : typeof parsed.error === 'string'
            ? parsed.error
            : typeof parsed.message === 'string'
              ? parsed.message
              : 'failed';
      return { isError: true, denied: false, ...(status !== undefined ? { status } : {}), summary: msg.slice(0, 120), parsed };
    }
    if (Array.isArray(parsed.rows)) {
      return { isError: false, denied: false, summary: `${parsed.rows.length} rows`, parsed };
    }
    if (Array.isArray(parsed.items)) {
      return { isError: false, denied: false, summary: `${parsed.items.length} items`, parsed };
    }
    if (Array.isArray(parsed.entries)) {
      return { isError: false, denied: false, summary: `${parsed.entries.length} entries`, parsed };
    }
    if (typeof parsed.status === 'string' && parsed.status) {
      return { isError: false, denied: false, summary: parsed.status, parsed };
    }
    if (typeof parsed.state === 'string' && parsed.state) {
      return { isError: false, denied: false, summary: parsed.state, parsed };
    }
    return { isError: false, denied: false, summary: 'succeeded', parsed };
  }

  if (/^(?:error|failed|forbidden|refused|denied)\b/iu.test(trimmed)) {
    return { isError: true, denied: /forbidden|denied/iu.test(trimmed), summary: trimmed.slice(0, 120) };
  }
  const lineCount = trimmed.split('\n').length;
  return { isError: false, denied: false, summary: lineCount > 1 ? `${lineCount} lines` : trimmed.slice(0, 80) };
}

function formatHeadline(verb: string, objectLabel: string, outcome?: string): string {
  const left = objectLabel ? `${verb} ${objectLabel}`.trim() : verb;
  return outcome ? `${left} -> ${outcome}` : left;
}

function buildApiOpPresentation(params: {
  readonly handle: string;
  readonly args: unknown;
  readonly schemaDisplay?: ActivitySchemaDisplay;
  readonly viewerPrincipal?: ActivityViewerPrincipal;
}): {
  readonly verb: string;
  readonly object: ActivityObject;
  readonly readOnly: boolean;
} {
  const { handle, args, schemaDisplay, viewerPrincipal } = params;
  const meta = schemaDisplay?.operations?.[handle];
  const inferred = humanizeHandle(handle);
  const verb = meta?.verb ?? inferred.verb;
  const readOnly = meta?.readOnly ?? inferred.readOnly;
  const table = meta?.table ?? (inferred.target !== handle ? inferred.target.replace(/\s+/gu, '_') : undefined);
  const key = extractTargetKey(args);
  const baseLabel = meta?.title ?? inferred.target;
  const object = resolveObjectLabel({ baseLabel, ...(table ? { table } : {}), ...(key ? { key } : {}), schemaDisplay, viewerPrincipal });
  return { verb, object, readOnly };
}

function synthesizeLiveState(run: ActivityRunRecord, approvals: readonly ActivityApprovalRow[], now: Date): ActivityLiveState {
  const status = String(run.status ?? 'queued');
  const input = (run.input ?? {}) as Record<string, unknown>;
  const checkpoint = (input._checkpoint && typeof input._checkpoint === 'object' ? (input._checkpoint as Record<string, unknown>) : undefined);
  const waitingFor = (typeof run.waitingFor === 'string' && run.waitingFor) || (typeof checkpoint?.waitingFor === 'string' ? checkpoint.waitingFor : undefined);
  const since = isoOf(run.startedAt ?? run.createdAt, now.toISOString());

  if (status === 'done' || status === 'failed' || status === 'cancelled') {
    const outcome = run.outcome ? String(run.outcome) : status;
    return {
      state: 'done',
      label: `Run finished (${outcome})`,
      since: isoOf(run.endedAt ?? run.startedAt ?? run.createdAt, now.toISOString()),
    };
  }

  const pendingApproval = approvals.find(a => a.state === 'pending');
  if (waitingFor === 'approval' || pendingApproval) {
    return {
      state: 'waiting_for_approval',
      label: pendingApproval?.summary ? `Waiting for approval: ${pendingApproval.summary}` : 'Waiting for approval',
      since: isoOf(pendingApproval?.requestedAt ?? run.startedAt ?? run.createdAt, now.toISOString()),
      ...(pendingApproval ? { approvalId: pendingApproval.id } : typeof checkpoint?.approvalId === 'string' ? { approvalId: checkpoint.approvalId } : {}),
    };
  }

  if (waitingFor === 'subagents') {
    const subagentRunIds = Array.isArray(checkpoint?.subagentRunIds) ? checkpoint.subagentRunIds.map(String) : undefined;
    return {
      state: 'waiting_for_subagent',
      label: subagentRunIds?.length ? `Waiting for ${subagentRunIds.length} sub-agent(s)` : 'Waiting for sub-agent',
      since,
      ...(subagentRunIds ? { subagentRunIds } : {}),
    };
  }

  if (waitingFor === 'action') {
    return {
      state: 'waiting_for_action',
      label: 'Waiting for user action submission',
      since,
      ...(typeof checkpoint?.actionId === 'string' ? { actionId: checkpoint.actionId } : {}),
    };
  }

  if (waitingFor === 'reply') {
    return {
      state: 'waiting_for_reply',
      label: 'Waiting for reply',
      since,
    };
  }

  if (run.leaseExpiresAt) {
    const exp = Date.parse(isoOf(run.leaseExpiresAt, ''));
    if (Number.isFinite(exp) && exp < now.getTime()) {
      return {
        state: 'timed_out',
        label: 'Run lease expired; awaiting recovery',
        since: isoOf(run.leaseExpiresAt, now.toISOString()),
      };
    }
  }

  if (status === 'running') {
    return {
      state: 'waiting_for_model',
      label: 'Waiting for model response',
      since: isoOf(run.leaseHeartbeatAt ?? run.startedAt ?? run.createdAt, now.toISOString()),
    };
  }

  return {
    state: 'idle',
    label: status === 'queued' ? 'Queued to start' : 'Idle',
    since,
  };
}

/**
 * Pure, deterministic semantic projection over an AgentRun's transcript, approvals,
 * optional VfsSessionMetrics, and Lease/checkpoint state (#943).
 */
export function projectRunActivity(input: ProjectRunActivityInput): ProjectRunActivityResult {
  const now = input.now ?? new Date();
  const fallbackAt = isoOf(input.run.startedAt ?? input.run.createdAt, now.toISOString());
  const redactFn = input.redact ?? defaultRedact;
  const maxDetailBytes = Math.max(256, Math.floor(input.maxDetailBytes ?? DEFAULT_MAX_ACTIVITY_DETAIL_BYTES));
  const approvals = input.approvals ?? [];
  const runTerminalFailure = ['failed', 'cancelled'].includes(String(input.run.status));

  // Mutable working list indexed by stable ID for in-place lifecycle correlation.
  const orderedIds: string[] = [];
  const byId = new Map<string, ActivityItem>();
  const upsert = (item: ActivityItem): void => {
    if (!byId.has(item.id)) orderedIds.push(item.id);
    byId.set(item.id, item);
  };

  // Track VFS API calls & Code Mode execution cursors so bash and run_ts calls correlate cleanly.
  const vfsApiCalls = input.vfsMetrics?.apiCalls ?? [];
  let vfsApiCursor = 0;
  const vfsCodeExecs = input.vfsMetrics?.codeExecutions ?? [];
  let vfsCodeCursor = 0;

  let roundIndex = 0;
  for (let idx = 0; idx < input.transcript.length; idx++) {
    const entry = input.transcript[idx]!;
    const at = entry.at ?? fallbackAt;

    if (entry.kind === 'task') {
      const text = String(redactFn(modelContentText(entry.content)) ?? '').trim();
      if (!text) {
        upsert({
          id: `seq:${idx}`,
          class: 'suppressed',
          salience: 'suppressed',
          status: 'succeeded',
          headline: 'Empty task',
          verb: 'Started',
          object: { label: 'run' },
          startedAt: at,
          finishedAt: at,
        });
      } else {
        upsert({
          id: `seq:${idx}`,
          class: 'lifecycle',
          salience: 'normal',
          status: 'succeeded',
          headline: `Started run -> ${text.slice(0, 100)}`,
          verb: 'Started',
          object: { label: input.run.agentName ?? 'agent run' },
          outcome: text.slice(0, 100),
          startedAt: at,
          finishedAt: at,
          detail: capDetail({ task: text }, maxDetailBytes),
        });
      }
      continue;
    }

    if (entry.kind === 'compaction') {
      upsert({
        id: `seq:${idx}`,
        class: 'lifecycle',
        salience: 'quiet',
        status: 'succeeded',
        headline: 'Compacted conversation history -> succeeded',
        verb: 'Compacted',
        object: { label: 'conversation history' },
        outcome: 'succeeded',
        startedAt: at,
        finishedAt: at,
        detail: capDetail({ summary: redactFn(modelContentText(entry.content)) }, maxDetailBytes),
      });
      continue;
    }

    if (entry.kind === 'note') {
      const text = String(redactFn(modelContentText(entry.content)) ?? '').trim();
      if (!text || /^keepalive|^heartbeat/iu.test(text)) {
        upsert({
          id: `seq:${idx}`,
          class: 'suppressed',
          salience: 'suppressed',
          status: 'succeeded',
          headline: text || 'keepalive',
          verb: 'Tick',
          object: { label: 'keepalive' },
          startedAt: at,
          finishedAt: at,
        });
        continue;
      }
      if (/^model_failed:/iu.test(text) || /^error:/iu.test(text) || /budget|timeout|timed out/iu.test(text)) {
        upsert({
          id: `seq:${idx}`,
          class: 'error',
          salience: 'loud',
          status: 'failed',
          headline: `Run error -> ${text.slice(0, 120)}`,
          verb: 'Failed',
          object: { label: input.run.agentName ?? 'run' },
          outcome: text.slice(0, 120),
          startedAt: at,
          finishedAt: at,
          detail: capDetail({ message: text }, maxDetailBytes),
        });
        continue;
      }
      if (/^\[steer/iu.test(text) || /steered/iu.test(text)) {
        upsert({
          id: `seq:${idx}`,
          class: 'lifecycle',
          salience: 'normal',
          status: 'succeeded',
          headline: `Steered run -> ${text.slice(0, 100)}`,
          verb: 'Steered',
          object: { label: 'run' },
          outcome: text.slice(0, 100),
          startedAt: at,
          finishedAt: at,
          detail: capDetail({ note: text }, maxDetailBytes),
        });
        continue;
      }
      upsert({
        id: `seq:${idx}`,
        class: 'lifecycle',
        salience: 'quiet',
        status: 'succeeded',
        headline: text.slice(0, 120),
        verb: 'Noted',
        object: { label: 'run' },
        outcome: text.slice(0, 120),
        startedAt: at,
        finishedAt: at,
        detail: capDetail({ note: text }, maxDetailBytes),
      });
      continue;
    }

    if (entry.kind === 'credential') {
      upsert({
        id: `seq:${idx}`,
        class: 'suppressed',
        salience: 'suppressed',
        status: 'succeeded',
        headline: `Used credential ${entry.ref ?? 'ref'}`,
        verb: 'Used',
        object: { label: entry.ref ?? 'credential' },
        startedAt: at,
        finishedAt: at,
      });
      continue;
    }

    if (entry.kind === 'completion') {
      roundIndex += 1;
      const thoughtText = typeof entry.thinking === 'string' ? String(redactFn(entry.thinking) ?? '').trim() : '';
      if (thoughtText) {
        const thoughtId = `thought:${roundIndex}`;
        const prev = byId.get(thoughtId);
        const merged = prev && typeof prev.detail?.thinking === 'string' ? `${prev.detail.thinking}\n${thoughtText}` : thoughtText;
        upsert({
          id: thoughtId,
          class: 'thought',
          salience: 'quiet',
          status: 'succeeded',
          headline: `Thought -> ${merged.slice(0, 100)}`,
          verb: 'Thought',
          object: { label: 'reasoning' },
          outcome: merged.slice(0, 100),
          startedAt: prev?.startedAt ?? at,
          finishedAt: at,
          detail: capDetail({ thinking: merged }, maxDetailBytes),
        });
      }

      const contentText = String(redactFn(modelContentText(entry.content)) ?? '').trim();
      const calls = entry.toolCalls ?? [];
      if (contentText && calls.length === 0) {
        const msgId = `assistant:${roundIndex}`;
        const prev = byId.get(msgId);
        const merged = prev && typeof prev.detail?.text === 'string' ? `${prev.detail.text}\n${contentText}` : contentText;
        upsert({
          id: msgId,
          class: 'message',
          salience: 'normal',
          status: 'succeeded',
          headline: `Responded -> ${merged.slice(0, 120)}`,
          verb: 'Responded',
          object: { label: 'response' },
          outcome: merged.slice(0, 120),
          startedAt: prev?.startedAt ?? at,
          finishedAt: at,
          detail: capDetail({ text: merged, ...(entry.model ? { model: entry.model } : {}) }, maxDetailBytes),
        });
      } else if (!contentText && !thoughtText && calls.length === 0) {
        upsert({
          id: `seq:${idx}`,
          class: 'suppressed',
          salience: 'suppressed',
          status: 'succeeded',
          headline: 'Empty model chunk',
          verb: 'Chunk',
          object: { label: 'empty' },
          startedAt: at,
          finishedAt: at,
        });
      }

      for (const call of calls) {
        const callId = String(call.id);
        const toolName = String(call.name);
        const redactedInput = redactFn(call.input);
        const inputObj = redactedInput && typeof redactedInput === 'object' && !Array.isArray(redactedInput) ? (redactedInput as Record<string, unknown>) : {};

        if (BASH_TOOLS.has(toolName)) {
          const cmd = typeof inputObj.command === 'string' ? inputObj.command : '';
          const simpleApi = isSimpleSingleApiCommand(cmd);
          if (simpleApi) {
            // Lift simple `./vfs` `api <handle>` calls into an identical `api_op` card as direct MCP calls!
            const vfsRec = vfsApiCalls[vfsApiCursor]?.tool === simpleApi.handle ? vfsApiCalls[vfsApiCursor++] : undefined;
            const mergedArgs = { ...simpleApi.args, ...(vfsRec?.args ?? {}) };
            const pres = buildApiOpPresentation({
              handle: simpleApi.handle,
              args: mergedArgs,
              schemaDisplay: input.schemaDisplay,
              viewerPrincipal: input.viewerPrincipal,
            });
            upsert({
              id: callId,
              class: 'api_op',
              salience: pres.readOnly ? 'quiet' : 'normal',
              status: 'running',
              headline: formatHeadline(pres.verb, pres.object.label, 'running'),
              verb: pres.verb,
              object: pres.object,
              outcome: 'running',
              startedAt: at,
              detail: capDetail({ tool: simpleApi.handle, args: redactFn(mergedArgs), transport: 'vfs' }, maxDetailBytes),
            });
            continue;
          }

          if (/^todo\b/u.test(cmd.trim())) {
            upsert({
              id: callId,
              class: 'plan',
              salience: 'quiet',
              status: 'running',
              headline: `Updated checklist -> running`,
              verb: 'Updated',
              object: { label: 'checklist' },
              outcome: 'running',
              startedAt: at,
              detail: capDetail({ command: cmd }, maxDetailBytes),
            });
            continue;
          }

          const childHandles = extractApiHandlesInCompoundCommand(cmd);
          const childApiOps = childHandles.map(h => {
            const vfsRec = vfsApiCalls[vfsApiCursor]?.tool === h ? vfsApiCalls[vfsApiCursor++] : undefined;
            return { handle: h, ...(vfsRec ? { ok: vfsRec.ok, status: vfsRec.status, durationMs: vfsRec.durationMs } : {}) };
          });
          const shortCmd = cmd.trim().slice(0, 64) || toolName;
          upsert({
            id: callId,
            class: 'bash',
            salience: 'normal',
            status: 'running',
            headline: formatHeadline('Ran', shortCmd, 'running'),
            verb: 'Ran',
            object: { label: shortCmd },
            outcome: 'running',
            startedAt: at,
            detail: capDetail(
              { command: cmd, ...(childApiOps.length > 0 ? { childApiOps } : {}) },
              maxDetailBytes
            ),
          });
          continue;
        }

        if (CODE_RUN_TOOLS.has(toolName)) {
          const execRec = vfsCodeExecs[vfsCodeCursor++];
          const scriptTarget =
            typeof inputObj.path === 'string' && inputObj.path.trim()
              ? inputObj.path.trim()
              : execRec?.entryPath ?? '<inline>.ts';
          const checkOnly = inputObj.checkOnly === true || execRec?.checkOnly === true;
          const verb = checkOnly ? 'Checked' : 'Ran';
          const childApiOps =
            execRec && execRec.apiCallCount > 0
              ? vfsApiCalls.slice(vfsApiCursor, vfsApiCursor + execRec.apiCallCount).map(r => ({
                  handle: r.tool,
                  ok: r.ok,
                  ...(r.status !== undefined ? { status: r.status } : {}),
                  durationMs: r.durationMs,
                }))
              : [];
          if (execRec && execRec.apiCallCount > 0) {
            vfsApiCursor += execRec.apiCallCount;
          }
          upsert({
            id: callId,
            class: 'bash',
            salience: checkOnly ? 'quiet' : 'normal',
            status: 'running',
            headline: formatHeadline(verb, scriptTarget, 'running'),
            verb,
            object: { label: scriptTarget },
            outcome: 'running',
            startedAt: at,
            detail: capDetail(
              {
                tool: toolName,
                transport: 'vfs-codemode',
                entryPath: scriptTarget,
                ...(execRec
                  ? {
                      executor: execRec.executor,
                      apiCallCount: execRec.apiCallCount,
                      writeCallCount: execRec.writeCallCount,
                      ...(execRec.mutations.length > 0 ? { mutations: redactFn(execRec.mutations) } : {}),
                    }
                  : {}),
                ...(childApiOps.length > 0 ? { childApiOps } : {}),
              },
              maxDetailBytes
            ),
          });
          continue;
        }

        if (MESSAGE_TOOLS.has(toolName)) {
          const target = typeof inputObj.to === 'string' ? inputObj.to : typeof inputObj.party === 'string' ? inputObj.party : 'recipient';
          upsert({
            id: callId,
            class: 'message',
            salience: 'normal',
            status: 'running',
            headline: formatHeadline('Messaged', target, 'running'),
            verb: 'Messaged',
            object: { label: target },
            outcome: 'running',
            startedAt: at,
            detail: capDetail({ tool: toolName, args: redactedInput }, maxDetailBytes),
          });
          continue;
        }

        if (FILE_EDIT_TOOLS.has(toolName)) {
          const target = String(inputObj.slug ?? inputObj.path ?? inputObj.filename ?? inputObj.name ?? 'file');
          const verb =
            toolName === 'memory_delete' ||
            toolName === 'delete_script' ||
            toolName === 'vfs_delete_script' ||
            toolName === 'script_delete'
              ? 'Deleted'
              : toolName === 'save_script' || toolName === 'vfs_save_script' || toolName === 'script_save'
                ? 'Saved'
                : 'Edited';
          upsert({
            id: callId,
            class: 'file_edit',
            salience: 'normal',
            status: 'running',
            headline: formatHeadline(verb, target, 'running'),
            verb,
            object: { label: target },
            outcome: 'running',
            startedAt: at,
            detail: capDetail({ tool: toolName, args: redactedInput }, maxDetailBytes),
          });
          continue;
        }

        if (PLAN_TOOLS.has(toolName)) {
          upsert({
            id: callId,
            class: 'plan',
            salience: 'quiet',
            status: 'running',
            headline: 'Updated plan -> running',
            verb: 'Updated',
            object: { label: 'plan' },
            outcome: 'running',
            startedAt: at,
            detail: capDetail({ tool: toolName, args: redactedInput }, maxDetailBytes),
          });
          continue;
        }

        if (isKnownApiOp(toolName, input.schemaDisplay) || READ_ONLY_BUILTIN_TOOLS.has(toolName)) {
          const pres = buildApiOpPresentation({
            handle: toolName,
            args: redactedInput,
            schemaDisplay: input.schemaDisplay,
            viewerPrincipal: input.viewerPrincipal,
          });
          const readOnly = pres.readOnly || READ_ONLY_BUILTIN_TOOLS.has(toolName);
          upsert({
            id: callId,
            class: 'api_op',
            salience: readOnly ? 'quiet' : 'normal',
            status: 'running',
            headline: formatHeadline(pres.verb, pres.object.label, 'running'),
            verb: pres.verb,
            object: pres.object,
            outcome: 'running',
            startedAt: at,
            detail: capDetail({ tool: toolName, args: redactedInput, transport: 'mcp' }, maxDetailBytes),
          });
          continue;
        }

        // Unrecognized custom/extension tool: honest fallback to 'generic' with zero fabricated semantics!
        upsert({
          id: callId,
          class: 'generic',
          salience: 'normal',
          status: 'running',
          headline: formatHeadline('Called', toolName, 'running'),
          verb: 'Called',
          object: { label: toolName },
          outcome: 'running',
          startedAt: at,
          detail: capDetail({ tool: toolName, args: redactedInput }, maxDetailBytes),
        });
      }
      continue;
    }

    if (entry.kind === 'message' && entry.role === 'tool' && entry.toolCallId) {
      const callId = String(entry.toolCallId);
      const existing = byId.get(callId);
      const resultText = String(redactFn(modelContentText(entry.content)) ?? '');
      const parsed = parseToolOutcome(resultText);
      if (existing) {
        const nextStatus: ActivityStatus = parsed.denied ? 'denied' : parsed.isError ? 'failed' : 'succeeded';
        const nextClass: ActivityClass = parsed.isError && existing.class !== 'approval' ? 'error' : existing.class;
        const nextSalience: ActivitySalience = parsed.isError || parsed.denied ? 'loud' : existing.salience;
        const durationMs = durationBetween(existing.startedAt, at);
        upsert({
          ...existing,
          class: nextClass,
          salience: nextSalience,
          status: nextStatus,
          outcome: parsed.summary,
          headline: formatHeadline(existing.verb, existing.object.label, parsed.summary),
          finishedAt: at,
          ...(durationMs !== undefined ? { durationMs } : {}),
          detail: capDetail(
            { ...(existing.detail ?? {}), result: parsed.parsed ?? resultText },
            maxDetailBytes
          ),
        });
      } else {
        const toolName = entry.tool ?? 'tool';
        const nextStatus: ActivityStatus = parsed.denied ? 'denied' : parsed.isError ? 'failed' : 'succeeded';
        upsert({
          id: callId,
          class: parsed.isError ? 'error' : 'generic',
          salience: parsed.isError ? 'loud' : 'normal',
          status: nextStatus,
          verb: 'Called',
          object: { label: toolName },
          outcome: parsed.summary,
          headline: formatHeadline('Called', toolName, parsed.summary),
          startedAt: at,
          finishedAt: at,
          detail: capDetail({ tool: toolName, result: parsed.parsed ?? resultText }, maxDetailBytes),
        });
      }
      continue;
    }

    if (entry.kind === 'call') {
      const toolName = entry.tool ?? 'tool';
      const outcome = entry.outcome ?? 'done';
      if (outcome === 'done') {
        // Already represented by the correlated toolCall/toolResult pair; suppress duplicate audit trail line.
        upsert({
          id: `call-audit:${idx}`,
          class: 'suppressed',
          salience: 'suppressed',
          status: 'succeeded',
          headline: `Audit ${toolName} -> done`,
          verb: 'Audited',
          object: { label: toolName },
          outcome,
          startedAt: at,
          finishedAt: at,
        });
      } else if (outcome === 'approval_required') {
        upsert({
          id: `call-audit:${idx}`,
          class: 'approval',
          salience: 'loud',
          status: 'waiting',
          headline: formatHeadline('Awaiting approval for', toolName, 'pending'),
          verb: 'Awaiting approval for',
          object: { label: toolName },
          outcome: 'pending',
          startedAt: at,
          detail: capDetail({ tool: toolName, args: redactFn(entry.args), outcome }, maxDetailBytes),
        });
      } else {
        upsert({
          id: `call-audit:${idx}`,
          class: 'error',
          salience: 'loud',
          status: outcome === 'tool_not_allowed' || outcome === 'refused' ? 'denied' : 'failed',
          headline: formatHeadline('Refused', toolName, outcome),
          verb: 'Refused',
          object: { label: toolName },
          outcome,
          startedAt: at,
          finishedAt: at,
          detail: capDetail({ tool: toolName, args: redactFn(entry.args), outcome }, maxDetailBytes),
        });
      }
      continue;
    }
  }

  // Correlate AgentApproval rows into stable `approval:<id>` cards (mutated in place across pending -> approved/denied).
  for (const appr of approvals) {
    const apprId = `approval:${appr.id}`;
    const state = String(appr.state ?? 'pending');
    const status: ActivityStatus =
      state === 'approved' || state === 'used'
        ? 'succeeded'
        : state === 'denied'
          ? 'denied'
          : state === 'superseded'
            ? 'failed'
            : 'waiting';
    const startedAt = isoOf(appr.requestedAt, fallbackAt);
    const finishedAt = appr.decidedAt ? isoOf(appr.decidedAt, fallbackAt) : undefined;
    const durationMs = durationBetween(startedAt, finishedAt);
    const label = appr.summary?.trim() || appr.operation;
    upsert({
      id: apprId,
      class: 'approval',
      salience: 'loud',
      status,
      verb: status === 'waiting' ? 'Awaiting approval' : 'Approval',
      object: { label },
      outcome: state,
      headline: formatHeadline(status === 'waiting' ? 'Awaiting approval for' : 'Approval for', label, state),
      startedAt,
      ...(finishedAt ? { finishedAt } : {}),
      ...(durationMs !== undefined ? { durationMs } : {}),
      detail: capDetail(
        {
          approvalId: appr.id,
          operation: appr.operation,
          operationClass: appr.operationClass,
          state,
          params: redactFn(appr.params),
          ...(appr.decidedBy ? { decidedBy: appr.decidedBy } : {}),
          ...(appr.decidedVia ? { decidedVia: appr.decidedVia } : {}),
        },
        maxDetailBytes
      ),
    });
  }

  // Transition orphan pending/running tool calls on crashed/cancelled runs cleanly to failed ("interrupted").
  if (runTerminalFailure) {
    const endAt = isoOf(input.run.endedAt, fallbackAt);
    for (const id of orderedIds) {
      const item = byId.get(id)!;
      if (item.status === 'running' || item.status === 'pending') {
        const durationMs = durationBetween(item.startedAt, endAt);
        byId.set(id, {
          ...item,
          status: 'failed',
          salience: 'loud',
          outcome: 'interrupted',
          headline: formatHeadline(item.verb, item.object.label, 'interrupted'),
          finishedAt: endAt,
          ...(durationMs !== undefined ? { durationMs } : {}),
        });
      }
    }
  }

  // Never go dark: emit an explicit lifecycle state card whenever the run is live/waiting/timed_out.
  const liveState = synthesizeLiveState(input.run, approvals, now);
  if (liveState.state !== 'done') {
    upsert({
      id: `lifecycle:live`,
      class: 'lifecycle',
      salience: liveState.state === 'waiting_for_approval' || liveState.state === 'timed_out' ? 'loud' : 'normal',
      status: liveState.state === 'timed_out' ? 'failed' : 'waiting',
      verb: 'State',
      object: { label: liveState.state },
      outcome: liveState.label,
      headline: liveState.label,
      startedAt: liveState.since ?? fallbackAt,
      detail: capDetail(
        {
          liveState: liveState.state,
          ...(liveState.approvalId ? { approvalId: liveState.approvalId } : {}),
          ...(liveState.actionId ? { actionId: liveState.actionId } : {}),
          ...(liveState.subagentRunIds ? { subagentRunIds: liveState.subagentRunIds } : {}),
        },
        maxDetailBytes
      ),
    });
  }

  let items = orderedIds.map(id => byId.get(id)!);
  if (!input.includeSuppressed) {
    items = items.filter(it => it.class !== 'suppressed' && it.salience !== 'suppressed');
  }
  const total = items.length;

  // Optional cursor windowing (`?before=<id>&limit=<n>`).
  if (input.before) {
    const cutIdx = items.findIndex(it => it.id === input.before);
    if (cutIdx >= 0) {
      items = items.slice(0, cutIdx);
    }
  }
  let nextBefore: string | undefined;
  if (input.limit !== undefined && input.limit > 0 && items.length > input.limit) {
    const start = items.length - input.limit;
    items = items.slice(start);
    nextBefore = items[0]?.id;
  }

  const rawTranscript = input.raw
    ? input.transcript.map(e => {
        const sanitized = redactFn(e) as ActivityTranscriptEntry;
        return sanitized;
      })
    : undefined;

  return {
    runId: input.run.id,
    items,
    liveState,
    ...(nextBefore ? { nextBefore } : {}),
    total,
    ...(rawTranscript ? { rawTranscript } : {}),
  };
}
