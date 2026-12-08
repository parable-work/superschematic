// The live client's store (#698): keys, states, shared streams and their
// close after the last reader, the application of delta frames (#927),
// optimistic writes and their undo and drop, stale results after a write to
// a table they watch, paged lists, and Idempotency-Keys. The first tests
// read fake streams through store.ts; the last read the generated live
// client against a Server-Sent Events server.
import { afterAll, describe, expect, test } from "bun:test";
import { pathToFileURL } from "node:url";
import path from "node:path";

const sdkDir = process.env.SDK_DIR;
if (!sdkDir) {
  throw new Error("SDK_DIR env var required");
}
const load = (file) => import(pathToFileURL(path.join(sdkDir, file)).href);
const { Store, queryKey, withIdempotencyKey } = await load("store.ts");
const { FixtureSubApiLive } = await load("live.ts");
const { FixtureSubApiSDK, ApiError, AuthorizationError, NetworkError } = await load("index.ts");

const tick = () => new Promise((resolve) => setTimeout(resolve, 0));
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

/**
 * A fake subscribe method: each open is a stream the test pushes values,
 * frames and failures into, and whose options it reads.
 */
function fakeSource(delta, extra = {}) {
  const opens = [];
  const source = {
    ...extra,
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

/** A write the test answers: settle resolves or rejects the call Store.write sent. */
function deferredCall() {
  let resolve;
  let reject;
  const promise = new Promise((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { send: () => promise, resolve, reject };
}

/** A store with two cached results of orders.list and one of orders.get, each with a reader, all watching Order. */
async function cachedOrders(storeOptions = {}) {
  const store = new Store({ staleSettleMs: 40, ...storeOptions });
  const list = fakeSource(undefined, { tables: ["Order"], minIntervalMs: 0 });
  const get = fakeSource(undefined, { tables: ["Order", "LineItem"], minIntervalMs: 0 });
  const other = fakeSource(undefined, { tables: ["Product"], minIntervalMs: 0 });
  const open = store.query("orders.list", [{ status: "open" }], list.source);
  const all = store.query("orders.list", [], list.source);
  const one = store.query("orders.get", ["o-1"], get.source);
  const product = store.query("products.get", ["p-1"], other.source);
  const stops = [open, all, one, product].map((query) => query.subscribe(() => {}));
  list.opens[0].push([{ id: "o-1", status: "open" }]);
  list.opens[1].push([
    { id: "o-1", status: "open" },
    { id: "o-2", status: "paid" },
  ]);
  get.opens[0].push({ id: "o-1", status: "open" });
  other.opens[0].push({ id: "p-1", name: "tea" });
  await tick();
  return {
    store,
    open,
    all,
    one,
    product,
    streams: { open: list.opens[0], all: list.opens[1], one: get.opens[0], product: other.opens[0] },
    stop() {
      stops.forEach((stop) => stop());
      store.close();
    },
  };
}

const markPaid = {
  "orders.list": (rows) => rows.map((row) => (row.id === "o-1" ? { ...row, status: "paid" } : row)),
  "orders.get": (order) => ({ ...order, status: "paid" }),
};

describe("optimistic writes", () => {
  test("the change shows at once on every cached result of the operations it names, and nowhere else", async () => {
    const orders = await cachedOrders();
    const productBefore = orders.product.getSnapshot();
    const call = deferredCall();
    const args = [];
    const write = orders.store.write(call.send, {
      optimistic: {
        "orders.list": (rows, listArgs) => {
          args.push(listArgs);
          return markPaid["orders.list"](rows);
        },
        "orders.get": markPaid["orders.get"],
      },
    });
    expect(orders.open.getSnapshot()).toEqual({ status: "success", data: [{ id: "o-1", status: "paid" }] });
    expect(orders.all.getSnapshot().data).toEqual([
      { id: "o-1", status: "paid" },
      { id: "o-2", status: "paid" },
    ]);
    expect(orders.one.getSnapshot()).toEqual({ status: "success", data: { id: "o-1", status: "paid" } });
    expect(orders.product.getSnapshot()).toBe(productBefore);
    // Each result's change is given that result's arguments.
    expect(args).toContainEqual([{ status: "open" }]);
    expect(args).toContainEqual([]);
    call.resolve({ id: "o-1", status: "paid" });
    expect(await write).toEqual({ id: "o-1", status: "paid" });
    orders.stop();
  });

  test("a write that fails takes its change back and rejects", async () => {
    const orders = await cachedOrders();
    const before = orders.one.getSnapshot();
    const call = deferredCall();
    const write = orders.store.write(call.send, { optimistic: markPaid });
    expect(orders.one.getSnapshot().data.status).toBe("paid");
    const denied = new ApiError("Conflict", 409, { code: "conflict" });
    call.reject(denied);
    await expect(write).rejects.toBe(denied);
    expect(orders.one.getSnapshot()).toBe(before);
    expect(orders.open.getSnapshot().data).toEqual([{ id: "o-1", status: "open" }]);
    orders.stop();
  });

  test("the change stays on results the stream sends before the answer, and goes at the first one after it", async () => {
    const orders = await cachedOrders({ staleSettleMs: 5000 });
    const call = deferredCall();
    const write = orders.store.write(call.send, {
      optimistic: { "orders.get": (order) => ({ ...order, status: "paid" }) },
    });
    // A result from before the write reached the server: the change applies to it.
    orders.streams.one.push({ id: "o-1", status: "open", note: "gift" });
    await tick();
    expect(orders.one.getSnapshot().data).toEqual({ id: "o-1", status: "paid", note: "gift" });

    call.resolve({ id: "o-1", status: "paid" });
    await write;
    // Answered, the change stays until the stream answers too.
    expect(orders.one.getSnapshot().data.status).toBe("paid");
    orders.streams.one.push({ id: "o-1", status: "shipped", note: "gift" });
    await tick();
    expect(orders.one.getSnapshot()).toEqual({ status: "success", data: { id: "o-1", status: "shipped", note: "gift" } });
    orders.stop();
  });

  test("an answered change goes after the quiet window when the stream sends nothing", async () => {
    // A write that changed nothing a result shows gets no result from its stream.
    const orders = await cachedOrders({ staleSettleMs: 30 });
    const before = orders.one.getSnapshot();
    const write = orders.store.write(async () => "ok", { optimistic: markPaid });
    expect(orders.one.getSnapshot().data.status).toBe("paid");
    await write;
    await sleep(10);
    expect(orders.one.getSnapshot().data.status).toBe("paid");
    await sleep(40);
    expect(orders.one.getSnapshot()).toBe(before);
    orders.stop();
  });

  test("two writes' changes apply in the order they were sent, and one failing leaves the other", async () => {
    const orders = await cachedOrders();
    const first = deferredCall();
    const second = deferredCall();
    const firstWrite = orders.store.write(first.send, {
      optimistic: { "orders.get": (order) => ({ ...order, notes: [...(order.notes ?? []), "a"] }) },
    });
    const secondWrite = orders.store.write(second.send, {
      optimistic: { "orders.get": (order) => ({ ...order, notes: [...(order.notes ?? []), "b"] }) },
    });
    expect(orders.one.getSnapshot().data.notes).toEqual(["a", "b"]);
    first.reject(new NetworkError("offline"));
    await expect(firstWrite).rejects.toBeInstanceOf(NetworkError);
    expect(orders.one.getSnapshot().data.notes).toEqual(["b"]);
    second.resolve("ok");
    await secondWrite;
    orders.stop();
  });

  test("a change that throws shows nothing, and the write is still sent", async () => {
    const orders = await cachedOrders();
    const before = orders.one.getSnapshot();
    let sent = 0;
    await orders.store.write(
      async () => {
        sent++;
        return "ok";
      },
      {
        optimistic: {
          "orders.get": () => {
            throw new Error("bad change");
          },
        },
      }
    );
    expect(sent).toBe(1);
    expect(orders.one.getSnapshot().data).toEqual(before.data);
    orders.stop();
  });
});

describe("stale results", () => {
  test("a write marks stale the results that watch its table, until its stream answers after the write's answer", async () => {
    const orders = await cachedOrders({ staleSettleMs: 5000 });
    const productBefore = orders.product.getSnapshot();
    const call = deferredCall();
    const write = orders.store.write(call.send, { tables: ["LineItem"] });
    // Only orders.get watches LineItem.
    expect(orders.one.getSnapshot()).toEqual({ status: "success", data: { id: "o-1", status: "open" }, stale: true });
    expect(orders.open.getSnapshot().stale).toBeUndefined();
    expect(orders.product.getSnapshot()).toBe(productBefore);

    // A result from before the answer does not answer the write.
    orders.streams.one.push({ id: "o-1", status: "open", lines: 1 });
    await tick();
    expect(orders.one.getSnapshot().stale).toBe(true);
    call.resolve("ok");
    await write;
    expect(orders.one.getSnapshot().stale).toBe(true);
    orders.streams.one.push({ id: "o-1", status: "open", lines: 2 });
    await tick();
    expect(orders.one.getSnapshot()).toEqual({ status: "success", data: { id: "o-1", status: "open", lines: 2 } });
    orders.stop();
  });

  test("a failed write's mark goes at once, and an answered one's after the quiet window", async () => {
    const orders = await cachedOrders({ staleSettleMs: 30 });
    const failing = deferredCall();
    const failed = orders.store.write(failing.send, { tables: ["Order"] });
    expect(orders.open.getSnapshot().stale).toBe(true);
    expect(orders.all.getSnapshot().stale).toBe(true);
    failing.reject(new NetworkError("offline"));
    await expect(failed).rejects.toBeInstanceOf(NetworkError);
    expect(orders.open.getSnapshot().stale).toBeUndefined();

    await orders.store.write(async () => "ok", { tables: ["Order"] });
    expect(orders.open.getSnapshot().stale).toBe(true);
    await sleep(60);
    expect(orders.open.getSnapshot().stale).toBeUndefined();
    expect(orders.open.getSnapshot().data).toEqual([{ id: "o-1", status: "open" }]);
    orders.stop();
  });

  test("the quiet window waits the operation's minIntervalMs beyond staleSettleMs", async () => {
    const store = new Store({ staleSettleMs: 10 });
    const { source, opens } = fakeSource(undefined, { tables: ["Order"], minIntervalMs: 60 });
    const query = store.query("orders.list", [], source);
    const stop = query.subscribe(() => {});
    opens[0].push([]);
    await tick();
    await store.write(async () => "ok", { tables: ["Order"] });
    await sleep(30);
    expect(query.getSnapshot().stale).toBe(true);
    await sleep(60);
    expect(query.getSnapshot().stale).toBeUndefined();
    stop();
    store.close();
  });
});

/** Pages the test answers: the query of the page at each cursor, its streams, and the opens. */
function fakePages(store, operation = "orders.paged") {
  const sources = new Map();
  const sourceAt = (cursor) => {
    if (!sources.has(cursor)) {
      sources.set(cursor, fakeSource(undefined, { tables: ["Order"], minIntervalMs: 0 }));
    }
    return sources.get(cursor);
  };
  return {
    page: (cursor) => store.query(operation, [{ cursor }], sourceAt(cursor).source),
    stream: (cursor) => sourceAt(cursor).opens.at(-1),
    opened: (cursor) => sources.get(cursor)?.opens.length ?? 0,
  };
}

const row = (id, status = "open") => ({ id, status });

describe("paged lists", () => {
  test("read a page at a time: the first, then each next that loadMore reads", async () => {
    const store = new Store({ closeDelayMs: 10 });
    const pages = fakePages(store);
    const list = store.paged("orders.paged", [{}], pages.page);
    expect(store.paged("orders.paged", [{}], pages.page)).not.toBe(list);
    const stop = list.subscribe(() => {});
    expect(store.paged("orders.paged", [{}], pages.page)).toBe(list);
    expect(list.getSnapshot()).toEqual({ status: "loading" });
    expect(pages.opened(undefined)).toBe(1);

    pages.stream(undefined).push({ items: [row("o-1"), row("o-2")], next: "c2" });
    await tick();
    const first = list.getSnapshot();
    expect(first).toEqual({ status: "success", data: [row("o-1"), row("o-2")], pages: 1, hasMore: true, loadingMore: false });
    expect(list.getSnapshot()).toBe(first);

    list.loadMore();
    expect(pages.opened("c2")).toBe(1);
    expect(list.getSnapshot()).toMatchObject({ data: [row("o-1"), row("o-2")], pages: 1, hasMore: false, loadingMore: true });
    // loadMore while the next page is read reads nothing more.
    list.loadMore();
    expect(pages.opened("c2")).toBe(1);

    // A row two pages hold shows once, at its first.
    pages.stream("c2").push({ items: [row("o-2"), row("o-3")], next: null });
    await tick();
    expect(list.getSnapshot()).toEqual({
      status: "success",
      data: [row("o-1"), row("o-2"), row("o-3")],
      pages: 2,
      hasMore: false,
      loadingMore: false,
    });
    // The last page has no next: loadMore reads nothing.
    list.loadMore();
    expect(store.openStreams).toBe(2);
    stop();
    await sleep(40);
    expect(store.openStreams).toBe(0);
    expect(store.paged("orders.paged", [{}], pages.page)).not.toBe(list);
  });

  test("a page whose next moves is read again at the new cursor, showing its rows until the new page loads", async () => {
    const store = new Store();
    const pages = fakePages(store);
    const list = store.paged("orders.paged", [{}], pages.page);
    const stop = list.subscribe(() => {});
    pages.stream(undefined).push({ items: [row("o-1"), row("o-2")], next: "c2" });
    await tick();
    list.loadMore();
    pages.stream("c2").push({ items: [row("o-3")], next: null });
    await tick();

    // A row is inserted on the first page: its next moves to c1b.
    pages.stream(undefined).push({ items: [row("o-0"), row("o-1")], next: "c1b" });
    await tick();
    expect(pages.opened("c1b")).toBe(1);
    expect(list.getSnapshot()).toMatchObject({
      status: "success",
      data: [row("o-0"), row("o-1"), row("o-3")],
      pages: 2,
      loadingMore: false,
    });
    pages.stream("c1b").push({ items: [row("o-2"), row("o-3")], next: null });
    await tick();
    expect(list.getSnapshot().data).toEqual([row("o-0"), row("o-1"), row("o-2"), row("o-3")]);
    // The page at the old cursor has no reader now: it closes after the close delay.
    expect(pages.stream("c2").closed).toBe(false);

    // The first page shrinks to the whole list: the page after it goes.
    pages.stream(undefined).push({ items: [row("o-1")], next: null });
    await tick();
    expect(list.getSnapshot()).toEqual({ status: "success", data: [row("o-1")], pages: 1, hasMore: false, loadingMore: false });
    stop();
    store.close();
  });

  test("the first page's error is the list's; a later page's is moreError, which retry reads again", async () => {
    const store = new Store();
    const pages = fakePages(store);
    const list = store.paged("orders.paged", [{}], pages.page);
    const stop = list.subscribe(() => {});
    pages.stream(undefined).push({ items: [row("o-1")], next: "c2" });
    await tick();
    list.loadMore();
    const unavailable = new ApiError("Unavailable", 503, { code: "unavailable" });
    pages.stream("c2").fail(unavailable);
    await tick();
    expect(list.getSnapshot()).toEqual({
      status: "success",
      data: [row("o-1")],
      pages: 1,
      hasMore: false,
      loadingMore: false,
      moreError: unavailable,
    });
    list.retry();
    expect(pages.opened("c2")).toBe(2);
    pages.stream("c2").push({ items: [row("o-2")], next: null });
    await tick();
    expect(list.getSnapshot().data).toEqual([row("o-1"), row("o-2")]);
    expect(list.getSnapshot().moreError).toBeUndefined();
    stop();
    store.close();
  });

  test("an error of the first page is the list's state", async () => {
    const store = new Store();
    const pages = fakePages(store);
    const list = store.paged("orders.paged", [{}], pages.page);
    const stop = list.subscribe(() => {});
    const denied = new AuthorizationError("Permission revoked", { code: "forbidden" });
    pages.stream(undefined).fail(denied);
    await tick();
    expect(list.getSnapshot()).toEqual({ status: "error", error: denied });
    stop();
    store.close();
  });

  test("a write's optimistic change and stale mark reach each page", async () => {
    const store = new Store({ staleSettleMs: 5000 });
    const pages = fakePages(store);
    const list = store.paged("orders.paged", [{}], pages.page);
    const stop = list.subscribe(() => {});
    pages.stream(undefined).push({ items: [row("o-1")], next: "c2" });
    await tick();
    list.loadMore();
    pages.stream("c2").push({ items: [row("o-2")], next: null });
    await tick();
    const call = deferredCall();
    const write = store.write(call.send, {
      tables: ["Order"],
      optimistic: {
        "orders.paged": (page) => ({ ...page, items: page.items.map((item) => ({ ...item, status: "paid" })) }),
      },
    });
    expect(list.getSnapshot()).toMatchObject({ data: [row("o-1", "paid"), row("o-2", "paid")], stale: true });
    call.resolve("ok");
    await write;
    pages.stream(undefined).push({ items: [row("o-1", "paid")], next: "c2" });
    pages.stream("c2").push({ items: [row("o-2", "paid")], next: null });
    await tick();
    expect(list.getSnapshot()).toEqual({
      status: "success",
      data: [row("o-1", "paid"), row("o-2", "paid")],
      pages: 2,
      hasMore: false,
      loadingMore: false,
    });
    stop();
    store.close();
  });
});

describe("idempotency keys", () => {
  test("go in the options argument, keeping a signal and a key the caller gave", () => {
    const signal = new AbortController().signal;
    expect(withIdempotencyKey([42], 1, "k-1")).toEqual([42, { idempotencyKey: "k-1" }]);
    expect(withIdempotencyKey([], 1, "k-1")).toEqual([undefined, { idempotencyKey: "k-1" }]);
    expect(withIdempotencyKey([42, signal], 1, "k-1")).toEqual([42, { signal, idempotencyKey: "k-1" }]);
    expect(withIdempotencyKey([42, { idempotencyKey: "mine" }], 1, "k-1")).toEqual([42, { idempotencyKey: "mine" }]);
    expect(withIdempotencyKey([42], 1, undefined)).toEqual([42]);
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

const served = { requests: [], aborts: 0, writes: [], lists: [], refusePosts: 0 };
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
    const problem = (status, code) =>
      new Response(JSON.stringify({ type: "about:blank", title: code, status, detail: code, code }), {
        status,
        headers: { "content-type": "application/problem+json" },
      });
    if (request.method !== "GET") {
      return request.text().then((body) => {
        served.writes.push({
          method: request.method,
          path: url.pathname,
          key: request.headers.get("idempotency-key"),
          body: body ? JSON.parse(body) : undefined,
        });
        if (request.method === "PATCH" && url.pathname.startsWith("/api/orders/")) {
          const id = url.pathname.slice("/api/orders/".length);
          if (id === "o-refused") {
            return problem(409, "conflict");
          }
          return Response.json({ data: { id, status: JSON.parse(body).status, total: 10 }, meta: { requestId: "req-1" } });
        }
        if (request.method === "POST" && url.pathname === "/api/orders") {
          if (served.refusePosts > 0) {
            served.refusePosts--;
            return problem(422, "unprocessable");
          }
          return Response.json({ data: { id: "o-9", status: "placed", total: JSON.parse(body).total }, meta: { requestId: "req-2" } });
        }
        return new Response("not found", { status: 404 });
      });
    }
    if (url.pathname === "/api/orders/o-1") {
      return open((controller) => controller.enqueue(sse("data", { id: "o-1", status: "draft", total: 10 }, "1:h1")));
    }
    if (url.pathname === "/api/orders") {
      return open((controller) => {
        served.lists.push(controller);
        controller.enqueue(sse("data", [{ id: "o-1", status: "draft", total: 10 }], "1:h1"));
      });
    }
    if (url.pathname === "/api/orders-paged") {
      const cursor = url.searchParams.get("cursor");
      return open((controller) => {
        if (cursor === "c2") {
          controller.enqueue(sse("data", { items: [{ id: "o-3", status: "open", total: 30 }], next: null }, "1:h2"));
          return;
        }
        controller.enqueue(
          sse(
            "data",
            {
              items: [
                { id: "o-1", status: "open", total: 10 },
                { id: "o-2", status: "open", total: 20 },
              ],
              next: "c2",
            },
            "1:h1"
          )
        );
      });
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
    const live = new FixtureSubApiLive(sdk, { closeDelayMs: 20, subscriptions: "sse" });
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
    const live = new FixtureSubApiLive(sdk, { subscriptions: "sse" });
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

describe("the generated live client's writes and pages", () => {
  const client = (options) =>
    new FixtureSubApiLive(new FixtureSubApiSDK({ baseUrl: `http://localhost:${server.port}`, auth: { token: "tok-1" } }), {
      subscriptions: "sse",
      ...options,
    });

  test("updateOrderStatus shows its change and marks Order's watchers stale until the stream answers", async () => {
    served.lists = [];
    served.writes = [];
    const live = client({ staleSettleMs: 5000 });
    const list = live.orders.listOrders();
    const stop = list.subscribe(() => {});
    await waitFor(() => list.getSnapshot().status === "success");
    const write = live.write("orders.updateOrderStatus", ["o-1", "paid"], {
      optimistic: {
        "orders.listOrders": (rows) => rows.map((row) => (row.id === "o-1" ? { ...row, status: "paid" } : row)),
      },
    });
    // The table operation's table is Order, which listOrders watches.
    expect(list.getSnapshot()).toEqual({ status: "success", data: [{ id: "o-1", status: "paid", total: 10 }], stale: true });
    expect(await write).toEqual({ id: "o-1", status: "paid", total: 10 });
    expect(served.writes).toEqual([{ method: "PATCH", path: "/api/orders/o-1", key: null, body: { status: "paid" } }]);
    expect(list.getSnapshot().stale).toBe(true);

    served.lists[0].enqueue(sse("data", [{ id: "o-1", status: "paid", total: 12 }], "1:h2"));
    await waitFor(() => list.getSnapshot().data[0].total === 12);
    expect(list.getSnapshot()).toEqual({ status: "success", data: [{ id: "o-1", status: "paid", total: 12 }] });
    stop();
    live.store.close();
  });

  test("a refused write takes its change back", async () => {
    served.lists = [];
    const live = client();
    const list = live.orders.listOrders();
    const stop = list.subscribe(() => {});
    await waitFor(() => list.getSnapshot().status === "success");
    const before = list.getSnapshot();
    const write = live.write("orders.updateOrderStatus", ["o-refused", "paid"], {
      optimistic: { "orders.listOrders": (rows) => [...rows, { id: "o-refused", status: "paid", total: 0 }] },
    });
    expect(list.getSnapshot().data.length).toBe(2);
    const error = await write.catch((e) => e);
    expect(error).toBeInstanceOf(ApiError);
    expect(error.statusCode).toBe(409);
    expect(list.getSnapshot()).toBe(before);
    stop();
    live.store.close();
  });

  test("an @idempotent write sends its key, and a retry with that key sends it again", async () => {
    served.writes = [];
    served.refusePosts = 1;
    const live = client();
    const refused = await live.write("orders.placeOrder", [42], { idempotencyKey: "k-1" }).catch((e) => e);
    expect(refused).toBeInstanceOf(ApiError);
    expect(await live.write("orders.placeOrder", [42], { idempotencyKey: "k-1" })).toEqual({ id: "o-9", status: "placed", total: 42 });
    await live.write("orders.placeOrder", [7]);
    expect(served.writes.map((w) => w.key).slice(0, 2)).toEqual(["k-1", "k-1"]);
    expect(served.writes[2].key).toMatch(/^[0-9a-f-]{36}$/);
  });

  test("pagedOrders is read a page at a time, each page a subscription", async () => {
    served.requests = [];
    const live = client();
    const pages = live.orders.pagedOrdersPages();
    const stop = pages.subscribe(() => {});
    await waitFor(() => pages.getSnapshot().status === "success");
    expect(pages.getSnapshot()).toMatchObject({ pages: 1, hasMore: true });
    pages.loadMore();
    await waitFor(() => pages.getSnapshot().pages === 2);
    expect(pages.getSnapshot()).toEqual({
      status: "success",
      data: [
        { id: "o-1", status: "open", total: 10 },
        { id: "o-2", status: "open", total: 20 },
        { id: "o-3", status: "open", total: 30 },
      ],
      pages: 2,
      hasMore: false,
      loadingMore: false,
    });
    expect(served.requests).toEqual(["/api/orders-paged", "/api/orders-paged?cursor=c2"]);
    // Each page is a query of its own too.
    expect(live.orders.pagedOrders({ cursor: "c2" }).getSnapshot().data.items).toEqual([{ id: "o-3", status: "open", total: 30 }]);
    stop();
    live.store.close();
  });
});
