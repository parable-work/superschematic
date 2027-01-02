// A synchronous store must answer immediately. An asynchronous store may
// do either, while the asynchronous host always returns a promise.
export type Timing = 'sync' | 'async';
export type Result<T, Mode extends Timing> = Mode extends 'async' ? Promise<T> : T;

// The host and SQL backends share the same control flow for immediate
// and asynchronous stores. An operation yields an effect and resumes with
// its result. The driver throws a failed effect back at the yield so the
// operation's own catch and finally blocks perform cleanup.
export type Steps<T, Effect = unknown> = Generator<Effect, T, unknown>;

/** Suspend for a store call whose value may already be available. */
export function* step<T>(result: T | Promise<T>): Steps<T> {
  return (yield result) as T;
}

export async function drive<T, Effect = unknown>(
  steps: Steps<T, Effect>,
  execute: (effect: Effect) => unknown = value => value,
): Promise<T> {
  let next = steps.next();
  while (!next.done) {
    let value: unknown;
    try {
      value = await execute(next.value);
    } catch (error) {
      next = steps.throw(error);
      continue;
    }
    next = steps.next(value);
  }
  return next.value;
}

export function driveSync<T, Effect = unknown>(
  steps: Steps<T, Effect>,
  execute: (effect: Effect) => unknown = value => value,
): T {
  let next = steps.next();
  while (!next.done) {
    let value: unknown;
    try {
      value = execute(next.value);
      if (typeof (value as { then?: unknown } | null)?.then === 'function') {
        throw new TypeError('rules-handler: a synchronous operation received a promise');
      }
    } catch (error) {
      next = steps.throw(error);
      continue;
    }
    next = steps.next(value);
  }
  return next.value;
}
