// TypeScript target types for the GKE target (`extensions/gke`).
// Importing "@superschematic/gke" augments `@superschematic/stack`'s Targets
// interface with `gke` values and per-deployable settings.
import "@superschematic/stack";

export interface GkeRbacRule {
  readonly apiGroups: readonly string[];
  readonly resources: readonly string[];
  readonly verbs: readonly string[];
}

export interface GkeToleration {
  readonly key?: string;
  readonly operator?: "Exists" | "Equal";
  readonly value?: string;
  readonly effect?: "NoSchedule" | "PreferNoSchedule" | "NoExecute";
}

export interface GkeGatewayConfig {
  readonly name: string;
  readonly namespace?: string;
  readonly gatewayClassName?: string;
}

export interface GkeValues {
  readonly project: string;
  readonly region: string;
  readonly cluster: string;
  readonly namespace: string;
  readonly createNamespace?: boolean;
  readonly namespaceLabels?: Readonly<Record<string, string>>;
  readonly inCluster?: boolean;
  readonly kubeContext?: string;
  readonly stateUrl?: string;
  readonly stateBucket?: string;
  readonly statePrefix?: string;
  readonly stateKmsKey?: string;
  readonly imageRepository?: string;
  readonly serviceAccountIssuer?: string;
  readonly jwksUrl?: string;
  readonly clusterDomain?: string;
  readonly production?: boolean;
  readonly mirrorImages?: boolean;
  readonly cloudSqlMode?: "proxy" | "private-ip";
  readonly cloudSqlProxyImage?: string;
  readonly gateway?: GkeGatewayConfig;
}

export interface GkeExistingEnvRef {
  readonly env: string;
  readonly name: string;
  readonly key: string;
  readonly optional?: boolean;
}

export interface GkeCloudSqlConnection {
  readonly instance: string;
  readonly port?: number;
}

export interface GkeExtraPort {
  readonly name: string;
  readonly containerPort: number;
  readonly servicePort?: number;
}

export interface GkeEmptyDirVolume {
  readonly name: string;
  readonly mountPath: string;
  readonly sizeLimit?: string;
}

export interface GkeBackgroundSettings {
  /** Suppresses all Kubernetes resources and connectors for this workload in this environment. */
  readonly disabled?: boolean;
  readonly cpu?: string;
  readonly cpuLimit?: string;
  readonly memory?: string;
  readonly memoryLimit?: string;
  readonly ephemeralStorage?: string;
  readonly ephemeralStorageLimit?: string;
  readonly command?: readonly string[];
  readonly args?: readonly string[];
  readonly runtimeClassName?: string;
  readonly nodeSelector?: Readonly<Record<string, string>>;
  readonly tolerations?: readonly GkeToleration[];
  readonly readOnlyRootFilesystem?: boolean;
  readonly terminationGracePeriodSeconds?: number;
  readonly existingGsaEmail?: string;
  readonly existingWorkloadIdentity?: boolean;
  readonly serviceAccountAnnotations?: Readonly<Record<string, string>>;
  readonly podLabels?: Readonly<Record<string, string>>;
  readonly podAnnotations?: Readonly<Record<string, string>>;
  readonly podNameEnv?: string;
  readonly emptyDirVolumes?: readonly GkeEmptyDirVolume[];
  readonly existingSecrets?: readonly GkeExistingEnvRef[];
  readonly existingConfigMaps?: readonly GkeExistingEnvRef[];
  readonly cloudSqlConnections?: readonly GkeCloudSqlConnection[];
  readonly rbac?: readonly GkeRbacRule[];
  readonly clusterRbac?: readonly GkeRbacRule[];
}

export interface GkeDeploymentSettings extends GkeBackgroundSettings {
  readonly replicas?: number;
  readonly minReplicas?: number;
  readonly maxReplicas?: number;
  readonly targetCPUUtilizationPercentage?: number;
  readonly minAvailable?: number | string;
  readonly maxUnavailable?: number | string;
  readonly port?: number;
  readonly extraPorts?: readonly GkeExtraPort[];
  readonly hostname?: string;
  readonly pathPrefixes?: readonly string[];
  readonly exactPaths?: readonly string[];
  readonly securityPolicy?: string;
  readonly backendTimeoutSec?: number;
}

export interface GkeCronJobSettings extends GkeBackgroundSettings {
  readonly schedule?: string;
  readonly suspend?: boolean;
  readonly concurrencyPolicy?: "Allow" | "Forbid" | "Replace";
  readonly activeDeadlineSeconds?: number;
  readonly backoffLimit?: number;
  readonly successfulJobsHistoryLimit?: number;
  readonly failedJobsHistoryLimit?: number;
}

export interface GkeCloudSqlSettings {
  readonly tier?: string;
  readonly version?: string;
  readonly diskSize?: number;
  readonly highAvailability?: boolean;
  readonly deletionProtection?: boolean;
  readonly existingInstance?: string;
  readonly existingDatabase?: string;
}

export interface GkeTarget {
  values: GkeValues;
  server: GkeDeploymentSettings;
  app: GkeDeploymentSettings;
  worker: GkeBackgroundSettings;
  job: GkeCronJobSettings;
  deriver: GkeBackgroundSettings;
  database: GkeCloudSqlSettings;
  bucket: { readonly location?: string; readonly retentionDays?: number };
  memoryStore: { readonly nodeType?: string; readonly shardCount?: number; readonly replicaCount?: number };
  site: Record<string, unknown>;
}

declare module "@superschematic/stack" {
  interface Targets {
    gke: GkeTarget;
  }
}
