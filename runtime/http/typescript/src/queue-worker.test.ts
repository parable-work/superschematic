import { describe, expect, test } from 'bun:test';
import type { Queue, QueueClaim } from './queue-core';
import { workerQueueOf } from './queue-orm';
import { currentTenant } from './tenancy';

const raw = { id: 'item', token: 'lease', attempt: 2, message: 'payload', traceparent: 'trace' };

function queueOf(claim: QueueClaim<string>) {
  const calls: string[] = [];
  const queue: Queue<string> = {
    name: 'work',
    leaseSeconds: 20,
    async claim(n, seconds) {
      calls.push(`claim ${n} ${seconds}`);
      return [claim];
    },
    async complete(id, token) { calls.push(`complete ${id} ${token}`); },
    async extend(id, token, seconds) { calls.push(`extend ${id} ${token} ${seconds}`); },
    async release(id, token) { calls.push(`release ${id} ${token}`); },
    async fail(id, token, cause) {
      calls.push(`fail ${id} ${token} ${cause}`);
      return true;
    },
    async bury(id, token, cause) { calls.push(`bury ${id} ${token} ${cause}`); },
    async prune(limit) {
      calls.push(`prune ${limit}`);
      return 2;
    },
    async slot(slots) {
      calls.push(`slot ${slots}`);
      return async () => { calls.push('unlock'); };
    },
    async nextDue() { return 30; },
  };
  return { queue, calls };
}

describe('workerQueueOf claim options', () => {
  test('a plain worker restores its tenant before tracing and forwards the claim and abort signal', async () => {
    const claim = { ...raw, tenantId: 'team' };
    const { queue, calls } = queueOf(claim);
    const controller = new AbortController();
    const worker = workerQueueOf(queue, {
      tenant: 'required',
      telemetry: {
        async message(name, message, run) {
          expect(name).toBe('work');
          expect(message).toBe(claim);
          expect(currentTenant()?.tenantId).toBe('team');
          calls.push('trace');
          await run();
        },
      },
      async handle(actual, signal, tenant) {
        expect(actual).toBe(claim);
        expect(currentTenant()).toBe(tenant);
        expect(signal).toBe(controller.signal);
        controller.abort();
        expect(signal.aborted).toBe(true);
        calls.push('handle');
      },
    });
    const [message] = await worker.claim(1, 21);
    expect(message).toMatchObject({ id: 'item', token: 'lease', attempt: 2, traceparent: 'trace', tenantId: 'team' });
    await message.handle(controller.signal);
    expect(currentTenant()).toBeUndefined();
    expect(worker.bury).toBeUndefined();
    await worker.extend(message.id, message.token, 30);
    await worker.complete(message.id, message.token);
    expect(calls).toEqual(['claim 1 21', 'trace', 'handle', 'extend item lease 30', 'complete item lease']);
  });

  test('missing and empty tenants fail a scoped plain handler but allow behavior system messages', async () => {
    for (const claim of [raw, { ...raw, tenantId: '' }]) {
      const { queue, calls } = queueOf(claim);
      const handle = async () => { calls.push('handle'); };
      const strict = workerQueueOf(queue, { tenant: 'required', handle });
      const [required] = await strict.claim(1, 2);
      await expect(required.handle(new AbortController().signal)).rejects.toThrow('tenantId must not be empty');
      const behavior = workerQueueOf(queue, { tenant: 'optional', completeInHandler: true, handle });
      const [optional] = await behavior.claim(1, 2);
      await optional.handle(new AbortController().signal);
      await behavior.complete(optional.id, optional.token);
      expect(calls).toEqual(['claim 1 2', 'claim 1 2', 'handle']);
    }
  });

  test('behavior handlers scope tenant claims and preserve transaction errors', async () => {
    const { queue } = queueOf({ ...raw, tenantId: 'tenant' });
    const worker = workerQueueOf(queue, {
      tenant: 'optional',
      async handle(_, _signal, tenant) {
        expect(tenant?.tenantId).toBe('tenant');
        expect(currentTenant()).toBe(tenant);
        throw new Error('transaction rolled back');
      },
    });
    const [message] = await worker.claim(1, 2);
    await expect(message.handle(new AbortController().signal)).rejects.toThrow('transaction rolled back');
    expect(currentTenant()).toBeUndefined();
  });

  test('queue capabilities, opt-in burial and extra retention are preserved', async () => {
    const { queue, calls } = queueOf(raw);
    const worker = workerQueueOf(queue, {
      handle: async () => {},
      bury: true,
      async prune(limit) {
        calls.push(`extra ${limit}`);
        return 1;
      },
    });
    const unlock = await worker.slot!(4);
    expect(await worker.nextDue!()).toBe(30);
    expect(await worker.prune!(7)).toBe(3);
    expect(await worker.fail('i', 't', 'bad')).toBeTrue();
    await worker.bury!('i', 't', 'fatal');
    await worker.release('i', 't');
    await unlock!();
    expect(calls).toEqual(['slot 4', 'prune 7', 'extra 7', 'fail i t bad', 'bury i t fatal', 'release i t', 'unlock']);
  });
});
