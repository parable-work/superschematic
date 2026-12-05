import { AsyncLocalStorage } from 'node:async_hooks';

/**
 * Per-request Hyperdrive scope stored in AsyncLocalStorage so both `./hyperdrive`
 * (which imports `pg`) and Workers/D1-safe modules such as `agents.ts` can
 * extend the active scope's lifetime across streaming responses without pulling
 * `pg` into non-Postgres bundles.
 */
export interface HyperdriveScope {
  readonly pools: Map<object, unknown>;
  readonly deferred: Promise<unknown>[];
}

/** The pools and deferred work of the active `withHyperdrive` scope. */
export const hyperdriveScopes = new AsyncLocalStorage<HyperdriveScope>();

/**
 * Registers background or streaming work started inside an active `withHyperdrive`
 * scope (for example, an SSE ReadableStream or a detached turn handed to Cloudflare
 * `ctx.waitUntil`) so the scope keeps its Hyperdrive pools open until the promise
 * settles before ending them (#793). Safe no-op outside a `withHyperdrive` scope.
 */
export function keepHyperdriveAlive(promise: Promise<unknown>): void {
  const scope = hyperdriveScopes.getStore();
  if (!scope) return;
  scope.deferred.push(Promise.resolve(promise).catch(() => undefined));
}

/** Returns the active `withHyperdrive` scope, if any. */
export function currentHyperdriveScope(): HyperdriveScope | undefined {
  return hyperdriveScopes.getStore();
}

/** Runs `fn` inside a previously captured `withHyperdrive` scope, or directly when undefined. */
export function runInHyperdriveScope<T>(scope: HyperdriveScope | undefined, fn: () => T): T {
  return scope ? hyperdriveScopes.run(scope, fn) : fn();
}
