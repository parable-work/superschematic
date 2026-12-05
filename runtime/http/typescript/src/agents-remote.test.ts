import { describe, expect, test } from 'bun:test';
import {
  REMOTE_AGENT_PROTOCOL_VERSION,
  validateRemoteAgentLaunchSpec,
  type RemoteAgentLaunchResult,
  type RemoteAgentLaunchSpec,
  type RemoteAgentLauncher,
} from './providers/sandbox.js';
import { runRemoteBodyTether, validateAgentExecutionConfig, type RemoteLeaseDirective } from './agents-remote.js';
import { SecretValue } from './secret.js';

/** Minimal in-memory Presence + Lease harness modeling superschematic's work-queues behaviors. */
class MemoryTetherBackend {
  lastPresenceBeatAt = 0;
  presenceLeft = false;
  readonly presenceTtlMs: number;
  leaseHeld = true;
  leaseReleased = false;
  directives: RemoteLeaseDirective[] = [];
  acked = new Set<string>();
  farewells: { reason: string; detail: string }[] = [];

  constructor(presenceTtlMs = 80) {
    this.presenceTtlMs = presenceTtlMs;
  }

  isPresenceOnline(now = Date.now()): boolean {
    if (this.presenceLeft || this.lastPresenceBeatAt === 0) return false;
    return now - this.lastPresenceBeatAt < this.presenceTtlMs;
  }

  direct(name: string, data?: Record<string, unknown>): void {
    this.directives.push({ id: `dir-${this.directives.length + 1}`, name, data });
  }

  presenceClient() {
    return {
      beat: async () => {
        this.lastPresenceBeatAt = Date.now();
        this.presenceLeft = false;
      },
      leave: async () => {
        this.presenceLeft = true;
      },
    };
  }

  leaseClient() {
    return {
      heartbeat: async (acknowledge?: readonly string[]) => {
        for (const id of acknowledge ?? []) this.acked.add(id);
        const pending = this.directives.filter(d => !this.acked.has(d.id));
        return { directives: pending };
      },
      release: async () => {
        this.leaseHeld = false;
        this.leaseReleased = true;
      },
    };
  }
}

/** In-memory single-instance converging RemoteAgentLauncher for lifecycle tests. */
class ConvergingMemoryLauncher implements RemoteAgentLauncher {
  readonly protocolVersion = REMOTE_AGENT_PROTOCOL_VERSION;
  private readonly activeByAgent = new Map<string, string>();
  readonly launchedSpecs: RemoteAgentLaunchSpec[] = [];
  private seq = 0;

  async launch(spec: RemoteAgentLaunchSpec): Promise<RemoteAgentLaunchResult> {
    validateRemoteAgentLaunchSpec(spec, this.protocolVersion);
    if (spec.singleInstance) {
      const existing = this.activeByAgent.get(spec.agentId);
      if (existing) {
        return { attemptId: existing, converged: true };
      }
    }
    const attemptId = spec.attemptId ?? `attempt-${++this.seq}`;
    this.launchedSpecs.push(spec);
    if (spec.singleInstance) {
      this.activeByAgent.set(spec.agentId, attemptId);
    }
    return { attemptId, converged: false };
  }

  activeCount(): number {
    return this.launchedSpecs.length;
  }
}

describe('Zero-backchannel remote-body lifecycle (#930)', () => {
  test('refuses remote-body mode without a positive maxLifetimeSeconds backstop', () => {
    expect(validateAgentExecutionConfig({ executionMode: 'remote-body' })).toContain('maxLifetimeSeconds');
    expect(validateAgentExecutionConfig({ executionMode: 'remote-body', maxLifetimeSeconds: 0 })).toContain('maxLifetimeSeconds');
    expect(validateAgentExecutionConfig({ executionMode: 'remote-body', maxLifetimeSeconds: -10 })).toContain('maxLifetimeSeconds');
    expect(validateAgentExecutionConfig({ executionMode: 'bogus' })).toContain('executionMode');
    expect(validateAgentExecutionConfig({ executionMode: 'remote-body', maxLifetimeSeconds: 3600 })).toBeNull();
    expect(validateAgentExecutionConfig({ executionMode: 'acp-session' })).toBeNull();
    expect(validateAgentExecutionConfig({})).toBeNull();
  });

  test('Presence heartbeat expiry clears availability within ttlMs on abrupt kill', async () => {
    const backend = new MemoryTetherBackend(60);
    await backend.presenceClient().beat();
    expect(backend.isPresenceOnline()).toBe(true);
    // Simulate abrupt kill (no leave(), no more beats): Presence expires after ttlMs.
    await new Promise(r => setTimeout(r, 80));
    expect(backend.isPresenceOnline()).toBe(false);
  });

  test('Lease stop directive drains current turn, posts farewell, releases Lease, and exits cleanly', async () => {
    const backend = new MemoryTetherBackend(500);
    let finishedTurn = false;

    const result = await runRemoteBodyTether(
      {
        presence: backend.presenceClient(),
        lease: backend.leaseClient(),
        heartbeatMs: 20,
        idleShutdownSeconds: 10,
        onFarewell: (reason, detail) => {
          backend.farewells.push({ reason, detail });
        },
      },
      async ctx => {
        expect(backend.isPresenceOnline()).toBe(true);
        // External operator sends a Lease stop directive (zero substrate backchannel).
        backend.direct('stop', { detail: 'operator requested graceful stop' });
        await new Promise<void>(resolve => {
          if (ctx.stopSignal.aborted) resolve();
          else ctx.stopSignal.addEventListener('abort', () => resolve(), { once: true });
        });
        // Body finishes its in-flight turn before exiting.
        await new Promise(r => setTimeout(r, 15));
        finishedTurn = true;
      }
    );

    expect(finishedTurn).toBe(true);
    expect(result.reason).toBe('stop_directive');
    expect(result.detail).toContain('operator requested graceful stop');
    expect(result.farewellPosted).toBe(true);
    expect(result.leaseReleased).toBe(true);
    expect(result.presenceLeft).toBe(true);
    expect(backend.leaseHeld).toBe(false);
    expect(backend.isPresenceOnline()).toBe(false);
    expect(backend.farewells).toHaveLength(1);
    expect(backend.acked.has('dir-1')).toBe(true);
  });

  test('idle self-reap exits cleanly and releases Presence and Lease after idleShutdownSeconds', async () => {
    const backend = new MemoryTetherBackend(500);

    const result = await runRemoteBodyTether(
      {
        presence: backend.presenceClient(),
        lease: backend.leaseClient(),
        heartbeatMs: 20,
        idleShutdownSeconds: 0.08,
        onFarewell: (reason, detail) => {
          backend.farewells.push({ reason, detail });
        },
      },
      async ctx => {
        await new Promise<void>(resolve => {
          ctx.stopSignal.addEventListener('abort', () => resolve(), { once: true });
        });
      }
    );

    expect(result.reason).toBe('idle_shutdown');
    expect(result.farewellPosted).toBe(true);
    expect(result.leaseReleased).toBe(true);
    expect(result.presenceLeft).toBe(true);
    expect(backend.leaseHeld).toBe(false);
    expect(backend.isPresenceOnline()).toBe(false);
  });

  test('5-way parallel launch converges to 1 live instance and rejects unknown protocol version fail-closed', async () => {
    const launcher = new ConvergingMemoryLauncher();
    const results = await Promise.all(
      Array.from({ length: 5 }, (_, i) =>
        launcher.launch({
          protocolVersion: REMOTE_AGENT_PROTOCOL_VERSION,
          agentId: 'agent-branch-42',
          runId: `run-${i + 1}`,
          maxLifetimeSeconds: 3600,
          idleShutdownSeconds: 300,
          singleInstance: true,
          secrets: { AGENT_RUN_TOKEN: new SecretValue(`grant_secret_${i}`) },
        })
      )
    );

    expect(launcher.activeCount()).toBe(1);
    const attemptIds = new Set(results.map(r => r.attemptId));
    expect(attemptIds.size).toBe(1);
    expect(results.filter(r => !r.converged)).toHaveLength(1);
    expect(results.filter(r => r.converged)).toHaveLength(4);

    // Unknown protocol version must fail closed without launching compute.
    await expect(
      launcher.launch({
        protocolVersion: 999,
        agentId: 'agent-unknown-proto',
        runId: 'run-bad',
        maxLifetimeSeconds: 3600,
        singleInstance: true,
      })
    ).rejects.toThrow(/protocolVersion/i);
    expect(launcher.activeCount()).toBe(1);
  });
});
