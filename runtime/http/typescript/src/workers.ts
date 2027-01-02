import {
  isDurableObjectNamespace,
  MemoryStoreObject,
  openDurableObjectMemoryStore,
  type DurableObjectMemoryStoreOptions,
  type DurableObjectNamespaceBinding,
  type DurableObjectSqlStorage,
  type DurableObjectState,
  type DurableObjectStorage,
  type DurableObjectStub,
  type MemoryStoreObjectOptions,
} from './cloudflare-memorystore.js';
import {
  createDurableObjectStreamBroker,
  type DurableObjectNamespaceLike,
  type DurableObjectStreamBrokerOptions,
  type DurableStreamBroker,
} from './durable-stream.js';
import { isSqlDatabase, type SqlDatabase } from './d1.js';
import type { Logger } from './logger.js';
import { isR2BucketBinding, type R2BucketBinding } from './r2.js';
import { parseQueueWakes, QUEUE_WAKES_VARIABLE, queueWaker, setProcessQueueWaker, wakeRunId, type QueueWakeBinding } from './queue-wake.js';
import { fetchJwks, unverifiedPayload, type ServiceAuthenticatorOptions } from './serviceauth.js';
import { SERVICE_AUTHORIZATION_HEADER, type Service, type ServiceCredentialConfig, type StackEnv } from './stackconfig.js';
import { runFiring, WAKE_HORIZON_MS, WAKE_IDLE_MS, WORKER_INSTANCES_VARIABLE, WORKER_SELF_WAKE_VARIABLE, type Firing, type FiringOptions, type WorkerQueue } from './worker.js';

/*
What a generated Workers entry, fetch.ts and scheduled.ts, reads its config
and its bindings with (D64, section 18.5 of docs/stack-model.md):

- stackEnvOf turns a Worker's env into the string map the config loaders
  read (loadEnvConfig, loadDatabase, loadService, loadBucket, loadCallers,
  loadCors): every plain_text and secret_text binding, a string, by its
  name. A literal, a parameter and a derived variable are each a binding
  named as the variable, and a derived member flagged secret a secret_text
  binding, so the loaders read on Workers what they read from a process's
  environment.
- loadSecrets awaits each Secrets Store secret binding a config names (a
  Secret<T> field's, which the platform binds as secrets_store_secret)
  once per isolate, and stackEnvWithSecrets adds them to the map.
- binding takes a D1, Hyperdrive (D92), R2, service or Secrets Store
  binding by the name the config's value gives, and refuses one that is
  missing or of another kind, naming it; serviceFetch makes a service
  binding the fetch of an SDK client.
- workerdServiceCredential and workerdServiceKeys are the two ends of a call
  between servers of one self-hosted workerd bundle, whose process makes the
  callers' keys (section 22). Without the bundle's binding they change
  nothing.
- requestIP reads CF-Connecting-IP, the client's address, where the Hono
  adapter reads Bun.serve's server.requestIP: app.fetch(request, {
  requestIP }), so rate limits key by the client.
- perIsolate builds a value once per isolate, on first use, and again after
  a failure: Deps, the clients and the Hono app.

This is the package's ./workers entry. It imports nothing from node: and
declares the few Workers types it uses, so it needs no
@cloudflare/workers-types and no nodejs_compat.
*/

/** A Worker's env: strings for plain_text and secret_text bindings, objects for every other binding. */
export type WorkersEnv = Readonly<Record<string, unknown>>;

/** A Secrets Store secret binding (secrets_store_secret). */
export interface SecretsStoreSecret {
  get(): Promise<string>;
}

/** A service binding's Fetcher: the callee Worker's fetch. */
export interface ServiceFetcher {
  fetch(input: RequestInfo | URL, init?: RequestInit): Promise<Response>;
}

/**
 * A Hyperdrive binding (D92): the connection string of a Postgres database
 * outside Cloudflare, reached through the Hyperdrive config's pool, which
 * ./hyperdrive opens node-postgres over.
 */
export interface HyperdriveBinding {
  readonly connectionString: string;
}

/** Whether value is a Hyperdrive binding: it holds a connection string. */
export function isHyperdriveBinding(value: unknown): value is HyperdriveBinding {
  return typeof value === 'object' && value !== null && typeof (value as Record<string, unknown>).connectionString === 'string';
}

/** The kinds of binding a config names. */
export type BindingKind = 'd1' | 'hyperdrive' | 'r2' | 'service' | 'secret' | 'durableObject';

/** The binding of each kind. */
export interface Bindings {
  readonly d1: SqlDatabase;
  readonly hyperdrive: HyperdriveBinding;
  readonly r2: R2BucketBinding;
  readonly service: ServiceFetcher;
  readonly secret: SecretsStoreSecret;
  readonly durableObject: DurableObjectNamespaceBinding;
}

const KINDS: { readonly [K in BindingKind]: { readonly what: string; readonly is: (value: unknown) => value is Bindings[K] } } = {
  d1: { what: 'a D1 database', is: isSqlDatabase },
  hyperdrive: { what: 'a Hyperdrive config', is: isHyperdriveBinding },
  r2: { what: 'an R2 bucket', is: isR2BucketBinding },
  service: { what: 'a service binding', is: hasMethods<ServiceFetcher>('fetch') },
  secret: { what: 'a Secrets Store secret', is: hasMethods<SecretsStoreSecret>('get') },
  durableObject: { what: 'a Durable Object namespace', is: isDurableObjectNamespace },
};

function hasMethods<T>(...methods: string[]): (value: unknown) => value is T {
  return (value): value is T =>
    typeof value === 'object' && value !== null && methods.every(method => typeof (value as Record<string, unknown>)[method] === 'function');
}

/** Refused by binding and the readers here: the message names the binding, never a value. */
export class WorkersBindingError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'WorkersBindingError';
  }
}

/**
 * The env's string bindings, by name: what the config loaders read on
 * Workers. Every other binding is left out.
 */
export function stackEnvOf(env: WorkersEnv): StackEnv {
  const out: Record<string, string> = {};
  for (const [name, value] of Object.entries(env)) {
    if (typeof value === 'string') out[name] = value;
  }
  return out;
}

/**
 * The binding named name, of kind. Throws WorkersBindingError when the env
 * has none, or one of another kind.
 */
export function binding<K extends BindingKind>(env: WorkersEnv, name: string, kind: K): Bindings[K] {
  const { what, is } = KINDS[kind];
  if (!(name in env) || env[name] === undefined) {
    throw new WorkersBindingError(`the Worker has no binding ${name}, which its config names as ${what}`);
  }
  const value = env[name];
  if (!is(value)) {
    throw new WorkersBindingError(`the Worker's binding ${name} is not ${what}, which its config names it as`);
  }
  return value;
}

/**
 * A fetch that sends each request through the service binding: what an
 * SDK client's fetch option takes, so its calls reach the callee's Worker
 * whatever host its base URL names (D64, section 18.10).
 */
export function serviceFetch(fetcher: ServiceFetcher): typeof fetch {
  return ((input: RequestInfo | URL, init?: RequestInit) => fetcher.fetch(input, init)) as typeof fetch;
}

/**
 * The binding through which a Worker of a self-hosted workerd bundle has the
 * process sign its service tokens, and reads its callers' public keys: the
 * bundle's service-keys.js, which holds each server's key in memory (section
 * 22 of docs/stack-model.md). stack/workerdconfig holds the same names.
 */
export const WORKERD_SERVICE_KEYS = 'WORKERD_SERVICE_KEYS';

/** The origin of the URLs that binding answers. No request to it leaves the process. */
const WORKERD_SERVICE_KEYS_ORIGIN = 'http://service-keys.workerd.internal';

/** A token of the bundle's is asked for again when less than this remains. */
const WORKERD_TOKEN_REFRESH_BEFORE_MS = 60_000;

/**
 * The service credential of the server, job or worker named caller for a
 * callee in the same workerd bundle: a token the process signs as caller, for
 * the deployable the endpoint's binding reaches. Undefined when the Worker
 * has no WORKERD_SERVICE_KEYS binding, as on Cloudflare, or the endpoint
 * names no binding.
 *
 * A token is cached until a minute before it expires. Requests that find none
 * each ask for their own: a Worker may lose a promise of a request that ends.
 */
export function workerdServiceCredential(env: WorkersEnv, caller: string, endpoint: Service): ServiceCredentialConfig | undefined {
  const audience = endpoint.binding?.worker;
  if (env[WORKERD_SERVICE_KEYS] === undefined || !audience) return undefined;
  const keys = binding(env, WORKERD_SERVICE_KEYS, 'service');
  let cached: { token: string; refreshAt: number } | undefined;
  return {
    headers: [SERVICE_AUTHORIZATION_HEADER],
    token: async fresh => {
      if (!fresh && cached && Date.now() < cached.refreshAt) return cached.token;
      const response = await keys.fetch(`${WORKERD_SERVICE_KEYS_ORIGIN}/token`, { method: 'POST', body: JSON.stringify({ caller, audience }) });
      const token = await response.text();
      if (!response.ok) throw new Error(`the bundle's service keys answered ${response.status} for a token of ${caller}: ${token.trim()}`);
      const exp = unverifiedPayload(token)?.exp;
      cached = { token, refreshAt: typeof exp === 'number' ? exp * 1000 - WORKERD_TOKEN_REFRESH_BEFORE_MS : 0 };
      return token;
    },
  };
}

/**
 * The options of a service authenticator on a Worker: it reads the keys of a
 * caller in the same workerd bundle through the WORKERD_SERVICE_KEYS binding,
 * and fetches any other issuer's as it does everywhere.
 */
export function workerdServiceKeys(env: WorkersEnv): ServiceAuthenticatorOptions {
  return {
    fetchKeys: async (url, bearer, ca) => {
      if (!url.startsWith(`${WORKERD_SERVICE_KEYS_ORIGIN}/`)) return fetchJwks(url, bearer, ca);
      const response = await binding(env, WORKERD_SERVICE_KEYS, 'service').fetch(url);
      if (!response.ok) throw new Error(`the bundle's service keys answered ${response.status} for ${url}`);
      return response.json();
    },
  };
}

/** The secrets of each env, by name: each awaited once per isolate, and again after a failure. */
const secrets = new WeakMap<object, Map<string, Promise<string>>>();

/**
 * The value of each Secrets Store secret binding named in names, awaited
 * once per isolate: a later call returns what the first read, and a get
 * that failed is tried again on the next call. Rejects with
 * WorkersBindingError naming a binding that is missing or no secret, and
 * with the get's own error, after the binding's name, when it fails. A
 * name optional lists, an optional Secret<T> field's, is left out when the
 * Worker has no binding of it: the environment binds a provider's secret
 * setting only where the provider of its slot reads it (D159, #702).
 */
export async function loadSecrets(env: WorkersEnv, names: readonly string[], optional: readonly string[] = []): Promise<Record<string, string>> {
  const bound = names.filter(name => !optional.includes(name) || (env as Record<string, unknown>)[name] !== undefined);
  if (bound.length !== names.length) return loadSecrets(env, bound);
  let cache = secrets.get(env);
  if (cache === undefined) {
    cache = new Map();
    secrets.set(env, cache);
  }
  const values = names.map(name => {
    let value = cache.get(name);
    if (value === undefined) {
      const secret = binding(env, name, 'secret');
      value = Promise.resolve()
        .then(() => secret.get())
        .then(
          read => {
            if (typeof read !== 'string') throw new WorkersBindingError(`the Secrets Store secret ${name} answered no string`);
            return read;
          },
          (error: unknown) => {
            throw new WorkersBindingError(`the Secrets Store secret ${name}: ${error instanceof Error ? error.message : String(error)}`);
          }
        );
      value.catch(() => cache.delete(name));
      cache.set(name, value);
    }
    return value;
  });
  const read = await Promise.all(values);
  return Object.fromEntries(names.map((name, i) => [name, read[i]!]));
}

/**
 * The env's strings, as stackEnvOf gives them, with the value of each
 * Secrets Store secret named in names under its name: what a config whose
 * fields include Secret<T> ones loads from on Workers.
 */
export async function stackEnvWithSecrets(env: WorkersEnv, names: readonly string[], optional: readonly string[] = []): Promise<StackEnv> {
  return { ...stackEnvOf(env), ...(await loadSecrets(env, names, optional)) };
}

/** The header Cloudflare sets to the client's address. */
export const CONNECTING_IP_HEADER = 'CF-Connecting-IP';

/**
 * The client's address, from CF-Connecting-IP, in the shape of Bun.serve's
 * server.requestIP, which the Hono adapter reads from the env app.fetch
 * takes: app.fetch(request, { requestIP }). Null when the header is absent.
 */
export function requestIP(request: Request): { address: string } | null {
  const address = request.headers.get(CONNECTING_IP_HEADER)?.trim();
  return address ? { address } : null;
}

/**
 * A value built once per isolate: the first call builds it, every later
 * call shares it, and a build that rejects is forgotten, so the next call
 * builds again. Calls while a build runs share that build.
 */
export function perIsolate<T>(build: () => T | Promise<T>): () => Promise<T> {
  let built: Promise<T> | undefined;
  return () => {
    if (built === undefined) {
      const attempt = Promise.resolve().then(build);
      built = attempt;
      attempt.catch(() => {
        if (built === attempt) built = undefined;
      });
    }
    return built;
  };
}

/**
 * Installs the process's queue waker from a Worker's bindings (D145, D151):
 * QUEUE_WAKES, a plain_text binding the platform writes, says which wakes
 * each queue's enqueue sends, and a wake that names a binding starts a run
 * of the Workflow of that name the Worker holds, which waits until the
 * message is due and drains the worker's queues. A Worker with no
 * QUEUE_WAKES sends none. A value that is no JSON object of wakes throws
 * here, as the entry loads, and Cloudflare refuses the version. The
 * entrypoint hands queueWakesSettled to each invocation's waitUntil, so a
 * wake sent near the end of a request still goes out.
 */
export function installQueueWakes(env: WorkersEnv): void {
  const value = env[QUEUE_WAKES_VARIABLE];
  const wakes = parseQueueWakes(typeof value === 'string' ? value : undefined);
  const creates = hasMethods<QueueWakeBinding>('create');
  setProcessQueueWaker(
    queueWaker(wakes, {
      fetch: (url, init) => fetch(url, init),
      now: () => Date.now(),
      warn: (message, fields) => console.warn(JSON.stringify({ level: 'warn', msg: message, ...fields })),
      binding: name => {
        const held = env[name];
        return creates(held) ? held : undefined;
      },
    })
  );
}

export { queueWakesSettled } from './queue-wake.js';

export interface DrainFiringOptions extends Omit<FiringOptions, 'wake'> {
  readonly tickSeconds: number;
  readonly isWake: boolean;
  readonly dueAt?: number | undefined;
}

/**
 * Runs a generated worker's cron or Workflow firing. A wake exits after a
 * quiet period. A slower-than-minute cron exits as soon as the queue drains
 * and both kinds of firing can schedule work before the next slow tick.
 */
export async function runDrainFiring(env: WorkersEnv, queues: readonly WorkerQueue[], options: DrainFiringOptions): Promise<Firing> {
  const { tickSeconds, isWake, dueAt, ...firingOptions } = options;
  const firing = await runFiring(queues, {
    ...firingOptions,
    ...(isWake || tickSeconds > 60 ? { wake: { idleMs: isWake ? WAKE_IDLE_MS : 0, horizonMs: WAKE_HORIZON_MS } } : {}),
  });
  if (tickSeconds > 60) {
    await scheduleSelfWake(env, firing, tickSeconds * 1000, options.logger, dueAt);
  }
  return firing;
}

/**
 * Schedules a one-shot continuation run of a drainer's own Workflow through
 * its self-wake relay binding (WORKER_SELF_WAKE) when a firing with a
 * lengthened fallback cron (tick > 1m) ends with either:
 *
 * - a backlog after making progress (at least one message handled or failed),
 *   so a burst continues promptly without spinning infinitely when every
 *   handler times out and is released; or
 * - no backlog, and a delayed message, retry, or deadline due within tickMs
 *   (before the next fallback cron).
 *
 * currentDueAt is the scheduled dueAt of the current Workflow wake run, if
 * any: ensuring targetDueAt lands in a later second avoids colliding with
 * the running Workflow's own instance id. Failures are logged and never
 * throw: the fallback cron still catches any missed self-wake.
 */
export async function scheduleSelfWake(
  env: WorkersEnv,
  firing: Firing,
  tickMs: number,
  logger?: Logger,
  currentDueAt?: number
): Promise<void> {
  const bindingName = env[WORKER_SELF_WAKE_VARIABLE];
  if (typeof bindingName !== 'string' || bindingName === '') return;

  const now = Date.now();
  let targetDueAt: number | undefined;
  let reason: 'backlog' | 'next_due' | undefined;

  if (firing.backlog.length > 0) {
    const progressed = firing.queues.some(q => q.run.handled > 0 || q.run.failed > 0);
    if (!progressed) return;
    targetDueAt = now + 1_000;
    reason = 'backlog';
  } else if (firing.nextDueMs !== undefined && firing.nextDueMs <= tickMs) {
    targetDueAt = now + firing.nextDueMs;
    reason = 'next_due';
  } else {
    return;
  }

  if (currentDueAt !== undefined && Number.isFinite(currentDueAt)) {
    const minNext = Math.ceil(currentDueAt / 1000) * 1000 + 1_000;
    if (targetDueAt < minNext) targetDueAt = minNext;
  }

  const warn = (msg: string, fields: Readonly<Record<string, unknown>>): void => {
    if (logger) logger.warn(msg, fields);
    else console.warn(JSON.stringify({ level: 'warn', msg, ...fields }));
  };

  const creates = hasMethods<QueueWakeBinding>('create');
  const relay = env[bindingName];
  if (!creates(relay)) {
    warn('self-wake skipped: drainer holds no self-wake binding', { binding: bindingName, reason });
    return;
  }

  const id = wakeRunId(targetDueAt);
  try {
    await relay.create({ id, params: { dueAt: targetDueAt } });
  } catch (error) {
    const message = error instanceof Error ? error.message : String(error);
    if (/already exists|already_exists|duplicate/i.test(message)) return;
    warn('self-wake failed: the fallback cron finds the message', { binding: bindingName, id, reason, error: message });
  }
}

/**
 * The id of the run of a drainer's Workflow that is instance `instance`
 * (1-based, past the firing's own) of the Cron Trigger firing scheduled at
 * scheduledTime: one id per firing and instance, so a firing Cloudflare
 * retries starts no second run, and none shares a wake's `due-<second>`.
 */
export function fanOutRunId(scheduledTime: number, instance: number): string {
  return `firing-${Math.floor(scheduledTime / 1000)}-${instance}`;
}

/**
 * Starts the other claim loops of a firing of a drainer that runs more than
 * one instance (D92, #670): instances - 1 runs of the worker's own
 * Workflow, through its self-wake relay binding (WORKER_SELF_WAKE), each due
 * at the firing's scheduled time, so each runs one drain as a wake's run
 * does, an invocation of its own with its own CPU time, beside the firing's.
 * A run stops once the queue held and found nothing for a while, so a quiet
 * queue does not keep the other instances, or their database connections,
 * for the window. The cloudflare target binds WORKER_INSTANCES and the relay
 * when an environment runs the worker on more than one instance.
 *
 * Resolves to how many runs it started; a run of that id that exists
 * already, from a firing Cloudflare retried, is not counted again. A missing
 * relay or a failed create is logged and never throws: the firing's own
 * claim loop still runs, and the next firing starts the runs again.
 */
export async function fanOutFiring(env: WorkersEnv, instances: number, scheduledTime: number, logger?: Logger): Promise<number> {
  if (!Number.isSafeInteger(instances) || instances <= 1) return 0;
  const warn = (msg: string, fields: Readonly<Record<string, unknown>>): void => {
    if (logger) logger.warn(msg, fields);
    else console.warn(JSON.stringify({ level: 'warn', msg, ...fields }));
  };
  const bindingName = env[WORKER_SELF_WAKE_VARIABLE];
  const relay = typeof bindingName === 'string' && bindingName !== '' ? env[bindingName] : undefined;
  if (!hasMethods<QueueWakeBinding>('create')(relay)) {
    warn('fan-out skipped: the drainer holds no self-wake binding, so this firing runs one claim loop', {
      [WORKER_INSTANCES_VARIABLE]: instances,
      binding: typeof bindingName === 'string' ? bindingName : undefined,
    });
    return 0;
  }
  const dueAt = Number.isFinite(scheduledTime) ? scheduledTime : Date.now();
  const started = await Promise.all(
    Array.from({ length: instances - 1 }, async (_, i) => {
      const id = fanOutRunId(dueAt, i + 1);
      try {
        await relay.create({ id, params: { dueAt } });
        return 1;
      } catch (error) {
        const message = error instanceof Error ? error.message : String(error);
        if (!/already exists|already_exists|duplicate/i.test(message)) {
          warn('fan-out run failed: this firing runs one claim loop fewer', { binding: bindingName, id, error: message });
        }
        return 0;
      }
    })
  );
  return started.reduce<number>((sum, n) => sum + n, 0);
}

/**
 * Opens a `DurableStreamBroker` over a Worker's Durable Object namespace
 * binding (`DurableStreamObject`, #793). Refuses a missing or invalid binding
 * with `WorkersBindingError`.
 */
export function durableStreamBrokerFrom(
  env: WorkersEnv,
  name: string,
  options?: DurableObjectStreamBrokerOptions
): DurableStreamBroker {
  const held = env[name];
  const valid =
    typeof held === 'object' &&
    held !== null &&
    (typeof (held as DurableObjectNamespaceLike).getByName === 'function' ||
      (typeof (held as DurableObjectNamespaceLike).idFromName === 'function' &&
        typeof (held as DurableObjectNamespaceLike).get === 'function'));
  if (!valid) {
    throw new WorkersBindingError(`binding ${name} is not a Durable Object namespace`);
  }
  return createDurableObjectStreamBroker(held as DurableObjectNamespaceLike, options);
}

export {
  isDurableObjectNamespace,
  MemoryStoreObject,
  openDurableObjectMemoryStore,
  type DurableObjectMemoryStoreOptions,
  type DurableObjectNamespaceBinding,
  type DurableObjectSqlStorage,
  type DurableObjectState,
  type DurableObjectStorage,
  type DurableObjectStub,
  type MemoryStoreObjectOptions,
};

export {
  DEFAULT_DURABLE_STREAM_HEARTBEAT_MS,
  DEFAULT_DURABLE_STREAM_MAX_EVENTS,
  DEFAULT_DURABLE_STREAM_MAX_LIFETIME_SECONDS,
  DEFAULT_DURABLE_STREAM_TTL_SECONDS,
  DurableStreamObject,
  createDurableObjectStreamBroker,
  createMemoryDurableStreamBroker,
  createMemoryStoreDurableStreamBroker,
  formatDurableSseEvent,
  parseDurableStreamCursor,
  type DurableObjectNamespaceLike,
  type DurableObjectSqlCursor,
  type DurableObjectStateLike,
  type DurableObjectStorageLike,
  type DurableObjectStubLike,
  type DurableObjectStreamBrokerOptions,
  type DurableStreamBroker,
  type DurableStreamCreateOptions,
  type DurableStreamDetachedOptions,
  type DurableStreamEvent,
  type DurableStreamSnapshot,
  type DurableStreamStateStore,
  type DurableStreamStatus,
  type DurableStreamSubscribeOptions,
  type DurableStreamWriter,
} from './durable-stream.js';
