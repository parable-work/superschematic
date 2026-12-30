// The webhook endpoints in a Worker over D1 (#821): their routes run in a
// Worker, and what sends the deliveries in a container, since a Worker opens
// no socket to an address it has checked. So this runs what a Worker runs of
// them: an endpoint is registered, its secret sealed with workerd's
// WebCrypto; a publish fans out to it; its owner rotates the secret, reads the
// log, sends a dead delivery and a delivered one again and disables it; and a
// stranger hears of none. Each write is one statement, since D1 holds no
// transaction open: two rotations at once lose neither's secret.
//
// D1 is a stand-in over a Durable Object's SQLite storage, workerd's own
// SQLite, as the d1-orm fixture's is.
import { DurableObject } from 'cloudflare:workers';
import { SqlMcpEventStore, WebhookEndpoints, webhookEndpointOperation, type McpEventDefinition, type McpEventSubscriptionTable, type WebhookEndpointOperationName } from '../../../../dist/mcp.js';
import type { Principal, QueueDefinition, RequestContext } from '../../../../dist/index.js';
import type { SqlDatabase, SqlPreparedStatement, SqlResult, SqlValue } from '../../../../dist/d1.js';

type Row = Record<string, SqlValue>;

export class Database extends DurableObject {
  query(sql: string, values: SqlValue[]): { rows: Row[]; changes: number } {
    const rows = this.ctx.storage.sql.exec(sql, ...(values as never[])).toArray() as Row[];
    const changes = Number((this.ctx.storage.sql.exec('SELECT changes() AS n').one() as { n: number }).n);
    return { rows, changes: /^\s*(INSERT|UPDATE|DELETE)\b/iu.test(sql) ? changes : 0 };
  }

  script(sql: string): number {
    return this.ctx.storage.sql.exec(sql).rowsWritten;
  }

  batch(statements: { sql: string; values: SqlValue[] }[]): { rows: Row[]; changes: number }[] {
    return this.ctx.storage.transactionSync(() => statements.map(({ sql, values }) => this.query(sql, values)));
  }
}

type StandInStatement = SqlPreparedStatement & { readonly sql: string; readonly values: SqlValue[] };

function resultOf<T>({ rows, changes }: { rows: Row[]; changes: number }): SqlResult<T> {
  return { results: rows as T[], success: true, meta: { duration: 0, changes, last_row_id: 0, changed_db: changes > 0 } };
}

function d1Over(object: DurableObjectStub<Database>): SqlDatabase {
  const statement = (sql: string, values: SqlValue[] = []): StandInStatement => {
    const all = async <T>(): Promise<SqlResult<T>> => resultOf<T>(await object.query(sql, values));
    return {
      sql,
      values,
      bind: (...bound: SqlValue[]) => statement(sql, bound.map(value => (typeof value === 'boolean' ? (value ? 1 : 0) : value))),
      all,
      run: all,
      first: (async (column?: string) => {
        const row = (await all<Row>()).results[0];
        if (row === undefined) return null;
        return column === undefined ? row : row[column];
      }) as SqlPreparedStatement['first'],
      raw: (async () => (await all<Row>()).results.map(row => Object.values(row))) as SqlPreparedStatement['raw'],
    };
  };
  return {
    prepare: sql => statement(sql),
    batch: async <T>(statements: readonly SqlPreparedStatement[]) =>
      (await object.batch(statements.map(s => ({ sql: (s as StandInStatement).sql, values: (s as StandInStatement).values })))).map(result => resultOf<T>(result)),
    exec: async sql => ({ count: await object.script(sql), duration: 0 }),
  };
}

const NOW = "(strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))";
const UUID =
  "(lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6))))";

/** The @mcpEvents parts, as the SQLite DDL creates them. */
const CREATE = `CREATE TABLE mcp_event_log (id TEXT NOT NULL PRIMARY KEY, seq INTEGER NOT NULL UNIQUE, event_id TEXT NOT NULL UNIQUE, name TEXT NOT NULL, subject_table TEXT NOT NULL, subject_key TEXT NOT NULL, payload_json TEXT NOT NULL, created_at TEXT DEFAULT ${NOW} NOT NULL);
CREATE TABLE mcp_event_subscription (id TEXT NOT NULL PRIMARY KEY, caller_subject TEXT NOT NULL, event_name TEXT NOT NULL, filter_json TEXT, callback_url TEXT NOT NULL, secret TEXT NOT NULL, expires_at TEXT NOT NULL, last_seq INTEGER DEFAULT 0 NOT NULL, created_at TEXT DEFAULT ${NOW} NOT NULL, updated_at TEXT DEFAULT ${NOW} NOT NULL, endpoint INTEGER DEFAULT 0 NOT NULL, owner TEXT, description TEXT, disabled_at TEXT, disabled_reason TEXT, previous_secret TEXT, previous_secret_until TEXT);
CREATE TABLE mcp_event_delivery_queue (id TEXT DEFAULT ${UUID} NOT NULL PRIMARY KEY, subscription_id TEXT NOT NULL, event_id TEXT NOT NULL, event_name TEXT NOT NULL, payload_json TEXT NOT NULL, "cursor" TEXT NOT NULL, state TEXT DEFAULT 'ready' NOT NULL, attempts INTEGER DEFAULT 0 NOT NULL, due_at TEXT DEFAULT ${NOW} NOT NULL, claim_expires_at TEXT, claim_token TEXT, last_error TEXT, traceparent TEXT, created_at TEXT DEFAULT ${NOW} NOT NULL, updated_at TEXT DEFAULT ${NOW} NOT NULL);`;

const subscriptionTable: McpEventSubscriptionTable = {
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
    endpoint: 'endpoint',
    owner: 'owner',
    description: 'description',
    disabledAt: 'disabled_at',
    disabledReason: 'disabled_reason',
    previousSecret: 'previous_secret',
    previousSecretUntil: 'previous_secret_until',
  },
};

const statements = { insert: 'INSERT INTO mcp_event_delivery_queue', expire: '', claim: '', complete: '', fail: '', extend: '', release: '', prune: '' };
const deliveries: QueueDefinition<any, any> = {
  name: 'McpEventDelivery',
  database: 'tickets-db',
  table: 'mcp_event_delivery_queue',
  retries: 1,
  backoffSeconds: 1,
  maxBackoffSeconds: 1,
  leaseSeconds: 30,
  fields: [
    { name: 'subscriptionId', column: 'subscription_id', uuid: true },
    { name: 'eventId', column: 'event_id', uuid: true },
    { name: 'eventName', column: 'event_name' },
    { name: 'payloadJson', column: 'payload_json', json: true },
    { name: 'cursor', column: '"cursor"' },
  ],
  statements,
  sqliteStatements: statements,
};

const opened = {
  name: 'ticket.opened',
  description: 'A ticket was opened.',
  deliveryModes: ['webhook'],
  inputSchema: { type: 'object', properties: {} },
  payloadSchema: { type: 'object' },
} as unknown as McpEventDefinition;

function expect(what: string, got: unknown, want: unknown): void {
  if (JSON.stringify(got) !== JSON.stringify(want)) throw new Error(`${what}: got ${JSON.stringify(got)}, want ${JSON.stringify(want)}`);
}

export default {
  async test(_controller: unknown, env: { DATABASE: DurableObjectNamespace<Database> }) {
    const db = d1Over(env.DATABASE.get(env.DATABASE.idFromName('tickets')));
    await db.exec(CREATE);
    const shared = { definitions: [opened], subscriptionTable, deliveries, fieldKeys: btoa(String.fromCharCode(...new Uint8Array(32).fill(7))) };
    const store = new SqlMcpEventStore(db, shared);
    const service = new WebhookEndpoints(db, shared);
    const run = async (subject: string, operation: WebhookEndpointOperationName, path: Record<string, string> = {}, input?: unknown): Promise<any> => {
      const ctx = { principal: { subject, permissions: [] } as Principal, serviceCaller: null } as unknown as RequestContext;
      try {
        return await webhookEndpointOperation(service, operation, ctx, { path, query: {}, input }, { limit: 50 });
      } catch (error) {
        return `${(error as { status?: number }).status}: ${(error as Error).message}`;
      }
    };

    const { endpoint, secret } = await run('ada', 'createWebhookEndpoint', {}, { event: 'ticket.opened', url: 'https://hooks.example.com/t' });
    const path = { endpointId: endpoint.id };
    expect('a new endpoint', [endpoint.status, endpoint.owner, endpoint.mine], ['active', 'user:ada', true]);
    const sealed = await db.prepare('SELECT secret FROM mcp_event_subscription').first<string>('secret');
    expect('the secret is sealed', sealed!.includes(secret), false);
    expect("a stranger's read", await run('sam', 'getWebhookEndpoint', path), '404: WebhookEndpoint not found');
    expect("a stranger's list", (await run('sam', 'listWebhookEndpoints')).items, []);

    const [first, second] = await Promise.all([run('ada', 'rotateWebhookEndpointSecret', path, {}), run('ada', 'rotateWebhookEndpointSecret', path, {})]);
    expect('two rotations', new Set([secret, first.secret, second.secret]).size, 3);

    await store.publish('ticket.opened', { id: 't1' });
    const [sent] = (await run('ada', 'listWebhookDeliveries', path)).items;
    expect('the delivery of a publish', [sent.event, sent.state, sent.attempts, sent.test], ['ticket.opened', 'waiting', 0, false]);
    const delivery = { ...path, deliveryId: sent.id };
    const read = await run('ada', 'getWebhookDelivery', delivery);
    expect("the delivery's body", [read.payload.data, read.payload.eventId], [{ id: 't1' }, sent.eventId]);
    expect('one that waits is not sent again', await run('ada', 'redeliverWebhookDelivery', delivery), '409: The delivery is waiting to be sent');

    await db.exec("UPDATE mcp_event_delivery_queue SET state = 'dead', attempts = 2");
    const again = await run('ada', 'redeliverWebhookDelivery', delivery);
    expect('a dead delivery sent again', [again.id, again.state, again.attempts], [sent.id, 'waiting', 0]);
    await db.exec("UPDATE mcp_event_delivery_queue SET state = 'done', attempts = 1");
    const copy = await run('ada', 'redeliverWebhookDelivery', delivery);
    expect('a delivered one sent again', [copy.id === sent.id, copy.eventId, copy.state], [false, sent.eventId, 'waiting']);
    expect("the copy's body", (await run('ada', 'getWebhookDelivery', { ...path, deliveryId: copy.id })).payload, read.payload);

    const test = await run('ada', 'testWebhookEndpoint', path);
    expect('a test', [test.event, test.test, test.state], ['webhook.test', true, 'waiting']);
    expect('a disabling', (await run('ada', 'disableWebhookEndpoint', path)).disabledReason, 'owner');
    expect('a test of a disabled one', await run('ada', 'testWebhookEndpoint', path), '409: The webhook endpoint is disabled');
    await store.publish('ticket.opened', { id: 't2' });
    expect('a disabled one is sent nothing', (await run('ada', 'listWebhookDeliveries', path)).items.length, 3);
    expect('an enabling', (await run('ada', 'enableWebhookEndpoint', path)).status, 'active');
    expect('a deletion', [await run('ada', 'deleteWebhookEndpoint', path), await run('ada', 'getWebhookEndpoint', path)], [true, '404: WebhookEndpoint not found']);
  },
};
