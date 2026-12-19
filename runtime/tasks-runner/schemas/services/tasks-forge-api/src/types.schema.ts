import { Crypto, File, Generic, Identity, Network, Temporal } from "superscalar";
import { Nullable, Secret, Validate, strictJSON } from "@superschematic/schema";
import { EphemeralMountSpec, ServiceResourcesSpec } from "@superschematic/tasks-common";

export enum RunnerStatus {
  Idle = "idle",
  Busy = "busy",
  Retired = "retired"
}

export enum OutputKind {
  Paths = "paths",
  Image = "image",
  Value = "value"
}

export enum OutputKeyBy {
  Key = "key",
  Content = "content"
}

export enum CheckResult {
  Passed = "passed",
  Failed = "failed",
  Errored = "errored"
}

@strictJSON
export abstract class RegisterRunnerInput {
  name: Validate<
    string,
    { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }
  >;
  trustClass: Validate<Identity.Slug, { maxLength: 64 }>;
  labels: Validate<
    string[],
    { listMax: 64; minLength: 1; maxLength: 64; pattern: "^[A-Za-z0-9][A-Za-z0-9._/:=-]{0,63}$" }
  >;
  platforms: Validate<
    string[],
    { listMax: 16; minLength: 3; maxLength: 64; pattern: "^[a-z0-9]+/[a-z0-9_]+(/[a-z0-9]+)?$" }
  >;
  cores: Validate<Generic.Int64, { min: 1; max: 1024 }>;
  memoryGb: Validate<Generic.Int64, { min: 1; max: 16384 }>;
  hardwareClass: Nullable<Validate<Identity.Slug, { maxLength: 64 }>>;
  runtimeClass: Nullable<Validate<Identity.Slug, { maxLength: 64 }>>;
  storageTier: Nullable<Validate<Identity.Slug, { maxLength: 64 }>>;
}

export abstract class RunnerView {
  id: string;
  name: Nullable<string>;
  trustClass: Nullable<Validate<Identity.Slug, { maxLength: 64 }>>;
  status: Nullable<RunnerStatus>;
  labels: Nullable<string[]>;
  platforms: Nullable<string[]>;
  cores: Nullable<Generic.Int64>;
  memoryGb: Nullable<Generic.Int64>;
  hardwareClass: Nullable<Validate<Identity.Slug, { maxLength: 64 }>>;
  runtimeClass: Nullable<Validate<Identity.Slug, { maxLength: 64 }>>;
  storageTier: Nullable<Validate<Identity.Slug, { maxLength: 64 }>>;
  lastHeartbeatAt: Nullable<Temporal.DateTime>;
}

export abstract class RunnerListView {
  runners: RunnerView[];
}

@strictJSON
export abstract class ClaimCheckInput {
  runnerId: Validate<
    string,
    { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }
  >;
  labels: Validate<
    string[],
    { listMax: 64; minLength: 1; maxLength: 64; pattern: "^[A-Za-z0-9][A-Za-z0-9._/:=-]{0,63}$" }
  >;
  freeCores: Validate<Generic.Int64, { min: 1; max: 1024 }>;
  freeMemoryGb: Validate<Generic.Int64, { min: 1; max: 16384 }>;
}

export abstract class ClaimedCheck {
  id: string;
  name: string;
  pipelineRunId: Nullable<string>;
  changeId: Nullable<string>;
  sha: Nullable<
    Validate<string, { minLength: 40; maxLength: 64; pattern: "^([0-9a-f]{40}|[0-9a-f]{64})$" }>
  >;
}

export abstract class ClaimedUsedOutput {
  task: Validate<Identity.Slug, { maxLength: 128 }>;
  output: Validate<Identity.Slug, { maxLength: 128 }>;
  inputKey: Nullable<Crypto.SHA256>;
  value: Nullable<string>;
  contentDigest: Nullable<
    Validate<string, { minLength: 64; maxLength: 71; pattern: "^(sha256:)?[0-9a-f]{64}$" }>
  >;
}

@strictJSON
export abstract class ServiceSpec {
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

export abstract class CheckClaim {
  check: ClaimedCheck;
  repository: Validate<
    string,
    { minLength: 1; maxLength: 256; pattern: "^[A-Za-z0-9._-]+(?:/[A-Za-z0-9._-]+)*$" }
  >;
  gitCloneUrl: Validate<Network.Uri, { pattern: "^(https?|ssh|git|file)://" }>;
  sha: Validate<string, { minLength: 40; maxLength: 64; pattern: "^([0-9a-f]{40}|[0-9a-f]{64})$" }>;
  baseRef: Nullable<
    Validate<
      string,
      {
        minLength: 1;
        maxLength: 256;
        pattern: "^[^-\\x00-\\x20\\x7f~^:?*\\[\\\\][^\\x00-\\x20\\x7f~^:?*\\[\\\\]*$";
      }
    >
  >;
  baseSha: Nullable<
    Validate<string, { minLength: 40; maxLength: 64; pattern: "^([0-9a-f]{40}|[0-9a-f]{64})$" }>
  >;
  tier: Nullable<Validate<Identity.Slug, { maxLength: 64 }>>;
  imageDigest: Nullable<
    Validate<string, { minLength: 71; maxLength: 71; pattern: "^sha256:[0-9a-f]{64}$" }>
  >;
  toolchain: Nullable<
    Validate<string, { minLength: 71; maxLength: 71; pattern: "^sha256:[0-9a-f]{64}$" }>
  >;
  platform: Nullable<
    Validate<string, { minLength: 3; maxLength: 64; pattern: "^[a-z0-9]+/[a-z0-9_]+(/[a-z0-9]+)?$" }>
  >;
  uses: Nullable<ClaimedUsedOutput[]>;
  services: Nullable<ServiceSpec[]>;
  credentialBindings: Nullable<Validate<string[], { listMax: 64; minLength: 1; maxLength: 128 }>>;
  cores: Nullable<Validate<Generic.Int64, { min: 1; max: 1024 }>>;
  memoryGb: Nullable<Validate<Generic.Int64, { min: 1; max: 16384 }>>;
  timeoutSeconds: Nullable<Validate<Temporal.Seconds, { min: 1; max: 86400 }>>;
  leaseToken: Secret<Validate<string, { minLength: 1; maxLength: 512 }>>;
  traceparent: Nullable<Validate<string, { minLength: 1; maxLength: 256 }>>;
  testTimings: Nullable<Validate<TestTimingHint[], { listMax: 2000 }>>;
  taskName: Nullable<Validate<Identity.Slug, { maxLength: 128 }>>;
  shardIndex: Nullable<Validate<Generic.Int64, { min: 1; max: 64 }>>;
  shardTotal: Nullable<Validate<Generic.Int64, { min: 1; max: 64 }>>;
}

@strictJSON
export abstract class ShardingSpec {
  minShards: Validate<Generic.Int64, { min: 1; max: 64 }>;
  maxShards: Validate<Generic.Int64, { min: 1; max: 64 }>;
  targetDurationSeconds: Validate<Temporal.Seconds, { min: 10; max: 86400 }>;
}

@strictJSON
export abstract class TestTimingHint {
  key: Validate<string, { minLength: 1; maxLength: 512 }>;
  durationMs: Validate<Temporal.Milliseconds, { min: 0; max: 86400000 }>;
}

@strictJSON
export abstract class TestCaseTiming {
  key: Validate<string, { minLength: 1; maxLength: 512 }>;
  durationMs: Validate<Temporal.Milliseconds, { min: 0; max: 86400000 }>;
  outcome: Validate<Identity.Slug, { maxLength: 32 }>;
}

@strictJSON
export abstract class CheckHeartbeatInput {
  leaseToken: Secret<Validate<string, { minLength: 1; maxLength: 512 }>>;
}

export abstract class CheckHeartbeatResult {
  ok: Nullable<boolean>;
}

@strictJSON
export abstract class AttestationEvidence {
  fetchedSha: Validate<
    string,
    { minLength: 40; maxLength: 64; pattern: "^([0-9a-f]{40}|[0-9a-f]{64})$" }
  >;
  snapshot: Validate<string, { minLength: 1; maxLength: 128 }>;
  sandbox: Validate<string, { minLength: 0; maxLength: 256 }>;
}

@strictJSON
export abstract class InputDigest {
  kind: Validate<Identity.Slug, { maxLength: 64 }>;
  digest: Crypto.SHA256;
  files: Validate<Generic.Int64, { min: 0 }>;
}

@strictJSON
export abstract class PlannedTaskUse {
  task: Validate<Identity.Slug, { maxLength: 128 }>;
  output: Validate<Identity.Slug, { maxLength: 128 }>;
  keyBy: OutputKeyBy;
}

@strictJSON
export abstract class PlannedTask {
  name: Validate<Identity.Slug, { maxLength: 128 }>;
  runsOn: Validate<Identity.Slug[], { listMax: 32; maxLength: 64 }>;
  labels: Validate<
    string[],
    { listMax: 64; minLength: 1; maxLength: 64; pattern: "^[A-Za-z0-9][A-Za-z0-9._/:=-]{0,63}$" }
  >;
  cores: Validate<Generic.Int64, { min: 1; max: 1024 }>;
  memoryGb: Validate<Generic.Int64, { min: 1; max: 16384 }>;
  timeoutSeconds: Validate<Temporal.Seconds, { min: 1; max: 86400 }>;
  tier: Validate<Identity.Slug, { maxLength: 64 }>;
  workHash: Crypto.SHA256;
  baseWorkHash: Nullable<Crypto.SHA256>;
  hermetic: boolean;
  inputKey: Nullable<Crypto.SHA256>;
  preKey: Nullable<Crypto.SHA256>;
  inputDigests: Validate<InputDigest[], { listMax: 256 }>;
  imageDigest: Nullable<
    Validate<string, { minLength: 71; maxLength: 71; pattern: "^sha256:[0-9a-f]{64}$" }>
  >;
  toolchain: Nullable<
    Validate<string, { minLength: 71; maxLength: 71; pattern: "^sha256:[0-9a-f]{64}$" }>
  >;
  platform: Nullable<
    Validate<string, { minLength: 3; maxLength: 64; pattern: "^[a-z0-9]+/[a-z0-9_]+(/[a-z0-9]+)?$" }>
  >;
  uses: Validate<PlannedTaskUse[], { listMax: 256 }>;
  services: Nullable<Validate<ServiceSpec[], { listMax: 32 }>>;
  sharding: Nullable<ShardingSpec>;
}

@strictJSON
export abstract class SubmittedPlan {
  version: Validate<Generic.Int64, { min: 1; max: 2 }>;
  commit: Validate<
    string,
    { minLength: 40; maxLength: 64; pattern: "^([0-9a-f]{40}|[0-9a-f]{64})$" }
  >;
  base: Nullable<
    Validate<string, { minLength: 40; maxLength: 64; pattern: "^([0-9a-f]{40}|[0-9a-f]{64})$" }>
  >;
  keyVersion: Validate<
    string,
    { minLength: 6; maxLength: 32; pattern: "^[0-9]+:(sha1|sha256)$" }
  >;
  tasks: Validate<PlannedTask[], { listMax: 2000 }>;
}

@strictJSON
export abstract class ReportPlanInput {
  leaseToken: Secret<Validate<string, { minLength: 1; maxLength: 512 }>>;
  imageDigest: Nullable<
    Validate<string, { minLength: 71; maxLength: 71; pattern: "^sha256:[0-9a-f]{64}$" }>
  >;
  toolchain: Nullable<
    Validate<string, { minLength: 71; maxLength: 71; pattern: "^sha256:[0-9a-f]{64}$" }>
  >;
  platform: Nullable<
    Validate<string, { minLength: 3; maxLength: 64; pattern: "^[a-z0-9]+/[a-z0-9_]+(/[a-z0-9]+)?$" }>
  >;
  runnerSeconds: Validate<Temporal.Seconds, { min: 0; max: 604800 }>;
  evidence: AttestationEvidence;
  plan: SubmittedPlan;
}

export abstract class CheckView {
  id: Nullable<string>;
  name: Nullable<string>;
  pipelineRunId: Nullable<string>;
  status: Nullable<Validate<Identity.Slug, { maxLength: 64 }>>;
  result: Nullable<CheckResult>;
  summary: Nullable<string>;
  sha: Nullable<
    Validate<string, { minLength: 40; maxLength: 64; pattern: "^([0-9a-f]{40}|[0-9a-f]{64})$" }>
  >;
}

export abstract class ReportPlanResult {
  planCheck: Nullable<CheckView>;
  createdChecks: Nullable<CheckView[]>;
  reusedCount: Nullable<Validate<Generic.Int64, { min: 0 }>>;
  queuedCount: Nullable<Validate<Generic.Int64, { min: 0 }>>;
}

@strictJSON
export abstract class ReportCheckOutputInput {
  name: Validate<Identity.Slug, { maxLength: 128 }>;
  kind: OutputKind;
  value: Validate<string, { minLength: 0; maxLength: 65536 }>;
  contentDigest: Nullable<
    Validate<string, { minLength: 64; maxLength: 71; pattern: "^(sha256:)?[0-9a-f]{64}$" }>
  >;
}

@strictJSON
export abstract class ReportCheckInput {
  leaseToken: Secret<Validate<string, { minLength: 1; maxLength: 512 }>>;
  result: CheckResult;
  summary: Validate<string, { minLength: 0; maxLength: 65536 }>;
  runnerSeconds: Validate<Temporal.Seconds, { min: 0; max: 604800 }>;
  provisionSeconds: Nullable<Validate<Temporal.Seconds, { min: 0; max: 604800 }>>;
  transferSeconds: Nullable<Validate<Temporal.Seconds, { min: 0; max: 604800 }>>;
  commandSeconds: Nullable<Validate<Temporal.Seconds, { min: 0; max: 604800 }>>;
  imageDigest: Nullable<
    Validate<string, { minLength: 71; maxLength: 71; pattern: "^sha256:[0-9a-f]{64}$" }>
  >;
  toolchain: Nullable<
    Validate<string, { minLength: 71; maxLength: 71; pattern: "^sha256:[0-9a-f]{64}$" }>
  >;
  platform: Nullable<
    Validate<string, { minLength: 3; maxLength: 64; pattern: "^[a-z0-9]+/[a-z0-9_]+(/[a-z0-9]+)?$" }>
  >;
  evidence: AttestationEvidence;
  outputs: Validate<ReportCheckOutputInput[], { listMax: 256 }>;
  testTimings: Nullable<Validate<TestCaseTiming[], { listMax: 2000 }>>;
}

export abstract class CheckOutputView {
  name: Validate<Identity.Slug, { maxLength: 128 }>;
  kind: OutputKind;
  value: string;
  contentDigest: Nullable<
    Validate<string, { minLength: 64; maxLength: 71; pattern: "^(sha256:)?[0-9a-f]{64}$" }>
  >;
}

export abstract class CheckOutputListView {
  outputs: CheckOutputView[];
}

@strictJSON
export abstract class AppendCheckLogInput {
  leaseToken: Secret<Validate<string, { minLength: 1; maxLength: 512 }>>;
  offset: File.SizeBytes;
  chunk: Validate<string, { minLength: 0; maxLength: 262144 }>;
  final: Nullable<boolean>;
}

export abstract class AppendCheckLogResult {
  nextOffset: File.SizeBytes;
  bytesStored: File.SizeBytes;
}

export abstract class CheckLogView {
  checkId: string;
  offset: File.SizeBytes;
  nextOffset: File.SizeBytes;
  content: Validate<string, { minLength: 0 }>;
  complete: boolean;
  totalBytes: File.SizeBytes;
}
