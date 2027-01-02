import { intersectPermissions, type GrantReach, type Principal } from './auth.js';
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
  ownTenant,
  quote,
  scopeOf,
  tenantIdOf,
  timestampOf,
  uuidOfWireId,
  uuidText,
  wireId,
  mcpTxOf,
  type McpPgPool,
  type McpSql,
  type McpSqlStep,
  type McpSqlTx,
  type McpTenantScope,
} from './mcp-sql.js';
import type { McpWebhookPolicy } from './mcp-webhook-policy.js';
import { ormTenantScope } from './orm.js';
import { partyPrincipal } from './parties.js';
import type { QueueDefinition } from './queue-core.js';
import type { QueueQueryable } from './queue-orm.js';
import { SUBSCRIPTION_NOTIFY_CHANNEL, type SubscriptionHub } from './subscribe.js';
import { withStanding } from './people.js';
import { hasTeamMembers, teamsOf } from './teams.js';
import { currentTenant, withTenant, type TenantContext } from './tenancy.js';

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

A subscription's callerSubject holds its subscriber as JSON
(McpEventSubscriber, the Go runtime's EventSubscriber): the caller, which
events/unsubscribe matches, and the principal's subject, kind and
permissions when it subscribed. A row written before holds the caller
alone, and still matches.

With deliveries, the @mcpEvents("deliveries") queue, a publish of an event
with webhook delivery fans out: one delivery, in the same transaction, per
unexpired subscription of the event whose filter the data matches and
whose subscriber may see the event and its subject. The subscriber's
principal, as it subscribed or from subscriberPrincipal, with the teams
it is in now (#1167), is checked against the event and reads the subject. A delivery's payloadJson is the
body its POST sends: the occurrence, as events/poll returns it, and the
subscriptionId it goes to.

On a tenant-scoped database (tenancy.defaultScoped, #1166) the log and
the subscriptions are tenant-scoped as any other table, and each names
its tenant column (McpEventLogTable.tenant). Every statement on such a
table names a tenant, and on Postgres runs with app.tenant_id set, so
row-level security admits it: an occurrence is written under the tenant
of the publish, the request's or that of the transaction publishIn is
given (the notifier routes an event in its row's tenant); a subscription
under its subscriber's, the request's; events/poll and events/stream read
the caller's tenant's occurrences alone; a fan-out reaches the
subscriptions of the occurrence's tenant alone; and retention,
events/unsubscribe and the deliverer keep to the tenant too. Each
tenant's log has its own seqs, from 1, so a cursor is one tenant's and
never says how many events another has. With no tenant, a publish, a
read or a subscription of a tenant-scoped table is refused with
NoTenantError, as a repository refuses one. prune sweeps every tenant's
log under the bypass.

An occurrence's subject, a row of a table as subjectTable and subjectKey,
is checked against each reader with authorizeSubject, or, with subjects,
an ORM, by reading the row through its table's repository as the reader
(its audience, grants and row rules); without either every reader whom
authorizeEvent admits to the event sees it. Its eventId on the
wire is evt_ and the row's eventId's 32 hex digits, and a subscription's id
sub_ and its row key's.

A subscriptions table with { endpoints: true } holds the webhook endpoints
another system registered over REST beside them (webhook-endpoints.ts,
#821). A publish fans out to both alike; events/unsubscribe leaves an
endpoint alone, which only its own routes end.
*/

/** The SQL names of the @mcpEvents("log") table and its columns, unquoted. */
export interface McpEventLogTable {
  readonly table: string;
  /** The tenant column of a tenant-scoped log (tenancy.defaultScoped, #1166); absent for a log of the deployment. */
  readonly tenant?: string;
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
  /** The tenant column of tenant-scoped subscriptions (tenancy.defaultScoped, #1166); absent for those of the deployment. */
  readonly tenant?: string;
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
    /** Those of a table with { endpoints: true } (#821), which has all of them or none: whether the row is an endpoint registered over REST, and what one holds beside a subscription. */
    readonly endpoint?: string;
    readonly owner?: string;
    readonly description?: string;
    readonly disabledAt?: string;
    readonly disabledReason?: string;
    readonly previousSecret?: string;
    readonly previousSecretUntil?: string;
  };
}

/** The columns of a subscriptions table that takes endpoints over REST (#821); undefined for one that does not. */
export function webhookEndpointColumns(table: McpEventSubscriptionTable): Required<McpEventSubscriptionTable['columns']> | undefined {
  return table.columns.endpoint === undefined ? undefined : (table.columns as Required<McpEventSubscriptionTable['columns']>);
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
  /** The occurrence's upstream id: evt_ and 32 hex digits or a UUID, which it is, or other text, which names one (mcpEventRowId); a new one by default. */
  readonly eventId?: string;
  /** When it occurred, RFC 3339; now by default. */
  readonly timestamp?: string;
  /** The table of the row it is about; empty by default. */
  readonly subjectTable?: string;
  /** The key of that row, as text; empty by default. */
  readonly subjectKey?: string;
}

/**
 * What a webhook delivery POSTs (#1106), as the Go runtime's WebhookBody:
 * the subscription it goes to, as events/subscribe answered it, and the
 * occurrence, as events/poll returns one.
 */
export interface McpWebhookBody extends McpEventOccurrence {
  readonly subscriptionId: string;
}

/** The namespace an upstream event id that is no UUID names its eventId in, the Go runtime's. */
const EVENT_ID_NAMESPACE = '6f0f6f4e-7a52-5d0b-9a39-2f1c4c5e8d10';

/**
 * The UUID the log's eventId holds for an upstream event id, as the Go
 * runtime's EventRowID makes it: the id itself when it is a UUID or an
 * evt_ id, otherwise the name-based (version 5) UUID of the id in a fixed
 * namespace, so the same id dedupes as itself in either runtime; a new
 * random one for "".
 */
export async function mcpEventRowId(eventId: string): Promise<string> {
  if (eventId === '') return newUuid();
  const own = uuidOfWireId(EVENT_PREFIX, eventId);
  if (own !== undefined) return own;
  const namespace = EVENT_ID_NAMESPACE.replaceAll('-', '');
  const name = new TextEncoder().encode(eventId);
  const input = new Uint8Array(16 + name.length);
  for (let i = 0; i < 16; i++) input[i] = parseInt(namespace.slice(i * 2, i * 2 + 2), 16);
  input.set(name, 16);
  const hash = new Uint8Array(await crypto.subtle.digest('SHA-1', input as unknown as BufferSource)).slice(0, 16);
  hash[6] = (hash[6]! & 0x0f) | 0x50;
  hash[8] = (hash[8]! & 0x3f) | 0x80;
  const hex = [...hash].map(b => b.toString(16).padStart(2, '0')).join('');
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20, 32)}`;
}

/** A message of the @mcpEvents("deliveries") queue: one webhook POST of one occurrence to one subscription. */
export interface McpEventDeliveryMessage {
  /** The subscription's row key. */
  readonly subscriptionId: string;
  /** The occurrence's eventId, a UUID; webhook-id is evt_ and its hex. */
  readonly eventId: string;
  readonly eventName: string;
  /** The POST's body (McpWebhookBody): the occurrence as events/poll answers it, and the subscriptionId. */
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
  /**
   * The principal a webhook subscriber is now (identityEventSubscriberPrincipal
   * for an API with the identity runtime), which narrows what it subscribed
   * with before a fan-out checks the event and the row against it: a
   * user's permissions to those it holds now. Null keeps what it
   * subscribed with; a throw, for a user since disabled, delivers it none.
   * An answer that names no teams gets those the subscriber is in now,
   * when subjects has a @teamMembers table (#1167).
   */
  readonly subscriberPrincipal?: McpEventSubscriberLookup;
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
/** What an event's id and a subscription's begin with on the wire. */
export const EVENT_PREFIX = 'evt_';
export const SUBSCRIPTION_PREFIX = 'sub_';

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
  /** The quoted tenant columns of a tenant-scoped log and subscriptions (#1166). */
  private readonly lTenant?: string;
  private readonly sTenant?: string;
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
    if (this.log.tenant !== undefined) this.lTenant = quote(this.log.tenant);
    if (this.subs?.tenant !== undefined) this.sTenant = quote(this.subs.tenant);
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
    // The request's tenant (#1166), refused up front when the log is a tenant's.
    const tenant = currentTenant();
    const tenantId = this.tenantOf(this.lTenant, this.log.table, tenant);
    // The fan-out reads subjects through the repositories, which take the
    // database's turn on SQLite: outside the write's transaction.
    const targets = await this.fanOutTargets(name, data, options, undefined, tenant);
    const scope = tenant !== undefined && (tenantId !== undefined || this.sTenant !== undefined || this.options.deliveries?.tenantScoped) ? { tenantId: tenant.tenantId } : undefined;
    const written = await this.sql.transaction(tx => this.write(tx, name, data, options, targets, tenant), scope);
    this.wake();
    return written;
  }

  /**
   * publish in tx, an ORM transaction (or the ORM, each statement alone):
   * the occurrence and its deliveries commit with the caller's change, or
   * not at all.
   */
  async publishIn(tx: QueueQueryable, name: string, data: unknown, options: McpEventPublishOptions = {}): Promise<McpEventOccurrence> {
    // The transaction's tenant, as its repositories have it (#1166): the
    // notifier routes an event in the tenant of its row.
    const tenant = ormTenantScope(tx).tenant;
    this.tenantOf(this.lTenant, this.log.table, tenant);
    const targets = await this.fanOutTargets(name, data, options, tx, tenant);
    return this.write(mcpTxOf(tx), name, data, options, targets, tenant);
  }

  /**
   * The tenant a statement on a table of the store names (#1166): tenant's
   * id when column, the table's tenant column, is set, and undefined for a
   * table of the deployment. A tenant-scoped table with no tenant is
   * refused, as a repository refuses it.
   */
  private tenantOf(column: string | undefined, table: string, tenant: TenantContext | undefined): string | undefined {
    return tenantIdOf(column, table, tenant);
  }

  private async write(tx: McpSqlTx, name: string, data: unknown, options: McpEventPublishOptions, targets: readonly string[], tenant: TenantContext | undefined): Promise<McpEventOccurrence> {
    const tenantId = this.tenantOf(this.lTenant, this.log.table, tenant);
    const own = ownTenant(this.lTenant, tenantId);
    const nowMs = this.now();
    const eventKey = await mcpEventRowId(options.eventId ?? '');
    const createdAtMs = options.timestamp !== undefined ? millisOf(options.timestamp) : nowMs;
    const id = newUuid();
    const l = this.l;
    const pg = tx.dialect === 'postgres';
    const cast = (type: string) => (pg ? `?::${type}` : '?');
    // Each tenant's seqs are its own: its publishes take its lock.
    if (pg) await tx.query('SELECT pg_advisory_xact_lock(hashtextextended(?, 0))', [`superschematic_mcp_events\u001f${this.log.table}${tenantId !== undefined ? `\u001f${tenantId}` : ''}`]);
    const n = this.log.columns;
    if (options.eventId) {
      // A retried write of one occurrence finds it, and writes nothing.
      const found = await tx.query(
        `SELECT ${l.seq}, ${l.createdAt}, CAST(${l.payloadJson} AS TEXT) AS ${l.payloadJson} FROM ${this.lt} WHERE ${l.eventId} = ${cast('uuid')} AND ${l.name} = ?${own.and} LIMIT 1`,
        [eventKey, name, ...own.values]
      );
      if (found.rows.length > 0) {
        const row = found.rows[0]!;
        return { eventId: wireId(EVENT_PREFIX, eventKey), name, timestamp: timestampOf(millisOf(row[n.createdAt])), data: jsonOf(row[n.payloadJson]) ?? null, cursor: String(numberOf(row[n.seq])) };
      }
    }
    // The next seq of the tenant's log, and the tenant's column.
    const inserted = await tx.query(
      `INSERT INTO ${this.lt} (${l.id}, ${l.seq}, ${l.eventId}, ${l.name}, ${l.subjectTable}, ${l.subjectKey}, ${l.payloadJson}, ${l.createdAt}${own.column}) ` +
        `SELECT ${cast('uuid')}, COALESCE((SELECT ${l.seq} FROM ${this.lt}${own.where} ORDER BY ${l.seq} DESC LIMIT 1), 0) + 1, ${cast('uuid')}, ${cast('text')}, ${cast('text')}, ${cast('text')}, ${cast('jsonb')}, ${cast('timestamptz')}${own.column ? `, ${cast('uuid')}` : ''} RETURNING ${l.seq}`,
      [id, ...own.values, eventKey, name, options.subjectTable ?? '', options.subjectKey ?? '', jsonText(data ?? null), timestampOf(createdAtMs), ...own.values]
    );
    const seq = numberOf(inserted.rows[0]?.[n.seq]);
    for (const step of this.retentionSteps(name, nowMs, tx.dialect, tenantId)) {
      if ('sql' in step) await tx.query(step.sql, step.values);
    }
    if (pg) {
      await tx.query(`SELECT pg_notify(?, json_build_object('table', ${cast('text')}, 'key', ${cast('text')})::text)`, [SUBSCRIPTION_NOTIFY_CHANNEL, this.log.table, String(seq)]);
    }
    const occurrence: McpEventOccurrence = { eventId: wireId(EVENT_PREFIX, eventKey), name, timestamp: timestampOf(createdAtMs), data, cursor: String(seq) };
    if (this.options.deliveries) {
      for (const subscriptionId of targets) {
        const body: McpWebhookBody = { subscriptionId: wireId(SUBSCRIPTION_PREFIX, subscriptionId), ...occurrence };
        const message: McpEventDeliveryMessage = { subscriptionId, eventId: eventKey, eventName: name, payloadJson: body, cursor: String(seq) };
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
  private async fanOutTargets(name: string, data: unknown, options: McpEventPublishOptions, db: QueueQueryable | undefined, tenant: TenantContext | undefined): Promise<string[]> {
    const def = this.defs.get(name);
    if (!this.options.deliveries || !this.subs || !def || !def.deliveryModes.includes('webhook')) return [];
    // The subscriptions of the occurrence's tenant alone (#1166).
    const tenantId = this.tenantOf(this.sTenant, this.subs.table, tenant);
    const own = ownTenant(this.sTenant, tenantId);
    const s = this.s;
    const n = this.subs.columns;
    const query = db ? mcpTxOf(db).query : (sql: string, values: readonly SqlValue[]) => this.sql.query(sql, values, scopeOf(tenantId));
    const pg = (db ? mcpTxOf(db).dialect : this.sql.dialect) === 'postgres';
    const found = await query(
      `SELECT ${s.id}, ${s.callerSubject}, CAST(${s.filterJson} AS TEXT) AS ${s.filterJson} FROM ${this.st} WHERE ${s.eventName} = ? AND ${s.expiresAt} > ${pg ? '?::timestamptz' : '?'}${own.and}`,
      [name, timestampOf(this.now()), ...own.values]
    );
    const subject: McpEventSubject = { name, subjectTable: options.subjectTable ?? '', subjectKey: options.subjectKey ?? '' };
    const out: string[] = [];
    for (const row of found.rows) {
      const subscriber = subscriberOf(String(row[n.callerSubject]));
      const filter = (jsonOf(row[n.filterJson]) ?? {}) as Readonly<Record<string, unknown>>;
      if (!this.matchFilter(filter, data)) continue;
      let who: McpEventCaller;
      try {
        who = { principal: await this.subscriberNow(subscriber, db) };
      } catch {
        // A subscriber the lookup refuses, a user since disabled, gets none.
        continue;
      }
      if (!this.authorizeEvent(subscriber.caller, def, who)) continue;
      if (!(await this.subjectVisible(subscriber.caller, subject, who, db))) continue;
      out.push(uuidText(row[n.id]));
    }
    return out;
  }

  /**
   * The principal a subscriber is now, as the Go runtime's fan-out reads
   * one: what it subscribed with, narrowed by subscriberPrincipal's answer
   * (a user's permissions to those both hold, the grants it holds now); a
   * party's or an agent run's grants, when the lookup names none, those it
   * holds now in subjects (db, a transaction, when given), none without
   * the @accessGrants table. Its teams, when the lookup names none, are
   * those it is in now (#1167), read as teamAuthenticator reads a caller's
   * (teamsOf) through the @teamMembers table of subjects, or of db, the
   * fan-out's transaction, so the fan-out reads the row as a poll would.
   * Throws when the lookup refuses it.
   */
  private async subscriberNow(subscriber: McpEventSubscriber, db?: object): Promise<Principal | null> {
    const recorded = subscriberPrincipal(subscriber);
    if (!recorded) return null;
    const current = this.options.subscriberPrincipal ? await this.options.subscriberPrincipal(subscriber) : null;
    let principal = narrowSubscriber(recorded, current);
    const orm = db ?? this.options.subjects;
    if ((principal.kind === 'party' || principal.kind === 'agent') && principal.grants === undefined && orm) {
      principal = { ...principal, grants: await heldGrants(orm, principal.subject) };
    }
    if (principal.teams === undefined && orm && hasTeamMembers(orm)) {
      const teams = await teamsOf(orm, [principal.subject]);
      if (teams.length > 0) principal = { ...principal, teams };
    }
    // Nobody is calling here to say whether the subscriber is a guest (#1360).
    return orm ? withStanding(orm, principal) : principal;
  }

  /** Whether caller, as who, may see an occurrence about subject: authorizeSubject's answer, or the subject's row read through subjects (db, a transaction, when given) as who. */
  private async subjectVisible(caller: string, subject: McpEventSubject, who: McpEventCaller | undefined, db?: object): Promise<boolean> {
    if (this.options.authorizeSubject) return this.options.authorizeSubject(caller, subject, who);
    if (subject.subjectTable === '' || !this.options.subjects) return true;
    return readsSubjectAs(db ?? this.options.subjects, who?.principal ?? null, subject);
  }

  /** Deletes every event's occurrences past their retention, never a tenant's newest, of every tenant; how many it deleted. */
  async prune(): Promise<number> {
    const nowMs = this.now();
    // A tenant-scoped log is swept for every tenant under the bypass.
    const scope: McpTenantScope | undefined = this.lTenant !== undefined ? { bypass: true } : undefined;
    let pruned = 0;
    for (const name of this.defs.keys()) {
      for (const step of this.retentionSteps(name, nowMs)) {
        if ('sql' in step) pruned += (await this.sql.query(step.sql, step.values, scope)).changes;
      }
    }
    return pruned;
  }

  async poll(caller: string, req: McpEventPollRequest, who?: McpEventCaller): Promise<McpEventPollResult> {
    this.requireEvent(caller, req.name, 'poll', who);
    // The caller's tenant's log alone (#1166).
    const tenantId = this.tenantOf(this.lTenant, this.log.table, currentTenant());
    const args = req.arguments ?? {};
    const { max, min } = await this.bounds(tenantId);
    if (req.cursor === null || req.cursor === undefined) {
      return { events: [], cursor: String(max) };
    }
    const afterSeq = parseCursor(req.cursor);
    const truncated = min !== undefined && afterSeq > 0 && afterSeq < min - 1;
    const limit = req.limit !== undefined && req.limit > 0 ? req.limit : 100;
    const matched: McpEventOccurrence[] = [];
    let from = afterSeq;
    scan: while (matched.length < limit) {
      const rows = await this.after(req.name, from, tenantId);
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
    // The tenant of the stream's request, which every read after keeps to
    // (#1166), as a @subscribable stream keeps it (#1121).
    const tenant = currentTenant();
    const tenantId = this.tenantOf(this.lTenant, this.log.table, tenant);
    const inTenant = <T>(fn: () => T): T => (tenant !== undefined ? withTenant(tenant, fn) : fn());
    const args = req.arguments ?? {};
    let lastSeq = req.cursor !== null && req.cursor !== undefined ? parseCursor(req.cursor) : (await this.bounds(tenantId)).max;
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
        const rows = await this.after(req.name, lastSeq, tenantId);
        for (const row of rows) {
          if (signal?.aborted) return;
          lastSeq = row.seq;
          if (!(await inTenant(() => this.visible(caller, row, args, who)))) continue;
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
    // The subscriber's tenant, the request's (#1166): its subscription,
    // and the cursor of its tenant's log.
    const tenant = currentTenant();
    const tenantId = this.tenantOf(this.sTenant, this.subs.table, tenant);
    const logTenantId = this.tenantOf(this.lTenant, this.log.table, tenant);
    const own = ownTenant(this.sTenant, tenantId);
    const effectiveTtl = Math.min(requestedTtl, maxTtl);
    const nowMs = this.now();
    const expiresAtMs = nowMs + effectiveTtl * 1000;
    const id = newUuid();
    const secret = await this.keys.seal({ table: this.subs.type, field: 'secret', row: id }, req.secret);
    const { max } = await this.bounds(logTenantId);
    const s = this.s;
    const pg = this.sql.dialect === 'postgres';
    const cast = (type: string) => (pg ? `?::${type}` : '?');
    await this.sql.query(
      `INSERT INTO ${this.st} (${s.id}, ${s.callerSubject}, ${s.eventName}, ${s.filterJson}, ${s.callbackUrl}, ${s.secret}, ${s.expiresAt}, ${s.lastSeq}, ${s.createdAt}, ${s.updatedAt}${own.column}) ` +
        `VALUES (${cast('uuid')}, ?, ?, ${cast('jsonb')}, ?, ?, ${cast('timestamptz')}, ${cast('bigint')}, ${cast('timestamptz')}, ${cast('timestamptz')}${own.column ? `, ${cast('uuid')}` : ''})`,
      [id, JSON.stringify(mcpEventSubscriberOf(caller, who?.principal ?? null)), req.name, jsonText(req.arguments ?? {}), req.callbackUrl, secret, timestampOf(expiresAtMs), max, timestampOf(nowMs), timestampOf(nowMs), ...own.values],
      scopeOf(tenantId)
    );
    return { subscriptionId: wireId(SUBSCRIPTION_PREFIX, id), expiresAt: timestampOf(expiresAtMs), cursor: String(max) };
  }

  /** Ends caller's subscription. An endpoint registered over REST (#821) is none of an MCP client's, whoever registered it: false. */
  async unsubscribe(caller: string, subscriptionId: string): Promise<McpEventUnsubscribeResult> {
    const key = uuidOfWireId(SUBSCRIPTION_PREFIX, subscriptionId);
    if (key === undefined || !this.subs) return { unsubscribed: false };
    // A subscription of the caller's tenant alone (#1166).
    const tenantId = this.tenantOf(this.sTenant, this.subs.table, currentTenant());
    const own = ownTenant(this.sTenant, tenantId);
    const s = this.s;
    const pg = this.sql.dialect === 'postgres';
    const mine = webhookEndpointColumns(this.subs) ? ` AND NOT ${s.endpoint}` : '';
    const found = await this.sql.query(`SELECT ${s.callerSubject} FROM ${this.st} WHERE ${s.id} = ${pg ? '?::uuid' : '?'}${mine}${own.and}`, [key, ...own.values], scopeOf(tenantId));
    const row = found.rows[0];
    // The caller who subscribed, as the endpoint names it, removes it.
    if (!row || subscriberOf(String(row[this.subs.columns.callerSubject])).caller !== caller) return { unsubscribed: false };
    const deleted = await this.sql.query(`DELETE FROM ${this.st} WHERE ${s.id} = ${pg ? '?::uuid' : '?'}${own.and}`, [key, ...own.values], scopeOf(tenantId));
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

  /** The newest seq the log (the tenant's, of a tenant-scoped log) holds, 0 for none, and the oldest, undefined for none. */
  private async bounds(tenantId: string | undefined): Promise<{ readonly max: number; readonly min?: number }> {
    const l = this.l;
    const own = ownTenant(this.lTenant, tenantId);
    const found = await this.sql.query(`SELECT (SELECT ${l.seq} FROM ${this.lt}${own.where} ORDER BY ${l.seq} DESC LIMIT 1) AS max_seq, (SELECT ${l.seq} FROM ${this.lt}${own.where} ORDER BY ${l.seq} LIMIT 1) AS min_seq`, [...own.values, ...own.values], scopeOf(tenantId));
    const row = found.rows[0];
    const max = row?.max_seq;
    if (max === null || max === undefined) return { max: 0 };
    return { max: numberOf(max), min: numberOf(row!.min_seq) };
  }

  /** A page of the event's occurrences past seq (the tenant's, of a tenant-scoped log), in order. */
  private async after(name: string, seq: number, tenantId: string | undefined): Promise<LogRow[]> {
    const l = this.l;
    const own = ownTenant(this.lTenant, tenantId);
    const found = await this.sql.query(
      `SELECT ${l.seq}, ${l.eventId}, ${l.name}, ${l.subjectTable}, ${l.subjectKey}, CAST(${l.payloadJson} AS TEXT) AS ${l.payloadJson}, ${l.createdAt} FROM ${this.lt} WHERE ${l.name} = ? AND ${l.seq} > ?${own.and} ORDER BY ${l.seq} LIMIT ?`,
      [name, seq, ...own.values, this.pageSize],
      scopeOf(tenantId)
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

  /**
   * The deletes of a publish of name: its occurrences past retention, and
   * every one past maxRetainedEvents; never the newest. Of a tenant-scoped
   * log, those of tenantId's log, or, with none (prune, under the bypass),
   * of each tenant's, never its newest.
   */
  private retentionSteps(name: string, nowMs: number, dialect: 'postgres' | 'sqlite' = this.sql.dialect, tenantId?: string): McpSqlStep[] {
    const l = this.l;
    const pg = dialect === 'postgres';
    const cast = (type: string) => (pg ? `?::${type}` : '?');
    const t = this.lTenant;
    const own = ownTenant(t, tenantId);
    // The newest seq of the log, of the tenant's log, or of each row's tenant's.
    const newest =
      t === undefined
        ? `(SELECT ${l.seq} FROM ${this.lt} ORDER BY ${l.seq} DESC LIMIT 1)`
        : tenantId !== undefined
          ? `(SELECT ${l.seq} FROM ${this.lt} WHERE ${t} = ? ORDER BY ${l.seq} DESC LIMIT 1)`
          : `(SELECT latest.${l.seq} FROM ${this.lt} latest WHERE latest.${t} = ${this.lt}.${t} ORDER BY latest.${l.seq} DESC LIMIT 1)`;
    const retention = perEvent(this.options.retentionSeconds, name, DEFAULT_MCP_EVENT_RETENTION_SECONDS);
    const steps: McpSqlStep[] = [
      {
        sql: `DELETE FROM ${this.lt} WHERE ${l.name} = ? AND ${l.createdAt} < ${cast('timestamptz')}${own.and} AND ${l.seq} < ${newest}`,
        values: [name, timestampOf(nowMs - retention * 1000), ...own.values, ...own.values],
      },
    ];
    const max = this.options.maxRetainedEvents;
    if (max !== undefined && max > 0) {
      steps.push({ sql: `DELETE FROM ${this.lt} WHERE ${l.seq} <= ${newest} - ?${own.and}`, values: [...own.values, max, ...own.values] as SqlValue[] });
    }
    return steps;
  }
}

/** columns, a table's names by member, each quoted. */
export function quoted<T extends object>(columns: T): Record<keyof T, string> {
  return Object.fromEntries(Object.entries(columns).map(([member, name]) => [member, quote(name as string)])) as Record<keyof T, string>;
}

function perEvent(value: PerMcpEvent<number> | undefined, name: string, fallback: number): number {
  if (value === undefined) return fallback;
  if (typeof value === 'number') return value;
  return Object.hasOwn(value, name) ? value[name]! : fallback;
}

/**
 * Who a webhook subscription is for (#1106), which its callerSubject holds
 * as JSON, as the Go runtime's EventSubscriber: the caller as the endpoint
 * names it, which events/unsubscribe matches; the principal's subject and
 * kind (user, party, agent), absent for no principal; and the permissions
 * it held when it subscribed. A fan-out checks the event and the
 * occurrence's row against them.
 */
export interface McpEventSubscriber {
  readonly caller: string;
  readonly subject?: string;
  readonly kind?: string;
  readonly permissions: readonly string[];
}

/** The principal a webhook subscriber is now (SqlMcpEventStoreOptions.subscriberPrincipal). */
export type McpEventSubscriberLookup = (subscriber: McpEventSubscriber) => Principal | null | Promise<Principal | null>;

/**
 * How a server looks a webhook subscriber up: the implementation's
 * mcpEventSubscriberPrincipal export, when it has one, made with deps, and
 * fallback otherwise (identityEventSubscriberPrincipal for an API that
 * signs its users in with the identity runtime), as mcpTaskPrincipalOf
 * looks a task's subject up.
 */
export async function mcpEventSubscriberPrincipalOf<D>(implementation: object, deps: D, fallback?: McpEventSubscriberLookup): Promise<McpEventSubscriberLookup | undefined> {
  const own = (implementation as { mcpEventSubscriberPrincipal?: unknown }).mcpEventSubscriberPrincipal;
  if (own === undefined) return fallback;
  if (typeof own !== 'function') throw new Error('the implementation exports mcpEventSubscriberPrincipal, which is no function (deps) => (subscriber) => principal');
  const made: unknown = await (own as (deps: D) => unknown)(deps);
  if (typeof made !== 'function') throw new Error("the implementation's mcpEventSubscriberPrincipal(deps) answered no function (subscriber) => principal");
  return made as McpEventSubscriberLookup;
}

/** The subscriber caller is, with principal, as events/subscribe records it. */
export function mcpEventSubscriberOf(caller: string, principal: Principal | null): McpEventSubscriber {
  if (!principal || principal.subject === '') return { caller, permissions: [] };
  return { caller, subject: principal.subject, kind: principal.kind ?? 'user', permissions: [...principal.permissions] };
}

/**
 * A subscription's callerSubject read back: the JSON of a subscriber, or,
 * as a row written before it was, the caller alone, with no permissions.
 */
function subscriberOf(recorded: string): McpEventSubscriber {
  if (recorded.trimStart().startsWith('{')) {
    try {
      const parsed = JSON.parse(recorded) as Partial<McpEventSubscriber>;
      if (typeof parsed.caller === 'string' && parsed.caller !== '') {
        return {
          caller: parsed.caller,
          ...(typeof parsed.subject === 'string' && parsed.subject !== '' ? { subject: parsed.subject } : {}),
          ...(typeof parsed.kind === 'string' && parsed.kind !== '' ? { kind: parsed.kind } : {}),
          permissions: Array.isArray(parsed.permissions) ? parsed.permissions.filter((p): p is string => typeof p === 'string') : [],
        };
      }
    } catch {
      // Not a subscriber's JSON: the caller alone.
    }
  }
  return { caller: recorded, permissions: [] };
}

/**
 * recorded, what a subscriber subscribed with, as current, the principal
 * it is now, narrows it: a user holds the permissions both hold, a party
 * or an agent run those it subscribed with (the Go runtime keeps them),
 * and each holds current's grants and teams. recorded alone without
 * current.
 */
function narrowSubscriber(recorded: Principal, current: Principal | null): Principal {
  if (!current) return recorded;
  const user = recorded.kind === undefined || recorded.kind === 'user';
  return {
    ...recorded,
    permissions: user ? intersectPermissions(recorded.permissions, current.permissions) : recorded.permissions,
    ...(current.grants !== undefined ? { grants: current.grants } : {}),
    ...(current.teams !== undefined ? { teams: current.teams } : {}),
    ...(current.guest ? { guest: true } : {}),
  };
}

/** The grants holder holds now in orm (its @accessGrants), each with its role's reach; none without the table. */
async function heldGrants(orm: object, holder: string): Promise<readonly GrantReach[]> {
  try {
    return (await partyPrincipal(orm, { table: '', key: holder })).grants;
  } catch {
    return [];
  }
}

/** The principal a subscriber recorded: its subject, kind and permissions; none for no subject. */
function subscriberPrincipal(sub: McpEventSubscriber): Principal | null {
  if (sub.subject === undefined) return null;
  return { subject: sub.subject, permissions: sub.permissions, ...(sub.kind !== undefined ? { kind: sub.kind as NonNullable<Principal['kind']> } : {}) };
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

/**
 * An MCP event a database @event is (@mcpEvents(Table) @mcpEvent({ event })):
 * the MCP event's name, the @event's table (its type's name) and kind,
 * and the projection of the table's row, as the system reads it, into
 * the MCP event's data; the row as it is unless set.
 */
export interface McpEventSource {
  readonly name: string;
  readonly table: string;
  readonly kind: string;
  readonly project?: (row: Readonly<Record<string, unknown>>) => unknown;
}

export interface McpEventBridgeOptions {
  /** Reads the event's row as the system in tx, null when it is gone; through tx.asSystem()'s repository of the table by default. */
  readonly record?: (tx: QueueQueryable, table: string, key: string) => Promise<Readonly<Record<string, unknown>> | null>;
}

/**
 * The notifier's onRouted for store (#1106), as the Go runtime's
 * EventBridge: an event of a table and kind sources name is written into
 * the log as each MCP event it is, in the routing transaction. The bridge
 * reads the event's row as the system and projects it into each one's
 * data; a row that is gone writes nothing. The occurrence's subject is
 * the row, and its eventId is mcpEventRowId of the event's id, "/" and the
 * MCP event's name, so a routing step that runs again writes it once.
 */
export function mcpEventBridge(store: SqlMcpEventStore, sources: readonly McpEventSource[], options: McpEventBridgeOptions = {}): (tx: QueueQueryable, event: McpRaisedEvent) => Promise<void> {
  const record = options.record ?? systemRecord;
  return async (tx, event) => {
    if (event.table === undefined || !event.key) return;
    const matched = sources.filter(source => source.table === event.table && source.kind === event.kind);
    if (matched.length === 0) return;
    const row = await record(tx, event.table, event.key);
    if (row === null) return;
    for (const source of matched) {
      await store.publishIn(tx, source.name, source.project ? source.project(row) : row, {
        eventId: await mcpEventRowId(`${event.id}/${source.name}`),
        timestamp: timestampOf(event.at),
        subjectTable: event.table,
        subjectKey: event.key,
      });
    }
  };
}

/** The row key of table, read as the system through db's repository of the table: db.asSystem(), an ORM or its transaction. */
async function systemRecord(db: object, table: string, key: string): Promise<Readonly<Record<string, unknown>> | null> {
  const system = (db as { asSystem?: () => object }).asSystem?.();
  if (!system) throw new Error(`mcp: the event bridge reads the row of ${table} as the system, which its transaction cannot act as`);
  const repository = Object.values(system).find(
    (value): value is SubjectRepository =>
      typeof value === 'object' && value !== null && typeof (value as SubjectRepository).findOne === 'function' && (value as SubjectRepository).def?.name === table
  );
  if (!repository) throw new Error(`mcp: the event bridge finds no repository of ${table}`);
  return ((await repository.findOne({ [repository.def.key]: { eq: key } })) as Readonly<Record<string, unknown>> | null) ?? null;
}
