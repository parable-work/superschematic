import { afterAll, describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { createServer, type IncomingHttpHeaders } from 'node:http';
import type { AddressInfo } from 'node:net';
import { fileURLToPath } from 'node:url';
import { authorize, type Principal } from './auth.js';
import { callerKeyOf } from './caller.js';
import type { SqlDatabase } from './d1.js';
import {
  SqlMcpEventStore,
  WebhookEndpoints,
  isDeadLetter,
  mcpEventAuthorizer,
  mcpWebhookDeliverer,
  signStandardWebhook,
  webhookEndpointOperation,
  type McpEventDefinition,
  type McpPgPool,
  type WebhookEndpointOperationName,
} from './mcp.js';
import { mcpSqlOf, uuidOfWireId, wireId } from './mcp-sql.js';
import { mcpStoreBackends, mcpTenantStoreBackends, MCP_TEST_FIELD_KEYS, type McpStoreBackend, type McpTenantStoreBackend } from './mcp-sql.testing.js';
import { parseWebFieldKeys } from './fieldcrypt-web.js';
import type { RequestContext } from './operation.js';
import { HttpProblem, problemBody } from './problem.js';
import './queue.js';
import { claimsOver } from './queue-orm.js';
import { createTestTenantContext, withTenant } from './tenancy.js';
import { uuidFromDb, uuidToDb } from './uuid.js';
import { ENDPOINTS_TABLE, deliveriesQueue, freshTenantWithEndpoints, freshWithEndpoints } from './webhook-endpoints.testing.js';

/*
webhook_endpoints_parity.json (#821), which the Go and Rust runtimes run too,
on SQLite, and on Postgres when SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL
names one. Its comment states the harness. Its event ids are in the form this
runtime writes, so nothing is mapped.
*/

type Json = null | boolean | number | string | Json[] | { [key: string]: Json };
type Row = Record<string, Json>;

interface Step {
  readonly name?: string;
  readonly at?: string;
  readonly as?: string | null;
  readonly tenant?: string;
  readonly op?: WebhookEndpointOperationName;
  readonly input?: Row;
  readonly want?: Json;
  readonly refused?: Row;
  readonly publish?: string;
  readonly data?: Json;
  readonly eventId?: string;
  readonly to?: string[];
  readonly subscribe?: string;
  readonly unsubscribe?: string;
  readonly rows?: Row[];
  readonly row?: string;
}

interface Delivery {
  readonly name: string;
  readonly at: string;
  readonly endpoint: (Row & { readonly callbackPath: string }) | null;
  readonly others?: Row[];
  readonly delivery: Row;
  readonly answer?: { readonly status?: number; readonly refuses?: boolean };
  readonly signedWith: string[];
  readonly want: { readonly delivery: Row & { readonly lastErrorOmits?: string[] }; readonly endpoint: Row | null };
}

interface Corpus {
  readonly patterns: Readonly<Record<string, string>>;
  readonly requires: string[];
  readonly managePermission: string;
  readonly retries: number;
  readonly disableAfter: number;
  readonly principals: Readonly<Record<string, Principal>>;
  readonly events: readonly (McpEventDefinition & { readonly permissions: string[] })[];
  readonly scenarios: readonly { readonly name: string; readonly tenantScoped?: boolean; readonly steps: readonly Step[] }[];
  readonly signatures: readonly { readonly name: string; readonly secrets: string[]; readonly webhookId: string; readonly timestamp: number; readonly body: string; readonly want: string }[];
  readonly deliveries: readonly Delivery[];
}

const corpus = JSON.parse(readFileSync(fileURLToPath(new URL('../../testdata/webhook_endpoints_parity.json', import.meta.url)), 'utf8')) as Corpus;

const backends: readonly McpStoreBackend[] = await mcpStoreBackends('endpoints');
const tenantBackends: readonly McpTenantStoreBackend[] = await mcpTenantStoreBackends('endpoints');
afterAll(() => Promise.all([...backends, ...tenantBackends].map(backend => backend.close())));

const TIME = new RegExp(corpus.patterns.time!, 'u');
const keys = parseWebFieldKeys(MCP_TEST_FIELD_KEYS);

/** What a scenario has bound: "id:crm" and the like. */
type Bound = Map<string, Json>;

/** The value of a "$kind:name" already bound, and of "$sub:name", which is computed from the id. */
function bound(value: string, names: Bound): Json {
  const [kind, name] = value.slice(1).split(':') as [string, string];
  const held = names.get(kind === 'sub' ? `id:${name}` : `${kind}:${name}`);
  if (held === undefined) throw new Error(`${value} is not bound yet`);
  return kind === 'sub' ? wireId('sub_', String(held)) : held;
}

/** value with every bound name in its place. */
function filled(value: Json, names: Bound): Json {
  if (Array.isArray(value)) return value.map(each => filled(each, names));
  if (typeof value === 'object' && value !== null) return Object.fromEntries(Object.entries(value).map(([key, each]) => [key, filled(each, names)]));
  return typeof value === 'string' && value.startsWith('$') ? bound(value, names) : value;
}

/** want as got has to be, got's own text in the place of each pattern it matches, so toEqual shows what differs. */
function matched(want: Json, got: unknown, names: Bound): unknown {
  if (Array.isArray(want)) return want.map((each, i) => matched(each, Array.isArray(got) ? got[i] : undefined, names));
  if (typeof want === 'object' && want !== null) return Object.fromEntries(Object.entries(want).map(([key, each]) => [key, matched(each, (got as Row | undefined)?.[key], names)]));
  if (typeof want !== 'string') return want;
  if (!want.startsWith('$')) return TIME.test(want) && typeof got === 'string' && TIME.test(got) && Date.parse(want) === Date.parse(got) ? got : want;
  const [kind, name] = want.slice(1).split(':') as [string, string | undefined];
  if (kind === 'sub') return bound(want, names);
  if (typeof got !== 'string' || !new RegExp(corpus.patterns[kind]!, 'u').test(got)) return want;
  if (name === undefined) return got;
  const key = `${kind}:${name}`;
  if (!names.has(key)) names.set(key, got);
  return names.get(key);
}

function check(want: Json, got: unknown, names: Bound): void {
  expect(got).toEqual(matched(want, got, names) as never);
}

/** The columns of a subscriptions row that want names: the secrets opened, JSON parsed. */
async function rowOf(db: McpPgPool | SqlDatabase, admin: ((sql: string, values: readonly unknown[]) => Promise<Record<string, unknown>[]>) | undefined, id: string, members: readonly string[]): Promise<Row | null> {
  const c = ENDPOINTS_TABLE.columns as Readonly<Record<string, string>>;
  const list = members.map(member => `${member === 'filterJson' ? `CAST(${c[member]} AS TEXT)` : `"${c[member]}"`} AS "${member}"`).join(', ');
  const sql = `SELECT ${list || '1'} FROM mcp_event_subscription WHERE id = ?`;
  const row = (admin ? await admin(sql, [uuidToDb(id)]) : (await mcpSqlOf(db).query(sql, [uuidToDb(id)])).rows)[0];
  if (!row) return null;
  const out: Row = {};
  for (const member of members) {
    const value = row[member];
    if (value === null) out[member] = null;
    else if (member === 'secret' || member === 'previousSecret') out[member] = await keys.open({ table: ENDPOINTS_TABLE.type, field: member, row: uuidToDb(id) }, String(value));
    else if (member === 'callerSubject' || member === 'filterJson') out[member] = JSON.parse(String(value)) as Json;
    else if (member === 'endpoint') out[member] = Boolean(value);
    else if (member === 'lastSeq') out[member] = Number(value);
    else out[member] = value instanceof Date ? value.toISOString() : String(value);
  }
  return out;
}

async function putRow(db: McpPgPool | SqlDatabase, table: string, row: Readonly<Record<string, string | number | null>>): Promise<void> {
  const columns = Object.keys(row);
  await mcpSqlOf(db).query(`INSERT INTO ${table} (${columns.map(c => `"${c}"`).join(', ')}) VALUES (${columns.map(() => '?').join(', ')})`, Object.values(row));
}

const requirements = Object.fromEntries(corpus.events.map(event => [event.name, { required: true, permissions: event.permissions }]));

async function runScenario(steps: readonly Step[], backend: McpStoreBackend | McpTenantStoreBackend, tenantScoped: boolean): Promise<void> {
  const db = tenantScoped ? await freshTenantWithEndpoints(backend as McpTenantStoreBackend) : await freshWithEndpoints(backend);
  const admin = tenantScoped ? (backend as McpTenantStoreBackend).admin : undefined;
  const tenant = tenantScoped ? { tenant: 'tenant_id' } : {};
  let clock = 0;
  const now = () => clock;
  const subscriptionTable = { ...ENDPOINTS_TABLE, ...tenant };
  const log = { table: 'mcp_event_log', ...tenant, columns: { id: 'id', seq: 'seq', eventId: 'event_id', name: 'name', subjectTable: 'subject_table', subjectKey: 'subject_key', payloadJson: 'payload_json', createdAt: 'created_at' } };
  const shared = { definitions: corpus.events, log, subscriptionTable, deliveries: deliveriesQueue({ retries: corpus.retries, tenantScoped }), fieldKeys: MCP_TEST_FIELD_KEYS, authorizeEvent: mcpEventAuthorizer(requirements), now };
  const store = new SqlMcpEventStore(db, shared);
  const service = new WebhookEndpoints(db, { ...shared, managePermission: corpus.managePermission });
  const names: Bound = new Map();
  const queued = async () => {
    const sql = 'SELECT id, subscription_id FROM mcp_event_delivery_queue';
    return new Map((admin ? await admin(sql) : (await mcpSqlOf(db).query(sql, [])).rows).map(row => [String(row.id), uuidFromDb(row.subscription_id)]));
  };

  for (const [i, step] of steps.entries()) {
    const run = async () => {
      if (step.at !== undefined) clock = Date.parse(step.at);
      const principal = step.as === undefined || step.as === null ? null : corpus.principals[step.as]!;
      const caller = callerKeyOf({ principal, serviceCaller: null } as unknown as RequestContext);
      const input = filled(step.input ?? {}, names) as Row;
      if (step.op !== undefined) {
        const { endpointId, deliveryId, all, state, cursor, limit, ...body } = input;
        const operation = async () => {
          authorize(principal, { public: false, required: true, permissions: corpus.requires });
          return webhookEndpointOperation(
            service,
            step.op!,
            { principal, serviceCaller: null } as unknown as RequestContext,
            { path: { endpointId, deliveryId }, query: { all, state }, input: body },
            { limit: (limit as number | undefined) ?? 50, ...(cursor !== undefined ? { cursor: String(cursor) } : {}) }
          );
        };
        if (step.refused === undefined) return check(step.want!, JSON.parse(JSON.stringify(await operation())), names);
        const refusal = await operation().then(
          answer => ({ answered: answer }),
          (error: unknown) => {
            if (!(error instanceof HttpProblem)) throw error;
            const { status, code, detail, errors } = problemBody(error, 'r');
            return { status, code, detail, ...(errors !== undefined ? { errors } : {}) };
          }
        );
        return check(step.refused, refusal, names);
      }
      if (step.publish !== undefined) {
        const before = await queued();
        await store.publish(step.publish, step.data, step.eventId !== undefined ? { eventId: step.eventId } : {});
        const after = await queued();
        return expect([...after].filter(([id]) => !before.has(id)).map(([, to]) => to).sort()).toEqual((filled(step.to!, names) as string[]).sort());
      }
      if (step.subscribe !== undefined) {
        const answer = await store.subscribe(caller, input as never, { principal });
        names.set(`id:${step.subscribe}`, uuidFromDb(uuidOfWireId('sub_', answer.subscriptionId)));
        return;
      }
      if (step.unsubscribe !== undefined) return check(step.want!, await store.unsubscribe(caller, String(filled(step.unsubscribe, names))), names);
      if (step.rows !== undefined) {
        for (const row of filled(step.rows, names) as Row[]) {
          await putRow(db, 'mcp_event_delivery_queue', {
            id: uuidToDb(row.id),
            subscription_id: uuidToDb(row.endpointId),
            event_id: uuidOfWireId('evt_', String(row.eventId))!,
            event_name: String(row.eventName),
            payload_json: JSON.stringify(row.payload),
            cursor: String(row.cursor),
            state: String(row.state),
            attempts: Number(row.attempts),
            last_error: row.lastError === undefined ? null : String(row.lastError),
            due_at: String(row.dueAt),
            created_at: String(row.createdAt),
            updated_at: String(row.updatedAt),
          });
        }
        return;
      }
      if (step.row === undefined) throw new Error('a step of no kind');
      const want = step.want as Row | null;
      return check(want, await rowOf(db, admin, String(bound(step.row, names)), Object.keys(want ?? {})), names);
    };
    try {
      await (step.tenant !== undefined ? withTenant(createTestTenantContext(step.tenant), run) : run());
    } catch (error) {
      throw new Error(`step ${i}, ${step.op ?? step.name ?? Object.keys(step).join(' ')}: ${error instanceof Error ? error.message : String(error)}`, { cause: error });
    }
  }
}

describe('webhook endpoints, held to the Go and Rust runtimes', () => {
  for (const scenario of corpus.scenarios) {
    for (const backend of scenario.tenantScoped ? tenantBackends : backends) {
      test(`${scenario.name}, on ${backend.name}`, () => runScenario(scenario.steps, backend, scenario.tenantScoped ?? false));
    }
  }

  for (const signed of corpus.signatures) {
    test(`the signature: ${signed.name}`, async () => {
      const headers = await signStandardWebhook(signed.secrets.length === 1 ? signed.secrets[0]! : signed.secrets, signed.webhookId, signed.timestamp, signed.body);
      expect(headers).toEqual({ 'webhook-id': signed.webhookId, 'webhook-timestamp': String(signed.timestamp), 'webhook-signature': signed.want });
    });
  }
});

const ENDPOINT = '018f0000-0000-7000-8000-0000000000e1';
const SENT = '018f0000-0000-7000-8000-0000000000f1';
/** When a delivery case's row was last changed: before its at. */
const MADE = '2026-08-01T09:00:00.000Z';

/** A receiver on 127.0.0.1 that answers status and records what it is sent, or one that is gone. */
async function receiver(status: number | undefined): Promise<{ readonly port: number; readonly received: { readonly headers: IncomingHttpHeaders; readonly body: string }[]; close(): Promise<void> }> {
  const received: { headers: IncomingHttpHeaders; body: string }[] = [];
  const server = createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on('data', chunk => chunks.push(chunk as Buffer));
    req.on('end', () => {
      received.push({ headers: req.headers, body: Buffer.concat(chunks).toString('utf8') });
      res.statusCode = status ?? 500;
      res.end();
    });
  });
  await new Promise<void>(resolve => server.listen(0, '127.0.0.1', resolve));
  const close = () => new Promise<void>(resolve => void server.close(() => resolve()));
  const { port } = server.address() as AddressInfo;
  if (status === undefined) await close();
  return { port, received, close: status === undefined ? async () => {} : close };
}

async function runDelivery(given: Delivery, backend: McpStoreBackend): Promise<void> {
  const db = await freshWithEndpoints(backend);
  const queue = deliveriesQueue({ retries: corpus.retries });
  const at = given.at;
  const target = await receiver(given.answer?.refuses ? undefined : (given.answer?.status ?? 204));
  try {
    if (given.endpoint) {
      const { callbackPath, secret, previousSecret, previousSecretUntil, disabledAt, disabledReason, expiresAt, lastSeq, endpoint } = given.endpoint;
      const seal = (field: string, value: Json | undefined) => (typeof value === 'string' ? keys.seal({ table: ENDPOINTS_TABLE.type, field, row: ENDPOINT }, value) : null);
      await putRow(db, 'mcp_event_subscription', {
        id: ENDPOINT,
        caller_subject: '{}',
        event_name: 'ticket.changed',
        filter_json: '{}',
        callback_url: `http://127.0.0.1:${target.port}${callbackPath}`,
        secret: await seal('secret', secret),
        previous_secret: await seal('previousSecret', previousSecret),
        previous_secret_until: (previousSecretUntil as string | undefined) ?? null,
        disabled_at: (disabledAt as string | undefined) ?? null,
        disabled_reason: (disabledReason as string | undefined) ?? null,
        expires_at: String(expiresAt),
        last_seq: Number(lastSeq),
        // Before at, so a case that wants $before sees the delivery leave it.
        created_at: MADE,
        updated_at: MADE,
      });
      if (endpoint) await mcpSqlOf(db).query(`UPDATE mcp_event_subscription SET endpoint = ${backend.name === 'sqlite' ? '1' : 'true'}`, []);
    }
    const body = JSON.stringify({ subscriptionId: wireId('sub_', ENDPOINT), eventId: wireId('evt_', SENT), name: given.delivery.eventName, timestamp: at, data: { id: 't1' }, cursor: given.delivery.cursor });
    const message = (id: string, row: Row, updatedAt: string) => ({
      id,
      subscription_id: ENDPOINT,
      event_id: SENT,
      event_name: String(row.eventName),
      payload_json: body,
      cursor: String(row.cursor),
      state: String(row.state),
      attempts: Number(row.attempts),
      due_at: '2026-01-01T00:00:00.000Z',
      created_at: '2026-01-01T00:00:00.000Z',
      updated_at: updatedAt,
    });
    // Touched after the row was, which a count by the time would take for new deaths.
    const later = new Date(Date.parse(at) + 1000).toISOString();
    for (const other of given.others ?? []) await putRow(db, queue.table, message(crypto.randomUUID(), other, later));
    await putRow(db, queue.table, message(SENT, given.delivery, at));

    const deliverer = mcpWebhookDeliverer({
      db,
      deliveries: queue,
      subscriptionTable: ENDPOINTS_TABLE,
      fieldKeys: MCP_TEST_FIELD_KEYS,
      policy: { allowCidrs: ['127.0.0.1/32'], allowHttp: true },
      maxDeadLetters: corpus.disableAfter,
      now: () => Date.parse(at),
    });
    // As a generated worker takes one: a permanent failure is dead at once.
    const claims = claimsOver(db as never, queue);
    const [claim, ...more] = await claims.claim(5);
    expect(more).toEqual([]);
    try {
      await deliverer.handle(claim!);
      await claims.complete(claim!.id, claim!.token);
    } catch (error) {
      if (isDeadLetter(error)) await claims.bury!(claim!.id, claim!.token, (error as Error).message);
      else await claims.fail(claim!.id, claim!.token, (error as Error).message);
    }

    const left = (await mcpSqlOf(db).query('SELECT state, attempts, last_error FROM mcp_event_delivery_queue WHERE id = ?', [SENT])).rows[0]!;
    const { lastErrorOmits, ...want } = given.want.delivery;
    check(want, { state: left.state, attempts: left.attempts, ...(left.last_error !== null ? { lastError: left.last_error } : {}) }, new Map());
    for (const text of lastErrorOmits ?? []) expect(String(left.last_error)).not.toContain(text);
    check(given.want.endpoint, given.endpoint ? await rowOf(db, undefined, ENDPOINT, Object.keys(given.want.endpoint ?? {})) : null, new Map());

    expect(target.received.length).toBe(given.signedWith.length > 0 && !given.answer?.refuses ? 1 : 0);
    for (const sent of target.received) {
      // The body's text is the database's JSON, whose members Postgres orders.
      const signed = await signStandardWebhook(given.signedWith, wireId('evt_', SENT), Date.parse(at) / 1000, sent.body);
      for (const [name, value] of Object.entries(signed)) expect(sent.headers[name]).toBe(value);
      expect(JSON.parse(sent.body)).toEqual(JSON.parse(body));
    }
  } finally {
    await target.close();
  }
}

describe('what the webhook deliverer does for an endpoint', () => {
  for (const given of corpus.deliveries) {
    for (const backend of backends) {
      test(`${given.name}, on ${backend.name}`, () => runDelivery(given, backend));
    }
  }
});
