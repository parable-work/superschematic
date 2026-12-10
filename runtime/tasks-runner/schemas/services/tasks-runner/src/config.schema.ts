import { Generic } from "superscalar";
import { Default, Nullable, Secret, Validate } from "@superschematic/schema";
import { HttpMethod, publicRoute, rest } from "@superschematic/api";
import { envVars } from "@superschematic/schema-config";

export enum GitTransferMode {
  Bundle = "bundle",
  Clone = "clone"
}

export enum ExecutorMode {
  Sandbox = "sandbox",
  Host = "host"
}

@envVars
export abstract class TasksRunnerEnvConfig {
  TASKS_RUNNER_EXECUTOR: Default<ExecutorMode, ExecutorMode.Sandbox>;
  TASKS_RUNNER_FORGE_URL: Nullable<string>;
  TASKS_RUNNER_FORGE_TOKEN: Nullable<Secret<string>>;
  TASKS_RUNNER_PODS_URL: Nullable<string>;
  TASKS_RUNNER_PODS_TOKEN: Nullable<Secret<string>>;
  TASKS_RUNNER_PODS_TEMPLATE_ID: Nullable<string>;
  TASKS_RUNNER_PODS_IMAGE_REF: Default<string, "local:shell">;
  TASKS_RUNNER_PODS_TRUST_CLASS: Default<string, "untrusted">;
  TASKS_RUNNER_TOOLCHAIN_DIGEST: Nullable<string>;
  TASKS_RUNNER_HOST_WORKDIR: Nullable<string>;
  TASKS_RUNNER_HOST_ENV_ALLOW: Nullable<string>;
  TASKS_RUNNER_NAME: Default<string, "tasks-runner-1">;
  TASKS_RUNNER_TRUST_CLASS: Default<string, "untrusted-ci">;
  TASKS_RUNNER_PLATFORM: Nullable<string>;
  TASKS_RUNNER_SECTION: Default<string, "runner">;
  TASKS_RUNNER_TASK_FILE: Default<string, "ci/tasks.json">;
  TASKS_RUNNER_PLAN_BIN: Default<string, "superschematic">;
  TASKS_RUNNER_PLAN_IMAGE_DIGEST: Nullable<string>;
  TASKS_RUNNER_OUTPUT_STORE: Nullable<string>;
  TASKS_RUNNER_OUTPUT_STORE_URL: Nullable<string>;
  TASKS_RUNNER_OUTPUT_STORE_TOKEN: Nullable<Secret<string>>;
  TASKS_RUNNER_GCS_METADATA_URL: Nullable<string>;
  TASKS_RUNNER_LISTEN_ADDR: Nullable<string>;
  TASKS_RUNNER_INLINE_FILE_LIMIT_BYTES: Default<Validate<Generic.Int64, { min: 1 }>, 1048576>;
  TASKS_RUNNER_PODS_BASE_ID: Nullable<string>;
  TASKS_RUNNER_CACHE_MOUNTS: Nullable<string>;
  TASKS_RUNNER_GIT_MODE: Default<GitTransferMode, GitTransferMode.Bundle>;
  TASKS_RUNNER_POD_READY_TIMEOUT_SECS: Default<Validate<Generic.Int64, { min: 1 }>, 240>;
  TASKS_RUNNER_CORES: Default<Validate<Generic.Int64, { min: 1 }>, 4>;
  TASKS_RUNNER_MEMORY_GB: Default<Validate<Generic.Int64, { min: 1 }>, 8>;
  TASKS_RUNNER_MAX_CONCURRENCY: Default<Validate<Generic.Int64, { min: 1 }>, 4>;
  TASKS_RUNNER_WORKSPACE_DIR: Default<string, "/workspace">;
  TASKS_RUNNER_IMAGE_MAP: Nullable<string>;
  TASKS_RUNNER_POLL_INTERVAL_MS: Default<Validate<Generic.Int64, { min: 1 }>, 500>;
}

export abstract class RunnerServiceStatus {
  runnerId: Nullable<string>;
  name: string;
  trustClass: string;
  platform: string;
  executor: ExecutorMode;
  gitMode: GitTransferMode;
  sandboxProfileId: Nullable<string>;
  templateId: Nullable<string>;
  healthy: boolean;
  draining: boolean;
  inFlightChecks: Generic.Int64;
  processedChecks: Generic.Int64;
}

export class Status {
  @rest(HttpMethod.GET, "status")
  @publicRoute
  getStatus(): RunnerServiceStatus {
    throw new Error("schema declaration only");
  }
}
