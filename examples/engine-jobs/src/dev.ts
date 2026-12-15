// The job runner on development mode (D117): the jobs, workers and batches
// of schemas/dev, served by @superschematic/rules-handler, the handler of
// the behaviors' core. A row is kept as JSON in the handler's own tables
// over one SQLite connection, a publish takes effect at once, and the
// behaviors run on the core (runtime/engine/rust/rules-behaviors). The
// host's clock and its runner are the caller's, so a test moves time by
// hand.
//
// How it is built (README.md, "How it works"):
//
// - Links, Search and Queue are no behaviors: D103 folds each into a
//   schema feature, and the build refuses them.
//   - A job's batch is a relation (batch, held as batchId).
//   - Search is a list's text filter: filter[title][contains] matches a
//     title anywhere, case aside. Development mode serves no searchText, no
//     weights and no ranking (D62's search fields wait).
//   - A claim (claim below) is the declared read of the queued jobs of a
//     topic, most urgent first, and one startJob command per candidate.
//     The command takes the lease, moves the job and reserves CPU time.
//     A refusal rolls back all three and the read goes on.
// - A job's Dependencies gates running, so a job a batch stamped does not
//   start before the steps it comes after, and a claim skips one the read
//   shows dependenciesBlocked.
// - A job keeps no result field: the result is the successful attempt's
//   detail, in Retries' attempts. A worker writes a job only through the
//   work's operations, since the policy as data cannot tell an update from
//   a create and so grants a worker no update. Retries' resultField would
//   keep the result on the job instead: recordAttempt writes a kept result
//   to the field it names, in the attempt's command (D104).
// - The types are Job, Worker and Batch. A row is its own fields beside its
//   behaviors' fields: Workflow's is the field status, as a table's
//   status: Workflow<> is (D117), and the rest are each named after their
//   behavior (leaseToken, blueprintChildren).
// - A caller is the one its bearer token names (authenticate), and the
//   policy is data (devPolicy).
// - The runner is the host's: runDue runs the changes the writes queued,
//   Reactions among them, and the deadlines due by the host's clock, Lease's
//   expiries and Presence's misses, as devRunner.
import { readFileSync } from 'node:fs';

import { Dev, loadHandler, SqliteStore, type Authenticate, type Caller, type Policy, type SqliteConnection } from '@superschematic/rules-handler';

// The simulator and the development host execute the very same declaration.
// Keep the base schemas usable by hosts without the project declaration.
const { declarations } = JSON.parse(readFileSync(new URL('../claim.json', import.meta.url), 'utf8')) as { declarations: { name: string }[] };

/** The schemas, in the order they are published: a job's batch relation points at a live Batch. */
export const devSchemas: readonly Record<string, unknown>[] = ['workers', 'batches', 'jobs'].map((name) => {
  const schema = JSON.parse(readFileSync(new URL(`../schemas/dev/${name}.schema.json`, import.meta.url), 'utf8'));
  if (name === 'jobs') {
    schema.types.Job.behaviors.push({ name: declarations[0]!.name });
  }
  return schema;
});

/** The workers: each is its own principal, and its Worker row has its subject as its id. */
export const workers = ['worker-1', 'worker-2'];

/** The callers this example knows, by subject. */
export const devCallers: Readonly<Record<string, Caller>> = {
  // An operator: defines the schemas, queues jobs and batches, and may
  // override a lease (Lease's overridePermission).
  operator: { subject: 'operator', permissions: ['schemas', 'jobs', 'workers', 'batches'] },
  // A worker reads jobs and does their work, and beats its Worker row.
  ...Object.fromEntries(workers.map((subject) => [subject, { subject, permissions: ['jobs.read', 'jobs.work', 'workers.read', 'workers.work'] }])),
};

/** Each caller's bearer token, by subject: <subject>-token. */
export const tokens: Readonly<Record<string, string>> = Object.fromEntries(Object.keys(devCallers).map((subject) => [subject, `${subject}-token`]));

/**
 * authenticate is the host's Authenticate: it turns a request's bearer
 * token into the caller it names, or undefined (401). This example looks
 * the token up in a fixed table; a deployment verifies a signed token or a
 * session instead. The runner's principal, devRunner, has no token.
 */
export const authenticate: Authenticate = (request) => {
  const header = request.headers.get('authorization') ?? '';
  const match = /^Bearer\s+(\S+)$/i.exec(header.trim());
  if (match === null) {
    return undefined;
  }
  const subject = Object.keys(tokens).find((name) => tokens[name] === match[1]);
  return subject === undefined ? undefined : devCallers[subject];
};

/**
 * The caller the host's runner runs the queues and the deadlines as: a
 * Presence miss expires the missing worker's leases, which needs Lease's
 * overridePermission. Background requests use the dedicated system
 * principal, which the policy below admits for the example's three schemas.
 */
export const devRunner: Caller = { subject: 'system', permissions: ['jobs.override'] };

/** The operations that do the work, which a worker may call: Workflow's, Lease's, Budget's and Retries'. */
const workOperations = ['startJob', 'acquire', 'heartbeat', 'release', 'reserve', 'recordUsage', 'settle', 'recordAttempt', 'transition', 'acknowledge'];

/**
 * The access policy, as development mode's data: defining and publishing to
 * a holder of schemas.<action>; the work to a holder of jobs.work, and a
 * beat to one of workers.work, which the operator's jobs and workers cover;
 * and the rest to a holder of <table>.<action>, the tables by the names of
 * their permissions. A permission covers every permission nested under it,
 * so the operator's jobs covers jobs.write and the jobs.override that
 * Lease's config names.
 */
export const devPolicy: Policy = {
  rules: [
    { action: ['define', 'publish'], require: 'schemas.{action}' },
    { subject: 'system', namespace: 'default', action: ['read', 'write'], schema: ['Job', 'Worker', 'Batch'], allow: true },
    { action: 'write', schema: 'Job', operation: workOperations, require: 'jobs.work' },
    { action: 'write', schema: 'Worker', operation: ['beat'], require: 'workers.work' },
    { action: ['read', 'write'], schema: 'Job', require: 'jobs.{action}' },
    { action: ['read', 'write'], schema: 'Worker', require: 'workers.{action}' },
    { action: ['read', 'write'], schema: 'Batch', require: 'batches.{action}' },
  ],
};

/**
 * openJobsDev serves the schemas on development mode over a SQLite
 * connection (bun:sqlite's Database or node:sqlite's DatabaseSync) on the
 * clock given: it publishes each schema as the operator and registers a
 * Worker row for each worker, its subject its id. The host runs its queues
 * only when asked (dev.runDue()).
 */
export async function openJobsDev(connection: SqliteConnection, clock: () => number): Promise<Dev> {
  const handler = await loadHandler();
  handler.declare(declarations);
  const dev = await Dev.open((layout, codec) => new SqliteStore(connection, layout, codec), {
    handler,
    policy: devPolicy,
    clock,
    drain: 'whenAsked',
    runner: devRunner,
    authenticate,
  });
  const operator = devCallers.operator!;
  for (const document of devSchemas) {
    await dev.request(operator, { kind: 'define', document });
    await dev.request(operator, { kind: 'publish', type: String(document.name) });
  }
  for (const subject of workers) {
    await dev.request(operator, { kind: 'create', type: 'Worker', data: { id: subject, subject } });
  }
  return dev;
}

/** An answer of a route: its status, and its data on success or the problem document on a refusal. */
export interface Reply {
  status: number;
  body: any;
}

/** A caller's view of the routes under /namespaces/default, through dev.http. */
export interface DevClient {
  readonly subject: string;
  /** Calls a route, the preconditions given as the Preconditions header, each use's entry by its id. */
  call(method: string, route: string, body?: unknown, preconditions?: Record<string, unknown>): Promise<Reply>;
  /** Calls an operation of a job, presenting its lease's token when given. */
  job(id: string, operation: string, params?: unknown, token?: number): Promise<Reply>;
}

/** devClient calls the routes as one of devCallers, by its bearer token. */
export function devClient(dev: Dev, subject: string): DevClient {
  const token = tokens[subject];
  if (token === undefined) {
    throw new Error(`no caller ${subject}`);
  }
  const call = async (method: string, route: string, body?: unknown, preconditions?: Record<string, unknown>): Promise<Reply> => {
    const headers: Record<string, string> = { authorization: `Bearer ${token}` };
    if (body !== undefined) {
      headers['content-type'] = method === 'PATCH' ? 'application/merge-patch+json' : 'application/json';
    }
    if (preconditions !== undefined) {
      headers.preconditions = JSON.stringify(preconditions);
    }
    const response = await dev.http(
      new Request(`http://jobs.dev/namespaces/default${route}`, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) })
    );
    const text = await response.text();
    const json = text === '' ? {} : (JSON.parse(text) as { data?: unknown });
    return { status: response.status, body: response.ok ? json.data : json };
  };
  return {
    subject,
    call,
    job: (id, operation, params = {}, token) =>
      call('POST', `/schemas/Job/instances/${id}/operations/${operation}`, params, token === undefined ? undefined : { Lease: { token } }),
  };
}

/** A job a claim holds: its row as the read gave it, and its lease's token, which every write to it presents. */
export interface Claimed {
  id: string;
  token: number;
  job: Record<string, any>;
}

/**
 * Read queued jobs in priority order. A stale candidate, a newly blocked
 * job or a budget veto leaves no partial claim. Keep reading until one
 * command commits or the last page is exhausted.
 */
export async function claim(client: DevClient, topic?: string): Promise<Claimed | null> {
  const query = new URLSearchParams({ 'filter[status]': 'queued', sort: '-priority,id', limit: '50' });
  if (topic !== undefined) {
    query.set('filter[topic]', topic);
  }
  for (;;) {
    const page = await client.call('GET', `/schemas/Job/instances?${query}`);
    if (page.status !== 200) {
      throw new Error(`the read of the queued jobs answered ${page.status}: ${JSON.stringify(page.body)}`);
    }
    for (const job of page.body.items as Record<string, any>[]) {
      if (job.dependenciesBlocked === true) {
        continue;
      }
      const started = await client.job(job.id, 'startJob');
      if (started.status === 200) {
        return { id: job.id, token: started.body.token as number, job };
      }
      if (started.status !== 409 && started.status !== 404) {
        throw new Error(`startJob answered ${started.status}: ${JSON.stringify(started.body)}`);
      }
    }
    if (!page.body.next) {
      return null;
    }
    query.set('cursor', page.body.next);
  }
}

/**
 * finish is a successful attempt: the CPU seconds the work used charged to
 * the budget, the attempt recorded with its result in its detail, the job
 * moved to done and its lease released, each presenting the lease's token.
 */
export async function finish(client: DevClient, claimed: Claimed, result: string, cpuSeconds: number): Promise<void> {
  const { id, token } = claimed;
  for (const [operation, params] of [
    ['recordUsage', { meter: 'cpuSeconds', amount: cpuSeconds }],
    ['recordAttempt', { detail: { result } }],
  ] as const) {
    const reply = await client.job(id, operation, params, token);
    if (reply.status !== 200) {
      throw new Error(`${operation} answered ${reply.status}: ${JSON.stringify(reply.body)}`);
    }
  }
  for (const [operation, params] of [
    ['transition', { to: 'done' }],
    ['release', {}],
  ] as const) {
    const reply = await client.job(id, operation, params, token);
    if (reply.status !== 200) {
      throw new Error(`${operation} answered ${reply.status}: ${JSON.stringify(reply.body)}`);
    }
  }
}

/**
 * fail is a failed attempt of a failure class: Retries counts it, and
 * fails the job once its caps run out, at once for a terminal class. A job
 * it leaves running is released, so Lease's onExpiry puts it back in the
 * queue. Resolves to recordAttempt's answer.
 */
export async function fail(client: DevClient, claimed: Claimed, failure: 'transient' | 'invalid' | 'cancelled', detail: string): Promise<Reply> {
  const recorded = await client.job(claimed.id, 'recordAttempt', { failure, detail: { message: detail } }, claimed.token);
  if (recorded.status !== 200) {
    throw new Error(`recordAttempt answered ${recorded.status}: ${JSON.stringify(recorded.body)}`);
  }
  const released = await client.job(claimed.id, 'release', {}, claimed.token);
  if (released.status !== 200) {
    throw new Error(`release answered ${released.status}: ${JSON.stringify(released.body)}`);
  }
  return recorded;
}
