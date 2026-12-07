import { describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import {
  MCP_EVENTS_EXTENSION,
  MCP_RELATED_TASK_KEY,
  MCP_TASKS_EXTENSION,
  MemoryMcpEventStore,
  MemoryMcpTaskStore,
  type McpEventDefinition,
  type McpTaskToolConfig,
  type McpToolSet,
  relatedTaskMeta,
  serveMcp,
  signStandardWebhook,
  validateWebhookCallbackUrl,
  verifyStandardWebhook,
} from "./mcp.js";

const TESTDATA_DIR = resolve(import.meta.dir, "../../testdata");
const tasksCorpus = JSON.parse(readFileSync(resolve(TESTDATA_DIR, "mcp_tasks_parity.json"), "utf8"));
const eventsCorpus = JSON.parse(readFileSync(resolve(TESTDATA_DIR, "mcp_events_parity.json"), "utf8"));

function modernRequest(
  method: string,
  params: Record<string, unknown>,
  opts?: { id?: number; tasksExtension?: boolean },
): Request {
  const clientCapabilities: Record<string, unknown> = {};
  if (opts?.tasksExtension) {
    clientCapabilities.extensions = { [MCP_TASKS_EXTENSION]: {} };
  }
  const body = {
    jsonrpc: "2.0",
    id: opts?.id ?? 1,
    method,
    params: {
      ...params,
      _meta: {
        "io.modelcontextprotocol/protocolVersion": "2026-07-28",
        "io.modelcontextprotocol/clientInfo": { name: "parity-client", version: "1.0.0" },
        "io.modelcontextprotocol/clientCapabilities": clientCapabilities,
      },
    },
  };
  return new Request("https://example.test/api/mcp", {
    method: "POST",
    headers: {
      "content-type": "application/json",
      "mcp-protocol-version": "2026-07-28",
      "mcp-method": method,
    },
    body: JSON.stringify(body),
  });
}

describe("MCP Tasks parity corpus (SEP-2663)", () => {
  test("replays all task scenarios identically", async () => {
    let nowMs = Date.parse("2026-07-28T00:00:00.000Z");
    let seq = 0;
    const taskStore = new MemoryMcpTaskStore({
      now: () => nowMs,
      idGenerator: () => `tsk_${++seq}`,
    });

    const taskConfigs = new Map<string, McpTaskToolConfig>();
    for (const t of tasksCorpus.tools) {
      taskConfigs.set(t.name, t.task);
    }

    const toolSet: McpToolSet = {
      list: () => tasksCorpus.tools.map(({ task: _t, ...tool }: any) => tool),
      taskConfig: (name) => taskConfigs.get(name),
      call: (_name, args) => ({ result: { sync: true, ...args } }),
    };

    expect(relatedTaskMeta("tsk_1")).toEqual({ [MCP_RELATED_TASK_KEY]: { taskId: "tsk_1" } });

    const capturedTaskIds = new Map<string, string>();
    let reqId = 1;

    for (const sc of tasksCorpus.scenarios) {
      if (sc.advanceMs) {
        nowMs += sc.advanceMs;
      }
      if (sc.setInputRequired) {
        const tid = capturedTaskIds.get(sc.setInputRequired.taskRef)!;
        taskStore.setInputRequired(tid, sc.setInputRequired.inputRequests, sc.setInputRequired.statusMessage);
      }
      if (sc.completeTask) {
        const tid = capturedTaskIds.get(sc.completeTask.taskRef)!;
        taskStore.complete(tid, sc.completeTask.result, sc.completeTask.statusMessage);
      }

      const params: Record<string, unknown> = { ...(sc.params ?? {}) };
      if (sc.taskRef) {
        params.taskId = capturedTaskIds.get(sc.taskRef)!;
      }
      if (sc.inputResponses !== undefined) {
        params.inputResponses = sc.inputResponses;
      }

      const res = await serveMcp(
        modernRequest(sc.method, params, {
          id: reqId++,
          tasksExtension: Boolean(sc.clientTasksExtension),
        }),
        toolSet,
        {
          serverInfo: { name: "parity-api", version: "1.0.0" },
          caller: sc.caller,
          tasks: taskStore,
        },
      );

      expect(res.status, sc.name).toBe(sc.expectStatus);
      const body: any = await res.json();

      if (sc.expectRpcErrorCode !== undefined) {
        expect(body.error?.code, sc.name).toBe(sc.expectRpcErrorCode);
        continue;
      }

      expect(body.error, sc.name).toBeUndefined();
      const result = body.result;
      expect(result.resultType, sc.name).toBe(sc.expectResultType);

      if (sc.expectExtension) {
        expect(result.capabilities.extensions[sc.expectExtension], sc.name).toBeDefined();
      }
      if (sc.expectToolErrorCode) {
        expect(result.isError, sc.name).toBe(true);
        expect(result.structuredContent.code, sc.name).toBe(sc.expectToolErrorCode);
      }
      if (sc.expectStructuredContent) {
        expect(result.structuredContent, sc.name).toEqual(sc.expectStructuredContent);
      }
      if (sc.expectTaskStatus) {
        expect(result.status, sc.name).toBe(sc.expectTaskStatus);
      }
      if (sc.expectPollIntervalMs !== undefined) {
        expect(result.pollIntervalMs, sc.name).toBe(sc.expectPollIntervalMs);
      }
      if (sc.expectTtlMs !== undefined) {
        expect(result.ttlMs, sc.name).toBe(sc.expectTtlMs);
      }
      if (result.taskId) {
        capturedTaskIds.set(sc.name, result.taskId);
      }
      if (sc.expectSameTaskIdAs) {
        expect(result.taskId, sc.name).toBe(capturedTaskIds.get(sc.expectSameTaskIdAs));
      }
      if (sc.expectTaskResultStructured) {
        expect(result.result.structuredContent, sc.name).toEqual(sc.expectTaskResultStructured);
      }
    }
  });
});

describe("MCP Events parity corpus (SEP-3415)", () => {
  test("verifies Standard Webhooks golden vectors and replay protection", async () => {
    for (const vec of eventsCorpus.standardWebhookVectors) {
      const headers = await signStandardWebhook(vec.secret, vec.webhookId, vec.timestamp, vec.body);
      expect(headers["webhook-signature"], vec.name).toBe(vec.expectedSignature);
      expect(
        await verifyStandardWebhook(vec.secret, headers, vec.body, vec.timestamp + 60),
        `${vec.name} within tolerance`,
      ).toBe(true);
      expect(
        await verifyStandardWebhook(vec.secret, headers, vec.body, vec.timestamp + 301),
        `${vec.name} outside replay tolerance`,
      ).toBe(false);
      expect(
        await verifyStandardWebhook(vec.secret, headers, `${vec.body} `, vec.timestamp),
        `${vec.name} tampered body`,
      ).toBe(false);
    }
  });

  test("enforces SSRF callbackUrl validation across all corpus cases", () => {
    for (const tc of eventsCorpus.ssrfCases) {
      if (tc.allowed) {
        expect(() => validateWebhookCallbackUrl(tc.url), tc.url).not.toThrow();
      } else {
        expect(() => validateWebhookCallbackUrl(tc.url), tc.url).toThrow();
      }
    }
  });

  test("serves discover, events/list, events/poll, events/stream, events/subscribe, and events/unsubscribe", async () => {
    const nowMs = Date.parse("2026-07-28T00:00:00.000Z");
    const defs: McpEventDefinition[] = eventsCorpus.definitions;
    const eventStore = new MemoryMcpEventStore({
      definitions: defs,
      maxRetainedEvents: 2,
      webhookMaxTtlSeconds: 3600,
      now: () => nowMs,
      authorizeEvent: (caller, def) => caller === "user:alice" || def.name === "ticket.changed",
    });

    const toolSet: McpToolSet = {
      list: () => [],
      call: () => ({ result: {} }),
    };

    const call = (caller: string, method: string, params: Record<string, unknown> = {}) =>
      serveMcp(modernRequest(method, params), toolSet, {
        serverInfo: { name: "events-api", version: "1.0.0" },
        caller,
        events: eventStore,
      });

    // 1. server/discover advertises deliveryModes
    const disc: any = await (await call("user:alice", "server/discover")).json();
    expect(disc.result.capabilities.extensions[MCP_EVENTS_EXTENSION]).toEqual({
      deliveryModes: ["poll", "push", "webhook"],
    });

    // 2. events/list filters by caller authorization
    const listAlice: any = await (await call("user:alice", "events/list")).json();
    expect(listAlice.result.events.map((e: any) => e.name)).toEqual(["ticket.changed", "order.shipped"]);
    const listBob: any = await (await call("user:bob", "events/list")).json();
    expect(listBob.result.events.map((e: any) => e.name)).toEqual(["ticket.changed"]);

    // 3. events/poll null cursor bootstraps at watermark "0"
    const boot: any = await (await call("user:alice", "events/poll", { name: "ticket.changed", cursor: null })).json();
    expect(boot.result.events).toEqual([]);
    expect(boot.result.cursor).toBe("0");

    // 4. Publish first two events, test filter & caller isolation
    const [e1, e2, e3] = eventsCorpus.publishedEvents;
    eventStore.publish(e1.name, e1.data, { eventId: e1.eventId, timestamp: e1.timestamp, allowedCallers: e1.allowedCallers });
    eventStore.publish(e2.name, e2.data, { eventId: e2.eventId, timestamp: e2.timestamp, allowedCallers: e2.allowedCallers });

    const pollAliceFiltered: any = await (
      await call("user:alice", "events/poll", { name: "ticket.changed", arguments: { status: "closed" }, cursor: "0" })
    ).json();
    expect(pollAliceFiltered.result.events.map((e: any) => e.eventId)).toEqual(["evt_2"]);

    const pollBob: any = await (
      await call("user:bob", "events/poll", { name: "ticket.changed", cursor: "0" })
    ).json();
    expect(pollBob.result.events.map((e: any) => e.eventId)).toEqual(["evt_1"]);

    // 5. Retention truncation: publishing a 3rd event evicts seq 1 (maxRetained=2)
    eventStore.publish(e3.name, e3.data, { eventId: e3.eventId, timestamp: e3.timestamp, allowedCallers: e3.allowedCallers });
    const pollTruncated: any = await (
      await call("user:alice", "events/poll", { name: "ticket.changed", cursor: "0" })
    ).json();
    expect(pollTruncated.result.truncated).toBeUndefined(); // cursor "0" means from start; let's check cursor "1" vs evicted seq 1
    // Publish a 4th event so minSeq becomes 3, then cursor "1" < minSeq-1 (2) => truncated: true
    eventStore.publish("ticket.changed", { id: "t3", status: "open" }, { eventId: "evt_4", allowedCallers: ["user:alice"] });
    const pollEvicted: any = await (
      await call("user:alice", "events/poll", { name: "ticket.changed", cursor: "1" })
    ).json();
    expect(pollEvicted.result.truncated).toBe(true);
    expect(pollEvicted.result.events.map((e: any) => e.eventId)).toEqual(["evt_4"]);

    // 6. events/stream SSE frames
    const streamController = new AbortController();
    const streamReq = new Request(modernRequest("events/stream", { name: "ticket.changed", cursor: "2" }), {
      signal: streamController.signal,
    });
    const streamRes = await serveMcp(streamReq, toolSet, {
      serverInfo: { name: "events-api", version: "1.0.0" },
      caller: "user:alice",
      events: eventStore,
    });
    expect(streamRes.status).toBe(200);
    expect(streamRes.headers.get("content-type")).toBe("text/event-stream");
    const reader = streamRes.body!.getReader();
    const firstChunk = await reader.read();
    streamController.abort();
    const decoded = new TextDecoder().decode(firstChunk.value);
    expect(decoded).toContain("notifications/events/occurrence");
    expect(decoded).toContain("evt_4");

    // 7. events/subscribe refused on non-webhook event
    const subDenied: any = await (
      await call("user:alice", "events/subscribe", {
        name: "ticket.changed",
        callbackUrl: "https://hooks.example.com/events",
        secret: "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw",
      })
    ).json();
    expect(subDenied.error?.code).toBe(-32602);

    // 8. events/subscribe succeeds on webhook-enabled event with TTL clamping + unsubscribe
    const subOk: any = await (
      await call("user:alice", "events/subscribe", {
        name: "order.shipped",
        callbackUrl: "https://hooks.example.com/events",
        secret: "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw",
        ttlSeconds: 999999,
      })
    ).json();
    expect(subOk.error).toBeUndefined();
    expect(subOk.result.subscriptionId).toMatch(/^sub_/);
    expect(subOk.result.expiresAt).toBe("2026-07-28T01:00:00.000Z");

    // Other caller cannot unsubscribe Alice's subscription
    const unsubBob: any = await (
      await call("user:bob", "events/unsubscribe", { subscriptionId: subOk.result.subscriptionId })
    ).json();
    expect(unsubBob.result.unsubscribed).toBe(false);

    // Owner can unsubscribe
    const unsubAlice: any = await (
      await call("user:alice", "events/unsubscribe", { subscriptionId: subOk.result.subscriptionId })
    ).json();
    expect(unsubAlice.result.unsubscribed).toBe(true);
  });
});
