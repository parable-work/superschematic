// React's binding of the live client (#698), run under a renderer: the
// generated hooks of fixture-sub-api read the store through a live client
// over a fake SDK, whose streams the test pushes results into and whose
// writes it answers. Two components share one stream, a write's hook shows
// its optimistic change at once and takes it back on a failure, its retry
// sends the first send's Idempotency-Key, and a paged list's hook reads
// one page, then the next.
import { afterEach, describe, expect, test } from "bun:test";
import { createRequire } from "node:module";
import { pathToFileURL } from "node:url";
import path from "node:path";

const sdkDir = process.env.SDK_DIR;
const reactDir = process.env.REACT_DIR;
if (!sdkDir || !reactDir) {
  throw new Error("SDK_DIR and REACT_DIR env vars required");
}
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
// react-test-renderer is deprecated in React 19 and says so once; it still
// renders, and the hooks need nothing of a DOM.
const quiet = console.error;
console.error = (...args) => {
  if (typeof args[0] === "string" && args[0].includes("react-test-renderer is deprecated")) return;
  quiet(...args);
};
const requireFromHost = createRequire(path.join(reactDir, "package.json"));
const React = requireFromHost("react");
const { act, create } = requireFromHost("react-test-renderer");
const load = (file) => import(pathToFileURL(path.join(sdkDir, file)).href);
const { FixtureSubApiLive } = await load("live.ts");
const hooks = await load("react.ts");
const { ApiError } = await load("index.ts");
const h = React.createElement;

/** A stream the test pushes results into. */
function stream(options) {
  const queue = [];
  let wake;
  const handle = {
    options,
    closed: false,
    push(value) {
      queue.push(value);
      wake?.();
    },
  };
  options.signal.addEventListener("abort", () => {
    handle.closed = true;
    wake?.();
  });
  handle.iterable = (async function* () {
    while (!handle.closed) {
      if (queue.length === 0) {
        await new Promise((resolve) => (wake = resolve));
        wake = undefined;
        continue;
      }
      yield queue.shift();
    }
  })();
  return handle;
}

/** A fake SDK: the orders namespace's subscribe methods and writes the hooks call. */
function fakeSDK() {
  const sdk = {
    lists: [],
    pages: [],
    writes: [],
    answers: [],
    orders: {
      subscribeListOrders(options) {
        const s = stream(options);
        sdk.lists.push(s);
        return s.iterable;
      },
      subscribePagedOrders(params, options) {
        const s = stream(options);
        s.cursor = params?.cursor;
        sdk.pages.push(s);
        return s.iterable;
      },
      updateOrderStatus(id, status) {
        sdk.writes.push({ write: "updateOrderStatus", args: [id, status] });
        return new Promise((resolve, reject) => sdk.answers.push({ resolve, reject }));
      },
      placeOrder(total, options) {
        sdk.writes.push({ write: "placeOrder", args: [total], key: options?.idempotencyKey });
        return new Promise((resolve, reject) => sdk.answers.push({ resolve, reject }));
      },
    },
  };
  return sdk;
}

const settle = () => act(() => new Promise((resolve) => setTimeout(resolve, 0)));

let renderers = [];
afterEach(() => {
  act(() => renderers.forEach((renderer) => renderer.unmount()));
  renderers = [];
});

function render(live, element) {
  let renderer;
  act(() => {
    renderer = create(h(hooks.FixtureSubApiLiveProvider, { client: live }, element));
  });
  renderers.push(renderer);
  return renderer;
}

/** Renders the orders listOrders reads, each "id:status", stale marked with a star. */
function Orders({ label }) {
  const state = hooks.useListOrders();
  if (state.status !== "success") return h("p", null, `${label} ${state.status}`);
  return h("p", null, `${label} ${state.data.map((o) => `${o.id}:${o.status}`).join(",")}${state.stale ? " *" : ""}`);
}

const text = (renderer) =>
  renderer.root
    .findAllByType("p")
    .map((p) => p.children.join(""))
    .join(" | ");

describe("React's hooks", () => {
  test("two components reading listOrders share one stream, loading then the result", async () => {
    const sdk = fakeSDK();
    const live = new FixtureSubApiLive(sdk, { closeDelayMs: 10, subscriptions: "sse" });
    const renderer = render(live, h(React.Fragment, null, h(Orders, { label: "a" }), h(Orders, { label: "b" })));
    expect(text(renderer)).toBe("a loading | b loading");
    expect(sdk.lists.length).toBe(1);
    await act(async () => sdk.lists[0].push([{ id: "o-1", status: "draft" }]));
    await settle();
    expect(text(renderer)).toBe("a o-1:draft | b o-1:draft");
    act(() => renderer.unmount());
    renderers = [];
    await new Promise((resolve) => setTimeout(resolve, 30));
    expect(sdk.lists[0].closed).toBe(true);
  });

  test("a write's hook shows its optimistic change at once, and takes it back when the write fails", async () => {
    const sdk = fakeSDK();
    const live = new FixtureSubApiLive(sdk, { staleSettleMs: 5000, subscriptions: "sse" });
    let write;
    function Writer() {
      write = hooks.useUpdateOrderStatus({
        optimistic: (id, status) => ({
          "orders.listOrders": (rows) => rows.map((row) => (row.id === id ? { ...row, status } : row)),
        }),
      });
      return h("p", null, `write ${write.state.status}`);
    }
    const renderer = render(live, h(React.Fragment, null, h(Orders, { label: "list" }), h(Writer)));
    await act(async () => sdk.lists[0].push([{ id: "o-1", status: "draft" }]));
    await settle();
    expect(text(renderer)).toBe("list o-1:draft | write idle");

    let sent;
    await act(async () => {
      sent = write.send("o-1", "paid");
    });
    // Order is the table updateOrderStatus changes, which listOrders watches.
    expect(text(renderer)).toBe("list o-1:paid * | write pending");
    expect(sdk.writes).toEqual([{ write: "updateOrderStatus", args: ["o-1", "paid"] }]);
    const refused = new ApiError("Conflict", 409, { code: "conflict" });
    await act(async () => sdk.answers[0].reject(refused));
    expect(await sent).toEqual({ status: "error", error: refused });
    expect(text(renderer)).toBe("list o-1:draft | write error");

    // Sent again and answered: the change stays until the stream answers.
    await act(async () => {
      sent = write.send("o-1", "paid");
    });
    await act(async () => sdk.answers[1].resolve({ id: "o-1", status: "paid" }));
    expect((await sent).status).toBe("success");
    expect(text(renderer)).toBe("list o-1:paid * | write success");
    await act(async () => sdk.lists[0].push([{ id: "o-1", status: "paid" }]));
    await settle();
    expect(text(renderer)).toBe("list o-1:paid | write success");
  });

  test("an @idempotent write's retry sends the first send's key", async () => {
    const sdk = fakeSDK();
    const live = new FixtureSubApiLive(sdk, { subscriptions: "sse" });
    let place;
    function Placer() {
      place = hooks.usePlaceOrder();
      return h("p", null, `place ${place.state.status}`);
    }
    const renderer = render(live, h(Placer));
    let sent;
    await act(async () => {
      sent = place.send(42);
    });
    await act(async () => sdk.answers[0].reject(new ApiError("Unavailable", 503, { code: "unavailable" })));
    expect((await sent).status).toBe("error");
    await act(async () => {
      sent = place.retry();
    });
    await act(async () => sdk.answers[1].resolve({ id: "o-9", status: "placed", total: 42 }));
    expect(await sent).toEqual({ status: "success", data: { id: "o-9", status: "placed", total: 42 } });
    expect(text(renderer)).toBe("place success");
    await act(async () => {
      sent = place.send(7);
    });
    await act(async () => sdk.answers[2].resolve({ id: "o-10", status: "placed", total: 7 }));
    await sent;
    const keys = sdk.writes.map((w) => w.key);
    expect(keys[0]).toMatch(/^[0-9a-f-]{36}$/);
    expect(keys[1]).toBe(keys[0]);
    expect(keys[2]).not.toBe(keys[0]);
    expect(sdk.writes.map((w) => w.args)).toEqual([[42], [42], [7]]);
  });

  test("a paged list's hook reads a page, then loadMore reads the next", async () => {
    const sdk = fakeSDK();
    const live = new FixtureSubApiLive(sdk, { subscriptions: "sse" });
    let pages;
    function Paged() {
      pages = hooks.usePagedOrdersPages({ limit: 2 });
      const { state } = pages;
      if (state.status !== "success") return h("p", null, state.status);
      return h("p", null, `${state.data.map((o) => o.id).join(",")}${state.hasMore ? " more" : ""}${state.loadingMore ? " ..." : ""}`);
    }
    const renderer = render(live, h(Paged));
    expect(text(renderer)).toBe("loading");
    expect(sdk.pages.map((p) => p.cursor)).toEqual([undefined]);
    await act(async () => sdk.pages[0].push({ items: [{ id: "o-1" }, { id: "o-2" }], next: "c2" }));
    await settle();
    expect(text(renderer)).toBe("o-1,o-2 more");
    act(() => pages.loadMore());
    expect(text(renderer)).toBe("o-1,o-2 ...");
    expect(sdk.pages.map((p) => p.cursor)).toEqual([undefined, "c2"]);
    await act(async () => sdk.pages[1].push({ items: [{ id: "o-3" }], next: null }));
    await settle();
    expect(text(renderer)).toBe("o-1,o-2,o-3");
  });
});
