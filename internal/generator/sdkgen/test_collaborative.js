import { describe, expect, test } from 'bun:test';
import { join } from 'node:path';

const sdkDir = process.env.SDK_DIR;
if (!sdkDir) {
  throw new Error('SDK_DIR env var is required');
}

const {
  createCollaborativeSession,
  encodeBase64,
  decodeBase64,
} = await import(join(sdkDir, 'collaborative.ts'));

const { HttpClient } = await import(join(sdkDir, 'client.ts'));
const { AuthorizationError } = await import(join(sdkDir, 'types.ts'));

/**
 * Lightweight fake LoroDocLike that stores a list of imported string tokens so
 * we can test hydration, remote import, local update emission, local-echo
 * deduplication, offline queueing, and reset recreation deterministically.
 */
class FakeLoroDoc {
  constructor() {
    this.tokens = [];
    this.listeners = new Set();
  }
  export() {
    return new TextEncoder().encode(this.tokens.join('|'));
  }
  import(bytes) {
    const text = new TextDecoder().decode(bytes);
    if (text) {
      for (const tok of text.split('|')) {
        if (tok && !this.tokens.includes(tok)) {
          this.tokens.push(tok);
        }
      }
    }
  }
  commit() {}
  subscribeLocalUpdates(cb) {
    this.listeners.add(cb);
    return () => this.listeners.delete(cb);
  }
  editLocal(token) {
    this.tokens.push(token);
    const bytes = new TextEncoder().encode(token);
    for (const cb of this.listeners) {
      cb(bytes);
    }
  }
}

function makeFakeStream() {
  let onSignal = null;
  const pushQueue = [];
  let waiter = null;
  let closed = false;

  const stream = {
    pushData(frame) {
      if (waiter) {
        const w = waiter;
        waiter = null;
        w.resolve({ value: frame, done: false });
      } else {
        pushQueue.push(frame);
      }
    },
    pushSignal(sig) {
      onSignal?.(sig);
    },
    close() {
      closed = true;
      if (waiter) {
        const w = waiter;
        waiter = null;
        w.resolve({ value: undefined, done: true });
      }
    },
    subscribe(options = {}) {
      onSignal = options.onSignal ?? null;
      options.signal?.addEventListener('abort', () => stream.close());
      return {
        [Symbol.asyncIterator]() {
          return {
            next() {
              if (pushQueue.length > 0) {
                return Promise.resolve({ value: pushQueue.shift(), done: false });
              }
              if (closed) {
                return Promise.resolve({ value: undefined, done: true });
              }
              return new Promise(resolve => {
                waiter = { resolve };
              });
            },
          };
        },
      };
    },
  };
  return stream;
}

/**
 * A document that, as Loro does, holds back an edit whose base it lacks and
 * says so in what import answers. 'b2>b1' is the edit b2 made on b1.
 */
class FakeCausalDoc extends FakeLoroDoc {
  constructor() {
    super();
    this.held = [];
  }
  import(bytes) {
    this.held.push(...new TextDecoder().decode(bytes).split('|').filter(Boolean));
    for (let moved = true; moved; ) {
      const before = this.held.length;
      this.held = this.held.filter(edit => {
        const [token, base] = edit.split('>');
        if (base && !this.tokens.includes(base)) return true;
        if (!this.tokens.includes(token)) this.tokens.push(token);
        return false;
      });
      moved = this.held.length < before;
    }
    return { success: {}, pending: this.held.length > 0 ? new Map(this.held.map(edit => [edit, {}])) : null };
  }
}

const base64 = text => encodeBase64(new TextEncoder().encode(text));

/** A row's draft: every update in order, and its signals unless a test loses one. */
class FakeServer {
  constructor() {
    this.stream = makeFakeStream();
    this.updates = [{ token: 'base', seq: 1, clientId: 'server' }];
    this.reads = [];
    this.refuse = undefined;
    this.failReads = 0;
  }
  get seq() {
    return this.updates.length;
  }
  /** Another person's edit. */
  edit(token, { lose = false, inline = true, clientId = 'tab-bob' } = {}) {
    this.updates.push({ token, seq: this.seq + 1, clientId });
    const signal = {
      useId: 'collaborative',
      name: 'draftUpdate',
      data: { seq: this.seq, author: clientId, clientId, ...(inline ? { update: base64(token) } : {}), pending: false, committed: true, pendingReasons: [] },
    };
    if (!lose) this.stream.pushSignal(signal);
    return signal;
  }
  session(clientId) {
    const state = () => ({ committedSeq: this.seq, pending: false, pendingReasons: [], values: {}, contributors: [] });
    return createCollaborativeSession(
      {
        readDraft: async (params = {}) => {
          this.reads.push(params);
          if (this.failReads > 0) {
            this.failReads -= 1;
            throw new Error('network down');
          }
          const since = this.updates.filter(update => update.seq > (params.sinceSeq ?? this.seq));
          return {
            ...state(),
            draftSeq: this.seq,
            versionVector: '',
            shallow: false,
            ...(params.sinceSeq === undefined
              ? { snapshot: base64(this.updates.map(update => update.token).join('|')) }
              : { updates: since.map(({ token, seq, clientId: by }) => ({ seq, data: base64(token), author: by, clientId: by, createdAt: 0 })) }),
          };
        },
        applyUpdate: async ({ update, clientId: by }) => {
          if (this.refuse) throw this.refuse;
          this.edit(new TextDecoder().decode(decodeBase64(update)), { clientId: by });
          return { ...state(), seq: this.seq, committed: true, compacted: false };
        },
        commit: async () => ({ ...state(), committed: true, seq: this.seq, compacted: false }),
        discardDraft: async () => ({ discarded: true, seq: this.seq, snapshot: '', values: {} }),
        subscribeDraft: options => this.stream.subscribe(options),
      },
      { createDoc: () => new FakeCausalDoc(), clientId, retryDelayMs: 50 }
    );
  }
}

async function until(holds) {
  for (const end = Date.now() + 3000; Date.now() < end; await new Promise(r => setTimeout(r, 5))) {
    if (holds()) return;
  }
  throw new Error(`never held: ${holds}`);
}

describe('CollaborativeSession SDK client (#697)', () => {
  test('hydrates snapshot, deduplicates local echo, applies remote signal updates, and delivers presence', async () => {
    const stream = makeFakeStream();
    const applied = [];
    const presenceEvents = [];

    const transport = {
      async readDraft() {
        return {
          draftSeq: 1,
          committedSeq: 1,
          pending: false,
          pendingReasons: [],
          values: { title: 'Initial' },
          contributors: [],
          snapshot: encodeBase64(new TextEncoder().encode('init')),
          versionVector: '',
          shallow: false,
        };
      },
      async applyUpdate(params) {
        applied.push(params);
        return {
          seq: 2,
          committedSeq: 2,
          committed: true,
          pending: false,
          pendingReasons: [],
          values: { title: 'Updated' },
          contributors: ['user:alice'],
          lastEditor: 'user:alice',
          compacted: true,
        };
      },
      async commit() {
        return { committed: true, seq: 2, committedSeq: 2, values: { title: 'Updated' }, contributors: [], compacted: true };
      },
      async discardDraft() {
        return { discarded: true, seq: 3, snapshot: encodeBase64(new TextEncoder().encode('init')), values: { title: 'Initial' } };
      },
      async sendPresence(params) {
        return { sent: Boolean(params.clientId) };
      },
      subscribeDraft: opts => stream.subscribe(opts),
    };

    const session = createCollaborativeSession(transport, {
      createDoc: () => new FakeLoroDoc(),
      clientId: 'tab-alice',
      onPresence: ev => presenceEvents.push(ev),
    });

    await session.connect();
    expect(session.getState().status).toBe('synced');
    expect(session.doc.tokens).toEqual(['init']);

    // Local edit -> flushed with clientId 'tab-alice'
    session.doc.editLocal('alice-edit');
    await new Promise(r => setTimeout(r, 15));
    expect(applied.length).toBe(1);
    expect(applied[0].clientId).toBe('tab-alice');
    expect(new TextDecoder().decode(decodeBase64(applied[0].update))).toBe('alice-edit');
    expect(session.getState().draftSeq).toBe(2);

    // Local echo signal with same clientId is ignored without re-importing
    stream.pushSignal({
      useId: 'collaborative',
      name: 'draftUpdate',
      data: {
        seq: 2,
        author: 'user:alice',
        clientId: 'tab-alice',
        update: encodeBase64(new TextEncoder().encode('echo-should-not-import')),
        pending: false,
        committed: true,
        pendingReasons: [],
      },
    });
    await new Promise(r => setTimeout(r, 10));
    expect(session.doc.tokens).toEqual(['init', 'alice-edit']);

    // Remote edit signal from Bob imports directly into local doc
    stream.pushSignal({
      useId: 'collaborative',
      name: 'draftUpdate',
      data: {
        seq: 3,
        author: 'user:bob',
        clientId: 'tab-bob',
        update: encodeBase64(new TextEncoder().encode('bob-edit')),
        pending: false,
        committed: true,
        pendingReasons: [],
      },
    });
    await new Promise(r => setTimeout(r, 10));
    expect(session.doc.tokens).toEqual(['init', 'alice-edit', 'bob-edit']);
    expect(session.getState().draftSeq).toBe(3);

    // Presence signal from self ignored; remote presence delivered
    stream.pushSignal({
      useId: 'collaborative',
      name: 'presence',
      ephemeral: true,
      data: { clientId: 'tab-alice', state: { cursor: 1 } },
    });
    stream.pushSignal({
      useId: 'collaborative',
      name: 'presence',
      ephemeral: true,
      data: { clientId: 'tab-bob', editor: 'user:bob', state: { cursor: 7 } },
    });
    await new Promise(r => setTimeout(r, 10));
    expect(presenceEvents.length).toBe(1);
    expect(presenceEvents[0].clientId).toBe('tab-bob');
    expect(presenceEvents[0].state).toEqual({ cursor: 7 });

    session.disconnect();
    expect(session.getState().status).toBe('closed');
  });

  test('queues offline edits in order and flushes when back online', async () => {
    const stream = makeFakeStream();
    let online = false;
    const received = [];
    let seq = 1;

    const transport = {
      async readDraft() {
        return {
          draftSeq: 1,
          committedSeq: 1,
          pending: false,
          pendingReasons: [],
          values: { title: 'Base' },
          contributors: [],
          snapshot: encodeBase64(new TextEncoder().encode('base')),
          versionVector: '',
          shallow: false,
        };
      },
      async applyUpdate(params) {
        if (!online) {
          throw new Error('network down');
        }
        seq += 1;
        received.push(new TextDecoder().decode(decodeBase64(params.update)));
        return {
          seq,
          committedSeq: seq,
          committed: true,
          pending: false,
          pendingReasons: [],
          values: { title: 'Synced' },
          contributors: ['user:alice'],
          compacted: true,
        };
      },
      async commit() {
        return { committed: true, seq, committedSeq: seq, values: {}, contributors: [], compacted: true };
      },
      async discardDraft() {
        return { discarded: true, seq, snapshot: '', values: {} };
      },
      subscribeDraft: opts => stream.subscribe(opts),
    };

    const session = createCollaborativeSession(transport, {
      createDoc: () => new FakeLoroDoc(),
      clientId: 'tab-offline',
      retryDelayMs: 50,
      maxRetryDelayMs: 100,
    });

    await session.connect();

    // Emit two edits while offline
    session.doc.editLocal('offline-1');
    session.doc.editLocal('offline-2');
    await new Promise(r => setTimeout(r, 20));
    expect(session.getState().status).toBe('offline');
    expect(session.getState().queuedUpdates).toBe(2);

    // Come back online -> backoff retry drains both in FIFO order
    online = true;
    await new Promise(r => setTimeout(r, 120));
    expect(received).toEqual(['offline-1', 'offline-2']);
    expect(session.getState().status).toBe('synced');
    expect(session.getState().queuedUpdates).toBe(0);

    session.disconnect();
  });

  test('resets local LoroDoc from server snapshot on stale_base or 403 refusal', async () => {
    const stream = makeFakeStream();
    const resets = [];
    let reads = 0;

    const transport = {
      async readDraft() {
        reads += 1;
        const token = reads === 1 ? 'v1' : 'authoritative-v9';
        return {
          draftSeq: reads === 1 ? 1 : 9,
          committedSeq: reads === 1 ? 1 : 9,
          pending: false,
          pendingReasons: [],
          values: { title: token },
          contributors: [],
          snapshot: encodeBase64(new TextEncoder().encode(token)),
          versionVector: '',
          shallow: reads > 1,
        };
      },
      async applyUpdate() {
        const err = new Error('stale base');
        err.status = 409;
        err.response = { details: { vetoCode: 'stale_base' } };
        throw err;
      },
      async commit() {
        return { committed: true, seq: 9, committedSeq: 9, values: {}, contributors: [], compacted: true };
      },
      async discardDraft() {
        return { discarded: true, seq: 9, snapshot: '', values: {} };
      },
      subscribeDraft: opts => stream.subscribe(opts),
    };

    const session = createCollaborativeSession(transport, {
      createDoc: () => new FakeLoroDoc(),
      clientId: 'tab-stale',
      onReset: ev => resets.push(ev),
    });

    await session.connect();
    const initialDoc = session.doc;
    expect(initialDoc.tokens).toEqual(['v1']);

    // Local edit fails with stale_base -> queue cleared, fresh doc created with server snapshot
    session.doc.editLocal('stale-local-edit');
    await new Promise(r => setTimeout(r, 25));

    expect(resets.length).toBe(1);
    expect(resets[0].reason).toBe('stale_base');
    expect(session.doc).not.toBe(initialDoc);
    expect(session.doc.tokens).toEqual(['authoritative-v9']);
    expect(session.getState().status).toBe('synced');
    expect(session.getState().queuedUpdates).toBe(0);
    expect(session.getState().draftSeq).toBe(9);

    session.disconnect();
  });

  test('a 403 of the SDK, which says statusCode, resets the document too', async () => {
    const server = new FakeServer();
    const session = server.session('tab-reader');
    const resets = [];
    session.options.onReset = event => resets.push(event.reason);
    await session.connect();
    server.refuse = new AuthorizationError();
    session.doc.editLocal('not mine to edit');
    await until(() => resets.length === 1);
    expect(resets).toEqual(['forbidden']);
    expect(session.getState().status).toBe('synced');
    expect(session.doc.tokens).toEqual(['base']);
    session.disconnect();
  });

  test('reads what it missed when a signal is lost and later updates build on it (#1348)', async () => {
    const server = new FakeServer();
    const session = server.session('tab-alice');
    await session.connect();
    server.edit('b1', { lose: true });
    // It names b1 as its base, so the document holds it back, with no error.
    server.edit('b2>b1');
    await until(() => session.doc.tokens.includes('b2'));
    expect(session.doc.tokens).toEqual(['base', 'b1', 'b2']);
    expect(server.reads).toEqual([{ includeSnapshot: true }, { sinceSeq: 1 }]);
    server.edit('b3>b2');
    await until(() => session.doc.tokens.includes('b3'));
    expect(server.reads.length).toBe(2);
    session.disconnect();
  });

  test('reads what it missed after its own edit moved the draft past it (#1348)', async () => {
    const server = new FakeServer();
    const session = server.session('tab-alice');
    await session.connect();
    server.edit('b1', { lose: true });
    session.doc.editLocal('a1');
    await until(() => session.getState().draftSeq === 3);
    // Nothing builds on b1 here: only the gap in the sequence tells.
    await until(() => session.doc.tokens.includes('b1'));
    expect(server.reads).toEqual([{ includeSnapshot: true }, { sinceSeq: 1 }]);
    session.disconnect();
  });

  test('a signal behind an acknowledgement is not read again', async () => {
    const server = new FakeServer();
    const session = server.session('tab-alice');
    await session.connect();
    const late = server.edit('b1', { lose: true });
    session.doc.editLocal('a1');
    await until(() => session.getState().draftSeq === 3);
    server.stream.pushSignal(late);
    await new Promise(r => setTimeout(r, 600));
    expect(session.doc.tokens).toEqual(['base', 'a1', 'b1']);
    expect(server.reads.length).toBe(1);
    session.disconnect();
  });

  test('tries again when the read of what it missed fails', async () => {
    const server = new FakeServer();
    const session = server.session('tab-alice');
    await session.connect();
    server.failReads = 2;
    server.edit('b1', { inline: false });
    await until(() => session.doc.tokens.includes('b1'));
    expect(server.reads.length).toBe(4);
    session.disconnect();
  });

  test('a second connect keeps the edits still queued in the new document (#1348)', async () => {
    const server = new FakeServer();
    const session = server.session('tab-alice');
    await session.connect();
    server.refuse = new Error('network down');
    session.doc.editLocal('a1');
    await until(() => session.getState().status === 'offline');
    const before = session.doc;
    server.refuse = undefined;
    await session.connect();
    expect(session.doc).not.toBe(before);
    expect(session.doc.tokens).toEqual(['base', 'a1']);
    await until(() => server.updates.some(update => update.token === 'a1'));
    session.disconnect();
  });

  test('HttpClient.subscribe parses SSE event: signal frames into options.onSignal', async () => {
    const signals = [];
    const frames = [];
    const ssePayload = [
      'id: 1:abc\n',
      'event: data\n',
      'data: {"draftSeq":1}\n\n',
      'event: signal\n',
      'data: {"useId":"collaborative","name":"presence","ephemeral":true,"data":{"clientId":"bob"}}\n\n',
    ].join('');

    const encoder = new TextEncoder();
    const client = new HttpClient({
      baseUrl: 'http://localhost:9999',
      fetch: async () =>
        new Response(
          new ReadableStream({
            start(controller) {
              controller.enqueue(encoder.encode(ssePayload));
              controller.close();
            },
          }),
          { status: 200, headers: { 'Content-Type': 'text/event-stream' } }
        ),
    });

    const controller = new AbortController();
    for await (const item of client.subscribe(
      '/documents/1/collaborative/draft',
      {
        signal: controller.signal,
        onSignal: sig => {
          signals.push(sig);
          controller.abort();
        },
      },
      raw => raw
    )) {
      frames.push(item);
    }

    expect(frames).toEqual([{ draftSeq: 1 }]);
    expect(signals).toEqual([
      { useId: 'collaborative', name: 'presence', ephemeral: true, data: { clientId: 'bob' } },
    ]);
  });
});
