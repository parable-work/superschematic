// The container proxy's readiness wait (#654), run by
// TestContainerProxyReadiness under bun beside the embedded
// container-proxy.js, whose cloudflare:workers import the test points at a
// stand-in DurableObject. Each case starts a stand-in container whose port
// answers a GET with the statuses listed in turn ("refused" throws, as a
// port nothing listens on does) and checks which probes the proxy made
// before it took the container as ready.
import assert from 'node:assert/strict';
import { AppContainer } from './container-proxy.js';

function fakeContainer(statuses) {
  const probes = [];
  const container = {
    running: false,
    start() {
      this.running = true;
    },
    getTcpPort(port) {
      return {
        async fetch(url) {
          const status = statuses.length > 1 ? statuses.shift() : statuses[0];
          probes.push({ port, url, status });
          if (status === 'refused') throw new Error('connection refused');
          return new Response('probe\n', { status });
        },
      };
    },
  };
  const ctx = { container, storage: { async setAlarm() {} } };
  return { ctx, probes };
}

async function start(env, statuses) {
  const { ctx, probes } = fakeContainer(statuses);
  await new AppContainer(ctx, { CONTAINER_PORT: '8080', ...env }).ensureRunning();
  return probes;
}

const cases = [
  {
    name: 'a declared readiness path is ready on 200 alone',
    env: { CONTAINER_MODE: 'app', CONTAINER_READINESS: '/stock/readyz' },
    statuses: ['refused', 503, 404, 200],
    urls: Array(4).fill('http://127.0.0.1/stock/readyz'),
  },
  {
    name: 'with none, /healthz below 500 is ready, a 404 among them',
    env: { CONTAINER_MODE: 'app' },
    statuses: ['refused', 404],
    urls: Array(2).fill('http://127.0.0.1/healthz'),
  },
  {
    name: "a server's /healthz answering 503 is not ready",
    env: { CONTAINER_MODE: 'server' },
    statuses: [503, 200],
    urls: Array(2).fill('http://127.0.0.1/healthz'),
  },
  {
    name: 'a worker is not probed',
    env: { CONTAINER_MODE: 'worker' },
    statuses: [500],
    urls: [],
  },
];

for (const c of cases) {
  const probes = await start(c.env, [...c.statuses]);
  assert.deepEqual(
    probes.map((p) => p.url),
    c.urls,
    `${c.name}: probes ${JSON.stringify(probes)}`,
  );
  for (const p of probes) assert.equal(p.port, 8080, c.name);
  console.log(`ok - ${c.name}`);
}
console.log(`container proxy readiness: ${cases.length} cases`);
