import { describe, expect, test } from "bun:test";
import { pathToFileURL } from "node:url";
import path from "node:path";

// Runs the TypeScript SDK of defaulted-input-api against an injected fetch
// (#1055). SDK_DIR is the SDK package, with its types package linked into
// node_modules.
const sdkDir = process.env.SDK_DIR;
if (!sdkDir) {
  throw new Error("SDK_DIR env var required");
}

const { DefaultedInputApiSDK } = await import(pathToFileURL(path.join(sdkDir, "index.ts")).href);

// sdkWith returns an SDK whose fetch records each request body as sent.
function sdkWith() {
  const bodies = [];
  const sdk = new DefaultedInputApiSDK({
    baseUrl: "https://api.example.com",
    fetch: async (_input, init = {}) => {
      bodies.push(init.body === undefined ? undefined : JSON.parse(init.body));
      return new Response(JSON.stringify({ data: true, meta: { requestId: "req-1" } }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    },
  });
  return { sdk, bodies };
}

// refused returns the validation errors a call fails its check with.
async function refused(call) {
  try {
    await call;
  } catch (error) {
    return error.errors ?? error.validationErrors ?? error;
  }
  throw new Error("the call was not refused");
}

describe("TypeScript SDK input defaults", () => {
  test("a call may leave out each field the schema gives a default, and it is sent as written", async () => {
    const { sdk, bodies } = sdkWith();
    await sdk.note.createNote({ title: "a", style: { size: 1 } });
    await sdk.note.createNote({ title: "a", tags: ["x"], pinned: true, stage: "live", extras: { k: 1 }, style: { size: 1, color: "red" } });
    expect(bodies).toStrictEqual([
      { title: "a", style: { size: 1 } },
      { title: "a", tags: ["x"], pinned: true, stage: "live", extras: { k: 1 }, style: { size: 1, color: "red" } },
    ]);
  });

  test("a value an input holds may leave out its fields with a default too", async () => {
    const { sdk, bodies } = sdkWith();
    await sdk.note.restyle({ style: { size: 2 } });
    expect(bodies).toStrictEqual([{ style: { size: 2 } }]);
  });

  test("a field with no default is still required, and a stated field is still checked, before any request", async () => {
    const { sdk, bodies } = sdkWith();
    const missing = await refused(sdk.note.createNote({ style: { size: 1 } }));
    expect(JSON.stringify(missing)).toContain("title");
    expect(JSON.stringify(missing)).not.toContain("tags");
    const nested = await refused(sdk.note.restyle({ style: {} }));
    expect(JSON.stringify(nested)).toContain("size");
    expect(JSON.stringify(nested)).not.toContain("color");
    const wrong = await refused(sdk.note.createNote({ title: "a", tags: "x", style: { size: 1 } }));
    expect(JSON.stringify(wrong)).toContain("tags");
    expect(bodies).toStrictEqual([]);
  });
});
