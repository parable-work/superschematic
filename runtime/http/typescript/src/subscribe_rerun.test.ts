import { describe, expect, test } from 'bun:test';
import type { Principal } from './auth.js';
import { MultiplexSubscriptionSession, type MultiplexSocket } from './multiplex.js';
import type { OperationSpec, RequestContext } from './operation.js';
import { unauthorized } from './problem.js';
import {
  MIN_RERUN_INTERVAL_SECONDS,
  createSubscriptionHub,
  rerunIntervalMsOf,
  serveSubscription,
  type OperationSubscribable,
} from './subscribe.js';

// The run on the clock (#1053): a stream of an operation that declares
// rerunIntervalSeconds runs again when its last run is that old, with no
// notice, and is otherwise a run like any other.

function presenceSpec(overrides: Partial<OperationSubscribable> = {}): OperationSpec {
  const subscribable: OperationSubscribable = {
    watches: [{ table: 'Presence', sqlTable: 'presence' }],
    maxStreamsPerCaller: 8,
    minIntervalMs: 0,
    maxLifetimeSeconds: 60,
    ...overrides,
  };
  return {
    name: 'Presence.read',
    namespace: 'presence',
    method: 'GET',
    path: '/api/presence',
    pathParams: [],
    queryParams: [],
    bodyParams: [],
    auth: { required: true, public: false, permissions: [] },
    manual: false,
    subscribable,
  };
}

function contextOf(spec: OperationSpec, principal: Principal | null): RequestContext {
  const headers = new Headers();
  return {
    requestId: 'req-1',
    operation: spec,
    method: 'GET',
    path: spec.path,
    pathParams: {},
    query: new URLSearchParams(),
    headers,
    raw: new Request('http://localhost/api/presence', { headers }),
    principal,
    serviceCaller: null,
    signal: new AbortController().signal,
    remoteAddress: '127.0.0.1',
    clientIp: '127.0.0.1',
  };
}

/** Reads a stream's events as they come, each as its `event:` and `data:`. */
function eventsOf(response: Response): { readonly events: { event: string; data: string }[]; readonly done: Promise<void> } {
  const events: { event: string; data: string }[] = [];
  const reader = response.body!.getReader();
  const decoder = new TextDecoder();
  let buffer = '';
  const done = (async () => {
    for (;;) {
      const { value, done: ended } = await reader.read();
      if (ended) return;
      buffer += decoder.decode(value, { stream: true });
      for (let end = buffer.indexOf('\n\n'); end !== -1; end = buffer.indexOf('\n\n')) {
        const frame = buffer.slice(0, end);
        buffer = buffer.slice(end + 2);
        let event = 'message';
        let data = '';
        for (const line of frame.split('\n')) {
          if (line.startsWith('event:')) event = line.slice(6).trim();
          else if (line.startsWith('data:')) data += line.slice(5).trim();
        }
        events.push({ event, data });
      }
    }
  })();
  return { events, done };
}

const sleep = (ms: number): Promise<void> => new Promise(resolve => setTimeout(resolve, ms));

describe('@subscribable rerunIntervalSeconds (#1053)', () => {
  test('a stream runs again on the clock, sends nothing while the answer stands, and sends it when it changed', async () => {
    const hub = createSubscriptionHub();
    const spec = presenceSpec({ rerunIntervalSeconds: 1 });
    const ac = new AbortController();
    let runs = 0;
    let rechecks = 0;
    let quiet = false;
    const response = serveSubscription({
      ctx: contextOf(spec, { subject: 'u-1', permissions: [] }),
      spec,
      subscribable: spec.subscribable!,
      hub,
      signal: ac.signal,
      recheckAuth: async () => {
        rechecks += 1;
      },
      run: async () => {
        runs += 1;
        return { quiet };
      },
    });
    const { events, done } = eventsOf(response);

    await sleep(500);
    expect(runs).toBe(1);
    expect(events).toEqual([{ event: 'data', data: '{"quiet":false}' }]);

    // One interval after the first run the read runs again, as the caller
    // checked again, with no notice; its answer stands, so nothing is sent.
    await sleep(800);
    expect(runs).toBe(2);
    expect(rechecks).toBe(1);
    expect(events).toHaveLength(1);

    // The answer changes with the clock, and no table is written.
    quiet = true;
    await sleep(1100);
    expect(runs).toBe(3);
    expect(events).toEqual([
      { event: 'data', data: '{"quiet":false}' },
      { event: 'data', data: '{"quiet":true}' },
    ]);

    ac.abort();
    await done;
    const settled = runs;
    await sleep(1200);
    expect(runs).toBe(settled);
    expect(hub.openStreamCount('u-1')).toBe(0);
  });

  test('a run a notice asks for starts the wait again, and a stream with no interval never runs on the clock', async () => {
    for (const [rerunIntervalSeconds, want] of [
      [1, 2],
      [undefined, 2],
    ] as const) {
      const hub = createSubscriptionHub();
      const spec = presenceSpec(rerunIntervalSeconds === undefined ? {} : { rerunIntervalSeconds });
      const ac = new AbortController();
      let runs = 0;
      const response = serveSubscription({
        ctx: contextOf(spec, { subject: 'u-1', permissions: [] }),
        spec,
        subscribable: spec.subscribable!,
        hub,
        signal: ac.signal,
        recheckAuth: async () => {},
        run: async () => {
          runs += 1;
          return { v: 1 };
        },
      });
      const { done } = eventsOf(response);
      await sleep(700);
      hub.notify({ table: 'presence', key: 'p-1' });
      // 1300ms in: a clock that counted from the stream's opening would
      // have run at 1000ms; the notice's run at 700ms put it off to 1700ms.
      await sleep(600);
      expect(runs).toBe(want);
      ac.abort();
      await done;
    }
  });

  test('a run on the clock checks the caller again and ends the stream of one who no longer passes', async () => {
    const hub = createSubscriptionHub();
    const spec = presenceSpec({ rerunIntervalSeconds: 1 });
    let revoked = false;
    const response = serveSubscription({
      ctx: contextOf(spec, { subject: 'u-1', permissions: [] }),
      spec,
      subscribable: spec.subscribable!,
      hub,
      signal: new AbortController().signal,
      recheckAuth: async () => {
        if (revoked) throw unauthorized('Session revoked');
      },
      run: async () => ({ v: 1 }),
    });
    const { events, done } = eventsOf(response);
    await sleep(200);
    revoked = true;
    await done;
    expect(events.map(e => e.event)).toEqual(['data', 'error']);
    expect(JSON.parse(events[1]!.data)).toMatchObject({ status: 401 });
    expect(hub.openStreamCount('u-1')).toBe(0);
  });

  test('the interval is held to its floor, so a spec built by hand cannot ask for a busy loop', () => {
    expect(MIN_RERUN_INTERVAL_SECONDS).toBe(1);
    expect(rerunIntervalMsOf({})).toBe(0);
    expect(rerunIntervalMsOf({ rerunIntervalSeconds: 0 })).toBe(0);
    expect(rerunIntervalMsOf({ rerunIntervalSeconds: -5 })).toBe(0);
    expect(rerunIntervalMsOf({ rerunIntervalSeconds: Number.NaN })).toBe(0);
    expect(rerunIntervalMsOf({ rerunIntervalSeconds: 0.001 })).toBe(1000);
    expect(rerunIntervalMsOf({ rerunIntervalSeconds: 1 })).toBe(1000);
    expect(rerunIntervalMsOf({ rerunIntervalSeconds: 90 })).toBe(90_000);
  });

  test('a subscription on the multiplexed socket runs on the clock too', async () => {
    const hub = createSubscriptionHub();
    const spec = presenceSpec({ rerunIntervalSeconds: 1 });
    const frames: { type: string; data?: unknown }[] = [];
    const socket: MultiplexSocket = {
      send(data: string) {
        frames.push(JSON.parse(data));
        return true;
      },
      close() {},
    };
    let runs = 0;
    let quiet = false;
    const session = new MultiplexSubscriptionSession({
      socket,
      hub,
      operations: {
        presence: {
          spec,
          subscribable: spec.subscribable!,
          run: async () => {
            runs += 1;
            return { quiet };
          },
        },
      },
      baseContext: contextOf(spec, { subject: 'u-1', permissions: [] }),
    });
    await session.handleMessage(JSON.stringify(['SUB', 's1', 'presence', {}]));
    expect(frames.map(f => f.type)).toEqual(['snapshot', 'eose']);

    await sleep(1300);
    expect(runs).toBe(2);
    expect(frames).toHaveLength(2);

    quiet = true;
    await sleep(1100);
    expect(frames.map(f => f.type)).toEqual(['snapshot', 'eose', 'snapshot']);
    expect(frames[2]!.data).toEqual({ quiet: true });

    await session.handleMessage(JSON.stringify(['UNSUB', 's1']));
    const settled = runs;
    await sleep(1200);
    expect(runs).toBe(settled);
    hub.close();
  });
});
