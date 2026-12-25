import { hasAnyPermission, type PermissionMatcher, type Principal } from './auth.js';
import { withCaller } from './caller.js';
import { OperationResult } from './envelope.js';
import type { Logger } from './logger.js';
import type { OperationSpec, RequestContext } from './operation.js';
import { HttpProblem } from './problem.js';
import { clientIpOf } from './ratelimit.js';
import { LINK_ENDED, SIGN_IN_REQUIRED } from './share.js';
import { currentTenant, withTenant, type TenantContext } from './tenancy.js';
import {
  DEFAULT_MAX_BACKFILL_ROWS,
  DEFAULT_MAX_QUEUE_BYTES,
  DEFAULT_MAX_QUEUE_FRAMES,
  DEFAULT_MAX_SUBS_PER_CONNECTION,
  DEFAULT_MAX_TRACKED_VISIBLE_IDS,
  canonicalJson,
  compareDeltaCursors,
  extractDeltaItems,
  hashResult,
  isDeltaCursorExpired,
  matchesWatch,
  rerunIntervalMsOf,
  subscriptionWatchParams,
  subscriberKey,
  toSubscriptionErrorEvent,
  type DeltaItemRecord,
  type OperationSubscribable,
  type SubscriptionFrame,
  type SubscriptionHub,
  type SubscriptionNotice,
  type SubscriptionPhase,
} from './subscribe.js';

/*
Workers-safe multiplexed WebSocket subscription session (#927).

Allows a client watching many operations/channels to multiplex independent
subscriptions over a single WebSocket connection (e.g. `/api/subscriptions`):

Client -> Server JSON frames:
  - ["SUB", subId, op, params?, cursor?]
  - ["UNSUB", subId]
  - ["PING"]

Server -> Client JSON frames:
  - { type: "item",     subId, cursor, data }
  - { type: "snapshot", subId, cursor, data }
  - { type: "gone",     subId, cursor, id }        (zero row fields)
  - { type: "eose",     subId, cursor }
  - { type: "reset",    subId, reason }
  - { type: "closed",   subId, code, status?, message? }
  - { type: "pong" }

Shares SubscriptionHub, route authentication, @rateLimit (counted per SUB
open), maxSubsPerConnection, 4-step overlap-safe open sequence, bounded
outbound backpressure (closed("slow_consumer")), auth expiry closing all
subscriptions on the socket, and graceful drain jitter on shutdown.

Imports nothing from node: so it runs identically on Bun, Node, and Workers.
*/

/** Minimal WebSocket transport adapter implemented by Bun ServerWebSocket, WebSocket, or tests. */
export interface MultiplexSocket {
  /** Sends a JSON text frame; may return false or throw when backpressured/closed. */
  send(data: string): boolean | number | void;
  /** Current buffered outbound bytes reported by the transport, if available. */
  readonly bufferedAmount?: number;
  /** Closes the underlying socket cleanly. */
  close(code?: number, reason?: string): void;
}

/** One @subscribable operation registered for multiplexed WebSocket dispatch. */
export interface MultiplexOperationEntry {
  readonly spec: OperationSpec;
  readonly subscribable: OperationSubscribable;
  /** Optional per-SUB open hook (runs @rateLimit, permission checks, param validation), after recheckAuth. */
  readonly checkOpen?: (ctx: RequestContext, params: Readonly<Record<string, unknown>>) => Promise<void> | void;
  /**
   * The route's authentication and permission checks (#696): run when a SUB
   * opens, where it sets the subscription's ctx.principal and
   * ctx.serviceCaller, and again before each run after the first. A caller
   * it refuses, or one whose subject is not the one the subscription opened
   * with, closes every subscription on the socket.
   */
  readonly recheckAuth?: (ctx: RequestContext) => Promise<void>;
  /** Executes the read operation as ctx.principal and returns the view value. */
  readonly run: (ctx: RequestContext, params: Readonly<Record<string, unknown>>) => Promise<unknown>;
  /** Optional custom cursor retention expiry check. */
  readonly isCursorExpired?: (cursor: string) => boolean;
}

export interface MultiplexSessionOptions {
  readonly socket: MultiplexSocket;
  readonly hub: SubscriptionHub;
  readonly operations: ReadonlyMap<string, MultiplexOperationEntry> | Readonly<Record<string, MultiplexOperationEntry>>;
  /** Base request context captured on WebSocket upgrade (headers, principal, IP, etc.). */
  readonly baseContext: RequestContext;
  /** Re-authenticates the connection's caller (e.g. session/token validity). */
  readonly recheckConnectionAuth?: (ctx: RequestContext) => Promise<void>;
  readonly permissionMatcher?: PermissionMatcher;
  readonly maxSubsPerConnection?: number;
  readonly maxQueueFrames?: number;
  readonly maxQueueBytes?: number;
  /** Optional periodic auth re-check interval in ms while idle; 0 disables timer (rechecks still run on fan-out). */
  readonly authRecheckIntervalMs?: number;
  readonly onError?: (error: unknown, ctx: RequestContext) => HttpProblem | Response | undefined | Promise<HttpProblem | Response | undefined>;
  /** Where a subscription's terminal internal_error is logged (#1124); createLogger()'s JSON lines on stdout when absent. */
  readonly logger?: Logger;
  /**
   * The tenant the socket's upgrade request resolved; the tenant active
   * when the session is constructed when absent. Every frame, auth recheck
   * and re-run on the socket runs in it.
   */
  readonly tenant?: TenantContext;
  readonly now?: () => number;
}

interface ActiveSub {
  readonly subId: string;
  readonly opName: string;
  readonly entry: MultiplexOperationEntry;
  /** The subscription's own context: the socket's, with its operation and caller. */
  readonly ctx: RequestContext;
  /** The caller's subject when the subscription opened. */
  readonly subject: string | undefined;
  readonly params: Readonly<Record<string, unknown>>;
  readonly pathParams: Readonly<Record<string, string>>;
  /** pathParams as the watches compare them with a notice, a UUID hyphenated (#1078). */
  readonly watchParams: Readonly<Record<string, string>>;
  phase: SubscriptionPhase;
  closed: boolean;
  running: boolean;
  pending: boolean;
  lastRunAt: number;
  seq: number;
  lastHash: string | undefined;
  currentCursor: string;
  readonly visibleRows: Map<string, string>;
  readonly bufferedNotices: (SubscriptionNotice | undefined)[];
  bufferOverflowed: boolean;
  debounceTimer: ReturnType<typeof setTimeout> | undefined;
  lifetimeTimer: ReturnType<typeof setTimeout> | undefined;
  /** The wait for the subscription's next run on the clock (#1053). */
  rerunTimer: ReturnType<typeof setTimeout> | undefined;
  unsubscribeNotice: (() => void) | undefined;
  releaseSlot: () => void;
}

/** The codes a socket's caller check closes it with, all of them with the close code 4401. */
const AUTH_CLOSE_CODES: ReadonlySet<string> = new Set(['unauthorized', 'forbidden', LINK_ENDED, SIGN_IN_REQUIRED]);

/** The code a socket closes with for a failure of its caller's check: a share link's own (#1360), else the status's. */
function authCloseCode(event: { readonly status: number; readonly code: string }): string {
  if (event.code === LINK_ENDED || event.code === SIGN_IN_REQUIRED) return event.code;
  return event.status === 401 ? 'unauthorized' : event.status === 403 ? 'forbidden' : event.code;
}

function resolveOperationsMap(
  ops: ReadonlyMap<string, MultiplexOperationEntry> | Readonly<Record<string, MultiplexOperationEntry>>
): ReadonlyMap<string, MultiplexOperationEntry> {
  if (ops instanceof Map) return ops;
  const map = new Map<string, MultiplexOperationEntry>();
  for (const [k, v] of Object.entries(ops)) {
    map.set(k, v);
  }
  return map;
}

function shapeOpResult(result: unknown, spec: OperationSpec): unknown {
  const unwrapped = result instanceof OperationResult ? result.data : result;
  if (spec.outputIsArrayOfArrays) {
    if (unwrapped === undefined || unwrapped === null) return [];
    return Array.isArray(unwrapped) ? unwrapped.map((row: unknown) => row ?? []) : unwrapped;
  }
  return unwrapped ?? null;
}

/**
 * The context of a multiplexed socket's upgrade request, a session's
 * baseContext: its headers, which carry the socket's credentials, its query
 * and the client's address, with no caller. Each subscription's context
 * names its operation and its caller (MultiplexOperationEntry.recheckAuth).
 */
export function multiplexBaseContext(request: Request, remoteAddress?: string): RequestContext {
  const url = new URL(request.url);
  const clientIp = clientIpOf(request.headers, remoteAddress);
  return {
    requestId: request.headers.get('x-request-id') ?? crypto.randomUUID(),
    // The socket serves many operations; subscriptionContext names each one's.
    operation: undefined as unknown as OperationSpec,
    method: request.method,
    path: url.pathname,
    headers: request.headers,
    raw: request,
    signal: new AbortController().signal,
    ...(remoteAddress !== undefined ? { remoteAddress } : {}),
    ...(clientIp !== undefined ? { clientIp } : {}),
    pathParams: {},
    query: url.searchParams,
    principal: null,
    serviceCaller: null,
    responseHeaders: new Headers(),
  };
}

/** The subscription's context: the socket's, for its operation, with the socket's caller until recheckAuth sets its own. */
function subscriptionContext(
  base: RequestContext,
  spec: OperationSpec,
  pathParams: Readonly<Record<string, string>>
): RequestContext {
  let path = spec.path;
  for (const [k, v] of Object.entries(pathParams)) {
    path = path.replaceAll(`{${k}}`, encodeURIComponent(v));
  }
  return {
    ...base,
    operation: spec,
    method: 'GET',
    path,
    pathParams,
    principal: base.principal ?? null,
    serviceCaller: base.serviceCaller ?? null,
  };
}

function toStringParams(params: Readonly<Record<string, unknown>>): Record<string, string> {
  const out: Record<string, string> = {};
  for (const [k, v] of Object.entries(params)) {
    if (v !== undefined && v !== null) out[k] = String(v);
  }
  return out;
}

/**
 * Manages one multiplexed WebSocket connection hosting up to
 * `maxSubsPerConnection` independent @subscribable streams (#927).
 */
export class MultiplexSubscriptionSession {
  readonly #socket: MultiplexSocket;
  readonly #hub: SubscriptionHub;
  readonly #operations: ReadonlyMap<string, MultiplexOperationEntry>;
  readonly #baseCtx: RequestContext;
  readonly #recheckConnAuth: ((ctx: RequestContext) => Promise<void>) | undefined;
  readonly #permissionMatcher: PermissionMatcher;
  readonly #maxSubs: number;
  readonly #maxQueueFrames: number;
  readonly #maxQueueBytes: number;
  readonly #onError: MultiplexSessionOptions['onError'];
  readonly #logger: Logger | undefined;
  readonly #tenant: TenantContext | undefined;
  readonly #now: () => number;

  readonly #subs = new Map<string, ActiveSub>();
  readonly #outboundQueue: string[] = [];
  #queuedBytes = 0;
  #closed = false;
  #unregisterClose: (() => void) | undefined;
  #authTimer: ReturnType<typeof setInterval> | undefined;

  constructor(options: MultiplexSessionOptions) {
    this.#socket = options.socket;
    this.#hub = options.hub;
    this.#operations = resolveOperationsMap(options.operations);
    this.#baseCtx = options.baseContext;
    this.#recheckConnAuth = options.recheckConnectionAuth;
    this.#permissionMatcher = options.permissionMatcher ?? hasAnyPermission;
    this.#maxSubs = Math.max(1, options.maxSubsPerConnection ?? DEFAULT_MAX_SUBS_PER_CONNECTION);
    this.#maxQueueFrames = Math.max(1, options.maxQueueFrames ?? DEFAULT_MAX_QUEUE_FRAMES);
    this.#maxQueueBytes = Math.max(256, options.maxQueueBytes ?? DEFAULT_MAX_QUEUE_BYTES);
    this.#onError = options.onError;
    this.#logger = options.logger;
    // The tenant the socket's request resolved, as a per-route stream keeps
    // its request's (#1121). Bun hands each message to the websocket
    // handlers, and the hub each notice, outside the upgrade's scope; each
    // frame, recheck and re-run runs inside the tenant, so a tenant-scoped
    // read reads the socket's tenant and the caller's membership is checked
    // in it.
    this.#tenant = options.tenant ?? currentTenant();
    this.#now = options.now ?? Date.now;

    this.#unregisterClose = this.#hub.onClose(reason => {
      this.closeAll(reason ?? 'server_draining');
    });

    const authInterval = options.authRecheckIntervalMs ?? 0;
    if (authInterval > 0 && this.#recheckConnAuth) {
      this.#authTimer = setInterval(() => {
        void this.#checkConnectionAuth();
      }, authInterval);
    }
  }

  /** Number of currently active subscriptions on this connection. */
  get activeCount(): number {
    return this.#subs.size;
  }

  /** Active subscription IDs currently registered on this connection. */
  activeSubIds(): string[] {
    return [...this.#subs.keys()];
  }

  /** Handles one raw JSON text message received from the WebSocket client, in the socket's tenant. */
  handleMessage(raw: string): Promise<void> {
    return this.#inTenant(() => this.#handleMessage(raw));
  }

  /** Runs fn in the socket's tenant, or as it is when the socket resolved none. */
  #inTenant<T>(fn: () => Promise<T>): Promise<T> {
    const tenant = this.#tenant;
    return tenant ? withTenant(tenant, fn) : fn();
  }

  async #handleMessage(raw: string): Promise<void> {
    if (this.#closed) return;
    let parsed: unknown;
    try {
      parsed = JSON.parse(raw);
    } catch {
      this.#sendFrame({ type: 'closed', subId: '', code: 'bad_request', status: 400, message: 'Invalid JSON frame' });
      return;
    }
    if (!Array.isArray(parsed) || parsed.length === 0 || typeof parsed[0] !== 'string') {
      this.#sendFrame({
        type: 'closed',
        subId: '',
        code: 'bad_request',
        status: 400,
        message: 'Expected ["SUB", subId, op, params?, cursor?] or ["UNSUB", subId]',
      });
      return;
    }
    const kind = parsed[0];
    if (kind === 'PING') {
      this.#sendRaw(JSON.stringify({ type: 'pong' }));
      return;
    }
    if (kind === 'UNSUB') {
      const subId = typeof parsed[1] === 'string' ? parsed[1] : '';
      if (!subId) return;
      this.#closeSub(subId, 'unsubscribed');
      return;
    }
    if (kind === 'SUB') {
      const subId = typeof parsed[1] === 'string' ? parsed[1] : '';
      const opName = typeof parsed[2] === 'string' ? parsed[2] : '';
      const rawParams =
        parsed.length >= 4 && parsed[3] !== null && typeof parsed[3] === 'object' && !Array.isArray(parsed[3])
          ? (parsed[3] as Record<string, unknown>)
          : {};
      const cursor = parsed.length >= 5 && typeof parsed[4] === 'string' ? parsed[4] : '';
      await this.#openSub(subId, opName, rawParams, cursor);
      return;
    }
    this.#sendFrame({
      type: 'closed',
      subId: '',
      code: 'bad_request',
      status: 400,
      message: `Unknown frame command ${JSON.stringify(kind)}`,
    });
  }

  /** Flushes queued outbound frames (useful when a transport signals drain/writable). */
  flush(): void {
    if (this.#closed) return;
    while (this.#outboundQueue.length > 0) {
      const next = this.#outboundQueue[0]!;
      const buffered = this.#socket.bufferedAmount ?? 0;
      if (buffered > this.#maxQueueBytes) {
        this.#terminateSlowConsumer();
        return;
      }
      try {
        const res = this.#socket.send(next);
        if (res === false) return;
        this.#outboundQueue.shift();
        this.#queuedBytes -= next.length;
      } catch {
        this.handleSocketClose();
        return;
      }
    }
  }

  /** Closes all active subscriptions with `code` and closes the WebSocket cleanly. */
  closeAll(code: string, status?: number, message?: string): void {
    if (this.#closed) return;
    const ids = [...this.#subs.keys()];
    for (const id of ids) {
      this.#cleanupSub(id, code, status, message);
    }
    this.#closed = true;
    this.#teardownTimers();
    try {
      this.#socket.close(AUTH_CLOSE_CODES.has(code) ? 4401 : 1000, code);
    } catch {
      // Socket already closed.
    }
  }

  /** Called when the underlying WebSocket disconnects from the client side. */
  handleSocketClose(): void {
    if (this.#closed) return;
    this.#closed = true;
    this.#teardownTimers();
    for (const id of [...this.#subs.keys()]) {
      this.#teardownSubResources(this.#subs.get(id)!);
    }
    this.#subs.clear();
    this.#outboundQueue.length = 0;
    this.#queuedBytes = 0;
  }

  #teardownTimers(): void {
    if (this.#authTimer !== undefined) {
      clearInterval(this.#authTimer);
      this.#authTimer = undefined;
    }
    this.#unregisterClose?.();
    this.#unregisterClose = undefined;
  }

  #sendFrame(frame: SubscriptionFrame, isTerminal = false): boolean {
    return this.#sendRaw(JSON.stringify(frame), isTerminal);
  }

  #sendRaw(payload: string, isTerminal = false): boolean {
    if (this.#closed) return false;
    const buffered = this.#socket.bufferedAmount ?? 0;
    if (
      !isTerminal &&
      (buffered + payload.length > this.#maxQueueBytes ||
        this.#outboundQueue.length >= this.#maxQueueFrames ||
        this.#queuedBytes + payload.length > this.#maxQueueBytes)
    ) {
      this.#terminateSlowConsumer();
      return false;
    }
    if (this.#outboundQueue.length === 0) {
      try {
        const res = this.#socket.send(payload);
        if (res !== false) return true;
      } catch {
        this.handleSocketClose();
        return false;
      }
    }
    if (!isTerminal && (this.#outboundQueue.length >= this.#maxQueueFrames || this.#queuedBytes + payload.length > this.#maxQueueBytes)) {
      this.#terminateSlowConsumer();
      return false;
    }
    this.#outboundQueue.push(payload);
    this.#queuedBytes += payload.length;
    return true;
  }

  #terminateSlowConsumer(): void {
    if (this.#closed) return;
    this.#outboundQueue.length = 0;
    this.#queuedBytes = 0;
    const ids = [...this.#subs.keys()];
    for (const id of ids) {
      const sub = this.#subs.get(id);
      if (sub) {
        this.#teardownSubResources(sub);
        this.#subs.delete(id);
      }
      try {
        this.#socket.send(JSON.stringify({ type: 'closed', subId: id, code: 'slow_consumer' }));
      } catch {
        // Ignore send error while tearing down stalled consumer.
      }
    }
    this.#closed = true;
    this.#teardownTimers();
    try {
      this.#socket.close(1008, 'slow_consumer');
    } catch {
      // Ignore close error.
    }
  }

  async #checkConnectionAuth(): Promise<boolean> {
    if (this.#closed || !this.#recheckConnAuth) return !this.#closed;
    try {
      const recheck = this.#recheckConnAuth;
      await this.#inTenant(() => recheck(this.#baseCtx));
      return !this.#closed;
    } catch (error) {
      const ev = await toSubscriptionErrorEvent(error, this.#baseCtx, this.#onError, this.#logger);
      const code = authCloseCode(ev);
      this.closeAll(code, ev.status, ev.message);
      return false;
    }
  }

  async #openSub(
    subId: string,
    opName: string,
    params: Readonly<Record<string, unknown>>,
    cursor: string
  ): Promise<void> {
    if (!subId) {
      this.#sendFrame({ type: 'closed', subId: '', code: 'bad_request', status: 400, message: 'subId is required' });
      return;
    }
    if (this.#subs.has(subId)) {
      // Replace existing subscription with the same subId cleanly.
      this.#cleanupSub(subId, 'replaced');
    }
    if (this.#subs.size >= this.#maxSubs) {
      this.#sendFrame({
        type: 'closed',
        subId,
        code: 'too_many_subscriptions',
        status: 429,
        message: `Maximum concurrent subscriptions per connection (${this.#maxSubs}) exceeded`,
      });
      return;
    }

    const entry = this.#operations.get(opName);
    if (!entry) {
      this.#sendFrame({
        type: 'closed',
        subId,
        code: 'not_found',
        status: 404,
        message: `Unknown subscribable operation ${JSON.stringify(opName)}`,
      });
      return;
    }

    // Step 1: Authenticate the subscription's caller with the route's own
    // checks, then run route controls (rate limit, permissions, validation).
    // A socket carries one set of credentials, so a 401 or 403 closes it.
    const pathParams = toStringParams(params);
    const subCtx = subscriptionContext(this.#baseCtx, entry.spec, pathParams);
    try {
      if (this.#recheckConnAuth) {
        await this.#recheckConnAuth(this.#baseCtx);
      }
      if (entry.recheckAuth) {
        await entry.recheckAuth(subCtx);
      }
      if (entry.checkOpen) {
        await entry.checkOpen(subCtx, params);
      }
    } catch (error) {
      const ev = await toSubscriptionErrorEvent(error, subCtx, this.#onError, this.#logger);
      if (ev.status === 401 || ev.status === 403) {
        const code = authCloseCode(ev);
        this.#sendFrame({ type: 'closed', subId, code, status: ev.status, message: ev.message }, true);
        this.closeAll(code, ev.status, ev.message);
        return;
      }
      this.#sendFrame({ type: 'closed', subId, code: ev.code, status: ev.status, message: ev.message });
      return;
    }

    if (this.#closed) return;

    const callerKey = subscriberKey(subCtx);

    let releaseSlot: () => void;
    try {
      releaseSlot = this.#hub.acquireSlot(
        callerKey,
        Math.max(entry.subscribable.maxStreamsPerCaller, this.#maxSubs)
      );
    } catch (error) {
      const ev = await toSubscriptionErrorEvent(error, subCtx, this.#onError, this.#logger);
      this.#sendFrame({ type: 'closed', subId, code: ev.code, status: ev.status, message: ev.message });
      return;
    }

    const sub: ActiveSub = {
      subId,
      opName,
      entry,
      ctx: subCtx,
      subject: subCtx.principal?.subject,
      params,
      pathParams,
      watchParams: subscriptionWatchParams(entry.spec.pathParams, pathParams),
      phase: 'buffering',
      closed: false,
      running: false,
      pending: false,
      lastRunAt: 0,
      seq: 0,
      lastHash: undefined,
      currentCursor: cursor,
      visibleRows: new Map(),
      bufferedNotices: [],
      bufferOverflowed: false,
      debounceTimer: undefined,
      lifetimeTimer: undefined,
      rerunTimer: undefined,
      unsubscribeNotice: undefined,
      releaseSlot,
    };

    this.#subs.set(subId, sub);

    // Step 2: Register in SubscriptionRegistry in `buffering` state BEFORE backfill (#927).
    const watchTables = Array.from(
      new Set(
        entry.subscribable.watches.flatMap(w =>
          w.sqlTable === w.table ? [w.sqlTable] : [w.sqlTable, w.table]
        )
      )
    );
    sub.unsubscribeNotice = this.#hub.register(watchTables, notice => {
      if (sub.closed || this.#closed) return;
      if (notice !== undefined) {
        let matched = false;
        for (const watch of entry.subscribable.watches) {
          if (matchesWatch(notice, watch, sub.watchParams, sub.ctx.principal, this.#permissionMatcher)) {
            matched = true;
            break;
          }
        }
        if (!matched) return;
      }
      if (notice?.signal !== undefined) {
        this.#sendFrame({ type: 'signal', subId: sub.subId, signal: notice.signal });
        if (notice.signal.ephemeral) return;
      }
      if (sub.phase === 'buffering' || sub.phase === 'draining') {
        if (sub.bufferedNotices.length < 1024) {
          sub.bufferedNotices.push(notice);
        } else {
          sub.bufferOverflowed = true;
        }
        return;
      }
      this.#scheduleSubRun(sub);
    });

    const maxLifetimeMs = Math.max(1, entry.subscribable.maxLifetimeSeconds) * 1000;
    sub.lifetimeTimer = setTimeout(() => {
      this.#closeSub(subId, 'max_lifetime');
    }, maxLifetimeMs);

    // Step 3: Execute backfill query AFTER registration (#927).
    await this.#executeSub(sub, true);
  }

  /**
   * Runs a subscription once and starts its wait for the next run on the
   * clock (#1053): the timer asks for a run as a notice does, through
   * #scheduleSubRun, on a subscription whose last run is a whole
   * rerunIntervalSeconds old.
   */
  async #executeSub(sub: ActiveSub, isBackfill: boolean): Promise<void> {
    try {
      // A notice or a timer starts a re-run outside the socket's tenant.
      await this.#inTenant(() => this.#runSub(sub, isBackfill));
    } finally {
      const rerunIntervalMs = rerunIntervalMsOf(sub.entry.subscribable);
      if (rerunIntervalMs > 0) {
        if (sub.rerunTimer !== undefined) {
          clearTimeout(sub.rerunTimer);
          sub.rerunTimer = undefined;
        }
        if (!sub.closed && !this.#closed) {
          sub.rerunTimer = setTimeout(() => {
            sub.rerunTimer = undefined;
            this.#scheduleSubRun(sub);
          }, rerunIntervalMs);
        }
      }
    }
  }

  async #runSub(sub: ActiveSub, isBackfill: boolean): Promise<void> {
    if (sub.closed || this.#closed) return;
    sub.running = true;
    sub.pending = false;

    const cfg = sub.entry.subscribable;
    const isDelta = cfg.mode === 'delta';
    const cursorField = cfg.cursorField ?? 'updatedAt';
    const maxBackfillRows = Math.max(1, cfg.maxBackfillRows ?? DEFAULT_MAX_BACKFILL_ROWS);
    const retentionWindowSeconds = Math.max(0, cfg.retentionWindowSeconds ?? 0);
    const maxTracked = Math.max(DEFAULT_MAX_TRACKED_VISIBLE_IDS, maxBackfillRows * 4);

    try {
      if (!isBackfill) {
        if (this.#recheckConnAuth) {
          await this.#recheckConnAuth(this.#baseCtx);
        }
        if (sub.entry.recheckAuth) {
          await sub.entry.recheckAuth(sub.ctx);
          // The credentials now name another caller: the subscription's
          // watches and stream slot were the first one's.
          if (sub.ctx.principal?.subject !== sub.subject) {
            throw new HttpProblem(401, "The subscription's caller changed", { code: 'unauthorized' });
          }
        }
        if (sub.closed || this.#closed) return;
      }

      let resumeFrom = isBackfill ? sub.currentCursor || undefined : undefined;
      if (isBackfill && isDelta && resumeFrom) {
        const expired =
          sub.entry.isCursorExpired !== undefined
            ? sub.entry.isCursorExpired(resumeFrom)
            : isDeltaCursorExpired(resumeFrom, retentionWindowSeconds, this.#now());
        if (expired) {
          if (!this.#sendFrame({ type: 'reset', subId: sub.subId, reason: 'cursor_expired' })) return;
          sub.visibleRows.clear();
          sub.currentCursor = '';
          resumeFrom = undefined;
        }
      }

      let raw: unknown;
      try {
        raw = await withCaller(sub.ctx.principal, () => sub.entry.run(sub.ctx, sub.params));
      } catch (err) {
        if (!isBackfill && err instanceof HttpProblem && err.status === 404 && sub.visibleRows.size > 0) {
          for (const prevId of [...sub.visibleRows.keys()]) {
            sub.visibleRows.delete(prevId);
            sub.seq += 1;
            const goneCursor = sub.currentCursor || `${this.#now()}|${sub.seq}`;
            this.#sendFrame({ type: 'gone', subId: sub.subId, cursor: goneCursor, id: prevId });
          }
          sub.lastRunAt = this.#now();
          return;
        }
        throw err;
      }

      if (sub.closed || this.#closed) return;

      const shaped = shapeOpResult(raw, sub.entry.spec);
      if (isDelta) {
        const items: DeltaItemRecord[] = extractDeltaItems(
          shaped,
          cursorField,
          isBackfill ? maxBackfillRows : undefined
        );
        const presentIds = new Set<string>();
        let watermark = sub.currentCursor;
        for (const item of items) {
          presentIds.add(item.id);
          if (item.cursor > watermark) watermark = item.cursor;
          const prevHash = sub.visibleRows.get(item.id);
          if (sub.visibleRows.size >= maxTracked && !sub.visibleRows.has(item.id)) {
            const oldest = sub.visibleRows.keys().next().value;
            if (oldest !== undefined) sub.visibleRows.delete(oldest);
          }
          sub.visibleRows.set(item.id, item.hash);
          if (isBackfill) {
            if (resumeFrom && compareDeltaCursors(item.cursor, resumeFrom) <= 0) continue;
            if (!this.#sendFrame({ type: 'item', subId: sub.subId, cursor: item.cursor, data: item.data })) return;
          } else if (prevHash === undefined || prevHash !== item.hash) {
            if (!this.#sendFrame({ type: 'item', subId: sub.subId, cursor: item.cursor, data: item.data })) return;
          }
        }
        if (!isBackfill) {
          for (const prevId of [...sub.visibleRows.keys()]) {
            if (!presentIds.has(prevId)) {
              sub.visibleRows.delete(prevId);
              sub.seq += 1;
              const goneCursor = watermark || `${this.#now()}|${sub.seq}`;
              if (!this.#sendFrame({ type: 'gone', subId: sub.subId, cursor: goneCursor, id: prevId })) return;
            }
          }
        }
        if (watermark) sub.currentCursor = watermark;
        if (isBackfill) {
          const eoseCursor = sub.currentCursor || `${this.#now()}|0`;
          sub.currentCursor = eoseCursor;
          if (!this.#sendFrame({ type: 'eose', subId: sub.subId, cursor: eoseCursor })) return;
        }
      } else {
        const payload = canonicalJson(shaped);
        const hash = hashResult(payload);
        if (hash !== sub.lastHash) {
          sub.lastHash = hash;
          sub.seq += 1;
          sub.currentCursor = `${sub.seq}:${hash}`;
          if (!this.#sendFrame({ type: 'snapshot', subId: sub.subId, cursor: sub.currentCursor, data: shaped })) {
            return;
          }
        }
        if (isBackfill) {
          if (!this.#sendFrame({ type: 'eose', subId: sub.subId, cursor: sub.currentCursor })) return;
        }
      }

      sub.lastRunAt = this.#now();
    } catch (error) {
      if (!sub.closed && !this.#closed) {
        const ev = await toSubscriptionErrorEvent(error, sub.ctx, this.#onError, this.#logger);
        if (ev.status === 401 || ev.status === 403) {
          // Auth expiry closes ALL subscriptions on the socket cleanly (#927).
          const code = authCloseCode(ev);
          this.closeAll(code, ev.status, ev.message);
          return;
        }
        this.#cleanupSub(sub.subId, ev.code, ev.status, ev.message);
      }
      return;
    } finally {
      sub.running = false;
    }

    if (isBackfill && !sub.closed && !this.#closed) {
      // Step 4: Drain notices buffered during backfill before moving to live (#927).
      sub.phase = 'draining';
      const hadBuffered = sub.bufferedNotices.length > 0 || sub.bufferOverflowed;
      sub.bufferedNotices.length = 0;
      sub.bufferOverflowed = false;
      sub.phase = 'live';
      if (hadBuffered || sub.pending) {
        sub.pending = false;
        await this.#executeSub(sub, false);
        return;
      }
    }

    if (sub.pending && !sub.closed && !this.#closed) {
      this.#scheduleSubRun(sub);
    }
  }

  #scheduleSubRun(sub: ActiveSub): void {
    if (sub.closed || this.#closed) return;
    if (sub.running) {
      sub.pending = true;
      return;
    }
    const minInterval = Math.max(0, sub.entry.subscribable.minIntervalMs);
    const elapsed = this.#now() - sub.lastRunAt;
    const remaining = minInterval - elapsed;
    if (minInterval === 0 || remaining <= 0) {
      if (sub.debounceTimer !== undefined) {
        clearTimeout(sub.debounceTimer);
        sub.debounceTimer = undefined;
      }
      void this.#executeSub(sub, false);
      return;
    }
    if (sub.debounceTimer === undefined) {
      sub.debounceTimer = setTimeout(() => {
        sub.debounceTimer = undefined;
        void this.#executeSub(sub, false);
      }, remaining);
    }
  }

  #closeSub(subId: string, code: string): void {
    this.#cleanupSub(subId, code);
  }

  #cleanupSub(subId: string, code: string, status?: number, message?: string): void {
    const sub = this.#subs.get(subId);
    if (!sub) return;
    this.#teardownSubResources(sub);
    this.#subs.delete(subId);
    this.#sendFrame(
      {
        type: 'closed',
        subId,
        code,
        ...(status !== undefined ? { status } : {}),
        ...(message !== undefined ? { message } : {}),
      },
      true
    );
  }

  #teardownSubResources(sub: ActiveSub): void {
    if (sub.closed) return;
    sub.closed = true;
    sub.phase = 'closed';
    if (sub.debounceTimer !== undefined) {
      clearTimeout(sub.debounceTimer);
      sub.debounceTimer = undefined;
    }
    if (sub.lifetimeTimer !== undefined) {
      clearTimeout(sub.lifetimeTimer);
      sub.lifetimeTimer = undefined;
    }
    if (sub.rerunTimer !== undefined) {
      clearTimeout(sub.rerunTimer);
      sub.rerunTimer = undefined;
    }
    sub.unsubscribeNotice?.();
    sub.unsubscribeNotice = undefined;
    sub.releaseSlot();
  }
}

/** One multiplexed socket a server answers (outputs.api.subscriptions.multiplexWebSocket, #927). */
export interface MultiplexRoute {
  /** The socket's path, outside /api. */
  readonly path: string;
  readonly hub: SubscriptionHub;
  readonly operations: MultiplexSessionOptions['operations'];
  readonly maxSubsPerConnection?: number;
  /**
   * What the socket holds that its client has not read yet, in frames and
   * in bytes, before each subscription ends with closed("slow_consumer")
   * (outputs.api.subscriptions.maxQueueFrames and maxQueueBytes).
   */
  readonly maxQueueFrames?: number;
  readonly maxQueueBytes?: number;
  /** Where a subscription's terminal internal_error is logged (#1124). */
  readonly logger?: Logger;
  /**
   * Resolves the socket's tenant from its upgrade request before the
   * upgrade, as the API's tenant middleware resolves a route's: the session
   * then checks each caller and runs each frame, recheck and re-run in it. A
   * Response it returns (an unknown tenant's uniform 404) answers the
   * upgrade instead. requestTenantResolver (http-runtime/hono) makes one
   * from TenantMiddlewareOptions.
   */
  readonly resolveTenant?: MultiplexTenantResolver | undefined;
}

/**
 * Resolves a multiplexed socket's tenant from its upgrade request: the
 * tenant, undefined for none, or the Response that refuses the upgrade.
 */
export type MultiplexTenantResolver = (request: Request) => Promise<TenantContext | Response | undefined>;

/** What a connection's server socket carries: its session, and the bind of the socket to it. */
export interface MultiplexSocketData {
  readonly session: MultiplexSubscriptionSession;
  readonly bind: (socket: MultiplexSocket) => void;
}

/** A server socket as Bun's websocket handlers receive it. */
export interface MultiplexServerSocket extends MultiplexSocket {
  readonly data: MultiplexSocketData;
}

/** What multiplexWebSockets uses of the server: Bun's upgrade and, when it has it, requestIP. */
export interface MultiplexUpgradeServer {
  upgrade(request: Request, options: { data: MultiplexSocketData }): boolean;
  requestIP?(request: Request): { readonly address: string } | null;
}

/**
 * A server's multiplexed sockets, as a Bun server mounts them (#927): upgrade
 * answers a request for a route's path that asks for a WebSocket, with a
 * session over the route's operations whose base context is the request's
 * (multiplexBaseContext), and websocket is the server's websocket handlers,
 * which bind each socket to its session, hand it each message, and end it
 * when the socket closes, which releases its subscriptions, their hub
 * registrations and their stream slots.
 */
export function multiplexWebSockets(routes: readonly MultiplexRoute[]): {
  /**
   * Undefined when the socket was upgraded, a Response when the upgrade was
   * refused (a 400 when it failed, or the route's resolveTenant's answer),
   * null when request is no socket's. A route with resolveTenant answers a
   * Promise, as Bun's fetch may.
   */
  upgrade(request: Request, server: MultiplexUpgradeServer): Response | undefined | null | Promise<Response | undefined>;
  readonly websocket: {
    open(ws: MultiplexServerSocket): void;
    message(ws: MultiplexServerSocket, message: string | Uint8Array): void;
    close(ws: MultiplexServerSocket): void;
  };
} {
  const decoder = new TextDecoder();
  const accept = (
    route: MultiplexRoute,
    request: Request,
    server: MultiplexUpgradeServer,
    tenant: TenantContext | undefined
  ): Response | undefined => {
    let bound: MultiplexSocket | undefined;
    const socket: MultiplexSocket = {
      send(data) {
        return bound ? bound.send(data) : false;
      },
      get bufferedAmount() {
        return bound?.bufferedAmount;
      },
      close(code, reason) {
        bound?.close(code, reason);
      },
    };
    // The socket's request carries its credentials; each subscription's
    // caller is checked from them by its route's authenticator (#696), in
    // the tenant the upgrade resolved.
    const session = new MultiplexSubscriptionSession({
      socket,
      hub: route.hub,
      operations: route.operations,
      ...(route.maxSubsPerConnection !== undefined ? { maxSubsPerConnection: route.maxSubsPerConnection } : {}),
      ...(route.maxQueueFrames !== undefined ? { maxQueueFrames: route.maxQueueFrames } : {}),
      ...(route.maxQueueBytes !== undefined ? { maxQueueBytes: route.maxQueueBytes } : {}),
      ...(route.logger !== undefined ? { logger: route.logger } : {}),
      ...(tenant !== undefined ? { tenant } : {}),
      baseContext: multiplexBaseContext(request, server.requestIP?.(request)?.address),
    });
    const data: MultiplexSocketData = {
      session,
      bind: ws => {
        bound = ws;
      },
    };
    if (server.upgrade(request, { data })) return undefined;
    session.handleSocketClose();
    return new Response('WebSocket upgrade failed', { status: 400 });
  };
  return {
    upgrade(request, server) {
      if (request.headers.get('upgrade')?.toLowerCase() !== 'websocket') return null;
      const route = routes.find(r => r.path === new URL(request.url).pathname);
      if (!route) return null;
      const resolveTenant = route.resolveTenant;
      if (!resolveTenant) return accept(route, request, server, undefined);
      // The tenant is resolved before the upgrade, so an unknown tenant is
      // refused as a route of the API would refuse it.
      return resolveTenant(request).then(resolved =>
        resolved instanceof Response ? resolved : accept(route, request, server, resolved)
      );
    },
    websocket: {
      open(ws) {
        ws.data.bind(ws);
      },
      message(ws, message) {
        void ws.data.session.handleMessage(typeof message === 'string' ? message : decoder.decode(message));
      },
      close(ws) {
        ws.data.session.handleSocketClose();
      },
    },
  };
}
