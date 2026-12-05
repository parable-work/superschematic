import { describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import {
  CONFORMANCE_ENV_VAR,
  MemoryConformanceSink,
  armSeam,
  conformanceSinkFromEnv,
  hashConformanceLabel,
  recordConformanceError,
  setConformanceActor,
  setConformanceAuthVerdict,
  setConformanceTenant,
  withConformanceContext,
} from './conformance.js';

describe('conformance runtime', () => {
  test('disabled mode is a no-op with zero I/O', () => {
    const prev = process.env[CONFORMANCE_ENV_VAR];
    delete process.env[CONFORMANCE_ENV_VAR];
    try {
      expect(conformanceSinkFromEnv()).toBeUndefined();
      const guard = armSeam('auth_gate');
      guard.close();
      recordConformanceError(500, 'internal_error');
    } finally {
      if (prev !== undefined) process.env[CONFORMANCE_ENV_VAR] = prev;
    }
  });

  test('SeamGuard emits ImplBug on early return or thrown error without record', () => {
    const sink = new MemoryConformanceSink();
    withConformanceContext(sink, 'orders-api', 'req-1', () => {
      (() => {
        const guard = armSeam('auth_gate');
        try {
          return;
        } finally {
          guard.close();
        }
      })();

      try {
        const guard = armSeam('tenant_resolve');
        try {
          throw new Error('boom');
        } finally {
          guard.close();
        }
      } catch {
        // expected
      }
    });

    const steps = sink.steps();
    expect(steps).toHaveLength(2);
    expect(steps[0]!.action).toEqual({
      type: 'ImplBug',
      seam: 'auth_gate',
      detail: 'seam exited without recording action',
    });
    expect(steps[1]!.action).toEqual({
      type: 'ImplBug',
      seam: 'tenant_resolve',
      detail: 'seam exited without recording action',
    });
  });

  test('FileConformanceSink from env writes secret-free NDJSON', () => {
    const dir = mkdtempSync(join(tmpdir(), 'ss-conformance-ts-'));
    const tracePath = join(dir, 'trace.ndjson');
    const prev = process.env[CONFORMANCE_ENV_VAR];
    process.env[CONFORMANCE_ENV_VAR] = tracePath;
    try {
      const sink = conformanceSinkFromEnv();
      expect(sink).toBeDefined();
      withConformanceContext(sink, 'orders-api', 'req-env-1', () => {
        setConformanceTenant('tenant-1');
        setConformanceActor('secret-user@example.com', 'user');
        setConformanceAuthVerdict('allow');
        const guard = armSeam('auth_gate');
        try {
          guard.record({
            type: 'AuthCheck',
            route: 'GET /api/orders',
            required_permissions: ['orders.read'],
            granted_permissions: ['orders.read'],
            verdict: 'allow',
          });
        } finally {
          guard.close();
        }
        recordConformanceError(403, 'forbidden');
      });

      const content = readFileSync(tracePath, 'utf8');
      expect(content).not.toContain('secret-user@example.com');
      expect(content).toContain(hashConformanceLabel('secret-user@example.com'));
      expect(content).toContain('"type":"AuthCheck"');
      expect(content).toContain('"type":"ErrorEmit"');
    } finally {
      if (prev === undefined) delete process.env[CONFORMANCE_ENV_VAR];
      else process.env[CONFORMANCE_ENV_VAR] = prev;
      rmSync(dir, { recursive: true, force: true });
    }
  });
});
