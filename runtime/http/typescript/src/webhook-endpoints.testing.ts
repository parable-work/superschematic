// What the tests of the webhook endpoints share (#821): the columns
// { endpoints: true } adds to the subscriptions, the deliveries queue's
// table and its definition with the statements a worker runs, as sqlgen and
// sqlutil write them for each dialect. tsconfig.json leaves it out of the
// build.
import type { SqlDatabase } from './d1.js';
import { DEFAULT_MCP_EVENT_SUBSCRIPTION_TABLE, type McpEventDeliveryMessage, type McpEventSubscriptionTable } from './mcp-events-sql.js';
import { mcpSqlOf, type McpPgPool } from './mcp-sql.js';
import type { McpStoreBackend, McpTenantStoreBackend } from './mcp-sql.testing.js';
import type { QueueDefinition, QueueStatements } from './queue-core.js';

/** The subscriptions' names, with those of { endpoints: true }. */
export const ENDPOINTS_TABLE: McpEventSubscriptionTable = {
  ...DEFAULT_MCP_EVENT_SUBSCRIPTION_TABLE,
  columns: {
    ...DEFAULT_MCP_EVENT_SUBSCRIPTION_TABLE.columns,
    endpoint: 'endpoint',
    owner: 'owner',
    description: 'description',
    disabledAt: 'disabled_at',
    disabledReason: 'disabled_reason',
    previousSecret: 'previous_secret',
    previousSecretUntil: 'previous_secret_until',
  },
};

const TABLE = 'mcp_event_delivery_queue';
const NOW = "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')";
const UUID =
  "lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))";

const COLUMNS_SQLITE = ['"endpoint" INTEGER DEFAULT 0 NOT NULL', '"owner" TEXT', '"description" TEXT', '"disabled_at" TEXT', '"disabled_reason" TEXT', '"previous_secret" TEXT', '"previous_secret_until" TEXT'];
const COLUMNS_POSTGRES = ['endpoint BOOLEAN DEFAULT false NOT NULL', '"owner" TEXT', 'description TEXT', 'disabled_at TIMESTAMPTZ', 'disabled_reason TEXT', 'previous_secret TEXT', 'previous_secret_until TIMESTAMPTZ'];

const QUEUE_SQLITE = `CREATE TABLE ${TABLE} (
  id TEXT DEFAULT (${UUID}) NOT NULL PRIMARY KEY, subscription_id TEXT NOT NULL, event_id TEXT NOT NULL, event_name TEXT NOT NULL,
  payload_json TEXT NOT NULL, "cursor" TEXT NOT NULL, state TEXT DEFAULT 'ready' NOT NULL, attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TEXT DEFAULT (${NOW}) NOT NULL, claim_expires_at TEXT, claim_token TEXT, last_error TEXT, traceparent TEXT,
  created_at TEXT DEFAULT (${NOW}) NOT NULL, updated_at TEXT DEFAULT (${NOW}) NOT NULL)`;
const QUEUE_POSTGRES = `CREATE TABLE ${TABLE} (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY, subscription_id UUID NOT NULL, event_id UUID NOT NULL, event_name TEXT NOT NULL,
  payload_json JSONB NOT NULL, "cursor" TEXT NOT NULL, state TEXT DEFAULT 'ready' NOT NULL, attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT now() NOT NULL, claim_expires_at TIMESTAMPTZ, claim_token UUID, last_error TEXT, traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT now() NOT NULL, updated_at TIMESTAMPTZ DEFAULT now() NOT NULL)`;

/** A fresh database of backend whose subscriptions take endpoints, with the deliveries queue's table. */
export async function freshWithEndpoints(backend: McpStoreBackend): Promise<McpPgPool | SqlDatabase> {
  const db = await backend.fresh();
  const sqlite = backend.name === 'sqlite';
  for (const column of sqlite ? COLUMNS_SQLITE : COLUMNS_POSTGRES) await mcpSqlOf(db).query(`ALTER TABLE mcp_event_subscription ADD COLUMN ${column}`, []);
  await mcpSqlOf(db).query(sqlite ? QUEUE_SQLITE : QUEUE_POSTGRES, []);
  return db;
}

/** freshWithEndpoints of a tenant-scoped backend. Its SQLite queue table is made again, with the hyphenated default id that sqlgen writes. */
export async function freshTenantWithEndpoints(backend: McpTenantStoreBackend): Promise<McpPgPool | SqlDatabase> {
  const db = await backend.fresh();
  const sqlite = backend.name === 'sqlite';
  for (const column of sqlite ? COLUMNS_SQLITE : COLUMNS_POSTGRES) await backend.admin(`ALTER TABLE mcp_event_subscription ADD COLUMN ${column}`);
  if (sqlite) {
    await backend.admin(`DROP TABLE ${TABLE}`);
    await backend.admin(QUEUE_SQLITE.replace('(\n', '(\n  "tenant_id" TEXT NOT NULL,\n'));
  } else {
    await backend.admin(`ALTER TABLE ${TABLE} ADD COLUMN traceparent TEXT`);
  }
  return db;
}

const fields = [
  { name: 'subscriptionId', column: 'subscription_id', uuid: true },
  { name: 'eventId', column: 'event_id', uuid: true },
  { name: 'eventName', column: 'event_name' },
  { name: 'payloadJson', column: 'payload_json', json: true },
  { name: 'cursor', column: '"cursor"' },
];
const returned = fields.map(f => f.column);

const rest = { extend: '', release: '', prune: '' };
const heldPostgres = "WHERE id = $1::uuid AND claim_token = $2::uuid AND state = 'claimed'";
const POSTGRES: QueueStatements = {
  ...rest,
  insert: `INSERT INTO ${TABLE}`,
  expire: `UPDATE ${TABLE} SET state = 'dead', claim_token = NULL, claim_expires_at = NULL,
  last_error = 'the claim of its last attempt expired before its handler finished', updated_at = now()
WHERE state = 'claimed' AND claim_expires_at <= now() AND attempts > $1`,
  claim: `WITH due AS (
  SELECT id FROM ${TABLE}
  WHERE (state = 'ready' AND due_at <= now()) OR (state = 'claimed' AND claim_expires_at <= now())
  ORDER BY due_at, id
  LIMIT $1
  FOR UPDATE SKIP LOCKED
)
UPDATE ${TABLE} AS q SET state = 'claimed', attempts = q.attempts + 1, claim_token = gen_random_uuid(),
  claim_expires_at = now() + make_interval(secs => $2), updated_at = now()
FROM due WHERE q.id = due.id
RETURNING q.id::text, q.claim_token::text, q.attempts${returned.map(c => `, q.${c}`).join('')}`,
  complete: `UPDATE ${TABLE} SET state = 'done', claim_token = NULL, claim_expires_at = NULL, updated_at = now()\n${heldPostgres}`,
  fail: `UPDATE ${TABLE} SET
  state = CASE WHEN attempts > $3 THEN 'dead' ELSE 'ready' END,
  due_at = CASE WHEN attempts > $3 THEN due_at ELSE now() + make_interval(secs => LEAST($4 * power(2, LEAST(attempts - 1, 40)), $6)) END,
  last_error = $5, claim_token = NULL, claim_expires_at = NULL, updated_at = now()
${heldPostgres}
RETURNING state`,
};

const later = (seconds: string): string => `strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '+' || (${seconds}) || ' seconds')`;
const heldSqlite = "WHERE id = ?1 AND claim_token = ?2 AND state = 'claimed'";
const SQLITE: QueueStatements = {
  ...rest,
  insert: `INSERT INTO ${TABLE}`,
  expire: `UPDATE ${TABLE} SET state = 'dead', claim_token = NULL, claim_expires_at = NULL,
  last_error = 'the claim of its last attempt expired before its handler finished', updated_at = ${NOW}
WHERE state = 'claimed' AND claim_expires_at <= ${NOW} AND attempts > ?1`,
  claim: `UPDATE ${TABLE} SET state = 'claimed', attempts = attempts + 1, claim_token = ${UUID},
  claim_expires_at = ${later('?2')}, updated_at = ${NOW}
WHERE id IN (
  SELECT id FROM ${TABLE}
  WHERE (state = 'ready' AND due_at <= ${NOW}) OR (state = 'claimed' AND claim_expires_at <= ${NOW})
  ORDER BY due_at, id
  LIMIT ?1
)
RETURNING id, claim_token, attempts${returned.map(c => `, ${c}`).join('')}`,
  complete: `UPDATE ${TABLE} SET state = 'done', claim_token = NULL, claim_expires_at = NULL, updated_at = ${NOW}\n${heldSqlite}`,
  fail: `UPDATE ${TABLE} SET
  state = CASE WHEN attempts > ?3 THEN 'dead' ELSE 'ready' END,
  due_at = CASE WHEN attempts > ?3 THEN due_at ELSE ${later('MIN(?4 * (1 << MIN(attempts - 1, 40)), ?6)')} END,
  last_error = ?5, claim_token = NULL, claim_expires_at = NULL, updated_at = ${NOW}
${heldSqlite}
RETURNING state`,
  due: `SELECT 1 FROM ${TABLE}
WHERE (state = 'ready' AND due_at <= ${NOW}) OR (state = 'claimed' AND claim_expires_at <= ${NOW})
LIMIT 1`,
};

/** The @mcpEvents("deliveries") queue, which keeps what it delivered. */
export function deliveriesQueue(options: { readonly retries?: number; readonly tenantScoped?: boolean } = {}): QueueDefinition<McpEventDeliveryMessage> {
  return {
    name: 'McpEventDelivery',
    database: 'app-db',
    table: TABLE,
    retries: options.retries ?? 1,
    backoffSeconds: 60,
    maxBackoffSeconds: 3600,
    leaseSeconds: 30,
    retainSeconds: 3600,
    fields,
    statements: POSTGRES,
    sqliteStatements: SQLITE,
    ...(options.tenantScoped ? { tenantScoped: true } : {}),
  };
}
