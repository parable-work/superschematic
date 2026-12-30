import type { PermissionMatcher, Principal } from './auth.js';
import { hasAnyPermission } from './auth.js';
import { callerKeyOf } from './caller.js';
import type { SqlDatabase, SqlValue } from './d1.js';
import { parseWebFieldKeys, type FieldKeys, type FieldKeyringLike } from './fieldcrypt-web.js';
import {
  DEFAULT_MCP_EVENT_LOG_TABLE,
  EVENT_PREFIX,
  SUBSCRIPTION_PREFIX,
  mcpEventSubscriberOf,
  quoted,
  webhookEndpointColumns,
  type McpEventDeliveryMessage,
  type McpEventLogTable,
  type McpEventSubscriptionTable,
  type McpWebhookBody,
} from './mcp-events-sql.js';
import type { McpEventAuthorizer, McpEventDefinition } from './mcp-events.js';
import { jsonOf, jsonText, mcpSqlOf, millisOf, newUuid, numberOf, ownTenant, quote, scopeOf, timestampOf, wireId, type McpPgPool, type McpSql, type McpSqlResult } from './mcp-sql.js';
import { WebhookRefusal, checkWebhookUrl, type McpWebhookPolicy } from './mcp-webhook-policy.js';
import type { RequestContext } from './operation.js';
import { decodeCursor, pageFromRows, refusedCursor, type Page, type PageRequest } from './page.js';
import { conflict, forbidden, internal, notFound, unauthorized } from './problem.js';
import type { QueueDefinition } from './queue-core.js';
import { queueWakeKey, wakeAfterEnqueue } from './queue-wake.js';
import { memberRefusal, membersRefusal } from './table-routes.js';
import { currentTenant } from './tenancy.js';
import { hyphenateUUID, isHyphenatedUUID, uuidFromDb, uuidValue } from './uuid.js';

/*
Webhook endpoints over REST (#821): the operations of an API's
@webhookEndpointOperations set, with which another system that speaks no MCP
registers a URL for one of the API's events, keeps it with no renewal,
rotates its signing secret, and reads what was sent to it.

An endpoint is a row of the @mcpEvents("subscriptions", { endpoints: true })
table, so everything after its registration is what an MCP client's
subscription has already: a publish fans out to it under the same checks
(mcp-events-sql.ts), its deliveries are messages of the @mcpEvents("deliveries")
queue, and the queue's worker signs and sends them (mcp-webhook-deliveries.ts).
What differs is who ends it. expiresAt stays the fan-out's one test: an
active endpoint's is the year 9999, a disabled one's the time it was
disabled, and no answer shows it.

An endpoint is its owner's, the principal that registered it, and receives
what the owner may read: the row's callerSubject is written as
events/subscribe writes it, and again at each update and each enable. A
caller who holds managePermission stops an endpoint and does not use it: it
lists them all, reads one and its log, disables it and deletes it, and sees
its URL as the origin alone and none of its payloads. Anyone else hears of
no such endpoint, in the words of one that does not exist, and an MCP
client's subscription is none here.

Each write is one statement, whose condition names the state it changes, so
two requests at once do not undo each other, on D1 too, which runs no
transactions. The routes run in a Worker over D1; what sends the deliveries
runs in a container.
*/

/** How long a rotated secret still signs beside the new one when the request does not say: a day (ir.WebhookSecretDefaultOverlapSeconds). */
export const DEFAULT_WEBHOOK_SECRET_OVERLAP_SECONDS = 86400;

/** The event a test delivery names (ir.WebhookTestEvent), which no event of an API may. */
export const WEBHOOK_TEST_EVENT = 'webhook.test';

/** A test's cursor, before every occurrence's, so its death never counts toward disabling the endpoint. */
const TEST_CURSOR = '0';

/** The end of an endpoint that is active: none. */
const NO_END = '9999-12-31T00:00:00.000Z';

const MIN_SECRET_LENGTH = 16;
const SECRET_PREFIX = 'whsec_';
/** Padded base64, as each runtime's signer decodes it. */
const BASE64 = /^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$/u;

const NO_ENDPOINT = 'WebhookEndpoint not found';
const NO_DELIVERY = 'WebhookDelivery not found';
const DISABLED = 'The webhook endpoint is disabled';

/** The operations of a @webhookEndpointOperations set (ir.WebhookEndpointOperationNames), each a method of WebhookEndpoints. */
export type WebhookEndpointOperationName =
  | 'listWebhookEvents'
  | 'createWebhookEndpoint'
  | 'listWebhookEndpoints'
  | 'getWebhookEndpoint'
  | 'updateWebhookEndpoint'
  | 'deleteWebhookEndpoint'
  | 'rotateWebhookEndpointSecret'
  | 'enableWebhookEndpoint'
  | 'disableWebhookEndpoint'
  | 'testWebhookEndpoint'
  | 'listWebhookDeliveries'
  | 'getWebhookDelivery'
  | 'redeliverWebhookDelivery';

/** An event an endpoint may be registered for, as its caller sees it. */
export interface WebhookEvent {
  readonly name: string;
  readonly description?: string;
  /** The JSON Schema of the filter an endpoint may give; absent for an event that takes none. */
  readonly filterSchema?: unknown;
  readonly payloadSchema: unknown;
}

export interface CreateWebhookEndpointInput {
  readonly event: string;
  readonly url: string;
  readonly filter?: unknown;
  readonly description?: string | null;
  readonly secret?: string | null;
}

/** What to change: a member left out stays, and a filter or a description that is null is cleared. */
export interface UpdateWebhookEndpointInput {
  readonly url?: string | null;
  readonly filter?: unknown;
  readonly description?: string | null;
}

export interface RotateWebhookEndpointSecretInput {
  readonly secret?: string | null;
  readonly overlapSeconds?: number | null;
}

export type WebhookEndpointDisabledReason = 'owner' | 'manager' | 'failures';

export interface WebhookEndpoint {
  readonly id: string;
  readonly event: string;
  /** Its origin alone for a caller who does not own it. */
  readonly url: string;
  readonly filter?: unknown;
  readonly description?: string;
  readonly owner: string;
  readonly mine: boolean;
  readonly status: 'active' | 'disabled';
  readonly disabledAt?: string;
  readonly disabledReason?: WebhookEndpointDisabledReason;
  readonly previousSecretUntil?: string;
  readonly createdAt: string;
  readonly updatedAt: string;
}

/** The answer of create and of a rotation, the only two that hold a secret. */
export interface WebhookEndpointSecret {
  readonly endpoint: WebhookEndpoint;
  readonly secret: string;
}

export type WebhookDeliveryState = 'waiting' | 'sending' | 'delivered' | 'dead';

export interface WebhookDelivery {
  readonly id: string;
  readonly endpointId: string;
  readonly event: string;
  readonly eventId: string;
  readonly state: WebhookDeliveryState;
  readonly attempts: number;
  readonly nextAttemptAt?: string;
  readonly lastError?: string;
  readonly test: boolean;
  readonly createdAt: string;
  readonly updatedAt: string;
  /** Only getWebhookDelivery answers it, to the endpoint's owner. */
  readonly payload?: unknown;
}

/** The queue's state of each state a delivery answers. */
const QUEUE_STATES: Readonly<Record<WebhookDeliveryState, string>> = { waiting: 'ready', sending: 'claimed', delivered: 'done', dead: 'dead' };
const DELIVERY_STATES = Object.fromEntries(Object.entries(QUEUE_STATES).map(([state, queue]) => [queue, state])) as Readonly<Record<string, WebhookDeliveryState>>;

/** Who calls an operation: the request's principal, and its caller's key (callerKeyOf), which the row's callerSubject holds. */
export interface WebhookEndpointCaller {
  readonly principal: Principal | null;
  readonly caller: string;
}

export interface WebhookEndpointsOptions {
  /** The API's events, of which those with webhook delivery take an endpoint. */
  readonly definitions: readonly McpEventDefinition[];
  /** The @mcpEvents("subscriptions", { endpoints: true }) table. */
  readonly subscriptionTable: McpEventSubscriptionTable;
  /** The log's names; McpEventLog's by default. */
  readonly log?: McpEventLogTable;
  /** The @mcpEvents("deliveries") queue. */
  readonly deliveries: QueueDefinition<any, any>;
  /** The keys the endpoints' secrets are sealed with (outputs.sql.encryption, D85). */
  readonly fieldKeys: FieldKeys;
  /** The webhook target policy a URL is checked against (loadWebhookPolicy); the default policy unless set. */
  readonly webhookPolicy?: McpWebhookPolicy;
  /** The permission whose holder sees and stops another's endpoint; none by default, and an endpoint is its owner's alone. */
  readonly managePermission?: string;
  /** Decides whether a caller holds managePermission, as it decides a route's permissions. */
  readonly permissionMatcher?: PermissionMatcher;
  /** Whether the caller may see an event at all (mcpEventAuthorizer); every event by default. */
  readonly authorizeEvent?: McpEventAuthorizer;
  readonly now?: () => number;
}

/** A caller who may call the operations: its principal, the owner its endpoints name, and whether it manages others'. */
interface Access extends WebhookEndpointCaller {
  readonly principal: Principal;
  readonly owner: string;
  readonly manages: boolean;
}

interface EndpointRow {
  readonly id: string;
  readonly event: string;
  readonly url: string;
  readonly filter: Readonly<Record<string, unknown>>;
  readonly owner: string;
  readonly description: string | null;
  readonly sealedSecret: string;
  readonly disabledAt: number | null;
  readonly disabledReason: string | null;
  readonly previousSecretUntil: number | null;
  readonly createdAt: number;
  readonly updatedAt: number;
}

/** WebhookEndpoints over db, the database of the API's event store, and the tables that store reads. */
export class WebhookEndpoints {
  private readonly sql: McpSql;
  private readonly options: WebhookEndpointsOptions;
  private readonly events: readonly McpEventDefinition[];
  private readonly keys: FieldKeyringLike;
  private readonly st: string;
  private readonly s: Record<keyof McpEventSubscriptionTable['columns'], string>;
  private readonly sTenant?: string;
  private readonly lt: string;
  private readonly lSeq: string;
  private readonly lTenant?: string;
  /** The deliveries queue's columns, by the message's members. */
  private readonly q: Record<keyof McpEventDeliveryMessage, string>;
  private readonly qTenant?: string;
  private readonly authorizeEvent: McpEventAuthorizer;
  private readonly now: () => number;
  private readonly pg: boolean;

  constructor(db: McpPgPool | SqlDatabase | McpSql, options: WebhookEndpointsOptions) {
    const columns = webhookEndpointColumns(options.subscriptionTable);
    if (!columns) throw new Error(`webhook endpoints: ${options.subscriptionTable.table} holds none; its class is @mcpEvents("subscriptions", { endpoints: true })`);
    this.sql = mcpSqlOf(db);
    this.pg = this.sql.dialect === 'postgres';
    this.options = options;
    this.events = options.definitions.filter(def => def.deliveryModes.includes('webhook'));
    this.keys = parseWebFieldKeys(options.fieldKeys);
    this.st = quote(options.subscriptionTable.table);
    this.s = quoted(columns);
    if (options.subscriptionTable.tenant !== undefined) this.sTenant = quote(options.subscriptionTable.tenant);
    const log = options.log ?? DEFAULT_MCP_EVENT_LOG_TABLE;
    this.lt = quote(log.table);
    this.lSeq = quote(log.columns.seq);
    if (log.tenant !== undefined) this.lTenant = quote(log.tenant);
    const columnOf = (member: keyof McpEventDeliveryMessage): string => {
      const field = options.deliveries.fields.find(f => f.name === member);
      if (!field) throw new Error(`webhook endpoints: the deliveries queue ${options.deliveries.name} has no field ${member}`);
      return field.column;
    };
    this.q = { subscriptionId: columnOf('subscriptionId'), eventId: columnOf('eventId'), eventName: columnOf('eventName'), payloadJson: columnOf('payloadJson'), cursor: columnOf('cursor') };
    if (options.deliveries.tenantScoped) this.qTenant = '"tenant_id"';
    this.authorizeEvent = options.authorizeEvent ?? (() => true);
    this.now = options.now ?? (() => Date.now());
  }

  /** The events with webhook delivery the caller may see. */
  async listWebhookEvents(who: WebhookEndpointCaller): Promise<WebhookEvent[]> {
    const as = this.access(who);
    return this.events
      .filter(def => this.authorizeEvent(as.caller, def, as))
      .map(def => ({
        name: def.name,
        ...(def.description ? { description: def.description } : {}),
        ...(filterKeys(def).length > 0 ? { filterSchema: def.inputSchema } : {}),
        payloadSchema: def.payloadSchema,
      }));
  }

  /** Registers an endpoint for the caller, which is sent what happens from now on, and answers its secret, once. */
  async createWebhookEndpoint(who: WebhookEndpointCaller, input: CreateWebhookEndpointInput): Promise<WebhookEndpointSecret> {
    const as = this.access(who);
    const def = this.events.find(each => each.name === input.event);
    // The same words for an event the caller may not see as for none.
    if (!def || !this.authorizeEvent(as.caller, def, as)) throw refused('event', 'reference', 'names no event the caller may receive');
    this.checkUrl(input.url);
    const filter = filterOf(input.filter, def);
    const secret = secretOf(input.secret);
    const tenantId = this.tenant();
    const id = newUuid();
    const now = this.now();
    const row: EndpointRow = {
      id,
      event: def.name,
      url: input.url,
      filter,
      owner: as.owner,
      description: input.description || null,
      sealedSecret: await this.seal(id, 'secret', secret),
      disabledAt: null,
      disabledReason: null,
      previousSecretUntil: null,
      createdAt: now,
      updatedAt: now,
    };
    const own = ownTenant(this.sTenant, tenantId);
    const s = this.s;
    const values: [string, SqlValue, string?][] = [
      [s.id, id, 'uuid'],
      [s.callerSubject, subscriberText(as)],
      [s.eventName, row.event],
      [s.filterJson, jsonText(filter), 'jsonb'],
      [s.callbackUrl, row.url],
      [s.secret, row.sealedSecret],
      [s.expiresAt, NO_END, 'timestamptz'],
      [s.lastSeq, await this.newestSeq(tenantId), 'bigint'],
      [s.createdAt, timestampOf(now), 'timestamptz'],
      [s.updatedAt, timestampOf(now), 'timestamptz'],
      [s.owner, row.owner],
      [s.description, row.description],
    ];
    await this.write(
      `INSERT INTO ${this.st} (${values.map(([column]) => column).join(', ')}, ${s.endpoint}${own.column}) VALUES (${values.map(([, , type]) => this.cast(type)).join(', ')}, ${this.pg ? 'true' : '1'}${own.column ? `, ${this.cast('uuid')}` : ''})`,
      [...values.map(([, value]) => value), ...own.values],
      tenantId
    );
    return { endpoint: this.view(row, as), secret };
  }

  /** The caller's endpoints, newest first; with all, for a caller who manages them, everyone's of its tenant. */
  async listWebhookEndpoints(who: WebhookEndpointCaller, page: PageRequest, all = false): Promise<Page<WebhookEndpoint>> {
    const as = this.access(who);
    if (all && !as.manages) throw forbidden();
    const tenantId = this.tenant();
    const own = ownTenant(this.sTenant, tenantId);
    const s = this.s;
    const after = this.after(page.cursor, s.createdAt, s.id);
    const found = await this.sql.query(
      `SELECT ${this.endpointFields()} FROM ${this.st} WHERE ${s.endpoint}${all ? '' : ` AND ${s.owner} = ?`}${own.and}${after.and} ORDER BY ${s.createdAt} DESC, ${s.id} DESC LIMIT ?`,
      [...(all ? [] : [as.owner]), ...own.values, ...after.values, page.limit + 1],
      scopeOf(tenantId)
    );
    const { items, next } = pageFromRows(found.rows, page.limit, row => [String(row.position), String(row.id)]);
    return { items: items.map(row => this.view(endpointOf(row), as)), next };
  }

  async getWebhookEndpoint(who: WebhookEndpointCaller, endpointId: string): Promise<WebhookEndpoint> {
    const as = this.access(who);
    return this.view(await this.endpoint(as, endpointId, true), as);
  }

  /** Changes what input names. It is the owner who calls, so what the endpoint may read is what the caller may read now. */
  async updateWebhookEndpoint(who: WebhookEndpointCaller, endpointId: string, input: UpdateWebhookEndpointInput): Promise<WebhookEndpoint> {
    const as = this.access(who);
    const row = await this.endpoint(as, endpointId);
    const s = this.s;
    const set: [string, SqlValue, string?][] = [
      [s.callerSubject, subscriberText(as)],
      [s.updatedAt, timestampOf(this.now()), 'timestamptz'],
    ];
    if (input.url !== undefined) {
      if (input.url === null) throw refused('url', 'required', 'required field');
      this.checkUrl(input.url);
      set.push([s.callbackUrl, input.url]);
    }
    if (input.filter !== undefined) {
      // An event the API serves no more takes no filter.
      const def = this.events.find(each => each.name === row.event);
      set.push([s.filterJson, jsonText(filterOf(input.filter, def)), 'jsonb']);
    }
    if (input.description !== undefined) set.push([s.description, input.description || null]);
    await this.change(row.id, set.map(([column, , type]) => `${column} = ${this.cast(type)}`).join(', '), set.map(([, value]) => value));
    return this.view(await this.endpoint(as, endpointId), as);
  }

  /** Ends the endpoint. The queue's worker drops what still waits for it. */
  async deleteWebhookEndpoint(who: WebhookEndpointCaller, endpointId: string): Promise<boolean> {
    const as = this.access(who);
    const row = await this.endpoint(as, endpointId, true);
    const tenantId = this.tenant();
    const own = ownTenant(this.sTenant, tenantId);
    await this.write(`DELETE FROM ${this.st} WHERE ${this.s.id} = ${this.cast('uuid')} AND ${this.s.endpoint}${own.and}`, [row.id, ...own.values], tenantId);
    return true;
  }

  /** Gives the endpoint a new secret, answered once. The one before still signs beside it for overlapSeconds; the one before that no more. */
  async rotateWebhookEndpointSecret(who: WebhookEndpointCaller, endpointId: string, input: RotateWebhookEndpointSecretInput = {}): Promise<WebhookEndpointSecret> {
    const as = this.access(who);
    const s = this.s;
    let row = await this.endpoint(as, endpointId);
    const secret = secretOf(input.secret);
    const sealed = await this.seal(row.id, 'secret', secret);
    const overlap = Number(input.overlapSeconds ?? DEFAULT_WEBHOOK_SECRET_OVERLAP_SECONDS);
    for (;;) {
      const now = this.now();
      const previous = overlap > 0 ? await this.seal(row.id, 'previousSecret', await this.open(row.id, 'secret', row.sealedSecret)) : null;
      // Held to the secret this one follows: of two rotations at once, the
      // later keeps the earlier's as the previous one, so each caller's
      // secret signs.
      const changed = await this.change(
        row.id,
        `${s.secret} = ?, ${s.previousSecret} = ${this.cast('text')}, ${s.previousSecretUntil} = ${this.cast('timestamptz')}, ${s.updatedAt} = ${this.cast('timestamptz')}`,
        [sealed, previous, previous === null ? null : timestampOf(now + overlap * 1000), timestampOf(now)],
        ` AND ${s.secret} = ?`,
        [row.sealedSecret]
      );
      row = await this.endpoint(as, endpointId);
      if (changed > 0) return { endpoint: this.view(row, as), secret };
    }
  }

  /** Sends the endpoint what happens from now on, not what did while it was disabled. One that is active only reads as the caller now. */
  async enableWebhookEndpoint(who: WebhookEndpointCaller, endpointId: string): Promise<WebhookEndpoint> {
    const as = this.access(who);
    const row = await this.endpoint(as, endpointId);
    const s = this.s;
    const ifDisabled = (column: string, type: string) => `${column} = CASE WHEN ${s.disabledAt} IS NULL THEN ${column} ELSE ${this.cast(type)} END`;
    // lastSeq is the log's newest, so the deliveries that died before count no more.
    await this.change(
      row.id,
      `${s.callerSubject} = ?, ${ifDisabled(s.expiresAt, 'timestamptz')}, ${ifDisabled(s.lastSeq, 'bigint')}, ${ifDisabled(s.updatedAt, 'timestamptz')}, ${s.disabledAt} = NULL, ${s.disabledReason} = NULL`,
      [subscriberText(as), NO_END, await this.newestSeq(this.tenant()), timestampOf(this.now())]
    );
    return this.view(await this.endpoint(as, endpointId), as);
  }

  /** Sends the endpoint nothing more. One that is disabled keeps when it was, and by whom. */
  async disableWebhookEndpoint(who: WebhookEndpointCaller, endpointId: string): Promise<WebhookEndpoint> {
    const as = this.access(who);
    const row = await this.endpoint(as, endpointId, true);
    const s = this.s;
    const now = timestampOf(this.now());
    const time = this.cast('timestamptz');
    const reason: WebhookEndpointDisabledReason = row.owner === as.owner ? 'owner' : 'manager';
    await this.change(row.id, `${s.disabledAt} = ${time}, ${s.disabledReason} = ?, ${s.expiresAt} = ${time}, ${s.updatedAt} = ${time}`, [now, reason, now, now], ` AND ${s.disabledAt} IS NULL`);
    return this.view(await this.endpoint(as, endpointId, true), as);
  }

  /** Queues a delivery of WEBHOOK_TEST_EVENT, whose data is empty. It never counts toward disabling the endpoint. */
  async testWebhookEndpoint(who: WebhookEndpointCaller, endpointId: string): Promise<WebhookDelivery> {
    const as = this.access(who);
    const row = await this.endpoint(as, endpointId);
    if (row.disabledAt !== null) throw conflict(DISABLED);
    const queue = this.options.deliveries;
    const id = newUuid();
    const eventId = newUuid();
    const body: McpWebhookBody = {
      subscriptionId: wireId(SUBSCRIPTION_PREFIX, row.id),
      eventId: wireId(EVENT_PREFIX, eventId),
      name: WEBHOOK_TEST_EVENT,
      timestamp: timestampOf(this.now()),
      data: {},
      cursor: TEST_CURSOR,
    };
    const message: McpEventDeliveryMessage & { readonly id: string } = { id, subscriptionId: row.id, eventId, eventName: body.name, payloadJson: body, cursor: body.cursor };
    // An enqueue answers no key, so the message brings its own.
    const keyed = { ...queue, fields: [{ name: 'id', column: 'id', uuid: true }, ...queue.fields] };
    await this.sql.transaction(tx => tx.enqueue(keyed, message), scopeOf(this.tenant()));
    // On Postgres the enqueue has woken the worker; on SQLite and D1 it does not.
    if (!this.pg) this.wake();
    return this.delivery(row.id, id);
  }

  /** What was, or is to be, sent to the endpoint, newest first, for as long as the queue keeps it. */
  async listWebhookDeliveries(who: WebhookEndpointCaller, endpointId: string, page: PageRequest, state?: WebhookDeliveryState): Promise<Page<WebhookDelivery>> {
    const as = this.access(who);
    const row = await this.endpoint(as, endpointId, true);
    const tenantId = this.tenant();
    const own = ownTenant(this.qTenant, tenantId);
    const after = this.after(page.cursor, 'created_at', 'id');
    const found = await this.sql.query(
      `SELECT ${this.deliveryFields()} FROM ${this.options.deliveries.table} WHERE ${this.q.subscriptionId} = ${this.cast('uuid')}${state === undefined ? '' : ' AND state = ?'}${own.and}${after.and} ORDER BY created_at DESC, id DESC LIMIT ?`,
      [row.id, ...(state === undefined ? [] : [QUEUE_STATES[state]]), ...own.values, ...after.values, page.limit + 1],
      scopeOf(tenantId)
    );
    const { items, next } = pageFromRows(found.rows, page.limit, each => [String(each.position), String(each.id)]);
    return { items: items.map(each => deliveryOf(each)), next };
  }

  /** One delivery, with the body it sends for the endpoint's owner. */
  async getWebhookDelivery(who: WebhookEndpointCaller, endpointId: string, deliveryId: string): Promise<WebhookDelivery> {
    const as = this.access(who);
    const row = await this.endpoint(as, endpointId, true);
    return this.delivery(row.id, deliveryId, row.owner === as.owner);
  }

  /**
   * Sends a delivery again, as it was recorded: a dead one is due at once
   * with its attempts at zero, and a delivered one is copied as a new
   * delivery of the same event, so a receiver knows it by the event's id.
   */
  async redeliverWebhookDelivery(who: WebhookEndpointCaller, endpointId: string, deliveryId: string): Promise<WebhookDelivery> {
    const as = this.access(who);
    const row = await this.endpoint(as, endpointId);
    const sent = await this.delivery(row.id, deliveryId);
    if (row.disabledAt !== null) throw conflict(DISABLED);
    const id = keyOf(sent.id)!;
    const queue = this.options.deliveries;
    const tenantId = this.tenant();
    const own = ownTenant(this.qTenant, tenantId);
    const uuid = this.cast('uuid');
    let changed = 0;
    let answers = id;
    if (sent.state === 'dead') {
      const now = this.pg ? 'now()' : "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')";
      changed = await this.write(
        `UPDATE ${queue.table} SET state = 'ready', attempts = 0, due_at = ${now}, claim_token = NULL, claim_expires_at = NULL, updated_at = ${now} WHERE id = ${uuid} AND state = 'dead'${own.and}`,
        [id, ...own.values],
        tenantId
      );
    } else if (sent.state === 'delivered') {
      answers = newUuid();
      // Copied where it is, so the body is the one that was recorded.
      const columns = [this.q.subscriptionId, this.q.eventId, this.q.eventName, this.q.payloadJson, this.q.cursor, ...(this.qTenant ? [this.qTenant] : [])].join(', ');
      changed = await this.write(`INSERT INTO ${queue.table} (id, ${columns}) SELECT ${uuid}, ${columns} FROM ${queue.table} WHERE id = ${uuid} AND state = 'done'${own.and}`, [answers, id, ...own.values], tenantId);
    }
    if (changed === 0) {
      // It was waiting or being sent, or another request has just sent it again.
      throw conflict((await this.delivery(row.id, deliveryId)).state === 'sending' ? 'The delivery is being sent' : 'The delivery is waiting to be sent');
    }
    this.wake();
    return this.delivery(row.id, answers);
  }

  /** Wakes the worker of the deliveries queue, which sleeps between its ticks. */
  private wake(): void {
    wakeAfterEnqueue(queueWakeKey(this.options.deliveries.database, this.options.deliveries.name));
  }

  /** The caller as the operations know it: 401 for nobody, and 403 for a caller an endpoint cannot belong to. */
  private access(who: WebhookEndpointCaller): Access {
    const principal = who.principal;
    if (!principal) throw unauthorized();
    const kind = principal.kind ?? 'user';
    if (principal.subject === '' || !OWNER_KINDS.has(kind)) throw forbidden('A webhook endpoint belongs to a user, a party or an agent, and this caller is none');
    const manage = this.options.managePermission;
    const manages = manage !== undefined && manage !== '' && (this.options.permissionMatcher ?? hasAnyPermission)(principal.permissions, [manage]);
    return { principal, caller: who.caller, owner: `${kind}:${principal.subject}`, manages };
  }

  /** The tenant the statements name, the request's; undefined for tables of the deployment. */
  private tenant(): string | undefined {
    if (this.sTenant === undefined && this.lTenant === undefined && this.qTenant === undefined) return undefined;
    const tenant = currentTenant();
    if (!tenant) throw forbidden('Tenant context is required');
    return tenant.tenantId;
  }

  /**
   * The endpoint id names, the caller's own, or, for an operation a manager
   * may run (managed), another's: 404 for one the caller may not hear of,
   * and 403 for a manager's call of an operation that uses the endpoint.
   */
  private async endpoint(as: Access, endpointId: string, managed = false): Promise<EndpointRow> {
    const tenantId = this.tenant();
    const own = ownTenant(this.sTenant, tenantId);
    const id = keyOf(endpointId);
    if (id === undefined) throw notFound(NO_ENDPOINT);
    const found = await this.sql.query(`SELECT ${this.endpointFields()} FROM ${this.st} WHERE ${this.s.id} = ${this.cast('uuid')} AND ${this.s.endpoint}${own.and}`, [id, ...own.values], scopeOf(tenantId));
    const row = found.rows[0] && endpointOf(found.rows[0]);
    if (!row || (row.owner !== as.owner && !as.manages)) throw notFound(NO_ENDPOINT);
    if (row.owner !== as.owner && !managed) throw forbidden();
    return row;
  }

  /** The delivery of the endpoint that id names, or the 404. */
  private async delivery(endpoint: string, deliveryId: string, payload = false): Promise<WebhookDelivery> {
    const tenantId = this.tenant();
    const own = ownTenant(this.qTenant, tenantId);
    const id = keyOf(deliveryId);
    if (id === undefined) throw notFound(NO_DELIVERY);
    const body = payload ? `, CAST(${this.q.payloadJson} AS TEXT) AS payload` : '';
    const found = await this.sql.query(
      `SELECT ${this.deliveryFields()}${body} FROM ${this.options.deliveries.table} WHERE id = ${this.cast('uuid')} AND ${this.q.subscriptionId} = ${this.cast('uuid')}${own.and}`,
      [id, endpoint, ...own.values],
      scopeOf(tenantId)
    );
    if (!found.rows[0]) throw notFound(NO_DELIVERY);
    return deliveryOf(found.rows[0]);
  }

  private endpointFields(): string {
    const s = this.s;
    return `${s.id} AS id, ${s.eventName} AS event, ${s.callbackUrl} AS url, CAST(${s.filterJson} AS TEXT) AS filter, ${s.owner} AS owner, ${s.description} AS description, ${s.secret} AS sealed, ${s.disabledAt} AS disabled_at, ${s.disabledReason} AS disabled_reason, ${s.previousSecretUntil} AS previous_until, ${s.createdAt} AS created_at, ${s.updatedAt} AS updated_at, ${this.position(s.createdAt)}`;
  }

  private deliveryFields(): string {
    const q = this.q;
    return `id, ${q.subscriptionId} AS endpoint, ${q.eventId} AS event_id, ${q.eventName} AS event, state, attempts, due_at, last_error, created_at, updated_at, ${this.position('created_at')}`;
  }

  /** createdAt as a cursor holds it: on Postgres to the microsecond, which a JavaScript date drops, so no page ends between two rows of one millisecond and loses the rest. */
  private position(createdAt: string): string {
    return `${this.pg ? `to_char(${createdAt} AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')` : createdAt} AS position`;
  }

  /** The condition of the rows past a cursor, in the order newest first. */
  private after(cursor: string | undefined, createdAt: string, id: string): { readonly and: string; readonly values: SqlValue[] } {
    if (cursor === undefined) return { and: '', values: [] };
    const position = decodeCursor<unknown>(cursor);
    if (!Array.isArray(position) || position.length !== 2 || !isTime(position[0]) || typeof position[1] !== 'string' || !isHyphenatedUUID(position[1])) throw refusedCursor();
    return { and: ` AND (${createdAt}, ${id}) < (${this.cast('timestamptz')}, ${this.cast('uuid')})`, values: [position[0], position[1]] };
  }

  /** The newest seq of the log, or of the tenant's; 0 for an empty one. */
  private async newestSeq(tenantId: string | undefined): Promise<number> {
    const own = ownTenant(this.lTenant, tenantId);
    const found = await this.sql.query(`SELECT MAX(${this.lSeq}) AS newest FROM ${this.lt}${own.where}`, own.values, scopeOf(tenantId));
    return numberOf(found.rows[0]?.newest ?? 0);
  }

  /** Sets set of the endpoint id where condition holds, and answers how many rows that changed. */
  private change(id: string, set: string, values: readonly SqlValue[], condition = '', conditionValues: readonly SqlValue[] = []): Promise<number> {
    const tenantId = this.tenant();
    const own = ownTenant(this.sTenant, tenantId);
    return this.write(`UPDATE ${this.st} SET ${set} WHERE ${this.s.id} = ${this.cast('uuid')} AND ${this.s.endpoint}${condition}${own.and}`, [...values, id, ...conditionValues, ...own.values], tenantId);
  }

  /** Runs a write in a transaction of its own: on a SQLite file, one connection, it waits for the repositories' and does not end with one of theirs. */
  private async write(sql: string, values: readonly SqlValue[], tenantId: string | undefined): Promise<number> {
    const result: McpSqlResult = await this.sql.transaction(tx => tx.query(sql, values), scopeOf(tenantId));
    return result.changes;
  }

  private cast(type?: string): string {
    return this.pg && type !== undefined ? `?::${type}` : '?';
  }

  private seal(row: string, field: string, secret: string): Promise<string> {
    return Promise.resolve(this.keys.seal({ table: this.options.subscriptionTable.type, field, row }, secret));
  }

  private async open(row: string, field: string, sealed: string): Promise<string> {
    return String(await this.keys.open({ table: this.options.subscriptionTable.type, field, row }, sealed));
  }

  private checkUrl(url: string): void {
    try {
      checkWebhookUrl(url, this.options.webhookPolicy);
    } catch (error) {
      if (!(error instanceof WebhookRefusal)) throw error;
      throw refused('url', error.reason, error.message, error);
    }
  }

  private view(row: EndpointRow, as: Access): WebhookEndpoint {
    const mine = row.owner === as.owner;
    return {
      id: uuidFromDb(row.id),
      event: row.event,
      url: mine ? row.url : new URL(row.url).origin,
      ...(Object.keys(row.filter).length > 0 ? { filter: row.filter } : {}),
      ...(row.description !== null ? { description: row.description } : {}),
      owner: row.owner,
      mine,
      status: row.disabledAt === null ? 'active' : 'disabled',
      ...(row.disabledAt !== null ? { disabledAt: timestampOf(row.disabledAt) } : {}),
      ...(row.disabledReason !== null ? { disabledReason: row.disabledReason as WebhookEndpointDisabledReason } : {}),
      ...(row.previousSecretUntil !== null && row.previousSecretUntil > this.now() ? { previousSecretUntil: timestampOf(row.previousSecretUntil) } : {}),
      createdAt: timestampOf(row.createdAt),
      updatedAt: timestampOf(row.updatedAt),
    };
  }
}

/** The kinds of a principal that owns an endpoint, those a fan-out reads rows as. */
const OWNER_KINDS: ReadonlySet<string> = new Set(['user', 'party', 'agent']);

/** The 400 of a member of the body, in the shape the router's own validation has. */
function refused(member: string, validator: string, message: string, cause?: unknown) {
  return memberRefusal(member, validator, message, cause);
}

/** A key of the path, in either form of a UUID, as the database holds it; undefined for text that is none. */
function keyOf(id: string): string | undefined {
  const value = uuidValue(id);
  return value === undefined ? undefined : hyphenateUUID(value);
}

/** The row's callerSubject, as events/subscribe writes it. */
function subscriberText(as: Access): string {
  return JSON.stringify(mcpEventSubscriberOf(as.caller, as.principal));
}

/** What a filter of the event may name. */
function filterKeys(def: McpEventDefinition | undefined): string[] {
  const properties = (def?.inputSchema as { readonly properties?: unknown } | undefined)?.properties;
  return typeof properties === 'object' && properties !== null ? Object.keys(properties) : [];
}

/** The filter a request gives, held to what the event's takes; an empty one for none. */
function filterOf(filter: unknown, def: McpEventDefinition | undefined): Readonly<Record<string, unknown>> {
  if (filter === undefined || filter === null) return {};
  if (typeof filter !== 'object' || Array.isArray(filter)) throw refused('filter', 'type', 'must be an object');
  const takes = filterKeys(def);
  const unknown = Object.keys(filter).filter(key => !takes.includes(key));
  if (unknown.length > 0) throw membersRefusal(unknown.map(key => `filter.${key}`), 'unknown', 'unknown field', undefined);
  return filter as Readonly<Record<string, unknown>>;
}

/** The secret a request gives, held to what the signer reads, or a new one of 32 random bytes. */
function secretOf(given: string | null | undefined): string {
  if (given === undefined || given === null) {
    let bytes = '';
    for (const byte of crypto.getRandomValues(new Uint8Array(32))) bytes += String.fromCharCode(byte);
    return SECRET_PREFIX + btoa(bytes);
  }
  if (given.length < MIN_SECRET_LENGTH) throw refused('secret', 'minLength', `must be at least ${MIN_SECRET_LENGTH} characters`);
  if (given.startsWith(SECRET_PREFIX) && !BASE64.test(given.slice(SECRET_PREFIX.length))) throw refused('secret', 'format', `${SECRET_PREFIX} must be followed by base64`);
  return given;
}

/** Whether value is a time as a cursor holds one, a real one, which the database reads. */
function isTime(value: unknown): value is string {
  if (typeof value !== 'string' || !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,6})?Z$/u.test(value)) return false;
  const at = new Date(value);
  return !Number.isNaN(at.getTime()) && at.toISOString().slice(0, 19) === value.slice(0, 19);
}

function endpointOf(row: Record<string, unknown>): EndpointRow {
  const time = (value: unknown) => (value === null || value === undefined ? null : millisOf(value));
  const text = (value: unknown) => (value === null || value === undefined ? null : String(value));
  return {
    id: String(row.id),
    event: String(row.event),
    url: String(row.url),
    filter: (jsonOf(row.filter) ?? {}) as Readonly<Record<string, unknown>>,
    owner: String(row.owner),
    description: text(row.description),
    sealedSecret: String(row.sealed),
    disabledAt: time(row.disabled_at),
    disabledReason: text(row.disabled_reason),
    previousSecretUntil: time(row.previous_until),
    createdAt: millisOf(row.created_at),
    updatedAt: millisOf(row.updated_at),
  };
}

function deliveryOf(row: Record<string, unknown>): WebhookDelivery {
  const state = DELIVERY_STATES[String(row.state)];
  if (state === undefined) throw internal(`webhook endpoints: a delivery is ${String(row.state)}, which is no state of a queue`);
  return {
    id: uuidFromDb(row.id),
    endpointId: uuidFromDb(row.endpoint),
    event: String(row.event),
    eventId: wireId(EVENT_PREFIX, row.event_id),
    state,
    attempts: numberOf(row.attempts),
    ...(state === 'waiting' ? { nextAttemptAt: timestampOf(millisOf(row.due_at)) } : {}),
    ...(row.last_error !== null && row.last_error !== undefined && row.last_error !== '' ? { lastError: String(row.last_error) } : {}),
    test: String(row.event) === WEBHOOK_TEST_EVENT,
    createdAt: timestampOf(millisOf(row.created_at)),
    updatedAt: timestampOf(millisOf(row.updated_at)),
    ...(row.payload !== undefined ? { payload: jsonOf(row.payload) } : {}),
  };
}

/** A route's request as an operation of the set reads it. */
export interface WebhookEndpointRequest {
  readonly path: Readonly<Record<string, unknown>>;
  readonly query: Readonly<Record<string, unknown>>;
  /** The body, as the operation's input type's parser read it. */
  readonly input?: unknown;
}

/**
 * Runs an operation of a @webhookEndpointOperations set through service as
 * the route's caller, and answers it: what a generated router mounts for
 * each. page is the request's, for the two lists.
 */
export async function webhookEndpointOperation(service: WebhookEndpoints, operation: WebhookEndpointOperationName, ctx: RequestContext, request: WebhookEndpointRequest, page?: PageRequest): Promise<unknown> {
  const who: WebhookEndpointCaller = { principal: ctx.principal, caller: callerKeyOf(ctx) };
  const endpointId = String(request.path.endpointId ?? '');
  const deliveryId = String(request.path.deliveryId ?? '');
  switch (operation) {
    case 'listWebhookEvents':
      return service.listWebhookEvents(who);
    case 'createWebhookEndpoint':
      return service.createWebhookEndpoint(who, request.input as CreateWebhookEndpointInput);
    case 'listWebhookEndpoints':
      return service.listWebhookEndpoints(who, paged(operation, page), request.query.all === true);
    case 'getWebhookEndpoint':
      return service.getWebhookEndpoint(who, endpointId);
    case 'updateWebhookEndpoint':
      return service.updateWebhookEndpoint(who, endpointId, request.input as UpdateWebhookEndpointInput);
    case 'deleteWebhookEndpoint':
      return service.deleteWebhookEndpoint(who, endpointId);
    case 'rotateWebhookEndpointSecret':
      return service.rotateWebhookEndpointSecret(who, endpointId, request.input as RotateWebhookEndpointSecretInput);
    case 'enableWebhookEndpoint':
      return service.enableWebhookEndpoint(who, endpointId);
    case 'disableWebhookEndpoint':
      return service.disableWebhookEndpoint(who, endpointId);
    case 'testWebhookEndpoint':
      return service.testWebhookEndpoint(who, endpointId);
    case 'listWebhookDeliveries':
      return service.listWebhookDeliveries(who, endpointId, paged(operation, page), request.query.state as WebhookDeliveryState | undefined);
    case 'getWebhookDelivery':
      return service.getWebhookDelivery(who, endpointId, deliveryId);
    case 'redeliverWebhookDelivery':
      return service.redeliverWebhookDelivery(who, endpointId, deliveryId);
  }
}

function paged(operation: string, page: PageRequest | undefined): PageRequest {
  if (!page) throw internal(`${operation} answers a page, and its route reads none`);
  return page;
}
