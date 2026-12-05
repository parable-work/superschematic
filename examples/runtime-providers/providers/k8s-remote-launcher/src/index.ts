import {
  defineProvider,
  REMOTE_AGENT_PROTOCOL_VERSION,
  validateRemoteAgentLaunchSpec,
  type RemoteAgentLauncher,
  type RemoteAgentLaunchResult,
  type RemoteAgentLaunchSpec,
} from '@superschematic/http-runtime/providers';

/*
Reference zero-backchannel Kubernetes RemoteAgentLauncher (#930).

Builds an immutable per-attempt Kubernetes Secret and a batch/v1 Job with:
- digest-pinned container image (`<repo>@sha256:<64-hex>`)
- `automountServiceAccountToken: false`
- `activeDeadlineSeconds = spec.maxLifetimeSeconds`
- secrets injected exclusively via `envFrom: [{ secretRef }]` (never args/logs)
- label-based single-instance convergence (`superschematic.dev/agent-id`)
*/

export const LABEL_AGENT_ID = 'superschematic.dev/agent-id';
export const LABEL_ATTEMPT_ID = 'superschematic.dev/attempt-id';
export const LABEL_RUN_ID = 'superschematic.dev/run-id';

export interface KubeSecretManifest {
  readonly apiVersion: 'v1';
  readonly kind: 'Secret';
  readonly immutable: true;
  readonly metadata: {
    readonly name: string;
    readonly namespace: string;
    readonly labels: Readonly<Record<string, string>>;
  };
  readonly type: 'Opaque';
  readonly stringData: Readonly<Record<string, string>>;
}

export interface KubeJobManifest {
  readonly apiVersion: 'batch/v1';
  readonly kind: 'Job';
  readonly metadata: {
    readonly name: string;
    readonly namespace: string;
    readonly labels: Readonly<Record<string, string>>;
  };
  readonly spec: {
    readonly backoffLimit: 0;
    readonly activeDeadlineSeconds: number;
    readonly ttlSecondsAfterFinished: number;
    readonly template: {
      readonly metadata: {
        readonly labels: Readonly<Record<string, string>>;
      };
      readonly spec: {
        readonly restartPolicy: 'Never';
        readonly automountServiceAccountToken: false;
        readonly activeDeadlineSeconds: number;
        readonly containers: readonly {
          readonly name: 'agent';
          readonly image: string;
          readonly command?: readonly string[];
          readonly env: readonly { readonly name: string; readonly value: string }[];
          readonly envFrom?: readonly { readonly secretRef: { readonly name: string } }[];
        }[];
      };
    };
  };
}

export interface KubeActiveJob {
  readonly name: string;
  readonly attemptId: string;
  readonly agentId: string;
  readonly job: KubeJobManifest;
}

export interface KubeClient {
  /** Atomically lists active Jobs carrying `superschematic.dev/agent-id=<agentId>`. */
  findActiveJob(namespace: string, agentId: string): Promise<KubeActiveJob | null>;
  /** Creates an immutable per-attempt Secret. */
  createSecret(secret: KubeSecretManifest): Promise<void>;
  /** Deletes a Secret (e.g. cleanup if another launch won single-instance convergence). */
  deleteSecret(namespace: string, name: string): Promise<void>;
  /**
   * Creates the Job; when `singleInstance` is true, returns `{ created: false, existing }`
   * atomically if a concurrent launch already created a live Job for `agentId`.
   */
  createJob(
    job: KubeJobManifest,
    singleInstance: boolean
  ): Promise<{ readonly created: true } | { readonly created: false; readonly existing: KubeActiveJob }>;
}

/** Offline in-memory KubeClient for deterministic unit and convergence tests. */
export class MemoryKubeClient implements KubeClient {
  readonly secrets = new Map<string, KubeSecretManifest>();
  readonly jobs = new Map<string, KubeActiveJob>();
  readonly deletedSecrets: string[] = [];

  async findActiveJob(namespace: string, agentId: string): Promise<KubeActiveJob | null> {
    for (const entry of this.jobs.values()) {
      if (entry.job.metadata.namespace === namespace && entry.agentId === agentId) {
        return entry;
      }
    }
    return null;
  }

  async createSecret(secret: KubeSecretManifest): Promise<void> {
    const key = `${secret.metadata.namespace}/${secret.metadata.name}`;
    if (this.secrets.has(key)) throw new Error(`k8s secret ${key} already exists`);
    this.secrets.set(key, secret);
  }

  async deleteSecret(namespace: string, name: string): Promise<void> {
    const key = `${namespace}/${name}`;
    this.secrets.delete(key);
    this.deletedSecrets.push(key);
  }

  async createJob(
    job: KubeJobManifest,
    singleInstance: boolean
  ): Promise<{ readonly created: true } | { readonly created: false; readonly existing: KubeActiveJob }> {
    const ns = job.metadata.namespace;
    const agentId = job.metadata.labels[LABEL_AGENT_ID] ?? '';
    const attemptId = job.metadata.labels[LABEL_ATTEMPT_ID] ?? '';
    if (singleInstance) {
      // Check and insert synchronously (no await yield) to model atomic K8s server-side convergence.
      for (const entry of this.jobs.values()) {
        if (entry.job.metadata.namespace === ns && entry.agentId === agentId) {
          return { created: false, existing: entry };
        }
      }
    }
    const key = `${ns}/${job.metadata.name}`;
    this.jobs.set(key, { name: job.metadata.name, attemptId, agentId, job });
    return { created: true };
  }
}

function sanitizeKubeName(raw: string): string {
  const cleaned = raw.toLowerCase().replace(/[^a-z0-9-]+/gu, '-').replace(/^-+|-+$/gu, '');
  return (cleaned || 'agent').slice(0, 48);
}

/** Builds the immutable per-attempt Secret and Job manifests for a validated RemoteAgentLaunchSpec. */
export function buildKubeLaunchManifests(
  namespace: string,
  spec: RemoteAgentLaunchSpec,
  attemptId: string
): { readonly secret: KubeSecretManifest | null; readonly job: KubeJobManifest } {
  const slug = sanitizeKubeName(`${spec.agentId}-${attemptId}`);
  const jobName = `agent-${slug}`.slice(0, 63);
  const secretName = `agent-sec-${slug}`.slice(0, 63);
  const labels: Record<string, string> = {
    [LABEL_AGENT_ID]: spec.agentId,
    [LABEL_ATTEMPT_ID]: attemptId,
    [LABEL_RUN_ID]: spec.runId,
  };

  const secretEntries: Record<string, string> = {};
  for (const [k, v] of Object.entries(spec.secrets ?? {})) {
    secretEntries[k] = v.reveal();
  }
  const hasSecrets = Object.keys(secretEntries).length > 0;
  const secret: KubeSecretManifest | null = hasSecrets
    ? {
        apiVersion: 'v1',
        kind: 'Secret',
        immutable: true,
        metadata: { name: secretName, namespace, labels },
        type: 'Opaque',
        stringData: secretEntries,
      }
    : null;

  const envList = Object.entries(spec.env ?? {})
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([name, value]) => ({ name, value }));

  const job: KubeJobManifest = {
    apiVersion: 'batch/v1',
    kind: 'Job',
    metadata: { name: jobName, namespace, labels },
    spec: {
      backoffLimit: 0,
      activeDeadlineSeconds: Math.floor(spec.maxLifetimeSeconds),
      ttlSecondsAfterFinished: 300,
      template: {
        metadata: { labels },
        spec: {
          restartPolicy: 'Never',
          automountServiceAccountToken: false,
          activeDeadlineSeconds: Math.floor(spec.maxLifetimeSeconds),
          containers: [
            {
              name: 'agent',
              image: spec.image ?? '',
              ...(spec.command && spec.command.length > 0 ? { command: [...spec.command] } : {}),
              env: envList,
              ...(hasSecrets ? { envFrom: [{ secretRef: { name: secretName } }] } : {}),
            },
          ],
        },
      },
    },
  };
  return { secret, job };
}

/** Creates a zero-backchannel Kubernetes RemoteAgentLauncher over any KubeClient. */
export function createK8sRemoteLauncher(options: {
  readonly namespace?: string;
  readonly defaultImage?: string;
  readonly client: KubeClient;
  readonly onLog?: (msg: string, fields: Readonly<Record<string, unknown>>) => void;
}): RemoteAgentLauncher {
  const namespace = options.namespace?.trim() || 'default';
  let seq = 0;

  return {
    protocolVersion: REMOTE_AGENT_PROTOCOL_VERSION,
    async launch(spec: RemoteAgentLaunchSpec): Promise<RemoteAgentLaunchResult> {
      const effectiveSpec: RemoteAgentLaunchSpec = {
        ...spec,
        image: spec.image ?? options.defaultImage,
      };
      validateRemoteAgentLaunchSpec(effectiveSpec, REMOTE_AGENT_PROTOCOL_VERSION, {
        requireDigestPinnedImage: true,
      });

      if (effectiveSpec.singleInstance) {
        const existing = await options.client.findActiveJob(namespace, effectiveSpec.agentId);
        if (existing) {
          options.onLog?.('remote agent launch converged to existing job', {
            agentId: effectiveSpec.agentId,
            attemptId: existing.attemptId,
            converged: true,
          });
          return { attemptId: existing.attemptId, converged: true };
        }
      }

      const attemptId = effectiveSpec.attemptId?.trim() || `att-${++seq}-${Date.now().toString(36)}`;
      const { secret, job } = buildKubeLaunchManifests(namespace, effectiveSpec, attemptId);

      if (secret) {
        await options.client.createSecret(secret);
      }
      const created = await options.client.createJob(job, effectiveSpec.singleInstance);
      if (!created.created) {
        // Another concurrent launch won convergence; clean up our unused immutable Secret.
        if (secret) {
          await options.client.deleteSecret(namespace, secret.metadata.name);
        }
        return { attemptId: created.existing.attemptId, converged: true };
      }

      options.onLog?.('remote agent job launched', {
        agentId: effectiveSpec.agentId,
        runId: effectiveSpec.runId,
        attemptId,
        namespace,
        activeDeadlineSeconds: job.spec.activeDeadlineSeconds,
        secretKeys: Object.keys(effectiveSpec.secrets ?? {}).sort(),
      });
      return { attemptId, converged: false };
    },
  };
}

export const k8sRemoteLauncher = defineProvider({
  name: 'k8s-remote-launcher',
  implements: 'remote-launcher',
  config: {
    NAMESPACE: { optional: true, description: 'Kubernetes namespace for remote agent Jobs and Secrets; defaults to default.' },
    DEFAULT_IMAGE: { optional: true, description: 'Default digest-pinned container image (<repo>@sha256:<64-hex>) when a spec omits image.' },
  },
  create(settings, context): RemoteAgentLauncher {
    const namespace = settings.optionalText('NAMESPACE') ?? 'default';
    const defaultImage = settings.optionalText('DEFAULT_IMAGE');
    const client = new MemoryKubeClient();
    return createK8sRemoteLauncher({
      namespace,
      defaultImage,
      client,
      onLog: (msg, fields) => context.log.info(msg, fields),
    });
  },
});

export default k8sRemoteLauncher;
