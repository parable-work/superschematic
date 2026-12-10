import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { describe, expect, test } from 'bun:test';
import { Hono } from 'hono';
import pg from 'pg';
import type { Principal } from './auth.js';
import { currentCaller } from './caller.js';
import { mountOperation, requestTenantResolver, type RouterRuntimeOptions } from './hono.js';
import { createLogger } from './logger.js';
import { NoTenantError, currentTenant, tenantMiddleware } from './tenancy.js';
import {
  MultiplexSubscriptionSession,
  multiplexWebSockets,
  type MultiplexOperationEntry,
  type MultiplexServerSocket,
  type MultiplexSocket,
  type MultiplexSocketData,
} from './multiplex.js';
import type { OperationSpec } from './operation.js';
import { forbidden } from './problem.js';
import { createPostgresSubscriptionListener, type PostgresListenClient } from './postgres.js';
import { extractSqliteDmlTables, openSqlite } from './sqlite.js';
import {
  SUBSCRIPTION_NOTIFY_CHANNEL,
  acceptsEventStream,
  attachSqliteSubscriptions,
  behaviorSignalHook,
  canonicalJson,
  createSubscriptionHub,
  extractDeltaItems,
  hashResult,
  matchesWatch,
  parseSubscriptionNotice,
  publishBehaviorSignals,
  subscriptionWatchParams,
  type OperationSubscribable,
  type SubscriptionNotice,
} from './subscribe.js';
import { base62UUID, uuidFromDb, uuidToDb, uuidValue } from './uuid.js';

const postgresUrl = process.env.SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL ?? '';

/** A UUID as Postgres writes it (`<column>::text`), and as a response writes it, in base62. */
function uuidForms(hyphenated: string): { readonly db: string; readonly wire: string } {
  return { db: hyphenated, wire: base62UUID(uuidValue(hyphenated)!) };
}

interface ParsedSseEvent {
  readonly id?: string;
  readonly event: string;
  readonly data: string;
}

class SseReader {
  readonly #reader: ReadableStreamDefaultReader<Uint8Array>;
  readonly #decoder = new TextDecoder();
  #buffer = '';
  readonly #queue: ParsedSseEvent[] = [];
  #done = false;
  #pendingRead: Promise<ReadableStreamReadResult<Uint8Array>> | undefined;

  constructor(response: Response) {
    if (!response.body) throw new Error('Response has no body');
    this.#reader = response.body.getReader();
  }

  #readOnce(): Promise<ReadableStreamReadResult<Uint8Array>> {
    if (!this.#pendingRead) {
      this.#pendingRead = this.#reader.read().finally(() => {
        this.#pendingRead = undefined;
      });
    }
    return this.#pendingRead;
  }

  #drainFrames(): void {
    while (true) {
      const idx = this.#buffer.indexOf('\n\n');
      if (idx === -1) return;
      const raw = this.#buffer.slice(0, idx);
      this.#buffer = this.#buffer.slice(idx + 2);
      let id: string | undefined;
      let event = 'message';
      const dataLines: string[] = [];
      for (const line of raw.split('\n')) {
        if (line.startsWith('id:')) id = line.slice(3).trim();
        else if (line.startsWith('event:')) event = line.slice(6).trim();
        else if (line.startsWith('data:')) dataLines.push(line.slice(5).trimStart());
      }
      if (dataLines.length > 0 || id !== undefined || event !== 'message') {
        this.#queue.push({ ...(id !== undefined ? { id } : {}), event, data: dataLines.join('\n') });
      }
    }
  }

  async next(timeoutMs = 2000): Promise<ParsedSseEvent | null> {
    this.#drainFrames();
    if (this.#queue.length > 0) return this.#queue.shift()!;
    if (this.#done) return null;

    const deadline = Date.now() + timeoutMs;
    while (this.#queue.length === 0) {
      const remaining = deadline - Date.now();
      if (remaining <= 0) throw new Error('Timed out waiting for SSE event');
      const result = await Promise.race([
        this.#readOnce(),
        new Promise<'timeout'>(resolve => setTimeout(() => resolve('timeout'), remaining)),
      ]);
      if (result === 'timeout') throw new Error('Timed out waiting for SSE event');
      if (result.done) {
        this.#done = true;
        this.#drainFrames();
        return this.#queue.shift() ?? null;
      }
      this.#buffer += this.#decoder.decode(result.value, { stream: true });
      this.#drainFrames();
    }
    return this.#queue.shift()!;
  }

  async expectNoEvent(waitMs = 80): Promise<void> {
    this.#drainFrames();
    if (this.#queue.length > 0) {
      throw new Error(`Expected no SSE event, got ${JSON.stringify(this.#queue[0])}`);
    }
    if (this.#done) return;
    const result = await Promise.race([
      this.#readOnce(),
      new Promise<'quiet'>(resolve => setTimeout(() => resolve('quiet'), waitMs)),
    ]);
    if (result === 'quiet') return;
    if (result.done) {
      this.#done = true;
      return;
    }
    this.#buffer += this.#decoder.decode(result.value, { stream: true });
    this.#drainFrames();
    if (this.#queue.length > 0) {
      throw new Error(`Expected no SSE event, got ${JSON.stringify(this.#queue[0])}`);
    }
  }

  async close(): Promise<void> {
    await this.#reader.cancel();
  }
}

function makeSpec(subscribable: OperationSubscribable, overrides: Partial<OperationSpec> = {}): OperationSpec {
  return {
    name: 'getOrder',
    namespace: 'orders',
    method: 'GET',
    path: '/api/teams/{teamId}/orders/{id}',
    pathParams: [
      { name: 'teamId', kind: 'string', required: true },
      { name: 'id', kind: 'string', required: true },
    ],
    queryParams: [],
    bodyParams: [],
    auth: { public: false, required: true, permissions: ['orders.read'] },
    manual: false,
    subscribable,
    ...overrides,
  };
}

describe('subscribe helpers', () => {
  test('hashResult gives the digest the Go and Rust runtimes give', () => {
    expect(hashResult('')).toBe('cbf29ce484222325');
    expect(hashResult('{"name":"Zoë 東京 😀"}')).toBe('21207c99654a9ed9');
  });

  test('extractDeltaItems writes the number cursors the Go and Rust runtimes write', () => {
    const rows = [
      { id: 'a', n: 3.0 },
      { id: 'b', n: 3 },
      { id: 'c', n: 3.5 },
      { id: 'd', n: '2026-01-02T03:04:05Z' },
    ];
    expect(extractDeltaItems(rows, 'n').map((item) => item.cursor)).toEqual([
      '00000000000000000003|a',
      '00000000000000000003|b',
      '000000000000000003.5|c',
      '2026-01-02T03:04:05Z|d',
    ]);
  });

  test('acceptsEventStream negotiates Accept header', () => {
    expect(acceptsEventStream(new Headers({ accept: 'text/event-stream' }))).toBe(true);
    expect(acceptsEventStream(new Headers({ accept: 'application/json, text/event-stream;q=0.8' }))).toBe(true);
    expect(acceptsEventStream(new Headers({ accept: 'text/event-stream;q=0' }))).toBe(false);
    expect(acceptsEventStream(new Headers({ accept: 'application/json' }))).toBe(false);
    expect(acceptsEventStream(new Headers())).toBe(false);
  });

  test('parseSubscriptionNotice parses valid notices and rejects malformed ones', () => {
    expect(parseSubscriptionNotice('{"table":"order","key":"o-1","by":{"customer_id":"u-1","team_id":null}}')).toEqual({
      table: 'order',
      key: 'o-1',
      by: { customer_id: 'u-1', team_id: null },
    });
    expect(parseSubscriptionNotice('not-json')).toBeUndefined();
    expect(parseSubscriptionNotice('{"table":""}')).toBeUndefined();
    expect(parseSubscriptionNotice('{"table":"order","key":123}')).toBeUndefined();
  });

  test('matchesWatch enforces table, key, ANDed param filters, ORed caller filters, and overridePermission', () => {
    const watch = {
      table: 'Order',
      sqlTable: 'order',
      key: 'id',
      by: [
        { column: 'team_id', param: 'teamId' },
        { column: 'customer_id' },
        { column: 'assignee_id' },
      ],
      overridePermission: 'orders.admin',
    };
    const pathParams = { teamId: 't-1', id: 'o-1' };
    const user: Principal = { subject: 'u-1', permissions: ['orders.read'] };
    const admin: Principal = { subject: 'admin-1', permissions: ['orders.read', 'orders.admin'] };

    // Exact match on customer_id.
    expect(matchesWatch({ table: 'order', key: 'o-1', by: { team_id: 't-1', customer_id: 'u-1', assignee_id: 'u-2' } }, watch, pathParams, user)).toBe(true);
    // Exact match on assignee_id (OR across caller filters).
    expect(matchesWatch({ table: 'order', key: 'o-1', by: { team_id: 't-1', customer_id: 'u-2', assignee_id: 'u-1' } }, watch, pathParams, user)).toBe(true);
    // Wrong key.
    expect(matchesWatch({ table: 'order', key: 'o-2', by: { team_id: 't-1', customer_id: 'u-1', assignee_id: 'u-2' } }, watch, pathParams, user)).toBe(false);
    // Wrong parent param (AND).
    expect(matchesWatch({ table: 'order', key: 'o-1', by: { team_id: 't-2', customer_id: 'u-1', assignee_id: 'u-2' } }, watch, pathParams, user)).toBe(false);
    // Caller matches neither customer_id nor assignee_id.
    expect(matchesWatch({ table: 'order', key: 'o-1', by: { team_id: 't-1', customer_id: 'u-2', assignee_id: 'u-3' } }, watch, pathParams, user)).toBe(false);
    // Admin with overridePermission bypasses caller filters (but still respects team_id & key).
    expect(matchesWatch({ table: 'order', key: 'o-1', by: { team_id: 't-1', customer_id: 'u-2', assignee_id: 'u-3' } }, watch, pathParams, admin)).toBe(true);
    expect(matchesWatch({ table: 'order', key: 'o-1', by: { team_id: 't-2', customer_id: 'u-2', assignee_id: 'u-3' } }, watch, pathParams, admin)).toBe(false);
  });
});

describe('a watch on a UUID (#1078)', () => {
  const order = uuidForms('0b6d4e9a-5f3c-4c2e-9a1b-7d8e9f0a1b2c');
  const team = uuidForms('6a1f2e3d-4c5b-4a69-8877-665544332211');
  const customer = uuidForms('f0e1d2c3-b4a5-4968-8776-655443322110');
  const specParams = [
    { name: 'teamId', kind: 'uuid', required: true },
    { name: 'id', kind: 'uuid', required: true },
  ] as const;

  test('subscriptionWatchParams holds a UUID parameter hyphenated and every other as sent', () => {
    expect(subscriptionWatchParams(specParams, { teamId: team.wire, id: order.db })).toEqual({ teamId: team.db, id: order.db });
    expect(subscriptionWatchParams([{ name: 'id', kind: 'string', required: true }], { id: order.wire })).toEqual({ id: order.wire });
    // A value that is no UUID stays as sent: decode refuses the request before it streams.
    expect(subscriptionWatchParams(specParams, { teamId: 'not-a-uuid', id: order.wire })).toEqual({ teamId: 'not-a-uuid', id: order.db });
    expect(subscriptionWatchParams(undefined, { id: order.wire })).toEqual({ id: order.wire });
  });

  test('a notice holding the key and a by column hyphenated wakes the read named in base62', () => {
    const watch = { table: 'Order', sqlTable: 'order', key: 'id', by: [{ column: 'team_id', param: 'teamId' }] };
    const params = subscriptionWatchParams(specParams, { teamId: team.wire, id: order.wire });
    const notice = { table: 'order', key: order.db, by: { team_id: team.db } };
    // The path parameters as the client sent them match no notice.
    expect(matchesWatch(notice, watch, { teamId: team.wire, id: order.wire }, null)).toBe(false);
    expect(matchesWatch(notice, watch, params, null)).toBe(true);
    expect(matchesWatch({ ...notice, key: customer.db }, watch, params, null)).toBe(false);
    expect(matchesWatch({ ...notice, by: { team_id: customer.db } }, watch, params, null)).toBe(false);
  });

  test("behaviorSignalHook hands a row's streams its signal with the key the ORM reports, hyphenated (#1169)", async () => {
    const hub = createSubscriptionHub();
    const heard: SubscriptionNotice[] = [];
    hub.register(['order'], notice => {
      if (notice !== undefined) heard.push(notice);
    });
    const watch = { table: 'Order', sqlTable: 'order', key: 'id' };
    const params = subscriptionWatchParams([{ name: 'id', kind: 'uuid', required: true }], { id: order.wire });
    await behaviorSignalHook(hub)([
      { table: 'order', key: order.db, useId: 'Collaborative', name: 'presence', data: { clientId: 'b-1' }, ephemeral: true },
      { table: 'order', key: order.db, useId: 'Collaborative', name: 'draftCommitted', data: { seq: 1 } },
      // A signal about no row reaches no stream.
      { table: 'order', key: null, useId: 'Collaborative', name: 'draftUpdate', data: {} },
    ]);
    expect(heard.map(notice => notice.signal)).toEqual([
      { useId: 'Collaborative', name: 'presence', data: { clientId: 'b-1' }, ephemeral: true },
      { useId: 'Collaborative', name: 'draftCommitted', data: { seq: 1 } },
    ]);
    for (const notice of heard) {
      expect(notice.origin).toBe(hub.replicaId);
      expect(matchesWatch(notice, watch, params, null)).toBe(true);
    }
    // The key in its wire form would wake no stream.
    expect(matchesWatch({ ...heard[0]!, key: order.wire }, watch, params, null)).toBe(false);
  });

  test("a caller filter on a UUID column matches the caller's base62 subject", () => {
    const watch = { table: 'Order', sqlTable: 'order', by: [{ column: 'customer_id' }] };
    const caller: Principal = { subject: customer.wire, permissions: ['orders.read'] };
    const other: Principal = { subject: team.wire, permissions: ['orders.read'] };
    expect(matchesWatch({ table: 'order', key: order.db, by: { customer_id: customer.db } }, watch, {}, caller)).toBe(true);
    expect(matchesWatch({ table: 'order', key: order.db, by: { customer_id: customer.db } }, watch, {}, other)).toBe(false);
    expect(matchesWatch({ table: 'order', key: order.db, by: { customer_id: null } }, watch, {}, caller)).toBe(false);
    // A text column compares as text: a subject that is no UUID still matches itself only.
    const named: Principal = { subject: 'u-1', permissions: [] };
    expect(matchesWatch({ table: 'order', key: 'o-1', by: { customer_id: 'u-1' } }, watch, {}, named)).toBe(true);
    expect(matchesWatch({ table: 'order', key: 'o-1', by: { customer_id: 'u-2' } }, watch, {}, named)).toBe(false);
  });

  test('a stream opened with the base62 id is woken by the notice the trigger sends', async () => {
    const hub = createSubscriptionHub();
    let state = { id: order.wire, teamId: team.wire, status: 'draft' };
    const app = new Hono();
    mountOperation(
      app,
      makeSpec(
        {
          watches: [{ table: 'Order', sqlTable: 'order', key: 'id', by: [{ column: 'team_id', param: 'teamId' }] }],
          maxStreamsPerCaller: 4,
          minIntervalMs: 0,
          maxLifetimeSeconds: 60,
        },
        { pathParams: specParams }
      ),
      async () => ({ ...state }),
      { subscriptions: hub, authenticate: async () => ({ subject: customer.wire, permissions: ['orders.read'] }) }
    );
    const ac = new AbortController();
    const res = await app.fetch(
      new Request(`http://localhost/api/teams/${team.wire}/orders/${order.wire}`, {
        headers: { accept: 'text/event-stream' },
        signal: ac.signal,
      })
    );
    expect(res.status).toBe(200);
    const sse = new SseReader(res);
    expect(JSON.parse((await sse.next())!.data)).toEqual(state);

    state = { ...state, status: 'paid' };
    hub.notify({ table: 'order', key: order.db, by: { team_id: team.db } });
    const second = await sse.next();
    expect(second?.event).toBe('data');
    expect(JSON.parse(second!.data)).toEqual(state);

    ac.abort();
    await sse.close();
  });

  test('a subscription on the multiplexed socket named by the base62 id is woken too', async () => {
    const hub = createSubscriptionHub();
    const spec = makeSpec(
      {
        watches: [{ table: 'Order', sqlTable: 'order', key: 'id', by: [{ column: 'team_id', param: 'teamId' }] }],
        maxStreamsPerCaller: 4,
        minIntervalMs: 0,
        maxLifetimeSeconds: 60,
      },
      { pathParams: specParams }
    );
    const frames: { type: string; data?: unknown }[] = [];
    const socket: MultiplexSocket = {
      send(data: string) {
        frames.push(JSON.parse(data));
        return true;
      },
      close() {},
    };
    let status = 'draft';
    const headers = new Headers();
    const session = new MultiplexSubscriptionSession({
      socket,
      hub,
      operations: { 'orders.getOrder': { spec, subscribable: spec.subscribable!, run: async () => ({ id: order.wire, status }) } },
      baseContext: {
        requestId: 'req-ws',
        operation: spec,
        method: 'GET',
        path: '/api/subscriptions',
        pathParams: {},
        query: new URLSearchParams(),
        headers,
        raw: new Request('http://localhost/api/subscriptions', { headers }),
        principal: { subject: customer.wire, permissions: ['orders.read'] },
        serviceCaller: null,
        signal: new AbortController().signal,
      },
    });
    await session.handleMessage(JSON.stringify(['SUB', 's1', 'orders.getOrder', { teamId: team.wire, id: order.wire }]));
    expect(frames.map(f => f.type)).toEqual(['snapshot', 'eose']);

    status = 'paid';
    hub.notify({ table: 'order', key: order.db, by: { team_id: team.db } });
    for (let i = 0; i < 50 && frames.length < 3; i++) await new Promise(resolve => setTimeout(resolve, 10));
    expect(frames.map(f => f.type)).toEqual(['snapshot', 'eose', 'snapshot']);
    expect(frames[2]!.data).toEqual({ id: order.wire, status: 'paid' });

    await session.handleMessage(JSON.stringify(['UNSUB', 's1']));
    hub.close();
  });
});

// A table whose trigger notifies as a generated one does (sqlgen's
// notifyPayload: the key and each by column as ::text), LISTEN through the
// runtime's listener, and reads named by the ids a response writes (#1078).
describe.skipIf(!postgresUrl)('a UUID-keyed @subscribable read over Postgres (#1078)', () => {
  test('a write wakes the snapshot read named by its base62 id and the delta read named by its base62 parent', async () => {
    const table = `ticket_1078_${process.pid}`;
    const pool = new pg.Pool({ connectionString: postgresUrl, max: 2 });
    const hub = createSubscriptionHub();
    const listener = createPostgresSubscriptionListener({ url: postgresUrl }, hub, {
      createClient: async () => new pg.Client({ connectionString: postgresUrl }),
    });
    const aborts: AbortController[] = [];
    try {
      await pool.query(`DROP TABLE IF EXISTS ${table}`);
      await pool.query(
        `CREATE TABLE ${table} (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), queue_id uuid NOT NULL, title text NOT NULL, updated_at timestamptz NOT NULL DEFAULT clock_timestamp())`
      );
      const payload = (row: string) =>
        `json_build_object('table', '${table}', 'key', ${row}.id::text, 'by', json_build_object('queue_id', ${row}.queue_id::text))::text`;
      await pool.query(`CREATE OR REPLACE FUNCTION ${table}_notify() RETURNS trigger AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    PERFORM pg_notify('${SUBSCRIPTION_NOTIFY_CHANNEL}', ${payload('OLD')});
  ELSE
    PERFORM pg_notify('${SUBSCRIPTION_NOTIFY_CHANNEL}', ${payload('NEW')});
  END IF;
  RETURN NULL;
END;
$$ LANGUAGE plpgsql`);
      await pool.query(`CREATE TRIGGER ${table}_notify AFTER INSERT OR UPDATE OR DELETE ON ${table} FOR EACH ROW EXECUTE FUNCTION ${table}_notify()`);
      await listener.start();

      const queueId = '6a1f2e3d-4c5b-4a69-8877-665544332211';
      const created = await pool.query(`INSERT INTO ${table} (queue_id, title) VALUES ($1, 'first') RETURNING id`, [queueId]);
      // The ids as a response writes them, which is what a client sends back.
      const ticket = uuidFromDb(created.rows[0].id);
      const queue = uuidFromDb(queueId);
      const view = (row: { id: string; queue_id: string; title: string; updated_at: Date }) => ({
        id: uuidFromDb(row.id),
        queueId: uuidFromDb(row.queue_id),
        title: row.title,
        updatedAt: row.updated_at.toISOString(),
      });
      const limits = { maxStreamsPerCaller: 8, minIntervalMs: 0, maxLifetimeSeconds: 60 };
      const options: RouterRuntimeOptions = {
        subscriptions: hub,
        authenticate: async () => ({ subject: 'user-1', permissions: ['orders.read'] }),
      };
      const app = new Hono();
      mountOperation(
        app,
        makeSpec(
          { watches: [{ table: 'Ticket', sqlTable: table, key: 'id' }], ...limits },
          { name: 'getTicket', path: '/api/tickets/{id}', pathParams: [{ name: 'id', kind: 'uuid', required: true }] }
        ),
        async ctx => view((await pool.query(`SELECT * FROM ${table} WHERE id = $1`, [uuidToDb(ctx.pathParams.id)])).rows[0]),
        options
      );
      mountOperation(
        app,
        makeSpec(
          {
            watches: [{ table: 'Ticket', sqlTable: table, by: [{ column: 'queue_id', param: 'queueId' }] }],
            mode: 'delta',
            cursorField: 'updatedAt',
            ...limits,
          },
          {
            name: 'listQueueTickets',
            path: '/api/queues/{queueId}/tickets',
            pathParams: [{ name: 'queueId', kind: 'uuid', required: true }],
          }
        ),
        async ctx =>
          (await pool.query(`SELECT * FROM ${table} WHERE queue_id = $1 ORDER BY updated_at`, [uuidToDb(ctx.pathParams.queueId)])).rows.map(view),
        options
      );
      const open = async (path: string) => {
        const ac = new AbortController();
        aborts.push(ac);
        const res = await app.fetch(new Request(`http://localhost${path}`, { headers: { accept: 'text/event-stream' }, signal: ac.signal }));
        expect(res.status).toBe(200);
        return new SseReader(res);
      };

      const one = await open(`/api/tickets/${ticket}`);
      expect(JSON.parse((await one.next())!.data)).toMatchObject({ id: ticket, title: 'first' });
      const list = await open(`/api/queues/${queue}/tickets`);
      expect((await list.next())?.event).toBe('item');
      expect((await list.next())?.event).toBe('eose');

      await pool.query(`UPDATE ${table} SET title = 'second', updated_at = clock_timestamp() WHERE id = $1`, [uuidToDb(ticket)]);
      const changed = await one.next();
      expect(changed?.event).toBe('data');
      expect(JSON.parse(changed!.data)).toMatchObject({ id: ticket, title: 'second' });
      const item = await list.next();
      expect(item?.event).toBe('item');
      expect(JSON.parse(item!.data).data).toMatchObject({ id: ticket, queueId: queue, title: 'second' });
    } finally {
      for (const ac of aborts) ac.abort();
      await listener.close();
      await pool.query(`DROP TABLE IF EXISTS ${table}`);
      await pool.query(`DROP FUNCTION IF EXISTS ${table}_notify()`);
      await pool.end();
      hub.close();
    }
  });
});

describe('Hono @subscribable SSE routes', () => {
  test('serves JSON for non-SSE callers and SSE with dedup, watch filtering, and caller context', async () => {
    const hub = createSubscriptionHub();
    let orderState = { id: 'o-1', status: 'draft', total: 100 };
    let runs = 0;
    let seenCaller: string | undefined;

    const app = new Hono();
    const spec = makeSpec({
      watches: [{ table: 'Order', sqlTable: 'order', key: 'id', by: [{ column: 'team_id', param: 'teamId' }] }],
      maxStreamsPerCaller: 4,
      minIntervalMs: 0,
      maxLifetimeSeconds: 60,
    });
    const options: RouterRuntimeOptions = {
      subscriptions: hub,
      authenticate: async () => ({ subject: 'user-1', permissions: ['orders.read'] }),
    };

    mountOperation(
      app,
      spec,
      async () => {
        runs += 1;
        seenCaller = currentCaller();
        // Return keys in varying order to prove canonical JSON dedup works.
        return runs % 2 === 0 ? { total: orderState.total, status: orderState.status, id: orderState.id } : { ...orderState };
      },
      options
    );

    // Non-SSE request returns normal JSON envelope.
    const jsonRes = await app.fetch(new Request('http://localhost/api/teams/t-1/orders/o-1', { headers: { accept: 'application/json' } }));
    expect(jsonRes.status).toBe(200);
    expect(jsonRes.headers.get('content-type')).toContain('application/json');
    const jsonBody = (await jsonRes.json()) as { data: typeof orderState };
    expect(jsonBody.data).toEqual(orderState);
    expect(seenCaller).toBe('user-1');

    // SSE request opens stream and emits initial data event.
    runs = 0;
    const ac = new AbortController();
    const sseRes = await app.fetch(
      new Request('http://localhost/api/teams/t-1/orders/o-1', {
        headers: { accept: 'text/event-stream' },
        signal: ac.signal,
      })
    );
    expect(sseRes.status).toBe(200);
    expect(sseRes.headers.get('content-type')).toContain('text/event-stream');
    expect(hub.openStreamCount('user-1')).toBe(1);

    const sse = new SseReader(sseRes);
    const first = await sse.next();
    expect(first?.event).toBe('data');
    expect(JSON.parse(first!.data)).toEqual(orderState);
    expect(first?.id).toBe(`1:${hashResult(canonicalJson(orderState))}`);
    expect(runs).toBe(1);

    // Unrelated table / key / teamId notices are ignored without running the handler.
    hub.notify({ table: 'other', key: 'o-1' });
    hub.notify({ table: 'order', key: 'o-2', by: { team_id: 't-1' } });
    hub.notify({ table: 'order', key: 'o-1', by: { team_id: 't-2' } });
    await sse.expectNoEvent(60);
    expect(runs).toBe(1);

    // Matching notice with unchanged result re-runs handler, emits nothing!
    hub.notify({ table: 'order', key: 'o-1', by: { team_id: 't-1' } });
    await sse.expectNoEvent(60);
    expect(runs).toBe(2);

    // Matching notice with changed result pushes new data event!
    orderState = { id: 'o-1', status: 'paid', total: 100 };
    hub.notify({ table: 'order', key: 'o-1', by: { team_id: 't-1' } });
    const second = await sse.next();
    expect(second?.event).toBe('data');
    expect(JSON.parse(second!.data)).toEqual(orderState);
    expect(second?.id).toBe(`2:${hashResult(canonicalJson(orderState))}`);

    ac.abort();
    await sse.close();
    expect(hub.openStreamCount('user-1')).toBe(0);
  });

  test('honors Last-Event-ID on reconnect (skips unchanged, emits changed immediately)', async () => {
    const hub = createSubscriptionHub();
    let value = { id: 'o-1', status: 'draft' };

    const app = new Hono();
    mountOperation(
      app,
      makeSpec({
        watches: [{ table: 'Order', sqlTable: 'order' }],
        maxStreamsPerCaller: 4,
        minIntervalMs: 0,
        maxLifetimeSeconds: 60,
      }),
      async () => ({ ...value }),
      {
        subscriptions: hub,
        authenticate: async () => ({ subject: 'user-1', permissions: ['orders.read'] }),
      }
    );

    const hash1 = hashResult(canonicalJson(value));
    const ac1 = new AbortController();
    const res1 = await app.fetch(
      new Request('http://localhost/api/teams/t-1/orders/o-1', {
        headers: { accept: 'text/event-stream', 'last-event-id': `5:${hash1}` },
        signal: ac1.signal,
      })
    );
    const sse1 = new SseReader(res1);
    // Unchanged -> skipped on reconnect.
    await sse1.expectNoEvent(60);

    // Update occurs -> sequence increments from 5 to 6.
    value = { id: 'o-1', status: 'shipped' };
    hub.notify({ table: 'order', key: 'o-1' });
    const ev = await sse1.next();
    expect(ev?.id).toBe(`6:${hashResult(canonicalJson(value))}`);
    expect(JSON.parse(ev!.data)).toEqual(value);
    ac1.abort();
    await sse1.close();

    // Reconnect with stale Last-Event-ID -> emits immediately!
    const ac2 = new AbortController();
    const res2 = await app.fetch(
      new Request('http://localhost/api/teams/t-1/orders/o-1', {
        headers: { accept: 'text/event-stream', 'last-event-id': `5:${hash1}` },
        signal: ac2.signal,
      })
    );
    const sse2 = new SseReader(res2);
    const immediate = await sse2.next();
    expect(immediate?.event).toBe('data');
    expect(immediate?.id).toBe(`6:${hashResult(canonicalJson(value))}`);
    ac2.abort();
    await sse2.close();
  });

  test('coalesces bursts under minIntervalMs', async () => {
    const hub = createSubscriptionHub();
    let count = 0;
    let runs = 0;

    const app = new Hono();
    mountOperation(
      app,
      makeSpec({
        watches: [{ table: 'Order', sqlTable: 'order' }],
        maxStreamsPerCaller: 4,
        minIntervalMs: 80,
        maxLifetimeSeconds: 60,
      }),
      async () => {
        runs += 1;
        return { count };
      },
      {
        subscriptions: hub,
        authenticate: async () => ({ subject: 'user-1', permissions: ['orders.read'] }),
      }
    );

    const ac = new AbortController();
    const res = await app.fetch(
      new Request('http://localhost/api/teams/t-1/orders/o-1', {
        headers: { accept: 'text/event-stream' },
        signal: ac.signal,
      })
    );
    const sse = new SseReader(res);
    expect(JSON.parse((await sse.next())!.data)).toEqual({ count: 0 });

    // Burst 5 rapid updates within minIntervalMs.
    for (let i = 1; i <= 5; i++) {
      count = i;
      hub.notify({ table: 'order', key: 'o-1' });
    }
    const coalesced = await sse.next();
    expect(JSON.parse(coalesced!.data)).toEqual({ count: 5 });
    expect(runs).toBe(2);

    ac.abort();
    await sse.close();
  });

  test('enforces maxStreamsPerCaller with 429 and releases slot on abort', async () => {
    const hub = createSubscriptionHub();
    const app = new Hono();
    mountOperation(
      app,
      makeSpec({
        watches: [{ table: 'Order', sqlTable: 'order' }],
        maxStreamsPerCaller: 2,
        minIntervalMs: 0,
        maxLifetimeSeconds: 60,
      }),
      async () => ({ ok: true }),
      {
        subscriptions: hub,
        authenticate: async () => ({ subject: 'user-1', permissions: ['orders.read'] }),
      }
    );

    const ac1 = new AbortController();
    const ac2 = new AbortController();
    const r1 = await app.fetch(new Request('http://localhost/api/teams/t-1/orders/o-1', { headers: { accept: 'text/event-stream' }, signal: ac1.signal }));
    const r2 = await app.fetch(new Request('http://localhost/api/teams/t-1/orders/o-1', { headers: { accept: 'text/event-stream' }, signal: ac2.signal }));
    expect(r1.status).toBe(200);
    expect(r2.status).toBe(200);
    expect(hub.openStreamCount('user-1')).toBe(2);

    // 3rd concurrent stream is refused with 429.
    const r3 = await app.fetch(new Request('http://localhost/api/teams/t-1/orders/o-1', { headers: { accept: 'text/event-stream' } }));
    expect(r3.status).toBe(429);
    expect(r3.headers.get('content-type')).toContain('application/problem+json');

    // Closing one frees the slot immediately.
    ac1.abort();
    await r1.body?.cancel();
    expect(hub.openStreamCount('user-1')).toBe(1);

    const ac4 = new AbortController();
    const r4 = await app.fetch(new Request('http://localhost/api/teams/t-1/orders/o-1', { headers: { accept: 'text/event-stream' }, signal: ac4.signal }));
    expect(r4.status).toBe(200);

    ac2.abort();
    ac4.abort();
    await r2.body?.cancel();
    await r4.body?.cancel();
    expect(hub.openStreamCount('user-1')).toBe(0);
  });

  test('re-checks auth and permissions on every re-run and terminates with event: error on revocation', async () => {
    const hub = createSubscriptionHub();
    let currentPrincipal: Principal | null = { subject: 'user-1', permissions: ['orders.read'] };
    let status = 'open';

    const app = new Hono();
    mountOperation(
      app,
      makeSpec({
        watches: [{ table: 'Order', sqlTable: 'order' }],
        maxStreamsPerCaller: 4,
        minIntervalMs: 0,
        maxLifetimeSeconds: 60,
      }),
      async () => ({ status }),
      {
        subscriptions: hub,
        authenticate: async () => currentPrincipal,
      }
    );

    // 1. Permission revoked -> terminal 403 error event.
    const r1 = await app.fetch(new Request('http://localhost/api/teams/t-1/orders/o-1', { headers: { accept: 'text/event-stream' } }));
    const sse1 = new SseReader(r1);
    expect(JSON.parse((await sse1.next())!.data)).toEqual({ status: 'open' });

    currentPrincipal = { subject: 'user-1', permissions: [] };
    status = 'secret';
    hub.notify({ table: 'order', key: 'o-1' });
    const errEv1 = await sse1.next();
    expect(errEv1?.event).toBe('error');
    expect(JSON.parse(errEv1!.data)).toMatchObject({ status: 403 });
    expect(await sse1.next()).toBeNull();
    expect(hub.openStreamCount('user-1')).toBe(0);

    // 2. Session/grant expired -> terminal 401 error event.
    currentPrincipal = { subject: 'user-1', permissions: ['orders.read'] };
    const r2 = await app.fetch(new Request('http://localhost/api/teams/t-1/orders/o-1', { headers: { accept: 'text/event-stream' } }));
    const sse2 = new SseReader(r2);
    expect(await sse2.next()).not.toBeNull();

    currentPrincipal = null;
    hub.notify({ table: 'order', key: 'o-1' });
    const errEv2 = await sse2.next();
    expect(errEv2?.event).toBe('error');
    expect(JSON.parse(errEv2!.data)).toMatchObject({ status: 401 });
    expect(await sse2.next()).toBeNull();
    expect(hub.openStreamCount('user-1')).toBe(0);
  });

  test("on a router that binds each request, a re-run binds anew: the binding's caller as it is now, and its repositories", async () => {
    const hub = createSubscriptionHub();
    // What the gateway says now: the caller's permission set, and the schema its rows are read from.
    let permissions: string[] | undefined = ['orders.read'];
    let schema = 'tenant_a';
    let bound = 0;
    let resolves = true;

    const app = new Hono();
    mountOperation(
      app,
      makeSpec({
        watches: [{ table: 'Order', sqlTable: 'order' }],
        maxStreamsPerCaller: 4,
        minIntervalMs: 0,
        maxLifetimeSeconds: 60,
      }),
      async ctx => ({ schema: (ctx.binding?.orm as { schema: string }).schema, permissions: ctx.principal?.permissions }),
      {
        subscriptions: hub,
        // An authenticator that would admit anyone: the binding's caller stands.
        authenticate: async () => ({ subject: 'user-1', permissions: ['orders'] }),
        bind: () => {
          bound++;
          if (!resolves) throw new Error('the gateway is down');
          return { orm: { schema }, caller: { principal: { subject: 'user-1' }, permissions } };
        },
      }
    );
    const open = () => app.fetch(new Request('http://localhost/api/teams/t-1/orders/o-1', { headers: { accept: 'text/event-stream' } }));

    // 1. A re-run reads the binding of now.
    const sse1 = new SseReader(await open());
    expect(JSON.parse((await sse1.next())!.data)).toEqual({ schema: 'tenant_a', permissions: ['orders.read'] });
    expect(bound).toBe(1);
    permissions = ['orders.read', 'orders.export'];
    schema = 'tenant_b';
    hub.notify({ table: 'order', key: 'o-1' });
    expect(JSON.parse((await sse1.next())!.data)).toEqual({ schema: 'tenant_b', permissions: ['orders.read', 'orders.export'] });
    expect(bound).toBe(2);

    // 2. A set revoked at the gateway ends the stream with 403, a missing one too.
    permissions = [];
    hub.notify({ table: 'order', key: 'o-1' });
    const revoked = await sse1.next();
    expect(revoked?.event).toBe('error');
    expect(JSON.parse(revoked!.data)).toMatchObject({ status: 403 });
    expect(await sse1.next()).toBeNull();
    expect(hub.openStreamCount('user-1')).toBe(0);

    permissions = ['orders.read'];
    const sse2 = new SseReader(await open());
    expect(await sse2.next()).not.toBeNull();
    permissions = undefined;
    hub.notify({ table: 'order', key: 'o-1' });
    const missing = await sse2.next();
    expect(missing?.event).toBe('error');
    expect(JSON.parse(missing!.data)).toMatchObject({ status: 403 });
    expect(await sse2.next()).toBeNull();

    // 3. A binder that fails on a re-run ends the stream: the binding of before is not run again.
    permissions = ['orders.read'];
    const sse3 = new SseReader(await open());
    expect(await sse3.next()).not.toBeNull();
    resolves = false;
    hub.notify({ table: 'order', key: 'o-1' });
    const failed = await sse3.next();
    expect(failed?.event).toBe('error');
    expect(JSON.parse(failed!.data)).toMatchObject({ status: 500 });
    expect(failed!.data).not.toContain('gateway');
    expect(await sse3.next()).toBeNull();
    expect(hub.openStreamCount('user-1')).toBe(0);
  });

  test('with tenantMiddleware in front, a re-run woken outside any request keeps the tenant its request resolved (#1121)', async () => {
    const hub = createSubscriptionHub();
    const tenants: Record<string, string> = { 'alpha.example.test': 'tenant-alpha', 'beta.example.test': 'tenant-beta' };
    // The tenants whose member user-1 is now; authenticate sees the tenant, as the identity service's membership check does.
    const memberOf = new Set(['tenant-alpha', 'tenant-beta']);
    const checkedIn: (string | undefined)[] = [];
    let failWith: Error | undefined;

    const app = new Hono();
    app.use('*', tenantMiddleware({ mode: 'host', lookupHost: host => tenants[host] ?? null }));
    const options: RouterRuntimeOptions = {
      subscriptions: hub,
      authenticate: async () => {
        const tenant = currentTenant()?.tenantId;
        checkedIn.push(tenant);
        if (tenant === undefined) throw new NoTenantError();
        return { subject: 'user-1', permissions: memberOf.has(tenant) ? ['orders.read'] : [] };
      },
    };
    const subscribable = { watches: [{ table: 'Order', sqlTable: 'order' }], maxStreamsPerCaller: 8, minIntervalMs: 0, maxLifetimeSeconds: 60 };
    let version = 1;
    mountOperation(app, makeSpec(subscribable), async () => {
      if (failWith) throw failWith;
      return { tenant: currentTenant()?.tenantId ?? null, version };
    }, options);
    mountOperation(
      app,
      makeSpec(
        { ...subscribable, mode: 'delta', cursorField: 'updatedAt' },
        { name: 'listOrders', path: '/api/teams/{teamId}/orders', pathParams: [{ name: 'teamId', kind: 'string', required: true }] }
      ),
      async () => [{ id: 'o-1', tenant: currentTenant()?.tenantId ?? null, updatedAt: `2026-01-01T00:00:0${version}Z` }],
      options
    );
    const open = (host: string, path = '/api/teams/t-1/orders/o-1') =>
      app.fetch(new Request(`http://${host}${path}`, { headers: { accept: 'text/event-stream' } }));

    // 1. A snapshot stream in each of two tenants: each frame after a notice holds the stream's tenant.
    const alpha = new SseReader(await open('alpha.example.test'));
    const beta = new SseReader(await open('beta.example.test'));
    expect(JSON.parse((await alpha.next())!.data)).toEqual({ tenant: 'tenant-alpha', version: 1 });
    expect(JSON.parse((await beta.next())!.data)).toEqual({ tenant: 'tenant-beta', version: 1 });
    checkedIn.length = 0;
    version = 2;
    hub.notify({ table: 'order', key: 'o-1' });
    expect(JSON.parse((await alpha.next())!.data)).toEqual({ tenant: 'tenant-alpha', version: 2 });
    expect(JSON.parse((await beta.next())!.data)).toEqual({ tenant: 'tenant-beta', version: 2 });
    // The caller was checked anew in each stream's tenant.
    expect(checkedIn.sort()).toEqual(['tenant-alpha', 'tenant-beta']);

    // 2. A delta stream too.
    const delta = new SseReader(await open('alpha.example.test', '/api/teams/t-1/orders'));
    const first = await delta.next();
    expect(first?.event).toBe('item');
    expect(JSON.parse(first!.data).data).toMatchObject({ tenant: 'tenant-alpha' });
    expect((await delta.next())?.event).toBe('eose');
    version = 3;
    hub.notify({ table: 'order', key: 'o-1' });
    expect(JSON.parse((await alpha.next())!.data)).toEqual({ tenant: 'tenant-alpha', version: 3 });
    expect(JSON.parse((await beta.next())!.data)).toEqual({ tenant: 'tenant-beta', version: 3 });
    const changed = await delta.next();
    expect(changed?.event).toBe('item');
    expect(JSON.parse(changed!.data).data).toMatchObject({ tenant: 'tenant-alpha', updatedAt: '2026-01-01T00:00:03Z' });
    await delta.close();

    // 3. A membership ended while the stream is open closes it with 403 at the next wake.
    memberOf.delete('tenant-beta');
    version = 4;
    hub.notify({ table: 'order', key: 'o-1' });
    expect(JSON.parse((await alpha.next())!.data)).toEqual({ tenant: 'tenant-alpha', version: 4 });
    const ended = await beta.next();
    expect(ended?.event).toBe('error');
    expect(JSON.parse(ended!.data)).toMatchObject({ status: 403 });
    expect(await beta.next()).toBeNull();

    // 4. A NoTenantError in a stream is the 403 a route answers, not a 500.
    failWith = new NoTenantError();
    hub.notify({ table: 'order', key: 'o-1' });
    const noTenant = await alpha.next();
    expect(noTenant?.event).toBe('error');
    expect(JSON.parse(noTenant!.data)).toEqual({ status: 403, code: 'forbidden', message: 'Tenant context is required' });
    expect(await alpha.next()).toBeNull();
    expect(hub.openStreamCount('user-1')).toBe(0);
  });

  test('with tenantMiddleware in front, a multiplexed socket runs each frame, recheck and re-run in the tenant its upgrade resolved', async () => {
    const hub = createSubscriptionHub();
    const tenants: Record<string, string> = { 'alpha.example.test': 'tenant-alpha', 'beta.example.test': 'tenant-beta' };
    const memberOf = new Set(['tenant-alpha', 'tenant-beta']);
    const checkedIn: (string | undefined)[] = [];
    let failWith: Error | undefined;
    let version = 1;
    const spec = makeSpec({ watches: [{ table: 'Order', sqlTable: 'order' }], maxStreamsPerCaller: 8, minIntervalMs: 0, maxLifetimeSeconds: 60 });
    const entry: MultiplexOperationEntry = {
      spec,
      subscribable: spec.subscribable!,
      // As subscriptionCallerCheck does: the identity service's membership check sees the tenant.
      recheckAuth: async ctx => {
        const tenant = currentTenant()?.tenantId;
        checkedIn.push(tenant);
        if (tenant === undefined) throw new NoTenantError();
        if (!memberOf.has(tenant)) throw forbidden('Not a member of the tenant');
        ctx.principal = { subject: 'user-1', permissions: ['orders.read'] };
      },
      // A tenant-scoped repository's read: no tenant, NoTenantError.
      run: async () => {
        if (failWith) throw failWith;
        const tenant = currentTenant()?.tenantId;
        if (tenant === undefined) throw new NoTenantError();
        return { tenant, version };
      },
    };
    const mux = multiplexWebSockets([{ path: '/api/subscriptions', hub, operations: { 'orders.getOrder': entry } }]);

    // The socket's upgrade is a route behind the tenant middleware; Bun
    // hands each message to the websocket handlers outside any request.
    let upgraded: MultiplexSocketData | undefined;
    const server = {
      upgrade(_request: Request, options: { data: MultiplexSocketData }) {
        upgraded = options.data;
        return true;
      },
    };
    const app = new Hono();
    app.use('*', tenantMiddleware({ mode: 'host', lookupHost: host => tenants[host] ?? null }));
    app.get('/api/subscriptions', c => mux.upgrade(c.req.raw, server) ?? new Response(null));
    const open = async (host: string) => {
      upgraded = undefined;
      const res = await app.fetch(new Request(`http://${host}/api/subscriptions`, { headers: { upgrade: 'websocket' } }));
      expect(res.status).toBe(200);
      const frames: { type: string; subId?: string; data?: unknown; code?: string; status?: number; message?: string }[] = [];
      const closes: (number | undefined)[] = [];
      const ws: MultiplexServerSocket = {
        data: upgraded!,
        send(data: string) {
          frames.push(JSON.parse(data));
          return true;
        },
        close(code?: number) {
          closes.push(code);
        },
      };
      mux.websocket.open(ws);
      return { ws, frames, closes };
    };
    const until = async (frames: unknown[], n: number) => {
      for (let i = 0; i < 100 && frames.length < n; i++) await new Promise(resolve => setTimeout(resolve, 10));
    };
    const send = async (ws: MultiplexServerSocket, frame: unknown[]) => {
      await ws.data.session.handleMessage(JSON.stringify(frame));
    };

    // 1. A SUB on each of two tenants' sockets: the open's recheck and backfill run in the socket's tenant.
    const alpha = await open('alpha.example.test');
    const beta = await open('beta.example.test');
    await send(alpha.ws, ['SUB', 's1', 'orders.getOrder', { teamId: 't-1', id: 'o-1' }]);
    await send(beta.ws, ['SUB', 's1', 'orders.getOrder', { teamId: 't-1', id: 'o-1' }]);
    expect(alpha.frames.map(f => f.type)).toEqual(['snapshot', 'eose']);
    expect(alpha.frames[0]!.data).toEqual({ tenant: 'tenant-alpha', version: 1 });
    expect(beta.frames[0]!.data).toEqual({ tenant: 'tenant-beta', version: 1 });
    expect(checkedIn.sort()).toEqual(['tenant-alpha', 'tenant-beta']);

    // 2. A re-run the hub wakes outside any request: rechecked and run in each socket's tenant.
    checkedIn.length = 0;
    version = 2;
    hub.notify({ table: 'order', key: 'o-1' });
    await until(alpha.frames, 3);
    await until(beta.frames, 3);
    expect(alpha.frames[2]).toMatchObject({ type: 'snapshot', data: { tenant: 'tenant-alpha', version: 2 } });
    expect(beta.frames[2]).toMatchObject({ type: 'snapshot', data: { tenant: 'tenant-beta', version: 2 } });
    expect(checkedIn.sort()).toEqual(['tenant-alpha', 'tenant-beta']);

    // 3. A membership ended while the socket is open closes it with 403 at the next wake.
    memberOf.delete('tenant-beta');
    version = 3;
    hub.notify({ table: 'order', key: 'o-1' });
    await until(alpha.frames, 4);
    await until(beta.frames, 4);
    expect(alpha.frames[3]).toMatchObject({ type: 'snapshot', data: { tenant: 'tenant-alpha', version: 3 } });
    expect(beta.frames[3]).toMatchObject({ type: 'closed', subId: 's1', code: 'forbidden', status: 403 });
    expect(beta.closes).toEqual([4401]);

    // 4. A NoTenantError on the socket is the 403 a route answers, not a 500.
    failWith = new NoTenantError();
    hub.notify({ table: 'order', key: 'o-1' });
    await until(alpha.frames, 5);
    expect(alpha.frames[4]).toEqual({ type: 'closed', subId: 's1', code: 'forbidden', status: 403, message: 'Tenant context is required' });
    expect(alpha.closes).toEqual([4401]);
    expect(hub.openStreamCount('user-1')).toBe(0);
    hub.close();
  });

  test("a socket upgraded outside the router resolves its tenant with requestTenantResolver before the upgrade, and an unknown tenant's upgrade is refused", async () => {
    const hub = createSubscriptionHub();
    const tenants: Record<string, string> = { 'alpha.example.test': 'tenant-alpha', 'beta.example.test': 'tenant-beta' };
    const memberOf = new Set(['tenant-alpha']);
    const checkedIn: (string | undefined)[] = [];
    const spec = makeSpec({ watches: [{ table: 'Order', sqlTable: 'order' }], maxStreamsPerCaller: 8, minIntervalMs: 0, maxLifetimeSeconds: 60 });
    const entry: MultiplexOperationEntry = {
      spec,
      subscribable: spec.subscribable!,
      // As the identity service's membership check: it sees the tenant, and skips when there is none.
      recheckAuth: async ctx => {
        const tenant = currentTenant()?.tenantId;
        checkedIn.push(tenant);
        if (tenant !== undefined && !memberOf.has(tenant)) throw forbidden('Not a member of the tenant');
        ctx.principal = { subject: 'user-1', permissions: ['orders.read'] };
      },
      run: async () => ({ tenant: currentTenant()?.tenantId ?? null }),
    };
    const lookups: string[] = [];
    const resolveTenant = requestTenantResolver({
      mode: 'host',
      lookupHost: host => {
        lookups.push(host);
        if (host === 'broken.example.test') throw new Error('lookup failed');
        return tenants[host] ?? null;
      },
    });
    const mux = multiplexWebSockets([{ path: '/api/subscriptions', hub, operations: { 'orders.getOrder': entry }, resolveTenant }]);

    // As a generated main.ts does: the upgrade is answered before any of
    // the router's middleware, so the route resolves the tenant itself.
    let upgraded: MultiplexSocketData | undefined;
    const server = {
      upgrade(_request: Request, options: { data: MultiplexSocketData }) {
        upgraded = options.data;
        return true;
      },
    };
    const upgrade = (host: string) => {
      upgraded = undefined;
      return mux.upgrade(new Request(`http://${host}/api/subscriptions`, { headers: { upgrade: 'websocket' } }), server);
    };
    const open = async (host: string) => {
      const answer = upgrade(host);
      expect(answer).toBeInstanceOf(Promise);
      expect(await answer).toBeUndefined();
      const frames: { type: string; subId?: string; data?: unknown; code?: string; status?: number }[] = [];
      const ws: MultiplexServerSocket = {
        data: upgraded!,
        send(data: string) {
          frames.push(JSON.parse(data));
          return true;
        },
        close() {},
      };
      mux.websocket.open(ws);
      return { ws, frames };
    };

    // 1. A member's SUB: the caller is checked, and the read runs, in the socket's tenant.
    const alpha = await open('alpha.example.test');
    await alpha.ws.data.session.handleMessage(JSON.stringify(['SUB', 's1', 'orders.getOrder', { teamId: 't-1', id: 'o-1' }]));
    expect(alpha.frames[0]).toMatchObject({ type: 'snapshot', data: { tenant: 'tenant-alpha' } });
    expect(checkedIn).toEqual(['tenant-alpha']);

    // 2. A non-member's SUB is refused by the membership check at open.
    checkedIn.length = 0;
    const beta = await open('beta.example.test');
    await beta.ws.data.session.handleMessage(JSON.stringify(['SUB', 's1', 'orders.getOrder', { teamId: 't-1', id: 'o-1' }]));
    expect(checkedIn).toEqual(['tenant-beta']);
    expect(beta.frames[0]).toMatchObject({ type: 'closed', subId: 's1', code: 'forbidden', status: 403 });

    // 3. An unknown tenant's upgrade is the uniform 404 a route answers, and a failed lookup the 500; no socket opens.
    const unknown = await upgrade('gamma.example.test');
    expect(unknown).toBeInstanceOf(Response);
    expect((unknown as Response).status).toBe(404);
    const failed = await upgrade('broken.example.test');
    expect((failed as Response).status).toBe(500);
    expect(upgraded).toBeUndefined();
    expect(lookups).toEqual(['alpha.example.test', 'beta.example.test', 'gamma.example.test', 'broken.example.test']);

    // 4. A request that is no upgrade, or for another path, is not the socket's, and resolves nothing.
    expect(mux.upgrade(new Request('http://alpha.example.test/api/subscriptions'), server)).toBeNull();
    expect(mux.upgrade(new Request('http://alpha.example.test/api/other', { headers: { upgrade: 'websocket' } }), server)).toBeNull();
    expect(lookups).toHaveLength(4);
    hub.close();
  });

  test("a stream's re-run that throws is sent 500 internal_error and the router's logger holds the error (#1124)", async () => {
    const hub = createSubscriptionHub();
    const lines: Record<string, unknown>[] = [];
    const logger = createLogger({}, { write: line => lines.push(JSON.parse(line)) });
    let fail = false;
    const app = new Hono();
    mountOperation(
      app,
      makeSpec({ watches: [{ table: 'Order', sqlTable: 'order' }], maxStreamsPerCaller: 4, minIntervalMs: 0, maxLifetimeSeconds: 60 }),
      async () => {
        if (fail) throw Object.assign(new Error('could not serialize access'), { code: '40001' });
        return { status: 'open' };
      },
      { subscriptions: hub, authenticate: async () => ({ subject: 'user-1', permissions: ['orders.read'] }), logger }
    );
    const res = await app.fetch(new Request('http://localhost/api/teams/t-1/orders/o-1', { headers: { accept: 'text/event-stream', 'x-request-id': 'req-stream' } }));
    const sse = new SseReader(res);
    expect(JSON.parse((await sse.next())!.data)).toEqual({ status: 'open' });
    expect(lines).toHaveLength(0);
    fail = true;
    hub.notify({ table: 'order', key: 'o-1' });
    const failed = await sse.next();
    expect(failed?.event).toBe('error');
    expect(JSON.parse(failed!.data)).toEqual({ status: 500, code: 'internal_error', message: 'An unexpected error occurred' });
    expect(failed!.data).not.toContain('serialize');
    expect(await sse.next()).toBeNull();
    expect(lines).toHaveLength(1);
    expect(lines[0]).toMatchObject({
      level: 'error',
      msg: 'internal error in a subscription',
      requestId: 'req-stream',
      operation: 'getOrder',
      error: 'could not serialize access',
      sqlstate: '40001',
    });
  });

  test('emits event: reconnect and closes cleanly when maxLifetimeSeconds elapses', async () => {
    const hub = createSubscriptionHub();
    const app = new Hono();
    mountOperation(
      app,
      makeSpec({
        watches: [{ table: 'Order', sqlTable: 'order' }],
        maxStreamsPerCaller: 4,
        minIntervalMs: 0,
        maxLifetimeSeconds: 1,
      }),
      async () => ({ alive: true }),
      {
        subscriptions: hub,
        authenticate: async () => ({ subject: 'user-1', permissions: ['orders.read'] }),
      }
    );

    const res = await app.fetch(new Request('http://localhost/api/teams/t-1/orders/o-1', { headers: { accept: 'text/event-stream' } }));
    const sse = new SseReader(res);
    const dataEv = await sse.next();
    expect(dataEv?.event).toBe('data');
    const reconnectEv = await sse.next(2500);
    expect(reconnectEv?.event).toBe('reconnect');
    expect(await sse.next()).toBeNull();
    expect(hub.openStreamCount('user-1')).toBe(0);
  });

  test('opening an SSE stream counts against @rateLimit', async () => {
    const hub = createSubscriptionHub();
    const app = new Hono();
    mountOperation(
      app,
      makeSpec(
        {
          watches: [{ table: 'Order', sqlTable: 'order' }],
          maxStreamsPerCaller: 4,
          minIntervalMs: 0,
          maxLifetimeSeconds: 60,
        },
        { rateLimitPerMinute: 1 }
      ),
      async () => ({ ok: true }),
      {
        subscriptions: hub,
        authenticate: async () => ({ subject: 'user-1', permissions: ['orders.read'] }),
      }
    );

    const ac = new AbortController();
    const first = await app.fetch(new Request('http://localhost/api/teams/t-1/orders/o-1', { headers: { accept: 'text/event-stream' }, signal: ac.signal }));
    expect(first.status).toBe(200);
    ac.abort();
    await first.body?.cancel();

    const second = await app.fetch(new Request('http://localhost/api/teams/t-1/orders/o-1', { headers: { accept: 'text/event-stream' } }));
    expect(second.status).toBe(429);
  });

  test("the router's subscriptionsMaxQueueFrames bounds a stream its caller does not read (#927)", async () => {
    // A stream whose caller reads nothing while its result changes five
    // times: with a bound of two frames it ends with closed("slow_consumer"),
    // and with the runtime's default it holds every frame.
    const stream = async (options: Partial<RouterRuntimeOptions>): Promise<ParsedSseEvent[]> => {
      const hub = createSubscriptionHub();
      let count = 0;
      const app = new Hono();
      mountOperation(
        app,
        makeSpec({ watches: [{ table: 'Order', sqlTable: 'order' }], maxStreamsPerCaller: 4, minIntervalMs: 0, maxLifetimeSeconds: 60 }),
        async () => ({ count }),
        { subscriptions: hub, authenticate: async () => ({ subject: 'user-1', permissions: ['orders.read'] }), ...options }
      );
      const ac = new AbortController();
      const res = await app.fetch(new Request('http://localhost/api/teams/t-1/orders/o-1', { headers: { accept: 'text/event-stream' }, signal: ac.signal }));
      expect(res.status).toBe(200);
      await new Promise(resolve => setTimeout(resolve, 20));
      for (let i = 1; i <= 5; i++) {
        count = i;
        hub.notify({ table: 'order', key: 'o-1' });
        await new Promise(resolve => setTimeout(resolve, 20));
      }
      const sse = new SseReader(res);
      const events: ParsedSseEvent[] = [];
      for (;;) {
        let event: ParsedSseEvent | null;
        try {
          event = await sse.next(200);
        } catch {
          break;
        }
        if (!event) break;
        events.push(event);
      }
      ac.abort();
      await sse.close().catch(() => {});
      hub.close();
      return events;
    };

    const bounded = await stream({ subscriptionsMaxQueueFrames: 2 });
    expect(bounded.at(-1)?.event).toBe('closed');
    expect(JSON.parse(bounded.at(-1)!.data)).toMatchObject({ code: 'slow_consumer' });

    const unbounded = await stream({});
    expect(unbounded.map(e => e.event)).toEqual(['data', 'data', 'data', 'data', 'data', 'data']);
  });

  test("a multiplexed route's maxQueueFrames bounds a socket its client does not read (#927)", async () => {
    const hub = createSubscriptionHub();
    const spec = makeSpec({ watches: [{ table: 'Order', sqlTable: 'order' }], mode: 'delta', cursorField: 'updatedAt', maxStreamsPerCaller: 4, minIntervalMs: 0, maxLifetimeSeconds: 60 });
    const entry: MultiplexOperationEntry = {
      spec,
      subscribable: spec.subscribable!,
      run: async () => Array.from({ length: 10 }, (_, i) => ({ id: `row-${i}`, updatedAt: `2026-06-01T00:00:0${i}.000Z` })),
    };
    const mux = multiplexWebSockets([{ path: '/api/subscriptions', hub, operations: { 'orders.getOrder': entry }, maxQueueFrames: 3 }]);
    let upgraded: MultiplexSocketData | undefined;
    const server = {
      upgrade(_request: Request, options: { data: MultiplexSocketData }) {
        upgraded = options.data;
        return true;
      },
    };
    expect(mux.upgrade(new Request('http://localhost/api/subscriptions', { headers: { upgrade: 'websocket' } }), server)).toBeUndefined();
    const sent: string[] = [];
    let closedReason: string | undefined;
    // A socket that reports backpressure on every frame but the last.
    const ws: MultiplexServerSocket = {
      data: upgraded!,
      send(data: string) {
        if (!data.includes('slow_consumer')) return false;
        sent.push(data);
        return true;
      },
      close(_code?: number, reason?: string) {
        closedReason = reason;
      },
    };
    mux.websocket.open(ws);
    await ws.data.session.handleMessage(JSON.stringify(['SUB', 's1', 'orders.getOrder', { teamId: 't-1', id: 'o-1' }]));
    expect(closedReason).toBe('slow_consumer');
    expect(sent.some(f => JSON.parse(f).code === 'slow_consumer')).toBe(true);
    hub.close();
  });
});

describe('createPostgresSubscriptionListener', () => {
  test('listens on superschematic_changes, delivers notices, reconnects on drop, and wakes streams', async () => {
    const hub = createSubscriptionHub();
    const received: Array<{ table: string; key: string } | 'all'> = [];
    hub.subscribe(notice => {
      received.push(notice ? { table: notice.table, key: notice.key } : 'all');
    });

    interface FakeClient extends PostgresListenClient {
      emitNotification(channel: string, payload: string): void;
      emitError(err: Error): void;
      queries: string[];
      ended: boolean;
    }

    const clients: FakeClient[] = [];
    const listener = createPostgresSubscriptionListener(
      { url: 'postgres://unused' },
      hub,
      {
        initialBackoffMs: 20,
        maxBackoffMs: 50,
        onError: () => undefined,
        createClient: async () => {
          const handlers: Record<string, Array<(...args: unknown[]) => void>> = {};
          const fake: FakeClient = {
            queries: [],
            ended: false,
            async connect() {},
            async query(sql: string) {
              this.queries.push(sql);
            },
            async end() {
              this.ended = true;
            },
            on(event: string, fn: (...args: unknown[]) => void) {
              (handlers[event] ??= []).push(fn);
              return this;
            },
            removeAllListeners() {
              for (const k of Object.keys(handlers)) delete handlers[k];
              return this;
            },
            emitNotification(channel: string, payload: string) {
              for (const fn of handlers.notification ?? []) fn({ channel, payload });
            },
            emitError(err: Error) {
              for (const fn of handlers.error ?? []) fn(err);
            },
          };
          clients.push(fake);
          return fake;
        },
      }
    );

    await listener.start();
    expect(clients.length).toBe(1);
    expect(clients[0]!.queries).toEqual([`LISTEN "${SUBSCRIPTION_NOTIFY_CHANNEL}"`]);

    clients[0]!.emitNotification(SUBSCRIPTION_NOTIFY_CHANNEL, JSON.stringify({ table: 'order', key: 'o-1' }));
    expect(received).toEqual([{ table: 'order', key: 'o-1' }]);

    // Simulate connection drop -> automatic reconnect + notifyAll wakeup.
    clients[0]!.emitError(new Error('connection reset'));
    await new Promise(resolve => setTimeout(resolve, 60));
    expect(clients.length).toBeGreaterThanOrEqual(2);
    expect(clients[0]!.ended).toBe(true);
    expect(received).toContain('all');

    clients[1]!.emitNotification(SUBSCRIPTION_NOTIFY_CHANNEL, JSON.stringify({ table: 'order', key: 'o-2' }));
    expect(received).toContainEqual({ table: 'order', key: 'o-2' });

    await listener.close();
    expect(clients[1]!.ended).toBe(true);
  });
});

describe('SQLite in-process subscriptions', () => {
  test('extractSqliteDmlTables parses INSERT, UPDATE, DELETE, and quoted identifiers', () => {
    expect(extractSqliteDmlTables('INSERT INTO "order" (id) VALUES (?)')).toEqual(['order']);
    expect(extractSqliteDmlTables('UPDATE main.ticket SET status = ? WHERE id = ?')).toEqual(['ticket']);
    expect(extractSqliteDmlTables('DELETE FROM `line_item` WHERE id = ?')).toEqual(['line_item']);
    expect(extractSqliteDmlTables('REPLACE INTO [session] (id) VALUES (?)')).toEqual(['session']);
    expect(extractSqliteDmlTables('SELECT * FROM "order"')).toEqual([]);
  });

  test('openSqlite onCommit and attachSqliteSubscriptions drive live SSE and ignore rollbacks', async () => {
    const dir = mkdtempSync(join(tmpdir(), 'superschematic-sqlite-sub-'));
    const db = openSqlite(join(dir, 'app.sqlite'));
    const hub = createSubscriptionHub();
    const detach = attachSqliteSubscriptions(db, hub);
    try {
      await db.exec('CREATE TABLE "order" (id TEXT PRIMARY KEY, status TEXT NOT NULL)');
      await db.prepare('INSERT INTO "order" (id, status) VALUES (?, ?)').bind('ord-1', 'pending').run();

      const app = new Hono();
      const spec = makeSpec(
        {
          watches: [{ table: 'Order', sqlTable: 'order', key: 'id' }],
          maxStreamsPerCaller: 4,
          minIntervalMs: 10,
          maxLifetimeSeconds: 30,
        },
        {
          path: '/api/orders/{id}',
          pathParams: [{ name: 'id', kind: 'string', required: true }],
          auth: { public: true, required: false, permissions: [] },
        }
      );
      const options: RouterRuntimeOptions = { subscriptions: hub };
      mountOperation(
        app,
        spec,
        async (ctx, req) => {
          const row = await db
            .prepare('SELECT id, status FROM "order" WHERE id = ?')
            .bind(String(req.path.id ?? ctx.pathParams.id))
            .first<{ id: string; status: string }>();
          return row;
        },
        options
      );

      const response = await app.fetch(
        new Request('http://localhost/api/orders/ord-1', {
          headers: { Accept: 'text/event-stream' },
        })
      );
      expect(response.status).toBe(200);
      const reader = new SseReader(response);

      const first = await reader.next();
      expect(first?.event).toBe('data');
      expect(JSON.parse(first!.data)).toEqual({ id: 'ord-1', status: 'pending' });

      // Rolled-back transaction must NOT notify subscribers.
      await db.exec('BEGIN IMMEDIATE');
      await db.prepare('UPDATE "order" SET status = ? WHERE id = ?').bind('aborted', 'ord-1').run();
      await db.exec('ROLLBACK');

      // Committed transaction notifies matching watch and emits updated frame.
      await db.batch([
        db.prepare('UPDATE "order" SET status = ? WHERE id = ?').bind('shipped', 'ord-1'),
      ]);
      const second = await reader.next();
      expect(second?.event).toBe('data');
      expect(JSON.parse(second!.data)).toEqual({ id: 'ord-1', status: 'shipped' });

      hub.close();
      const closed = await reader.next();
      expect(closed?.event).toBe('reconnect');
      await reader.close();
    } finally {
      detach();
      hub.close();
      db.close();
      rmSync(dir, { recursive: true, force: true });
    }
  });
});

describe('behavior signal streaming on SubscriptionHub (#697)', () => {
  test('delivers draftUpdate and ephemeral presence as event: signal frames without extra DB queries for presence', async () => {
    const hub = createSubscriptionHub();
    const app = new Hono();
    let reads = 0;
    let draftSeq = 0;

    mountOperation(
      app,
      makeSpec({
        watches: [{ table: 'Note', sqlTable: 'note', key: 'orderId' }],
        maxStreamsPerCaller: 4,
        minIntervalMs: 0,
        maxLifetimeSeconds: 60,
      }),
      async () => {
        reads++;
        return { draftSeq, pending: draftSeq > 0 };
      },
      {
        subscriptions: hub,
        authenticate: async () => ({ subject: 'alice', permissions: ['orders.read'] }),
      }
    );

    const res = await app.fetch(
      new Request('http://localhost/api/teams/t-1/orders/n-1', {
        headers: { accept: 'text/event-stream' },
      })
    );
    expect(res.status).toBe(200);
    const sse = new SseReader(res);

    // 1. Initial snapshot read.
    const initial = await sse.next();
    expect(initial?.event).toBe('data');
    expect(JSON.parse(initial!.data)).toEqual({ draftSeq: 0, pending: false });
    expect(reads).toBe(1);

    // 2. Ephemeral presence signal: delivered immediately, ZERO extra DB reads.
    publishBehaviorSignals(
      hub,
      [
        {
          row: { type: 'Note', key: 'n-1' },
          useId: 'Collaborative',
          name: 'presence',
          data: { clientId: 'tab-b', state: { cursor: 12 } },
        },
      ],
      { tableName: () => 'note' }
    );
    const presenceFrame = await sse.next();
    expect(presenceFrame?.event).toBe('signal');
    expect(JSON.parse(presenceFrame!.data)).toEqual({
      useId: 'Collaborative',
      name: 'presence',
      data: { clientId: 'tab-b', state: { cursor: 12 } },
      ephemeral: true,
    });
    expect(reads).toBe(1);

    // 3. Non-ephemeral draftUpdate signal: delivered immediately AND triggers snapshot refresh.
    draftSeq = 1;
    publishBehaviorSignals(
      hub,
      [
        {
          row: { type: 'Note', key: 'n-1' },
          useId: 'Collaborative',
          name: 'draftUpdate',
          data: { seq: 1, author: 'bob', pending: true, committed: false, pendingReasons: [] },
        },
      ],
      { tableName: () => 'note' }
    );
    const updateSignal = await sse.next();
    expect(updateSignal?.event).toBe('signal');
    expect(JSON.parse(updateSignal!.data)).toMatchObject({
      useId: 'Collaborative',
      name: 'draftUpdate',
      data: { seq: 1, author: 'bob', pending: true },
    });
    const refreshed = await sse.next();
    expect(refreshed?.event).toBe('data');
    expect(JSON.parse(refreshed!.data)).toEqual({ draftSeq: 1, pending: true });
    expect(reads).toBe(2);

    // 4. parseSubscriptionNotice preserves signal payload for MemoryStore pub/sub bridge.
    const parsed = parseSubscriptionNotice(
      JSON.stringify({
        table: 'note',
        key: 'n-1',
        signal: { useId: 'Collaborative', name: 'presence', data: { clientId: 'tab-b' }, ephemeral: true },
      })
    );
    expect(parsed?.signal).toEqual({
      useId: 'Collaborative',
      name: 'presence',
      data: { clientId: 'tab-b' },
      ephemeral: true,
    });

    hub.close();
    await sse.close();
  });
});
