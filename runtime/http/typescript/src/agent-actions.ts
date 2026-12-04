import { covers, type Principal } from './auth.js';
import { ObjectNotFoundError, type Bucket } from './bucket.js';
import type { MemoryStore } from './memorystore.js';
import { Injection, InjectionError, type CredentialListing, type CredentialProvider, type CredentialQuery, type InjectionTarget } from './providers/credentials.js';
import type { RowRef } from './rowfeatures.js';
import { SecretValue, type Revealable } from './secret.js';

/*
Ephemeral dynamic secure UI links (@agents('actions') / AgentAction).

Agents communicating over iMessage/email/group chats can request a short,
mobile-friendly ephemeral link (https://<site>/a/<id>) via `request_action`
to collect structured input, approvals, and one-shot sealed secrets (e.g. a
credit card or OTP) in one step, without ever passing raw HTML/JS from an
LLM or exposing secrets to prompts, transcripts, logs, or bash sandboxes.

Security invariants:
- Strictly validated declarative JSON block spec: no raw HTML, <script>,
  event handlers, or unknown block types.
- Group-chat-safe: the URL carries zero ambient authority; opening or
  submitting requires session authentication + target row visibility
  (@audience / Grant) + per-block RBAC permissions.
- True ephemerality: open -> submitted | cancelled | expired. Any terminal
  or expired state immediately answers 410 Gone and wipes sealed secrets.
- Zero-knowledge secret handling: 'sealed' block inputs are encrypted at rest
  with AES-256-GCM (Web Crypto, Workers-safe), referenced only as opaque
  `ephemeral://<actionId>/<blockId>` handles, consumed ONCE via the isolated
  credential broker / sealed Injection runner, and hard-wiped immediately on
  consumption, cancellation, expiry, or run termination.
*/

/** Lifecycle state of an ephemeral AgentAction. */
export type AgentActionState = 'open' | 'submitted' | 'cancelled' | 'expired';

/** Context header explaining why the agent needs input and what record/run it belongs to. */
export interface AgentActionContext {
  readonly reason: string;
  readonly title?: string;
  readonly summary?: string;
  readonly target?: RowRef;
  readonly runId?: string;
  readonly taskId?: string;
  readonly links?: readonly { readonly label: string; readonly table: string; readonly key: string }[];
}

interface ActionBlockBase {
  readonly id: string;
  readonly label?: string;
  readonly description?: string;
  /** Optional explicit permission required for a signed-in user to submit/interact with this block. */
  readonly permission?: string;
  readonly required?: boolean;
}

/** Prebuilt approval block bound to an existing AgentApproval row (and its paramsHash). */
export interface ApprovalActionBlock extends ActionBlockBase {
  readonly type: 'approval';
  readonly label: string;
  readonly approvalId: string;
}

/** Prebuilt read-only preview of a platform record (filtered by the viewer's row visibility). */
export interface RecordPreviewActionBlock extends ActionBlockBase {
  readonly type: 'record_preview';
  readonly table: string;
  readonly key: string;
  readonly fields?: readonly string[];
}

/** One automated verification check summary shown inside a diff_preview block. */
export interface DiffPreviewCheck {
  readonly name: string;
  readonly status: 'passed' | 'failed' | 'warn';
  readonly detail?: string;
}

/** Prebuilt read-only preview of a code/schema diff, migration plan, and preview deployment (for deploy approvals). */
export interface DiffPreviewActionBlock extends ActionBlockBase {
  readonly type: 'diff_preview';
  readonly summary?: string;
  readonly diff?: string;
  readonly migrationPlan?: string;
  readonly previewUrl?: string;
  readonly commitSha?: string;
  readonly migrationHash?: string;
  readonly checks?: readonly DiffPreviewCheck[];
}

/** Prebuilt picker authorizing an existing vault/1Password credential reference for this run. */
export interface CredentialPickerActionBlock extends ActionBlockBase {
  readonly type: 'credential_picker';
  readonly label: string;
  readonly site?: string;
  readonly allowedRefs?: readonly string[];
}

/** Prebuilt picker selecting a financial/platform account. */
export interface AccountPickerActionBlock extends ActionBlockBase {
  readonly type: 'account_picker';
  readonly label: string;
  readonly options?: readonly { readonly value: string; readonly label: string }[];
}

/** Prebuilt file attachment upload block (returns opaque file reference, never raw bytes in prompt). */
export interface FileUploadActionBlock extends ActionBlockBase {
  readonly type: 'file_upload';
  readonly label: string;
  readonly accept?: readonly string[];
  readonly maxBytes?: number;
}

/** Lightweight dynamic text input. */
export interface TextActionBlock extends ActionBlockBase {
  readonly type: 'text';
  readonly label: string;
  readonly placeholder?: string;
  readonly multiline?: boolean;
  readonly maxLength?: number;
  readonly pattern?: string;
}

/** Lightweight select or radio choice input. */
export interface SelectActionBlock extends ActionBlockBase {
  readonly type: 'select';
  readonly label: string;
  readonly variant?: 'select' | 'radio';
  readonly options: readonly { readonly value: string; readonly label: string }[];
}

/** Lightweight ISO date input. */
export interface DateActionBlock extends ActionBlockBase {
  readonly type: 'date';
  readonly label: string;
  readonly min?: string;
  readonly max?: string;
}

/** Lightweight boolean toggle/checkbox input. */
export interface BooleanActionBlock extends ActionBlockBase {
  readonly type: 'boolean';
  readonly label: string;
  readonly defaultValue?: boolean;
}

/**
 * One-shot sealed secret input (credit card, OTP, password, secret).
 * Plaintext is encrypted at rest immediately on submit, never stored in action
 * values or transcripts, exposed only as an opaque `ephemeral://...` handle,
 * and wiped immediately after one-shot consumption or expiry.
 */
export interface SealedActionBlock extends ActionBlockBase {
  readonly type: 'sealed';
  readonly label: string;
  readonly kind: 'card' | 'otp' | 'secret' | 'password';
  /** Optional site origin/hostname pinning where this one-shot secret may be injected. */
  readonly site?: string;
  /** Optional browser CSS selector pinning for Injection.fill. */
  readonly selector?: string;
  /** Optional HTTP header pinning for Injection.header. */
  readonly header?: string;
  readonly maxLength?: number;
}

/**
 * Declarative payment card collection block (zero-knowledge multi-field sealed card).
 * Plaintext PAN/CVV/expiry are validated (Luhn + expiry + CVV), encrypted independently
 * per field in EphemeralSecretStore (`ephemeral://<actionId>/<blockId>#<field>`),
 * optionally written back to the CredentialProvider vault on explicit user opt-in,
 * and never stored in AgentAction values, transcripts, or logs.
 */
export interface PaymentCardActionBlock extends ActionBlockBase {
  readonly type: 'payment_card';
  readonly label: string;
  /** Merchant origin/site pinning where this card may be injected during this run. */
  readonly site?: string;
  /** Allow the signed-in user to opt in to saving/updating the card in the credential vault. */
  readonly allowSaveToVault?: boolean;
  readonly defaultSaveToVault?: boolean;
  /** Optional existing vault card ref being renewed/updated. */
  readonly existingCardRef?: string;
  readonly collectCardholderName?: boolean;
  readonly collectBillingPostalCode?: boolean;
}

/** Validated payment card submission (internal server-side helper; never persisted in plaintext). */
export interface ValidatedPaymentCard {
  readonly digits: string;
  readonly brand: string;
  readonly last4: string;
  readonly expMonth: number;
  readonly expYear: number;
  readonly expiry: string;
  readonly expiryMMYYYY: string;
  readonly cvv: string;
  readonly cardholder?: string;
  readonly postalCode?: string;
  readonly saveToVault: boolean;
  readonly label?: string;
}

/** Declarative, strictly validated UI block union (no raw HTML/JS). */
export type AgentActionBlock =
  | ApprovalActionBlock
  | RecordPreviewActionBlock
  | DiffPreviewActionBlock
  | CredentialPickerActionBlock
  | AccountPickerActionBlock
  | FileUploadActionBlock
  | TextActionBlock
  | SelectActionBlock
  | DateActionBlock
  | BooleanActionBlock
  | SealedActionBlock
  | PaymentCardActionBlock;

/** Full typed declarative UI spec for an ephemeral AgentAction. */
export interface AgentActionSpec {
  readonly context: AgentActionContext;
  readonly blocks: readonly AgentActionBlock[];
}

/** Opaque handle to a one-shot encrypted secret created from a `sealed` or `payment_card` action block. */
export interface EphemeralCredentialRef {
  readonly ref: string;
  readonly actionId: string;
  readonly blockId: string;
  readonly field?: string;
  readonly kind: SealedActionBlock['kind'];
  readonly site?: string;
  readonly selector?: string;
  readonly header?: string;
  readonly expiresAt: string;
  readonly consumed?: boolean;
}

/** Persisted AgentAction record. */
export interface AgentAction {
  readonly id: string;
  readonly runId: string;
  readonly agentId: string;
  readonly agentName: string;
  readonly state: AgentActionState;
  readonly spec: AgentActionSpec;
  readonly target?: RowRef;
  readonly createdAt: string;
  readonly expiresAt: string;
  readonly submittedAt?: string;
  readonly submittedBy?: string;
  readonly cancelledAt?: string;
  readonly cancelledBy?: string;
  readonly expiredAt?: string;
  /** Non-sealed submitted values; sealed blocks hold ONLY `{ sealed: true, ref: 'ephemeral://...' }`. */
  readonly values?: Readonly<Record<string, unknown>>;
  /** One-shot opaque credential references created by sealed blocks on submission. */
  readonly ephemeralRefs?: readonly EphemeralCredentialRef[];
  /** Decisions applied to bundled `approval` blocks. */
  readonly approvalDecisions?: Readonly<Record<string, 'approved' | 'denied'>>;
}

/** Storage contract for AgentAction records (in-memory default or backed by DB / @agents('actions')). */
export interface ActionStore {
  create(action: AgentAction): Promise<AgentAction>;
  get(id: string): Promise<AgentAction | null>;
  update(id: string, patch: Partial<AgentAction>): Promise<AgentAction | null>;
  listByRun(runId: string): Promise<readonly AgentAction[]>;
  expireDue?(now: Date): Promise<readonly AgentAction[]>;
}

/** Encrypted at-rest one-shot store for sealed action block inputs (AES-256-GCM). */
export interface EphemeralSecretStore {
  seal(input: {
    readonly runId: string;
    readonly actionId: string;
    readonly blockId: string;
    readonly kind: SealedActionBlock['kind'];
    readonly value: string;
    readonly expiresAt: Date;
    readonly site?: string;
    readonly selector?: string;
    readonly header?: string;
  }): Promise<EphemeralCredentialRef>;
  /**
   * Seals a multi-field secret bundle (e.g. a payment card's number, expMonth, expYear, expiry, cvv)
   * into independently consumable one-shot envelopes (`ephemeral://<actionId>/<blockId>#<field>`),
   * each encrypted with its own AES-256-GCM IV/ciphertext.
   */
  putBundle?(input: {
    readonly runId: string;
    readonly actionId: string;
    readonly blockId: string;
    readonly kind: SealedActionBlock['kind'];
    readonly fields: Readonly<Record<string, Revealable<string> | string>>;
    readonly expiresAt: Date;
    readonly site?: string;
    readonly selector?: string;
    readonly header?: string;
  }): Promise<readonly EphemeralCredentialRef[]>;
  /**
   * Atomically consumes a one-shot ephemeral secret, verifies run/expiry/site/target pinning,
   * wipes ciphertext immediately, and returns a sealed Injection.
   */
  consume(ref: string, runId: string, target: InjectionTarget, now?: Date): Promise<Injection>;
  /** Lists active unconsumed opaque metadata (never values) for a run. */
  listForRun(runId: string, now?: Date): Promise<readonly EphemeralCredentialRef[]>;
  /** True when the run currently has any unconsumed, unexpired one-shot secret (used to lock out bash). */
  hasActiveForRun(runId: string, now?: Date): Promise<boolean>;
  /** Hard-wipes all remaining sub-field envelopes belonging to a single action block bundle. */
  wipeBundle?(actionId: string, blockId: string): Promise<void>;
  /** Hard-wipes all sealed secrets associated with an action. */
  wipeAction(actionId: string): Promise<void>;
  /** Hard-wipes all sealed secrets associated with a run. */
  wipeRun(runId: string): Promise<void>;
  /** Hard-wipes all expired secrets across all runs. */
  sweepExpired(now?: Date): Promise<number>;
}

/** Thrown when an AgentAction spec is invalid or attempts unsafe HTML/script injection. */
export class ActionValidationError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'ActionValidationError';
  }
}

export const EPHEMERAL_CREDENTIAL_PREFIX = 'ephemeral://';
export const DEFAULT_ACTION_TTL_SECONDS = 900; // 15 minutes
export const MAX_ACTION_BLOCKS = 50;

const BLOCK_ID_PATTERN = /^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/u;
const HTML_OR_SCRIPT_PATTERNS: readonly RegExp[] = [
  /<\s*\/?\s*[a-z!][^>]*>/iu,
  /javascript\s*:/iu,
  /data\s*:\s*text\/html/iu,
  /\bon[a-z]{2,}\s*=/iu,
];

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function assertSafeText(value: unknown, field: string, opts: { readonly required?: boolean; readonly maxLength?: number } = {}): string | undefined {
  if (value === undefined || value === null) {
    if (opts.required) throw new ActionValidationError(`${field} is required`);
    return undefined;
  }
  if (typeof value !== 'string') throw new ActionValidationError(`${field} must be a string`);
  const trimmed = value.trim();
  if (opts.required && trimmed.length === 0) throw new ActionValidationError(`${field} must not be empty`);
  const max = opts.maxLength ?? 1000;
  if (trimmed.length > max) throw new ActionValidationError(`${field} exceeds maximum length of ${max}`);
  for (const pattern of HTML_OR_SCRIPT_PATTERNS) {
    if (pattern.test(trimmed)) {
      throw new ActionValidationError(`${field} must be plain text (HTML, tags, or scripts are forbidden)`);
    }
  }
  return trimmed;
}

function validateOptions(raw: unknown, field: string, required: boolean): { value: string; label: string }[] | undefined {
  if (raw === undefined || raw === null) {
    if (required) throw new ActionValidationError(`${field} is required`);
    return undefined;
  }
  if (!Array.isArray(raw) || (required && raw.length === 0)) {
    throw new ActionValidationError(`${field} must be a non-empty array of { value, label }`);
  }
  if (raw.length > 200) throw new ActionValidationError(`${field} exceeds 200 options`);
  const seen = new Set<string>();
  return raw.map((item, idx) => {
    if (!isPlainObject(item)) throw new ActionValidationError(`${field}[${idx}] must be an object`);
    const value = assertSafeText(item.value, `${field}[${idx}].value`, { required: true, maxLength: 200 })!;
    const label = assertSafeText(item.label, `${field}[${idx}].label`, { required: true, maxLength: 300 })!;
    if (seen.has(value)) throw new ActionValidationError(`${field} contains duplicate value ${JSON.stringify(value)}`);
    seen.add(value);
    return { value, label };
  });
}

function validateRowRef(raw: unknown, field: string): RowRef {
  if (!isPlainObject(raw)) throw new ActionValidationError(`${field} must be { table, key }`);
  const table = assertSafeText(raw.table, `${field}.table`, { required: true, maxLength: 120 })!;
  const key = assertSafeText(raw.key, `${field}.key`, { required: true, maxLength: 128 })!;
  return { table, key };
}

/**
 * Strictly validates a declarative AgentActionSpec JSON object.
 * Rejects unknown block types, duplicate IDs, raw HTML/script payloads, and malformed schemas.
 */
export function validateActionSpec(raw: unknown): AgentActionSpec {
  if (!isPlainObject(raw)) throw new ActionValidationError('action spec must be an object');
  if ('html' in raw || 'script' in raw || 'js' in raw || 'markup' in raw) {
    throw new ActionValidationError('raw HTML or script fields are forbidden in action specs');
  }
  if (!isPlainObject(raw.context)) throw new ActionValidationError('action spec requires a context object');
  const rawCtx = raw.context;
  const reason = assertSafeText(rawCtx.reason, 'context.reason', { required: true, maxLength: 2000 })!;
  const title = assertSafeText(rawCtx.title, 'context.title', { maxLength: 200 });
  const summary = assertSafeText(rawCtx.summary, 'context.summary', { maxLength: 2000 });
  const target = rawCtx.target !== undefined ? validateRowRef(rawCtx.target, 'context.target') : undefined;
  const runId = assertSafeText(rawCtx.runId, 'context.runId', { maxLength: 128 });
  const taskId = assertSafeText(rawCtx.taskId, 'context.taskId', { maxLength: 128 });
  let links: { label: string; table: string; key: string }[] | undefined;
  if (rawCtx.links !== undefined) {
    if (!Array.isArray(rawCtx.links) || rawCtx.links.length > 20) {
      throw new ActionValidationError('context.links must be an array of at most 20 items');
    }
    links = rawCtx.links.map((item, i) => {
      if (!isPlainObject(item)) throw new ActionValidationError(`context.links[${i}] must be an object`);
      return {
        label: assertSafeText(item.label, `context.links[${i}].label`, { required: true, maxLength: 200 })!,
        table: assertSafeText(item.table, `context.links[${i}].table`, { required: true, maxLength: 120 })!,
        key: assertSafeText(item.key, `context.links[${i}].key`, { required: true, maxLength: 128 })!,
      };
    });
  }

  if (!Array.isArray(raw.blocks) || raw.blocks.length === 0) {
    throw new ActionValidationError('action spec requires at least one block');
  }
  if (raw.blocks.length > MAX_ACTION_BLOCKS) {
    throw new ActionValidationError(`action spec exceeds maximum of ${MAX_ACTION_BLOCKS} blocks`);
  }

  const seenIds = new Set<string>();
  const blocks: AgentActionBlock[] = raw.blocks.map((item, idx) => {
    const prefix = `blocks[${idx}]`;
    if (!isPlainObject(item)) throw new ActionValidationError(`${prefix} must be an object`);
    if ('html' in item || 'script' in item || 'dangerouslySetInnerHTML' in item) {
      throw new ActionValidationError(`${prefix} cannot contain raw HTML or script fields`);
    }
    const id = assertSafeText(item.id, `${prefix}.id`, { required: true, maxLength: 64 })!;
    if (!BLOCK_ID_PATTERN.test(id)) {
      throw new ActionValidationError(`${prefix}.id must match ${BLOCK_ID_PATTERN.source}`);
    }
    if (seenIds.has(id)) throw new ActionValidationError(`duplicate block id ${JSON.stringify(id)}`);
    seenIds.add(id);

    const type = typeof item.type === 'string' ? item.type : '';
    const description = assertSafeText(item.description, `${prefix}.description`, { maxLength: 1000 });
    const permission = assertSafeText(item.permission, `${prefix}.permission`, { maxLength: 160 });
    const required = item.required === undefined ? undefined : Boolean(item.required);
    const common = {
      id,
      ...(description !== undefined ? { description } : {}),
      ...(permission !== undefined ? { permission } : {}),
      ...(required !== undefined ? { required } : {}),
    };

    switch (type) {
      case 'approval': {
        const label = assertSafeText(item.label, `${prefix}.label`, { required: true, maxLength: 300 })!;
        const approvalId = assertSafeText(item.approvalId, `${prefix}.approvalId`, { required: true, maxLength: 128 })!;
        return { ...common, type: 'approval', label, approvalId };
      }
      case 'record_preview': {
        const label = assertSafeText(item.label, `${prefix}.label`, { maxLength: 300 });
        const table = assertSafeText(item.table, `${prefix}.table`, { required: true, maxLength: 120 })!;
        const key = assertSafeText(item.key, `${prefix}.key`, { required: true, maxLength: 128 })!;
        let fields: string[] | undefined;
        if (item.fields !== undefined) {
          if (!Array.isArray(item.fields) || item.fields.length > 50) {
            throw new ActionValidationError(`${prefix}.fields must be an array of at most 50 field names`);
          }
          fields = item.fields.map((f, fi) => assertSafeText(f, `${prefix}.fields[${fi}]`, { required: true, maxLength: 120 })!);
        }
        return { ...common, type: 'record_preview', ...(label ? { label } : {}), table, key, ...(fields ? { fields } : {}) };
      }
      case 'credential_picker': {
        const label = assertSafeText(item.label, `${prefix}.label`, { required: true, maxLength: 300 })!;
        const site = assertSafeText(item.site, `${prefix}.site`, { maxLength: 300 });
        let allowedRefs: string[] | undefined;
        if (item.allowedRefs !== undefined) {
          if (!Array.isArray(item.allowedRefs)) throw new ActionValidationError(`${prefix}.allowedRefs must be an array`);
          allowedRefs = item.allowedRefs.map((r, ri) => assertSafeText(r, `${prefix}.allowedRefs[${ri}]`, { required: true, maxLength: 300 })!);
        }
        return { ...common, type: 'credential_picker', label, ...(site ? { site } : {}), ...(allowedRefs ? { allowedRefs } : {}) };
      }
      case 'account_picker': {
        const label = assertSafeText(item.label, `${prefix}.label`, { required: true, maxLength: 300 })!;
        const options = validateOptions(item.options, `${prefix}.options`, false);
        return { ...common, type: 'account_picker', label, ...(options ? { options } : {}) };
      }
      case 'file_upload': {
        const label = assertSafeText(item.label, `${prefix}.label`, { required: true, maxLength: 300 })!;
        let accept: string[] | undefined;
        if (item.accept !== undefined) {
          if (!Array.isArray(item.accept)) throw new ActionValidationError(`${prefix}.accept must be an array`);
          accept = item.accept.map((a, ai) => assertSafeText(a, `${prefix}.accept[${ai}]`, { required: true, maxLength: 100 })!);
        }
        const maxBytes = typeof item.maxBytes === 'number' && item.maxBytes > 0 ? Math.floor(item.maxBytes) : undefined;
        return { ...common, type: 'file_upload', label, ...(accept ? { accept } : {}), ...(maxBytes ? { maxBytes } : {}) };
      }
      case 'text': {
        const label = assertSafeText(item.label, `${prefix}.label`, { required: true, maxLength: 300 })!;
        const placeholder = assertSafeText(item.placeholder, `${prefix}.placeholder`, { maxLength: 200 });
        const multiline = item.multiline === undefined ? undefined : Boolean(item.multiline);
        const maxLength = typeof item.maxLength === 'number' && item.maxLength > 0 ? Math.min(Math.floor(item.maxLength), 10_000) : undefined;
        const pattern = typeof item.pattern === 'string' && item.pattern.length <= 200 ? item.pattern : undefined;
        return {
          ...common,
          type: 'text',
          label,
          ...(placeholder ? { placeholder } : {}),
          ...(multiline !== undefined ? { multiline } : {}),
          ...(maxLength ? { maxLength } : {}),
          ...(pattern ? { pattern } : {}),
        };
      }
      case 'select': {
        const label = assertSafeText(item.label, `${prefix}.label`, { required: true, maxLength: 300 })!;
        const options = validateOptions(item.options, `${prefix}.options`, true)!;
        const variant = item.variant === 'radio' ? 'radio' : item.variant === 'select' ? 'select' : undefined;
        return { ...common, type: 'select', label, options, ...(variant ? { variant } : {}) };
      }
      case 'date': {
        const label = assertSafeText(item.label, `${prefix}.label`, { required: true, maxLength: 300 })!;
        const min = assertSafeText(item.min, `${prefix}.min`, { maxLength: 32 });
        const max = assertSafeText(item.max, `${prefix}.max`, { maxLength: 32 });
        return { ...common, type: 'date', label, ...(min ? { min } : {}), ...(max ? { max } : {}) };
      }
      case 'boolean': {
        const label = assertSafeText(item.label, `${prefix}.label`, { required: true, maxLength: 300 })!;
        const defaultValue = item.defaultValue === undefined ? undefined : Boolean(item.defaultValue);
        return { ...common, type: 'boolean', label, ...(defaultValue !== undefined ? { defaultValue } : {}) };
      }
      case 'diff_preview': {
        const summary = assertSafeText(item.summary, `${prefix}.summary`, { maxLength: 4000 });
        const diff = typeof item.diff === 'string' && item.diff.length > 0 ? item.diff : undefined;
        if (diff && diff.length > 65_536) throw new ActionValidationError(`${prefix}.diff exceeds maximum length of 65536`);
        const migrationPlan = typeof item.migrationPlan === 'string' && item.migrationPlan.length > 0 ? item.migrationPlan : undefined;
        if (migrationPlan && migrationPlan.length > 65_536) {
          throw new ActionValidationError(`${prefix}.migrationPlan exceeds maximum length of 65536`);
        }
        let previewUrl: string | undefined;
        if (item.previewUrl !== undefined && item.previewUrl !== null && item.previewUrl !== '') {
          const rawUrl = String(item.previewUrl).trim();
          let parsed: URL;
          try {
            parsed = new URL(rawUrl);
          } catch {
            throw new ActionValidationError(`${prefix}.previewUrl must be a valid http(s) URL`);
          }
          if (parsed.protocol !== 'https:' && parsed.protocol !== 'http:') {
            throw new ActionValidationError(`${prefix}.previewUrl must use http or https protocol`);
          }
          previewUrl = parsed.toString();
        }
        const commitSha = assertSafeText(item.commitSha, `${prefix}.commitSha`, { maxLength: 128 });
        const migrationHash = assertSafeText(item.migrationHash, `${prefix}.migrationHash`, { maxLength: 128 });
        let checks: DiffPreviewCheck[] | undefined;
        if (Array.isArray(item.checks)) {
          checks = item.checks.slice(0, 50).map((chk, cIdx) => {
            if (!chk || typeof chk !== 'object') throw new ActionValidationError(`${prefix}.checks[${cIdx}] must be an object`);
            const c = chk as Record<string, unknown>;
            const name = assertSafeText(c.name, `${prefix}.checks[${cIdx}].name`, { required: true, maxLength: 200 })!;
            const status = c.status;
            if (status !== 'passed' && status !== 'failed' && status !== 'warn') {
              throw new ActionValidationError(`${prefix}.checks[${cIdx}].status must be passed, failed, or warn`);
            }
            const detail = assertSafeText(c.detail, `${prefix}.checks[${cIdx}].detail`, { maxLength: 1000 });
            return { name, status, ...(detail ? { detail } : {}) };
          });
        }
        return {
          ...common,
          type: 'diff_preview',
          ...(summary ? { summary } : {}),
          ...(diff ? { diff } : {}),
          ...(migrationPlan ? { migrationPlan } : {}),
          ...(previewUrl ? { previewUrl } : {}),
          ...(commitSha ? { commitSha } : {}),
          ...(migrationHash ? { migrationHash } : {}),
          ...(checks ? { checks } : {}),
        };
      }
      case 'sealed': {
        const label = assertSafeText(item.label, `${prefix}.label`, { required: true, maxLength: 300 })!;
        const kind = item.kind;
        if (kind !== 'card' && kind !== 'otp' && kind !== 'secret' && kind !== 'password') {
          throw new ActionValidationError(`${prefix}.kind must be one of card, otp, secret, password`);
        }
        const site = assertSafeText(item.site, `${prefix}.site`, { maxLength: 300 });
        const selector = assertSafeText(item.selector, `${prefix}.selector`, { maxLength: 300 });
        const header = assertSafeText(item.header, `${prefix}.header`, { maxLength: 120 });
        const maxLength = typeof item.maxLength === 'number' && item.maxLength > 0 ? Math.min(Math.floor(item.maxLength), 4096) : undefined;
        return {
          ...common,
          type: 'sealed',
          label,
          kind,
          ...(site ? { site } : {}),
          ...(selector ? { selector } : {}),
          ...(header ? { header } : {}),
          ...(maxLength ? { maxLength } : {}),
        };
      }
      case 'payment_card': {
        const allowedKeys = new Set([
          'id',
          'type',
          'label',
          'description',
          'permission',
          'required',
          'site',
          'allowSaveToVault',
          'defaultSaveToVault',
          'existingCardRef',
          'collectCardholderName',
          'collectBillingPostalCode',
        ]);
        for (const k of Object.keys(item)) {
          if (!allowedKeys.has(k)) {
            throw new ActionValidationError(`${prefix}.${k} is not a supported field on payment_card blocks`);
          }
        }
        const label = assertSafeText(item.label, `${prefix}.label`, { required: true, maxLength: 300 })!;
        const site = assertSafeText(item.site, `${prefix}.site`, { maxLength: 300 });
        if (site) {
          if (/\s/u.test(site)) {
            throw new ActionValidationError(`${prefix}.site must be a valid origin or hostname without whitespace`);
          }
          if (/^[a-z][a-z0-9+.-]*:/iu.test(site)) {
            let parsedSite: URL;
            try {
              parsedSite = new URL(site);
            } catch {
              throw new ActionValidationError(`${prefix}.site must be a valid http(s) origin or hostname`);
            }
            if (parsedSite.protocol !== 'https:' && parsedSite.protocol !== 'http:') {
              throw new ActionValidationError(`${prefix}.site must use http or https protocol`);
            }
          } else if (!/^[a-z0-9.-]+$/iu.test(site)) {
            throw new ActionValidationError(`${prefix}.site must be a valid http(s) origin or hostname`);
          }
        }
        const allowSaveToVault = item.allowSaveToVault === undefined ? undefined : Boolean(item.allowSaveToVault);
        const defaultSaveToVault = item.defaultSaveToVault === undefined ? undefined : Boolean(item.defaultSaveToVault);
        const existingCardRef = assertSafeText(item.existingCardRef, `${prefix}.existingCardRef`, { maxLength: 300 });
        const collectCardholderName = item.collectCardholderName === undefined ? undefined : Boolean(item.collectCardholderName);
        const collectBillingPostalCode = item.collectBillingPostalCode === undefined ? undefined : Boolean(item.collectBillingPostalCode);
        return {
          ...common,
          type: 'payment_card',
          label,
          ...(site ? { site } : {}),
          ...(allowSaveToVault !== undefined ? { allowSaveToVault } : {}),
          ...(defaultSaveToVault !== undefined ? { defaultSaveToVault } : {}),
          ...(existingCardRef ? { existingCardRef } : {}),
          ...(collectCardholderName !== undefined ? { collectCardholderName } : {}),
          ...(collectBillingPostalCode !== undefined ? { collectBillingPostalCode } : {}),
        };
      }
      default:
        throw new ActionValidationError(`${prefix}.type ${JSON.stringify(type)} is not a supported declarative block type`);
    }
  });

  return {
    context: {
      reason,
      ...(title ? { title } : {}),
      ...(summary ? { summary } : {}),
      ...(target ? { target } : {}),
      ...(runId ? { runId } : {}),
      ...(taskId ? { taskId } : {}),
      ...(links ? { links } : {}),
    },
    blocks,
  };
}

/** Returns the permission required to write/submit a specific block, if any. */
export function blockRequiredPermission(block: AgentActionBlock, approvalPermission = 'agents.approve'): string | undefined {
  if (block.permission) return block.permission;
  if (block.type === 'approval') return approvalPermission;
  if (block.type === 'credential_picker') return 'agents.credentials';
  return undefined;
}

/** Per-block access evaluation for a signed-in principal (for group-chat multi-user rendering and submit validation). */
export interface BlockAccess {
  readonly id: string;
  readonly readable: boolean;
  readonly writable: boolean;
  readonly requiredPermission?: string;
}

/** Evaluates a principal's read/write access to each block in an AgentActionSpec. */
export function evaluateActionAccess(
  principal: Principal,
  spec: AgentActionSpec,
  approvalPermissions: Readonly<Record<string, string>> = {}
): BlockAccess[] {
  const isAgent = principal.kind === 'agent';
  const hasPerm = (perm: string | undefined): boolean => !perm || principal.permissions.some(held => covers(held, perm));
  return spec.blocks.map(block => {
    const reqPerm = blockRequiredPermission(block, block.type === 'approval' ? (approvalPermissions[block.approvalId] ?? 'agents.approve') : 'agents.approve');
    if (block.type === 'record_preview' || block.type === 'diff_preview') {
      const readable = hasPerm(block.permission);
      return { id: block.id, readable, writable: false, ...(block.permission ? { requiredPermission: block.permission } : {}) };
    }
    const writable = !isAgent && hasPerm(reqPerm);
    return {
      id: block.id,
      readable: true,
      writable,
      ...(reqPerm ? { requiredPermission: reqPerm } : {}),
    };
  });
}

/** True when a credential reference points to an ephemeral one-shot secret. */
export function isEphemeralCredentialRef(ref: string): boolean {
  return ref.startsWith(EPHEMERAL_CREDENTIAL_PREFIX);
}

/** Splits an optional `#<field>` suffix from a credential or ephemeral reference. */
export function parseFieldScopedRef(ref: string): { readonly baseRef: string; readonly field?: string } {
  const hashIdx = ref.lastIndexOf('#');
  if (hashIdx <= 0 || hashIdx >= ref.length - 1) return { baseRef: ref };
  const rawField = ref.slice(hashIdx + 1).trim();
  if (!rawField) return { baseRef: ref.slice(0, hashIdx) };
  try {
    return { baseRef: ref.slice(0, hashIdx), field: decodeURIComponent(rawField) };
  } catch {
    return { baseRef: ref.slice(0, hashIdx), field: rawField };
  }
}

/** Standard Luhn checksum validation over 12–19 ASCII digits. */
export function luhnCheck(digits: string): boolean {
  if (!/^\d{12,19}$/u.test(digits)) return false;
  let sum = 0;
  let shouldDouble = false;
  for (let i = digits.length - 1; i >= 0; i--) {
    let digit = digits.charCodeAt(i) - 48;
    if (shouldDouble) {
      digit *= 2;
      if (digit > 9) digit -= 9;
    }
    sum += digit;
    shouldDouble = !shouldDouble;
  }
  return sum % 10 === 0;
}

/** Detects a common payment card network brand from PAN prefix digits. */
export function detectCardBrand(digits: string): string {
  if (/^4/u.test(digits)) return 'visa';
  if (/^(5[1-5]|2(22[1-9]|2[3-9]\d|[3-6]\d{2}|7[01]\d|720))/u.test(digits)) return 'mastercard';
  if (/^3[47]/u.test(digits)) return 'amex';
  if (/^(6011|65|64[4-9])/u.test(digits)) return 'discover';
  if (/^3(?:0[0-5]|[68])/u.test(digits)) return 'diners';
  if (/^35/u.test(digits)) return 'jcb';
  return 'card';
}

/**
 * Validates a `payment_card` block submission: strips whitespace/hyphens, enforces
 * 12–19 digits + Luhn checksum, integer 1..12 expMonth, 4-digit non-expired expYear,
 * and 3–4 digit CVV. Throws ActionValidationError on any violation.
 */
export function validatePaymentCardSubmission(raw: unknown, now: Date = new Date()): ValidatedPaymentCard {
  if (!isPlainObject(raw)) {
    throw new ActionValidationError('payment_card submission must be an object');
  }
  const rawNumber = typeof raw.number === 'string' ? raw.number : '';
  const digits = rawNumber.replace(/[\s-]+/gu, '');
  if (!/^\d{12,19}$/u.test(digits) || !luhnCheck(digits)) {
    throw new ActionValidationError('payment card number is invalid (must be 12-19 digits passing Luhn check)');
  }
  const rawMonth = typeof raw.expMonth === 'number' ? raw.expMonth : typeof raw.expMonth === 'string' && /^\d{1,2}$/u.test(raw.expMonth.trim()) ? Number(raw.expMonth.trim()) : NaN;
  if (!Number.isInteger(rawMonth) || rawMonth < 1 || rawMonth > 12) {
    throw new ActionValidationError('payment card expMonth must be an integer between 1 and 12');
  }
  const rawYear = typeof raw.expYear === 'number' ? raw.expYear : typeof raw.expYear === 'string' && /^\d{4}$/u.test(raw.expYear.trim()) ? Number(raw.expYear.trim()) : NaN;
  if (!Number.isInteger(rawYear) || rawYear < 1000 || rawYear > 9999) {
    throw new ActionValidationError('payment card expYear must be a 4-digit year');
  }
  // Valid through the end of expMonth/expYear (UTC).
  const expiresEndOfMonth = new Date(Date.UTC(rawYear, rawMonth, 0, 23, 59, 59, 999));
  if (expiresEndOfMonth.getTime() < now.getTime()) {
    throw new ActionValidationError('payment card is expired');
  }
  const cvv = typeof raw.cvv === 'string' ? raw.cvv.trim() : typeof raw.cvv === 'number' ? String(raw.cvv) : '';
  if (!/^\d{3,4}$/u.test(cvv)) {
    throw new ActionValidationError('payment card cvv must be 3 or 4 digits');
  }
  const cardholder = assertSafeText(raw.cardholder ?? raw.cardholderName, 'cardholder', { maxLength: 160 });
  const postalCode = assertSafeText(raw.postalCode ?? raw.billingPostalCode, 'postalCode', { maxLength: 32 });
  const label = assertSafeText(raw.label, 'label', { maxLength: 200 });
  const mm = String(rawMonth).padStart(2, '0');
  const yy = String(rawYear).slice(-2);
  return {
    digits,
    brand: detectCardBrand(digits),
    last4: digits.slice(-4),
    expMonth: rawMonth,
    expYear: rawYear,
    expiry: `${mm}/${yy}`,
    expiryMMYYYY: `${mm}/${rawYear}`,
    cvv,
    ...(cardholder ? { cardholder } : {}),
    ...(postalCode ? { postalCode } : {}),
    saveToVault: raw.saveToVault === true,
    ...(label ? { label } : {}),
  };
}

/** Checks whether a target site (origin or hostname) matches a pinned site restriction. */
export function ephemeralSiteMatches(targetSite: string, pinnedSite: string): boolean {
  const norm = pinnedSite.trim();
  if (!norm) return true;
  let targetUrl: URL | null = null;
  try {
    targetUrl = /^https?:\/\//iu.test(targetSite) ? new URL(targetSite) : new URL(`https://${targetSite}`);
  } catch {
    return false;
  }
  if (/^https?:\/\//iu.test(norm)) {
    try {
      return targetUrl.origin === new URL(norm).origin;
    } catch {
      return false;
    }
  }
  return targetUrl.hostname.toLowerCase() === norm.toLowerCase();
}

/** In-memory ActionStore suitable for dev, tests, and single-process deployments. */
export class MemoryActionStore implements ActionStore {
  private readonly items = new Map<string, AgentAction>();

  async create(action: AgentAction): Promise<AgentAction> {
    const copy = structuredClone(action);
    this.items.set(action.id, copy);
    return structuredClone(copy);
  }

  async get(id: string): Promise<AgentAction | null> {
    const found = this.items.get(id);
    return found ? structuredClone(found) : null;
  }

  async update(id: string, patch: Partial<AgentAction>): Promise<AgentAction | null> {
    const existing = this.items.get(id);
    if (!existing) return null;
    const next: AgentAction = { ...existing, ...patch };
    this.items.set(id, structuredClone(next));
    return structuredClone(next);
  }

  async listByRun(runId: string): Promise<readonly AgentAction[]> {
    return [...this.items.values()].filter(a => a.runId === runId).map(a => structuredClone(a));
  }

  async expireDue(now: Date): Promise<readonly AgentAction[]> {
    const expired: AgentAction[] = [];
    const nowMs = now.getTime();
    for (const [id, item] of this.items.entries()) {
      if (item.state === 'open' && new Date(item.expiresAt).getTime() <= nowMs) {
        const next: AgentAction = { ...item, state: 'expired', expiredAt: now.toISOString() };
        this.items.set(id, next);
        expired.push(structuredClone(next));
      }
    }
    return expired;
  }
}

interface SealedRecord {
  readonly ref: string;
  readonly runId: string;
  readonly actionId: string;
  readonly blockId: string;
  readonly field?: string;
  readonly kind: SealedActionBlock['kind'];
  readonly site?: string;
  readonly selector?: string;
  readonly header?: string;
  readonly expiresAtMs: number;
  readonly expiresAt: string;
  iv: Uint8Array;
  ciphertext: Uint8Array;
}

/**
 * Web-Crypto AES-256-GCM one-shot ephemeral secret store (100% Workers-safe, zero node:*).
 * Ciphertext and IV buffers are zeroed immediately upon consumption, expiry, or explicit wipe.
 */
export class MemoryEphemeralSecretStore implements EphemeralSecretStore {
  private readonly entries = new Map<string, SealedRecord>();
  private keyPromise: Promise<CryptoKey> | null = null;
  private readonly rawKeyBytes?: Uint8Array;

  constructor(options?: { readonly key?: Uint8Array }) {
    if (options?.key) {
      if (options.key.byteLength !== 32) {
        throw new Error('MemoryEphemeralSecretStore: encryption key must be exactly 32 bytes (AES-256-GCM)');
      }
      this.rawKeyBytes = new Uint8Array(options.key);
    }
  }

  private async getKey(): Promise<CryptoKey> {
    if (!this.keyPromise) {
      const subtle = globalThis.crypto.subtle;
      if (this.rawKeyBytes) {
        this.keyPromise = subtle.importKey('raw', this.rawKeyBytes as BufferSource, { name: 'AES-GCM' }, false, ['encrypt', 'decrypt']);
      } else {
        this.keyPromise = subtle.generateKey({ name: 'AES-GCM', length: 256 }, false, ['encrypt', 'decrypt']);
      }
    }
    return this.keyPromise;
  }

  private wipeRecord(rec: SealedRecord): void {
    rec.ciphertext.fill(0);
    rec.iv.fill(0);
    this.entries.delete(rec.ref);
  }

  private async sealEntry(input: {
    readonly runId: string;
    readonly actionId: string;
    readonly blockId: string;
    readonly field?: string;
    readonly kind: SealedActionBlock['kind'];
    readonly value: string;
    readonly expiresAt: Date;
    readonly site?: string;
    readonly selector?: string;
    readonly header?: string;
  }): Promise<EphemeralCredentialRef> {
    const key = await this.getKey();
    const iv = globalThis.crypto.getRandomValues(new Uint8Array(12));
    const encoded = new TextEncoder().encode(input.value);
    let encrypted: ArrayBuffer;
    try {
      encrypted = await globalThis.crypto.subtle.encrypt({ name: 'AES-GCM', iv }, key, encoded);
    } finally {
      encoded.fill(0);
    }
    const baseRef = `${EPHEMERAL_CREDENTIAL_PREFIX}${encodeURIComponent(input.actionId)}/${encodeURIComponent(input.blockId)}`;
    const ref = input.field ? `${baseRef}#${encodeURIComponent(input.field)}` : baseRef;
    const existing = this.entries.get(ref);
    if (existing) this.wipeRecord(existing);
    const expiresAt = input.expiresAt.toISOString();
    const rec: SealedRecord = {
      ref,
      runId: input.runId,
      actionId: input.actionId,
      blockId: input.blockId,
      ...(input.field ? { field: input.field } : {}),
      kind: input.kind,
      ...(input.site ? { site: input.site } : {}),
      ...(input.selector ? { selector: input.selector } : {}),
      ...(input.header ? { header: input.header } : {}),
      expiresAtMs: input.expiresAt.getTime(),
      expiresAt,
      iv,
      ciphertext: new Uint8Array(encrypted),
    };
    this.entries.set(ref, rec);
    return {
      ref,
      actionId: rec.actionId,
      blockId: rec.blockId,
      ...(rec.field ? { field: rec.field } : {}),
      kind: rec.kind,
      ...(rec.site ? { site: rec.site } : {}),
      ...(rec.selector ? { selector: rec.selector } : {}),
      ...(rec.header ? { header: rec.header } : {}),
      expiresAt: rec.expiresAt,
    };
  }

  async seal(input: {
    readonly runId: string;
    readonly actionId: string;
    readonly blockId: string;
    readonly kind: SealedActionBlock['kind'];
    readonly value: string;
    readonly expiresAt: Date;
    readonly site?: string;
    readonly selector?: string;
    readonly header?: string;
  }): Promise<EphemeralCredentialRef> {
    return this.sealEntry(input);
  }

  async putBundle(input: {
    readonly runId: string;
    readonly actionId: string;
    readonly blockId: string;
    readonly kind: SealedActionBlock['kind'];
    readonly fields: Readonly<Record<string, Revealable<string> | string>>;
    readonly expiresAt: Date;
    readonly site?: string;
    readonly selector?: string;
    readonly header?: string;
  }): Promise<readonly EphemeralCredentialRef[]> {
    const out: EphemeralCredentialRef[] = [];
    for (const [fieldName, rawVal] of Object.entries(input.fields)) {
      const cleanField = fieldName.trim();
      if (!cleanField) continue;
      const plain = typeof rawVal === 'string' ? rawVal : rawVal.reveal();
      out.push(
        await this.sealEntry({
          runId: input.runId,
          actionId: input.actionId,
          blockId: input.blockId,
          field: cleanField,
          kind: input.kind,
          value: plain,
          expiresAt: input.expiresAt,
          ...(input.site ? { site: input.site } : {}),
          ...(input.selector ? { selector: input.selector } : {}),
          ...(input.header ? { header: input.header } : {}),
        })
      );
    }
    return out;
  }

  async consume(ref: string, runId: string, target: InjectionTarget, now: Date = new Date()): Promise<Injection> {
    let lookupRef = ref;
    let rec = this.entries.get(lookupRef);
    if (!rec && target.kind === 'fill' && target.field && !ref.includes('#')) {
      lookupRef = `${ref}#${encodeURIComponent(target.field)}`;
      rec = this.entries.get(lookupRef);
    }
    if (!rec) {
      throw new InjectionError(`ephemeral credential ${ref} is missing, expired, or already consumed`);
    }
    if (rec.runId !== runId) {
      throw new InjectionError(`ephemeral credential ${ref} does not belong to run ${runId}`);
    }
    if (rec.expiresAtMs <= now.getTime()) {
      this.wipeRecord(rec);
      throw new InjectionError(`ephemeral credential ${ref} has expired`);
    }
    if (rec.site && !ephemeralSiteMatches(target.site, rec.site)) {
      throw new InjectionError(`ephemeral credential ${ref} cannot be injected on ${target.site} (pinned to ${rec.site})`);
    }
    if (target.kind === 'fill' && rec.selector && rec.selector !== target.selector) {
      throw new InjectionError(`ephemeral credential ${ref} is pinned to selector ${rec.selector}`);
    }
    if (target.kind === 'header' && rec.header && rec.header.toLowerCase() !== target.name.toLowerCase()) {
      throw new InjectionError(`ephemeral credential ${ref} is pinned to header ${rec.header}`);
    }
    // Atomically remove from map BEFORE async decrypt so concurrent reads cannot consume twice.
    this.entries.delete(rec.ref);
    const key = await this.getKey();
    let plainBuf: ArrayBuffer;
    try {
      plainBuf = await globalThis.crypto.subtle.decrypt({ name: 'AES-GCM', iv: rec.iv as BufferSource }, key, rec.ciphertext as BufferSource);
    } finally {
      rec.ciphertext.fill(0);
      rec.iv.fill(0);
    }
    const plainBytes = new Uint8Array(plainBuf);
    const plainText = new TextDecoder().decode(plainBytes);
    plainBytes.fill(0);
    const secret = new SecretValue(plainText);
    return target.kind === 'fill'
      ? Injection.fill(rec.ref, target, secret)
      : Injection.header(rec.ref, { site: target.site, name: target.name }, secret);
  }

  async listForRun(runId: string, now: Date = new Date()): Promise<readonly EphemeralCredentialRef[]> {
    await this.sweepExpired(now);
    const out: EphemeralCredentialRef[] = [];
    for (const rec of this.entries.values()) {
      if (rec.runId !== runId) continue;
      out.push({
        ref: rec.ref,
        actionId: rec.actionId,
        blockId: rec.blockId,
        ...(rec.field ? { field: rec.field } : {}),
        kind: rec.kind,
        ...(rec.site ? { site: rec.site } : {}),
        ...(rec.selector ? { selector: rec.selector } : {}),
        ...(rec.header ? { header: rec.header } : {}),
        expiresAt: rec.expiresAt,
      });
    }
    return out;
  }

  async hasActiveForRun(runId: string, now: Date = new Date()): Promise<boolean> {
    await this.sweepExpired(now);
    for (const rec of this.entries.values()) {
      if (rec.runId === runId) return true;
    }
    return false;
  }

  async wipeBundle(actionId: string, blockId: string): Promise<void> {
    for (const rec of [...this.entries.values()]) {
      if (rec.actionId === actionId && rec.blockId === blockId) this.wipeRecord(rec);
    }
  }

  async wipeAction(actionId: string): Promise<void> {
    for (const rec of [...this.entries.values()]) {
      if (rec.actionId === actionId) this.wipeRecord(rec);
    }
  }

  async wipeRun(runId: string): Promise<void> {
    for (const rec of [...this.entries.values()]) {
      if (rec.runId === runId) this.wipeRecord(rec);
    }
  }

  async sweepExpired(now: Date = new Date()): Promise<number> {
    const nowMs = now.getTime();
    let count = 0;
    for (const rec of [...this.entries.values()]) {
      if (rec.expiresAtMs <= nowMs) {
        this.wipeRecord(rec);
        count++;
      }
    }
    return count;
  }
}

/**
 * Wraps an EphemeralSecretStore (and optional vault fallback) into a CredentialProvider
 * for a specific agent run, enabling seamless one-shot `ephemeral://...` injection
 * through both out-of-process `POST /credential-fetch` and sealed browser `fill_credential`.
 */
export function createEphemeralCredentialProvider(
  store: EphemeralSecretStore,
  runId: string,
  fallback?: CredentialProvider,
  now: () => Date = () => new Date()
): CredentialProvider {
  return {
    async list(query?: CredentialQuery): Promise<readonly CredentialListing[]> {
      const base = fallback ? [...(await fallback.list(query))] : [];
      const active = await store.listForRun(runId, now());
      for (const item of active) {
        const mappedKind = item.kind === 'card' ? 'card' : 'secret';
        if (query?.kind && query.kind !== mappedKind) continue;
        if (query?.site && item.site && !ephemeralSiteMatches(query.site, item.site)) continue;
        base.push({
          ref: item.ref,
          title: `One-shot ${item.kind} (${item.blockId}${item.field ? `#${item.field}` : ''})`,
          sites: item.site ? [item.site] : [],
          kind: mappedKind,
          ...(item.field ? { fields: [item.field] } : {}),
        });
      }
      return base;
    },
    async resolve(ref: string, target: InjectionTarget): Promise<Injection> {
      if (isEphemeralCredentialRef(ref)) {
        return store.consume(ref, runId, target, now());
      }
      if (!fallback) {
        throw new InjectionError(`no credential provider configured for non-ephemeral ref ${ref}`);
      }
      return fallback.resolve(ref, target);
    },
  };
}

// ---- Multi-replica / Cloudflare Workers durable ActionStore & EphemeralSecretStore ----

function bytesToBase64(bytes: Uint8Array): string {
  let bin = '';
  for (let i = 0; i < bytes.length; i += 0x8000) {
    bin += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  }
  return btoa(bin);
}

function base64ToBytes(encoded: string): Uint8Array {
  const norm = encoded.replace(/-/gu, '+').replace(/_/gu, '/');
  const padded = norm.length % 4 === 0 ? norm : norm + '='.repeat(4 - (norm.length % 4));
  const bin = atob(padded);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

/**
 * Parses a 32-byte AES-256-GCM key from a raw Uint8Array, a 64-char hex string,
 * a base64/base64url-encoded 32-byte string, or a Revealable<string> (SecretValue).
 */
export function parseAes256Key(input: Uint8Array | string | Revealable<string>): Uint8Array {
  if (input instanceof Uint8Array) {
    if (input.byteLength !== 32) {
      throw new Error('AES-256-GCM key must be exactly 32 bytes');
    }
    return new Uint8Array(input);
  }
  const raw = (typeof input === 'string' ? input : input.reveal()).trim();
  if (/^[0-9a-fA-F]{64}$/u.test(raw)) {
    const out = new Uint8Array(32);
    for (let i = 0; i < 32; i++) out[i] = parseInt(raw.slice(i * 2, i * 2 + 2), 16);
    return out;
  }
  const decoded = base64ToBytes(raw);
  if (decoded.byteLength !== 32) {
    throw new Error('AES-256-GCM key must decode to exactly 32 bytes (64 hex chars or base64 of 32 bytes)');
  }
  return decoded;
}

/** Minimal shared key/value backend for storing AES-256-GCM ciphertext envelopes across replicas or Workers. */
export interface CiphertextBackend {
  put(key: string, value: string, options?: { readonly ttlSeconds?: number }): Promise<void>;
  get(key: string): Promise<string | null>;
  delete(key: string): Promise<void>;
  listKeys(prefix: string): Promise<readonly string[]>;
}

/** Structural subset of Cloudflare Workers KVNamespace (or a Redis-like KV adapter). */
export interface KvNamespaceLike {
  get(key: string): Promise<string | null>;
  put(key: string, value: string, options?: { readonly expirationTtl?: number }): Promise<void>;
  delete(key: string): Promise<void>;
  list(options?: { readonly prefix?: string }): Promise<{ readonly keys: readonly { readonly name: string }[] }>;
}

/** Adapts a Cloudflare KVNamespace (or compatible KV store) into a CiphertextBackend. */
export function createKvCiphertextBackend(kv: KvNamespaceLike, prefix = 'agent-ephemeral/'): CiphertextBackend {
  const normPrefix = prefix.endsWith('/') ? prefix : `${prefix}/`;
  return {
    async put(key, value, opts) {
      const ttl = opts?.ttlSeconds !== undefined ? Math.max(60, Math.ceil(opts.ttlSeconds)) : undefined;
      await kv.put(`${normPrefix}${key}`, value, ttl !== undefined ? { expirationTtl: ttl } : undefined);
    },
    async get(key) {
      return kv.get(`${normPrefix}${key}`);
    },
    async delete(key) {
      await kv.delete(`${normPrefix}${key}`);
    },
    async listKeys(subPrefix) {
      const full = `${normPrefix}${subPrefix}`;
      const listed = await kv.list({ prefix: full });
      return listed.keys.map(k => (k.name.startsWith(normPrefix) ? k.name.slice(normPrefix.length) : k.name));
    },
  };
}

/** Adapts a superschematic Bucket (GCS or Cloudflare R2) into a shared CiphertextBackend. */
export function createBucketCiphertextBackend(bucket: Pick<Bucket, 'put' | 'get' | 'delete' | 'list'>, prefix = 'agent-ephemeral/'): CiphertextBackend {
  const normPrefix = prefix.endsWith('/') ? prefix : `${prefix}/`;
  return {
    async put(key, value) {
      await bucket.put(`${normPrefix}${key}`, value, { contentType: 'application/json' });
    },
    async get(key) {
      try {
        const obj = await bucket.get(`${normPrefix}${key}`);
        if (!obj) return null;
        return new Response(obj.body).text();
      } catch (err) {
        if (err instanceof ObjectNotFoundError) return null;
        throw err;
      }
    },
    async delete(key) {
      try {
        await bucket.delete(`${normPrefix}${key}`);
      } catch (err) {
        if (err instanceof ObjectNotFoundError) return;
        throw err;
      }
    },
    async listKeys(subPrefix) {
      const out: string[] = [];
      let pageToken: string | undefined;
      for (;;) {
        const page = await bucket.list({ prefix: `${normPrefix}${subPrefix}`, ...(pageToken ? { pageToken } : {}) });
        for (const item of page.objects) {
          out.push(item.name.startsWith(normPrefix) ? item.name.slice(normPrefix.length) : item.name);
        }
        if (!page.nextPageToken) break;
        pageToken = page.nextPageToken;
      }
      return out;
    },
  };
}

interface SharedSealedEnvelope {
  readonly v: 1;
  readonly ref: string;
  readonly runId: string;
  readonly actionId: string;
  readonly blockId: string;
  readonly field?: string;
  readonly kind: SealedActionBlock['kind'];
  readonly site?: string;
  readonly selector?: string;
  readonly header?: string;
  readonly expiresAt: string;
  readonly iv: string;
  readonly ct: string;
}

function envelopeKey(runId: string, actionId: string, blockId: string, field?: string): string {
  if (field) {
    return `${encodeURIComponent(runId)}/${encodeURIComponent(actionId)}/${encodeURIComponent(blockId)}/${encodeURIComponent(field)}.json`;
  }
  return `${encodeURIComponent(runId)}/${encodeURIComponent(actionId)}/${encodeURIComponent(blockId)}.json`;
}

function parseEphemeralRef(ref: string): { readonly actionId: string; readonly blockId: string; readonly field?: string } | null {
  if (!ref.startsWith(EPHEMERAL_CREDENTIAL_PREFIX)) return null;
  const { baseRef, field } = parseFieldScopedRef(ref);
  const rest = baseRef.slice(EPHEMERAL_CREDENTIAL_PREFIX.length);
  const slash = rest.indexOf('/');
  if (slash <= 0 || slash >= rest.length - 1) return null;
  try {
    return {
      actionId: decodeURIComponent(rest.slice(0, slash)),
      blockId: decodeURIComponent(rest.slice(slash + 1)),
      ...(field ? { field } : {}),
    };
  } catch {
    return null;
  }
}

/** Workers-safe AES-256-GCM JSON encryption/decryption box (reusable for ephemeral secrets & browser storageState). */
export interface Aes256GcmJsonBox {
  encrypt(payload: unknown): Promise<string>;
  decrypt<T = unknown>(serialized: string): Promise<T>;
}

/** Creates a Workers-safe Web Crypto AES-256-GCM JSON box using a supplied 32-byte key or fresh in-memory 256-bit key. */
export function createAes256GcmJsonBox(keyInput?: Uint8Array | string | Revealable<string>): Aes256GcmJsonBox {
  const rawKey = keyInput !== undefined ? parseAes256Key(keyInput) : undefined;
  let keyPromise: Promise<CryptoKey> | null = null;
  const getKey = (): Promise<CryptoKey> => {
    if (!keyPromise) {
      keyPromise = rawKey
        ? globalThis.crypto.subtle.importKey('raw', rawKey as BufferSource, { name: 'AES-GCM' }, false, ['encrypt', 'decrypt'])
        : globalThis.crypto.subtle.generateKey({ name: 'AES-GCM', length: 256 }, false, ['encrypt', 'decrypt']);
    }
    return keyPromise;
  };
  return {
    async encrypt(payload: unknown): Promise<string> {
      const key = await getKey();
      const iv = globalThis.crypto.getRandomValues(new Uint8Array(12));
      const encoded = new TextEncoder().encode(JSON.stringify(payload));
      let encrypted: ArrayBuffer;
      try {
        encrypted = await globalThis.crypto.subtle.encrypt({ name: 'AES-GCM', iv }, key, encoded);
      } finally {
        encoded.fill(0);
      }
      const ct = new Uint8Array(encrypted);
      const out = JSON.stringify({ v: 1, alg: 'AES-256-GCM', iv: bytesToBase64(iv), ct: bytesToBase64(ct) });
      iv.fill(0);
      ct.fill(0);
      return out;
    },
    async decrypt<T = unknown>(serialized: string): Promise<T> {
      const parsed = JSON.parse(serialized) as { v?: number; iv?: string; ct?: string };
      if (!parsed || parsed.v !== 1 || typeof parsed.iv !== 'string' || typeof parsed.ct !== 'string') {
        throw new Error('invalid encrypted box envelope');
      }
      const key = await getKey();
      const iv = base64ToBytes(parsed.iv);
      const ct = base64ToBytes(parsed.ct);
      let plainBuf: ArrayBuffer;
      try {
        plainBuf = await globalThis.crypto.subtle.decrypt({ name: 'AES-GCM', iv: iv as BufferSource }, key, ct as BufferSource);
      } finally {
        iv.fill(0);
        ct.fill(0);
      }
      const plainBytes = new Uint8Array(plainBuf);
      const text = new TextDecoder().decode(plainBytes);
      plainBytes.fill(0);
      return JSON.parse(text) as T;
    },
  };
}

/** Options for createEncryptedEphemeralSecretStore. */
export interface EncryptedEphemeralSecretStoreOptions {
  /** Shared storage backend across replicas/Workers (e.g., createBucketCiphertextBackend or createKvCiphertextBackend). */
  readonly backend: CiphertextBackend;
  /** Shared 32-byte AES-256-GCM encryption key (raw bytes, 64-char hex, base64, or SecretValue). */
  readonly key: Uint8Array | string | Revealable<string>;
  /**
   * Optional shared MemoryStore (Redis/Valkey) used to take an atomic one-shot claim
   * before decrypting, preventing double-consumption across concurrent replicas.
   */
  readonly claimStore?: MemoryStore;
}

/**
 * Shared, multi-replica, 100% Workers-safe AES-256-GCM EphemeralSecretStore.
 * Stores only encrypted envelopes in `backend` (Bucket/R2/GCS or Cloudflare KV),
 * enforces atomic one-shot consumption (with optional MemoryStore distributed claim),
 * and hard-deletes ciphertext immediately on consumption, cancellation, or expiry.
 */
export function createEncryptedEphemeralSecretStore(options: EncryptedEphemeralSecretStoreOptions): EphemeralSecretStore {
  const keyBytes = parseAes256Key(options.key);
  let keyPromise: Promise<CryptoKey> | null = null;
  const getKey = (): Promise<CryptoKey> => {
    if (!keyPromise) {
      keyPromise = globalThis.crypto.subtle.importKey('raw', keyBytes as BufferSource, { name: 'AES-GCM' }, false, ['encrypt', 'decrypt']);
    }
    return keyPromise;
  };
  const inFlight = new Set<string>();

  const loadEnvelope = async (key: string): Promise<SharedSealedEnvelope | null> => {
    const raw = await options.backend.get(key);
    if (!raw) return null;
    try {
      const parsed = JSON.parse(raw) as SharedSealedEnvelope;
      return parsed && parsed.v === 1 && typeof parsed.ct === 'string' && typeof parsed.iv === 'string' ? parsed : null;
    } catch {
      return null;
    }
  };

  const sealEntry = async (input: {
    readonly runId: string;
    readonly actionId: string;
    readonly blockId: string;
    readonly field?: string;
    readonly kind: SealedActionBlock['kind'];
    readonly value: string;
    readonly expiresAt: Date;
    readonly site?: string;
    readonly selector?: string;
    readonly header?: string;
  }): Promise<EphemeralCredentialRef> => {
    const key = await getKey();
    const iv = globalThis.crypto.getRandomValues(new Uint8Array(12));
    const encoded = new TextEncoder().encode(input.value);
    let encrypted: ArrayBuffer;
    try {
      encrypted = await globalThis.crypto.subtle.encrypt({ name: 'AES-GCM', iv }, key, encoded);
    } finally {
      encoded.fill(0);
    }
    const baseRef = `${EPHEMERAL_CREDENTIAL_PREFIX}${encodeURIComponent(input.actionId)}/${encodeURIComponent(input.blockId)}`;
    const ref = input.field ? `${baseRef}#${encodeURIComponent(input.field)}` : baseRef;
    const expiresAt = input.expiresAt.toISOString();
    const ctBytes = new Uint8Array(encrypted);
    const envelope: SharedSealedEnvelope = {
      v: 1,
      ref,
      runId: input.runId,
      actionId: input.actionId,
      blockId: input.blockId,
      ...(input.field ? { field: input.field } : {}),
      kind: input.kind,
      ...(input.site ? { site: input.site } : {}),
      ...(input.selector ? { selector: input.selector } : {}),
      ...(input.header ? { header: input.header } : {}),
      expiresAt,
      iv: bytesToBase64(iv),
      ct: bytesToBase64(ctBytes),
    };
    iv.fill(0);
    ctBytes.fill(0);
    const ttlSeconds = Math.max(1, Math.ceil((input.expiresAt.getTime() - Date.now()) / 1000));
    await options.backend.put(envelopeKey(input.runId, input.actionId, input.blockId, input.field), JSON.stringify(envelope), { ttlSeconds });
    return {
      ref,
      actionId: input.actionId,
      blockId: input.blockId,
      ...(input.field ? { field: input.field } : {}),
      kind: input.kind,
      ...(input.site ? { site: input.site } : {}),
      ...(input.selector ? { selector: input.selector } : {}),
      ...(input.header ? { header: input.header } : {}),
      expiresAt,
    };
  };

  return {
    async seal(input) {
      return sealEntry(input);
    },

    async putBundle(input) {
      const out: EphemeralCredentialRef[] = [];
      for (const [fieldName, rawVal] of Object.entries(input.fields)) {
        const cleanField = fieldName.trim();
        if (!cleanField) continue;
        const plain = typeof rawVal === 'string' ? rawVal : rawVal.reveal();
        out.push(
          await sealEntry({
            runId: input.runId,
            actionId: input.actionId,
            blockId: input.blockId,
            field: cleanField,
            kind: input.kind,
            value: plain,
            expiresAt: input.expiresAt,
            ...(input.site ? { site: input.site } : {}),
            ...(input.selector ? { selector: input.selector } : {}),
            ...(input.header ? { header: input.header } : {}),
          })
        );
      }
      return out;
    },

    async consume(ref, runId, target, now = new Date()) {
      const parts = parseEphemeralRef(ref);
      if (!parts) throw new InjectionError(`invalid ephemeral credential ref ${ref}`);
      const effectiveField = parts.field ?? (target.kind === 'fill' ? target.field : undefined);
      const objKey = envelopeKey(runId, parts.actionId, parts.blockId, effectiveField);
      if (inFlight.has(objKey)) {
        throw new InjectionError(`ephemeral credential ${ref} is already being consumed`);
      }
      inFlight.add(objKey);
      try {
        const envelope = await loadEnvelope(objKey);
        if (!envelope) {
          throw new InjectionError(`ephemeral credential ${ref} is missing, expired, or already consumed`);
        }
        if (envelope.runId !== runId) {
          throw new InjectionError(`ephemeral credential ${ref} does not belong to run ${runId}`);
        }
        const expMs = new Date(envelope.expiresAt).getTime();
        if (expMs <= now.getTime()) {
          await options.backend.delete(objKey).catch(() => undefined);
          throw new InjectionError(`ephemeral credential ${ref} has expired`);
        }
        if (envelope.site && !ephemeralSiteMatches(target.site, envelope.site)) {
          throw new InjectionError(`ephemeral credential ${ref} cannot be injected on ${target.site} (pinned to ${envelope.site})`);
        }
        if (target.kind === 'fill' && envelope.selector && envelope.selector !== target.selector) {
          throw new InjectionError(`ephemeral credential ${ref} is pinned to selector ${envelope.selector}`);
        }
        if (target.kind === 'header' && envelope.header && envelope.header.toLowerCase() !== target.name.toLowerCase()) {
          throw new InjectionError(`ephemeral credential ${ref} is pinned to header ${envelope.header}`);
        }
        if (options.claimStore?.available()) {
          const ttlMs = Math.max(60_000, expMs - now.getTime() + 60_000);
          const safeSeg = `${parts.actionId}_${parts.blockId}${effectiveField ? `_${effectiveField}` : ''}`.replace(/[^A-Za-z0-9._-]/gu, '_').slice(0, 120);
          const won = await options.claimStore.claim({ declaration: 'ephemeral_consume', name: `ephemeral_consume:${safeSeg}` }, ttlMs);
          if (!won) {
            throw new InjectionError(`ephemeral credential ${ref} was already consumed`);
          }
        }
        // Delete ciphertext BEFORE decrypting so a retry or replay cannot read it again.
        await options.backend.delete(objKey);
        const iv = base64ToBytes(envelope.iv);
        const ct = base64ToBytes(envelope.ct);
        const key = await getKey();
        let plainBuf: ArrayBuffer;
        try {
          plainBuf = await globalThis.crypto.subtle.decrypt({ name: 'AES-GCM', iv: iv as BufferSource }, key, ct as BufferSource);
        } finally {
          iv.fill(0);
          ct.fill(0);
        }
        const plainBytes = new Uint8Array(plainBuf);
        const plainText = new TextDecoder().decode(plainBytes);
        plainBytes.fill(0);
        const secret = new SecretValue(plainText);
        return target.kind === 'fill'
          ? Injection.fill(envelope.ref, target, secret)
          : Injection.header(envelope.ref, { site: target.site, name: target.name }, secret);
      } finally {
        inFlight.delete(objKey);
      }
    },

    async listForRun(runId, now = new Date()) {
      const keys = await options.backend.listKeys(`${encodeURIComponent(runId)}/`);
      const out: EphemeralCredentialRef[] = [];
      const nowMs = now.getTime();
      for (const k of keys) {
        const env = await loadEnvelope(k);
        if (!env) continue;
        if (new Date(env.expiresAt).getTime() <= nowMs) {
          await options.backend.delete(k).catch(() => undefined);
          continue;
        }
        out.push({
          ref: env.ref,
          actionId: env.actionId,
          blockId: env.blockId,
          ...(env.field ? { field: env.field } : {}),
          kind: env.kind,
          ...(env.site ? { site: env.site } : {}),
          ...(env.selector ? { selector: env.selector } : {}),
          ...(env.header ? { header: env.header } : {}),
          expiresAt: env.expiresAt,
        });
      }
      return out;
    },

    async hasActiveForRun(runId, now = new Date()) {
      const list = await this.listForRun(runId, now);
      return list.length > 0;
    },

    async wipeBundle(actionId, blockId) {
      const exactSuffix = `/${encodeURIComponent(actionId)}/${encodeURIComponent(blockId)}.json`;
      const dirSegment = `/${encodeURIComponent(actionId)}/${encodeURIComponent(blockId)}/`;
      const keys = await options.backend.listKeys('');
      for (const k of keys) {
        if (k.endsWith(exactSuffix) || k.includes(dirSegment)) {
          await options.backend.delete(k).catch(() => undefined);
        }
      }
    },

    async wipeAction(actionId) {
      const suffix = `/${encodeURIComponent(actionId)}/`;
      const keys = await options.backend.listKeys('');
      for (const k of keys) {
        if (k.includes(suffix)) await options.backend.delete(k).catch(() => undefined);
      }
    },

    async wipeRun(runId) {
      const keys = await options.backend.listKeys(`${encodeURIComponent(runId)}/`);
      for (const k of keys) await options.backend.delete(k).catch(() => undefined);
    },

    async sweepExpired(now = new Date()) {
      const keys = await options.backend.listKeys('');
      const nowMs = now.getTime();
      let count = 0;
      for (const k of keys) {
        const env = await loadEnvelope(k);
        if (!env || new Date(env.expiresAt).getTime() <= nowMs) {
          await options.backend.delete(k).catch(() => undefined);
          count++;
        }
      }
      return count;
    },
  };
}

/**
 * Durable DB-backed ActionStore over an ORM's `@agents("actions")` table (Postgres, SQLite, or D1).
 * Automatically used by createAgents() whenever the database schema declares an `@agents("actions")` class.
 */
export function createOrmActionStore(orm: any, memberName?: string): ActionStore {
  const resolveMember = (): string => {
    if (memberName) return memberName;
    for (const [name, repo] of Object.entries(orm)) {
      const r = repo as { def?: { agents?: string }; findOne?: unknown } | null | undefined;
      if (r && typeof r === 'object' && r.def?.agents === 'actions' && typeof r.findOne === 'function') {
        return name;
      }
    }
    throw new TypeError('createOrmActionStore: the ORM has no @agents("actions") table');
  };
  const member = resolveMember();
  const repo = () => orm.asSystem()[member];

  const toIso = (val: unknown): string | undefined => {
    if (val === null || val === undefined) return undefined;
    if (val instanceof Date) return val.toISOString();
    return String(val);
  };

  const fromRow = (row: Record<string, any>): AgentAction => ({
    id: String(row.id),
    runId: String(row.run),
    agentId: String(row.agent),
    agentName: String(row.agentName ?? ''),
    state: String(row.state ?? 'open') as AgentActionState,
    spec: row.spec as AgentActionSpec,
    ...(row.targetTable && row.targetKey ? { target: { table: String(row.targetTable), key: String(row.targetKey) } } : {}),
    createdAt: toIso(row.createdAt) ?? new Date().toISOString(),
    expiresAt: toIso(row.expiresAt) ?? new Date().toISOString(),
    ...(row.submittedAt ? { submittedAt: toIso(row.submittedAt) } : {}),
    ...(row.submittedBy ? { submittedBy: String(row.submittedBy) } : {}),
    ...(row.cancelledAt ? { cancelledAt: toIso(row.cancelledAt) } : {}),
    ...(row.cancelledBy ? { cancelledBy: String(row.cancelledBy) } : {}),
    ...(row.expiredAt ? { expiredAt: toIso(row.expiredAt) } : {}),
    ...(row.values ? { values: row.values as Readonly<Record<string, unknown>> } : {}),
    ...(Array.isArray(row.ephemeralRefs) ? { ephemeralRefs: row.ephemeralRefs as EphemeralCredentialRef[] } : {}),
    ...(row.approvalDecisions ? { approvalDecisions: row.approvalDecisions as Readonly<Record<string, 'approved' | 'denied'>> } : {}),
  });

  return {
    async create(action) {
      const created = await repo().createOne({
        id: action.id,
        run: action.runId,
        agent: action.agentId,
        agentName: action.agentName,
        state: action.state,
        spec: action.spec,
        targetTable: action.target?.table ?? null,
        targetKey: action.target?.key ?? null,
        values: action.values ?? null,
        ephemeralRefs: action.ephemeralRefs ?? null,
        approvalDecisions: action.approvalDecisions ?? null,
        expiresAt: new Date(action.expiresAt),
        createdAt: new Date(action.createdAt),
      });
      return fromRow(created);
    },
    async get(id) {
      const found = await repo().findOne({ id: { eq: id } });
      return found ? fromRow(found) : null;
    },
    async update(id, patch) {
      const existing = await repo().findOne({ id: { eq: id } });
      if (!existing) return null;
      const dbPatch: Record<string, unknown> = {};
      if (patch.state !== undefined) dbPatch.state = patch.state;
      if (patch.values !== undefined) dbPatch.values = patch.values;
      if (patch.ephemeralRefs !== undefined) dbPatch.ephemeralRefs = patch.ephemeralRefs;
      if (patch.approvalDecisions !== undefined) dbPatch.approvalDecisions = patch.approvalDecisions;
      if (patch.submittedAt !== undefined) dbPatch.submittedAt = new Date(patch.submittedAt);
      if (patch.submittedBy !== undefined) dbPatch.submittedBy = patch.submittedBy;
      if (patch.cancelledAt !== undefined) dbPatch.cancelledAt = new Date(patch.cancelledAt);
      if (patch.cancelledBy !== undefined) dbPatch.cancelledBy = patch.cancelledBy;
      if (patch.expiredAt !== undefined) dbPatch.expiredAt = new Date(patch.expiredAt);
      const updated = await repo().updateOne(id, dbPatch);
      return fromRow(updated);
    },
    async listByRun(runId) {
      const res = await repo().findMany({ run: { eq: runId } }, { limit: 500, count: false });
      return (res.rows as Record<string, any>[]).map(fromRow);
    },
    async expireDue(now) {
      const res = await repo().findMany({ state: { eq: 'open' }, expiresAt: { lte: now } }, { limit: 500, count: false });
      const expired: AgentAction[] = [];
      for (const row of res.rows as Record<string, any>[]) {
        const updated = await repo().updateOne(row.id, { state: 'expired', expiredAt: now });
        expired.push(fromRow(updated));
      }
      return expired;
    },
  };
}
