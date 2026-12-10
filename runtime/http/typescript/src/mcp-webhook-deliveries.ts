import type { SqlDatabase } from './d1.js';
import { parseWebFieldKeys, type FieldKeys, type FieldKeyringLike } from './fieldcrypt-web.js';
import { DEFAULT_MCP_EVENT_SUBSCRIPTION_TABLE, type McpEventDeliveryMessage, type McpEventSubscriptionTable } from './mcp-events-sql.js';
import { signStandardWebhook } from './mcp-events.js';
import { millisOf, mcpSqlOf, numberOf, quote, timestampOf, uuidText, wireId, type McpPgPool, type McpSql } from './mcp-sql.js';
import { postWebhook, WebhookRefusal, type McpWebhookPolicy, type WebhookPost, type WebhookResolver, type WebhookResponse } from './mcp-webhook-policy.js';
import { DeadLetter, type QueueDefinition } from './queue-core.js';
import { NoTenantError, currentTenant } from './tenancy.js';

/*
The worker of a @queue() @mcpEvents("deliveries") queue (SEP-3415,
#1106): each message is one occurrence for one webhook subscription, which
a publish enqueued (mcp-events-sql.ts). The deliverer reads the
subscription, opens its signing secret with the database's field keys, as
the repositories open an Encrypted field (D85), signs the message's
payloadJson, the occurrence and its subscriptionId (McpWebhookBody), by
Standard Webhooks (webhook-id evt_ and the event's hex, webhook-timestamp,
webhook-signature) and POSTs it with postWebhook under the webhook target
policy, which checks every address the name resolves to before it connects.
The rules are the Go runtime's (WebhookDeliveries).

A 2xx answer delivers the occurrence: the subscription's lastSeq moves up
to its cursor, and its updatedAt to now. A network error, a timeout, 408,
429 and 5xx are transient, and so is a secret the keys cannot open now:
the handler throws, and the queue retries the message after its backoff
until its retries are spent, when it is dead. Any other answer, a target
the policy refuses and a secret that cannot sign are permanent: the
handler throws a DeadLetter, and the worker makes the message dead at once. A subscription whose
deliveries died maxDeadLetters times since its last delivered occurrence
(the dead messages whose cursor is past its lastSeq) is disabled: its
expiresAt becomes now, so no publish fans out to it again; events/unsubscribe
still removes it. A message of a subscription that is gone or expired is
dropped.

Of tenant-scoped subscriptions (tenancy.defaultScoped, #1166), a delivery
is its tenant's: the worker runs it in the tenant of its message, which a
publish wrote in the occurrence's tenant, and every statement here keeps
to that tenant and, on Postgres, runs with app.tenant_id set. A delivery
with no tenant is refused (NoTenantError), and the queue retries it.
*/

/** How long a POST may take before it is abandoned, as a transient failure. */
export const DEFAULT_MCP_WEBHOOK_TIMEOUT_MS = 10_000;

/** How many deliveries of a subscription die, with none delivered between, before it is disabled. */
export const DEFAULT_MCP_WEBHOOK_MAX_DEAD_LETTERS = 3;

/** A subscription as a delivery reads it. */
export interface McpWebhookTarget {
  readonly callbackUrl: string;
  /** The signing secret, opened. */
  readonly secret: string;
  readonly expiresAtMs: number;
  readonly lastSeq: number;
}

export interface McpWebhookDelivererOptions {
  /** The database the subscriptions and the deliveries queue are in. */
  readonly db: McpPgPool | SqlDatabase | McpSql;
  /** The @mcpEvents("deliveries") queue's definition: its table, retries and the columns of its fields. */
  readonly deliveries: QueueDefinition<any, any>;
  /** The subscriptions' names; McpEventSubscription's by default. */
  readonly subscriptionTable?: McpEventSubscriptionTable;
  /** The keys the subscriptions' secrets are sealed with (outputs.sql.encryption, D85). */
  readonly fieldKeys: FieldKeys;
  /** The webhook target policy (loadWebhookPolicy at start); the default policy unless set. */
  readonly policy?: McpWebhookPolicy;
  /** How long a POST may take; DEFAULT_MCP_WEBHOOK_TIMEOUT_MS by default. */
  readonly timeoutMs?: number;
  /** How many deaths with no delivery between disable a subscription; DEFAULT_MCP_WEBHOOK_MAX_DEAD_LETTERS by default. */
  readonly maxDeadLetters?: number;
  /** Resolves a callback's host name; the system's resolver by default, for a test. */
  readonly resolve?: WebhookResolver;
  /** Sends the POST; postWebhook by default, for a test. */
  readonly post?: (url: string, post: WebhookPost, policy: McpWebhookPolicy) => Promise<WebhookResponse>;
  readonly now?: () => number;
}

/** A claimed delivery: its attempt, from 1, and its message. */
export interface McpWebhookDeliveryClaim {
  readonly attempt: number;
  readonly message: McpEventDeliveryMessage;
}

/** What a worker of the deliveries queue hands each claim to. */
export interface McpWebhookDeliverer {
  handle(claim: McpWebhookDeliveryClaim, signal?: AbortSignal): Promise<void>;
}

/** The handler of a @queue() @mcpEvents("deliveries") queue's messages. */
export function mcpWebhookDeliverer(options: McpWebhookDelivererOptions): McpWebhookDeliverer {
  const sql = mcpSqlOf(options.db);
  const subs = options.subscriptionTable ?? DEFAULT_MCP_EVENT_SUBSCRIPTION_TABLE;
  const st = quote(subs.table);
  const c = Object.fromEntries(Object.entries(subs.columns).map(([member, name]) => [member, quote(name)])) as Record<keyof McpEventSubscriptionTable['columns'], string>;
  const keys: FieldKeyringLike = parseWebFieldKeys(options.fieldKeys);
  const now = options.now ?? (() => Date.now());
  const policy = options.policy ?? {};
  const timeoutMs = Math.max(1, options.timeoutMs ?? DEFAULT_MCP_WEBHOOK_TIMEOUT_MS);
  const maxDeadLetters = Math.max(1, options.maxDeadLetters ?? DEFAULT_MCP_WEBHOOK_MAX_DEAD_LETTERS);
  const post = options.post ?? ((url, body, p) => postWebhook(url, body, p, options.resolve ? { resolve: options.resolve } : {}));
  const pg = sql.dialect === 'postgres';
  const cast = (type: string) => (pg ? `?::${type}` : '?');
  const columnOf = (member: string): string => {
    const field = options.deliveries.fields.find(f => f.name === member);
    if (!field) throw new Error(`mcp: the deliveries queue ${options.deliveries.name} has no field ${member}`);
    return field.column;
  };
  const queueSubscription = columnOf('subscriptionId');
  const queueCursor = columnOf('cursor');
  const tenantColumn = subs.tenant !== undefined ? quote(subs.tenant) : undefined;

  /** The tenant of the delivery the worker runs: its condition on the subscriptions, the queue's, and the scope its statements run in. */
  const tenantOf = () => {
    if (tenantColumn === undefined && !options.deliveries.tenantScoped) return { and: '', queueAnd: '', values: [], queueValues: [], scope: undefined };
    const tenant = currentTenant();
    if (tenant === undefined) throw new NoTenantError(`mcp: a delivery of ${options.deliveries.table} is a tenant's, and the worker runs it in none`);
    const id = tenant.tenantId;
    return {
      and: tenantColumn !== undefined ? ` AND ${tenantColumn} = ?` : '',
      values: tenantColumn !== undefined ? [id] : [],
      queueAnd: options.deliveries.tenantScoped ? ' AND "tenant_id" = ?' : '',
      queueValues: options.deliveries.tenantScoped ? [id] : [],
      scope: { tenantId: id },
    };
  };

  // The subscription, unless it is gone or expired; its secret opened.
  const load = async (id: string): Promise<McpWebhookTarget | undefined> => {
    const own = tenantOf();
    const found = await sql.query(`SELECT ${c.callbackUrl}, ${c.secret}, ${c.expiresAt}, ${c.lastSeq} FROM ${st} WHERE ${c.id} = ${cast('uuid')}${own.and}`, [id, ...own.values], own.scope);
    const row = found.rows[0];
    const n = subs.columns;
    if (!row || millisOf(row[n.expiresAt]) <= now()) return undefined;
    let secret: string;
    try {
      secret = await keys.open({ table: subs.type, field: 'secret', row: id }, String(row[n.secret]));
    } catch (error) {
      throw new Error(`open the webhook's signing secret: ${error instanceof Error ? error.message : String(error)}`, { cause: error });
    }
    return { callbackUrl: String(row[n.callbackUrl]), secret, expiresAtMs: millisOf(row[n.expiresAt]), lastSeq: numberOf(row[n.lastSeq]) };
  };

  // The deliveries of the subscription that died since its last delivered
  // occurrence, this one among them, disable it once there are enough.
  const died = async (id: string, target: McpWebhookTarget): Promise<boolean> => {
    const asNumber = pg ? `CAST(${queueCursor} AS BIGINT)` : `CAST(${queueCursor} AS INTEGER)`;
    const own = tenantOf();
    const found = await sql.query(
      `SELECT COUNT(*) AS dead FROM ${options.deliveries.table} WHERE ${queueSubscription} = ${cast('uuid')} AND state = 'dead' AND ${asNumber} > ?${own.queueAnd}`,
      [id, target.lastSeq, ...own.queueValues],
      own.scope
    );
    if (numberOf(found.rows[0]?.dead ?? 0) + 1 < maxDeadLetters) return false;
    await sql.query(
      `UPDATE ${st} SET ${c.expiresAt} = ${cast('timestamptz')}, ${c.updatedAt} = ${cast('timestamptz')} WHERE ${c.id} = ${cast('uuid')}${own.and}`,
      [timestampOf(now()), timestampOf(now()), id, ...own.values],
      own.scope
    );
    return true;
  };

  const deliveries = options.deliveries;
  return {
    async handle(claim) {
      const message = claim.message;
      const id = uuidText(message.subscriptionId);
      const target = await load(id);
      // Unsubscribed, expired or disabled: nothing to deliver to.
      if (!target) return;
      const permanent = async (cause: string, error?: unknown): Promise<never> => {
        const disabled = await died(id, target);
        throw new DeadLetter(`${cause}${disabled ? '; the subscription is disabled' : ''}`, error === undefined ? undefined : { cause: error });
      };
      const body = typeof message.payloadJson === 'string' ? message.payloadJson : JSON.stringify(message.payloadJson ?? null);
      let headers: Awaited<ReturnType<typeof signStandardWebhook>>;
      try {
        headers = await signStandardWebhook(target.secret, wireId('evt_', uuidText(message.eventId)), Math.floor(now() / 1000), body);
      } catch (error) {
        return permanent(`the webhook's signing secret: ${error instanceof Error ? error.message : String(error)}`, error);
      }
      const transient = async (cause: string, error?: unknown): Promise<never> => {
        // The last attempt's failure makes the message dead.
        const disabled = claim.attempt > deliveries.retries ? await died(id, target) : false;
        throw new Error(`${cause}${disabled ? '; the subscription is disabled' : ''}`, error === undefined ? undefined : { cause: error });
      };
      let response: WebhookResponse;
      try {
        response = await post(target.callbackUrl, { headers: { ...headers, 'content-type': 'application/json' }, body, timeoutMs }, policy);
      } catch (error) {
        if (error instanceof WebhookRefusal || (error as { name?: string })?.name === 'WebhookRefusal') {
          return permanent(`the webhook target is refused: ${(error as Error).message}`, error);
        }
        return transient(`the webhook POST failed: ${error instanceof Error ? error.message : String(error)}`, error);
      }
      if (response.status >= 200 && response.status < 300) {
        const seq = Number(message.cursor);
        const own = tenantOf();
        await sql.query(
          `UPDATE ${st} SET ${c.lastSeq} = CASE WHEN ${c.lastSeq} < ${cast('bigint')} THEN ${cast('bigint')} ELSE ${c.lastSeq} END, ${c.updatedAt} = ${cast('timestamptz')} WHERE ${c.id} = ${cast('uuid')}${own.and}`,
          [seq, seq, timestampOf(now()), id, ...own.values],
          own.scope
        );
        return;
      }
      if (response.status === 408 || response.status === 429 || response.status >= 500) {
        return transient(`the webhook endpoint answered ${response.status}`);
      }
      return permanent(`the webhook endpoint answered ${response.status}`);
    },
  };
}
