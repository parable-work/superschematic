import { expect, test } from "bun:test";
import { pathToFileURL } from "node:url";
import path from "node:path";

// Runs the HttpClient of an SDK whose API has share links (#1360) against an
// injected fetch. SDK_DIR is the SDK package.
const sdkDir = process.env.SDK_DIR;
if (!sdkDir) {
  throw new Error("SDK_DIR env var required");
}
const { HttpClient } = await import(pathToFileURL(path.join(sdkDir, "client.ts")).href);

const link = `link_${"a".repeat(43)}`;

/** The headers of one call made with config, and what the client logged. */
async function sent(config) {
  const seen = [];
  const logged = [];
  const kept = { log: console.log, debug: console.debug, info: console.info };
  for (const name of Object.keys(kept)) console[name] = (...line) => logged.push(line.map(String).join(" "));
  try {
    const client = new HttpClient({
      baseUrl: "https://api.test",
      debug: true,
      fetch: async (url, init) => {
        seen.push({ url: String(url), headers: new Headers(init.headers) });
        return new Response(JSON.stringify({ data: 1, meta: { requestId: "r" } }), { headers: { "Content-Type": "application/json" } });
      },
      ...config,
    });
    await client.get("/pages/1");
  } finally {
    Object.assign(console, kept);
  }
  expect(seen).toHaveLength(1);
  expect(seen[0].url).not.toContain(link);
  expect(logged.join("\n")).not.toContain(link);
  return seen[0].headers;
}

test("a link alone is sent with no credential", async () => {
  const headers = await sent({ shareLink: link });
  expect(headers.get("share-link")).toBe(link);
  expect(headers.get("authorization")).toBeNull();
});

test("a link goes beside a credential", async () => {
  const headers = await sent({ shareLink: link, auth: { token: "t" } });
  expect(headers.get("share-link")).toBe(link);
  expect(headers.get("authorization")).toBe("Bearer t");
});

test("no link sends no header", async () => {
  expect((await sent({})).has("share-link")).toBe(false);
});
