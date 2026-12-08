// The Worker + Durable Object shim for a Cloudflare Container deployable
// (cloudflare.container and cloudflare.container-worker). The cloudflare
// extension embeds these bytes so every container deployable runs the same
// proxy without a separate JS build step.
//
// Each Durable Object instance wraps one Cloudflare Container backed by the
// pinned image in CONTAINER_IMAGE. On the first request (or alarm for a
// background worker), the Durable Object resolves all app and private-network
// bindings listed in CONTAINER_ENV_KEYS (supporting plain_text, secret_text,
// and async Secrets Store bindings) and passes them into ctx.container.start,
// waits for the container to be ready on CONTAINER_PORT, and forwards
// HTTP/WebSocket traffic over loopback TCP to the container.
//
// Ready means a GET of CONTAINER_READINESS, the readiness path an app's `@app`
// declares, answers 200 (#654). Without one, a GET of /healthz answering any
// status below 500 counts: a server's entrypoint answers it while it runs, and
// an app that declares no path is ready once its port answers at all, since
// its program owns every route.

import { DurableObject } from 'cloudflare:workers';

const DEFAULT_PORT = 8080;
const READY_TIMEOUT_MS = 60_000;
const READY_POLL_MS = 200;
const DEFAULT_READY_PATH = '/healthz';
const WORKER_HEARTBEAT_MS = 30_000;

/**
 * Resolves the environment variable map to pass into the container process.
 * Reads every key listed in CONTAINER_ENV_KEYS from env; Secrets Store
 * bindings expose an async .get() method while plain_text and secret_text
 * bindings are plain strings.
 */
async function resolveContainerEnv(env) {
  const keys = env.CONTAINER_ENV_KEYS ? JSON.parse(env.CONTAINER_ENV_KEYS) : [];
  const out = {};
  for (const key of keys) {
    const val = env[key];
    if (val === undefined || val === null) continue;
    if (typeof val === 'object' && typeof val.get === 'function') {
      out[key] = await val.get();
    } else if (typeof val === 'object' && typeof val.connectionString === 'string') {
      out[key] = val.connectionString;
    } else {
      out[key] = String(val);
    }
  }
  return out;
}

/** Parses a Go-style duration string (e.g. "10m", "30s", "1h") to ms, or 0. */
function parseDurationMs(raw) {
  if (!raw || raw === '0' || raw === '0s') return 0;
  const match = /^([0-9]+)(ms|s|m|h)$/u.exec(String(raw).trim());
  if (!match) return 0;
  const n = Number(match[1]);
  switch (match[2]) {
    case 'ms':
      return n;
    case 's':
      return n * 1000;
    case 'm':
      return n * 60_000;
    case 'h':
      return n * 3_600_000;
    default:
      return 0;
  }
}

export class AppContainer extends DurableObject {
  constructor(ctx, env) {
    super(ctx, env);
    this.port = Number(env.CONTAINER_PORT || DEFAULT_PORT);
    this.sleepAfterMs = parseDurationMs(env.CONTAINER_SLEEP_AFTER);
    this.keepAlive = env.CONTAINER_KEEP_ALIVE === 'true' || env.CONTAINER_MODE === 'worker';
    this.lastActivity = Date.now();
    this.readyPromise = null;
  }

  async ensureRunning() {
    this.lastActivity = Date.now();
    if (this.ctx.container && this.ctx.container.running) {
      await this.scheduleAlarm();
      return;
    }
    if (!this.readyPromise) {
      this.readyPromise = this.startContainer().finally(() => {
        this.readyPromise = null;
      });
    }
    await this.readyPromise;
    await this.scheduleAlarm();
  }

  async startContainer() {
    const envVars = await resolveContainerEnv(this.env);
    if (!this.ctx.container) {
      throw new Error('cloudflare container binding is not enabled on this Durable Object');
    }
    if (!this.ctx.container.running) {
      this.ctx.container.start({
        env: envVars,
        enableInternet: true,
      });
    }
    // For HTTP servers and apps, wait until the container is ready on its
    // port: a 200 from the declared readiness path, or with none any answer
    // below 500 from /healthz.
    if (this.env.CONTAINER_MODE !== 'worker') {
      const declared = this.env.CONTAINER_READINESS || '';
      const path = declared || DEFAULT_READY_PATH;
      const ready = (status) => (declared ? status === 200 : status < 500);
      const deadline = Date.now() + READY_TIMEOUT_MS;
      const tcp = this.ctx.container.getTcpPort(this.port);
      let last = 'no answer';
      while (Date.now() < deadline) {
        try {
          const probe = await tcp.fetch(`http://127.0.0.1${path}`, { method: 'GET' });
          await probe.body?.cancel();
          if (ready(probe.status)) {
            return;
          }
          last = `status ${probe.status}`;
        } catch {
          // Container still starting (or companion joining private network).
        }
        await new Promise((resolve) => setTimeout(resolve, READY_POLL_MS));
      }
      throw new Error(
        `container did not become ready on port ${this.port} within ${READY_TIMEOUT_MS}ms: GET ${path} answered ${last}, want ${declared ? '200' : 'below 500'}`,
      );
    }
  }

  async scheduleAlarm() {
    if (this.keepAlive) {
      await this.ctx.storage.setAlarm(Date.now() + WORKER_HEARTBEAT_MS);
    } else if (this.sleepAfterMs > 0) {
      await this.ctx.storage.setAlarm(this.lastActivity + this.sleepAfterMs);
    }
  }

  async alarm() {
    if (this.keepAlive) {
      await this.ensureRunning();
      return;
    }
    if (this.sleepAfterMs > 0 && Date.now() - this.lastActivity >= this.sleepAfterMs) {
      if (this.ctx.container && this.ctx.container.running) {
        await this.ctx.container.destroy();
      }
      return;
    }
    await this.scheduleAlarm();
  }

  async fetch(request) {
    if (this.env.CONTAINER_MODE === 'worker') {
      await this.ensureRunning();
      return new Response('ok\n', { status: 200 });
    }
    await this.ensureRunning();
    return this.ctx.container.getTcpPort(this.port).fetch(request);
  }
}

export default {
  async fetch(request, env) {
    if (env.CONTAINER_MODE === 'worker') {
      return new Response('not found\n', { status: 404 });
    }
    const maxInstances = Math.max(1, Number(env.CONTAINER_MAX_INSTANCES || '1'));
    const slot = maxInstances === 1 ? '0' : String(Math.floor(Math.random() * maxInstances));
    const id = env.APP_CONTAINER.idFromName(`instance-${slot}`);
    return env.APP_CONTAINER.get(id).fetch(request);
  },

  async scheduled(_controller, env) {
    if (env.CONTAINER_MODE === 'worker' || env.CONTAINER_KEEP_ALIVE === 'true') {
      const id = env.APP_CONTAINER.idFromName('instance-0');
      await env.APP_CONTAINER.get(id).fetch('http://internal/heartbeat');
    }
  },
};
