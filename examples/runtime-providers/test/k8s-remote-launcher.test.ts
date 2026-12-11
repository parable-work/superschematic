// The reference zero-backchannel Kubernetes RemoteAgentLauncher (#930)
// over its in-memory KubeClient: its manifest is its definition's, an
// unknown protocol and a mutable image tag fail closed, and concurrent
// launches converge to one Job and one immutable Secret whose value
// reaches neither the Job nor the logs.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { checkProviderPackage, REMOTE_AGENT_PROTOCOL_VERSION, SecretValue } from '@superschematic/http-runtime/providers';
import { createK8sRemoteLauncher, k8sRemoteLauncher, MemoryKubeClient } from '../providers/k8s-remote-launcher/src/index.ts';

const PINNED_IMAGE = 'ghcr.io/example/agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef';

test('k8s-remote-launcher: package.json manifest matches provider definition and instance', () => {
  const pkg = JSON.parse(readFileSync(new URL('../providers/k8s-remote-launcher/package.json', import.meta.url), 'utf8')) as unknown;
  const client = new MemoryKubeClient();
  const instance = createK8sRemoteLauncher({ namespace: 'agents', defaultImage: PINNED_IMAGE, client });
  checkProviderPackage(pkg, k8sRemoteLauncher, instance);
});

test('k8s-remote-launcher: enforces fail-closed protocol, digest-pinned images, immutable secrets, hardening flags, and 5-way convergence', async () => {
  const client = new MemoryKubeClient();
  const logs: unknown[] = [];
  const launcher = createK8sRemoteLauncher({
    namespace: 'agents-ns',
    client,
    onLog: (msg, fields) => logs.push({ msg, fields }),
  });

  // 1. Unknown protocol fails closed without creating any Job/Secret.
  await assert.rejects(
    launcher.launch({
      protocolVersion: 99,
      agentId: 'agent-1',
      runId: 'run-1',
      image: PINNED_IMAGE,
      maxLifetimeSeconds: 3600,
      singleInstance: true,
    }),
    /protocolVersion/i,
  );
  assert.equal(client.jobs.size, 0);
  assert.equal(client.secrets.size, 0);

  // 2. Mutable image tag refused.
  await assert.rejects(
    launcher.launch({
      protocolVersion: REMOTE_AGENT_PROTOCOL_VERSION,
      agentId: 'agent-1',
      runId: 'run-1',
      image: 'ghcr.io/example/agent:latest',
      maxLifetimeSeconds: 3600,
      singleInstance: true,
    }),
    /digest-pinned/i,
  );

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
      }),
    ),
  );

  assert.equal(new Set(results.map(r => r.attemptId)).size, 1);
  assert.equal(results.filter(r => !r.converged).length, 1);
  assert.equal(results.filter(r => r.converged).length, 4);
  assert.equal(client.jobs.size, 1);
  assert.equal(client.secrets.size, 1);

  const [active] = [...client.jobs.values()];
  assert.equal(active!.job.spec.activeDeadlineSeconds, 7200);
  assert.equal(active!.job.spec.template.spec.automountServiceAccountToken, false);
  assert.equal(active!.job.spec.template.spec.containers[0]!.envFrom!.length, 1);
  assert.ok(!JSON.stringify(active!.job).includes(secretVal));
  assert.ok(!JSON.stringify(logs).includes(secretVal));

  const [sec] = [...client.secrets.values()];
  assert.equal(sec!.immutable, true);
  assert.equal(sec!.stringData.AGENT_RUN_TOKEN, secretVal);
});
