// One connection for many subscriptions (#698): the live client's reads
// share the SDK's SubscriptionClient, one socket to the API. The first tests
// read the generated live client over a fake socket and the fake server
// behind it: one socket for many reads, its close after the last read, a
// reconnect that sends every subscription again, and a subscription's error
// that stays its own. The last run it against the multiplexed socket the
// generated TypeScript server mounts, the HTTP runtime's
// MultiplexSubscriptionSession on Bun.serve, with the orders in Postgres
// and their changes through LISTEN when a database is given.
import { afterAll, beforeAll, describe, expect, test } from "bun:test";
import { createRequire } from "node:module";
import { pathToFileURL } from "node:url";
import path from "node:path";
import fs from "node:fs";

const sdkDir = process.env.SDK_DIR;
if (!sdkDir) {
  throw new Error("SDK_DIR env var required");
}
const load = (file) => import(pathToFileURL(path.join(sdkDir, file)).href);
const { FixtureSubApiLive } = await load("live.ts");
const { FixtureSubApiSDK, SubscriptionClient, ApiError } = await load("index.ts");

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
const waitFor = async (check, what = "a condition") => {
  for (let i = 0; i < 400; i++) {
    if (check()) return;
    await sleep(5);
  }
  throw new Error(`timed out waiting for ${what}`);
};

/** A socket of the fake server: what the client sent, and the events the test sends it. */
class FakeSocket {
  constructor(server, url, headers) {
    this.server = server;
    this.url = url;
    this.headers = headers;
    this.readyState = 0;
    this.frames = [];
    this.subs = new Map();
    this.listeners = new Map();
    this.closedWith = undefined;
  }
  addEventListener(type, listener) {
    if (!this.listeners.has(type)) this.listeners.set(type, []);
    this.listeners.get(type).push(listener);
  }
  emit(type, event) {
    for (const listener of this.listeners.get(type) ?? []) listener(event);
  }
  accept() {
    if (this.readyState !== 0) return;
    this.readyState = 1;
    this.emit("open", {});
  }
  send(data) {
    const frame = JSON.parse(data);
    this.frames.push(frame);
    queueMicrotask(() => this.server.receive(this, frame));
  }
  /** The client closes the socket. */
  close(code, reason) {
    if (this.readyState >= 2) return;
    this.readyState = 3;
    this.closedWith = { code, reason };
    this.emit("close", { code, reason });
  }
  /** The server drops the socket. */
  drop() {
    this.readyState = 3;
    this.emit("close", { code: 1006 });
  }
  push(frame) {
    this.emit("message", { data: JSON.stringify(frame) });
  }
}

/**
 * The fake server: a socket per factory call, accepted on the next turn,
 * and an answer to each SUB from answer(socket, subId, op, params, cursor).
 */
class FakeSocketServer {
  constructor(answer) {
    this.answer = answer;
    this.sockets = [];
    this.factory = (url, headers) => {
      const socket = new FakeSocket(this, url, headers);
      this.sockets.push(socket);
      setTimeout(() => socket.accept(), 0);
      return socket;
    };
  }
  get openSockets() {
    return this.sockets.filter((socket) => socket.readyState === 1);
  }
  receive(socket, frame) {
    if (frame[0] === "SUB") {
      const [, subId, op, params, cursor] = frame;
      socket.subs.set(subId, { op, params, cursor });
      this.answer(socket, subId, op, params ?? {}, cursor);
    } else if (frame[0] === "UNSUB") {
      socket.subs.delete(frame[1]);
    }
  }
}

/** fixture-sub-api's orders, as the fake server reads them. */
const orders = () => [
  { id: "o-1", status: "open", total: 10 },
  { id: "o-2", status: "open", total: 20 },
];

/** The fake server's answer to a SUB: each operation's frames, as a server sends them. */
function answerOrders(socket, subId, op, params) {
  if (op === "orders.getOrder") {
    if (params.id === "o-404") {
      socket.push({ type: "closed", subId, code: "not_found", status: 404, message: "no order o-404" });
      return;
    }
    const order = orders().find((row) => row.id === params.id);
    socket.push({ type: "snapshot", subId, cursor: "1:h1", data: order });
    socket.push({ type: "eose", subId, cursor: "1:h1" });
    return;
  }
  if (op === "orders.listOrders") {
    socket.push({ type: "snapshot", subId, cursor: "1:h1", data: orders() });
    socket.push({ type: "eose", subId, cursor: "1:h1" });
    return;
  }
  if (op === "orders.orderFeed") {
    for (const row of orders().filter((row) => !params.status || row.status === params.status)) {
      socket.push({ type: "item", subId, cursor: row.id, data: row });
    }
    socket.push({ type: "eose", subId, cursor: "o-2" });
  }
}

/** A live client over the fake server's sockets. */
function liveOverFake(fake, options = {}) {
  const sdk = new FixtureSubApiSDK({ baseUrl: "http://api.test", auth: { token: "tok-1" } });
  const subscriptions = sdk.subscriptions({ webSocketFactory: fake.factory, retryDelayMs: 10, maxRetryDelayMs: 20 });
  return new FixtureSubApiLive(sdk, { closeDelayMs: 10, subscriptions, ...options });
}

const SUBS = (socket) => socket.frames.filter((frame) => frame[0] === "SUB");

describe("the live client over one socket", () => {
  test("every live read shares one socket, each a subscription of its own", async () => {
    const fake = new FakeSocketServer(answerOrders);
    const live = liveOverFake(fake);
    const reads = [live.orders.getOrder("o-1"), live.orders.getOrder("o-2"), live.orders.listOrders(), live.orders.orderFeed({ status: "open" })];
    const stops = reads.map((read) => read.subscribe(() => {}));
    await waitFor(() => reads.every((read) => read.getSnapshot().status === "success"), "every read's result");

    expect(fake.sockets.length).toBe(1);
    const [socket] = fake.sockets;
    expect(socket.url).toBe("ws://api.test/api/subscriptions");
    expect(socket.headers.Authorization).toBe("Bearer tok-1");
    expect(SUBS(socket).map(([, , op, params]) => [op, params])).toEqual([
      ["orders.getOrder", { id: "o-1" }],
      ["orders.getOrder", { id: "o-2" }],
      ["orders.listOrders", {}],
      ["orders.orderFeed", { status: "open" }],
    ]);
    expect(new Set(SUBS(socket).map(([, subId]) => subId)).size).toBe(4);
    expect(reads[0].getSnapshot().data).toEqual({ id: "o-1", status: "open", total: 10 });
    expect(reads[1].getSnapshot().data).toEqual({ id: "o-2", status: "open", total: 20 });
    expect(reads[2].getSnapshot().data).toEqual(orders());
    // A delta subscription's items, applied at its eose, and a gone.
    expect(reads[3].getSnapshot().data).toEqual(orders());
    const feedSub = SUBS(socket)[3][1];
    socket.push({ type: "gone", subId: feedSub, cursor: "o-3", id: "o-1" });
    await waitFor(() => reads[3].getSnapshot().data.length === 1, "the gone row to leave");
    expect(reads[3].getSnapshot().data).toEqual([{ id: "o-2", status: "open", total: 20 }]);

    // Two readers of one read share its subscription: no new SUB.
    const again = live.orders.getOrder("o-1").subscribe(() => {});
    await sleep(5);
    expect(SUBS(socket).length).toBe(4);
    expect(live.subscriptionClient.openSubscriptions).toBe(4);
    expect(live.store.openStreams).toBe(4);

    again();
    for (const stop of stops) stop();
    live.store.close();
  });

  test("the socket closes when the last read leaves, and the next read opens another", async () => {
    const fake = new FakeSocketServer(answerOrders);
    const live = liveOverFake(fake);
    const one = live.orders.getOrder("o-1");
    const all = live.orders.listOrders();
    const stopOne = one.subscribe(() => {});
    const stopAll = all.subscribe(() => {});
    await waitFor(() => one.getSnapshot().status === "success" && all.getSnapshot().status === "success", "both results");
    const [socket] = fake.sockets;

    stopOne();
    await waitFor(() => socket.subs.size === 1, "getOrder's UNSUB");
    expect(socket.readyState).toBe(1);

    stopAll();
    await waitFor(() => socket.readyState === 3, "the socket to close");
    expect(socket.closedWith).toEqual({ code: 1000, reason: "idle" });
    expect(socket.frames.filter((frame) => frame[0] === "UNSUB").length).toBe(2);
    expect(live.subscriptionClient.openSubscriptions).toBe(0);
    expect(live.store.openStreams).toBe(0);

    const later = live.orders.getOrder("o-2");
    const stopLater = later.subscribe(() => {});
    await waitFor(() => later.getSnapshot().status === "success", "the later read's result");
    expect(fake.sockets.length).toBe(2);
    expect(SUBS(fake.sockets[1]).map(([, , op, params]) => [op, params])).toEqual([["orders.getOrder", { id: "o-2" }]]);
    stopLater();
    await waitFor(() => fake.sockets[1].readyState === 3, "the second socket to close");
  });

  test("a read that leaves before the socket opens closes it unopened", async () => {
    const fake = new FakeSocketServer(answerOrders);
    const live = liveOverFake(fake, { closeDelayMs: 0 });
    const stop = live.orders.listOrders().subscribe(() => {});
    stop();
    await sleep(30);
    expect(fake.sockets.every((socket) => socket.readyState === 3)).toBe(true);
    expect(fake.sockets.flatMap(SUBS)).toEqual([]);
  });

  test("a reconnect sends every open subscription again, each from its cursor", async () => {
    const fake = new FakeSocketServer(answerOrders);
    const live = liveOverFake(fake);
    const one = live.orders.getOrder("o-1");
    const feed = live.orders.orderFeed({ status: "open" });
    const stops = [one.subscribe(() => {}), feed.subscribe(() => {})];
    await waitFor(() => one.getSnapshot().status === "success" && feed.getSnapshot().status === "success", "both results");
    const [first] = fake.sockets;
    const subIds = SUBS(first).map(([, subId]) => subId);

    first.drop();
    await waitFor(() => fake.sockets.length === 2 && SUBS(fake.sockets[1]).length === 2, "the resubscribe");
    const second = fake.sockets[1];
    expect(SUBS(second)).toEqual([
      ["SUB", subIds[0], "orders.getOrder", { id: "o-1" }, "1:h1"],
      ["SUB", subIds[1], "orders.orderFeed", { status: "open" }, "o-2"],
    ]);
    // The resubscribed reads take the new socket's frames.
    second.push({ type: "snapshot", subId: subIds[0], cursor: "2:h2", data: { id: "o-1", status: "paid", total: 10 } });
    await waitFor(() => one.getSnapshot().data.status === "paid", "the new socket's snapshot");
    second.push({ type: "item", subId: subIds[1], cursor: "o-3", data: { id: "o-3", status: "open", total: 30 } });
    await waitFor(() => feed.getSnapshot().data.length === 3, "the new socket's item");
    expect(fake.sockets.length).toBe(2);

    for (const stop of stops) stop();
    live.store.close();
  });

  test("a subscription's error is its own: the other reads and the socket go on", async () => {
    const fake = new FakeSocketServer(answerOrders);
    const live = liveOverFake(fake);
    const missing = live.orders.getOrder("o-404");
    const list = live.orders.listOrders();
    const stops = [missing.subscribe(() => {}), list.subscribe(() => {})];
    await waitFor(() => missing.getSnapshot().status === "error" && list.getSnapshot().status === "success", "the error and the list");
    const { error } = missing.getSnapshot();
    expect(error).toBeInstanceOf(ApiError);
    expect(error.statusCode).toBe(404);
    expect(error.message).toBe("no order o-404");

    const [socket] = fake.sockets;
    expect(socket.readyState).toBe(1);
    const listSub = SUBS(socket).find(([, , op]) => op === "orders.listOrders")[1];
    socket.push({ type: "snapshot", subId: listSub, cursor: "2:h2", data: [orders()[1]] });
    await waitFor(() => list.getSnapshot().data.length === 1, "the list's next snapshot");

    // retry reads the failed one again, over the same socket.
    missing.retry();
    await waitFor(() => SUBS(socket).filter(([, , , params]) => params.id === "o-404").length === 2, "the retry's SUB");
    expect(fake.sockets.length).toBe(1);

    for (const stop of stops) stop();
    live.store.close();
  });

  test("an unauthorized socket ends every subscription on it, and closes", async () => {
    const fake = new FakeSocketServer(answerOrders);
    const live = liveOverFake(fake);
    const one = live.orders.getOrder("o-1");
    const list = live.orders.listOrders();
    const stops = [one.subscribe(() => {}), list.subscribe(() => {})];
    await waitFor(() => one.getSnapshot().status === "success" && list.getSnapshot().status === "success", "both results");
    const [socket] = fake.sockets;
    for (const [, subId] of SUBS(socket)) {
      socket.push({ type: "closed", subId, code: "unauthorized", status: 401, message: "session expired" });
    }
    await waitFor(() => one.getSnapshot().status === "error" && list.getSnapshot().status === "error", "both errors");
    expect(one.getSnapshot().error.statusCode).toBe(401);
    await waitFor(() => socket.readyState === 3, "the socket to close");
    for (const stop of stops) stop();
    live.store.close();
  });

  /** A server with no socket: it refuses each upgrade and answers each read's own stream. */
  function streamsOnlyServer() {
    const seen = { upgrades: 0, streams: [] };
    const encoder = new TextEncoder();
    const server = Bun.serve({
      port: 0,
      fetch(request) {
        const url = new URL(request.url);
        if (request.headers.get("upgrade")?.toLowerCase() === "websocket") {
          seen.upgrades++;
          return new Response("not found", { status: 404 });
        }
        if (url.pathname === "/api/orders" || url.pathname.startsWith("/api/orders/")) {
          seen.streams.push(url.pathname);
          const data = url.pathname === "/api/orders" ? orders() : orders()[0];
          return new Response(
            new ReadableStream({
              start(controller) {
                controller.enqueue(encoder.encode(`id: 1:h1\nevent: data\ndata: ${JSON.stringify(data)}\n\n`));
              },
            }),
            { headers: { "content-type": "text/event-stream" } }
          );
        }
        return new Response("not found", { status: 404 });
      },
    });
    return { server, seen };
  }

  /** Reads listOrders and then getOrder through live, each over its own stream. */
  async function readOverStreams(live, seen) {
    expect(live.subscriptionClient).toBeInstanceOf(SubscriptionClient);
    const list = live.orders.listOrders();
    const stopList = list.subscribe(() => {});
    await waitFor(() => list.getSnapshot().status === "success", "the list over its own stream");
    expect(list.getSnapshot().data).toEqual(orders());
    const attempts = seen.upgrades;

    // A later read goes straight to a stream of its own.
    const one = live.orders.getOrder("o-1");
    const stopOne = one.subscribe(() => {});
    await waitFor(() => one.getSnapshot().status === "success", "the order over its own stream");
    expect(seen.upgrades).toBe(attempts);
    expect(seen.streams).toEqual(["/api/orders", "/api/orders/o-1"]);
    stopList();
    stopOne();
    live.store.close();
  }

  test("a server with no socket at the path has each read over its own stream", async () => {
    const { server, seen } = streamsOnlyServer();
    try {
      const sdk = new FixtureSubApiSDK({ baseUrl: `http://localhost:${server.port}` });
      await readOverStreams(new FixtureSubApiLive(sdk, { closeDelayMs: 10 }), seen);
      expect(seen.upgrades).toBe(1);
    } finally {
      server.stop(true);
    }
  });

  test("a browser's WebSocket, which sends no token, has each read over its own stream", async () => {
    const { server, seen } = streamsOnlyServer();
    const saved = globalThis.WebSocket;
    const made = [];
    // As a browser's: the second argument is the protocols, and an object is no protocol.
    globalThis.WebSocket = class BrowserWebSocket extends saved {
      constructor(url, protocols) {
        if (protocols !== undefined && typeof protocols !== "string" && !Array.isArray(protocols)) {
          throw new SyntaxError("The subprotocol '[object Object]' is invalid.");
        }
        super(url, protocols);
        made.push(url);
      }
    };
    try {
      const sdk = new FixtureSubApiSDK({ baseUrl: `http://localhost:${server.port}`, auth: { token: "tok-1" } });
      await readOverStreams(new FixtureSubApiLive(sdk, { closeDelayMs: 10 }), seen);
      expect(made).toEqual([]);
      expect(seen.upgrades).toBe(0);
    } finally {
      globalThis.WebSocket = saved;
      server.stop(true);
    }
  });

  test("subscriptions: 'sse', or a runtime with no WebSocket, reads each over its own stream", () => {
    const sdk = new FixtureSubApiSDK({ baseUrl: "http://api.test" });
    expect(new FixtureSubApiLive(sdk).subscriptionClient).toBeInstanceOf(SubscriptionClient);
    expect(new FixtureSubApiLive(sdk, { subscriptions: "sse" }).subscriptionClient).toBeUndefined();
    const saved = globalThis.WebSocket;
    try {
      globalThis.WebSocket = undefined;
      expect(new FixtureSubApiLive(sdk).subscriptionClient).toBeUndefined();
    } finally {
      globalThis.WebSocket = saved;
    }
  });
});

// The multiplexed socket of a generated TypeScript server: the HTTP
// runtime's MultiplexSubscriptionSession, mounted on Bun.serve as the
// server's main.ts mounts it. HTTP_RUNTIME_DIR is runtime/http/typescript,
// built; DATABASE_URL, when set, holds the orders in a table of their own
// and carries each change through pg_notify and the runtime's LISTEN.
const runtimeDir = process.env.HTTP_RUNTIME_DIR;
const databaseUrl = process.env.DATABASE_URL;
const runtimeBuilt = !!runtimeDir && fs.existsSync(path.join(runtimeDir, "dist", "multiplex.js"));

describe.skipIf(!runtimeBuilt)("the live client against a server's multiplexed socket", () => {
  const dist = (file) => import(pathToFileURL(path.join(runtimeDir, "dist", file)).href);
  const table = `live_mux_orders_${process.pid}`;
  const served = { upgrades: 0, closes: 0, sessions: [], sockets: [], writes: [] };
  let hub;
  let listener;
  let pool;
  let server;
  let memory;

  /** The orders: a table of Postgres, or rows in memory. */
  const store = {
    async all() {
      if (pool) {
        return (await pool.query(`SELECT id, status, total FROM ${table} ORDER BY id`)).rows;
      }
      return [...memory.values()].sort((a, b) => a.id.localeCompare(b.id));
    },
    async get(id) {
      return (await store.all()).find((row) => row.id === id);
    },
    async set(row) {
      if (pool) {
        await pool.query(
          `INSERT INTO ${table} (id, status, total) VALUES ($1, $2, $3)
           ON CONFLICT (id) DO UPDATE SET status = EXCLUDED.status, total = EXCLUDED.total`,
          [row.id, row.status, row.total]
        );
        await pool.query("SELECT pg_notify('superschematic_changes', $1)", [JSON.stringify({ table, key: row.id })]);
        return;
      }
      memory.set(row.id, row);
      hub.notify({ table, key: row.id });
    },
  };

  beforeAll(async () => {
    const { MultiplexSubscriptionSession } = await dist("multiplex.js");
    const { createSubscriptionHub } = await dist("subscribe.js");
    const { HttpProblem } = await dist("problem.js");
    hub = createSubscriptionHub();
    memory = new Map();
    if (databaseUrl) {
      const pg = createRequire(path.join(runtimeDir, "package.json"))("pg");
      pool = new pg.Pool({ connectionString: databaseUrl, max: 2 });
      await pool.query(`DROP TABLE IF EXISTS ${table}`);
      await pool.query(`CREATE TABLE ${table} (id text PRIMARY KEY, status text NOT NULL, total integer NOT NULL)`);
      const { createPostgresSubscriptionListener } = await dist("postgres.js");
      listener = createPostgresSubscriptionListener({ url: databaseUrl }, hub, {
        // The listener connects the client itself.
        createClient: async () => new pg.Client({ connectionString: databaseUrl }),
      });
      await listener.start();
    }
    for (const row of orders()) {
      await store.set(row);
    }

    const subscribable = (extra = {}) => ({
      watches: [{ table: "Order", sqlTable: table, ...(extra.key ? { key: extra.key } : {}) }],
      maxStreamsPerCaller: 8,
      minIntervalMs: 0,
      maxLifetimeSeconds: 3600,
      ...(extra.mode ? { mode: extra.mode, cursorField: "id" } : {}),
    });
    // Each operation's spec as the generated router writes it: the session
    // names the subscription's path from it.
    const specOf = (name, path, pathParams = [], queryParams = []) => ({
      name,
      namespace: "orders",
      method: "GET",
      path,
      pathParams,
      queryParams,
      bodyParams: [],
      auth: { public: true, required: false, permissions: [] },
      manual: false,
    });
    const operations = {
      "orders.getOrder": {
        spec: specOf("getOrder", "/api/orders/{id}", [{ name: "id", kind: "string", required: true }]),
        subscribable: subscribable({ key: "id" }),
        run: async (_ctx, params) => {
          const row = await store.get(params.id);
          if (!row) throw new HttpProblem(404, `no order ${params.id}`, { code: "not_found" });
          return row;
        },
      },
      "orders.listOrders": { spec: specOf("listOrders", "/api/orders"), subscribable: subscribable(), run: () => store.all() },
      "orders.orderFeed": {
        spec: specOf("orderFeed", "/api/order-feed", [], [{ name: "status", kind: "string", required: false }]),
        subscribable: subscribable({ mode: "delta" }),
        run: async (_ctx, params) => (await store.all()).filter((row) => !params.status || row.status === params.status),
      },
    };

    server = Bun.serve({
      port: 0,
      fetch(request, srv) {
        const url = new URL(request.url);
        if (url.pathname === "/api/subscriptions" && request.headers.get("upgrade")?.toLowerCase() === "websocket") {
          let socketRef;
          const proxySocket = {
            send: (data) => (socketRef ? socketRef.send(data) : false),
            get bufferedAmount() {
              return socketRef?.bufferedAmount;
            },
            close: (code, reason) => socketRef?.close(code, reason),
          };
          const session = new MultiplexSubscriptionSession({
            socket: proxySocket,
            hub,
            operations,
            baseContext: { requestId: "req-ws", headers: request.headers, query: url.searchParams },
          });
          served.upgrades++;
          served.sessions.push(session);
          const data = { session, bind: (ws) => (socketRef = ws) };
          return srv.upgrade(request, { data }) ? undefined : new Response("upgrade failed", { status: 400 });
        }
        if (request.method === "PATCH" && url.pathname.startsWith("/api/orders/")) {
          return (async () => {
            const id = url.pathname.slice("/api/orders/".length);
            const { status } = await request.json();
            const row = await store.get(id);
            if (!row) return Response.json({ title: "Not Found", status: 404, detail: `no order ${id}` }, { status: 404 });
            const changed = { ...row, status };
            served.writes.push(changed);
            await store.set(changed);
            return Response.json({ data: changed, meta: { requestId: "req-1" } });
          })();
        }
        return new Response("not found", { status: 404 });
      },
      websocket: {
        open(ws) {
          ws.data.bind(ws);
          served.sockets.push(ws);
        },
        message(ws, message) {
          void ws.data.session.handleMessage(typeof message === "string" ? message : new TextDecoder().decode(message));
        },
        close(ws) {
          served.closes++;
          ws.data.session.handleSocketClose();
        },
      },
    });
  });

  afterAll(async () => {
    server?.stop(true);
    await listener?.close();
    if (pool) {
      await pool.query(`DROP TABLE IF EXISTS ${table}`);
      await pool.end();
    }
    hub?.close();
  });

  const client = () => {
    const sdk = new FixtureSubApiSDK({ baseUrl: `http://localhost:${server.port}` });
    // A short quiet window: the server may send a read's next result before
    // the write's answer reaches the client, and the mark then goes at the
    // window's end (store.ts).
    return new FixtureSubApiLive(sdk, { closeDelayMs: 10, staleSettleMs: 100, subscriptions: sdk.subscriptions({ retryDelayMs: 10, maxRetryDelayMs: 50 }) });
  };

  test("the reads share one socket, and a write reaches each of them", async () => {
    const upgrades = served.upgrades;
    const closes = served.closes;
    const live = client();
    const one = live.orders.getOrder("o-1");
    const other = live.orders.getOrder("o-2");
    const list = live.orders.listOrders();
    const feed = live.orders.orderFeed({ status: "open" });
    const stops = [one, other, list, feed].map((read) => read.subscribe(() => {}));
    await waitFor(() => [one, other, list, feed].every((read) => read.getSnapshot().status === "success"), "every read's result");
    expect(served.upgrades - upgrades).toBe(1);
    const session = served.sessions.at(-1);
    expect(session.activeCount).toBe(4);
    expect(list.getSnapshot().data).toEqual(orders());
    expect(feed.getSnapshot().data).toEqual(orders());

    // An optimistic write: the change shows at once and the reads that watch
    // Order are stale, until the server's answer and their next result.
    const write = live.write("orders.updateOrderStatus", ["o-1", "paid"], {
      optimistic: {
        "orders.listOrders": (rows) => rows.map((row) => (row.id === "o-1" ? { ...row, status: "paid" } : row)),
      },
    });
    expect(list.getSnapshot()).toMatchObject({ status: "success", stale: true });
    expect(list.getSnapshot().data[0].status).toBe("paid");
    expect(await write).toEqual({ id: "o-1", status: "paid", total: 10 });

    await waitFor(() => !list.getSnapshot().stale && one.getSnapshot().data.status === "paid", "the change through the socket");
    expect(list.getSnapshot()).toEqual({
      status: "success",
      data: [
        { id: "o-1", status: "paid", total: 10 },
        { id: "o-2", status: "open", total: 20 },
      ],
    });
    // The feed of open orders: o-1 left it.
    await waitFor(() => feed.getSnapshot().data.length === 1, "the feed's gone");
    expect(feed.getSnapshot().data).toEqual([{ id: "o-2", status: "open", total: 20 }]);
    expect(served.upgrades - upgrades).toBe(1);

    // The socket closes after the last read leaves.
    for (const stop of stops) stop();
    await waitFor(() => served.closes - closes === 1, "the socket to close");
    expect(session.activeCount).toBe(0);
    live.store.close();
    await store.set({ id: "o-1", status: "open", total: 10 });
  });

  test("a read's error is its own, and a reconnect sends every subscription again", async () => {
    const upgrades = served.upgrades;
    const live = client();
    const missing = live.orders.getOrder("o-404");
    const list = live.orders.listOrders();
    const one = live.orders.getOrder("o-2");
    const stops = [missing, list, one].map((read) => read.subscribe(() => {}));
    await waitFor(() => missing.getSnapshot().status === "error" && list.getSnapshot().status === "success" && one.getSnapshot().status === "success", "the results");
    expect(missing.getSnapshot().error.statusCode).toBe(404);
    expect(served.sessions.at(-1).activeCount).toBe(2);

    // The server drops the socket: the client opens another and sends both
    // open subscriptions again.
    served.sockets.at(-1).close(1011, "restart");
    await waitFor(() => served.upgrades - upgrades === 2 && served.sessions.at(-1).activeCount === 2, "the resubscribe");
    await store.set({ id: "o-2", status: "shipped", total: 20 });
    await waitFor(() => one.getSnapshot().data?.status === "shipped", "the change over the new socket");
    await waitFor(() => list.getSnapshot().data.some((row) => row.status === "shipped"), "the list's change");
    expect(missing.getSnapshot().status).toBe("error");

    for (const stop of stops) stop();
    live.store.close();
    await store.set({ id: "o-2", status: "open", total: 20 });
  });
});
