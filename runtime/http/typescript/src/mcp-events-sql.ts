import type { SqlDatabase, SqlValue } from './d1.js';
import { parseWebFieldKeys, type FieldKeys, type FieldKeyringLike } from './fieldcrypt-web.js';
import {
  DEFAULT_MCP_EVENT_WEBHOOK_MAX_TTL_SECONDS,
  McpEventError,
  validateWebhookCallbackUrl,
  type McpEventAuthorizer,
  type McpEventCaller,
  type McpEventDefinition,
  type McpEventDeliveryMode,
  type McpEventOccurrence,
  type McpEventPollRequest,
  type McpEventPollResult,
  type McpEventSet,
  type McpEventStreamRequest,
  type McpEventSubscribeRequest,
  type McpEventSubscribeResult,
  type McpEventUnsubscribeResult,
} from './mcp-events.js';
import {
  jsonOf,
  jsonText,
  mcpSqlOf,
  millisOf,
  newUuid,
  numberOf,
  quote,
  timestampOf,
  uuidOfWireId,
  uuidText,
  wireId,
  type McpPgPool,
  type McpSql,
  type McpSqlStep,
} from './mcp-sql.js';
import { SUBSCRIPTION_NOTIFY_CHANNEL, type SubscriptionHub } from './subscribe.js';

/*
The durable MCP event set (SEP-3415, #1106): McpEventSet over the tables a
DB schema's @mcpEvents("log") and @mcpEvents("subscriptions") classes
expand to, on Postgres or SQLite. It answers each call as
MemoryMcpEventStore does (runtime/http/testdata/mcp_events_parity.json):
events/list keeps to the events the caller may see, events/poll reads the
log past a cursor, the seq of the last event it read, and marks the page
truncated when the cursor is older than the oldest event the log still
holds, events/stream reads the same and then waits, and events/subscribe
keeps a webhook subscription, its secret sealed as the repositories seal
an Encrypted field (D85), for its caller alone.

publish appends an occurrence with the next seq. On Postgres it takes a
transaction lock on the log first, so seqs commit in order and a reader
never sees seq n+1 before n, and announces the seq on the channel the
@subscribable routes listen on (superschematic_changes, a notice of the
log's table and the seq as its key), so a stream on every replica wakes.
On SQLite the one writer orders the seqs, and the file's commits wake the
streams of the process through the hub (attachSqliteSubscriptions). A
stream also wakes on the publishes of its own store, and looks again
every wakeIntervalMs, in case a notice was lost. A publish deletes the
event's occurrences past their retention and those past maxRetainedEvents,
never the newest, so seqs never start again.

An occurrence's subject, a row of a table as subjectTable and subjectKey,
is checked against each reader with authorizeSubject; without one every
reader whom authorizeEvent admits to the event sees it. Its eventId on the
wire is evt_ and the row's eventId's 32 hex digits, and a subscription's id
sub_ and its row key's.
*/

/** The SQL names of the @mcpEvents("log") table and its columns, unquoted. */
export interface McpEventLogTable {
  readonly table: string;
  readonly columns: {
    readonly id: string;
    readonly seq: string;
    readonly eventId: string;
    readonly name: string;
    readonly subjectTable: string;
    readonly subjectKey: string;
    readonly payloadJson: string;
    readonly createdAt: string;
  };
}

/** The names of the @mcpEvents("subscriptions") table: its type, for its secret's envelope, its SQL names, unquoted. */
export interface McpEventSubscriptionTable {
  /** The class, which the secret's envelope is bound to, as the repositories bind it. */
  readonly type: string;
  readonly table: string;
  readonly columns: {
    readonly id: string;
    readonly callerSubject: string;
    readonly eventName: string;
    readonly filterJson: string;
    readonly callbackUrl: string;
    readonly secret: string;
    readonly expiresAt: string;
    readonly lastSeq: string;
    readonly createdAt: string;
    readonly updatedAt: string;
  };
}

/** The names the build gives the expanded log by default: McpEventLog's. */
export const DEFAULT_MCP_EVENT_LOG_TABLE: McpEventLogTable = {
  table: 'mcp_event_log',
  columns: {
    id: 'id',
    seq: 'seq',
    eventId: 'event_id',
    name: 'name',
    subjectTable: 'subject_table',
    subjectKey: 'subject_key',
    payloadJson: 'payload_json',
    createdAt: 'created_at',
  },
};

/** The names the build gives the expanded subscriptions by default: McpEventSubscription's. */
export const DEFAULT_MCP_EVENT_SUBSCRIPTION_TABLE: McpEventSubscriptionTable = {
  type: 'McpEventSubscription',
  table: 'mcp_event_subscription',
  columns: {
    id: 'id',
    callerSubject: 'caller_subject',
    eventName: 'event_name',
    filterJson: 'filter_json',
    callbackUrl: 'callback_url',
    secret: 'secret',
    expiresAt: 'expires_at',
    lastSeq: 'last_seq',
    createdAt: 'created_at',
    updatedAt: 'updated_at',
  },
};

/** The default retention of an event's occurrences (24h), ir.DefaultMCPEventRetentionSeconds. */
export const DEFAULT_MCP_EVENT_RETENTION_SECONDS = 86400;

/** How often a stream looks at the log with no wake: a lost notice is late by this at most. */
export const DEFAULT_MCP_EVENT_WAKE_INTERVAL_MS = 30_000;

/** The subject of an occurrence: the row it is about, which authorizeSubject checks each reader against. */
export interface McpEventSubject {
  readonly name: string;
  readonly subjectTable: string;
  readonly subjectKey: string;
}

/** What publish takes beside the event's name and data. */
export interface McpEventPublishOptions {
  /** The occurrence's id, evt_ and 32 hex digits or a UUID; a new one by default. */
  readonly eventId?: string;
  /** When it occurred, RFC 3339; now by default. */
  readonly timestamp?: string;
  /** The table of the row it is about; empty by default. */
  readonly subjectTable?: string;
  /** The key of that row, as text; empty by default. */
  readonly subjectKey?: string;
}

/** A value per event name, or one for every event. */
export type PerMcpEvent<T> = T | Readonly<Record<string, T>>;

export interface SqlMcpEventStoreOptions {
  readonly definitions: readonly McpEventDefinition[];
  /** The log's names; McpEventLog's by default. */
  readonly log?: McpEventLogTable;
  /** The subscriptions' names; McpEventSubscription's by default, and null for a database without the table, where events/subscribe refuses and events/unsubscribe finds none. */
  readonly subscriptionTable?: McpEventSubscriptionTable | null;
  /** The keys a subscription's secret is sealed with (outputs.sql.encryption, D85); events/subscribe is refused without them. */
  readonly fieldKeys?: FieldKeys;
  /** How long an event's occurrences are kept, in seconds; DEFAULT_MCP_EVENT_RETENTION_SECONDS by default. */
  readonly retentionSeconds?: PerMcpEvent<number>;
  /** The most occurrences the log keeps, of every event together; no bound by default. */
  readonly maxRetainedEvents?: number;
  /** The longest a webhook subscription lasts, in seconds; DEFAULT_MCP_EVENT_WEBHOOK_MAX_TTL_SECONDS by default. */
  readonly webhookMaxTtlSeconds?: PerMcpEvent<number>;
  /** Lets an http://localhost callback through, for a test. */
  readonly allowInsecureLocalhost?: boolean;
  readonly now?: () => number;
  /** Whether caller, with its principal, may see an event at all (mcpEventAuthorizer); every event by default. */
  readonly authorizeEvent?: McpEventAuthorizer;
  /** Whether caller may see an occurrence about subject; every one by default. */
  readonly authorizeSubject?: (caller: string, subject: McpEventSubject) => boolean | Promise<boolean>;
  /** Whether an occurrence's data matches a reader's arguments; each argument equal to the data's member by default. */
  readonly matchFilter?: (args: Readonly<Record<string, unknown>>, data: unknown) => boolean;
  /** The hub the database's change notices come through (Postgres LISTEN, SQLite commits), which wakes streams. */
  readonly subscriptions?: SubscriptionHub;
  /** How often a stream looks at the log with no wake; DEFAULT_MCP_EVENT_WAKE_INTERVAL_MS by default. */
  readonly wakeIntervalMs?: number;
  /** The most rows a read takes at once. */
  readonly pageSize?: number;
}

interface LogRow {
  readonly seq: number;
  readonly eventId: string;
  readonly name: string;
  readonly subjectTable: string;
  readonly subjectKey: string;
  readonly data: unknown;
  readonly createdAtMs: number;
}

const INVALID_PARAMS = -32602;
const INTERNAL_ERROR = -32603;
const EVENT_PREFIX = 'evt_';
const SUBSCRIPTION_PREFIX = 'sub_';

/** McpEventSet over db, a pg Pool or a SqlDatabase, and the tables the build expanded @mcpEvents to. */
export class SqlMcpEventStore implements McpEventSet {
  private readonly sql: McpSql;
  private readonly defs = new Map<string, McpEventDefinition>();
  private readonly log: McpEventLogTable;
  private readonly l: Record<keyof McpEventLogTable['columns'], string>;
  private readonly lt: string;
  private readonly subs: McpEventSubscriptionTable | null;
  private readonly s: Record<keyof McpEventSubscriptionTable['columns'], string>;
  private readonly st: string;
  private readonly keys?: FieldKeyringLike;
  private readonly options: SqlMcpEventStoreOptions;
  private readonly now: () => number;
  private readonly authorizeEvent: McpEventAuthorizer;
  private readonly matchFilter: (args: Readonly<Record<string, unknown>>, data: unknown) => boolean;
  private readonly wakers = new Set<() => void>();
  private readonly pageSize: number;
  private unhub?: () => void;

  constructor(db: McpPgPool | SqlDatabase | McpSql, options: SqlMcpEventStoreOptions) {
    this.sql = mcpSqlOf(db);
    this.options = options;
    for (const def of options.definitions) this.defs.set(def.name, def);
    this.log = options.log ?? DEFAULT_MCP_EVENT_LOG_TABLE;
    this.lt = quote(this.log.table);
    this.l = quoted(this.log.columns);
    this.subs = options.subscriptionTable === undefined ? DEFAULT_MCP_EVENT_SUBSCRIPTION_TABLE : options.subscriptionTable;
    this.st = quote(this.subs?.table ?? '');
    this.s = quoted(this.subs?.columns ?? DEFAULT_MCP_EVENT_SUBSCRIPTION_TABLE.columns);
    this.keys = options.fieldKeys !== undefined ? parseWebFieldKeys(options.fieldKeys) : undefined;
    this.now = options.now ?? (() => Date.now());
    this.authorizeEvent = options.authorizeEvent ?? (() => true);
    this.matchFilter = options.matchFilter ?? defaultFilterMatch;
    this.pageSize = Math.max(1, options.pageSize ?? 500);
    if (options.subscriptions) {
      this.unhub = options.subscriptions.register([this.log.table], () => this.wake());
    }
  }

  /** Stops hearing the hub; the streams still open end at their next wake. */
  close(): void {
    this.unhub?.();
    this.unhub = undefined;
    this.wake();
  }

  deliveryModes(): readonly McpEventDeliveryMode[] {
    const modes = new Set<McpEventDeliveryMode>();
    for (const def of this.defs.values()) for (const m of def.deliveryModes) modes.add(m);
    const order: McpEventDeliveryMode[] = ['poll', 'push', 'webhook'];
    return order.filter(m => modes.has(m));
  }

  list(caller: string, who?: McpEventCaller): readonly McpEventDefinition[] {
    const out: McpEventDefinition[] = [];
    for (const def of this.defs.values()) if (this.authorizeEvent(caller, def, who)) out.push(def);
    return out;
  }

  /**
   * Appends an occurrence of event name with the next seq, deletes the
   * event's occurrences past their retention, and wakes the streams.
   */
  async publish(name: string, data: unknown, options: McpEventPublishOptions = {}): Promise<McpEventOccurrence> {
    const nowMs = this.now();
    const eventKey = options.eventId !== undefined ? uuidOfWireId(EVENT_PREFIX, options.eventId) : newUuid();
    if (eventKey === undefined) {
      throw new McpEventError(INVALID_PARAMS, `eventId ${JSON.stringify(options.eventId)} is no ${EVENT_PREFIX} id or UUID`);
    }
    const createdAtMs = options.timestamp !== undefined ? millisOf(options.timestamp) : nowMs;
    const id = newUuid();
    const l = this.l;
    const pg = this.sql.dialect === 'postgres';
    const cast = (type: string) => (pg ? `?::${type}` : '?');
    const steps: McpSqlStep[] = [];
    if (pg) steps.push({ sql: 'SELECT pg_advisory_xact_lock(hashtextextended(?, 0))', values: [`superschematic_mcp_events\u001f${this.log.table}`] });
    const insertAt = steps.length;
    steps.push({
      sql:
        `INSERT INTO ${this.lt} (${l.id}, ${l.seq}, ${l.eventId}, ${l.name}, ${l.subjectTable}, ${l.subjectKey}, ${l.payloadJson}, ${l.createdAt}) ` +
        `SELECT ${cast('uuid')}, COALESCE(MAX(${l.seq}), 0) + 1, ${cast('uuid')}, ${cast('text')}, ${cast('text')}, ${cast('text')}, ${cast('jsonb')}, ${cast('timestamptz')} FROM ${this.lt} RETURNING ${l.seq}`,
      values: [id, eventKey, name, options.subjectTable ?? '', options.subjectKey ?? '', jsonText(data ?? null), timestampOf(createdAtMs)],
    });
    steps.push(...this.retentionSteps(name, nowMs));
    if (pg) {
      steps.push({
        sql: `SELECT pg_notify(?, json_build_object('table', ${cast('text')}, 'key', CAST(${l.seq} AS TEXT))::text) FROM ${this.lt} WHERE ${l.id} = ${cast('uuid')}`,
        values: [SUBSCRIPTION_NOTIFY_CHANNEL, this.log.table, id],
      });
    }
    const results = await this.sql.atomic(steps);
    const seq = numberOf(results[insertAt]!.rows[0]?.[this.log.columns.seq]);
    this.wake();
    return { eventId: wireId(EVENT_PREFIX, eventKey), name, timestamp: timestampOf(createdAtMs), data, cursor: String(seq) };
  }

  /** Deletes every event's occurrences past their retention, never the newest; how many it deleted. */
  async prune(): Promise<number> {
    const nowMs = this.now();
    let pruned = 0;
    for (const name of this.defs.keys()) {
      for (const step of this.retentionSteps(name, nowMs)) {
        if ('sql' in step) pruned += (await this.sql.query(step.sql, step.values)).changes;
      }
    }
    return pruned;
  }

  async poll(caller: string, req: McpEventPollRequest, who?: McpEventCaller): Promise<McpEventPollResult> {
    this.requireEvent(caller, req.name, 'poll', who);
    const args = req.arguments ?? {};
    const { max, min } = await this.bounds();
    if (req.cursor === null || req.cursor === undefined) {
      return { events: [], cursor: String(max) };
    }
    const afterSeq = parseCursor(req.cursor);
    const truncated = min !== undefined && afterSeq > 0 && afterSeq < min - 1;
    const limit = req.limit !== undefined && req.limit > 0 ? req.limit : 100;
    const matched: McpEventOccurrence[] = [];
    let from = afterSeq;
    scan: while (matched.length < limit) {
      const rows = await this.after(req.name, from);
      if (rows.length === 0) break;
      for (const row of rows) {
        from = row.seq;
        if (!(await this.visible(caller, row, args))) continue;
        matched.push({ ...occurrenceOf(row), ...(truncated && matched.length === 0 ? { truncated: true } : {}) });
        if (matched.length >= limit) break scan;
      }
      if (rows.length < this.pageSize) break;
    }
    return {
      events: matched,
      cursor: matched.length > 0 ? matched[matched.length - 1]!.cursor : String(Math.max(afterSeq, max)),
      ...(truncated ? { truncated: true } : {}),
    };
  }

  async *stream(caller: string, req: McpEventStreamRequest, signal?: AbortSignal, who?: McpEventCaller): AsyncIterable<McpEventOccurrence> {
    this.requireEvent(caller, req.name, 'push', who);
    const args = req.arguments ?? {};
    let lastSeq = req.cursor !== null && req.cursor !== undefined ? parseCursor(req.cursor) : (await this.bounds()).max;
    const wakeIntervalMs = Math.max(10, this.options.wakeIntervalMs ?? DEFAULT_MCP_EVENT_WAKE_INTERVAL_MS);
    let woken = false;
    let resolve: (() => void) | undefined;
    const waker = () => {
      woken = true;
      resolve?.();
      resolve = undefined;
    };
    this.wakers.add(waker);
    signal?.addEventListener('abort', waker, { once: true });
    try {
      while (!signal?.aborted) {
        woken = false;
        const rows = await this.after(req.name, lastSeq);
        for (const row of rows) {
          if (signal?.aborted) return;
          lastSeq = row.seq;
          if (!(await this.visible(caller, row, args))) continue;
          yield occurrenceOf(row);
        }
        if (rows.length >= this.pageSize || woken) continue;
        if (signal?.aborted) break;
        let timer: ReturnType<typeof setTimeout> | undefined;
        await new Promise<void>(done => {
          resolve = done;
          timer = setTimeout(done, wakeIntervalMs);
        });
        clearTimeout(timer);
        resolve = undefined;
      }
    } finally {
      this.wakers.delete(waker);
      signal?.removeEventListener('abort', waker);
    }
  }

  async subscribe(caller: string, req: McpEventSubscribeRequest, who?: McpEventCaller): Promise<McpEventSubscribeResult> {
    this.requireEvent(caller, req.name, 'webhook', who);
    validateWebhookCallbackUrl(req.callbackUrl, { allowInsecureLocalhost: this.options.allowInsecureLocalhost ?? false });
    if (!req.secret || req.secret.length < 16) {
      throw new McpEventError(INVALID_PARAMS, 'Webhook signing secret must be at least 16 characters');
    }
    const maxTtl = perEvent(this.options.webhookMaxTtlSeconds, req.name, DEFAULT_MCP_EVENT_WEBHOOK_MAX_TTL_SECONDS);
    const requestedTtl = req.ttlSeconds ?? maxTtl;
    if (!Number.isInteger(requestedTtl) || requestedTtl < 60) {
      throw new McpEventError(INVALID_PARAMS, 'ttlSeconds must be an integer >= 60');
    }
    if (!this.subs) {
      throw new McpEventError(INTERNAL_ERROR, 'Webhook delivery needs the @mcpEvents("subscriptions") table, which the database does not declare');
    }
    if (!this.keys) {
      throw new McpEventError(INTERNAL_ERROR, 'Webhook delivery needs the database encryption keys (outputs.sql.encryption) to keep the signing secret');
    }
    const effectiveTtl = Math.min(requestedTtl, maxTtl);
    const nowMs = this.now();
    const expiresAtMs = nowMs + effectiveTtl * 1000;
    const id = newUuid();
    const secret = await this.keys.seal({ table: this.subs.type, field: 'secret', row: id }, req.secret);
    const { max } = await this.bounds();
    const s = this.s;
    const pg = this.sql.dialect === 'postgres';
    const cast = (type: string) => (pg ? `?::${type}` : '?');
    await this.sql.query(
      `INSERT INTO ${this.st} (${s.id}, ${s.callerSubject}, ${s.eventName}, ${s.filterJson}, ${s.callbackUrl}, ${s.secret}, ${s.expiresAt}, ${s.lastSeq}, ${s.createdAt}, ${s.updatedAt}) ` +
        `VALUES (${cast('uuid')}, ?, ?, ${cast('jsonb')}, ?, ?, ${cast('timestamptz')}, ${cast('bigint')}, ${cast('timestamptz')}, ${cast('timestamptz')})`,
      [id, caller, req.name, jsonText(req.arguments ?? {}), req.callbackUrl, secret, timestampOf(expiresAtMs), max, timestampOf(nowMs), timestampOf(nowMs)]
    );
    return { subscriptionId: wireId(SUBSCRIPTION_PREFIX, id), expiresAt: timestampOf(expiresAtMs), cursor: String(max) };
  }

  async unsubscribe(caller: string, subscriptionId: string): Promise<McpEventUnsubscribeResult> {
    const key = uuidOfWireId(SUBSCRIPTION_PREFIX, subscriptionId);
    if (key === undefined || !this.subs) return { unsubscribed: false };
    const s = this.s;
    const deleted = await this.sql.query(`DELETE FROM ${this.st} WHERE ${s.id} = ? AND ${s.callerSubject} = ?`, [key, caller]);
    return { unsubscribed: deleted.changes > 0 };
  }

  private wake(): void {
    for (const waker of this.wakers) waker();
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

  private async visible(caller: string, row: LogRow, args: Readonly<Record<string, unknown>>): Promise<boolean> {
    const authorize = this.options.authorizeSubject;
    if (authorize && !(await authorize(caller, { name: row.name, subjectTable: row.subjectTable, subjectKey: row.subjectKey }))) return false;
    return this.matchFilter(args, row.data);
  }

  /** The newest seq the log holds, 0 for none, and the oldest, undefined for none. */
  private async bounds(): Promise<{ readonly max: number; readonly min?: number }> {
    const l = this.l;
    const found = await this.sql.query(`SELECT MAX(${l.seq}) AS max_seq, MIN(${l.seq}) AS min_seq FROM ${this.lt}`, []);
    const row = found.rows[0];
    const max = row?.max_seq;
    if (max === null || max === undefined) return { max: 0 };
    return { max: numberOf(max), min: numberOf(row!.min_seq) };
  }

  /** A page of the event's occurrences past seq, in order. */
  private async after(name: string, seq: number): Promise<LogRow[]> {
    const l = this.l;
    const found = await this.sql.query(
      `SELECT ${l.seq}, ${l.eventId}, ${l.name}, ${l.subjectTable}, ${l.subjectKey}, CAST(${l.payloadJson} AS TEXT) AS ${l.payloadJson}, ${l.createdAt} FROM ${this.lt} WHERE ${l.name} = ? AND ${l.seq} > ? ORDER BY ${l.seq} LIMIT ?`,
      [name, seq, this.pageSize]
    );
    const n = this.log.columns;
    return found.rows.map(row => ({
      seq: numberOf(row[n.seq]),
      eventId: wireId(EVENT_PREFIX, uuidText(row[n.eventId])),
      name: String(row[n.name]),
      subjectTable: String(row[n.subjectTable] ?? ''),
      subjectKey: String(row[n.subjectKey] ?? ''),
      data: jsonOf(row[n.payloadJson]) ?? null,
      createdAtMs: millisOf(row[n.createdAt]),
    }));
  }

  /** The deletes of a publish of name: its occurrences past retention, and every one past maxRetainedEvents; never the newest. */
  private retentionSteps(name: string, nowMs: number): McpSqlStep[] {
    const l = this.l;
    const pg = this.sql.dialect === 'postgres';
    const cast = (type: string) => (pg ? `?::${type}` : '?');
    const newest = `(SELECT MAX(${l.seq}) FROM ${this.lt})`;
    const retention = perEvent(this.options.retentionSeconds, name, DEFAULT_MCP_EVENT_RETENTION_SECONDS);
    const steps: McpSqlStep[] = [
      {
        sql: `DELETE FROM ${this.lt} WHERE ${l.name} = ? AND ${l.createdAt} < ${cast('timestamptz')} AND ${l.seq} < ${newest}`,
        values: [name, timestampOf(nowMs - retention * 1000)],
      },
    ];
    const max = this.options.maxRetainedEvents;
    if (max !== undefined && max > 0) {
      steps.push({ sql: `DELETE FROM ${this.lt} WHERE ${l.seq} <= ${newest} - ?`, values: [max] as SqlValue[] });
    }
    return steps;
  }
}

function quoted<T extends Readonly<Record<string, string>>>(columns: T): Record<keyof T, string> {
  return Object.fromEntries(Object.entries(columns).map(([member, name]) => [member, quote(name)])) as Record<keyof T, string>;
}

function perEvent(value: PerMcpEvent<number> | undefined, name: string, fallback: number): number {
  if (value === undefined) return fallback;
  if (typeof value === 'number') return value;
  return Object.hasOwn(value, name) ? value[name]! : fallback;
}

function occurrenceOf(row: LogRow): McpEventOccurrence {
  return { eventId: row.eventId, name: row.name, timestamp: timestampOf(row.createdAtMs), data: row.data, cursor: String(row.seq) };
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

/** The durable event set on Postgres, over a pg Pool. */
export function postgresMcpEventStore(pool: McpPgPool, options: SqlMcpEventStoreOptions): SqlMcpEventStore {
  return new SqlMcpEventStore(pool, options);
}

/** The durable event set on SQLite or D1, over a SqlDatabase. */
export function sqliteMcpEventStore(db: SqlDatabase, options: SqlMcpEventStoreOptions): SqlMcpEventStore {
  return new SqlMcpEventStore(db, options);
}
