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
  /** Optional Gateway listener name (e.g. "https") for HTTPRoute parentRefs[0].sectionName. */
  readonly sectionName?: string;
}

export interface GkeValues {
  readonly project: string;
  readonly region: string;
  readonly cluster: string;
  readonly namespace: string;
  /**
   * Makes the namespace. A member of a parameterized environment inherits its parent's when it is in it, and does not
   * delete it. When a member's own values name another namespace, its members share that one and only the first can
   * make it, so make that namespace outside the stack if the environment has several members at a time.
   */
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
  /** Passes --private-ip to cloud-sql-proxy when connecting to private-IP Cloud SQL instances. */
  readonly cloudSqlPrivateIp?: boolean;
  readonly cloudSqlProxyImage?: string;
  readonly secretsMode?: "secret-manager" | "kubernetes";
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
  readonly appProtocol?: string;
}

export interface GkeEmptyDirVolume {
  readonly name: string;
  readonly mountPath?: string;
  readonly sizeLimit?: string;
  readonly medium?: "Memory";
}

export interface GkeConfigMapVolume {
  readonly name: string;
  readonly configMapName: string;
  readonly mountPath?: string;
  readonly subPath?: string;
  readonly readOnly?: boolean;
  readonly optional?: boolean;
}

export interface GkeSecretVolumeItem {
  readonly key: string;
  readonly path: string;
}

export interface GkeSecretVolume {
  readonly name: string;
  readonly secretName: string;
  readonly mountPath?: string;
  readonly subPath?: string;
  readonly readOnly?: boolean;
  readonly optional?: boolean;
  readonly items?: readonly GkeSecretVolumeItem[];
}

export interface GkeVolumeMount {
  readonly name: string;
  readonly mountPath: string;
  readonly subPath?: string;
  readonly readOnly?: boolean;
}

export interface GkeSidecarContainer {
  readonly name: string;
  readonly image: string;
  readonly command?: readonly string[];
  readonly args?: readonly string[];
  readonly ports?: readonly GkeExtraPort[];
  readonly cpu?: string;
  readonly cpuLimit?: string;
  readonly memory?: string;
  readonly memoryLimit?: string;
  readonly readOnlyRootFilesystem?: boolean;
  readonly runAsUser?: number;
  readonly runAsGroup?: number;
  readonly env?: Readonly<Record<string, string>>;
  readonly existingSecrets?: readonly GkeExistingEnvRef[];
  readonly existingConfigMaps?: readonly GkeExistingEnvRef[];
  readonly volumeMounts?: readonly GkeVolumeMount[];
  readonly readinessPath?: string;
  readonly readinessPort?: string | number;
  readonly readinessScheme?: "HTTP" | "HTTPS";
  readonly livenessPath?: string;
  readonly livenessPort?: string | number;
  readonly livenessScheme?: "HTTP" | "HTTPS";
  readonly tcpProbePort?: string | number;
}

export interface GkeProbe {
  readonly httpGet?: {
    readonly path: string;
    readonly port?: string | number;
    readonly scheme?: "HTTP" | "HTTPS";
  };
  readonly grpc?: {
    readonly port: number;
    readonly service?: string;
  };
  readonly exec?: {
    readonly command: readonly string[];
  };
  readonly tcpSocket?: {
    readonly port: string | number;
  };
  readonly initialDelaySeconds?: number;
  readonly periodSeconds?: number;
  readonly timeoutSeconds?: number;
  readonly successThreshold?: number;
  readonly failureThreshold?: number;
}

export interface GkeHpaMetric {
  readonly type: "Resource" | "External" | "Pods";
  readonly resource?: {
    readonly name: "cpu" | "memory";
    readonly averageUtilization?: number;
    readonly averageValue?: string;
  };
  readonly external?: {
    readonly name: string;
    readonly matchLabels?: Readonly<Record<string, string>>;
    readonly targetType?: "Value" | "AverageValue";
    readonly value?: string;
    readonly averageValue?: string;
  };
  readonly pods?: {
    readonly name: string;
    readonly averageValue: string;
  };
}

export interface GkeHpaScalingPolicy {
  readonly type: "Pods" | "Percent";
  readonly value: number;
  readonly periodSeconds: number;
}

export interface GkeHpaScalingRules {
  readonly stabilizationWindowSeconds?: number;
  readonly selectPolicy?: "Max" | "Min" | "Disabled";
  readonly policies?: readonly GkeHpaScalingPolicy[];
}

export interface GkeHpaBehavior {
  readonly scaleUp?: GkeHpaScalingRules;
  readonly scaleDown?: GkeHpaScalingRules;
}

export interface GkeBackendLogging {
  readonly enabled: boolean;
  readonly sampleRate?: number;
}

export interface GkeHttpRoutePathRewrite {
  readonly type: "ReplaceFullPath" | "ReplacePrefixMatch";
  readonly replaceFullPath?: string;
  readonly replacePrefixMatch?: string;
}

export interface GkeHttpRouteRedirect {
  readonly scheme?: "http" | "https";
  readonly hostname?: string;
  readonly statusCode?: 301 | 302;
}

export interface GkeHttpRouteBackend {
  readonly serviceName?: string;
  readonly port?: number;
  readonly weight?: number;
}

export interface GkeHttpRouteRule {
  readonly exactPaths?: readonly string[];
  readonly pathPrefixes?: readonly string[];
  readonly urlRewrite?: GkeHttpRoutePathRewrite;
  readonly requestRedirect?: GkeHttpRouteRedirect;
  readonly backends?: readonly GkeHttpRouteBackend[];
}

export interface GkeExtraRoute {
  /** Resource name for this HTTPRoute (suffixed per member in parameterized environments). */
  readonly name: string;
  /** Optional Gateway listener override (defaults to gke.gateway.sectionName). */
  readonly sectionName?: string;
  /**
   * The route's hosts, used as written. A member of a parameterized environment cannot take one of its parent's, as with
   * the workload's `hostname`, so set `extraRoutes` there to routes on other hosts.
   */
  readonly hostnames?: readonly string[];
  /** Optional dedicated ClusterIP Service targeting this workload's pods, for distinct backend or health-check policies. */
  readonly serviceName?: string;
  readonly servicePort?: number;
  readonly servicePortName?: string;
  readonly serviceAppProtocol?: string;
  readonly exactPaths?: readonly string[];
  readonly pathPrefixes?: readonly string[];
  readonly rules?: readonly GkeHttpRouteRule[];
  readonly securityPolicy?: string;
  readonly backendTimeoutSec?: number;
  readonly backendConnectionDrainingSec?: number;
  readonly backendLogging?: GkeBackendLogging;
  readonly healthCheckPath?: string;
  readonly healthCheckPortSpecification?: "USE_FIXED_PORT" | "USE_SERVING_PORT";
}

export interface GkeIngressPeer {
  readonly cidr?: string;
  readonly except?: readonly string[];
  readonly namespace?: string;
  readonly namespaceLabels?: Readonly<Record<string, string>>;
  readonly excludeNamespaces?: readonly string[];
  /** Labels of the peer's pods, matched as written in every environment. */
  readonly podLabels?: Readonly<Record<string, string>>;
  /**
   * The peer's pods by `app.kubernetes.io/name`: a workload's `appName`, or its resource name. In a member of a
   * parameterized environment each name also matches the member's own pods (`web-api` and `web-api-pr123`), unless
   * `namespace` is another namespace than the member's.
   */
  readonly podNames?: readonly string[];
}

export interface GkeIngressRule {
  readonly from: readonly GkeIngressPeer[];
  readonly ports?: readonly number[];
}

export interface GkeInlineConfigMap {
  /**
   * The object's name. In a member of a parameterized environment the parameters follow it (`app-config-pr123`), there
   * and where the same workload's `configMapVolumes` and `existingConfigMaps`, its sidecars' included, name it. A name
   * written elsewhere, such as in `args`, stays as it is, and another workload cannot read a member's ConfigMap.
   */
  readonly name: string;
  readonly data: Readonly<Record<string, string>>;
  readonly labels?: Readonly<Record<string, string>>;
}

export interface GkeHostAlias {
  readonly ip: string;
  readonly hostnames: readonly string[];
}

export interface GkeEgressPeer {
  readonly cidr?: string;
  readonly except?: readonly string[];
  readonly namespace?: string;
  readonly namespaceLabels?: Readonly<Record<string, string>>;
  readonly excludeNamespaces?: readonly string[];
  /** Labels of the peer's pods, matched as written in every environment. */
  readonly podLabels?: Readonly<Record<string, string>>;
  /**
   * The peer's pods by `app.kubernetes.io/name`: a workload's `appName`, or its resource name. In a member of a
   * parameterized environment each name also matches the member's own pods (`web-api` and `web-api-pr123`), unless
   * `namespace` is another namespace than the member's.
   */
  readonly podNames?: readonly string[];
}

export interface GkeEgressPort {
  readonly port: number;
  readonly protocol?: "TCP" | "UDP" | "SCTP";
}

export interface GkeEgressRule {
  readonly to?: readonly GkeEgressPeer[];
  readonly ports?: readonly GkeEgressPort[];
}

export interface GkeBackgroundSettings {
  /**
   * Suppresses all Kubernetes resources and connectors for this workload in this environment. An API it calls does
   * not have it as a caller there.
   */
  readonly disabled?: boolean;
  /** Overrides the default `<imageRepository>/<workload>` container image repository path (for shared or multi-binary images). */
  readonly image?: string;
  /** Overrides the default Kubernetes resource name derived from the workload name (DNS-1123 label). */
  readonly resourceName?: string;
  /**
   * Overrides the `app.kubernetes.io/name` label and selector independently of `resourceName` (DNS-1123 label). In a
   * member of a parameterized environment the parameters follow it (`web-api-pr123`), so neither the member's Service,
   * NetworkPolicy and other selectors nor its parent's reach the other's pods.
   */
  readonly appName?: string;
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
  /** Required node affinity expressions (`In` operator) keyed by node label name. */
  readonly nodeAffinity?: Readonly<Record<string, readonly string[]>>;
  /** Spreads replicas of this workload across nodes (`preferred` uses weight 100). */
  readonly podAntiAffinity?: "preferred" | "required";
  /** Topology key for `podAntiAffinity` (defaults to `kubernetes.io/hostname`). */
  readonly podAntiAffinityTopologyKey?: string;
  readonly tolerations?: readonly GkeToleration[];
  readonly readOnlyRootFilesystem?: boolean;
  /** Container-level seccomp profile override (pod defaults to `RuntimeDefault`). */
  readonly seccompProfile?: "RuntimeDefault" | "Unconfined";
  /** Optional pod-level `securityContext.fsGroup`. */
  readonly fsGroup?: number;
  /** Explicitly controls `automountServiceAccountToken` on the pod spec. */
  readonly automountServiceAccountToken?: boolean;
  readonly terminationGracePeriodSeconds?: number;
  /** Set to false to run with a plain Kubernetes ServiceAccount (no GCP Service Account or Workload Identity binding). */
  readonly workloadIdentity?: boolean;
  /**
   * Runs the workload as a Google service account made elsewhere, by its email. A member of a parameterized environment
   * that takes its parent's account inherits each grant its parent makes to it: the Workload Identity binding when both
   * run as one Kubernetes ServiceAccount too, and access to the Cloud SQL and Memorystore instances they share. The
   * member makes any other grant itself, such as the one on its own bucket.
   */
  readonly existingGsaEmail?: string;
  /**
   * Leaves the Workload Identity binding of `existingGsaEmail` to be made elsewhere, and with it the access to a
   * database whose settings name an `existingInstance`.
   */
  readonly existingWorkloadIdentity?: boolean;
  /**
   * Overrides the Kubernetes ServiceAccount name independently of `resourceName` (DNS-1123 label). In a member of a
   * parameterized environment the parameters follow it (`runner-pr123`), so the member has an account of its own beside
   * its parent's; with `existingServiceAccount` the name is as written there too. A Workload Identity binding made
   * elsewhere (`existingWorkloadIdentity`) must name the member's account, or the member set `existingServiceAccount`
   * to run as its parent's.
   */
  readonly serviceAccountName?: string;
  /**
   * References an existing Kubernetes ServiceAccount without creating a ServiceAccount resource. Every environment that
   * takes the setting, members of a parameterized one included, uses the one account `serviceAccountName` names.
   */
  readonly existingServiceAccount?: boolean;
  readonly serviceAccountAnnotations?: Readonly<Record<string, string>>;
  /** Additional labels merged into pod labels and Deployment, Service, PDB, and NetworkPolicy selectors. */
  readonly selectorLabels?: Readonly<Record<string, string>>;
  readonly podLabels?: Readonly<Record<string, string>>;
  readonly podAnnotations?: Readonly<Record<string, string>>;
  readonly podNameEnv?: string;
  /** Downward API `fieldRef` environment variables mapping env var name to Kubernetes `fieldPath`. */
  readonly fieldRefEnv?: Readonly<Record<string, string>>;
  readonly extraEnv?: Readonly<Record<string, string>>;
  readonly configMaps?: readonly GkeInlineConfigMap[];
  readonly hostAliases?: readonly GkeHostAlias[];
  readonly emptyDirVolumes?: readonly GkeEmptyDirVolume[];
  readonly configMapVolumes?: readonly GkeConfigMapVolume[];
  readonly secretVolumes?: readonly GkeSecretVolume[];
  readonly extraContainers?: readonly GkeSidecarContainer[];
  readonly existingSecrets?: readonly GkeExistingEnvRef[];
  readonly existingConfigMaps?: readonly GkeExistingEnvRef[];
  readonly cloudSqlConnections?: readonly GkeCloudSqlConnection[];
  readonly rbac?: readonly GkeRbacRule[];
  readonly clusterRbac?: readonly GkeRbacRule[];
}

export interface GkeWorkerSettings extends GkeBackgroundSettings {
  readonly ingressRules?: readonly GkeIngressRule[];
  readonly egressRules?: readonly GkeEgressRule[];
}

export interface GkeDeploymentSettings extends GkeBackgroundSettings {
  readonly strategy?: "RollingUpdate" | "Recreate";
  readonly replicas?: number;
  readonly minReplicas?: number;
  readonly maxReplicas?: number;
  readonly targetCPUUtilizationPercentage?: number;
  /** Custom autoscaling/v2 HPA metrics (supersedes default CPU target when set). */
  readonly hpaMetrics?: readonly GkeHpaMetric[];
  /** Optional autoscaling/v2 HPA scaleUp/scaleDown stabilization and rate policies. */
  readonly hpaBehavior?: GkeHpaBehavior;
  readonly minAvailable?: number | string;
  readonly maxUnavailable?: number | string;
  readonly port?: number;
  /** Overrides the primary container and Service port name (defaults to `http`). */
  readonly portName?: string;
  /** Optional Kubernetes Service port `appProtocol` (e.g. `h2c` or `kubernetes.io/h2c`). */
  readonly portAppProtocol?: string;
  /** Overrides the primary Kubernetes Service name independently of `resourceName` (DNS-1123 label). */
  readonly serviceName?: string;
  readonly servicePort?: number;
  /** Overrides Kubernetes Service `spec.type` (e.g. `ClusterIP` to keep an exposed service internal when an environment has no Gateway). */
  readonly serviceType?: "ClusterIP" | "LoadBalancer";
  /** Sets `spec.clusterIP: "None"` to create a headless ClusterIP Service for pod-level DNS discovery. */
  readonly headless?: boolean;
  /** When false and sidecar or extra ports declare service ports, omits the primary container port from the Service. */
  readonly exposePrimaryPort?: boolean;
  readonly readinessPath?: string;
  readonly readinessPort?: string | number;
  readonly livenessPath?: string;
  readonly livenessPort?: string | number;
  readonly readinessProbe?: GkeProbe;
  readonly livenessProbe?: GkeProbe;
  readonly startupProbe?: GkeProbe;
  readonly extraPorts?: readonly GkeExtraPort[];
  readonly ingressRules?: readonly GkeIngressRule[];
  readonly egressRules?: readonly GkeEgressRule[];
  /**
   * The public host, used as written, in place of `<resource name>.<domain>`. A member of a parameterized environment
   * cannot serve its parent's: resolution refuses an exposed one that inherits it. Leave it out of both, and each member
   * has a host of its own under the domain, or set another in the parameterized environment, which its members share, so
   * it suits one member at a time.
   */
  readonly hostname?: string;
  /**
   * Multiple hostnames for the primary Gateway HTTPRoute (supersedes `hostname` on the route when set). A member of a
   * parameterized environment cannot take one of its parent's, as with `hostname`.
   */
  readonly hostnames?: readonly string[];
  readonly pathPrefixes?: readonly string[];
  readonly exactPaths?: readonly string[];
  readonly securityPolicy?: string;
  readonly backendTimeoutSec?: number;
  readonly backendConnectionDrainingSec?: number;
  readonly backendLogging?: GkeBackendLogging;
  /** Overrides the Gateway HealthCheckPolicy requestPath independently of container readinessPath. */
  readonly healthCheckPath?: string;
  readonly healthCheckPortSpecification?: "USE_FIXED_PORT" | "USE_SERVING_PORT";
  /** Additional Gateway HTTPRoutes (with optional dedicated Services and backend/health policies) for an exposed workload. */
  readonly extraRoutes?: readonly GkeExtraRoute[];
}

export interface GkeCronJobSettings extends GkeBackgroundSettings {
  readonly schedule?: string;
  readonly suspend?: boolean;
  readonly concurrencyPolicy?: "Allow" | "Forbid" | "Replace";
  readonly activeDeadlineSeconds?: number;
  readonly backoffLimit?: number;
  readonly successfulJobsHistoryLimit?: number;
  readonly failedJobsHistoryLimit?: number;
  readonly ingressRules?: readonly GkeIngressRule[];
  readonly egressRules?: readonly GkeEgressRule[];
}

export interface GkeCloudSqlSettings {
  readonly tier?: string;
  readonly version?: string;
  readonly diskSize?: number;
  readonly highAvailability?: boolean;
  readonly deletionProtection?: boolean;
  readonly existingInstance?: string;
  readonly existingDatabase?: string;
  /**
   * When true, `stack plan` and `stack deploy` skip SQL migration planning and
   * execution for this database, leaving schema migrations to an external tool
   * or release Job (for example, an adopted shared database with its own
   * migration pipeline).
   */
  readonly externalMigrations?: boolean;
  /**
   * Name of a pre-existing Kubernetes Secret in the environment namespace that
   * holds the migration connection URL (paired with `migrationSecretKey`). When
   * set, the GKE migration Job injects `DATABASE_URL` via `secretKeyRef` and
   * connects directly over private IP instead of using Cloud SQL IAM auth.
   */
  readonly migrationSecretName?: string;
  /** Key inside `migrationSecretName` containing the Postgres connection URL. */
  readonly migrationSecretKey?: string;
  /**
   * Kubernetes ServiceAccount used by the ephemeral GKE migration Job pod.
   * Defaults to the first connecting workload's ServiceAccount.
   */
  readonly migrationServiceAccountName?: string;
}

export interface GkeTarget {
  values: GkeValues;
  server: GkeDeploymentSettings;
  app: GkeDeploymentSettings;
  worker: GkeWorkerSettings;
  job: GkeCronJobSettings;
  deriver: GkeWorkerSettings;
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
