import { describe, expect, test } from 'bun:test';
import {
  checkProviderPackage,
  REMOTE_AGENT_PROTOCOL_VERSION,
  SecretValue,
} from '../../../../../runtime/http/typescript/src/providers/index.js';
import pkg from '../package.json' with { type: 'json' };
import { createK8sRemoteLauncher, k8sRemoteLauncher, MemoryKubeClient } from './index.js';

const PINNED_IMAGE = 'ghcr.io/example/agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef';

describe('k8s-remote-launcher (#930)', () => {
  test('package.json manifest matches provider definition and instance', () => {
    const client = new MemoryKubeClient();
    const instance = createK8sRemoteLauncher({ namespace: 'agents', defaultImage: PINNED_IMAGE, client });
    checkProviderPackage(pkg, k8sRemoteLauncher, instance);
  });

  test('enforces fail-closed protocol, digest-pinned images, immutable secrets, hardening flags, and 5-way convergence', async () => {
    const client = new MemoryKubeClient();
    const logs: unknown[] = [];
    const launcher = createK8sRemoteLauncher({
      namespace: 'agents-ns',
      client,
      onLog: (msg, fields) => logs.push({ msg, fields }),
    });

    // 1. Unknown protocol fails closed without creating any Job/Secret.
    await expect(
      launcher.launch({
        protocolVersion: 99,
        agentId: 'agent-1',
        runId: 'run-1',
        image: PINNED_IMAGE,
        maxLifetimeSeconds: 3600,
        singleInstance: true,
      })
    ).rejects.toThrow(/protocolVersion/i);
    expect(client.jobs.size).toBe(0);
    expect(client.secrets.size).toBe(0);

    // 2. Mutable image tag refused.
    await expect(
      launcher.launch({
        protocolVersion: REMOTE_AGENT_PROTOCOL_VERSION,
        agentId: 'agent-1',
        runId: 'run-1',
        image: 'ghcr.io/example/agent:latest',
        maxLifetimeSeconds: 3600,
        singleInstance: true,
      })
    ).rejects.toThrow(/digest-pinned/i);

    // 3. 5 concurrent launches converge to 1 Job and 1 immutable Secret; secret never leaks into Job or logs.
    const secretVal = 'grant_ts_k8s_secret_xyz987654';
    const results = await Promise.all(
      Array.from({ length: 5 }, (_, i) =>
        launcher.launch({
          protocolVersion: REMOTE_AGENT_PROTOCOL_VERSION,
          agentId: 'agent-branch-main',
          runId: `run-${i + 1}`,
          image: PINNED_IMAGE,
          env: { AGENT_ENDPOINT: 'https://api.example.test' },
          secrets: { AGENT_RUN_TOKEN: new SecretValue(secretVal) },
          maxLifetimeSeconds: 7200,
          singleInstance: true,
        })
      )
    );

    expect(new Set(results.map(r => r.attemptId)).size).toBe(1);
    expect(results.filter(r => !r.converged)).toHaveLength(1);
    expect(results.filter(r => r.converged)).toHaveLength(4);
    expect(client.jobs.size).toBe(1);
    expect(client.secrets.size).toBe(1);

    const [active] = [...client.jobs.values()];
    expect(active!.job.spec.activeDeadlineSeconds).toBe(7200);
    expect(active!.job.spec.template.spec.automountServiceAccountToken).toBe(false);
    expect(active!.job.spec.template.spec.containers[0]!.envFrom).toHaveLength(1);
    expect(JSON.stringify(active!.job)).not.toContain(secretVal);
    expect(JSON.stringify(logs)).not.toContain(secretVal);

    const [sec] = [...client.secrets.values()];
    expect(sec!.immutable).toBe(true);
    expect(sec!.stringData.AGENT_RUN_TOKEN).toBe(secretVal);
  });
});
