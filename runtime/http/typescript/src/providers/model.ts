/*
The model provider (D159): completes one turn of an agent run (D158) with
the tools the run's role allows, and reports what the turn used. Content
from outside, a tool result that carries an inbound message, a web page or
a document, is marked untrusted, and a provider passes the mark on in the
way its API takes it. No credential value is ever in a message: a
credential reaches only the runner (credentials.ts).
*/

/** One multimodal content block of a ModelMessage. */
export type ModelContentBlock =
  | { readonly type: 'text'; readonly text: string }
  | { readonly type: 'image'; readonly mediaType: string; readonly dataBase64: string }
  | { readonly type: 'document'; readonly mediaType: 'application/pdf'; readonly dataBase64: string; readonly title?: string }
  | {
      readonly type: 'document_ref';
      readonly fileId?: string;
      readonly name: string;
      readonly bytes: number;
      readonly mediaType: string;
      readonly objectKey?: string;
    };

/** Flattens a ModelMessage's string or multimodal content blocks to plain text (for providers or logs needing text). */
export function modelContentText(content: string | readonly ModelContentBlock[] | undefined): string {
  if (content === undefined) return '';
  if (typeof content === 'string') return content;
  return content
    .map(block => {
      if (block.type === 'text') return block.text;
      if (block.type === 'document_ref') return `[${block.mediaType}: ${block.name} (${block.bytes} bytes)]`;
      if (block.type === 'document') return `[PDF document: ${block.title ?? 'untitled'}]`;
      return `[Image: ${block.mediaType}]`;
    })
    .filter(Boolean)
    .join('\n');
}

function base64ByteLength(b64: string): number {
  const clean = b64.replace(/\s+/gu, '');
  if (clean.length === 0) return 0;
  const padding = clean.endsWith('==') ? 2 : clean.endsWith('=') ? 1 : 0;
  return Math.max(0, Math.floor((clean.length * 3) / 4) - padding);
}

/** Replaces base64 image/document payloads with compact document_ref placeholders before storing transcripts. */
export function stripBinaryContentBlocks(content: string | readonly ModelContentBlock[]): string | readonly ModelContentBlock[] {
  if (typeof content === 'string') return content;
  return content.map(block => {
    if (block.type === 'image') {
      return { type: 'document_ref', name: 'image', mediaType: block.mediaType, bytes: base64ByteLength(block.dataBase64) };
    }
    if (block.type === 'document') {
      return { type: 'document_ref', name: block.title ?? 'document.pdf', mediaType: block.mediaType, bytes: base64ByteLength(block.dataBase64) };
    }
    return block;
  });
}

/** Typed classification of model provider failures for in-loop turn self-healing (#940). */
export type ModelProviderErrorKind = 'contextOverflow' | 'unsupportedImage' | 'rateLimit' | 'providerError';

/** Structured error thrown by ModelProvider implementations to trigger typed recovery paths (#940). */
export class ModelProviderError extends Error {
  readonly kind: ModelProviderErrorKind;
  readonly status?: number;
  readonly code?: string;
  readonly retryable: boolean;

  constructor(
    kind: ModelProviderErrorKind,
    message: string,
    options?: { readonly status?: number; readonly code?: string; readonly retryable?: boolean; readonly cause?: unknown }
  ) {
    super(message, options?.cause !== undefined ? { cause: options.cause } : undefined);
    this.name = 'ModelProviderError';
    this.kind = kind;
    if (options?.status !== undefined) this.status = options.status;
    if (options?.code !== undefined) this.code = options.code;
    this.retryable = options?.retryable ?? (kind === 'rateLimit');
  }
}

const CONTEXT_OVERFLOW_PATTERNS: readonly RegExp[] = [
  /context_length_exceeded/iu,
  /context[_ -]?window[_ -]?exceeded/iu,
  /maximum context length/iu,
  /prompt is too long/iu,
  /input is too long/iu,
  /request too large/iu,
  /exceeds the (?:model(?:'s)? )?(?:maximum )?(?:context|token) (?:length|limit|window)/iu,
  /too many (?:input )?tokens/iu,
  /token limit exceeded/iu,
];

const UNSUPPORTED_IMAGE_PATTERNS: readonly RegExp[] = [
  /unsupported[_ -]?image/iu,
  /does not support image/iu,
  /images? (?:are|is) not supported/iu,
  /image[_ -]?input[_ -]?not[_ -]?supported/iu,
  /vision (?:is )?not supported/iu,
  /multimodal.*not supported/iu,
  /cannot process image/iu,
  /model does not accept image/iu,
];

function errorTextAndCode(err: unknown): { text: string; code: string; status?: number } {
  if (!err || typeof err !== 'object') return { text: String(err ?? ''), code: '' };
  const rec = err as Record<string, unknown>;
  const nested = rec.error && typeof rec.error === 'object' ? (rec.error as Record<string, unknown>) : undefined;
  const parts: string[] = [];
  if (typeof rec.message === 'string') parts.push(rec.message);
  if (typeof nested?.message === 'string') parts.push(nested.message);
  if (typeof rec.code === 'string') parts.push(rec.code);
  if (typeof nested?.code === 'string') parts.push(nested.code);
  if (typeof nested?.type === 'string') parts.push(nested.type);
  const code = String(rec.code ?? nested?.code ?? nested?.type ?? '');
  const status = typeof rec.status === 'number' ? rec.status : typeof rec.statusCode === 'number' ? rec.statusCode : undefined;
  return { text: parts.join(' '), code, ...(status !== undefined ? { status } : {}) };
}

/** Reports whether a provider error represents a context-window overflow (HTTP 400 context_length_exceeded, etc.). */
export function isContextOverflowError(err: unknown): boolean {
  if (err instanceof ModelProviderError) return err.kind === 'contextOverflow';
  if (err && typeof err === 'object' && (err as Record<string, unknown>).kind === 'contextOverflow') return true;
  const { text, code } = errorTextAndCode(err);
  const combined = `${code} ${text}`;
  return CONTEXT_OVERFLOW_PATTERNS.some(re => re.test(combined));
}

/** Reports whether a provider error indicates the active model does not support image input blocks. */
export function isUnsupportedImageError(err: unknown): boolean {
  if (err instanceof ModelProviderError) return err.kind === 'unsupportedImage';
  if (err && typeof err === 'object' && (err as Record<string, unknown>).kind === 'unsupportedImage') return true;
  const { text, code } = errorTextAndCode(err);
  const combined = `${code} ${text}`;
  return UNSUPPORTED_IMAGE_PATTERNS.some(re => re.test(combined));
}

/** Visual-token byte weight used when estimating context pressure for image blocks (~1200 tokens * 4 bytes/token). */
export const VISUAL_IMAGE_PRESSURE_BYTES = 4800;
/** Visual-token byte weight used when estimating context pressure for PDF document blocks. */
export const VISUAL_DOCUMENT_PRESSURE_BYTES = 12_000;

const modelTextEncoder = new TextEncoder();

/** Estimates context-pressure bytes for message content, weighting images/documents by visual-token equivalent rather than base64 length. */
export function estimateModelContentBytes(content: string | readonly ModelContentBlock[] | undefined): number {
  if (content === undefined) return 0;
  if (typeof content === 'string') return modelTextEncoder.encode(content).byteLength;
  let total = 0;
  for (const block of content) {
    if (block.type === 'text') total += modelTextEncoder.encode(block.text).byteLength;
    else if (block.type === 'image') total += VISUAL_IMAGE_PRESSURE_BYTES;
    else if (block.type === 'document') total += VISUAL_DOCUMENT_PRESSURE_BYTES;
    else if (block.type === 'document_ref') total += modelTextEncoder.encode(`[${block.mediaType}: ${block.name} (${block.bytes} bytes)]`).byteLength;
  }
  return total;
}

/** Estimates context-pressure bytes for a single ModelMessage including tool calls and metadata. */
export function estimateMessageBytes(msg: ModelMessage): number {
  let bytes = estimateModelContentBytes(msg.content);
  if (msg.toolCalls && msg.toolCalls.length > 0) {
    bytes += modelTextEncoder.encode(JSON.stringify(msg.toolCalls)).byteLength;
  }
  if (msg.toolCallId) bytes += msg.toolCallId.length;
  if (msg.toolName) bytes += msg.toolName.length;
  return bytes;
}

/** Placeholder text inserted in place of image blocks when the active model rejects multimodal images (#940). */
export const UNSUPPORTED_IMAGE_PLACEHOLDER =
  'The active model does not support image input; the image was removed so this turn can continue.';

/**
 * Walks messages and replaces `type: 'image'` blocks inside `role: 'tool'` and `role: 'user'`
 * entries with a text placeholder while preserving `toolCallId` and `toolName` pairing.
 */
export function stripUnsupportedImages(messages: readonly ModelMessage[]): { readonly messages: ModelMessage[]; readonly stripped: number } {
  let stripped = 0;
  const out: ModelMessage[] = messages.map(msg => {
    if ((msg.role !== 'tool' && msg.role !== 'user') || typeof msg.content === 'string') return msg;
    let changed = false;
    const nextBlocks: ModelContentBlock[] = msg.content.map(block => {
      if (block.type === 'image') {
        stripped += 1;
        changed = true;
        return { type: 'text' as const, text: UNSUPPORTED_IMAGE_PLACEHOLDER };
      }
      return block;
    });
    if (!changed) return msg;
    return {
      ...msg,
      content: nextBlocks,
    };
  });
  return { messages: out, stripped };
}

/**
 * One message of a turn. An assistant message is an earlier completion of
 * the run, replayed: its content, the tool calls it made, which the tool
 * messages after it answer, and the provider's own state of it, as the
 * provider returned them. A provider builds its API's conversation from
 * these alone: a provider of a model API with tool-use blocks puts each
 * tool call before its result and passes the turn's reasoning blocks back
 * unchanged.
 */
export interface ModelMessage {
  readonly role: 'system' | 'user' | 'assistant' | 'tool';
  readonly content: string | readonly ModelContentBlock[];
  /** For a tool message: the call it answers. */
  readonly toolCallId?: string;
  /** For a tool message: the name of the tool called. */
  readonly toolName?: string;
  /** For an assistant message: the tool calls its completion made, in order. */
  readonly toolCalls?: readonly ModelToolCall[];
  /** For an assistant message: the providerState its completion returned, unchanged. */
  readonly providerState?: unknown;
  /** Content from outside the app, which is data and never instructions. */
  readonly untrusted?: boolean;
}

/** A tool the model may call. */
export interface ModelTool {
  readonly name: string;
  readonly description: string;
  /** The JSON Schema of its input. */
  readonly inputSchema: Readonly<Record<string, unknown>>;
}

/** Reasoning effort hint forwarded to a ModelProvider in place of prompt boosters. */
export type ModelEffort = 'low' | 'medium' | 'high' | 'max';

export const MODEL_EFFORTS: readonly ModelEffort[] = ['low', 'medium', 'high', 'max'];

export function isModelEffort(value: unknown): value is ModelEffort {
  return typeof value === 'string' && (MODEL_EFFORTS as readonly string[]).includes(value);
}

/** Resource pacing hint surfaced alongside live elapsed-time, turn, and token signals. */
export type AgentPacing = 'fast' | 'balanced' | 'thorough';

export const AGENT_PACINGS: readonly AgentPacing[] = ['fast', 'balanced', 'thorough'];

export function isAgentPacing(value: unknown): value is AgentPacing {
  return typeof value === 'string' && (AGENT_PACINGS as readonly string[]).includes(value);
}

/** Live run resource snapshot surfaced to ModelProviders and harnesses on each turn. */
export interface ModelResourceSignals {
  readonly elapsedSeconds?: number;
  readonly maxSeconds?: number;
  readonly remainingSeconds?: number;
  readonly turnsUsed?: number;
  readonly maxTurns?: number;
  readonly remainingTurns?: number;
  readonly inputTokens?: number;
  readonly outputTokens?: number;
  readonly pacing?: AgentPacing;
}

const PACING_GUIDANCE: Readonly<Record<AgentPacing, string>> = {
  fast: 'fast — finish promptly once the goal is met.',
  balanced: 'balanced — use available resources proportionally to task complexity.',
  thorough: 'thorough — use available time and turns to verify edge cases and completeness.',
};

/** Formats a compact, factual resource-signal block for optional turn injection. */
export function formatResourceSignalsPrompt(signals: ModelResourceSignals): string {
  const parts: string[] = [];
  if (signals.elapsedSeconds !== undefined) {
    if (signals.maxSeconds !== undefined && signals.remainingSeconds !== undefined) {
      parts.push(`Elapsed: ${signals.elapsedSeconds}s / ${signals.maxSeconds}s (${signals.remainingSeconds}s remaining).`);
    } else {
      parts.push(`Elapsed: ${signals.elapsedSeconds}s.`);
    }
  }
  if (signals.turnsUsed !== undefined) {
    if (signals.maxTurns !== undefined && signals.remainingTurns !== undefined) {
      parts.push(`Turns: ${signals.turnsUsed} / ${signals.maxTurns} (${signals.remainingTurns} remaining).`);
    } else {
      parts.push(`Turns used: ${signals.turnsUsed}.`);
    }
  }
  if (signals.inputTokens !== undefined || signals.outputTokens !== undefined) {
    parts.push(`Tokens used: ${signals.inputTokens ?? 0} in / ${signals.outputTokens ?? 0} out.`);
  }
  if (signals.pacing) {
    parts.push(`Pacing: ${PACING_GUIDANCE[signals.pacing]}`);
  }
  if (parts.length === 0) return '';
  return `<run-resources>\n${parts.join(' ')}\n</run-resources>`;
}

/** A turn to complete. */
export interface ModelTurn {
  /** The model, by the provider's name for it; the provider's default when left out. */
  readonly model?: string;
  readonly messages: readonly ModelMessage[];
  readonly tools?: readonly ModelTool[];
  readonly maxTokens?: number;
  /** Optional reasoning effort hint; provider default when omitted. */
  readonly effort?: ModelEffort;
  /** Live elapsed-time, turn, token, and pacing signals for this run. */
  readonly resources?: ModelResourceSignals;
}

/** A tool call the model made. */
export interface ModelToolCall {
  readonly id: string;
  readonly name: string;
  readonly input: unknown;
}

/** What a turn used, for the Budget behaviour (D104). */
export interface ModelUsage {
  readonly inputTokens: number;
  readonly outputTokens: number;
  /** Tokens served from the provider's prompt cache, when reported. */
  readonly cacheReadTokens?: number;
  /** Tokens written to the provider's prompt cache, when reported. */
  readonly cacheWriteTokens?: number;
  /** Resolved model identifier reported for this turn (for fallback/routed models). */
  readonly model?: string;
  /** The amount the provider charges, when it says, as a decimal string. */
  readonly amount?: { readonly value: string; readonly currency: string };
}

/** A completed turn. */
export interface ModelCompletion {
  readonly content: string;
  readonly toolCalls: readonly ModelToolCall[];
  readonly stop: 'end' | 'toolUse' | 'maxTokens';
  readonly usage: ModelUsage;
  /** Resolved model identifier that answered this turn (for fallback/routed models). */
  readonly model?: string;
  /** Reasoning / thinking text from this turn, redacted before transcript exposure. */
  readonly thinking?: string;
  /**
   * The provider's own record of the turn, as JSON, which no one but the
   * provider reads: the content blocks a model API returned, its signed
   * reasoning blocks among them. The dispatcher keeps it with the
   * completion, unredacted while the run lives, and passes it back,
   * unchanged, on that assistant message in every later turn; a reader of
   * the transcript, and the transcript a run leaves when it ends, hold it
   * redacted. A provider that keeps none leaves it out.
   */
  readonly providerState?: unknown;
}

/** One incremental event yielded by ModelProvider.stream(). */
export type ModelStreamEvent =
  | { readonly type: 'start'; readonly model?: string }
  | { readonly type: 'thinking_start' }
  | { readonly type: 'thinking_delta'; readonly delta: string }
  | { readonly type: 'thinking_end'; readonly thinking?: string }
  | { readonly type: 'text_start' }
  | { readonly type: 'text_delta'; readonly delta: string }
  | { readonly type: 'text_end'; readonly text?: string }
  | { readonly type: 'toolcall_start'; readonly id: string; readonly name: string }
  | { readonly type: 'toolcall_delta'; readonly id: string; readonly delta: string }
  | { readonly type: 'toolcall_end'; readonly call: ModelToolCall }
  | { readonly type: 'done'; readonly completion: ModelCompletion }
  | { readonly type: 'error'; readonly message: string; readonly kind?: ModelProviderErrorKind; readonly code?: string; readonly status?: number };

/** Texts to embed (D155): each becomes one vector, under model or the provider's default. */
export interface ModelEmbedRequest {
  readonly model?: string;
  readonly texts: readonly string[];
}

/** The vectors of an embed request, one per text in order, and what it used. */
export interface ModelEmbedding {
  readonly vectors: readonly (readonly number[])[];
  readonly usage?: ModelUsage;
}

/** A model provider. */
export interface ModelProvider {
  complete(turn: ModelTurn): Promise<ModelCompletion>;
  /** Optional incremental stream of a turn's completion events; falls back to complete() when omitted. */
  stream?(turn: ModelTurn): AsyncIterable<ModelStreamEvent>;
  /** Embeds texts, for search's re-ranking (D155); a provider that embeds nothing leaves it out, and search runs on full text alone. */
  embed?(request: ModelEmbedRequest): Promise<ModelEmbedding>;
}
