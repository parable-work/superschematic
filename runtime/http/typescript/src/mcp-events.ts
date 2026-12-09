import { authorize, hasAnyPermission, type PermissionMatcher, type Principal } from './auth.js';

/** Extension identifier for MCP Events (SEP-3415). */
export const MCP_EVENTS_EXTENSION = 'io.modelcontextprotocol/events';

/** Delivery modes defined by SEP-3415. */
export type McpEventDeliveryMode = 'poll' | 'push' | 'webhook';

/** Default delivery modes when an event omits explicit modes. */
export const DEFAULT_MCP_EVENT_DELIVERY_MODES: readonly McpEventDeliveryMode[] = ['poll', 'push'];

/** Default renewable webhook subscription TTL cap (24h). */
export const DEFAULT_MCP_EVENT_WEBHOOK_MAX_TTL_SECONDS = 86400;

/** Default Standard Webhooks timestamp tolerance in seconds (5m). */
export const DEFAULT_STANDARD_WEBHOOK_TOLERANCE_SECONDS = 300;

const INVALID_PARAMS = -32602;

/** Event type descriptor returned by `events/list` (SEP-3415). */
export interface McpEventDefinition {
  readonly name: string;
  readonly description?: string;
  readonly inputSchema: unknown;
  readonly payloadSchema: unknown;
  readonly deliveryModes: readonly McpEventDeliveryMode[];
}

/** Event occurrence delivered by `events/poll`, `events/stream`, and webhooks. */
export interface McpEventOccurrence {
  readonly eventId: string;
  readonly name: string;
  readonly timestamp: string;
  readonly data: unknown;
  readonly cursor: string;
  readonly truncated?: boolean;
}

/** Request parameters for `events/poll`. */
export interface McpEventPollRequest {
  readonly name: string;
  readonly arguments?: Readonly<Record<string, unknown>>;
  readonly cursor?: string | null;
  readonly limit?: number;
}

/** Response payload for `events/poll`. */
export interface McpEventPollResult {
  readonly events: readonly McpEventOccurrence[];
  readonly cursor: string;
  readonly truncated?: boolean;
}

/** Request parameters for `events/stream`. */
export interface McpEventStreamRequest {
  readonly name: string;
  readonly arguments?: Readonly<Record<string, unknown>>;
  readonly cursor?: string | null;
}

/** Request parameters for `events/subscribe` (opt-in webhook delivery). */
export interface McpEventSubscribeRequest {
  readonly name: string;
  readonly arguments?: Readonly<Record<string, unknown>>;
  readonly callbackUrl: string;
  readonly secret: string;
  readonly ttlSeconds?: number;
}

/** Response payload for `events/subscribe`. */
export interface McpEventSubscribeResult {
  readonly subscriptionId: string;
  readonly expiresAt: string;
  readonly cursor: string;
}

/** Response payload for `events/unsubscribe`. */
export interface McpEventUnsubscribeResult {
  readonly unsubscribed: boolean;
}

/** Standard Webhooks headers emitted on outbound webhook POSTs. */
export interface StandardWebhookHeaders {
  readonly 'webhook-id': string;
  readonly 'webhook-timestamp': string;
  readonly 'webhook-signature': string;
}

/** Error thrown by an event backend mapping to a JSON-RPC error code. */
export class McpEventError extends Error {
  constructor(
    public readonly code: number,
    message: string,
    public readonly data?: unknown
  ) {
    super(message);
    this.name = 'McpEventError';
  }
}

/** Event backend wired into `serveMcp` / `mountMcp` for SEP-3415 (`events/*`). */
/** Whether caller, with who's principal, may see event def at all. */
export type McpEventAuthorizer = (caller: string, def: McpEventDefinition, who?: McpEventCaller) => boolean;

/** What an event asks of its reader, as an operation's auth: a principal, and one of permissions. */
export interface McpEventRequirement {
  readonly required: boolean;
  readonly permissions: readonly string[];
}

/**
 * The authorizeEvent of an endpoint whose events ask what requirements
 * name, checked as a tool's route checks its caller (authorize): an event
 * that needs a principal admits none without one, and one that names
 * permissions admits a principal matches finds holding one. An event
 * requirements does not name is admitted.
 */
export function mcpEventAuthorizer(requirements: Readonly<Record<string, McpEventRequirement>>, matches: PermissionMatcher = hasAnyPermission): McpEventAuthorizer {
  return (_caller, def, who) => {
    const need = Object.hasOwn(requirements, def.name) ? requirements[def.name]! : undefined;
    if (!need) return true;
    try {
      authorize(who?.principal ?? null, { public: !need.required && need.permissions.length === 0, required: need.required || need.permissions.length > 0, permissions: need.permissions }, matches);
      return true;
    } catch {
      return false;
    }
  };
}

/** Who reads an event set beside its caller key: the request's principal, which authorizeEvent checks an event's permissions against. */
export interface McpEventCaller {
  readonly principal: Principal | null;
}

export interface McpEventSet {
  /** Supported delivery modes advertised in `server/discover` capabilities. */
  deliveryModes(): readonly McpEventDeliveryMode[];
  list(caller: string, who?: McpEventCaller): Promise<readonly McpEventDefinition[]> | readonly McpEventDefinition[];
  poll(caller: string, req: McpEventPollRequest, who?: McpEventCaller): Promise<McpEventPollResult>;
  stream?(caller: string, req: McpEventStreamRequest, signal?: AbortSignal, who?: McpEventCaller): AsyncIterable<McpEventOccurrence>;
  subscribe?(caller: string, req: McpEventSubscribeRequest, who?: McpEventCaller): Promise<McpEventSubscribeResult>;
  unsubscribe?(caller: string, subscriptionId: string): Promise<McpEventUnsubscribeResult>;
}

/**
 * Validates an outbound webhook callback URL against SSRF rules:
 * - requires `https:` scheme (unless `allowInsecureLocalhost` is explicitly set for local tests)
 * - rejects embedded credentials (`user:pass@`)
 * - rejects localhost, `.localhost`, `.local`, `.internal`, private/loopback/link-local/CGNAT IPv4,
 *   and loopback/unspecified/ULA/link-local/IPv4-mapped IPv6 literals.
 */
export function validateWebhookCallbackUrl(rawUrl: string, options: { readonly allowInsecureLocalhost?: boolean } = {}): URL {
  let parsed: URL;
  try {
    parsed = new URL(rawUrl);
  } catch {
    throw new McpEventError(INVALID_PARAMS, `Invalid callbackUrl: ${JSON.stringify(rawUrl)}`);
  }
  if (parsed.username !== '' || parsed.password !== '') {
    throw new McpEventError(INVALID_PARAMS, 'callbackUrl must not contain credentials');
  }
  const scheme = parsed.protocol.toLowerCase();
  if (scheme !== 'https:') {
    if (!(options.allowInsecureLocalhost && scheme === 'http:')) {
      throw new McpEventError(INVALID_PARAMS, 'callbackUrl must use https://');
    }
  }
  const host = parsed.hostname.toLowerCase().replace(/^\[|\]$/g, '');
  if (!host) {
    throw new McpEventError(INVALID_PARAMS, 'callbackUrl must include a hostname');
  }
  if (options.allowInsecureLocalhost && (host === 'localhost' || host === '127.0.0.1' || host === '::1')) {
    return parsed;
  }
  if (isBlockedHost(host)) {
    throw new McpEventError(INVALID_PARAMS, `callbackUrl host ${JSON.stringify(host)} is not permitted (SSRF protection)`);
  }
  return parsed;
}

function isBlockedHost(host: string): boolean {
  if (
    host === 'localhost' ||
    host.endsWith('.localhost') ||
    host.endsWith('.local') ||
    host.endsWith('.internal') ||
    host === 'metadata.google.internal'
  ) {
    return true;
  }
  // Numeric / dotted IPv4 check.
  const ipv4 = parseIPv4(host);
  if (ipv4) {
    return isPrivateIPv4(ipv4);
  }
  // IPv6 check (contains ':').
  if (host.includes(':')) {
    return isBlockedIPv6(host);
  }
  return false;
}

function parseIPv4(host: string): [number, number, number, number] | undefined {
  const parts = host.split('.');
  if (parts.length !== 4) return undefined;
  const nums: number[] = [];
  for (const part of parts) {
    if (!/^\d{1,3}$/.test(part)) return undefined;
    const n = Number(part);
    if (!Number.isInteger(n) || n < 0 || n > 255) return undefined;
    nums.push(n);
  }
  return [nums[0], nums[1], nums[2], nums[3]];
}

function isPrivateIPv4([a, b]: [number, number, number, number]): boolean {
  if (a === 0) return true; // 0.0.0.0/8
  if (a === 10) return true; // 10.0.0.0/8
  if (a === 127) return true; // 127.0.0.0/8 loopback
  if (a === 169 && b === 254) return true; // 169.254.0.0/16 link-local / cloud metadata
  if (a === 172 && b >= 16 && b <= 31) return true; // 172.16.0.0/12
  if (a === 192 && b === 168) return true; // 192.168.0.0/16
  if (a === 100 && b >= 64 && b <= 127) return true; // 100.64.0.0/10 CGNAT
  if (a >= 224) return true; // multicast & reserved
  return false;
}

function isBlockedIPv6(host: string): boolean {
  const normalized = host.toLowerCase();
  if (normalized === '::' || normalized === '::1' || normalized === '0:0:0:0:0:0:0:1' || normalized === '0:0:0:0:0:0:0:0') {
    return true;
  }
  // IPv4-mapped IPv6 ::ffff:a.b.c.d or ::ffff:hex:hex
  if (normalized.startsWith('::ffff:')) {
    const tail = normalized.slice('::ffff:'.length);
    const v4 = parseIPv4(tail);
    if (v4) return isPrivateIPv4(v4);
    const hexParts = tail.split(':');
    if (hexParts.length === 2) {
      const hi = parseInt(hexParts[0], 16);
      const lo = parseInt(hexParts[1], 16);
      if (Number.isFinite(hi) && Number.isFinite(lo)) {
        return isPrivateIPv4([(hi >> 8) & 0xff, hi & 0xff, (lo >> 8) & 0xff, lo & 0xff]);
      }
    }
    return true;
  }
  // ULA fc00::/7 (fc.. or fd..) and link-local fe80::/10 (fe8..feb)
  const firstGroup = normalized.split(':')[0] ?? '';
  if (/^f[cd][0-9a-f]{2}$/.test(firstGroup)) return true;
  if (/^fe[89ab][0-9a-f]$/.test(firstGroup)) return true;
  if (/^ff[0-9a-f]{2}$/.test(firstGroup)) return true;
  return false;
}

function decodeStandardWebhookSecret(secret: string): Uint8Array {
  if (secret.startsWith('whsec_')) {
    const b64 = secret.slice('whsec_'.length);
    const bin = atob(b64);
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out;
  }
  return new TextEncoder().encode(secret);
}

function toBase64(bytes: Uint8Array): string {
  let bin = '';
  for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
  return btoa(bin);
}

function timingSafeEqual(a: Uint8Array, b: Uint8Array): boolean {
  if (a.length !== b.length) return false;
  let diff = 0;
  for (let i = 0; i < a.length; i++) diff |= a[i] ^ b[i];
  return diff === 0;
}

/**
 * Signs a raw webhook payload according to Standard Webhooks (used by SEP-3415
 * `events/subscribe` webhook delivery):
 *   `webhook-signature = v1,<base64(HMAC-SHA256(key, webhookId + "." + timestamp + "." + rawBody))>`
 */
export async function signStandardWebhook(
  secret: string,
  webhookId: string,
  timestampSeconds: number,
  rawBody: string | Uint8Array
): Promise<StandardWebhookHeaders> {
  const keyBytes = decodeStandardWebhookSecret(secret);
  const bodyBytes = typeof rawBody === 'string' ? new TextEncoder().encode(rawBody) : rawBody;
  const prefix = new TextEncoder().encode(`${webhookId}.${timestampSeconds}.`);
  const payload = new Uint8Array(prefix.length + bodyBytes.length);
  payload.set(prefix, 0);
  payload.set(bodyBytes, prefix.length);
  const cryptoKey = await crypto.subtle.importKey('raw', keyBytes as unknown as BufferSource, { name: 'HMAC', hash: 'SHA-256' }, false, ['sign']);
  const mac = new Uint8Array(await crypto.subtle.sign('HMAC', cryptoKey, payload as unknown as BufferSource));
  return {
    'webhook-id': webhookId,
    'webhook-timestamp': String(timestampSeconds),
    'webhook-signature': `v1,${toBase64(mac)}`,
  };
}

/** Verifies Standard Webhooks headers against raw body bytes and replay window. */
export async function verifyStandardWebhook(
  secret: string,
  headers: Readonly<Record<string, string | undefined>>,
  rawBody: string | Uint8Array,
  nowSeconds: number = Math.floor(Date.now() / 1000),
  toleranceSeconds: number = DEFAULT_STANDARD_WEBHOOK_TOLERANCE_SECONDS
): Promise<boolean> {
  const id = headers['webhook-id'];
  const tsRaw = headers['webhook-timestamp'];
  const sigHeader = headers['webhook-signature'];
  if (!id || !tsRaw || !sigHeader) return false;
  const ts = Number(tsRaw);
  if (!Number.isInteger(ts) || Math.abs(nowSeconds - ts) > toleranceSeconds) return false;
  const expected = await signStandardWebhook(secret, id, ts, rawBody);
  const expectedBytes = new TextEncoder().encode(expected['webhook-signature']);
  for (const part of sigHeader.split(/\s+/)) {
    const partBytes = new TextEncoder().encode(part);
    if (timingSafeEqual(expectedBytes, partBytes)) return true;
  }
  return false;
}

interface StoredEvent {
  seq: number;
  eventId: string;
  name: string;
  timestamp: string;
  data: unknown;
  allowedCallers?: readonly string[];
}

interface StoredSubscription {
  subscriptionId: string;
  caller: string;
  name: string;
  args: Readonly<Record<string, unknown>>;
  callbackUrl: string;
  secret: string;
  expiresAtMs: number;
}

export interface MemoryMcpEventStoreOptions {
  readonly definitions: readonly McpEventDefinition[];
  readonly maxRetainedEvents?: number;
  readonly webhookMaxTtlSeconds?: number;
  readonly allowInsecureLocalhost?: boolean;
  readonly now?: () => number;
  readonly authorizeEvent?: McpEventAuthorizer;
  readonly matchFilter?: (args: Readonly<Record<string, unknown>>, data: unknown) => boolean;
}

/**
 * In-memory implementation of `McpEventSet` supporting `events/list`,
 * `events/poll`, `events/stream`, `events/subscribe`, and `events/unsubscribe`
 * with cursor tracking, retention truncation, caller isolation, and SSRF validation.
 */
export class MemoryMcpEventStore implements McpEventSet {
  private readonly defs = new Map<string, McpEventDefinition>();
  private readonly log: StoredEvent[] = [];
  private readonly subscriptions = new Map<string, StoredSubscription>();
  private readonly listeners = new Set<(ev: StoredEvent) => void>();
  private readonly maxRetainedEvents: number;
  private readonly webhookMaxTtlSeconds: number;
  private readonly allowInsecureLocalhost: boolean;
  private readonly now: () => number;
  private readonly authorizeEvent: McpEventAuthorizer;
  private readonly matchFilter: (args: Readonly<Record<string, unknown>>, data: unknown) => boolean;
  private nextSeq = 1;
  private minSeq = 1;

  constructor(options: MemoryMcpEventStoreOptions) {
    for (const def of options.definitions) {
      this.defs.set(def.name, def);
    }
    this.maxRetainedEvents = options.maxRetainedEvents ?? 1000;
    this.webhookMaxTtlSeconds = options.webhookMaxTtlSeconds ?? DEFAULT_MCP_EVENT_WEBHOOK_MAX_TTL_SECONDS;
    this.allowInsecureLocalhost = options.allowInsecureLocalhost ?? false;
    this.now = options.now ?? (() => Date.now());
    this.authorizeEvent = options.authorizeEvent ?? (() => true);
    this.matchFilter = options.matchFilter ?? defaultFilterMatch;
  }

  deliveryModes(): readonly McpEventDeliveryMode[] {
    const modes = new Set<McpEventDeliveryMode>();
    for (const def of this.defs.values()) {
      for (const m of def.deliveryModes) modes.add(m);
    }
    const order: McpEventDeliveryMode[] = ['poll', 'push', 'webhook'];
    return order.filter(m => modes.has(m));
  }

  /** Appends an event occurrence and wakes any live `events/stream` listeners. */
  publish(name: string, data: unknown, options: { readonly eventId?: string; readonly timestamp?: string; readonly allowedCallers?: readonly string[] } = {}): McpEventOccurrence {
    const seq = this.nextSeq++;
    const stored: StoredEvent = {
      seq,
      eventId: options.eventId ?? `evt_${seq}`,
      name,
      timestamp: options.timestamp ?? new Date(this.now()).toISOString(),
      data,
      allowedCallers: options.allowedCallers,
    };
    this.log.push(stored);
    while (this.log.length > this.maxRetainedEvents) {
      this.log.shift();
      this.minSeq = this.log[0]?.seq ?? this.nextSeq;
    }
    for (const listener of this.listeners) {
      listener(stored);
    }
    return {
      eventId: stored.eventId,
      name: stored.name,
      timestamp: stored.timestamp,
      data: stored.data,
      cursor: String(stored.seq),
    };
  }

  list(caller: string, who?: McpEventCaller): readonly McpEventDefinition[] {
    const out: McpEventDefinition[] = [];
    for (const def of this.defs.values()) {
      if (this.authorizeEvent(caller, def, who)) out.push(def);
    }
    return out;
  }

  async poll(caller: string, req: McpEventPollRequest, who?: McpEventCaller): Promise<McpEventPollResult> {
    const def = this.requireEvent(caller, req.name, 'poll', who);
    void def;
    const args = req.arguments ?? {};
    const currentWatermark = String(this.nextSeq - 1);
    if (req.cursor === null || req.cursor === undefined) {
      return { events: [], cursor: currentWatermark };
    }
    const afterSeq = parseCursor(req.cursor);
    const truncated = this.log.length > 0 && afterSeq > 0 && afterSeq < this.minSeq - 1;
    const limit = req.limit !== undefined && req.limit > 0 ? req.limit : 100;
    const matched: McpEventOccurrence[] = [];
    let lastCursor = req.cursor;
    for (const entry of this.log) {
      if (entry.seq <= afterSeq) continue;
      lastCursor = String(entry.seq);
      if (entry.name !== req.name) continue;
      if (entry.allowedCallers && !entry.allowedCallers.includes(caller)) continue;
      if (!this.matchFilter(args, entry.data)) continue;
      matched.push({
        eventId: entry.eventId,
        name: entry.name,
        timestamp: entry.timestamp,
        data: entry.data,
        cursor: String(entry.seq),
        ...(truncated && matched.length === 0 ? { truncated: true } : {}),
      });
      if (matched.length >= limit) break;
    }
    return {
      events: matched,
      cursor: matched.length > 0 ? matched[matched.length - 1].cursor : Math.max(afterSeq, this.nextSeq - 1).toString(),
      ...(truncated ? { truncated: true } : {}),
    };
  }

  async *stream(caller: string, req: McpEventStreamRequest, signal?: AbortSignal, who?: McpEventCaller): AsyncIterable<McpEventOccurrence> {
    this.requireEvent(caller, req.name, 'push', who);
    const args = req.arguments ?? {};
    let lastSeq = req.cursor !== null && req.cursor !== undefined ? parseCursor(req.cursor) : this.nextSeq - 1;

    // Backfill any buffered events past cursor.
    for (const entry of this.log) {
      if (signal?.aborted) return;
      if (entry.seq <= lastSeq) continue;
      lastSeq = entry.seq;
      if (entry.name !== req.name) continue;
      if (entry.allowedCallers && !entry.allowedCallers.includes(caller)) continue;
      if (!this.matchFilter(args, entry.data)) continue;
      yield {
        eventId: entry.eventId,
        name: entry.name,
        timestamp: entry.timestamp,
        data: entry.data,
        cursor: String(entry.seq),
      };
    }

    if (signal?.aborted) return;

    const queue: StoredEvent[] = [];
    let notify: (() => void) | undefined;
    const onEvent = (ev: StoredEvent) => {
      if (ev.seq <= lastSeq) return;
      queue.push(ev);
      notify?.();
      notify = undefined;
    };
    const onAbort = () => {
      notify?.();
      notify = undefined;
    };
    this.listeners.add(onEvent);
    signal?.addEventListener('abort', onAbort, { once: true });
    try {
      while (!signal?.aborted) {
        while (queue.length > 0) {
          const entry = queue.shift()!;
          lastSeq = entry.seq;
          if (entry.name !== req.name) continue;
          if (entry.allowedCallers && !entry.allowedCallers.includes(caller)) continue;
          if (!this.matchFilter(args, entry.data)) continue;
          yield {
            eventId: entry.eventId,
            name: entry.name,
            timestamp: entry.timestamp,
            data: entry.data,
            cursor: String(entry.seq),
          };
        }
        if (signal?.aborted) break;
        await new Promise<void>(resolve => {
          notify = resolve;
        });
      }
    } finally {
      this.listeners.delete(onEvent);
      signal?.removeEventListener('abort', onAbort);
    }
  }

  async subscribe(caller: string, req: McpEventSubscribeRequest, who?: McpEventCaller): Promise<McpEventSubscribeResult> {
    this.requireEvent(caller, req.name, 'webhook', who);
    validateWebhookCallbackUrl(req.callbackUrl, { allowInsecureLocalhost: this.allowInsecureLocalhost });
    if (!req.secret || req.secret.length < 16) {
      throw new McpEventError(INVALID_PARAMS, 'Webhook signing secret must be at least 16 characters');
    }
    const requestedTtl = req.ttlSeconds ?? this.webhookMaxTtlSeconds;
    if (!Number.isInteger(requestedTtl) || requestedTtl < 60) {
      throw new McpEventError(INVALID_PARAMS, 'ttlSeconds must be an integer >= 60');
    }
    const effectiveTtl = Math.min(requestedTtl, this.webhookMaxTtlSeconds);
    const subscriptionId = `sub_${crypto.randomUUID().replace(/-/g, '')}`;
    const expiresAtMs = this.now() + effectiveTtl * 1000;
    this.subscriptions.set(subscriptionId, {
      subscriptionId,
      caller,
      name: req.name,
      args: req.arguments ?? {},
      callbackUrl: req.callbackUrl,
      secret: req.secret,
      expiresAtMs,
    });
    return {
      subscriptionId,
      expiresAt: new Date(expiresAtMs).toISOString(),
      cursor: String(this.nextSeq - 1),
    };
  }

  async unsubscribe(caller: string, subscriptionId: string): Promise<McpEventUnsubscribeResult> {
    const sub = this.subscriptions.get(subscriptionId);
    if (!sub || sub.caller !== caller) {
      return { unsubscribed: false };
    }
    this.subscriptions.delete(subscriptionId);
    return { unsubscribed: true };
  }

  /** Returns active webhook subscriptions (for testing or worker delivery loops). */
  activeSubscriptions(name?: string): readonly StoredSubscription[] {
    const nowMs = this.now();
    const out: StoredSubscription[] = [];
    for (const sub of this.subscriptions.values()) {
      if (sub.expiresAtMs <= nowMs) continue;
      if (name !== undefined && sub.name !== name) continue;
      out.push(sub);
    }
    return out;
  }

  private requireEvent(caller: string, name: string, mode: McpEventDeliveryMode, who?: McpEventCaller): McpEventDefinition {
    const def = this.defs.get(name);
    if (!def || !this.authorizeEvent(caller, def, who)) {
      throw new McpEventError(INVALID_PARAMS, `Unknown event: ${JSON.stringify(name)}`);
    }
    if (!def.deliveryModes.includes(mode)) {
      throw new McpEventError(INVALID_PARAMS, `Event ${JSON.stringify(name)} does not support delivery mode ${JSON.stringify(mode)}`);
    }
    return def;
  }
}

function parseCursor(cursor: string): number {
  if (!/^\d+$/.test(cursor)) {
    throw new McpEventError(INVALID_PARAMS, `Invalid event cursor: ${JSON.stringify(cursor)}`);
  }
  return Number(cursor);
}

function defaultFilterMatch(args: Readonly<Record<string, unknown>>, data: unknown): boolean {
  const entries = Object.entries(args);
  if (entries.length === 0) return true;
  if (typeof data !== 'object' || data === null || Array.isArray(data)) return false;
  const obj = data as Record<string, unknown>;
  for (const [k, v] of entries) {
    if (v === undefined) continue;
    if (obj[k] !== v) return false;
  }
  return true;
}
