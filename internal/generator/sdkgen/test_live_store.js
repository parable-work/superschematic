// The live client's store (#698): keys, states, shared streams and their
// close after the last reader, and the application of delta frames (#927).
// The first tests read fake streams through store.ts; the last read the
// generated live client against a Server-Sent Events server.
import { afterAll, describe, expect, test } from "bun:test";
import { pathToFileURL } from "node:url";
import path from "node:path";

const sdkDir = process.env.SDK_DIR;
if (!sdkDir) {
  throw new Error("SDK_DIR env var required");
}
const load = (file) => import(pathToFileURL(path.join(sdkDir, file)).href);
const { Store, queryKey } = await load("store.ts");
const { FixtureSubApiLive } = await load("live.ts");
const { FixtureSubApiSDK, ApiError, AuthorizationError, NetworkError } = await load("index.ts");

const tick = () => new Promise((resolve) => setTimeout(resolve, 0));
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

/**
 * A fake subscribe method: each open is a stream the test pushes values,
 * frames and failures into, and whose options it reads.
 */
function fakeSource(delta) {
  const opens = [];
  const source = {
    delta,
    open(options) {
      const queue = [];
      let wake;
      const stream = {
        options,
        closed: false,
        push(value) {
          queue.push({ value });
          wake?.();
        },
        fail(error) {
          queue.push({ error });
          wake?.();
        },
      };
      opens.push(stream);
      options.signal.addEventListener("abort", () => {
        stream.closed = true;
        wake?.();
      });
      return (async function* () {
        while (!stream.closed) {
          if (queue.length === 0) {
            await new Promise((resolve) => (wake = resolve));
            wake = undefined;
            continue;
          }
          const next = queue.shift();
          if (next.error) {
            throw next.error;
          }
          yield next.value;
        }
      })();
    },
  };
  return { source, opens };
}

describe("store keys", () => {
  test("name one entry for reordered members and trailing absent arguments", () => {
    expect(queryKey("orders.list", [{ b: 1, a: { d: 2, c: 3 } }, undefined])).toBe(
      queryKey("orders.list", [{ a: { c: 3, d: 2 }, b: 1 }])
    );
    expect(queryKey("orders.get", ["o-1"])).not.toBe(queryKey("orders.get", ["o-2"]));
    expect(queryKey("orders.get", ["o-1"])).not.toBe(queryKey("orders.list", ["o-1"]));
  });
});

describe("store entries", () => {
  test("two readers of one operation and arguments share one stream and one result", async () => {
    const store = new Store({ closeDelayMs: 10 });
    const { source, opens } = fakeSource();
    const first = store.query("orders.get", ["o-1"], source);
    let firstCalls = 0;
    let secondCalls = 0;
    const stopFirst = first.subscribe(() => firstCalls++);
    const second = store.query("orders.get", ["o-1"], source);
    expect(second).toBe(first);
    const stopSecond = second.subscribe(() => secondCalls++);
    expect(opens.length).toBe(1);
    expect(first.getSnapshot()).toEqual({ status: "loading" });

    opens[0].push({ id: "o-1", status: "paid" });
    await tick();
    expect(first.getSnapshot()).toEqual({ status: "success", data: { id: "o-1", status: "paid" } });
    expect(second.getSnapshot()).toBe(first.getSnapshot());
    expect([firstCalls, secondCalls]).toEqual([1, 1]);

    const other = store.query("orders.get", ["o-2"], source);
    const stopOther = other.subscribe(() => {});
    expect(opens.length).toBe(2);
    expect(other.getSnapshot()).toEqual({ status: "loading" });
    stopFirst();
    stopSecond();
    stopOther();
    store.close();
  });

  test("the snapshot is the same object until the state changes", async () => {
    const store = new Store();
    const { source, opens } = fakeSource();
    const query = store.query("orders.get", ["o-1"], source);
    const stop = query.subscribe(() => {});
    const loading = query.getSnapshot();
    expect(query.getSnapshot()).toBe(loading);
    opens[0].push({ id: "o-1" });
    await tick();
    const loaded = query.getSnapshot();
    expect(loaded).not.toBe(loading);
    expect(query.getSnapshot()).toBe(loaded);
    stop();
    store.close();
  });

  test("the stream closes a short time after its last reader leaves, and not while one comes back", async () => {
    const store = new Store({ closeDelayMs: 30 });
    const { source, opens } = fakeSource();
    const query = store.query("orders.get", ["o-1"], source);
    const stopFirst = query.subscribe(() => {});
    const stopSecond = query.subscribe(() => {});
    stopFirst();
    stopFirst();
    stopSecond();
    expect(store.openStreams).toBe(1);

    // A reader that comes straight back finds the stream open.
    await sleep(10);
    const stopAgain = query.subscribe(() => {});
    await sleep(40);
    expect(opens.length).toBe(1);
    expect(opens[0].closed).toBe(false);
    opens[0].push({ id: "o-1" });
    await tick();

    stopAgain();
    await sleep(10);
    expect(opens[0].closed).toBe(false);
    await sleep(40);
    expect(opens[0].closed).toBe(true);
    expect(opens[0].options.signal.aborted).toBe(true);
    expect(store.openStreams).toBe(0);
    // The entry went with its stream: a new reader starts from loading.
    const fresh = store.query("orders.get", ["o-1"], source);
    expect(fresh).not.toBe(query);
    expect(fresh.getSnapshot()).toEqual({ status: "loading" });
    const stopFresh = fresh.subscribe(() => {});
    expect(opens.length).toBe(2);
    stopFresh();
    store.close();
  });

  test("a query nobody reads opens no stream", async () => {
    const store = new Store({ closeDelayMs: 0 });
    const { source, opens } = fakeSource();
    const query = store.query("orders.get", ["o-1"], source);
    expect(query.getSnapshot()).toEqual({ status: "loading" });
    await tick();
    expect(opens.length).toBe(0);
    expect(store.openStreams).toBe(0);
  });

  test("a stream's error is the readers' state, which retry leaves for a new stream", async () => {
    const store = new Store();
    const { source, opens } = fakeSource();
    const query = store.query("orders.get", ["o-1"], source);
    const stop = query.subscribe(() => {});
    opens[0].push({ id: "o-1", status: "draft" });
    await tick();
    const denied = new AuthorizationError("Permission revoked", { code: "forbidden" });
    opens[0].fail(denied);
    await tick();
    expect(query.getSnapshot()).toEqual({ status: "error", error: denied });
    expect(store.openStreams).toBe(0);

    // A second reader of the errored entry does not reopen it; retry does.
    const stopSecond = query.subscribe(() => {});
    expect(opens.length).toBe(1);
    query.retry();
    expect(opens.length).toBe(2);
    opens[1].push({ id: "o-1", status: "paid" });
    await tick();
    expect(query.getSnapshot()).toEqual({ status: "success", data: { id: "o-1", status: "paid" } });
    stop();
    stopSecond();
    store.close();
  });

  test("an error that is not the SDK's is a NetworkError of its message", async () => {
    const store = new Store();
    const { source, opens } = fakeSource();
    const query = store.query("orders.get", ["o-1"], source);
    const stop = query.subscribe(() => {});
    opens[0].fail(new TypeError("bad frame"));
    await tick();
    const state = query.getSnapshot();
    expect(state.status).toBe("error");
    expect(state.error).toBeInstanceOf(NetworkError);
    expect(state.error.message).toBe("bad frame");
    stop();
    store.close();
  });
});

describe("delta subscriptions", () => {
  test("a list shows its rows at eose, then each item and gone as it comes", async () => {
    const store = new Store();
    const { source, opens } = fakeSource("rows");
    const query = store.query("orders.feed", [], source);
    const stop = query.subscribe(() => {});
    const stream = opens[0];
    expect(typeof stream.options.onEose).toBe("function");

    stream.push({ id: "o-1", status: "open" });
    stream.push({ id: "o-2", status: "open" });
    await tick();
    expect(query.getSnapshot()).toEqual({ status: "loading" });
    stream.options.onEose({ type: "eose", subId: "s", cursor: "c2" });
    expect(query.getSnapshot()).toEqual({
      status: "success",
      data: [
        { id: "o-1", status: "open" },
        { id: "o-2", status: "open" },
      ],
    });

    // An item replaces the row of its id in place, or adds one.
    stream.push({ id: "o-1", status: "paid" });
    stream.push({ id: "o-3", status: "open" });
    await tick();
    expect(query.getSnapshot().data).toEqual([
      { id: "o-1", status: "paid" },
      { id: "o-2", status: "open" },
      { id: "o-3", status: "open" },
    ]);

    // gone removes the row of its id, and one the list lacks changes nothing.
    stream.options.onGone({ type: "gone", subId: "s", cursor: "c4", id: "o-2" });
    const afterGone = query.getSnapshot();
    expect(afterGone.data).toEqual([
      { id: "o-1", status: "paid" },
      { id: "o-3", status: "open" },
    ]);
    stream.options.onGone({ type: "gone", subId: "s", cursor: "c5", id: "o-9" });
    expect(query.getSnapshot()).toBe(afterGone);

    // After a reset the list stays as it was until the resync's eose.
    stream.options.onReset({ type: "reset", subId: "s", reason: "cursor_expired" });
    stream.push({ id: "o-3", status: "shipped" });
    await tick();
    expect(query.getSnapshot()).toBe(afterGone);
    stream.options.onEose({ type: "eose", subId: "s", cursor: "c9" });
    expect(query.getSnapshot().data).toEqual([{ id: "o-3", status: "shipped" }]);
    stop();
    store.close();
  });

  test("a single result is replaced by each item, and gone is a 404", async () => {
    const store = new Store();
    const { source, opens } = fakeSource("row");
    const query = store.query("orders.get", ["o-1"], source);
    const stop = query.subscribe(() => {});
    const stream = opens[0];
    stream.push({ id: "o-1", status: "open" });
    await tick();
    stream.options.onEose({ type: "eose", subId: "s", cursor: "c1" });
    expect(query.getSnapshot()).toEqual({ status: "success", data: { id: "o-1", status: "open" } });
    stream.push({ id: "o-1", status: "paid" });
    await tick();
    expect(query.getSnapshot()).toEqual({ status: "success", data: { id: "o-1", status: "paid" } });
    stream.options.onGone({ type: "gone", subId: "s", cursor: "c2", id: "o-1" });
    const state = query.getSnapshot();
    expect(state.status).toBe("error");
    expect(state.error).toBeInstanceOf(ApiError);
    expect(state.error.statusCode).toBe(404);
    expect(state.error.code).toBe("gone");
    stop();
    store.close();
  });

  test("a snapshot subscription passes no frame handlers", () => {
    const store = new Store();
    const { source, opens } = fakeSource();
    const stop = store.query("orders.list", [], source).subscribe(() => {});
    expect(opens[0].options.onEose).toBeUndefined();
    expect(opens[0].options.onGone).toBeUndefined();
    stop();
    store.close();
  });
});

const encoder = new TextEncoder();
const sse = (event, data, id) => {
  let out = "";
  if (id !== undefined) out += `id: ${id}\n`;
  out += `event: ${event}\n`;
  out += `data: ${JSON.stringify(data)}\n\n`;
  return encoder.encode(out);
};

const served = { requests: [], aborts: 0 };
const server = Bun.serve({
  port: 0,
  fetch(request) {
    const url = new URL(request.url);
    served.requests.push(url.pathname + url.search);
    const open = (start) =>
      new Response(
        new ReadableStream({
          start(controller) {
            start(controller);
            request.signal.addEventListener("abort", () => {
              served.aborts++;
              try {
                controller.close();
              } catch {}
            });
          },
          cancel() {
            served.aborts++;
          },
        }),
        { headers: { "content-type": "text/event-stream; charset=utf-8" } }
      );
    if (url.pathname === "/api/orders/o-1") {
      return open((controller) => controller.enqueue(sse("data", { id: "o-1", status: "draft", total: 10 }, "1:h1")));
    }
    if (url.pathname === "/api/order-feed") {
      return open((controller) => {
        controller.enqueue(sse("item", { subId: "s1", cursor: "c1", data: { id: "o-1", status: "open", total: 10 } }, "c1"));
        controller.enqueue(sse("item", { subId: "s1", cursor: "c2", data: { id: "o-2", status: "open", total: 20 } }, "c2"));
        controller.enqueue(sse("eose", { subId: "s1", cursor: "c2" }, "c2"));
        controller.enqueue(sse("gone", { subId: "s1", cursor: "c3", id: "o-1" }, "c3"));
      });
    }
    return new Response("not found", { status: 404 });
  },
});
afterAll(() => server.stop(true));

const waitFor = async (check) => {
  for (let i = 0; i < 200; i++) {
    if (check()) return;
    await sleep(5);
  }
  throw new Error("timed out waiting");
};

describe("the generated live client", () => {
  test("two readers of getOrder share one request, which closes after the last leaves", async () => {
    served.requests = [];
    served.aborts = 0;
    const sdk = new FixtureSubApiSDK({ baseUrl: `http://localhost:${server.port}`, auth: { token: "tok-1" } });
    const live = new FixtureSubApiLive(sdk, { closeDelayMs: 20 });
    const first = live.orders.getOrder("o-1");
    const stopFirst = first.subscribe(() => {});
    const stopSecond = live.orders.getOrder("o-1").subscribe(() => {});
    await waitFor(() => first.getSnapshot().status === "success");
    expect(first.getSnapshot().data).toEqual({ id: "o-1", status: "draft", total: 10 });
    expect(live.orders.getOrder("o-1").getSnapshot()).toBe(first.getSnapshot());
    expect(served.requests).toEqual(["/api/orders/o-1"]);

    stopFirst();
    stopSecond();
    await waitFor(() => served.aborts > 0);
    expect(live.store.openStreams).toBe(0);
  });

  test("orderFeed applies the server's delta frames to the list", async () => {
    served.requests = [];
    const sdk = new FixtureSubApiSDK({ baseUrl: `http://localhost:${server.port}`, auth: { token: "tok-1" } });
    const live = new FixtureSubApiLive(sdk);
    const feed = live.orders.orderFeed({ status: "open" });
    const states = [];
    const stop = feed.subscribe(() => states.push(feed.getSnapshot()));
    expect(live.orders.orderFeed({ status: "open" })).toBe(feed);
    await waitFor(() => feed.getSnapshot().status === "success" && feed.getSnapshot().data.length === 1);
    expect(states[0].data).toEqual([
      { id: "o-1", status: "open", total: 10 },
      { id: "o-2", status: "open", total: 20 },
    ]);
    expect(feed.getSnapshot().data).toEqual([{ id: "o-2", status: "open", total: 20 }]);
    expect(served.requests).toEqual(["/api/order-feed?status=open"]);
    stop();
    live.store.close();
  });
});
