import { afterAll, describe, expect, test } from "bun:test";
import { pathToFileURL } from "node:url";
import path from "node:path";

// Runs the TypeScript SDK of fixture-timeouts-api, whose operations have a
// @timeout of 10 seconds to ten minutes. SDK_DIR is the SDK package, with its
// types package linked into node_modules.
const sdkDir = process.env.SDK_DIR;
if (!sdkDir) {
  throw new Error("SDK_DIR env var required");
}

const { FixtureTimeoutsApiSDK, NetworkError } = await import(pathToFileURL(path.join(sdkDir, "index.ts")).href);

const input = { name: "harbour", frames: 3 };
const scene = JSON.stringify({ data: { id: "s-1", ...input }, meta: { requestId: "req-1" } });
const files = () => ({ textures: new File(["PK"], "textures.zip", { type: "application/zip" }) });

// Each call and how many seconds an attempt of it may take.
const calls = [
  ["getScene, no @timeout", 30, (sdk) => sdk.scenes.getScene("s-1")],
  ["estimateScene, 25 seconds", 30, (sdk) => sdk.scenes.estimateScene("s-1")],
  ["previewScene, 28 seconds", 33, (sdk) => sdk.scenes.previewScene("s-1")],
  ["renderScene, 120 seconds", 125, (sdk) => sdk.scenes.renderScene(input)],
  ["uploadTextures, 600 seconds", 605, (sdk) => sdk.scenes.uploadTextures("s-1", {}, files())],
  ["uploadTexturesRaw, 600 seconds", 605, (sdk) => sdk.scenes.uploadTexturesRaw("s-1", new FormData())],
  ["downloadFilm, 120 seconds", 125, (sdk) => sdk.scenes.downloadFilm("s-1")],
  ["streamFrames, 120 seconds", 125, (sdk) => sdk.scenes.streamFrames("s-1")],
  ["listMachines, the 60 seconds of its class", 65, (sdk) => sdk.farm.listMachines()],
  ["restartMachine, 10 seconds in place of its class's", 30, (sdk) => sdk.farm.restartMachine("m-1")],
];

// silent never answers, so an attempt lasts until the client ends it.
const silent = (_url, init) =>
  new Promise((_resolve, reject) => init.signal.addEventListener("abort", () => reject(init.signal.reason)));

// timeouts runs a call with timers that end at once, and returns the
// milliseconds the client set one for.
async function timeouts(config, run) {
  const asked = [];
  const setTimer = globalThis.setTimeout;
  globalThis.setTimeout = (fn, ms, ...rest) => {
    asked.push(ms);
    return setTimer(fn, 0, ...rest);
  };
  try {
    await run(new FixtureTimeoutsApiSDK({ baseUrl: "http://api.invalid", fetch: silent, ...config }));
  } finally {
    globalThis.setTimeout = setTimer;
  }
  return asked;
}

const ends = (run) => async (sdk) => {
  await expect(run(sdk)).rejects.toBeInstanceOf(NetworkError);
};

describe("an attempt of a call", () => {
  for (const [name, seconds, run] of calls) {
    test(`${name}: takes ${seconds} seconds`, async () => {
      expect(await timeouts({}, ends(run))).toEqual([seconds * 1000]);
    });

    test(`${name}: takes what SDKConfig.timeout says`, async () => {
      expect(await timeouts({ timeout: 2000 }, ends(run))).toEqual([2000]);
      expect(await timeouts({ timeout: 900000 }, ends(run))).toEqual([900000]);
    });
  }

  test("has no timer with a timeout of 0", async () => {
    const answers = async () => new Response(scene, { headers: { "Content-Type": "application/json" } });
    expect(await timeouts({ timeout: 0, fetch: answers }, (sdk) => sdk.scenes.renderScene(input))).toEqual([]);
  });

  test("has the timeout again after a refreshed token", async () => {
    const answers = [new Response("{}", { status: 401 }), new Response(scene, { headers: { "Content-Type": "application/json" } })];
    const auth = { token: "old", refreshToken: async () => "new" };
    expect(await timeouts({ auth, fetch: async () => answers.shift() }, (sdk) => sdk.scenes.renderScene(input))).toEqual([125000, 125000]);
  });

  test("has the timeout again after a fresh service credential", async () => {
    const refused = new Response(JSON.stringify({ status: 401, code: "service_unauthorized" }), { status: 401 });
    const answers = [refused, new Response(scene, { headers: { "Content-Type": "application/json" } })];
    const serviceCredential = { token: async (fresh) => (fresh ? "new" : "old") };
    expect(await timeouts({ serviceCredential, fetch: async () => answers.shift() }, (sdk) => sdk.scenes.renderScene(input))).toEqual([125000, 125000]);
  });
});

describe("the timeout", () => {
  // The server sends a byte every 20 milliseconds, for a second.
  const slowly = (text, status, contentType) =>
    new Response(
      new ReadableStream({
        async start(controller) {
          for (let sent = 0; sent < 50; sent++) {
            await Bun.sleep(20);
            controller.enqueue(new TextEncoder().encode(sent === 0 ? text : " "));
          }
          controller.close();
        },
      }),
      { status, headers: { "Content-Type": contentType } }
    );
  let answer;
  const server = Bun.serve({ port: 0, fetch: () => answer() });
  afterAll(() => server.stop(true));
  const sdk = new FixtureTimeoutsApiSDK({ baseUrl: `http://localhost:${server.port}`, timeout: 200 });

  test("holds until the last byte of an answer", async () => {
    answer = () => slowly(scene, 200, "application/json");
    await expect(sdk.scenes.renderScene(input)).rejects.toBeInstanceOf(NetworkError);
    answer = () => slowly("film", 200, "video/mp4");
    await expect(sdk.scenes.downloadFilm("s-1")).rejects.toBeInstanceOf(NetworkError);
  });

  test("ends with the headers of a stream", async () => {
    answer = () => slowly("frames", 200, "application/octet-stream");
    const stream = await sdk.scenes.streamFrames("s-1");
    expect(await new Response(stream.body).text()).toBe("frames" + " ".repeat(49));
  });

  test("holds until the last byte of a refused stream", async () => {
    answer = () => slowly('{"status":422}', 422, "application/problem+json");
    await expect(sdk.scenes.streamFrames("s-1")).rejects.toBeInstanceOf(NetworkError);
  });
});
