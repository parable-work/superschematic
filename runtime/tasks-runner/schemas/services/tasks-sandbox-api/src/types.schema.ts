import { Crypto, File, Finance, Generic, Identity, Network, Temporal } from "superscalar";
import { Nullable, Validate, strictJSON } from "@superschematic/schema";
import { EphemeralMountSpec, ServiceResourcesSpec } from "@superschematic/tasks-common";

export abstract class ProfileCapabilityView {
  profileId: string;
  profileDigest: Nullable<string>;
  driver: Nullable<string>;
  trustClasses: Nullable<string[]>;
  capabilities: Nullable<string[]>;
}

export abstract class CapabilitiesView {
  instanceName: Nullable<string>;
  issuerUrl: Nullable<Validate<Network.Uri, { pattern: "^https?://" }>>;
  profiles: ProfileCapabilityView[];
}

@strictJSON
export abstract class CreateTemplateInput {
  name: Validate<
    string,
    { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }
  >;
  digest: Validate<string, { minLength: 71; maxLength: 71; pattern: "^sha256:[0-9a-f]{64}$" }>;
  imageRef: Validate<
    string,
    { minLength: 1; maxLength: 512; pattern: "^[a-z0-9][A-Za-z0-9._/:@-]{0,511}$" }
  >;
  defaultWorkdir: Nullable<
    Validate<
      string,
      {
        minLength: 2;
        maxLength: 256;
        pattern: "^/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+))(?:/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+)))*$";
      }
    >
  >;
}

export abstract class TemplateView {
  id: string;
  name: string;
  digest: string;
  imageRef: Nullable<string>;
  defaultWorkdir: Nullable<string>;
}

export enum TransferDirection {
  Upload = "upload",
  Download = "download"
}

export enum CredentialDeliveryMode {
  Proxy = "proxy",
  WorkloadIdentity = "workload_identity",
  Env = "env",
  File = "file"
}

export enum CredentialSourceKind {
  SecretRef = "secret_ref",
  IdentityRef = "identity_ref"
}

@strictJSON
export abstract class CacheMountSpec {
  name: Validate<Identity.Slug, { maxLength: 128 }>;
  source: Validate<
    string,
    {
      minLength: 1;
      maxLength: 512;
      pattern: "^/?(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+))(?:/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+)))*$";
    }
  >;
  mountPath: Validate<
    string,
    {
      minLength: 2;
      maxLength: 512;
      pattern: "^/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+))(?:/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+)))*$";
    }
  >;
  readOnly: boolean;
}

@strictJSON
export abstract class ServiceContainerSpec {
  name: Validate<Identity.Slug, { maxLength: 128 }>;
  image: Validate<
    string,
    { minLength: 1; maxLength: 512; pattern: "^[a-z0-9][A-Za-z0-9._/:@-]{0,511}$" }
  >;
  command: Nullable<Validate<string[], { listMin: 1; listMax: 64; maxLength: 4096 }>>;
  env: Nullable<Generic.StringMap>;
  ports: Nullable<Validate<Network.Port[], { listMax: 64 }>>;
  tmpfsMount: Nullable<
    Validate<
      string,
      {
        minLength: 2;
        maxLength: 512;
        pattern: "^/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+))(?:/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+)))*$";
      }
    >
  >;
  rootlessBuilder: Nullable<boolean>;
  privileged: Nullable<boolean>;
  runAsUser: Nullable<Validate<Generic.Int64, { min: 1; max: 2147483647 }>>;
  runAsGroup: Nullable<Validate<Generic.Int64, { min: 1; max: 2147483647 }>>;
  ephemeralMounts: Nullable<Validate<EphemeralMountSpec[], { listMax: 32 }>>;
  resources: Nullable<ServiceResourcesSpec>;
}

@strictJSON
export abstract class PodResourcesInput {
  vcpuMillis: Nullable<Validate<Generic.Int64, { min: 1; max: 256000 }>>;
  memoryMib: Nullable<Validate<Generic.Int64, { min: 1; max: 1048576 }>>;
  diskGib: Nullable<Validate<Generic.Int64, { min: 1; max: 4096 }>>;
}

@strictJSON
export abstract class CredentialBindingSpec {
  name: Validate<
    string,
    { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$" }
  >;
  deliveryMode: Nullable<CredentialDeliveryMode>;
  sourceKind: Nullable<CredentialSourceKind>;
  sourceRef: Validate<string, { minLength: 1; maxLength: 512 }>;
  sourceVersion: Nullable<Validate<string, { minLength: 1; maxLength: 128 }>>;
  policyRef: Nullable<Validate<string, { minLength: 1; maxLength: 256 }>>;
  upstreamRef: Nullable<Validate<string, { minLength: 1; maxLength: 512 }>>;
  targetEnv: Nullable<
    Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z_][A-Za-z0-9_]*$" }>
  >;
  baseUrlEnv: Nullable<
    Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z_][A-Za-z0-9_]*$" }>
  >;
  targetPath: Nullable<
    Validate<
      string,
      {
        minLength: 2;
        maxLength: 512;
        pattern: "^/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+))(?:/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+)))*$";
      }
    >
  >;
  fileMode: Nullable<Validate<string, { minLength: 3; maxLength: 4; pattern: "^0?[0-7]{3}$" }>>;
}

@strictJSON
export abstract class CreatePodInput {
  templateId: Validate<
    string,
    { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }
  >;
  trustClass: Nullable<Validate<Identity.Slug, { maxLength: 64 }>>;
  baseId: Nullable<
    Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>
  >;
  workdir: Nullable<
    Validate<
      string,
      {
        minLength: 2;
        maxLength: 256;
        pattern: "^/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+))(?:/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+)))*$";
      }
    >
  >;
  resources: Nullable<PodResourcesInput>;
  cacheMounts: Nullable<Validate<CacheMountSpec[], { listMax: 32 }>>;
  services: Nullable<Validate<ServiceContainerSpec[], { listMax: 32 }>>;
  credentialBindings: Nullable<Validate<CredentialBindingSpec[], { listMax: 64 }>>;
  context: Nullable<Generic.StringMap>;
  labels: Nullable<Generic.StringMap>;
}

export abstract class PodAcceptedView {
  podId: string;
  operation: Nullable<Generic.JSON>;
}

export abstract class PodTerminationView {
  podId: Nullable<string>;
  operation: Nullable<Generic.JSON>;
}

export abstract class PodView {
  id: Nullable<string>;
  state: Validate<Identity.Slug, { maxLength: 64 }>;
  profileId: Nullable<string>;
  runtimeEpoch: Nullable<Validate<Generic.Int64, { min: 0 }>>;
  readiness: Nullable<Generic.JSON>;
  context: Nullable<Generic.JSON>;
  labels: Nullable<Generic.StringMap>;
}

@strictJSON
export abstract class StartExecutionInput {
  argv: Nullable<Validate<string[], { listMin: 1; listMax: 256; maxLength: 8192 }>>;
  shell: Nullable<Validate<string, { minLength: 1; maxLength: 16384 }>>;
  cwd: Nullable<
    Validate<
      string,
      {
        minLength: 2;
        maxLength: 512;
        pattern: "^/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+))(?:/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+)))*$";
      }
    >
  >;
  environment: Nullable<Generic.StringMap>;
  timeoutSeconds: Nullable<Validate<Temporal.Seconds, { min: 1; max: 86400 }>>;
  expectedRuntimeEpoch: Nullable<Validate<Generic.Int64, { min: 0 }>>;
}

// The runner only needs the execution's billing rate. Older sandbox
// backends can omit the cost snapshot or either part of the rate.
export abstract class ExecutionCostView {
  currency: Nullable<Finance.Currency>;
  ratePerSecond: Nullable<Validate<Generic.Decimal, { precision: 20; scale: 12 }>>;
}

export abstract class ExecutionView {
  id: string;
  podId: Nullable<string>;
  state: Validate<Identity.Slug, { maxLength: 64 }>;
  exitCode: Nullable<Validate<Generic.Int64, { min: -128; max: 255 }>>;
  signal: Nullable<string>;
  oomKilled: Nullable<boolean>;
  attestation: Nullable<Generic.JSON>;
  cost: Nullable<ExecutionCostView>;
}

export abstract class ExecutionStreamSummary {
  executionId: string;
  lastSeq: Validate<Generic.Int64, { min: 0 }>;
}

@strictJSON
export abstract class WriteFileInput {
  path: Validate<
    string,
    {
      minLength: 1;
      maxLength: 1024;
      pattern: "^(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+))(?:/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+)))*$";
    }
  >;
  contentBase64: Validate<
    string,
    {
      minLength: 0;
      maxLength: 2097152;
      pattern: "^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$";
    }
  >;
  mode: Nullable<Validate<string, { minLength: 3; maxLength: 4; pattern: "^0?[0-7]{3}$" }>>;
  expectedSha256: Nullable<Crypto.SHA256>;
}

export abstract class FileContentView {
  path: Nullable<string>;
  contentBase64: Nullable<string>;
  sizeBytes: Nullable<File.SizeBytes>;
  sha256: Nullable<Crypto.SHA256>;
  mode: Nullable<string>;
}

@strictJSON
export abstract class CreateTransferInput {
  direction: TransferDirection;
  workspacePath: Validate<
    string,
    {
      minLength: 1;
      maxLength: 1024;
      pattern: "^(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+))(?:/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+)))*$";
    }
  >;
  fileMode: Nullable<Validate<string, { minLength: 3; maxLength: 4; pattern: "^0?[0-7]{3}$" }>>;
  expectedSha256: Nullable<Crypto.SHA256>;
  sizeBytes: Nullable<File.SizeBytes>;
}

export abstract class TransferView {
  id: string;
  podId: Nullable<string>;
  direction: Nullable<TransferDirection>;
  workspacePath: Nullable<string>;
  fileMode: Nullable<string>;
  expectedSha256: Nullable<Crypto.SHA256>;
  sizeBytes: Nullable<File.SizeBytes>;
  stagingUri: Nullable<Network.Uri>;
  contentPath: Nullable<string>;
  state: Nullable<Validate<Identity.Slug, { maxLength: 64 }>>;
  expiresAt: Nullable<Temporal.DateTime>;
}

@strictJSON
export abstract class CompleteTransferInput {
  actualSha256: Crypto.SHA256;
}

export abstract class TransferContentSummary {
  transferId: string;
  sizeBytes: File.SizeBytes;
  sha256: Nullable<Crypto.SHA256>;
}
