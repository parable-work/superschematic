import type { Logger } from './logger.js';
import type { TracedMessage } from './telemetry-core.js';
import { isDeadLetter } from './queue-core.js';

export { DeadLetter, isDeadLetter } from './queue-core.js';
import { restoreWorkerTenantContext, withTenant } from './tenancy.js';

/*
The claim loop of a stack's TypeScript worker (D53, section 8.8 of
docs/stack-model.md), the twin of the Go runtime's worker.Run: the process
that claims the messages of a queue of a database and handles each with an
API's Deps. The worker's generated main.ts builds a WorkerQueue from the
claims of the runtime's postgresQueue, each message with the handler of the
API's Workers, and calls runWorker. This is the package's ./worker entry,
which imports nothing: the claims are the queue's functions, so the loop is
the same for every queue.

runWorker claims up to its concurrency of messages at a time and runs each
handler at once, extending the message's claim every third of the lease
while the handler runs, so a handler longer than the lease keeps its
message. A handler that resolves completes its message; one that rejects,
or throws, fails it, which the queue retries after its backoff or marks
dead. Each outcome is logged. After a claim that found fewer messages than
it had slots for, it waits a second before claiming again, and after one
that failed, longer each time, up to thirty seconds.

When its signal aborts (SIGTERM), it claims nothing more and gives the
running handlers the grace to finish. Then it aborts the signal each
handler was given, releases their messages, which are due again at once
for another worker, and resolves. A handler that settles after its
message was released changes nothing: JavaScript cannot stop it, but the
process exits after runWorker resolves.

Beside the claims, runWorker prunes the queue (D68): when it starts and
every five minutes after, it deletes the done messages older than the
queue's retention, PRUNE_BATCH at a time until a batch is short, and logs
how many. Every instance of every worker of the queue prunes, which is
safe: each batch skips the rows another holds, and a row deleted once is
gone. It never deletes a dead message.

On Cloudflare Workers no process runs until it is stopped, so a worker's
drain.ts runs runWorker at each firing of a Cron Trigger every minute, with
a signal that aborts after WORKER_DRAIN_SECONDS, which the target sets, and
then stops as it stops at SIGTERM (D92): a firing claims, handles and
prunes as a process does, for its window.
*/

/** The environment variable a platform sets to the number of messages a worker handles at a time. */
export const WORKER_CONCURRENCY_VARIABLE = 'WORKER_CONCURRENCY';

/**
 * The environment variable, a binding on Workers, the cloudflare target
 * sets to how long each firing of a worker's Cron Trigger claims, in
 * seconds (D92).
 */
export const WORKER_DRAIN_SECONDS_VARIABLE = 'WORKER_DRAIN_SECONDS';

/** How long a firing claims unless WORKER_DRAIN_SECONDS says: within the minute between firings, with room for a grace. */
export const DEFAULT_DRAIN_SECONDS = 50;

/**
 * The environment variable, a binding on Workers, the cloudflare target
 * sets to a drainer's fallback cron interval in seconds when it is longer
 * than one minute (e.g. 900 for 15m, 3600 for 1h).
 */
export const WORKER_TICK_SECONDS_VARIABLE = 'WORKER_TICK_SECONDS';

/** The default fallback cron interval of a Workers drainer, in seconds (1 minute). */
export const DEFAULT_TICK_SECONDS = 60;

/**
 * The environment variable, a binding on Workers, the cloudflare target
 * sets to the name of the drainer's self-wake relay binding when its
 * fallback cron interval is longer than one minute.
 */
export const WORKER_SELF_WAKE_VARIABLE = 'WORKER_SELF_WAKE';

/**
 * The environment variable, a binding on Workers, the cloudflare target
 * sets to a drainer's instances when the environment runs more than one
 * (D92, #670): each firing of its Cron Trigger runs that many claim loops,
 * its own and one run of the worker's Workflow for each other instance,
 * which it starts through the relay WORKER_SELF_WAKE names (fanOutFiring in
 * ./workers).
 */
export const WORKER_INSTANCES_VARIABLE = 'WORKER_INSTANCES';

/**
 * The environment variables a platform sets on a worker in drain mode
 * (D145): WORKER_MODE is "drain", WORKER_IDLE_SECONDS how long the worker
 * waits with no message ready or held before it exits, and WORKER_SLOTS
 * how many of it may run at once. A worker with no WORKER_MODE, or "pool",
 * polls until it is stopped.
 */
export const WORKER_MODE_VARIABLE = 'WORKER_MODE';
export const WORKER_IDLE_SECONDS_VARIABLE = 'WORKER_IDLE_SECONDS';
export const WORKER_SLOTS_VARIABLE = 'WORKER_SLOTS';

/** How long a worker in drain mode waits idle before it exits, unless WORKER_IDLE_SECONDS says. */
export const DEFAULT_DRAIN_IDLE_MS = 30_000;

/**
 * How far ahead a worker in drain mode that found its queue idle looks for
 * a message that is not due yet, a delayed one or a retry after its
 * backoff (D145): it waits for one due within this horizon instead of
 * exiting, and leaves one due later to the platform's next start, a wake
 * or its tick. Five minutes is gcp's default tick, so with that tick a
 * message waits at most about one tick past its due time whether the
 * worker waits for it or not; and a worker kept for it costs at most five
 * minutes of a task that does nothing.
 */
export const DRAIN_HORIZON_MS = 300_000;

/**
 * How a worker in drain mode runs (D145): it claims as any worker does, and
 * runWorker resolves once no message was ready or held for idleMs, so the
 * process exits 0 and a queue that is empty runs nothing. slots is how many
 * such workers may run at once: each takes one of that many locks named for
 * its queue as it starts (WorkerQueue.slot), and one that finds none free
 * resolves at once, so starts that overlap cost a start and nothing else.
 */
export interface WorkerDrain {
  /** How long the worker waits with no message ready or held before it stops; DEFAULT_DRAIN_IDLE_MS unless set. */
  readonly idleMs?: number;
  /** How many workers may drain the queue at once; one unless set. */
  readonly slots?: number;
}

/**
 * The drain the environment gives a worker, or undefined for one that runs
 * as a pool's instance: WORKER_MODE unset, empty or "pool". Throws for a
 * mode it does not know, and for an idle time or a slot count that is not
 * a whole number, one or more.
 */
export function workerDrain(env: Readonly<Record<string, string | undefined>> = processEnv()): WorkerDrain | undefined {
  const mode = env[WORKER_MODE_VARIABLE];
  if (mode === undefined || mode === '' || mode === 'pool') return undefined;
  if (mode !== 'drain') throw new Error(`${WORKER_MODE_VARIABLE} is ${JSON.stringify(mode)}; it is "pool" or "drain"`);
  const whole = (name: string): number | undefined => {
    const value = env[name];
    if (value === undefined || value === '') return undefined;
    const n = Number(value);
    if (!/^\d+$/.test(value.trim()) || !Number.isSafeInteger(n) || n < 1) {
      throw new Error(`${name} is ${JSON.stringify(value)}; it is a whole number, one or more`);
    }
    return n;
  };
  const seconds = whole(WORKER_IDLE_SECONDS_VARIABLE);
  return { idleMs: seconds === undefined ? DEFAULT_DRAIN_IDLE_MS : seconds * 1000, slots: whole(WORKER_SLOTS_VARIABLE) ?? 1 };
}

/** How long a stopping worker lets its handlers finish: under the ten seconds Cloud Run gives a container after SIGTERM. */
export const DEFAULT_GRACE_MS = 8_000;

/** How long a worker waits to claim again after a claim found fewer messages than it had slots for. */
export const DEFAULT_IDLE_MS = 1_000;

/** How often a worker prunes its queue's done messages, after the prune it starts with. */
export const DEFAULT_PRUNE_EVERY_MS = 300_000;

/**
 * How many done messages one prune statement deletes at most, so no
 * statement holds its locks for long; a prune runs another while one
 * deletes a whole batch.
 */
export const PRUNE_BATCH = 1_000;

/** The longest wait after a claim that failed, which doubles from the idle wait. */
const MAX_BACKOFF_MS = 30_000;

/** How long each complete, fail, extend, release and prune batch may take, so a stopping worker still records them. */
const OP_TIMEOUT_MS = 5_000;

/** The longest error a failed message records. */
const MAX_CAUSE = 4_000;

/** Outcome label for queue claim metrics. */
export type QueueClaimOutcome = 'ok' | 'error';

/** Outcome label for queue message outcome metrics. */
export type QueueMessageOutcome = 'completed' | 'retried' | 'dead' | 'released' | 'error';

/** Hook telemetry installs to record worker claim and outcome metrics without coupling worker.ts to OpenTelemetry. */
export interface WorkerMetricsRecorder {
  recordClaim(queue: string, count: number, outcome: QueueClaimOutcome): void;
  recordOutcome(queue: string, outcome: QueueMessageOutcome): void;
}

let workerMetricsRecorder: WorkerMetricsRecorder | undefined;

/** Registers or clears the metrics recorder used by the worker claim loop. */
export function setWorkerMetricsRecorder(recorder: WorkerMetricsRecorder | undefined): void {
  workerMetricsRecorder = recorder;
}

/** A message a worker claimed: its ID, the claim's token, the attempt this is, from 1, optional traceparent, optional tenantId, and the handler of it. */
export interface WorkerMessage {
  readonly id: string;
  readonly token: string;
  readonly attempt: number;
  /** Optional W3C traceparent captured when the message was enqueued. */
  readonly traceparent?: string;
  /** Optional tenantId captured when a tenant-scoped message was enqueued (#923). */
  readonly tenantId?: string;
  /** Runs the worker's handler on the message; signal aborts when the worker stops and its grace is over. */
  handle(signal: AbortSignal): Promise<void>;
}

/** The message spans shared by Bun and Workers telemetry. */
export interface WorkerTelemetry {
  message(queue: string, message: TracedMessage, handle: () => Promise<void>): Promise<void>;
}

/** The queue a worker claims from, as postgresQueue claims. */
export interface WorkerQueue {
  /** Names the queue in the log. */
  readonly name: string;
  /** How long a claim holds a message; runWorker extends it every third of it while the message's handler runs. */
  readonly leaseSeconds: number;
  claim(n: number, leaseSeconds: number): Promise<readonly WorkerMessage[]>;
  extend(id: string, token: string, leaseSeconds: number): Promise<void>;
  complete(id: string, token: string): Promise<void>;
  /** Records cause on a claimed message and resolves to whether it is dead. */
  fail(id: string, token: string, cause: string): Promise<boolean>;
  /** Records cause on a claimed message and makes it dead at once, for a handler's DeadLetter; without it a DeadLetter fails the message as any error does. */
  bury?(id: string, token: string, cause: string): Promise<void>;
  release(id: string, token: string): Promise<void>;
  /** Deletes up to limit messages done for the queue's retention and resolves to how many; without it the worker prunes nothing. */
  prune?(limit: number): Promise<number>;
  /**
   * Takes one of slots locks named for the queue, which a worker in drain
   * mode holds while it runs (D145): resolves to the function that gives
   * the slot back, or to undefined when every one is taken. Without it the
   * worker takes none, as on a database with no such lock: every worker
   * started then drains.
   */
  slot?(slots: number): Promise<(() => Promise<void>) | undefined>;
  /**
   * Resolves to the seconds until the first ready message that is not due
   * yet falls due, or to undefined when none waits (D145): a worker in
   * drain mode that found the queue idle waits for one due within
   * DRAIN_HORIZON_MS instead of stopping. Without it the worker stops once
   * idle.
   */
  nextDue?(): Promise<number | undefined>;
}

export interface WorkerOptions {
  /** Stops the worker: it claims no more, and lets the running handlers finish within the grace. */
  readonly signal: AbortSignal;
  /** How many messages are handled at a time; one unless set. */
  readonly concurrency?: number;
  /** How long a stopping worker lets its handlers finish; DEFAULT_GRACE_MS unless set. */
  readonly graceMs?: number;
  /** How long to wait after a claim that found too few messages; DEFAULT_IDLE_MS unless set. */
  readonly idleMs?: number;
  /** How often to prune the queue after the prune the worker starts with; DEFAULT_PRUNE_EVERY_MS unless set. */
  readonly pruneEveryMs?: number;
  /** Logs each message's outcome; nothing is logged without one. */
  readonly logger?: Logger;
  /**
   * Runs the worker in drain mode (D145): it takes a slot of the queue, and
   * resolves once no message was ready or held for the drain's idle time
   * and none falls due within DRAIN_HORIZON_MS. It rejects once every
   * claim has failed for the idle time, so the process exits with an error
   * and gives its slot back. Without it the worker polls until the signal
   * aborts.
   */
  readonly drain?: WorkerDrain;
  /** How far ahead a worker in drain mode looks for a message that is not due yet; DRAIN_HORIZON_MS unless set, for a test. */
  readonly drainHorizonMs?: number;
}

/**
 * The concurrency the environment gives a worker in WORKER_CONCURRENCY, or
 * fallback when it sets none. Throws for a value that is not a whole
 * number, one or more.
 */
export function workerConcurrency(fallback: number, env: Readonly<Record<string, string | undefined>> = processEnv()): number {
  const value = env[WORKER_CONCURRENCY_VARIABLE];
  if (value === undefined || value === '') return fallback;
  const n = Number(value);
  if (!/^\d+$/.test(value.trim()) || !Number.isSafeInteger(n) || n < 1) {
    throw new Error(`${WORKER_CONCURRENCY_VARIABLE} is ${JSON.stringify(value)}; it is a whole number, one or more`);
  }
  return n;
}

/**
 * How long a firing of a worker on Workers claims, in seconds: what the
 * environment gives in WORKER_DRAIN_SECONDS, or fallback when it sets none
 * (D92). Throws for a value that is not a whole number, one or more.
 */
export function workerDrainSeconds(fallback: number, env: Readonly<Record<string, string | undefined>> = processEnv()): number {
  const value = env[WORKER_DRAIN_SECONDS_VARIABLE];
  if (value === undefined || value === '') return fallback;
  const n = Number(value);
  if (!/^\d+$/.test(value.trim()) || !Number.isSafeInteger(n) || n < 1) {
    throw new Error(`${WORKER_DRAIN_SECONDS_VARIABLE} is ${JSON.stringify(value)}; it is a whole number of seconds, one or more`);
  }
  return n;
}

/**
 * How often a drainer's fallback Cron Trigger fires, in seconds: what the
 * environment gives in WORKER_TICK_SECONDS, or fallback when it sets none.
 * Throws for a value that is not a whole number, one or more.
 */
export function workerTickSeconds(fallback: number, env: Readonly<Record<string, string | undefined>> = processEnv()): number {
  const value = env[WORKER_TICK_SECONDS_VARIABLE];
  if (value === undefined || value === '') return fallback;
  const n = Number(value);
  if (!/^\d+$/.test(value.trim()) || !Number.isSafeInteger(n) || n < 1) {
    throw new Error(`${WORKER_TICK_SECONDS_VARIABLE} is ${JSON.stringify(value)}; it is a whole number of seconds, one or more`);
  }
  return n;
}

/**
 * How many claim loops each firing of a drainer on Workers runs: what the
 * environment gives in WORKER_INSTANCES, or fallback when it sets none
 * (D92, #670). Throws for a value that is not a whole number, one or more.
 */
export function workerInstances(fallback: number, env: Readonly<Record<string, string | undefined>> = processEnv()): number {
  const value = env[WORKER_INSTANCES_VARIABLE];
  if (value === undefined || value === '') return fallback;
  const n = Number(value);
  if (!/^\d+$/.test(value.trim()) || !Number.isSafeInteger(n) || n < 1) {
    throw new Error(`${WORKER_INSTANCES_VARIABLE} is ${JSON.stringify(value)}; it is a whole number, one or more`);
  }
  return n;
}

function processEnv(): Readonly<Record<string, string | undefined>> {
  return (globalThis as { process?: { env?: Record<string, string | undefined> } }).process?.env ?? {};
}

/** One message whose handler runs. */
interface Handling {
  readonly message: WorkerMessage;
  readonly started: number;
  released: boolean;
  /** Settles once the handler settled and its outcome is recorded. */
  done?: Promise<void>;
}

const silent: Logger = {
  debug() {},
  info() {},
  warn() {},
  error() {},
  child() {
    return silent;
  },
};

/**
 * When the claim loops of one worker in drain mode were last busy, and how
 * many of their handlers run (D145): a claim that found a message, a
 * handler that started and one that settled each make them busy, so the
 * queues of a behavior worker are idle together or not at all.
 */
interface Quiet {
  last: number;
  running: number;
  /** Number of loops currently claiming, checking nextDue, or waiting for an imminent message. */
  active: number;
  /** Monotonic counter bumped on every handled/started/imminent-wait event for race-free zero-idle checks. */
  activity: number;
  /** Earliest future due time (ms from now) observed past the drain horizon since the last activity. */
  nextDueMs?: number;
  readonly waiters: Set<() => void>;
}

function newQuiet(): Quiet {
  return { last: Date.now(), running: 0, active: 0, activity: 0, waiters: new Set() };
}

function markBusy(quiet: Quiet): void {
  quiet.last = Date.now();
  quiet.activity++;
  quiet.nextDueMs = undefined;
}

function notifyQuiet(quiet: Quiet): void {
  for (const fn of [...quiet.waiters]) fn();
}

/** Waits until pred() holds or signal aborts; resolves to whether signal is still live. */
function waitQuiet(signal: AbortSignal, quiet: Quiet, pred: () => boolean): Promise<boolean> {
  if (signal.aborted) return Promise.resolve(false);
  if (pred()) return Promise.resolve(true);
  return new Promise(resolve => {
    const cleanup = (): void => {
      quiet.waiters.delete(onChange);
      signal.removeEventListener('abort', onAbort);
    };
    const onAbort = (): void => {
      cleanup();
      resolve(false);
    };
    const onChange = (): void => {
      if (!pred()) return;
      cleanup();
      resolve(true);
    };
    quiet.waiters.add(onChange);
    signal.addEventListener('abort', onAbort, { once: true });
  });
}

/** Waits up to ms, waking early when wakeEarly() holds or signal aborts; resolves to whether signal is still live. */
function sleepOrQuiet(ms: number, signal: AbortSignal, quiet: Quiet, wakeEarly?: () => boolean): Promise<boolean> {
  if (signal.aborted) return Promise.resolve(false);
  if (wakeEarly?.()) return Promise.resolve(true);
  return new Promise(resolve => {
    const cleanup = (): void => {
      clearTimeout(timer);
      quiet.waiters.delete(onChange);
      signal.removeEventListener('abort', onAbort);
    };
    const onAbort = (): void => {
      cleanup();
      resolve(false);
    };
    const onChange = (): void => {
      if (!wakeEarly?.()) return;
      cleanup();
      resolve(true);
    };
    const timer = setTimeout(() => {
      cleanup();
      resolve(true);
    }, ms);
    if (wakeEarly) quiet.waiters.add(onChange);
    signal.addEventListener('abort', onAbort, { once: true });
  });
}

/**
 * Claims and handles queue's messages until options.signal aborts, then
 * stops as the module says: it claims no more, lets the running handlers
 * finish within the grace, and releases the messages of those that do not.
 * It resolves once it stopped, to what it did (WorkerRun), and rejects only
 * for a queue it cannot run.
 */
export function runWorker(queue: WorkerQueue, options: WorkerOptions): Promise<WorkerRun> {
  return runQueue(queue, options, newQuiet());
}

/**
 * Runs the queues of one worker together, as Go's worker.RunAll does: a
 * behavior worker's (D103), one claim loop per behavior queue of its
 * table, each with runWorker's loop and the same options. It resolves once
 * every one stopped, to what each did, in the order given. In drain mode
 * (D145) the queues are one worker's: it takes one slot for them all, of
 * the first queue that has slot, and resolves at once, running none, when
 * every one is taken; and the queues stop together, once none of them was
 * busy for the drain's idle time. A queue that rejects stops the others at
 * once, and runWorkers rejects with its error once they stopped.
 */
export async function runWorkers(queues: readonly WorkerQueue[], options: WorkerOptions): Promise<WorkerRun[]> {
  if (queues.length === 0) throw new Error('worker: no queue to run');
  const stop = new AbortController();
  if (options.signal.aborted) stop.abort();
  else options.signal.addEventListener('abort', () => stop.abort(), { once: true });
  let releaseSlot: (() => Promise<void>) | undefined;
  const drain = options.drain;
  const first = queues.find(queue => queue.slot !== undefined);
  if (drain !== undefined && first?.slot !== undefined) {
    const slots = Math.max(1, Math.floor(drain.slots ?? 1));
    releaseSlot = await first.slot(slots);
    if (releaseSlot === undefined) {
      (options.logger ?? silent).child({ queue: first.name }).info('every slot of the queue is taken: the workers that hold them drain it', { slots });
      return queues.map(() => ({ handled: 0, failed: 0, released: 0, backlog: false }));
    }
  }
  const quiet = newQuiet();
  try {
    const runs = await Promise.allSettled(
      queues.map(async queue => {
        const { slot: _slot, ...claims } = queue;
        try {
          return await runQueue(claims, { ...options, signal: stop.signal }, quiet);
        } catch (error) {
          stop.abort();
          throw error;
        }
      })
    );
    const failed = runs.find((run): run is PromiseRejectedResult => run.status === 'rejected');
    if (failed !== undefined) throw failed.reason;
    return runs.map(run => (run as PromiseFulfilledResult<WorkerRun>).value);
  } finally {
    await releaseSlot?.().catch(() => undefined);
  }
}

/** runWorker over queue, its idle clock quiet, which a worker's other queues share. */
async function runQueue(queue: WorkerQueue, options: WorkerOptions, quiet: Quiet): Promise<WorkerRun> {
  if (!(queue.leaseSeconds > 0)) throw new Error(`worker: queue ${queue.name} has a lease of ${queue.leaseSeconds}s; it is positive`);
  const concurrency = Math.max(1, Math.floor(options.concurrency ?? 1));
  const graceMs = options.graceMs !== undefined && options.graceMs > 0 ? options.graceMs : DEFAULT_GRACE_MS;
  const idleMs = options.idleMs !== undefined && options.idleMs > 0 ? options.idleMs : DEFAULT_IDLE_MS;
  const pruneEveryMs = options.pruneEveryMs !== undefined && options.pruneEveryMs > 0 ? options.pruneEveryMs : DEFAULT_PRUNE_EVERY_MS;
  const logger = (options.logger ?? silent).child({ queue: queue.name });
  // The worker stops when its signal aborts, or once it has drained.
  const stopper = new AbortController();
  if (options.signal.aborted) stopper.abort();
  else options.signal.addEventListener('abort', () => stopper.abort(), { once: true });
  const { signal } = stopper;
  // The handlers' signal outlives the worker's by the grace.
  const handlers = new AbortController();
  const running = new Map<string, Handling>();
  let wake: (() => void) | undefined;
  const freed = (): void => {
    wake?.();
    wake = undefined;
  };
  // What the worker did, which it resolves to: how many handlers resolved
  // and how many failed, and whether its last claim filled every free slot,
  // which says the queue held more than it took.
  let handled = 0;
  let failedCount = 0;
  let lastClaimFull = false;
  let drained = false;

  // A worker in drain mode takes a slot of its queue first, and stops at
  // once when every one is taken.
  const drain = options.drain;
  const drainIdleMs = drain?.idleMs !== undefined && drain.idleMs >= 0 ? drain.idleMs : DEFAULT_DRAIN_IDLE_MS;
  // When drainIdleMs is 0 (a quiet-exit cron firing), still tolerate transient
  // claim errors (such as a cold-starting database) for WAKE_IDLE_MS before failing.
  const failIdleMs = drainIdleMs > 0 ? drainIdleMs : WAKE_IDLE_MS;
  let releaseSlot: (() => Promise<void>) | undefined;
  if (drain !== undefined && queue.slot !== undefined) {
    const slots = Math.max(1, Math.floor(drain.slots ?? 1));
    releaseSlot = await queue.slot(slots);
    if (releaseSlot === undefined) {
      logger.info('every slot of the queue is taken: the workers that hold them drain it', { slots });
      return { handled: 0, failed: 0, released: 0, backlog: false };
    }
  }
  // When the worker was last busy, quiet.last: a claim that found a
  // message, a handler that started and one that settled each make it so.
  const start = (message: WorkerMessage): void => {
    const h: Handling = { message, started: Date.now(), released: false };
    running.set(message.id, h);
    markBusy(quiet);
    quiet.running++;
    h.done = (async () => {
      let extending: Promise<void> = Promise.resolve();
      const timer = setInterval(
        () => {
          extending = extending.then(() =>
            withTimeout(queue.extend(message.id, message.token, queue.leaseSeconds)).catch((error: unknown) => {
              logger.warn('extend the claim failed', { message: message.id, attempt: message.attempt, error });
            })
          );
        },
        (queue.leaseSeconds * 1000) / 3
      );
      let error: unknown;
      let failed = false;
      try {
        if (message.tenantId !== undefined && message.tenantId !== '') {
          await withTenant(restoreWorkerTenantContext(message.tenantId), () => message.handle(handlers.signal));
        } else {
          await message.handle(handlers.signal);
        }
      } catch (err) {
        failed = true;
        error = err;
      }
      clearInterval(timer);
      await extending;
      await finish(h, failed, error);
      markBusy(quiet);
      quiet.running--;
      notifyQuiet(quiet);
      freed();
    })();
  };

  const finish = async (h: Handling, failed: boolean, error: unknown): Promise<void> => {
    running.delete(h.message.id);
    const { message } = h;
    const fields = { message: message.id, attempt: message.attempt, took: (Date.now() - h.started) / 1000 };
    if (h.released) {
      logger.warn('message handler returned after its message was released', failed ? { ...fields, error } : fields);
      return;
    }
    if (!failed) {
      handled++;
      try {
        await withTimeout(queue.complete(message.id, message.token));
        workerMetricsRecorder?.recordOutcome(queue.name, 'completed');
        logger.info('message handled', fields);
      } catch (completeError) {
        workerMetricsRecorder?.recordOutcome(queue.name, 'error');
        logger.error('message handled, but completing it failed', { ...fields, error: completeError });
      }
      return;
    }
    failedCount++;
    const cause = causeOf(error).slice(0, MAX_CAUSE);
    try {
      // A failure trying again cannot mend makes the message dead at once.
      const buried = isDeadLetter(error) && queue.bury !== undefined;
      const dead = buried ? (await withTimeout(queue.bury!(message.id, message.token, cause)), true) : await withTimeout(queue.fail(message.id, message.token, cause));
      workerMetricsRecorder?.recordOutcome(queue.name, dead ? 'dead' : 'retried');
      if (buried) logger.error('message failed for good and is dead', { ...fields, error: cause });
      else if (dead) logger.error('message failed and is dead: its retries are spent', { ...fields, error: cause });
      else logger.warn('message failed and will be retried', { ...fields, error: cause });
    } catch (recordError) {
      workerMetricsRecorder?.recordOutcome(queue.name, 'error');
      logger.error('message failed, and recording the failure failed', { ...fields, error: cause, recordError });
    }
  };

  // Deletes the done messages past the retention, a batch at a time until a
  // batch is short, and logs how many. A failed batch ends the prune, which
  // the next tries again. A stopping worker waits for no batch: one that
  // runs settles unheard.
  const stopped = new Promise<'stopped'>(resolve => {
    if (signal.aborted) resolve('stopped');
    else signal.addEventListener('abort', () => resolve('stopped'), { once: true });
  });
  const prune = async (deleteBatch: (limit: number) => Promise<number>): Promise<void> => {
    let pruned = 0;
    try {
      while (!signal.aborted) {
        const batch = withTimeout(deleteBatch(PRUNE_BATCH));
        batch.catch(() => {});
        const n = await Promise.race([batch, stopped]);
        if (n === 'stopped') break;
        pruned += n;
        if (n < PRUNE_BATCH) break;
      }
    } catch (error) {
      if (!signal.aborted) logger.warn('pruning the done messages failed', { pruned, error });
    }
    if (pruned > 0) logger.info('done messages pruned', { pruned });
  };
  // Prunes at once, then every pruneEveryMs, until the signal aborts.
  const pruning = (async () => {
    const deleteBatch = queue.prune?.bind(queue);
    if (deleteBatch === undefined) return;
    do {
      await prune(deleteBatch);
    } while (await sleep(pruneEveryMs, signal));
  })();

  // Claims for the free slots until the signal aborts.
  let wait = idleMs;
  // When the claims began to fail, in drain mode: a worker whose every
  // claim fails for its idle time stops with an error, so a job's task
  // does not hold its slot until its time limit.
  let failingSince: number | undefined;
  let failure: { readonly error: unknown } | undefined;
  const horizonMs = options.drainHorizonMs !== undefined && options.drainHorizonMs >= 0 ? options.drainHorizonMs : DRAIN_HORIZON_MS;
  // How long until a message that is not due yet falls due, within the
  // horizon, or undefined: the worker then stops.
  const untilNextDue = async (): Promise<number | undefined> => {
    if (queue.nextDue === undefined) return undefined;
    let seconds: number | undefined;
    try {
      seconds = await withTimeout(queue.nextDue());
    } catch (error) {
      logger.warn('reading when the next message is due failed: the tick runs it', { error });
      return undefined;
    }
    if (seconds === undefined) return undefined;
    const ms = Math.max(0, seconds * 1000);
    if (ms > horizonMs) {
      if (quiet.nextDueMs === undefined || ms < quiet.nextDueMs) quiet.nextDueMs = ms;
      logger.info("the next message is due past the drain's horizon: a wake or the tick runs it", { dueIn: seconds, horizon: horizonMs / 1000 });
      return undefined;
    }
    return ms;
  };
  while (!signal.aborted) {
    const free = concurrency - running.size;
    if (free <= 0) {
      // Waits for a handler to settle, or for the signal.
      await new Promise<void>(resolve => {
        const abort = (): void => resolve();
        wake = () => {
          signal.removeEventListener('abort', abort);
          resolve();
        };
        signal.addEventListener('abort', abort, { once: true });
      });
      continue;
    }
    const activityBefore = quiet.activity;
    quiet.active++;
    let messages: readonly WorkerMessage[];
    try {
      messages = await queue.claim(free, queue.leaseSeconds);
    } catch (error) {
      quiet.active--;
      notifyQuiet(quiet);
      if (signal.aborted) break;
      workerMetricsRecorder?.recordClaim(queue.name, 1, 'error');
      failingSince ??= Date.now();
      if (drain !== undefined && Date.now() - failingSince >= failIdleMs) {
        logger.error('every claim failed for the idle time: the worker stops with an error and gives its slot back', { idle: failIdleMs / 1000, error });
        failure = { error };
        stopper.abort();
        break;
      }
      logger.error('claim failed', { retryIn: wait / 1000, error });
      if (!(await sleep(wait, signal))) break;
      wait = Math.min(wait * 2, MAX_BACKOFF_MS);
      continue;
    }
    if (messages.length > 0) workerMetricsRecorder?.recordClaim(queue.name, messages.length, 'ok');
    wait = idleMs;
    failingSince = undefined;
    lastClaimFull = messages.length > 0 && messages.length >= free;
    for (const message of messages) start(message);
    const quietEnough =
      drain !== undefined &&
      messages.length === 0 &&
      running.size === 0 &&
      quiet.running === 0 &&
      (drainIdleMs === 0 ? activityBefore === quiet.activity : Date.now() - quiet.last >= drainIdleMs);
    if (quietEnough) {
      // A message that falls due within the horizon, a delayed one or a
      // retry, is waited for: the claim after the wait takes it. Keep
      // quiet.active held across untilNextDue and any imminent wait so
      // sibling queues of a behavior worker do not exit prematurely.
      let dueInMs: number | undefined;
      try {
        dueInMs = await untilNextDue();
        if (dueInMs !== undefined) {
          markBusy(quiet);
          notifyQuiet(quiet);
          logger.info('idle, and waiting for a message due soon', { dueIn: dueInMs / 1000 });
          if (!(await sleep(Math.max(dueInMs, idleMs), signal))) break;
          continue;
        }
      } finally {
        quiet.active--;
        notifyQuiet(quiet);
      }
      if (quiet.active > 0 && !(await waitQuiet(signal, quiet, () => quiet.active === 0))) break;
      if (quiet.running === 0 && (drainIdleMs === 0 ? activityBefore === quiet.activity : Date.now() - quiet.last >= drainIdleMs)) {
        logger.info('drained: no message was ready or held', { idle: drainIdleMs / 1000 });
        drained = true;
        stopper.abort();
        break;
      }
      if (drainIdleMs === 0 && quiet.running === 0) continue;
    } else {
      quiet.active--;
      notifyQuiet(quiet);
      if (drain !== undefined && drainIdleMs === 0 && messages.length === 0 && running.size === 0 && quiet.running === 0 && activityBefore !== quiet.activity) {
        continue;
      }
    }
    if (messages.length < free) {
      const wakeEarly = drain !== undefined && drainIdleMs === 0 ? () => quiet.running === 0 && quiet.active === 0 : undefined;
      if (!(await sleepOrQuiet(idleMs, signal, quiet, wakeEarly))) break;
    }
  }

  // Stops: waits up to the grace for the running handlers, then aborts the
  // rest and releases their messages. The prune stops with the signal.
  if (running.size > 0) logger.info('stopping: letting the running handlers finish', { running: running.size, grace: graceMs / 1000 });
  const all = Promise.all([...running.values()].map(h => h.done));
  let timer: ReturnType<typeof setTimeout> | undefined;
  const over = new Promise<boolean>(resolve => {
    timer = setTimeout(() => resolve(true), graceMs);
  });
  const late = await Promise.race([all.then(() => false), over]);
  clearTimeout(timer);
  if (!late) {
    await pruning;
    await releaseSlot?.().catch(() => undefined);
    logger.info('worker stopped');
    if (failure !== undefined) throw claimsFailed(queue.name, failIdleMs, failure.error);
    return { handled, failed: failedCount, released: 0, backlog: !drained && lastClaimFull };
  }
  const unfinished = [...running.values()];
  for (const h of unfinished) h.released = true;
  handlers.abort(new Error('the worker stopped, and its grace is over'));
  let released = 0;
  for (const { message } of unfinished) {
    try {
      await withTimeout(queue.release(message.id, message.token));
      workerMetricsRecorder?.recordOutcome(queue.name, 'released');
      released++;
    } catch (error) {
      workerMetricsRecorder?.recordOutcome(queue.name, 'error');
      logger.error('release failed: the message is due again when its claim expires', { message: message.id, error });
    }
  }
  await pruning;
  await releaseSlot?.().catch(() => undefined);
  logger.info('worker stopped: the grace is over, and the unfinished messages are released', { released, unfinished: unfinished.length });
  if (failure !== undefined) throw claimsFailed(queue.name, failIdleMs, failure.error);
  return { handled, failed: failedCount, released, backlog: true };
}

/**
 * What a worker did before it stopped (D151): how many messages its
 * handlers handled and how many failed, how many it released at the end of
 * its grace, and whether it left a backlog: it stopped at its signal, not
 * drained, while its last claim filled every free slot, or with handlers
 * it released.
 */
export interface WorkerRun {
  readonly handled: number;
  readonly failed: number;
  readonly released: number;
  readonly backlog: boolean;
}

/**
 * How a firing of a worker on Cloudflare Workers runs its queues (D92,
 * D151): for a window that ends before the CPU limit of the invocation,
 * each with concurrency messages at a time, the batch a claim takes, as
 * runWorker runs them.
 */
export interface FiringOptions {
  /** How long the firing claims, after which it stops as at SIGTERM. */
  readonly windowMs: number;
  readonly concurrency: number;
  readonly graceMs: number;
  readonly logger?: Logger;
  /**
   * Set for a wake's run (D151) or a quiet-exit cron firing (when tick > 1m):
   * the worker's queues drain together, stopping once none held or found a
   * message for idleMs and none falls due within horizonMs, so the run ends
   * once the work is done. Unset, each queue claims for the whole window, as
   * a 1-minute Cron Trigger firing does.
   */
  readonly wake?: { readonly idleMs: number; readonly horizonMs: number };
}

/** What a firing did: each queue's WorkerRun, by queue, in the order given. */
export interface Firing {
  readonly queues: readonly { readonly name: string; readonly run: WorkerRun }[];
  /** The queues it left a backlog on, which the next firing takes. */
  readonly backlog: readonly string[];
  /**
   * When the firing drained with no backlog and observed a message due past
   * its wait horizon (a retry, delayed message, or behavior deadline), the
   * earliest delay in milliseconds from when it was observed.
   */
  readonly nextDueMs?: number;
}

/** How long a wake's run waits with no message before it stops, and how far ahead it waits for one. */
export const WAKE_IDLE_MS = 2_000;
export const WAKE_HORIZON_MS = 10_000;

/**
 * Runs one firing of a worker on Workers over its queues (D92, D151): every
 * queue at once, each claiming batches of up to concurrency messages, until
 * the window ends or, for a wake's run (or a quiet-exit cron firing), until
 * all queues drain together. A queue's slot lock is not taken: a firing's
 * connections go through Hyperdrive, whose pooled sessions hold no advisory
 * lock, and two firings that overlap share the queue through its claims,
 * which skip what the other holds. It logs, for each queue it left a backlog
 * on, a warning that names the queue and how many messages the firing
 * handled, so a queue that outgrows one firing shows in the Worker's logs,
 * and resolves to what it did.
 */
export async function runFiring(queues: readonly WorkerQueue[], options: FiringOptions): Promise<Firing> {
  const stop = new AbortController();
  const timer = setTimeout(() => stop.abort(), options.windowMs);
  const logger = options.logger ?? silent;
  const quiet = newQuiet();
  try {
    const runs = await Promise.all(
      queues.map(async queue => {
        const { slot: _slot, ...claims } = queue;
        const run = await runQueue(
          claims,
          {
            signal: stop.signal,
            concurrency: options.concurrency,
            graceMs: options.graceMs,
            ...(options.logger ? { logger: options.logger } : {}),
            ...(options.wake ? { drain: { idleMs: options.wake.idleMs }, drainHorizonMs: options.wake.horizonMs } : {}),
          },
          quiet
        );
        return { name: queue.name, run };
      })
    );
    const backlog = runs.filter(r => r.run.backlog).map(r => r.name);
    for (const { name, run } of runs) {
      if (run.backlog) {
        logger.warn('backlog left for the next firing: the queue held more than one firing handles', { queue: name, handled: run.handled, failed: run.failed, released: run.released, window: options.windowMs / 1000 });
      }
    }
    return {
      queues: runs,
      backlog,
      ...(backlog.length === 0 && quiet.nextDueMs !== undefined ? { nextDueMs: quiet.nextDueMs } : {}),
    };
  } finally {
    clearTimeout(timer);
    stop.abort();
  }
}

/** The error a worker in drain mode stops with once every claim failed for its idle time. */
function claimsFailed(queue: string, idleMs: number, cause: unknown): Error {
  return new Error(`worker: every claim of queue ${queue} failed for ${idleMs / 1000}s, so the worker in drain mode stops: ${causeOf(cause)}`, { cause });
}

/** What a failed handler's message records: its error's message, or what it threw. */
function causeOf(error: unknown): string {
  if (error instanceof Error) return error.message || error.name;
  if (typeof error === 'string') return error;
  try {
    return JSON.stringify(error) ?? String(error);
  } catch {
    return String(error);
  }
}

/** Waits ms, or until signal aborts, and resolves to whether it is still live. */
function sleep(ms: number, signal: AbortSignal): Promise<boolean> {
  return new Promise(resolve => {
    if (signal.aborted) {
      resolve(false);
      return;
    }
    const abort = (): void => {
      clearTimeout(timer);
      resolve(false);
    };
    const timer = setTimeout(() => {
      signal.removeEventListener('abort', abort);
      resolve(true);
    }, ms);
    signal.addEventListener('abort', abort, { once: true });
  });
}

/** Rejects when work takes longer than OP_TIMEOUT_MS. */
function withTimeout<T>(work: Promise<T>): Promise<T> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  const timeout = new Promise<never>((_, reject) => {
    timer = setTimeout(() => reject(new Error(`no answer within ${OP_TIMEOUT_MS} ms`)), OP_TIMEOUT_MS);
  });
  return Promise.race([work, timeout]).finally(() => clearTimeout(timer));
}
