import { afterAll, describe, expect, test } from "bun:test";
import { pathToFileURL } from "node:url";
import path from "node:path";

const sdkDir = process.env.SDK_DIR;
if (!sdkDir) {
  throw new Error("SDK_DIR env var required");
}

const { FixtureSubApiSDK } = await import(pathToFileURL(path.join(sdkDir, "index.ts")).href);

const encoder = new TextEncoder();
const sse = (event, data, id) => {
  let out = "";
  if (id !== undefined) out += `id: ${id}\n`;
  out += `event: ${event}\n`;
  out += `data: ${JSON.stringify(data)}\n\n`;
  return encoder.encode(out);
};

// A delta subscription of a page: the backfill's rows, one per item frame,
// then eose (#927).
const server = Bun.serve({
  port: 0,
  fetch(request) {
    const url = new URL(request.url);
    if (url.pathname !== "/api/orders-delta-paged") return new Response("not found", { status: 404 });
    return new Response(
      new ReadableStream({
        start(controller) {
          controller.enqueue(sse("item", { subId: "deltaPagedOrders", cursor: "o-1", data: { id: "o-1", status: "open", total: 5 } }, "o-1"));
          controller.enqueue(sse("item", { subId: "deltaPagedOrders", cursor: "o-2", data: { id: "o-2", status: "paid", total: 7 } }, "o-2"));
          controller.enqueue(sse("eose", { subId: "deltaPagedOrders", cursor: "o-2" }, "o-2"));
        },
      }),
      { headers: { "content-type": "text/event-stream; charset=utf-8" } }
    );
  },
});
afterAll(() => server.stop(true));

describe("a delta subscription of a page", () => {
  test("yields each item frame's row", async () => {
    const sdk = new FixtureSubApiSDK({ baseUrl: `http://localhost:${server.port}`, auth: { token: "tok-1" } });
    const ac = new AbortController();
    const rows = [];
    for await (const row of sdk.orders.subscribeDeltaPagedOrders({}, { signal: ac.signal, retryDelayMs: 10 })) {
      rows.push(row);
      if (rows.length === 2) ac.abort();
    }
    expect(rows).toEqual([
      { id: "o-1", status: "open", total: 5 },
      { id: "o-2", status: "paid", total: 7 },
    ]);
  });
});
