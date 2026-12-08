// Native workerd SQLite Durable Object fixture (#1084): exercises
// MemoryStoreObject + openDurableObjectMemoryStore (increment, count, claim,
// delete, pub/sub SSE fan-out) and DurableStreamObject +
// createDurableObjectStreamBroker (append, Last-Event-ID replay, owner 403)
// via wrangler.jsonc declarative `exports` with `storage: "sqlite"`.
import { DurableObject } from 'cloudflare:workers';
import {
  DurableStreamObject,
  MemoryStoreObject,
  binding,
  createDurableObjectStreamBroker,
  openDurableObjectMemoryStore,
  type DurableObjectNamespaceLike,
  type DurableObjectState,
  type DurableObjectStateLike,
  type WorkersEnv,
} from '../../../../dist/workers.js';

export class MemoryStoreDO extends DurableObject {
  readonly #inner: MemoryStoreObject;
  constructor(ctx: DurableObjectState, env: unknown) {
    super(ctx as never, env as never);
    this.#inner = new MemoryStoreObject(ctx);
  }
  override fetch(request: Request): Promise<Response> {
    return this.#inner.fetch(request);
  }
  override alarm(): Promise<void> {
    return this.#inner.alarm();
  }
}

export class StreamDO extends DurableObject {
  readonly #inner: DurableStreamObject;
  constructor(ctx: DurableObjectState, env: unknown) {
    super(ctx as never, env as never);
    this.#inner = new DurableStreamObject(ctx as unknown as DurableObjectStateLike);
  }
  override fetch(request: Request): Promise<Response> {
    return this.#inner.fetch(request);
  }
  override alarm(): Promise<void> {
    return this.#inner.alarm();
  }
}

function check(cond: unknown, msg: string): asserts cond {
  if (!cond) throw new Error(msg);
}

export default {
  async test(_controller: unknown, env: WorkersEnv): Promise<void> {
    // 1. MemoryStore over native SQLite Durable Object.
    const ns = binding(env, 'MEMORY_STORE', 'durableObject');
    const store = openDurableObjectMemoryStore(ns, {
      store: 'test-cache',
      durableObject: { binding: 'MEMORY_STORE', className: 'MemoryStoreDO', scriptName: 'wrangler-memorystore' },
    });

    const ref = { declaration: 'rate', name: 'rate:user-1' };
    check((await store.count(ref)) === 0, 'initial count should be 0');
    check((await store.increment(ref, 60_000)) === 1, 'first increment should be 1');
    check((await store.increment(ref, 60_000)) === 2, 'second increment should be 2');
    check((await store.count(ref)) === 2, 'count after increments should be 2');
    await store.delete(ref);
    check((await store.count(ref)) === 0, 'count after delete should be 0');

    const lock = { declaration: 'confirm', name: 'confirm:tok-1' };
    check((await store.claim(lock, 60_000)) === true, 'first claim should succeed');
    check((await store.claim(lock, 60_000)) === false, 'second claim should be refused');
    await store.delete(lock);
    check((await store.claim(lock, 60_000)) === true, 'claim after delete should succeed');

    // Pub/sub SSE fan-out across the Durable Object shard.
    const chRef = { declaration: 'updates', name: 'updates:orders' };
    const received: string[] = [];
    let resolveGot!: () => void;
    const got = new Promise<void>(resolve => {
      resolveGot = resolve;
    });
    const sub = await store.subscribe(chRef, data => {
      received.push(new TextDecoder().decode(data));
      resolveGot();
    });
    try {
      await store.publish(chRef, new TextEncoder().encode(JSON.stringify({ seq: 42 })));
      await got;
      check(received.length === 1 && JSON.parse(received[0]!).seq === 42, `unexpected pubsub payload: ${JSON.stringify(received)}`);
    } finally {
      await sub.unsubscribe();
    }

    // 2. DurableStreamBroker over native SQLite Durable Object.
    const streamNs = binding(env, 'STREAM_STORE', 'durableObject') as unknown as DurableObjectNamespaceLike;
    const broker = createDurableObjectStreamBroker(streamNs);
    await broker.create('turn-1', { owner: 'user-ada', metadata: { topic: 'chat' } });
    await broker.append('turn-1', 'delta', { text: 'hello' });
    await broker.append('turn-1', 'delta', { text: ' world' });
    await broker.complete('turn-1', { ok: true });

    const snap = await broker.read('turn-1', { afterSeq: 1 });
    check(snap !== null && snap.status === 'completed', `unexpected stream snapshot: ${JSON.stringify(snap)}`);
    check(snap.events.length === 2 && snap.events[0]!.seq === 2 && snap.events[1]!.seq === 3, `unexpected replay events: ${JSON.stringify(snap.events)}`);

    // Unauthorized caller must fail closed with 403.
    const denied = await broker.subscribe('turn-1', new Request('https://stream.test/s'), {
      principal: { subject: 'user-mallory', permissions: [] } as never,
    });
    check(denied.status === 403, `expected 403 for non-owner, got ${denied.status}`);

    // Owner re-attaching with Last-Event-ID replays remaining events.
    const replayRes = await broker.subscribe(
      'turn-1',
      new Request('https://stream.test/s', { headers: { 'last-event-id': '1' } }),
      { principal: { subject: 'user-ada', permissions: [] } as never }
    );
    check(replayRes.status === 200, `expected 200 for owner replay, got ${replayRes.status}`);
    const sse = await replayRes.text();
    check(sse.includes('id: 2') && sse.includes(' world') && sse.includes('id: 3'), `unexpected SSE replay body:\n${sse}`);
  },
};
