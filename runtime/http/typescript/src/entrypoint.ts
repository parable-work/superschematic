/** Process lifetime for generated servers, apps, jobs, workers and derivers. */
import type { Logger } from './logger.js';
import type { MultiplexUpgradeServer, multiplexWebSockets } from './multiplex.js';
import { queueWakesSettled } from './queue-wake.js';

type Cleanup = () => void | Promise<void>;

/** Register each resource as it opens so partial startup also releases it. */
export class ProcessResources {
  readonly #streams: Cleanup[] = [];
  readonly #closers: Cleanup[] = [];

  /** Reconnect open streams before waiting for their requests to finish. */
  onDrain(stop: Cleanup): void {
    this.#streams.push(stop);
  }

  /** Release dependents before their stores, with telemetry registered first and flushed last. */
  defer(close: Cleanup): void {
    this.#closers.push(close);
  }

  async drain(): Promise<void> {
    await Promise.allSettled(this.#streams.splice(0).map(async stop => stop()));
  }

  async close(logger: Logger): Promise<void> {
    await this.drain();
    for (const close of this.#closers.splice(0).reverse()) {
      try {
        await close();
      } catch (error) {
        logger.warn('closing a process resource failed', { error });
      }
    }
  }
}

export interface ProcessContext {
  readonly signal: AbortSignal;
  readonly resources: ProcessResources;
}

interface Command {
  readonly kind: string;
  readonly logger: Logger;
  run(context: ProcessContext): Promise<void>;
}

/** Run one command, give it the first signal to drain and exit immediately on the second. */
export async function runProcess({ kind, logger, run }: Command): Promise<never> {
  const stop = new AbortController();
  const resources = new ProcessResources();
  const onSignal = (signal: 'SIGINT' | 'SIGTERM'): void => {
    if (stop.signal.aborted) process.exit(signal === 'SIGINT' ? 130 : 143);
    if (kind === 'server') logger.info('shutting down', { signal });
    stop.abort(new Error(`${signal} stopped the ${kind}`));
  };
  process.on('SIGTERM', () => onSignal('SIGTERM'));
  process.on('SIGINT', () => onSignal('SIGINT'));
  const started = Date.now();
  let code = 0;
  try {
    await run({ signal: stop.signal, resources });
    if (kind === 'job') logger.info('job done', { took: (Date.now() - started) / 1000 });
  } catch (error) {
    code = 1;
    if (kind === 'job') logger.error('job failed', { took: (Date.now() - started) / 1000, error });
    else logger.error(kind === 'server' ? 'server stopped' : `${kind} failed`, { error });
  } finally {
    // A server, app or deriver can enqueue work just as a job or worker can.
    await queueWakesSettled();
    await resources.close(logger);
  }
  if ((kind === 'server' || kind === 'app') && code === 0) logger.info('stopped');
  process.exit(code);
}

export function listenPort(): number {
  const value = process.env.PORT;
  if (value === undefined || value === '') return 8080;
  const port = Number(value);
  if (!Number.isInteger(port) || port < 0 || port > 65535) {
    throw new Error(`PORT is ${JSON.stringify(value)}, which is no port`);
  }
  return port;
}

/** The same idle timeout is advertised in the server's Keep-Alive response. */
export const IDLE_TIMEOUT_SECONDS = 10;

export interface BunServer extends MultiplexUpgradeServer {
  readonly port: number;
  readonly pendingRequests: number;
  stop(closeActiveConnections?: boolean): Promise<void>;
}

interface BunOptions {
  port: number;
  fetch(request: Request, server: BunServer): Response | undefined | Promise<Response | undefined>;
  websocket?: ReturnType<typeof multiplexWebSockets>['websocket'];
}

interface BunRuntime {
  serve(options: BunOptions & { development: boolean; idleTimeout: number }): BunServer;
}

/** Listen until the process is signalled. Skip binding if shutdown started during setup. */
export async function serveBun(
  { signal, resources }: ProcessContext,
  logger: Logger,
  options: BunOptions
): Promise<void> {
  if (signal.aborted) return;
  const bun = (globalThis as unknown as { Bun: BunRuntime }).Bun;
  let server: BunServer;
  try {
    server = bun.serve({ ...options, development: false, idleTimeout: IDLE_TIMEOUT_SECONDS });
  } catch (error) {
    throw new Error(`listen on :${options.port}: ${error instanceof Error ? error.message : String(error)}`, { cause: error });
  }
  logger.info('listening', { addr: `:${server.port}` });
  if (!signal.aborted) await new Promise<void>(resolve => signal.addEventListener('abort', () => resolve(), { once: true }));
  await resources.drain();
  await drainBun(server);
}

/**
 * Wait for requests before closing idle keep-alive connections. Bun's first
 * stop promise can wait for idle connections through the entire grace period.
 */
export async function drainBun(server: BunServer, graceMs = 10_000): Promise<void> {
  const stopped = server.stop();
  const deadline = Date.now() + graceMs;
  while (server.pendingRequests > 0 && Date.now() < deadline) {
    await new Promise(resolve => setTimeout(resolve, 20));
  }
  const pending = server.pendingRequests;
  await server.stop(true);
  await stopped;
  if (pending > 0) throw new Error(`${pending} request(s) were still in flight ${graceMs} ms after the signal`);
}
