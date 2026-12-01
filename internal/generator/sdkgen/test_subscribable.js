import { afterAll, describe, expect, test } from "bun:test";
import { pathToFileURL } from "node:url";
import path from "node:path";

const sdkDir = process.env.SDK_DIR;
if (!sdkDir) {
  throw new Error("SDK_DIR env var required");
}

const {
  FixtureSubApiSDK,
  AuthenticationError,
  AuthorizationError,
} = await import(pathToFileURL(path.join(sdkDir, "index.ts")).href);

const encoder = new TextEncoder();
const sse = (event, data, id) => {
  let out = "";
  if (id !== undefined) out += `id: ${id}\n`;
  out += `event: ${event}\n`;
  out += `data: ${typeof data === "string" ? data : JSON.stringify(data)}\n\n`;
  return encoder.encode(out);
};

const state = {
  mode: "lifecycle",
  requests: [],
  aborted: false,
};

const server = Bun.serve({
  port: 0,
  fetch(request) {
    const url = new URL(request.url);
    const lastEventId = request.headers.get("last-event-id");
    state.requests.push({
      path: url.pathname,
      accept: request.headers.get("accept"),
      auth: request.headers.get("authorization"),
      lastEventId,
    });

    if (url.pathname === "/api/orders/o-1") {
      if (state.mode === "lifecycle") {
        // First connection sends initial data, an update, then server max-lifetime reconnect.
        // Second connection verifies Last-Event-ID and sends one more update, then waits for client abort.
        if (!lastEventId) {
          return new Response(
            new ReadableStream({
              async start(controller) {
                controller.enqueue(sse("data", { id: "o-1", status: "draft", total: 10 }, "1:h1"));
                await Bun.sleep(15);
                controller.enqueue(sse("data", { id: "o-1", status: "paid", total: 10 }, "2:h2"));
                await Bun.sleep(15);
                controller.enqueue(sse("reconnect", {}));
                controller.close();
              },
            }),
            { headers: { "content-type": "text/event-stream; charset=utf-8" } }
          );
        }
        return new Response(
          new ReadableStream({
            async start(controller) {
              controller.enqueue(sse("data", { id: "o-1", status: "shipped", total: 10 }, "3:h3"));
              request.signal.addEventListener("abort", () => {
                state.aborted = true;
                try {
                  controller.close();
                } catch {}
              });
            },
            cancel() {
              state.aborted = true;
            },
          }),
          { headers: { "content-type": "text/event-stream; charset=utf-8" } }
        );
      }

      if (state.mode === "error403") {
        return new Response(
          new ReadableStream({
            start(controller) {
              controller.enqueue(sse("data", { id: "o-1", status: "draft", total: 10 }, "1:h1"));
              controller.enqueue(
                sse("error", { status: 403, code: "forbidden", message: "Permission revoked" })
              );
              controller.close();
            },
          }),
          { headers: { "content-type": "text/event-stream; charset=utf-8" } }
        );
      }

      if (state.mode === "error401") {
        return new Response(
          JSON.stringify({ status: 401, code: "unauthorized", detail: "Token expired" }),
          { status: 401, headers: { "content-type": "application/problem+json" } }
        );
      }
    }

    return new Response("not found", { status: 404 });
  },
});

afterAll(() => server.stop(true));

describe("generated TypeScript SDK @subscribable async iterator", () => {
  test("receives initial data, pushed updates, reconnects with Last-Event-ID, and stops on abort", async () => {
    state.mode = "lifecycle";
    state.requests = [];
    state.aborted = false;

    const sdk = new FixtureSubApiSDK({
      baseUrl: `http://localhost:${server.port}`,
      auth: { token: "tok-1" },
    });

    const ac = new AbortController();
    const received = [];

    for await (const order of sdk.orders.subscribeGetOrder("o-1", {
      signal: ac.signal,
      retryDelayMs: 10,
    })) {
      received.push(order);
      if (received.length === 3) {
        ac.abort();
      }
    }

    expect(received).toEqual([
      { id: "o-1", status: "draft", total: 10 },
      { id: "o-1", status: "paid", total: 10 },
      { id: "o-1", status: "shipped", total: 10 },
    ]);
    expect(state.requests.length).toBe(2);
    expect(state.requests[0].accept).toBe("text/event-stream, application/problem+json");
    expect(state.requests[0].auth).toBe("Bearer tok-1");
    expect(state.requests[0].lastEventId).toBeNull();
    expect(state.requests[1].lastEventId).toBe("2:h2");
  });

  test("terminates with AuthorizationError on mid-stream 403 error event", async () => {
    state.mode = "error403";
    state.requests = [];

    const sdk = new FixtureSubApiSDK({
      baseUrl: `http://localhost:${server.port}`,
      auth: { token: "tok-1" },
    });

    const received = [];
    let caught = null;
    try {
      for await (const order of sdk.orders.subscribeGetOrder("o-1")) {
        received.push(order);
      }
    } catch (err) {
      caught = err;
    }

    expect(received).toEqual([{ id: "o-1", status: "draft", total: 10 }]);
    expect(caught).toBeInstanceOf(AuthorizationError);
    expect(caught.message).toBe("Permission revoked");
    expect(state.requests.length).toBe(1);
  });

  test("terminates with AuthenticationError on HTTP 401", async () => {
    state.mode = "error401";
    state.requests = [];

    const sdk = new FixtureSubApiSDK({
      baseUrl: `http://localhost:${server.port}`,
      auth: { token: "bad-tok" },
    });

    let caught = null;
    try {
      for await (const _ of sdk.orders.subscribeGetOrder("o-1")) {
        // should not yield
      }
    } catch (err) {
      caught = err;
    }

    expect(caught).toBeInstanceOf(AuthenticationError);
    expect(state.requests.length).toBe(1);
  });
});
