import { describe, expect, test } from 'bun:test';
import { drainBun, ProcessResources, serveBun, type BunServer } from './entrypoint.js';
import { createLogger } from './logger.js';

const logger = createLogger({}, { write() {} });

describe('process cleanup', () => {
  test('streams drain once, bridges detach before stores close and telemetry flushes last', async () => {
    const calls: string[] = [];
    const resources = new ProcessResources();
    resources.defer(() => { calls.push('telemetry'); });
    resources.defer(() => { calls.push('store'); });
    resources.onDrain(() => { calls.push('stream'); });
    resources.defer(() => { calls.push('detach'); throw new Error('lost connection'); });
    await resources.drain();
    await resources.close(logger);
    expect(calls).toEqual(['stream', 'detach', 'store', 'telemetry']);
  });

  test('a server that fails during setup waits for wakes and flushes its partially opened resources', () => {
    const child = Bun.spawnSync([process.execPath, '-e', `
      import { runProcess } from './entrypoint.ts';
      import { setProcessQueueWaker } from './queue-wake.ts';
      import { createLogger } from './logger.ts';
      setProcessQueueWaker({ async settled() { await Bun.sleep(10); console.log('wake'); } });
      await runProcess({
        kind: 'server', logger: createLogger({}, {write() {}}),
        async run({resources}) {
          resources.defer(async () => { await Bun.sleep(10); console.log('flush'); });
          resources.defer(() => console.log('connection'));
          resources.onDrain(() => console.log('listener'));
          throw new Error('failed to bind');
        }
      });
    `], { cwd: import.meta.dir, stdout: 'pipe', stderr: 'pipe' });
    expect(child.exitCode).toBe(1);
    expect(child.stdout.toString().trim().split('\n')).toEqual(['wake', 'listener', 'connection', 'flush']);
  });

  test('a startup signal prevents binding a new server', async () => {
    const resources = new ProcessResources();
    const signal = AbortSignal.abort();
    await serveBun({ resources, signal }, logger, {
      port: -1,
      fetch: () => new Response('ok'),
    });
  });
});

describe('Bun keep-alive drain', () => {
  function fake(pending: number) {
    const calls: boolean[] = [];
    let release!: () => void;
    const idle = new Promise<void>(resolve => { release = resolve; });
    const server: BunServer = {
      port: 0,
      pendingRequests: pending,
      upgrade: () => false,
      stop(force = false) {
        calls.push(force);
        if (force) release();
        return idle;
      },
    };
    return { calls, server };
  }

  test('idle connections are closed without waiting for their timeout', async () => {
    const { calls, server } = fake(0);
    await drainBun(server);
    expect(calls).toEqual([false, true]);
  });

  test('pending requests beyond grace fail the process after closing connections', async () => {
    const { calls, server } = fake(2);
    await expect(drainBun(server, 0)).rejects.toThrow('2 request(s) were still in flight');
    expect(calls).toEqual([false, true]);
  });
});
