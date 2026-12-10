import { Generic } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";

export abstract class ProfileCapabilityView {
  profileId: string;
  profileDigest: Nullable<string>;
  driver: Nullable<string>;
  trustClasses: Nullable<string[]>;
  capabilities: Nullable<string[]>;
}

export abstract class CapabilitiesView {
  instanceName: Nullable<string>;
  issuerUrl: Nullable<string>;
  profiles: ProfileCapabilityView[];
}

export abstract class CreateTemplateInput {
  name: Validate<string, { minLength: 1; maxLength: 128 }>;
  digest: Validate<string, { minLength: 7; maxLength: 128 }>;
  imageRef: Validate<string, { minLength: 1; maxLength: 512 }>;
  defaultWorkdir: Nullable<Validate<string, { minLength: 1; maxLength: 256 }>>;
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

export abstract class CacheMountSpec {
  name: Validate<string, { minLength: 1; maxLength: 128 }>;
  source: Validate<string, { minLength: 1; maxLength: 512 }>;
  mountPath: Validate<string, { minLength: 1; maxLength: 512 }>;
  readOnly: boolean;
}

export abstract class EphemeralMountSpec {
  mountPath: Validate<string, { minLength: 1; maxLength: 512 }>;
  sizeLimitGib: Nullable<Validate<Generic.Int64, { min: 1 }>>;
}

export abstract class ServiceResourcesSpec {
  vcpuMillis: Nullable<Validate<Generic.Int64, { min: 1 }>>;
  memoryMib: Nullable<Validate<Generic.Int64, { min: 1 }>>;
  cpuRequestMillicores: Nullable<Validate<Generic.Int64, { min: 1 }>>;
  cpuLimitMillicores: Nullable<Validate<Generic.Int64, { min: 1 }>>;
  memoryRequestMib: Nullable<Validate<Generic.Int64, { min: 1 }>>;
  memoryLimitMib: Nullable<Validate<Generic.Int64, { min: 1 }>>;
  diskGib: Nullable<Validate<Generic.Int64, { min: 1 }>>;
}

export abstract class ServiceContainerSpec {
  name: Validate<string, { minLength: 1; maxLength: 128 }>;
  image: Validate<string, { minLength: 1; maxLength: 512 }>;
  env: Nullable<Generic.JSON>;
  ports: Nullable<Generic.Int64[]>;
  tmpfsMount: Nullable<Validate<string, { minLength: 1; maxLength: 512 }>>;
  rootlessBuilder: Nullable<boolean>;
  runAsUser: Nullable<Validate<Generic.Int64, { min: 1 }>>;
  runAsGroup: Nullable<Validate<Generic.Int64, { min: 1 }>>;
  ephemeralMounts: Nullable<EphemeralMountSpec[]>;
  resources: Nullable<ServiceResourcesSpec>;
}

export abstract class PodResourcesInput {
  vcpuMillis: Nullable<Validate<Generic.Int64, { min: 1 }>>;
  memoryMib: Nullable<Validate<Generic.Int64, { min: 1 }>>;
  diskGib: Nullable<Validate<Generic.Int64, { min: 1 }>>;
}

export abstract class CredentialBindingSpec {
  name: Validate<string, { minLength: 1; maxLength: 128 }>;
  deliveryMode: Nullable<Validate<string, { minLength: 1; maxLength: 64 }>>;
  sourceKind: Nullable<Validate<string, { minLength: 1; maxLength: 64 }>>;
  sourceRef: Validate<string, { minLength: 1; maxLength: 512 }>;
  sourceVersion: Nullable<Validate<string, { minLength: 1; maxLength: 128 }>>;
  policyRef: Nullable<Validate<string, { minLength: 1; maxLength: 256 }>>;
  upstreamRef: Nullable<Validate<string, { minLength: 1; maxLength: 512 }>>;
  targetEnv: Nullable<Validate<string, { minLength: 1; maxLength: 128 }>>;
  baseUrlEnv: Nullable<Validate<string, { minLength: 1; maxLength: 128 }>>;
  targetPath: Nullable<Validate<string, { minLength: 1; maxLength: 512 }>>;
  fileMode: Nullable<Validate<string, { minLength: 1; maxLength: 16 }>>;
}

export abstract class CreatePodInput {
  templateId: Validate<string, { minLength: 1 }>;
  trustClass: Nullable<Validate<string, { minLength: 1; maxLength: 64 }>>;
  baseId: Nullable<Validate<string, { minLength: 1; maxLength: 128 }>>;
  workdir: Nullable<Validate<string, { minLength: 1; maxLength: 256 }>>;
  resources: Nullable<PodResourcesInput>;
  cacheMounts: Nullable<CacheMountSpec[]>;
  services: Nullable<ServiceContainerSpec[]>;
  credentialBindings: Nullable<CredentialBindingSpec[]>;
  context: Nullable<Generic.JSON>;
  labels: Nullable<Generic.JSON>;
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
  state: string;
  profileId: Nullable<string>;
  runtimeEpoch: Nullable<Generic.Int64>;
  readiness: Nullable<Generic.JSON>;
  context: Nullable<Generic.JSON>;
  labels: Nullable<Generic.JSON>;
}

export abstract class StartExecutionInput {
  argv: Nullable<string[]>;
  shell: Nullable<Validate<string, { minLength: 1; maxLength: 16384 }>>;
  cwd: Nullable<Validate<string, { minLength: 1; maxLength: 512 }>>;
  environment: Nullable<Generic.JSON>;
  timeoutSeconds: Nullable<Validate<Generic.Int64, { min: 1; max: 86400 }>>;
  expectedRuntimeEpoch: Nullable<Generic.Int64>;
}

export abstract class ExecutionView {
  id: string;
  podId: Nullable<string>;
  state: string;
  exitCode: Nullable<Generic.Int64>;
  signal: Nullable<string>;
  oomKilled: Nullable<boolean>;
  attestation: Nullable<Generic.JSON>;
}

export abstract class ExecutionStreamSummary {
  executionId: string;
  lastSeq: Generic.Int64;
}

export abstract class WriteFileInput {
  path: Validate<string, { minLength: 1; maxLength: 1024 }>;
  contentBase64: Validate<string, { minLength: 0 }>;
  mode: Nullable<Validate<string, { maxLength: 8 }>>;
  expectedSha256: Nullable<Validate<string, { maxLength: 128 }>>;
}

export abstract class FileContentView {
  path: Nullable<string>;
  contentBase64: Nullable<string>;
  sizeBytes: Nullable<Generic.Int64>;
  sha256: Nullable<string>;
  mode: Nullable<string>;
}

export abstract class CreateTransferInput {
  direction: TransferDirection;
  workspacePath: Validate<string, { minLength: 1; maxLength: 1024 }>;
  fileMode: Nullable<Validate<string, { maxLength: 8 }>>;
  expectedSha256: Nullable<Validate<string, { maxLength: 128 }>>;
  sizeBytes: Nullable<Validate<Generic.Int64, { min: 0 }>>;
}

export abstract class TransferView {
  id: string;
  podId: Nullable<string>;
  direction: Nullable<TransferDirection>;
  workspacePath: Nullable<string>;
  fileMode: Nullable<string>;
  expectedSha256: Nullable<string>;
  sizeBytes: Nullable<Generic.Int64>;
  stagingUri: Nullable<string>;
  contentPath: Nullable<string>;
  state: Nullable<string>;
  expiresAt: Nullable<string>;
}

export abstract class CompleteTransferInput {
  actualSha256: Validate<string, { minLength: 16; maxLength: 128 }>;
}

export abstract class TransferContentSummary {
  transferId: string;
  sizeBytes: Generic.Int64;
  sha256: Nullable<string>;
}
