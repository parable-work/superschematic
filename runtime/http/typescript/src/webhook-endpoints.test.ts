import { afterAll, afterEach, describe, expect, test } from 'bun:test';
import type { Principal } from './auth.js';
import type { SqlDatabase } from './d1.js';
import { parseWebFieldKeys } from './fieldcrypt-web.js';
import { DEFAULT_MCP_EVENT_SUBSCRIPTION_TABLE, WebhookEndpoints, isDeadLetter, mcpWebhookDeliverer, webhookEndpointOperation, type McpEventDefinition, type McpPgPool, type WebhookEndpointCaller } from './mcp.js';
import { mcpSqlOf } from './mcp-sql.js';
import { MCP_TEST_FIELD_KEYS, mcpStoreBackends } from './mcp-sql.testing.js';
import type { RequestContext } from './operation.js';
import { HttpProblem } from './problem.js';
import { queueWakeKey, setProcessQueueWaker } from './queue-wake.js';
import { uuidToDb } from './uuid.js';
import { ENDPOINTS_TABLE, deliveriesQueue, freshWithEndpoints } from './webhook-endpoints.testing.js';

/*
What webhook_endpoints_parity.json (#821), whose runner is
webhook-endpoints-parity.test.ts, does not state: requests at once, how a
secret is held, the wake of the queue's worker, a page that ends between two
rows of one millisecond, and what the service refuses to be built from.
*/

const backends = await mcpStoreBackends('endpoint_unit');
afterAll(() => Promise.all(backends.map(backend => backend.close())));
afterEach(() => setProcessQueueWaker(undefined));

const opened = {
  name: 'ticket.opened',
  description: 'A ticket was opened.',
  deliveryModes: ['poll', 'webhook'],
  inputSchema: { type: 'object', properties: {} },
  payloadSchema: { type: 'object' },
} as unknown as McpEventDefinition;

const who = (subject: string, permissions: string[] = []): WebhookEndpointCaller => ({ principal: { subject, permissions } as Principal, caller: JSON.stringify([subject, null]) });
const ada = who('ada');

const page = { limit: 50 };
const url = 'https://hooks.example.com/tickets?token=t0ps3cret';

function serviceOver(db: McpPgPool | SqlDatabase, options: { readonly now?: () => number } = {}): WebhookEndpoints {
  return new WebhookEndpoints(db, { definitions: [opened], subscriptionTable: ENDPOINTS_TABLE, deliveries: deliveriesQueue(), fieldKeys: MCP_TEST_FIELD_KEYS, managePermission: 'webhooks.manage', ...options });
}

async function refusal(run: Promise<unknown>): Promise<string> {
  const error = await run.then(
    () => undefined,
    (thrown: unknown) => thrown
  );
  if (!(error instanceof HttpProblem)) throw new Error(`no refusal: ${String(error)}`);
  return `${error.status} ${error.message}`;
}

for (const backend of backends) {
  describe(`webhook endpoints on ${backend.name}`, () => {
    test('of rotations at once, the last two secrets sign and no rotation is lost', async () => {
      const db = await freshWithEndpoints(backend);
      const service = serviceOver(db);
      const { endpoint, secret } = await service.createWebhookEndpoint(ada, { event: opened.name, url });
      const rotated = await Promise.all([1, 2, 3].map(() => service.rotateWebhookEndpointSecret(ada, endpoint.id)));
      const made = rotated.map(each => each.secret);
      expect(new Set([secret, ...made]).size).toBe(4);

      const keys = parseWebFieldKeys(MCP_TEST_FIELD_KEYS);
      const row = (await mcpSqlOf(db).query('SELECT secret, previous_secret FROM mcp_event_subscription', [])).rows[0]!;
      const open = async (field: string, sealed: unknown) => keys.open({ table: ENDPOINTS_TABLE.type, field, row: uuidToDb(endpoint.id) }, String(sealed));
      const current = await open('secret', row.secret);
      const previous = await open('previousSecret', row.previous_secret);
      // Each follows the one before it: were a rotation not held to the
      // secret it read, two of them would name the first as the previous one.
      expect(made).toContain(current);
      expect(made).toContain(previous);
      expect(previous).not.toBe(current);
      // Neither is in the row as it is.
      for (const text of [secret, ...made]) expect(JSON.stringify(row)).not.toContain(text);
    });

    test('of two requests that send a dead delivery again, one does', async () => {
      const db = await freshWithEndpoints(backend);
      const service = serviceOver(db);
      const { endpoint } = await service.createWebhookEndpoint(ada, { event: opened.name, url });
      const delivery = await service.testWebhookEndpoint(ada, endpoint.id);
      await mcpSqlOf(db).query("UPDATE mcp_event_delivery_queue SET state = 'dead', attempts = 2", []);
      const outcomes = await Promise.all([1, 2].map(() => service.redeliverWebhookDelivery(ada, endpoint.id, delivery.id).then(sent => `${sent.state} ${sent.attempts}`, (error: Error) => error.message)));
      expect(outcomes.sort()).toEqual(['The delivery is waiting to be sent', 'waiting 0']);
    });

    test("a delivery sent again wakes the queue's worker, as a test does", async () => {
      const db = await freshWithEndpoints(backend);
      const service = serviceOver(db);
      const { endpoint } = await service.createWebhookEndpoint(ada, { event: opened.name, url });
      const woken: string[] = [];
      setProcessQueueWaker({ enqueued: async (queue: string) => void woken.push(queue) } as never);
      const key = queueWakeKey('app-db', 'McpEventDelivery');
      const delivery = await service.testWebhookEndpoint(ada, endpoint.id);
      expect(woken).toEqual([key]);
      await mcpSqlOf(db).query("UPDATE mcp_event_delivery_queue SET state = 'dead'", []);
      await service.redeliverWebhookDelivery(ada, endpoint.id, delivery.id);
      expect(woken).toEqual([key, key]);
      await mcpSqlOf(db).query("UPDATE mcp_event_delivery_queue SET state = 'done'", []);
      const copy = await service.redeliverWebhookDelivery(ada, endpoint.id, delivery.id);
      expect(woken).toEqual([key, key, key]);
      expect(copy.id).not.toBe(delivery.id);
      expect(copy.eventId).toBe(delivery.eventId);
    });

    test('pages lose no row that shares its millisecond with the last of a page', async () => {
      const db = await freshWithEndpoints(backend);
      const service = serviceOver(db);
      const { endpoint } = await service.createWebhookEndpoint(ada, { event: opened.name, url });
      const sent = [];
      for (let i = 0; i < 5; i++) sent.push(await service.testWebhookEndpoint(ada, endpoint.id));
      // Postgres keeps the microseconds a JavaScript date drops; SQLite's text has none.
      for (const [i, each] of sent.entries()) {
        const at = backend.name === 'sqlite' ? '2026-08-01T09:00:00.123Z' : `2026-08-01T09:00:00.12345${i}Z`;
        await mcpSqlOf(db).query('UPDATE mcp_event_delivery_queue SET created_at = ? WHERE id = ?', [at, uuidToDb(each.id)]);
      }
      const seen: string[] = [];
      let cursor: string | undefined;
      do {
        const answer = await service.listWebhookDeliveries(ada, endpoint.id, { limit: 2, ...(cursor !== undefined ? { cursor } : {}) });
        seen.push(...answer.items.map(item => item.id));
        cursor = answer.next ?? undefined;
      } while (cursor !== undefined);
      expect(seen.length).toBe(5);
      expect(new Set(seen)).toEqual(new Set(sent.map(each => each.id)));
    });

    test("a failure's text holds no path and no query of the target, whatever its words", async () => {
      const db = await freshWithEndpoints(backend);
      const service = serviceOver(db);
      const target = 'https://hooks.example.com/?token=t0ps3cret';
      const { endpoint } = await service.createWebhookEndpoint(ada, { event: opened.name, url: target });
      await service.testWebhookEndpoint(ada, endpoint.id);
      const row = (await mcpSqlOf(db).query('SELECT id, subscription_id, event_id FROM mcp_event_delivery_queue', [])).rows[0]!;
      const deliverer = mcpWebhookDeliverer({
        db,
        deliveries: deliveriesQueue(),
        subscriptionTable: ENDPOINTS_TABLE,
        fieldKeys: MCP_TEST_FIELD_KEYS,
        post: async () => {
          throw new Error(`could not reach ${target} (GET /?token=t0ps3cret)`);
        },
      } as never);
      const message = { subscriptionId: String(row.subscription_id), eventId: String(row.event_id), eventName: 'webhook.test', payloadJson: {}, cursor: '0' };
      const error = await deliverer.handle({ id: String(row.id), token: 't', attempt: 1, message } as never).then(
        () => undefined,
        (thrown: unknown) => thrown as Error
      );
      expect(isDeadLetter(error)).toBe(false);
      expect(error!.message).toContain('https://hooks.example.com');
      expect(error!.message).not.toContain('t0ps3cret');
    });

    test('an endpoint is found by either form of its id, and an id that is none is not found', async () => {
      const service = serviceOver(await freshWithEndpoints(backend));
      const { endpoint } = await service.createWebhookEndpoint(ada, { event: opened.name, url });
      expect((await service.getWebhookEndpoint(ada, uuidToDb(endpoint.id))).id).toBe(endpoint.id);
      for (const id of ['', 'x', "' OR 1=1 --"]) expect(await refusal(service.getWebhookEndpoint(ada, id))).toBe('404 WebhookEndpoint not found');
      expect(await refusal(service.getWebhookEndpoint(who('sam'), endpoint.id))).toBe('404 WebhookEndpoint not found');
      expect(await refusal(service.getWebhookDelivery(ada, endpoint.id, 'x'))).toBe('404 WebhookDelivery not found');
    });
  });
}

describe('webhook endpoints', () => {
  test('are not served over a table that holds none, nor a queue that is no deliveries queue', async () => {
    const db = await backends[0]!.fresh();
    const options = { definitions: [opened], deliveries: deliveriesQueue(), fieldKeys: MCP_TEST_FIELD_KEYS };
    expect(() => new WebhookEndpoints(db, { ...options, subscriptionTable: DEFAULT_MCP_EVENT_SUBSCRIPTION_TABLE })).toThrow('{ endpoints: true }');
    expect(() => new WebhookEndpoints(db, { ...options, subscriptionTable: ENDPOINTS_TABLE, deliveries: { ...deliveriesQueue(), fields: [] } })).toThrow('has no field subscriptionId');
  });

  test('the route passes on its caller, and a list with no page is a fault of the router', async () => {
    const service = serviceOver(await freshWithEndpoints(backends[0]!));
    const ctx = { principal: ada.principal, serviceCaller: null } as unknown as RequestContext;
    const made = (await webhookEndpointOperation(service, 'createWebhookEndpoint', ctx, { path: {}, query: {}, input: { event: opened.name, url } })) as { endpoint: { id: string } };
    expect(await webhookEndpointOperation(service, 'listWebhookEndpoints', ctx, { path: {}, query: {} }, page)).toMatchObject({ items: [{ id: made.endpoint.id }], next: null });
    expect(await refusal(webhookEndpointOperation(service, 'listWebhookEndpoints', ctx, { path: {}, query: {} }))).toStartWith('500 ');
    expect(await refusal(webhookEndpointOperation(service, 'getWebhookEndpoint', { principal: null, serviceCaller: null } as unknown as RequestContext, { path: { endpointId: made.endpoint.id }, query: {} }))).toStartWith('401 ');
  });
});
