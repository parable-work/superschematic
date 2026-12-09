/*
Hidden lifecycle hooks (_Stop, _PostCompact), advisory reply guard, and
tri-state usage/billing-identity accounting for @agents (#941).
*/

import type { McpCallOutcome, McpTool } from './mcp.js';

/** Reports whether a tool name is a hidden internal lifecycle hook (bare name prefixed with `_`, e.g. `_Stop`, `_PostCompact`) (#941). */
export function isHiddenLifecycleHookName(name: string): boolean {
  const bare = name.includes('.') ? name.slice(name.lastIndexOf('.') + 1) : name;
  return bare.startsWith('_');
}

export const DEFAULT_STOP_MAX_REJECTIONS = 2;
export const DEFAULT_MAX_REPLY_REMINDERS = 2;
export const DEFAULT_HOOK_TIMEOUT_MS = 5000;
export const DEFAULT_MAX_HOOK_RESULT_BYTES = 16 * 1024;
export const SILENT_TURN_MAX_OUTPUT_TOKENS = 12;

export const DEFAULT_REPLY_TOOL_NAMES: readonly string[] = [
  'message_party',
  'reply',
  'comments_post',
  'message_user',
];

export type TriStateCount =
  | { readonly state: 'unseen' }
  | { readonly state: 'exact'; readonly value: number }
  | { readonly state: 'poisoned'; readonly reason: 'missing_on_usage_round' | 'overflow' };

export type PricingIdentityState =
  | { readonly state: 'unseen' }
  | { readonly state: 'proven'; readonly provider: string; readonly model: string }
  | { readonly state: 'poisoned'; readonly reason: 'mixed_models' | 'unproven_model' };

export type UsageIntegrity = 'exact' | 'partial' | 'poisoned';

export interface RunTriStateUsage {
  readonly cacheReadTokens: TriStateCount;
  readonly cacheWriteTokens: TriStateCount;
  readonly pricingIdentity: PricingIdentityState;
  readonly usageIntegrity: UsageIntegrity;
}

export const UNSEEN_COUNT: TriStateCount = { state: 'unseen' };
export const UNSEEN_PRICING: PricingIdentityState = { state: 'unseen' };

/**
 * Folds one round's optional cache token count into a tri-state accumulator (#941):
 * - Explicit `0` folds as `Exact(0)` and remains distinct from `undefined`.
 * - Any usage-bearing round omitting the field permanently transitions to `Poisoned`.
 * - Non-usage-bearing rounds leave the accumulator unchanged.
 */
export function foldTriStateCount(
  current: TriStateCount,
  reported: number | null | undefined,
  isUsageBearingRound: boolean
): TriStateCount {
  if (!isUsageBearingRound) return current;
  if (current.state === 'poisoned') return current;
  if (reported === undefined || reported === null || typeof reported !== 'number' || !Number.isFinite(reported) || reported < 0) {
    return { state: 'poisoned', reason: 'missing_on_usage_round' };
  }
  const base = current.state === 'exact' ? current.value : 0;
  const next = base + Math.trunc(reported);
  if (!Number.isSafeInteger(next) || next < base) {
    return { state: 'poisoned', reason: 'overflow' };
  }
  return { state: 'exact', value: next };
}

/**
 * Folds one round's `(provider, model)` billing identity into a tri-state accumulator (#941):
 * - Consistent `(provider, model)` across all usage-bearing rounds remains `Proven`.
 * - Missing provider/model or fallback to a second model transitions permanently to `Poisoned`.
 */
export function foldPricingIdentity(
  current: PricingIdentityState,
  provider: string | null | undefined,
  model: string | null | undefined,
  isUsageBearingRound: boolean
): PricingIdentityState {
  if (!isUsageBearingRound) return current;
  if (current.state === 'poisoned') return current;
  const p = typeof provider === 'string' ? provider.trim() : '';
  const m = typeof model === 'string' ? model.trim() : '';
  if (!p || !m) {
    return { state: 'poisoned', reason: 'unproven_model' };
  }
  if (current.state === 'unseen') {
    return { state: 'proven', provider: p, model: m };
  }
  if (current.provider !== p || current.model !== m) {
    return { state: 'poisoned', reason: 'mixed_models' };
  }
  return current;
}

/** Derives the persisted run-level usage integrity classification (`exact | partial | poisoned`). */
export function computeUsageIntegrity(
  cacheRead: TriStateCount,
  cacheWrite: TriStateCount,
  pricing: PricingIdentityState
): UsageIntegrity {
  if (cacheRead.state === 'poisoned' || cacheWrite.state === 'poisoned' || pricing.state === 'poisoned') {
    return 'poisoned';
  }
  if (cacheRead.state === 'exact' && cacheWrite.state === 'exact' && pricing.state === 'proven') {
    return 'exact';
  }
  return 'partial';
}

/** Extracts an exact integer count for persistence in a nullable SQL BIGINT column, or null when unseen/poisoned. */
export function exactCountOrNull(state: TriStateCount): number | null {
  return state.state === 'exact' ? state.value : null;
}

/** Rehydrates stored tri-state usage accumulators from a persisted `AgentRun` row. */
export function readStoredTriStateUsage(run: Readonly<Record<string, unknown>>): RunTriStateUsage {
  const input = (run.input && typeof run.input === 'object' ? (run.input as Record<string, unknown>) : {}) as Record<string, unknown>;
  const saved = input._usageTriState && typeof input._usageTriState === 'object' ? (input._usageTriState as Record<string, unknown>) : undefined;

  const parseCount = (raw: unknown, colVal: unknown): TriStateCount => {
    if (raw && typeof raw === 'object') {
      const r = raw as Record<string, unknown>;
      if (r.state === 'exact' && typeof r.value === 'number' && Number.isFinite(r.value)) {
        return { state: 'exact', value: Math.trunc(r.value) };
      }
      if (r.state === 'poisoned') {
        return { state: 'poisoned', reason: r.reason === 'overflow' ? 'overflow' : 'missing_on_usage_round' };
      }
      if (r.state === 'unseen') return UNSEEN_COUNT;
    }
    if (typeof colVal === 'number' && Number.isFinite(colVal)) {
      return { state: 'exact', value: Math.trunc(colVal) };
    }
    return UNSEEN_COUNT;
  };

  const parsePricing = (raw: unknown): PricingIdentityState => {
    if (raw && typeof raw === 'object') {
      const r = raw as Record<string, unknown>;
      if (r.state === 'proven' && typeof r.provider === 'string' && typeof r.model === 'string') {
        return { state: 'proven', provider: r.provider, model: r.model };
      }
      if (r.state === 'poisoned') {
        return { state: 'poisoned', reason: r.reason === 'mixed_models' ? 'mixed_models' : 'unproven_model' };
      }
      if (r.state === 'unseen') return UNSEEN_PRICING;
    }
    return UNSEEN_PRICING;
  };

  const cacheReadTokens = parseCount(saved?.cacheReadTokens, run.cacheReadTokens);
  const cacheWriteTokens = parseCount(saved?.cacheWriteTokens, run.cacheWriteTokens);
  const pricingIdentity = parsePricing(run.pricingIdentity ?? saved?.pricingIdentity);
  const usageIntegrity = computeUsageIntegrity(cacheReadTokens, cacheWriteTokens, pricingIdentity);
  return { cacheReadTokens, cacheWriteTokens, pricingIdentity, usageIntegrity };
}

/** Partitions tools into model-visible tools and internal `_`-prefixed hidden lifecycle hooks (#941). */
export function partitionVisibleAndHookTools<T extends { readonly name: string }>(
  tools: readonly T[]
): { readonly visible: T[]; readonly hooks: T[] } {
  const visible: T[] = [];
  const hooks: T[] = [];
  for (const t of tools) {
    if (isHiddenLifecycleHookName(t.name)) hooks.push(t);
    else visible.push(t);
  }
  return { visible, hooks };
}

export type LifecycleHookName = '_Stop' | '_PostCompact';

export interface LifecycleHookProvider {
  readonly name?: string;
  callHook(hookName: LifecycleHookName, payload: Readonly<Record<string, unknown>>): Promise<string | McpCallOutcome | null | undefined>;
}

export interface CallLifecycleHooksOptions {
  readonly timeoutMs?: number;
  readonly maxResultBytes?: number;
  readonly onWarn?: (message: string, details?: Readonly<Record<string, unknown>>) => void;
}

const textEncoder = new TextEncoder();

function truncateUtf8Bytes(text: string, maxBytes: number): string {
  if (maxBytes <= 0) return '';
  if (textEncoder.encode(text).byteLength <= maxBytes) return text;
  let lo = 0;
  let hi = text.length;
  while (lo < hi) {
    const mid = Math.ceil((lo + hi) / 2);
    if (textEncoder.encode(text.slice(0, mid)).byteLength <= maxBytes) lo = mid;
    else hi = mid - 1;
  }
  return text.slice(0, lo);
}

function extractHookText(outcome: string | McpCallOutcome | null | undefined): string {
  if (outcome === undefined || outcome === null) return '';
  if (typeof outcome === 'string') return outcome.trim();
  if ('problem' in outcome) return '';
  if ('content' in outcome) {
    return outcome.content
      .map(c => (c.type === 'text' ? c.text : ''))
      .filter(Boolean)
      .join('\n')
      .trim();
  }
  const res = outcome.result;
  if (res === undefined || res === null) return '';
  if (typeof res === 'string') return res.trim();
  if (typeof res === 'object') {
    const rec = res as Record<string, unknown>;
    if (typeof rec.text === 'string') return rec.text.trim();
    if (typeof rec.message === 'string') return rec.message.trim();
    if (typeof rec.objection === 'string') return rec.objection.trim();
    if (typeof rec.content === 'string') return rec.content.trim();
  }
  return JSON.stringify(res).trim();
}

async function runWithTimeout<T>(promise: Promise<T>, timeoutMs: number, label: string): Promise<T> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  try {
    return await Promise.race([
      promise,
      new Promise<never>((_, reject) => {
        timer = setTimeout(() => reject(new Error(`${label} timed out after ${timeoutMs}ms`)), timeoutMs);
      }),
    ]);
  } finally {
    if (timer !== undefined) clearTimeout(timer);
  }
}

/**
 * Invokes registered hidden lifecycle hooks (`_Stop` / `_PostCompact`) with strict timeout
 * (`5000ms` default) and bounded output (`16 KiB` default). Failures log warnings and never crash a turn.
 */
export async function callLifecycleHooks(
  providers: readonly LifecycleHookProvider[],
  hookName: LifecycleHookName,
  payload: Readonly<Record<string, unknown>>,
  options: CallLifecycleHooksOptions = {}
): Promise<string> {
  if (providers.length === 0) return '';
  const timeoutMs = Math.max(10, Math.floor(options.timeoutMs ?? DEFAULT_HOOK_TIMEOUT_MS));
  const maxResultBytes = Math.max(64, Math.floor(options.maxResultBytes ?? DEFAULT_MAX_HOOK_RESULT_BYTES));
  const parts: string[] = [];

  for (let i = 0; i < providers.length; i++) {
    const provider = providers[i]!;
    const label = provider.name ? `${provider.name}.${hookName}` : `hook[${i}].${hookName}`;
    try {
      const raw = await runWithTimeout(Promise.resolve(provider.callHook(hookName, payload)), timeoutMs, label);
      const text = extractHookText(raw);
      if (text.length > 0) {
        parts.push(truncateUtf8Bytes(text, maxResultBytes));
      }
    } catch (err) {
      options.onWarn?.(`lifecycle hook ${label} failed: ${err instanceof Error ? err.message : String(err)}`, {
        hook: hookName,
        provider: provider.name ?? `hook[${i}]`,
      });
    }
  }

  if (parts.length === 0) return '';
  return truncateUtf8Bytes(parts.join('\n\n'), maxResultBytes).trim();
}

/** Builds an advisory reply reminder that nudges the model to publish a reply while explicitly licensing deliberate silence. */
export function buildReplyGuardReminder(replyToolNames: readonly string[] = DEFAULT_REPLY_TOOL_NAMES): string {
  const names = replyToolNames.length > 0 ? replyToolNames.join(', ') : DEFAULT_REPLY_TOOL_NAMES.join(', ');
  return (
    `You are about to end this turn without having called an outbound reply tool (${names}). ` +
    `Your plain assistant text is internal and not delivered to the user/party unless you call one of those tools. ` +
    `If a response is needed, call the appropriate reply tool now. ` +
    `If deliberate silence is genuinely the right action (for example, no reply is expected or appropriate), you may finish without calling a reply tool.`
  );
}

/** Detects a likely silent-death turn: no reply tool attempted, empty assistant text, and <= 12 output tokens. */
export function isSilentTurn(params: {
  readonly replyAttempted: boolean;
  readonly content: string;
  readonly outputTokens: number;
}): boolean {
  return !params.replyAttempted && params.content.trim().length === 0 && params.outputTokens <= SILENT_TURN_MAX_OUTPUT_TOKENS;
}

/** Combines `_Stop` hook objections and `requireReply` reminder into a single feedback round sharing one rejection budget slot. */
export function combineStopFeedback(hookObjection: string, replyReminder: string): string {
  const parts = [hookObjection.trim(), replyReminder.trim()].filter(Boolean);
  return parts.join('\n\n');
}

/** Creates a LifecycleHookProvider adapter from any McpToolSet exposing `callHook`. */
export function lifecycleProviderFromMcp(toolSet: {
  readonly callHook?: (name: string, args: Readonly<Record<string, unknown>>) => Promise<McpCallOutcome | undefined>;
}, name = 'mcp'): LifecycleHookProvider | null {
  if (typeof toolSet.callHook !== 'function') return null;
  const fn = toolSet.callHook.bind(toolSet);
  return {
    name,
    callHook: (hookName, payload) => fn(hookName, payload),
  };
}

export { type McpTool };
