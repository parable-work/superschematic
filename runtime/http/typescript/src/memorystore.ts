/*
The memory store (D75): a Redis or Valkey server that the replicas of a
stack's servers, jobs and workers share, and whose loss costs a sample,
never a record. An API's Deps holds one MemoryStore per store its config
lists; the store's generated definitions (memorystoregen) build each name
from typed parts, so a caller never formats one.

This module is the provider-neutral half: the MemoryStore interface the
Deps field holds, its errors, the names, a disabled store and an
in-process store for tests and for a process alone, and the typed layer
the generated definitions drive (Channel, Signal, Key, MemberSet). It imports nothing
from node:, so a Workers bundle holds it; the Redis implementation is the
./redis entry, which only a server whose APIs list a store depends on.

Three rules hold for every implementation:
  - A disabled, closed or unreachable store refuses every call at once with
    MemoryStoreUnavailableError, and the caller takes the path it had
    before the store existed.
  - Every key expires: Increment sets a TTL on the write that creates the
    key, Claim is a set-if-absent with its TTL, and each member of a set
    expires its TTL after the add that wrote it.
  - A message is at most MAX_MESSAGE_BYTES encoded, refused before it is
    sent.

The store prepends its prefix to every name: `<store>` or, in a member of a
parameterized environment, `<store>@<member>`, then ':' and the name a Ref
holds.
*/

import {
  createMemoryStoreMetrics,
  OP_ADD,
  OP_CLAIM,
  OP_COUNT,
  OP_DELETE,
  OP_INCREMENT,
  OP_MEMBERS,
  OP_REMOVE,
  OUTCOME_OK,
  OUTCOME_TOO_LARGE,
  OUTCOME_UNAVAILABLE,
  type MemoryStoreKeyOp,
  type MemoryStoreMetrics,
  type MeterProvider,
} from './memorystore-metrics.js';
import { isTenantContext, type TenantContext } from './tenancy.js';

/** The most bytes one encoded message of a channel holds: 64 KiB. */
export const MAX_MESSAGE_BYTES = 64 * 1024;

/** The most bytes a segment holds: a store's name, a declaration's name and each part's value. */
export const MAX_SEGMENT_BYTES = 128;

/** The longest TTL a key may have: seven days, in milliseconds. */
export const MAX_TTL_MS = 7 * 24 * 60 * 60 * 1000;

/** The most members a set may declare. */
export const MAX_SET_MEMBERS = 1024;

/**
 * A channel or a key of a store: the name of its declaration, which a
 * metric or a log line may carry, and its name without the store's prefix
 * (`stock-changed:3f2a…`), which none does.
 */
export interface Ref {
  readonly declaration: string;
  readonly name: string;
}

/** A handler of a channel's raw messages. A rejection or a throw is logged by the store and the message dropped. */
export type MessageHandler = (data: Uint8Array) => void | Promise<void>;

/** A subscription to a channel, which unsubscribe ends. */
export interface Subscription {
  /** Stops delivering the channel's messages to this subscription's handler. Resolves once more than once too. */
  unsubscribe(): Promise<void>;
}

/**
 * A memory store, as an API's Deps holds it (D75). Use it through the
 * store's generated definitions, which build each Ref from typed parts:
 * `shopCache.stockChanged.for(productId).publish(deps.shopCache, signal)`.
 */
export interface MemoryStore {
  /** The prefix of every name the store holds: `<store>` or `<store>@<member>`. */
  readonly name: string;

  /** Whether the store is connected. False for a disabled or closed store. */
  available(): boolean;

  /** Publishes data on the channel ref. Throws MemoryStoreUnavailableError while unavailable, and RangeError past MAX_MESSAGE_BYTES. */
  publish(ref: Ref, data: Uint8Array): Promise<void>;

  /**
   * Delivers each message of the channel ref to handler until the
   * subscription ends. Throws MemoryStoreUnavailableError for a disabled or
   * closed store. While a store that is open is down, the subscription holds
   * and the store subscribes again once it reconnects; messages published
   * while it was down are lost.
   */
  subscribe(ref: Ref, handler: MessageHandler): Promise<Subscription>;

  /** Adds one to the counter ref and returns the new count; the write that creates the key sets its TTL of ttlMs. */
  increment(ref: Ref, ttlMs: number): Promise<number>;

  /** The counter ref's count, 0 when it is absent. */
  count(ref: Ref): Promise<number>;

  /** Sets the claim ref for ttlMs unless it is set: true when this call took it. */
  claim(ref: Ref, ttlMs: number): Promise<boolean>;

  /** Deletes the key ref: a claim given back, a counter reset, or a set with every member dropped. */
  delete(ref: Ref): Promise<void>;

  /**
   * Adds member to the set ref for ttlMs, or renews it when the set holds
   * it. The add first drops every member whose expiry has passed, and a
   * set it leaves with more than maxMembers drops the member that expires
   * soonest, of those the lowest in byte order. A member's expiry is read
   * by the caller's clock. Throws MemoryStoreNameError for a member that is
   * no segment.
   */
  add(ref: Ref, member: string, ttlMs: number, maxMembers: number): Promise<void>;

  /** Takes member out of the set ref. Removing an absent member is no error. */
  remove(ref: Ref, member: string): Promise<void>;

  /**
   * The live members of the set ref, those whose expiry is after now, in
   * the byte order of their UTF-8: at most maxMembers, the ones that expire
   * last when the set holds more.
   */
  members(ref: Ref, maxMembers: number): Promise<string[]>;

  /** Closes the store; every call after it throws MemoryStoreUnavailableError. Safe to call more than once. */
  close(): Promise<void>;
}

/**
 * The store cannot take the call: it is disabled, closed or not connected,
 * or the call failed on its connection. The caller takes its fallback
 * path.
 */
export class MemoryStoreUnavailableError extends Error {
  /** The store's name, its prefix. */
  readonly store: string;

  constructor(store: string, reason = 'unavailable', options?: { cause?: unknown }) {
    super(`memory store ${store} is ${reason}`, options);
    this.name = 'MemoryStoreUnavailableError';
    this.store = store;
  }
}

/** A name, or a part of one, that is no segment: refused, never escaped. */
export class MemoryStoreNameError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'MemoryStoreNameError';
  }
}

/** The bytes no segment holds, besides the control bytes. */
const REFUSED = new Set([...':*?[]@\\'].map(c => c.charCodeAt(0)));

const encoder = new TextEncoder();

/**
 * Why s is no segment, or undefined when it is one: 1 to 128 bytes of
 * UTF-8, none a control byte (below 0x20, or 0x7f) or one of
 * `: * ? [ ] @ \`.
 */
export function segmentProblem(s: string): string | undefined {
  if (typeof s !== 'string') return `a segment is a string, not ${typeof s}`;
  const bytes = encoder.encode(s);
  if (bytes.length === 0) return `a segment is empty; it holds 1 to ${MAX_SEGMENT_BYTES} bytes`;
  if (bytes.length > MAX_SEGMENT_BYTES) return `a segment is ${bytes.length} bytes; it holds at most ${MAX_SEGMENT_BYTES}`;
  for (let i = 0; i < bytes.length; i++) {
    const b = bytes[i]!;
    if (b < 0x20 || b === 0x7f) return `a segment holds the control byte 0x${b.toString(16).padStart(2, '0')} at ${i}`;
    if (REFUSED.has(b)) return `a segment holds ${JSON.stringify(String.fromCharCode(b))} at ${i}; a segment has no ':', '*', '?', '[', ']', '@' or '\\'`;
  }
  return undefined;
}

/**
 * The name of declaration with parts, each already its wire string: the
 * declaration, then ':' and each part. Throws MemoryStoreNameError for a
 * declaration or a part that is no segment.
 */
export function memoryStoreName(declaration: string, ...parts: readonly string[]): string {
  const problem = segmentProblem(declaration);
  if (problem) throw new MemoryStoreNameError(`declaration ${JSON.stringify(declaration)}: ${problem}`);
  parts.forEach((part, i) => {
    const p = segmentProblem(part);
    if (p) throw new MemoryStoreNameError(`${declaration} part ${i}: ${p}`);
  });
  return parts.length === 0 ? declaration : `${declaration}:${parts.join(':')}`;
}

/** Formats a store's full key or channel name for ref, placing tenant-prefixed refs as `<store>@<tenant>:<name>`. */
export function formatMemoryStoreKey(storeName: string, ref: Ref): string {
  if (ref.name.startsWith('@')) {
    return `${storeName}${ref.name}`;
  }
  return `${storeName}:${ref.name}`;
}

/**
 * Returns a tenant-isolated MemoryStore view over store (#923).
 * Validates tenant as a genuine TenantContext and valid segment, and namespaces
 * every key and pub/sub channel as `{store}@{tenant}:<ref.name>` on all
 * built-in stores (and disjoint `@<tenant>:<ref.name>` refs on custom stores).
 * Closing the returned view closes only the view, never the shared backing store.
 */
export function tenantMemoryStore(store: MemoryStore, tenant: TenantContext): MemoryStore {
  if (!isTenantContext(tenant)) {
    throw new TypeError('tenantMemoryStore requires a valid TenantContext');
  }
  const problem = segmentProblem(tenant.tenantId);
  if (problem !== undefined) {
    throw new MemoryStoreNameError(`tenant ${JSON.stringify(tenant.tenantId)}: ${problem}`);
  }
  const name = `${store.name}@${tenant.tenantId}`;
  const scope = (ref: Ref): Ref => ({
    declaration: ref.declaration,
    name: `@${tenant.tenantId}:${ref.name}`,
  });
  let closed = false;
  const ensureOpen = (): void => {
    if (closed) throw new MemoryStoreUnavailableError(name, 'closed');
  };
  const view: MemoryStore & { recordDecodeFailure?: (declaration: string) => void } = {
    name,
    available: () => !closed && store.available(),
    publish: async (ref, data) => {
      ensureOpen();
      return store.publish(scope(ref), data);
    },
    subscribe: async (ref, handler) => {
      ensureOpen();
      return store.subscribe(scope(ref), handler);
    },
    increment: async (ref, ttlMs) => {
      ensureOpen();
      return store.increment(scope(ref), ttlMs);
    },
    count: async ref => {
      ensureOpen();
      return store.count(scope(ref));
    },
    claim: async (ref, ttlMs) => {
      ensureOpen();
      return store.claim(scope(ref), ttlMs);
    },
    delete: async ref => {
      ensureOpen();
      return store.delete(scope(ref));
    },
    add: async (ref, member, ttlMs, maxMembers) => {
      ensureOpen();
      return store.add(scope(ref), member, ttlMs, maxMembers);
    },
    remove: async (ref, member) => {
      ensureOpen();
      return store.remove(scope(ref), member);
    },
    members: async (ref, maxMembers) => {
      ensureOpen();
      return store.members(scope(ref), maxMembers);
    },
    close: async () => {
      closed = true;
    },
  };
  const inner = store as { recordDecodeFailure?: (declaration: string) => void };
  if (typeof inner.recordDecodeFailure === 'function') {
    view.recordDecodeFailure = declaration => inner.recordDecodeFailure!(declaration);
  }
  return view;
}
/** The prefix of a store's names: store, or `store@member`. Throws MemoryStoreNameError for one that is no segment. */
export function memoryStorePrefix(store: string, member?: string): string {
  const problem = segmentProblem(store);
  if (problem) throw new MemoryStoreNameError(`store ${JSON.stringify(store)}: ${problem}`);
  if (member === undefined || member === '') return store;
  const p = segmentProblem(member);
  if (p) throw new MemoryStoreNameError(`member ${JSON.stringify(member)}: ${p}`);
  return `${store}@${member}`;
}

/**
 * The wire string of an integer part: base 10. Throws MemoryStoreNameError
 * for a number that is no safe integer.
 */
export function integerPart(value: number | bigint): string {
  if (typeof value === 'bigint') return value.toString(10);
  if (!Number.isSafeInteger(value)) throw new MemoryStoreNameError(`an integer part is ${value}, which is no safe integer`);
  return String(value);
}

/** Throws RangeError for a TTL that is no whole number of milliseconds from 1 to MAX_TTL_MS. */
export function checkTtl(ttlMs: number, maxMs = MAX_TTL_MS): void {
  if (!Number.isInteger(ttlMs) || ttlMs < 1 || ttlMs > maxMs) {
    throw new RangeError(`a TTL of ${ttlMs} ms is not a whole number of milliseconds from 1 to ${maxMs}`);
  }
}

/** Throws RangeError for a set's maxMembers that is no whole number from 1 to MAX_SET_MEMBERS. */
export function checkMaxMembers(maxMembers: number): void {
  if (!Number.isInteger(maxMembers) || maxMembers < 1 || maxMembers > MAX_SET_MEMBERS) {
    throw new RangeError(`a set of ${maxMembers} members is refused; a set holds a whole number of members from 1 to ${MAX_SET_MEMBERS}`);
  }
}

/**
 * Throws MemoryStoreNameError for a set's member that is no segment. The
 * message names the declaration, never the member.
 */
export function checkMember(declaration: string, member: string): void {
  const problem = segmentProblem(member);
  if (problem) throw new MemoryStoreNameError(`${declaration} member: ${problem}`);
}

/**
 * Orders two strings by the bytes of their UTF-8, which is their order by
 * code point: the order a set's members are answered in, in every runtime.
 * JavaScript's own order, by UTF-16 unit, puts a character past U+FFFF
 * before U+E000 to U+FFFF.
 */
export function compareUtf8(a: string, b: string): number {
  const n = Math.min(a.length, b.length);
  for (let i = 0; i < n; i++) {
    let x = a.charCodeAt(i);
    let y = b.charCodeAt(i);
    if (x === y) continue;
    // A surrogate stands for a code point past every other unit.
    if (x >= 0xd800 && x <= 0xdfff) x += 0x10000;
    if (y >= 0xd800 && y <= 0xdfff) y += 0x10000;
    return x < y ? -1 : 1;
  }
  return a.length - b.length;
}

/** Throws RangeError for a message past MAX_MESSAGE_BYTES. */
export function checkMessage(data: Uint8Array): void {
  if (data.byteLength > MAX_MESSAGE_BYTES) {
    throw new RangeError(`a message of ${data.byteLength} bytes is refused; a memory store message holds at most ${MAX_MESSAGE_BYTES}`);
  }
}

/** A disabled store: available is false, and every call throws MemoryStoreUnavailableError. */
export function disabledMemoryStore(name: string): MemoryStore {
  const refuse = (): Promise<never> => Promise.reject(new MemoryStoreUnavailableError(name, 'disabled'));
  return {
    name,
    available: () => false,
    publish: refuse,
    subscribe: refuse,
    increment: refuse,
    count: refuse,
    claim: refuse,
    delete: refuse,
    add: refuse,
    remove: refuse,
    members: refuse,
    close: () => Promise.resolve(),
  };
}

/** What an InProcessMemoryStore is built with. */
export interface InProcessMemoryStoreOptions {
  /** The clock in milliseconds, which a test sets to expire keys; Date.now by default. */
  readonly now?: () => number;
  /** Called with a handler's failure, which drops the message. */
  readonly onHandlerError?: (error: unknown, ref: Ref) => void;
  /** Records the store's metrics in place of the default meter provider. */
  readonly meterProvider?: MeterProvider;
}

/** A store that counts its typed channels' decode failures, mirroring Go's decodeFailureRecorder. */
interface DecodeFailureRecorder {
  recordDecodeFailure?(declaration: string): void;
}

interface Entry {
  value: number;
  expiresAt: number;
}

/**
 * The member of a set that goes first when the set is over its maxMembers:
 * the one with the lowest expiry, of those the lowest in byte order.
 */
function soonest(set: ReadonlyMap<string, number>): string {
  let pick: string | undefined;
  let expiry = Infinity;
  for (const [member, at] of set) {
    if (pick === undefined || at < expiry || (at === expiry && compareUtf8(member, pick) < 0)) {
      pick = member;
      expiry = at;
    }
  }
  return pick!;
}

/**
 * A memory store in process memory, with the store's semantics: keys
 * expire against the clock (options.now), and a message published reaches
 * every subscription of the channel in this process, after publish
 * resolves. setAvailable(false) stands for an outage: every call throws
 * MemoryStoreUnavailableError until setAvailable(true), and a subscription
 * holds through it.
 */
export class InProcessMemoryStore implements MemoryStore {
  readonly name: string;
  private readonly now: () => number;
  private readonly onHandlerError: (error: unknown, ref: Ref) => void;
  private readonly metrics: MemoryStoreMetrics;
  private readonly keys = new Map<string, Entry>();
  /** Each set's members with their expiry in the clock's milliseconds, by full name. */
  private readonly sets = new Map<string, Map<string, number>>();
  private readonly channels = new Map<string, Set<{ ref: Ref; handler: MessageHandler }>>();
  private up = true;
  private closed = false;

  constructor(name: string, options: InProcessMemoryStoreOptions = {}) {
    this.name = name;
    this.now = options.now ?? Date.now;
    this.onHandlerError = options.onHandlerError ?? (() => undefined);
    this.metrics = createMemoryStoreMetrics(options.meterProvider, this.name, () => this.available());
  }

  available(): boolean {
    return this.up && !this.closed;
  }

  /** Stands for the store going down (false) or coming back (true). */
  setAvailable(up: boolean): void {
    this.up = up;
  }

  /** Counts a received message of declaration that a typed channel could not decode. @internal */
  recordDecodeFailure(declaration: string): void {
    this.metrics.decodeFailure(declaration);
  }

  async publish(ref: Ref, data: Uint8Array): Promise<void> {
    if (!this.available()) {
      this.metrics.publish(ref.declaration, OUTCOME_UNAVAILABLE);
      this.check();
    }
    try {
      checkMessage(data);
    } catch (error) {
      this.metrics.publish(ref.declaration, OUTCOME_TOO_LARGE);
      throw error;
    }
    this.metrics.publish(ref.declaration, OUTCOME_OK);
    const subs = this.channels.get(this.full(ref));
    if (!subs || subs.size === 0) return;
    const copy = data.slice();
    const snapshot = [...subs];
    queueMicrotask(() => {
      if (!this.available()) return;
      let delivered = false;
      for (const sub of snapshot) {
        if (!subs.has(sub)) continue;
        delivered = true;
        try {
          Promise.resolve(sub.handler(copy.slice())).catch(error => this.onHandlerError(error, sub.ref));
        } catch (error) {
          this.onHandlerError(error, sub.ref);
        }
      }
      if (delivered) this.metrics.receive(ref.declaration);
    });
  }

  async subscribe(ref: Ref, handler: MessageHandler): Promise<Subscription> {
    if (this.closed) throw new MemoryStoreUnavailableError(this.name, 'closed');
    const name = this.full(ref);
    let subs = this.channels.get(name);
    if (!subs) {
      subs = new Set();
      this.channels.set(name, subs);
    }
    const sub = { ref, handler };
    subs.add(sub);
    return {
      unsubscribe: async () => {
        subs.delete(sub);
        if (subs.size === 0 && this.channels.get(name) === subs) this.channels.delete(name);
      },
    };
  }

  async increment(ref: Ref, ttlMs: number): Promise<number> {
    checkTtl(ttlMs);
    this.checkKey(ref.declaration, OP_INCREMENT);
    const name = this.full(ref);
    const entry = this.live(name);
    if (entry) {
      entry.value += 1;
      this.metrics.key(ref.declaration, OP_INCREMENT, OUTCOME_OK);
      return entry.value;
    }
    this.keys.set(name, { value: 1, expiresAt: this.now() + ttlMs });
    this.metrics.key(ref.declaration, OP_INCREMENT, OUTCOME_OK);
    return 1;
  }

  async count(ref: Ref): Promise<number> {
    this.checkKey(ref.declaration, OP_COUNT);
    const value = this.live(this.full(ref))?.value ?? 0;
    this.metrics.key(ref.declaration, OP_COUNT, OUTCOME_OK);
    return value;
  }

  async claim(ref: Ref, ttlMs: number): Promise<boolean> {
    checkTtl(ttlMs);
    this.checkKey(ref.declaration, OP_CLAIM);
    const name = this.full(ref);
    if (this.live(name)) {
      this.metrics.key(ref.declaration, OP_CLAIM, OUTCOME_OK);
      return false;
    }
    this.keys.set(name, { value: 1, expiresAt: this.now() + ttlMs });
    this.metrics.key(ref.declaration, OP_CLAIM, OUTCOME_OK);
    return true;
  }

  async delete(ref: Ref): Promise<void> {
    this.checkKey(ref.declaration, OP_DELETE);
    const name = this.full(ref);
    this.keys.delete(name);
    this.sets.delete(name);
    this.metrics.key(ref.declaration, OP_DELETE, OUTCOME_OK);
  }

  async add(ref: Ref, member: string, ttlMs: number, maxMembers: number): Promise<void> {
    checkMember(ref.declaration, member);
    checkTtl(ttlMs);
    checkMaxMembers(maxMembers);
    this.checkKey(ref.declaration, OP_ADD);
    const name = this.full(ref);
    const now = this.now();
    let set = this.sets.get(name);
    if (!set) {
      set = new Map();
      this.sets.set(name, set);
    }
    for (const [other, expiresAt] of set) {
      if (expiresAt <= now) set.delete(other);
    }
    set.set(member, now + ttlMs);
    while (set.size > maxMembers) set.delete(soonest(set));
    this.metrics.key(ref.declaration, OP_ADD, OUTCOME_OK);
  }

  async remove(ref: Ref, member: string): Promise<void> {
    checkMember(ref.declaration, member);
    this.checkKey(ref.declaration, OP_REMOVE);
    const name = this.full(ref);
    const set = this.sets.get(name);
    if (set?.delete(member) && set.size === 0) this.sets.delete(name);
    this.metrics.key(ref.declaration, OP_REMOVE, OUTCOME_OK);
  }

  async members(ref: Ref, maxMembers: number): Promise<string[]> {
    checkMaxMembers(maxMembers);
    this.checkKey(ref.declaration, OP_MEMBERS);
    const name = this.full(ref);
    const now = this.now();
    const set = this.sets.get(name);
    let live: [string, number][] = [];
    if (set) {
      for (const [member, expiresAt] of set) {
        if (expiresAt <= now) set.delete(member);
      }
      if (set.size === 0) this.sets.delete(name);
      live = [...set];
    }
    if (live.length > maxMembers) {
      // The ones that expire last, as a full set's add keeps them.
      live.sort((a, b) => b[1] - a[1] || compareUtf8(b[0], a[0]));
      live.length = maxMembers;
    }
    this.metrics.key(ref.declaration, OP_MEMBERS, OUTCOME_OK);
    return live.map(([member]) => member).sort(compareUtf8);
  }

  async close(): Promise<void> {
    this.closed = true;
    this.channels.clear();
    this.keys.clear();
    this.sets.clear();
    this.metrics.close();
  }

  /** The milliseconds the key ref has left, or undefined when it is absent: what PTTL answers, for tests. */
  ttlOf(ref: Ref): number | undefined {
    const entry = this.live(this.full(ref));
    return entry ? entry.expiresAt - this.now() : undefined;
  }

  private full(ref: Ref): string {
    return formatMemoryStoreKey(this.name, ref);
  }

  private live(name: string): Entry | undefined {
    const entry = this.keys.get(name);
    if (entry && entry.expiresAt <= this.now()) {
      this.keys.delete(name);
      return undefined;
    }
    return entry;
  }

  private checkKey(declaration: string, op: MemoryStoreKeyOp): void {
    if (!this.available()) {
      this.metrics.key(declaration, op, OUTCOME_UNAVAILABLE);
      this.check();
    }
  }

  private check(): void {
    if (this.closed) throw new MemoryStoreUnavailableError(this.name, 'closed');
    if (!this.up) throw new MemoryStoreUnavailableError(this.name, 'not connected');
  }
}

/**
 * The message of a signal channel, whose name is the whole message: it
 * encodes as `{}`, and any message decodes to it.
 */
export type Signal = Readonly<Record<string, never>>;

/** The one Signal value. */
export const signal: Signal = Object.freeze({});

/** How a channel's messages encode and decode. decode throws for a message that is not one. */
export interface MessageCodec<T> {
  encode(message: T): Uint8Array;
  decode(data: Uint8Array): T;
}

/** What Channel.subscribe takes beside the handler. */
export interface ChannelSubscribeOptions {
  /** Called for a message that does not decode, which is dropped and counted (Channel.decodeFailures). */
  readonly onDecodeFailure?: (error: unknown) => void;
}

const decoder = new TextDecoder('utf-8', { fatal: true });

/** The codec of a signal channel. */
export const signalCodec: MessageCodec<Signal> = {
  encode: () => encoder.encode('{}'),
  decode: () => signal,
};

/**
 * The codec of a JSON channel: a message is the UTF-8 JSON of the payload,
 * and parse turns the parsed JSON into T, throwing for a value that is not
 * one.
 */
export function jsonCodec<T>(parse: (value: unknown) => T): MessageCodec<T> {
  return {
    encode: message => encoder.encode(JSON.stringify(message)),
    decode: data => parse(JSON.parse(decoder.decode(data)) as unknown),
  };
}

/**
 * One channel of a store, with its message type: what a generated
 * definition's `for` returns. A message that does not decode is dropped and
 * counted, never delivered.
 */
export class Channel<T> {
  /** The messages this channel's subscriptions dropped since it was built: each did not decode. */
  decodeFailures = 0;

  constructor(
    readonly ref: Ref,
    private readonly codec: MessageCodec<T>
  ) {}

  /** Publishes message. Throws MemoryStoreUnavailableError while the store is unavailable, RangeError past MAX_MESSAGE_BYTES. */
  publish(store: MemoryStore, message: T): Promise<void> {
    if (!store.available()) return store.publish(this.ref, new Uint8Array());
    return store.publish(this.ref, this.codec.encode(message));
  }

  /** Delivers each message that decodes to handler until the subscription ends. */
  subscribe(store: MemoryStore, handler: (message: T) => void | Promise<void>, options: ChannelSubscribeOptions = {}): Promise<Subscription> {
    const declaration = this.ref.declaration;
    return store.subscribe(this.ref, data => {
      let message: T;
      try {
        message = this.codec.decode(data);
      } catch (error) {
        this.decodeFailures++;
        (store as DecodeFailureRecorder).recordDecodeFailure?.(declaration);
        options.onDecodeFailure?.(error);
        return;
      }
      return handler(message);
    });
  }
}

/** A channel whose messages are signals. */
export function signalChannel(ref: Ref): Channel<Signal> {
  return new Channel(ref, signalCodec);
}

/**
 * One key of a store, with its TTL: what a generated definition's `for` or
 * `forTTL` returns. A counter counts (increment, count) and a claim lets one
 * caller do a piece of work once (claim, delete).
 */
export class Key {
  constructor(
    readonly ref: Ref,
    /** The key's TTL in milliseconds, from the write that creates it. */
    readonly ttlMs: number
  ) {
    checkTtl(ttlMs);
  }

  /** Adds one and returns the new count. */
  increment(store: MemoryStore): Promise<number> {
    return store.increment(this.ref, this.ttlMs);
  }

  /** The count, 0 when the key is absent. */
  count(store: MemoryStore): Promise<number> {
    return store.count(this.ref);
  }

  /** Takes the claim for the TTL: true when this call took it. */
  claim(store: MemoryStore): Promise<boolean> {
    return store.claim(this.ref, this.ttlMs);
  }

  /** Deletes the key: gives a claim back, or resets a counter. */
  delete(store: MemoryStore): Promise<void> {
    return store.delete(this.ref);
  }
}

/**
 * One set of a store, with each member's TTL and the most members it
 * holds: what a generated definition's `for` returns for a key whose use is
 * set. It is for presence, such as who has a page open: a caller adds its
 * member on a heartbeat shorter than the TTL, removes it when it leaves,
 * and a member whose caller stops expires on its own. The set holds no
 * fact, and a member the store loses is added again by its next heartbeat.
 *
 * A member is one segment: 1 to 128 bytes of UTF-8 with none of
 * `: * ? [ ] @` or a backslash and no control byte, refused, never escaped. A member's expiry is read by
 * the clock of the caller that adds or reads it, so replicas' clocks agree
 * to well within the TTL.
 */
export class MemberSet {
  constructor(
    readonly ref: Ref,
    /** Each member's TTL in milliseconds, from the add that wrote it. */
    readonly ttlMs: number,
    /** The most members the set holds. */
    readonly maxMembers: number
  ) {
    checkTtl(ttlMs);
    checkMaxMembers(maxMembers);
  }

  /**
   * Adds member for the TTL, or renews it. Adding a new member to a full
   * set drops the member that expires soonest, of those the lowest in byte
   * order. Throws MemoryStoreNameError for a member that is no segment.
   */
  async add(store: MemoryStore, member: string): Promise<void> {
    checkMember(this.ref.declaration, member);
    return store.add(this.ref, member, this.ttlMs, this.maxMembers);
  }

  /** Takes member out; an absent one is no error. Throws MemoryStoreNameError for a member that is no segment. */
  async remove(store: MemoryStore, member: string): Promise<void> {
    checkMember(this.ref.declaration, member);
    return store.remove(this.ref, member);
  }

  /** The live members, in the byte order of their UTF-8: at most maxMembers. */
  members(store: MemoryStore): Promise<string[]> {
    return store.members(this.ref, this.maxMembers);
  }

  /** Deletes the set, every member with it. */
  delete(store: MemoryStore): Promise<void> {
    return store.delete(this.ref);
  }
}
