import { describe, expect, test } from "bun:test";
import { pathToFileURL } from "node:url";
import path from "node:path";

// Runs the TypeScript SDK of response-dates-api against an injected fetch
// and checks that each response's date-time fields reach the caller as Date
// values, whether the API or response-dates-lib declares the response's
// type, and whatever the response's shape. SDK_DIR is the SDK package, with
// its types package linked into node_modules. DECODE_IN_PLACE=1 marks an SDK
// built with typescript.sdk_decode_in_place = "on": each method answers with
// the objects its response interceptor saw, decoded in place; without it
// each answers with the objects parse<Type>FromJSON builds.
const sdkDir = process.env.SDK_DIR;
const inPlace = process.env.DECODE_IN_PLACE === "1";
if (!sdkDir) {
  throw new Error("SDK_DIR env var required");
}

const { ResponseDatesApiSDK } = await import(pathToFileURL(path.join(sdkDir, "index.ts")).href);

const when = "2026-01-02T03:04:05Z";
const whenISO = "2026-01-02T03:04:05.000Z";
const event = { kind: "event", name: "launch", at: when };
const reminder = { kind: "reminder", note: "call", dueAt: when };
const stamp = { kind: "stamp", label: "seen", at: when };
const memo = { kind: "memo", text: "hello", writtenAt: when };

// answers maps each operation's method and path to the data it answers
// with, or null for a read that finds nothing.
const answers = {
  "GET /api/events/e-1": event,
  "GET /api/events": [event, event],
  "GET /api/event-rows": [[event], [event, event]],
  "GET /api/event-pages": { items: [event, event], next: "c-2" },
  "GET /api/event-index": { a: event },
  "GET /api/event-groups": { first: [event], none: [] },
  "GET /api/event-search/launch": event,
  "GET /api/event-search/none": null,
  "GET /api/entries/n-1": event,
  "GET /api/entries/n-2": reminder,
  "GET /api/entries": [reminder, event],
  "GET /api/event-count": 3,
  "GET /api/stamps/s-1": stamp,
  "GET /api/stamps": [stamp],
  "GET /api/stamp-pages": { items: [stamp], next: null },
  "GET /api/stamp-index": { seen: stamp },
  "GET /api/stamp-search/seen": stamp,
  "GET /api/stamp-search/none": null,
  "GET /api/marks/m-1": stamp,
  "GET /api/marks/m-2": memo,
  "POST /api/stamps": stamp,
  "PUT /api/stamps/s-1": stamp,
  "PATCH /api/stamps/s-1": stamp,
  "DELETE /api/stamps/s-1": stamp,
};

// received holds every object and array of the last response's data, as
// the response interceptor saw it, before the SDK decodes it.
let received = new Set();

function objectsOf(value) {
  if (typeof value !== "object" || value === null) {
    return [];
  }
  return [value, ...Object.values(value).flatMap(objectsOf)];
}

const sdk = new ResponseDatesApiSDK({
  baseUrl: "https://api.example.com",
  responseInterceptor: (response) => {
    received = new Set(objectsOf(response.data.data));
    return response;
  },
  fetch: async (input, init) => {
    const key = `${init?.method ?? "GET"} ${new URL(String(input)).pathname}`;
    if (!(key in answers)) {
      throw new Error(`unexpected request ${key}`);
    }
    return new Response(JSON.stringify({ data: answers[key], meta: { requestId: "req-1" } }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    });
  },
});

// expectDate checks that value is a Date of the moment the server sent.
function expectDate(value) {
  expect(value).toBeInstanceOf(Date);
  expect(value.toISOString()).toBe(whenISO);
}

function expectEvent(value) {
  expect(value.name).toBe("launch");
  expectDate(value.at);
}

function expectStamp(value) {
  expect(value.label).toBe("seen");
  expectDate(value.at);
}

describe("a type the API declares", () => {
  test("a single read", async () => {
    expectEvent(await sdk.event.getEvent("e-1"));
  });

  test("a list", async () => {
    const events = await sdk.event.listEvents();
    expect(events).toHaveLength(2);
    events.forEach(expectEvent);
  });

  test("a list of lists", async () => {
    const rows = await sdk.event.eventRows();
    expect(rows.map((row) => row.length)).toEqual([1, 2]);
    rows.flat().forEach(expectEvent);
  });

  test("a page", async () => {
    const page = await sdk.event.pageEvents();
    expect(page.next).toBe("c-2");
    page.items.forEach(expectEvent);
  });

  test("a map and a map of lists", async () => {
    expectEvent((await sdk.event.eventsByName()).a);
    const groups = await sdk.event.eventGroups();
    expect(groups.none).toEqual([]);
    groups.first.forEach(expectEvent);
  });

  test("a nullable read", async () => {
    expectEvent(await sdk.event.findEvent("launch"));
    expect(await sdk.event.findEvent("none")).toBeNull();
  });

  test("a union", async () => {
    expectEvent(await sdk.event.getEntry("n-1"));
    const entry = await sdk.event.getEntry("n-2");
    expect(entry.note).toBe("call");
    expectDate(entry.dueAt);
    const [first, second] = await sdk.event.listEntries();
    expectDate(first.dueAt);
    expectEvent(second);
  });

  test("a number is answered as it is", async () => {
    expect(await sdk.event.countEvents()).toBe(3);
  });
});

describe("a type a dependency schema declares", () => {
  test("a single read", async () => {
    expectStamp(await sdk.stamp.getStamp("s-1"));
  });

  test("a list, a page and a map", async () => {
    (await sdk.stamp.listStamps()).forEach(expectStamp);
    (await sdk.stamp.pageStamps()).items.forEach(expectStamp);
    expectStamp((await sdk.stamp.stampsByLabel()).seen);
  });

  test("a nullable read", async () => {
    expectStamp(await sdk.stamp.findStamp("seen"));
    expect(await sdk.stamp.findStamp("none")).toBeNull();
  });

  test("a union", async () => {
    expectStamp(await sdk.stamp.getMark("m-1"));
    const mark = await sdk.stamp.getMark("m-2");
    expect(mark.text).toBe("hello");
    expectDate(mark.writtenAt);
  });

  test("a POST, a PUT, a PATCH and a DELETE", async () => {
    expectStamp(await sdk.stamp.stamp("seen"));
    expectStamp(await sdk.stamp.relabelStamp("s-1", "seen"));
    expectStamp(await sdk.stamp.restamp("s-1"));
    expectStamp(await sdk.stamp.removeStamp("s-1"));
  });
});

// expectReceived checks that each value is an object the response
// interceptor saw under sdk_decode_in_place = "on", and that none is
// without it.
function expectReceived(...values) {
  for (const value of values) {
    expect(received.has(value)).toBe(inPlace);
  }
}

describe("the objects the response interceptor saw", () => {
  test("a single read and a nullable read", async () => {
    const event = await sdk.event.getEvent("e-1");
    expectEvent(event);
    expectReceived(event);
    const found = await sdk.event.findEvent("launch");
    expectEvent(found);
    expectReceived(found);
  });

  test("a list and a list of lists", async () => {
    const events = await sdk.event.listEvents();
    events.forEach(expectEvent);
    expectReceived(events, ...events);
    const rows = await sdk.event.eventRows();
    rows.flat().forEach(expectEvent);
    expectReceived(rows, ...rows, ...rows.flat());
  });

  test("a page's items", async () => {
    const page = await sdk.event.pageEvents();
    page.items.forEach(expectEvent);
    expectReceived(page.items, ...page.items);
  });

  test("a map and a map of lists", async () => {
    const byName = await sdk.event.eventsByName();
    expectEvent(byName.a);
    expectReceived(byName, byName.a);
    const groups = await sdk.event.eventGroups();
    groups.first.forEach(expectEvent);
    expectReceived(groups, groups.first, ...groups.first);
  });

  test("a union and a dependency's type", async () => {
    const entry = await sdk.event.getEntry("n-2");
    expectDate(entry.dueAt);
    expectReceived(entry);
    const stamp = await sdk.stamp.getStamp("s-1");
    expectStamp(stamp);
    expectReceived(stamp);
  });
});
