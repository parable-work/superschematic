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

export abstract class CreatePodInput {
  templateId: Validate<string, { minLength: 1 }>;
  trustClass: Nullable<Validate<string, { minLength: 1; maxLength: 64 }>>;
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
