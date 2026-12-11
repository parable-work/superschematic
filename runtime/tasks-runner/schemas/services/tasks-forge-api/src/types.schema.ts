import { Generic } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";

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

export abstract class RegisterRunnerInput {
  name: Validate<string, { minLength: 1; maxLength: 128 }>;
  trustClass: Validate<string, { minLength: 1; maxLength: 64 }>;
  labels: string[];
  platforms: string[];
  cores: Validate<Generic.Int64, { min: 1 }>;
  memoryGb: Validate<Generic.Int64, { min: 1 }>;
}

export abstract class RunnerView {
  id: string;
  name: Nullable<string>;
  trustClass: Nullable<string>;
  status: Nullable<RunnerStatus>;
  labels: Nullable<string[]>;
  platforms: Nullable<string[]>;
  cores: Nullable<Generic.Int64>;
  memoryGb: Nullable<Generic.Int64>;
  lastHeartbeatAt: Nullable<string>;
}

export abstract class RunnerListView {
  runners: RunnerView[];
}

export abstract class ClaimCheckInput {
  runnerId: Validate<string, { minLength: 1 }>;
  labels: string[];
  freeCores: Validate<Generic.Int64, { min: 1 }>;
  freeMemoryGb: Validate<Generic.Int64, { min: 1 }>;
}

export abstract class ClaimedCheck {
  id: string;
  name: string;
  pipelineRunId: Nullable<string>;
  changeId: Nullable<string>;
  sha: Nullable<string>;
}

export abstract class ClaimedUsedOutput {
  task: string;
  output: string;
  inputKey: Nullable<string>;
  value: Nullable<string>;
  contentDigest: Nullable<string>;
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

export abstract class ServiceSpec {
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

export abstract class CheckClaim {
  check: ClaimedCheck;
  repository: string;
  gitCloneUrl: string;
  sha: string;
  baseRef: Nullable<string>;
  baseSha: Nullable<string>;
  tier: Nullable<string>;
  imageDigest: Nullable<string>;
  toolchain: Nullable<string>;
  platform: Nullable<string>;
  uses: Nullable<ClaimedUsedOutput[]>;
  services: Nullable<ServiceSpec[]>;
  credentialBindings: Nullable<string[]>;
  cores: Nullable<Generic.Int64>;
  memoryGb: Nullable<Generic.Int64>;
  timeoutSeconds: Nullable<Generic.Int64>;
  leaseToken: string;
}

export abstract class CheckHeartbeatInput {
  leaseToken: Validate<string, { minLength: 1 }>;
}

export abstract class CheckHeartbeatResult {
  ok: Nullable<boolean>;
}

export abstract class AttestationEvidence {
  fetchedSha: string;
  snapshot: string;
  sandbox: Validate<string, { minLength: 0 }>;
}

export abstract class InputDigest {
  kind: string;
  digest: string;
  files: Generic.Int64;
}

export abstract class PlannedTaskUse {
  task: string;
  output: string;
  keyBy: OutputKeyBy;
}

export abstract class PlannedTask {
  name: string;
  runsOn: string[];
  labels: string[];
  cores: Generic.Int64;
  memoryGb: Generic.Int64;
  timeoutSeconds: Generic.Int64;
  tier: string;
  workHash: string;
  baseWorkHash: Nullable<string>;
  hermetic: boolean;
  inputKey: Nullable<string>;
  preKey: Nullable<string>;
  inputDigests: InputDigest[];
  imageDigest: Nullable<string>;
  toolchain: Nullable<string>;
  platform: Nullable<string>;
  uses: PlannedTaskUse[];
  services: Nullable<ServiceSpec[]>;
}

export abstract class SubmittedPlan {
  version: Generic.Int64;
  commit: string;
  base: Nullable<string>;
  keyVersion: string;
  tasks: PlannedTask[];
}

export abstract class ReportPlanInput {
  leaseToken: Validate<string, { minLength: 1 }>;
  imageDigest: Nullable<string>;
  toolchain: Nullable<string>;
  platform: Nullable<string>;
  runnerSeconds: Generic.Int64;
  evidence: AttestationEvidence;
  plan: SubmittedPlan;
}

export abstract class CheckView {
  id: Nullable<string>;
  name: Nullable<string>;
  pipelineRunId: Nullable<string>;
  status: Nullable<string>;
  result: Nullable<CheckResult>;
  summary: Nullable<string>;
  sha: Nullable<string>;
}

export abstract class ReportPlanResult {
  planCheck: Nullable<CheckView>;
  createdChecks: Nullable<CheckView[]>;
  reusedCount: Nullable<Generic.Int64>;
  queuedCount: Nullable<Generic.Int64>;
}

export abstract class ReportCheckOutputInput {
  name: string;
  kind: OutputKind;
  value: Validate<string, { minLength: 0 }>;
  contentDigest: Nullable<string>;
}

export abstract class ReportCheckInput {
  leaseToken: Validate<string, { minLength: 1 }>;
  result: CheckResult;
  summary: Validate<string, { minLength: 0 }>;
  runnerSeconds: Generic.Int64;
  imageDigest: Nullable<string>;
  toolchain: Nullable<string>;
  platform: Nullable<string>;
  evidence: AttestationEvidence;
  outputs: ReportCheckOutputInput[];
}

export abstract class CheckOutputView {
  name: string;
  kind: OutputKind;
  value: string;
  contentDigest: Nullable<string>;
}

export abstract class CheckOutputListView {
  outputs: CheckOutputView[];
}

export abstract class AppendCheckLogInput {
  leaseToken: Validate<string, { minLength: 1 }>;
  offset: Validate<Generic.Int64, { min: 0 }>;
  chunk: Validate<string, { minLength: 0 }>;
  final: Nullable<boolean>;
}

export abstract class AppendCheckLogResult {
  nextOffset: Generic.Int64;
  bytesStored: Generic.Int64;
}

export abstract class CheckLogView {
  checkId: string;
  offset: Generic.Int64;
  nextOffset: Generic.Int64;
  content: Validate<string, { minLength: 0 }>;
  complete: boolean;
  totalBytes: Generic.Int64;
}
