/*
The multiplexed socket's caller (run by TestGeneratedMultiplexSocketCaller
with API_DIR set to fixture-api, whose listTenants is @subscribable with a
watch narrowed by the caller). The server mounts the generated router and
its socket as a stack's main.ts does: Bun.serve upgrades the socket's path
and gives each connection a MultiplexSubscriptionSession over
createMultiplexOperations, with the upgrade request's context.
*/
import { afterAll, describe, expect, test } from 'bun:test';
import { MultiplexSubscriptionSession, createSubscriptionHub, multiplexBaseContext } from '@superschematic/http-runtime';

const apiDir = process.env.API_DIR;
if (!apiDir) throw new Error('API_DIR is required');
const { buildRouter, createMultiplexOperations, multiplexWebSocketPath, multiplexMaxSubsPerConnection } = await import(`${apiDir}/router.ts`);

const tenantId = '00000000-0000-4000-8000-000000000001';
let userCount = 3;
const tokens = new Map<string, string>([
  ['t1', 'user-1'],
  ['t2', 'user-2'],
]);
const hub = createSubscriptionHub();

const router = buildRouter(
  {
    session: { currentTenant: async () => null },
    tenant: {
      listTenants: async () => [{ id: tenantId, name: 'Acme', userCount, internalDebugLabel: 'x' }],
      createTenant: async () => null,
      getTenant: async () => null,
      updateSecret: async () => null,
    },
  },
  {
    authenticate: async (ctx: { bearerToken?: string }) => {
      const subject = tokens.get(ctx.bearerToken ?? '');
      return subject ? { subject, permissions: ['tenants.read'] } : null;
    },
    subscriptions: hub,
    rateLimits: { listTenants: 0 },
  }
);
const operations = createMultiplexOperations(router);

interface SocketData {
  readonly session: MultiplexSubscriptionSession;
  readonly bind: (ws: { send(data: string): number; close(code?: number, reason?: string): void }) => void;
}

const server = Bun.serve<SocketData, undefined>({
  port: 0,
  fetch(request, srv) {
    const url = new URL(request.url);
    if (url.pathname === multiplexWebSocketPath && request.headers.get('upgrade')?.toLowerCase() === 'websocket') {
      let socket: { send(data: string): number; close(code?: number, reason?: string): void } | undefined;
      const session = new MultiplexSubscriptionSession({
        socket: {
          send: data => (socket ? socket.send(data) : false),
          close: (code, reason) => socket?.close(code, reason),
        },
        hub,
        operations,
        maxSubsPerConnection: multiplexMaxSubsPerConnection,
        baseContext: multiplexBaseContext(request, srv.requestIP(request)?.address),
      });
      if (srv.upgrade(request, { data: { session, bind: ws => (socket = ws) } })) return undefined;
      return new Response('upgrade failed', { status: 400 });
    }
    return router.fetch(request);
  },
  websocket: {
    open(ws) {
      ws.data.bind(ws);
    },
    message(ws, message) {
      void ws.data.session.handleMessage(typeof message === 'string' ? message : new TextDecoder().decode(message));
    },
    close(ws) {
      ws.data.session.handleSocketClose();
    },
  },
});
afterAll(() => server.stop(true));

type Frame = Record<string, unknown>;

/** A client socket whose frames the test reads in order. */
function open(token?: string) {
  const ws = new WebSocket(`ws://127.0.0.1:${server.port}${multiplexWebSocketPath}`, {
    headers: token ? { Authorization: `Bearer ${token}` } : {},
  } as unknown as string[]);
  const frames: Frame[] = [];
  const waiters: Array<(frame: Frame | null) => void> = [];
  let closed = false;
  const push = (frame: Frame | null) => {
    const waiter = waiters.shift();
    if (waiter) waiter(frame);
    else if (frame) frames.push(frame);
  };
  ws.onmessage = event => push(JSON.parse(String(event.data)));
  ws.onclose = () => {
    closed = true;
    while (waiters.length > 0) waiters.shift()!(null);
  };
  const opened = new Promise<void>((resolve, reject) => {
    ws.onopen = () => resolve();
    ws.onerror = () => reject(new Error('socket error'));
  });
  /** The next frame, or null once the socket closed. */
  const next = (ms = 5000): Promise<Frame | null> => {
    if (frames.length > 0) return Promise.resolve(frames.shift()!);
    if (closed) return Promise.resolve(null);
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error('no frame')), ms);
      waiters.push(frame => {
        clearTimeout(timer);
        resolve(frame);
      });
    });
  };
  /** Reads no frame for a while. */
  const quiet = async (ms = 200): Promise<void> => {
    await Bun.sleep(ms);
    expect(frames).toEqual([]);
  };
  return { ws, opened, next, quiet };
}

const sub = JSON.stringify(['SUB', 's1', 'listTenants', { ids: tenantId }]);
const ownedBy = (subject: string) => ({ table: 'tenant', key: tenantId, by: { owner_id: subject } });

async function expectClosedSocket(client: ReturnType<typeof open>, message?: string): Promise<void> {
  const refusal = await client.next();
  expect(refusal).toMatchObject({ type: 'closed', subId: 's1', code: 'unauthorized', status: 401 });
  if (message) expect(refusal?.message).toBe(message);
  expect(await client.next()).toBeNull();
}

describe('the multiplexed socket checks each subscription caller', () => {
  test('a SUB without a caller is refused, and the socket closes', async () => {
    const anon = open();
    await anon.opened;
    anon.ws.send(sub);
    await expectClosedSocket(anon);
  });

  test('a SUB runs as its caller, until its token is revoked', async () => {
    const one = open('t1');
    await one.opened;
    one.ws.send(sub);
    expect(await one.next()).toMatchObject({ type: 'snapshot', subId: 's1' });
    expect(await one.next()).toMatchObject({ type: 'eose', subId: 's1' });

    // Another caller's change is not heard; the caller's own is.
    userCount = 4;
    hub.notify(ownedBy('user-2'));
    await one.quiet();
    hub.notify(ownedBy('user-1'));
    const changed = await one.next();
    expect(changed).toMatchObject({ type: 'snapshot', subId: 's1' });
    expect((changed?.data as Array<{ userCount: number }>)[0]!.userCount).toBe(4);

    // The token is revoked: the next run refuses it and the socket closes.
    tokens.delete('t1');
    userCount = 5;
    hub.notify(ownedBy('user-1'));
    await expectClosedSocket(one);
  });

  test('a token that comes to name another caller ends the socket', async () => {
    const two = open('t2');
    await two.opened;
    two.ws.send(sub);
    expect(await two.next()).toMatchObject({ type: 'snapshot', subId: 's1' });
    expect(await two.next()).toMatchObject({ type: 'eose', subId: 's1' });
    tokens.set('t2', 'user-3');
    userCount = 6;
    hub.notify(ownedBy('user-2'));
    await expectClosedSocket(two, "The subscription's caller changed");
  });
});
