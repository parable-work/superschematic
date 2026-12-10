import { describe, expect, test } from 'bun:test';
import type { Principal } from './auth.js';
import type { OperationSpec, RequestContext } from './operation.js';
import {
  SUBSCRIPTION_KEEPALIVE_MS,
  createSubscriptionHub,
  serveSubscription,
  type OperationSubscribable,
} from './subscribe.js';

// A stream with nothing to report sends a `: keepalive` comment every
// keepaliveMs, so a server's idle timeout (Bun's, 10 seconds) does not close
// it; a client's EventSource reads no event from a comment.

function presenceSpec(): OperationSpec {
  const subscribable: OperationSubscribable = {
    watches: [{ table: 'Presence', sqlTable: 'presence' }],
    maxStreamsPerCaller: 8,
    minIntervalMs: 0,
    maxLifetimeSeconds: 60,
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

/** Collects a stream's text as it comes. */
function textOf(response: Response): { readonly text: () => string; readonly done: Promise<void> } {
  let text = '';
  const reader = response.body!.getReader();
  const decoder = new TextDecoder();
  const done = (async () => {
    for (;;) {
      const { value, done: ended } = await reader.read();
      if (ended) return;
      text += decoder.decode(value, { stream: true });
    }
  })();
  return { text: () => text, done };
}

const sleep = (ms: number): Promise<void> => new Promise(resolve => setTimeout(resolve, ms));

const keepalives = (text: string): number => text.split(': keepalive\n\n').length - 1;

describe('@subscribable stream keepalive', () => {
  test('sends a comment under a server idle timeout by default', () => {
    expect(SUBSCRIPTION_KEEPALIVE_MS).toBeGreaterThan(0);
    expect(SUBSCRIPTION_KEEPALIVE_MS * 2).toBeLessThanOrEqual(10_000);
  });

  test('a quiet stream is sent `: keepalive` comments between its frames, and none once closed', async () => {
    const hub = createSubscriptionHub();
    const spec = presenceSpec();
    const ac = new AbortController();
    let n = 0;
    const response = serveSubscription({
      ctx: contextOf(spec, { subject: 'u-1', permissions: [] }),
      spec,
      subscribable: spec.subscribable!,
      hub,
      signal: ac.signal,
      recheckAuth: async () => {},
      run: async () => ({ n: ++n }),
      keepaliveMs: 20,
    });
    const { text, done } = textOf(response);

    await sleep(130);
    expect(text()).toContain('data: {"n":1}');
    expect(keepalives(text())).toBeGreaterThanOrEqual(3);

    // A change still reaches the stream among the comments.
    hub.notifyLocal({ table: 'presence', key: 'p-1' });
    await sleep(50);
    expect(text()).toContain('data: {"n":2}');

    ac.abort();
    await done;
    const sent = keepalives(text());
    await sleep(80);
    expect(keepalives(text())).toBe(sent);
    expect(hub.openStreamCount('u-1')).toBe(0);
  });

  test('keepaliveMs 0 sends no comments', async () => {
    const hub = createSubscriptionHub();
    const spec = presenceSpec();
    const ac = new AbortController();
    const response = serveSubscription({
      ctx: contextOf(spec, { subject: 'u-1', permissions: [] }),
      spec,
      subscribable: spec.subscribable!,
      hub,
      signal: ac.signal,
      recheckAuth: async () => {},
      run: async () => ({ n: 1 }),
      keepaliveMs: 0,
    });
    const { text, done } = textOf(response);
    await sleep(100);
    expect(keepalives(text())).toBe(0);
    ac.abort();
    await done;
  });
});
