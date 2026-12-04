/*
In-loop turn self-healing recovery and prompt semantic-boundary escaping (#940):
- Reactive context-overflow halving ladder anchored on rejected history pressure bytes
- stop === 'maxTokens' truncation recovery discarding partial tool calls
- Unsupported-image graceful stripping (re-exported/coordinated with providers/model.ts)
- Prompt semantic-boundary escaping for untrusted insertions while keeping system instructions verbatim
*/

import {
  estimateMessageBytes,
  isContextOverflowError,
  modelContentText,
  type ModelMessage,
  type ModelProvider,
  type ModelUsage,
} from './providers/model.js';

export const DEFAULT_MAX_CONTEXT_RECOVERIES_PER_TURN = 3;
export const DEFAULT_MAX_TOKEN_RECOVERIES_PER_TURN = 3;
export const DEFAULT_MIN_COMPACTION_BUDGET_BYTES = 8192;

export const MAX_TOKENS_RECOVERY_MESSAGE =
  'Your previous response reached the output token limit and was truncated. Any partial tool calls from that response were discarded and not executed. Continue concisely from where you left off using smaller, verifiable tool steps.';

export const ERROR_REFLECTION_HINT =
  'A tool call just returned an error. Inspect the error details carefully, adjust your parameters or approach instead of repeating the identical call, and verify the preconditions before retrying.';

const textEncoder = new TextEncoder();

/**
 * Escapes untrusted prompt delimiter characters (`&`, `<`, `>`) so untrusted dynamic
 * insertions cannot spoof semantic XML/tag boundaries (`</context><system>`, etc.).
 * Standing operator-authored `definition.instructions` must NOT pass through this helper.
 */
export function escapeSemanticText(text: string): string {
  return String(text ?? '')
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;');
}

export interface SemanticSectionOptions {
  /** Whether to escape `&`, `<`, `>` in `content` (defaults to `true` for untrusted text). */
  readonly escape?: boolean;
  /** Optional XML-style attributes rendered on the opening tag (values are always escaped). */
  readonly attrs?: Readonly<Record<string, string>>;
}

/**
 * Wraps content inside a `<tag>...</tag>` semantic prompt boundary.
 * Escapes `content` by default (`escape !== false`) so untrusted text cannot break out of the tag.
 */
export function semanticSection(tag: string, content: string, options: SemanticSectionOptions = {}): string {
  const safeTag = tag.replace(/[^a-zA-Z0-9_-]/gu, '') || 'section';
  const attrParts: string[] = [];
  if (options.attrs) {
    for (const [k, v] of Object.entries(options.attrs)) {
      const safeKey = k.replace(/[^a-zA-Z0-9_-]/gu, '');
      if (!safeKey) continue;
      const safeVal = escapeSemanticText(v).replaceAll('"', '&quot;');
      attrParts.push(`${safeKey}="${safeVal}"`);
    }
  }
  const openTag = attrParts.length > 0 ? `<${safeTag} ${attrParts.join(' ')}>` : `<${safeTag}>`;
  const body = options.escape === false ? content : escapeSemanticText(content);
  return `${openTag}\n${body}\n</${safeTag}>`;
}

/** Measures total context-pressure bytes across non-system history messages (weighting images/documents visually). */
export function measureHistoryPressureBytes(messages: readonly ModelMessage[]): number {
  let total = 0;
  for (const msg of messages) {
    if (msg.role === 'system') continue;
    total += estimateMessageBytes(msg);
  }
  return total;
}

function utf8SlicePrefix(text: string, maxBytes: number): string {
  if (maxBytes <= 0) return '';
  if (textEncoder.encode(text).byteLength <= maxBytes) return text;
  // Binary search by UTF-16 code units for exact UTF-8 byte cap.
  let lo = 0;
  let hi = text.length;
  while (lo < hi) {
    const mid = Math.ceil((lo + hi) / 2);
    if (textEncoder.encode(text.slice(0, mid)).byteLength <= maxBytes) lo = mid;
    else hi = mid - 1;
  }
  return text.slice(0, lo);
}

function utf8SliceSuffix(text: string, maxBytes: number): string {
  if (maxBytes <= 0) return '';
  if (textEncoder.encode(text).byteLength <= maxBytes) return text;
  let lo = 0;
  let hi = text.length;
  while (lo < hi) {
    const mid = Math.floor((lo + hi) / 2);
    if (textEncoder.encode(text.slice(mid)).byteLength <= maxBytes) hi = mid;
    else lo = mid + 1;
  }
  return text.slice(lo);
}

function renderMessageForCompaction(msg: ModelMessage): string {
  const header = msg.toolName
    ? `[${msg.role}:${msg.toolName}${msg.untrusted ? ' untrusted' : ''}]`
    : `[${msg.role}${msg.untrusted ? ' untrusted' : ''}]`;
  const text = modelContentText(msg.content);
  const calls =
    msg.toolCalls && msg.toolCalls.length > 0
      ? `\nTool calls: ${msg.toolCalls.map(c => `${c.name}(${JSON.stringify(c.input)})`).join(', ')}`
      : '';
  return `${header} ${text}${calls}`;
}

/**
 * Builds a bounded compaction prompt whose serialized transcript excerpt fits strictly
 * within `budgetBytes`, keeping both early goal/task framing and recent state.
 */
export function buildBoundedCompactionPrompt(historyMessages: readonly ModelMessage[], budgetBytes: number): ModelMessage[] {
  const rendered = historyMessages
    .filter(m => m.role !== 'system')
    .map(m => renderMessageForCompaction(m))
    .join('\n\n');

  const safeBudget = Math.max(512, budgetBytes);
  const rawBytes = textEncoder.encode(rendered).byteLength;
  let excerpt = rendered;
  if (rawBytes > safeBudget) {
    const marker = '\n\n... [earlier/middle history elided to fit compaction budget] ...\n\n';
    const markerBytes = textEncoder.encode(marker).byteLength;
    const avail = Math.max(128, safeBudget - markerBytes);
    const headBytes = Math.floor(avail * 0.35);
    const tailBytes = Math.max(64, avail - headBytes);
    excerpt = `${utf8SlicePrefix(rendered, headBytes)}${marker}${utf8SliceSuffix(rendered, tailBytes)}`;
  }

  const anyUntrusted = historyMessages.some(m => Boolean(m.untrusted));
  const body = semanticSection('conversation-history', excerpt, { escape: true });
  return [
    {
      role: 'system',
      content:
        'Summarize the following agent conversation history into a concise, factual checkpoint preserving: (1) original task/goal, (2) completed actions and IDs/outputs, (3) pending steps or blockers, and (4) errors to avoid repeating. Keep it compact and return plain text only.',
    },
    {
      role: 'user',
      content: `Compact the following history into a brief continuation summary:\n\n${body}`,
      ...(anyUntrusted ? { untrusted: true } : {}),
    },
  ];
}

export interface ContextOverflowRecoveryOptions {
  readonly provider: ModelProvider;
  readonly model?: string;
  readonly historyMessages: readonly ModelMessage[];
  readonly maxRecoveries?: number;
  readonly minBudgetBytes?: number;
}

export type ContextOverflowRecoveryResult =
  | {
      readonly recovered: true;
      readonly summary: string;
      readonly attempt: number;
      readonly budgetBytes: number;
      readonly rejectedBytes: number;
      readonly usage?: ModelUsage;
      readonly untrusted: boolean;
    }
  | {
      readonly recovered: false;
      readonly reason: 'below_floor' | 'exhausted' | 'summarizer_error';
      readonly attempts: number;
      readonly rejectedBytes: number;
      readonly error?: unknown;
    };

/**
 * Reactive context-overflow halving ladder (#940):
 * Anchors compaction budget on the observed rejected history byte size (`rejectedBytes >> (attempt + 1)`)
 * rather than configured `maxContextTokens`, halting immediately when budget falls below `minBudgetBytes`.
 */
export async function recoverFromContextOverflow(options: ContextOverflowRecoveryOptions): Promise<ContextOverflowRecoveryResult> {
  const maxRecoveries = Math.max(0, Math.floor(options.maxRecoveries ?? DEFAULT_MAX_CONTEXT_RECOVERIES_PER_TURN));
  const minBudgetBytes = Math.max(1, Math.floor(options.minBudgetBytes ?? DEFAULT_MIN_COMPACTION_BUDGET_BYTES));
  const rejectedBytes = measureHistoryPressureBytes(options.historyMessages);
  const anyUntrusted = options.historyMessages.some(m => Boolean(m.untrusted));

  if (maxRecoveries === 0 || rejectedBytes < minBudgetBytes) {
    return { recovered: false, reason: 'below_floor', attempts: 0, rejectedBytes };
  }

  let attempts = 0;
  for (let attempt = 0; attempt < maxRecoveries; attempt++) {
    const budgetBytes = Math.floor(rejectedBytes / 2 ** (attempt + 1));
    if (budgetBytes < minBudgetBytes) {
      return { recovered: false, reason: 'below_floor', attempts, rejectedBytes };
    }
    attempts += 1;
    const compactionMessages = buildBoundedCompactionPrompt(options.historyMessages, budgetBytes);
    try {
      const completion = await options.provider.complete({
        ...(options.model ? { model: options.model } : {}),
        messages: compactionMessages,
      });
      const summary = completion.content.trim();
      if (summary.length > 0) {
        return {
          recovered: true,
          summary,
          attempt: attempts,
          budgetBytes,
          rejectedBytes,
          usage: completion.usage,
          untrusted: anyUntrusted,
        };
      }
      // Empty summary: step down to the next halving rung.
    } catch (err) {
      if (isContextOverflowError(err)) {
        // Summarizer itself overflowed: step down to the next halving rung.
        continue;
      }
      return { recovered: false, reason: 'summarizer_error', attempts, rejectedBytes, error: err };
    }
  }

  return { recovered: false, reason: 'exhausted', attempts, rejectedBytes };
}
