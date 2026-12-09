import type { Principal } from './auth.js';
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
  mcpTxOf,
  type McpPgPool,
  type McpSql,
  type McpSqlStep,
  type McpSqlTx,
} from './mcp-sql.js';
import type { McpWebhookPolicy } from './mcp-webhook-policy.js';
import type { QueueDefinition } from './queue-core.js';
import type { QueueQueryable } from './queue-orm.js';
import { sha256 } from './sha256.js';
import { SUBSCRIPTION_NOTIFY_CHANNEL, type SubscriptionHub } from './subscribe.js';
import { isHyphenatedUUID } from './uuid.js';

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

publish runs in a transaction of its own, and publishIn in a caller's ORM
transaction, so an occurrence commits with the change that caused it. An
occurrence whose eventId the log holds already is not written again: a
write that is retried makes no second event.

With deliveries, the @mcpEvents("deliveries") queue, a publish of an event
with webhook delivery fans out: one delivery, in the same transaction, per
unexpired subscription of the event whose filter the data matches and
whose caller may see the event and its subject. The caller's principal
now, from subscriberPrincipal, is checked against the event (events/subscribe
checked it when it subscribed, which stands without one) and reads the
subject; without one the subject is read as the subscriber's subject with
no permissions.

An occurrence's subject, a row of a table as subjectTable and subjectKey,
is checked against each reader with authorizeSubject, or, with subjects,
an ORM, by reading the row through its table's repository as the reader
(its audience, grants and row rules); without either every reader whom
authorizeEvent admits to the event sees it. Its eventId on the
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

/** A message of the @mcpEvents("deliveries") queue: one webhook POST of one occurrence to one subscription. */
export interface McpEventDeliveryMessage {
  /** The subscription's row key. */
  readonly subscriptionId: string;
  /** The occurrence's eventId, a UUID; webhook-id is evt_ and its hex. */
  readonly eventId: string;
  readonly eventName: string;
  /** The occurrence as events/poll answers it, which is the POST's body. */
  readonly payloadJson: unknown;
  /** The occurrence's seq. */
  readonly cursor: string;
}

/** Who reads an occurrence's subject: the reader's principal, null for none. */
export type McpEventSubjectAuthorizer = (caller: string, subject: McpEventSubject, who?: McpEventCaller) => boolean | Promise<boolean>;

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
  /** The webhook target policy events/subscribe checks a callback URL against (loadWebhookPolicy); the default policy unless set. */
  readonly webhookPolicy?: McpWebhookPolicy;
  /** The @mcpEvents("deliveries") queue: a publish of an event with webhook delivery enqueues one delivery per matching subscription. */
  readonly deliveries?: QueueDefinition<any, any>;
  /** The principal a subscription's caller holds now, which a fan-out checks the event and its subject against. */
  readonly subscriberPrincipal?: (caller: string) => Principal | null | Promise<Principal | null>;
  /** The database's ORM: without authorizeSubject, an occurrence's subject is read through its table's repository as each reader. */
  readonly subjects?: object;
  readonly now?: () => number;
  /** Whether caller, with its principal, may see an event at all (mcpEventAuthorizer); every event by default. */
  readonly authorizeEvent?: McpEventAuthorizer;
  /** Whether caller, with its principal, may see an occurrence about subject; subjects decides without it, and every one is seen without either. */
  readonly authorizeSubject?: McpEventSubjectAuthorizer;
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
   * Appends an occurrence of event name with the next seq, in a
   * transaction of its own, fans it out to the webhook subscriptions,
   * deletes the event's occurrences past their retention, and wakes the
   * streams. An eventId the log holds already answers that occurrence.
   */
  async publish(name: string, data: unknown, options: McpEventPublishOptions = {}): Promise<McpEventOccurrence> {
    // The fan-out reads subjects through the repositories, which take the
    // database's turn on SQLite: outside the write's transaction.
    const targets = await this.fanOutTargets(name, data, options, undefined);
    const written = await this.sql.transaction(tx => this.write(tx, name, data, options, targets));
    this.wake();
    return written;
  }

  /**
   * publish in tx, an ORM transaction (or the ORM, each statement alone):
   * the occurrence and its deliveries commit with the caller's change, or
   * not at all.
   */
  async publishIn(tx: QueueQueryable, name: string, data: unknown, options: McpEventPublishOptions = {}): Promise<McpEventOccurrence> {
    const targets = await this.fanOutTargets(name, data, options, tx);
    return this.write(mcpTxOf(tx), name, data, options, targets);
  }

  private async write(tx: McpSqlTx, name: string, data: unknown, options: McpEventPublishOptions, targets: readonly string[]): Promise<McpEventOccurrence> {
    const nowMs = this.now();
    const eventKey = options.eventId !== undefined ? uuidOfWireId(EVENT_PREFIX, options.eventId) : newUuid();
    if (eventKey === undefined) {
      throw new McpEventError(INVALID_PARAMS, `eventId ${JSON.stringify(options.eventId)} is no ${EVENT_PREFIX} id or UUID`);
    }
    const createdAtMs = options.timestamp !== undefined ? millisOf(options.timestamp) : nowMs;
    const id = newUuid();
    const l = this.l;
    const pg = tx.dialect === 'postgres';
    const cast = (type: string) => (pg ? `?::${type}` : '?');
    if (pg) await tx.query('SELECT pg_advisory_xact_lock(hashtextextended(?, 0))', [`superschematic_mcp_events\u001f${this.log.table}`]);
    // A retried write of one occurrence finds it, and writes nothing.
    const found = await tx.query(
      `SELECT ${l.seq}, ${l.createdAt}, CAST(${l.payloadJson} AS TEXT) AS ${l.payloadJson} FROM ${this.lt} WHERE ${l.eventId} = ${cast('uuid')} AND ${l.name} = ? LIMIT 1`,
      [eventKey, name]
    );
    const n = this.log.columns;
    if (found.rows.length > 0) {
      const row = found.rows[0]!;
      return { eventId: wireId(EVENT_PREFIX, eventKey), name, timestamp: timestampOf(millisOf(row[n.createdAt])), data: jsonOf(row[n.payloadJson]) ?? null, cursor: String(numberOf(row[n.seq])) };
    }
    const inserted = await tx.query(
      `INSERT INTO ${this.lt} (${l.id}, ${l.seq}, ${l.eventId}, ${l.name}, ${l.subjectTable}, ${l.subjectKey}, ${l.payloadJson}, ${l.createdAt}) ` +
        `SELECT ${cast('uuid')}, COALESCE(MAX(${l.seq}), 0) + 1, ${cast('uuid')}, ${cast('text')}, ${cast('text')}, ${cast('text')}, ${cast('jsonb')}, ${cast('timestamptz')} FROM ${this.lt} RETURNING ${l.seq}`,
      [id, eventKey, name, options.subjectTable ?? '', options.subjectKey ?? '', jsonText(data ?? null), timestampOf(createdAtMs)]
    );
    const seq = numberOf(inserted.rows[0]?.[n.seq]);
    for (const step of this.retentionSteps(name, nowMs, tx.dialect)) {
      if ('sql' in step) await tx.query(step.sql, step.values);
    }
    if (pg) {
      await tx.query(`SELECT pg_notify(?, json_build_object('table', ${cast('text')}, 'key', ${cast('text')})::text)`, [SUBSCRIPTION_NOTIFY_CHANNEL, this.log.table, String(seq)]);
    }
    const occurrence: McpEventOccurrence = { eventId: wireId(EVENT_PREFIX, eventKey), name, timestamp: timestampOf(createdAtMs), data, cursor: String(seq) };
    if (this.options.deliveries) {
      for (const subscriptionId of targets) {
        const message: McpEventDeliveryMessage = { subscriptionId, eventId: eventKey, eventName: name, payloadJson: occurrence, cursor: String(seq) };
        await tx.enqueue(this.options.deliveries, message);
      }
    }
    return occurrence;
  }

  /**
   * The subscriptions an occurrence of name with data goes to: unexpired,
   * of the event, whose filter data matches, and whose caller may see the
   * event and the occurrence's subject. None without deliveries or for an
   * event without webhook delivery. db, an ORM transaction, is read in.
   */
  private async fanOutTargets(name: string, data: unknown, options: McpEventPublishOptions, db: QueueQueryable | undefined): Promise<string[]> {
    const def = this.defs.get(name);
    if (!this.options.deliveries || !this.subs || !def || !def.deliveryModes.includes('webhook')) return [];
    const s = this.s;
    const n = this.subs.columns;
    const query = db ? mcpTxOf(db).query : (sql: string, values: readonly SqlValue[]) => this.sql.query(sql, values);
    const pg = (db ? mcpTxOf(db).dialect : this.sql.dialect) === 'postgres';
    const found = await query(
      `SELECT ${s.id}, ${s.callerSubject}, CAST(${s.filterJson} AS TEXT) AS ${s.filterJson} FROM ${this.st} WHERE ${s.eventName} = ? AND ${s.expiresAt} > ${pg ? '?::timestamptz' : '?'}`,
      [name, timestampOf(this.now())]
    );
    const subject: McpEventSubject = { name, subjectTable: options.subjectTable ?? '', subjectKey: options.subjectKey ?? '' };
    const out: string[] = [];
    for (const row of found.rows) {
      const caller = String(row[n.callerSubject]);
      const filter = (jsonOf(row[n.filterJson]) ?? {}) as Readonly<Record<string, unknown>>;
      if (!this.matchFilter(filter, data)) continue;
      let who: McpEventCaller | undefined;
      if (this.options.subscriberPrincipal) {
        try {
          who = { principal: await this.options.subscriberPrincipal(caller) };
        } catch {
          continue;
        }
        if (!this.authorizeEvent(caller, def, who)) continue;
      }
      if (!(await this.subjectVisible(caller, subject, who ?? { principal: callerPrincipal(caller) }, db))) continue;
      out.push(uuidText(row[n.id]));
    }
    return out;
  }

  /** Whether caller, as who, may see an occurrence about subject: authorizeSubject's answer, or the subject's row read through subjects (db, a transaction, when given) as who. */
  private async subjectVisible(caller: string, subject: McpEventSubject, who: McpEventCaller | undefined, db?: object): Promise<boolean> {
    if (this.options.authorizeSubject) return this.options.authorizeSubject(caller, subject, who);
    if (subject.subjectTable === '' || !this.options.subjects) return true;
    return readsSubjectAs(db ?? this.options.subjects, who?.principal ?? null, subject);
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
        if (!(await this.visible(caller, row, args, who))) continue;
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
          if (!(await this.visible(caller, row, args, who))) continue;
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
    validateWebhookCallbackUrl(req.callbackUrl, { allowInsecureLocalhost: this.options.allowInsecureLocalhost ?? false, policy: this.options.webhookPolicy });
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

  private async visible(caller: string, row: LogRow, args: Readonly<Record<string, unknown>>, who: McpEventCaller | undefined): Promise<boolean> {
    if (!this.matchFilter(args, row.data)) return false;
    return this.subjectVisible(caller, { name: row.name, subjectTable: row.subjectTable, subjectKey: row.subjectKey }, who);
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
  private retentionSteps(name: string, nowMs: number, dialect: 'postgres' | 'sqlite' = this.sql.dialect): McpSqlStep[] {
    const l = this.l;
    const pg = dialect === 'postgres';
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

/** The principal a caller key names, with no permissions: its subject alone, or none. */
function callerPrincipal(caller: string): Principal | null {
  try {
    const parsed: unknown = JSON.parse(caller);
    if (Array.isArray(parsed)) return typeof parsed[0] === 'string' && parsed[0] !== '' ? { subject: parsed[0], permissions: [] } : null;
  } catch {
    // A bare subject.
  }
  return caller === '' ? null : { subject: caller, permissions: [] };
}

interface SubjectRepository {
  readonly def: { readonly name: string; readonly key: string };
  findOne(filter: Readonly<Record<string, unknown>>): Promise<unknown>;
}

/**
 * Whether principal reads subject's row through its table's repository of
 * db, an ORM or its transaction, acting as principal (D156: audience,
 * grants and row rules), as the notifier reads a record for a recipient.
 * No principal, one the ORM cannot act as (a subject that is no user's
 * UUID), no such table, or an error reads nothing.
 */
export async function readsSubjectAs(db: object, principal: Principal | null, subject: McpEventSubject): Promise<boolean> {
  if (!principal) return false;
  try {
    // An ORM acts only as a user it can stamp: another refuses here.
    const as = (db as { as?: (p: Principal) => object }).as?.(principal);
    if (!as) return false;
    const repository = Object.values(as).find(
      (value): value is SubjectRepository =>
        typeof value === 'object' && value !== null && typeof (value as SubjectRepository).findOne === 'function' && (value as SubjectRepository).def?.name === subject.subjectTable
    );
    if (!repository) return false;
    return (await repository.findOne({ [repository.def.key]: { eq: subject.subjectKey } })) !== null;
  } catch {
    return false;
  }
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

/** An event the notifier routes (RaisedEvent), as the bridge reads it. */
export interface McpRaisedEvent {
  readonly id: string;
  readonly table?: string;
  readonly key?: string;
  readonly kind: string;
  readonly payload: Readonly<Record<string, unknown>>;
  readonly at: number;
}

/** The MCP events each DB @event kind of a table is, by the table's type and the kind, as @mcpEvents(Table) @mcpEvent({ event }) declare them. */
export type McpEventKinds = Readonly<Record<string, Readonly<Record<string, readonly string[]>>>>;

/**
 * The notifier's onRouted for store (#1106): an event of a table and kind
 * kinds names is written into the log as each MCP event it is, in the
 * routing transaction, its data the event's payload, its subject the
 * event's row, its eventId the event's id (a UUID, or one made from the
 * id), so a routing step that runs again writes it once.
 */
export function mcpEventBridge(store: SqlMcpEventStore, kinds: McpEventKinds): (tx: QueueQueryable, event: McpRaisedEvent) => Promise<void> {
  return async (tx, event) => {
    if (event.table === undefined || !Object.hasOwn(kinds, event.table)) return;
    const byKind = kinds[event.table]!;
    const names = Object.hasOwn(byKind, event.kind) ? byKind[event.kind]! : [];
    for (const name of names) {
      await store.publishIn(tx, name, event.payload, {
        eventId: eventUuid(event.id),
        timestamp: timestampOf(event.at),
        subjectTable: event.table,
        subjectKey: event.key ?? '',
      });
    }
  };
}

/** id when it is a UUID, otherwise the UUID its SHA-256 names, so one id is always one eventId. */
function eventUuid(id: string): string {
  if (isHyphenatedUUID(id.toLowerCase())) return id.toLowerCase();
  const hex = [...sha256(new TextEncoder().encode(id)).slice(0, 16)].map(b => b.toString(16).padStart(2, '0')).join('');
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20, 32)}`;
}
