import { File, Generic, Identity, Network, Temporal } from "superscalar";
import { Default, Nullable, Secret, Validate } from "@superschematic/schema";
import { HttpMethod, publicRoute, rest, timeout } from "@superschematic/api";
import { envVars } from "@superschematic/schema-config";

export enum GitTransferMode {
  Bundle = "bundle",
  Clone = "clone",
  Shallow = "shallow"
}

export enum ExecutorMode {
  Sandbox = "sandbox",
  Host = "host"
}

@envVars
export abstract class TasksRunnerEnvConfig {
  TASKS_RUNNER_EXECUTOR: Default<ExecutorMode, ExecutorMode.Sandbox>;
  TASKS_RUNNER_FORGE_URL: Nullable<Validate<Network.Uri, { pattern: "^https?://" }>>;
  TASKS_RUNNER_FORGE_TOKEN: Nullable<Secret<Validate<string, { minLength: 1; maxLength: 4096 }>>>;
  TASKS_RUNNER_PODS_URL: Nullable<Validate<Network.Uri, { pattern: "^https?://" }>>;
  TASKS_RUNNER_PODS_TOKEN: Nullable<Secret<Validate<string, { minLength: 1; maxLength: 4096 }>>>;
  TASKS_RUNNER_PODS_TEMPLATE_ID: Nullable<
    Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>
  >;
  TASKS_RUNNER_PODS_IMAGE_REF: Default<
    Validate<string, { minLength: 1; maxLength: 512; pattern: "^[a-z0-9][A-Za-z0-9._/:@-]{0,511}$" }>,
    "local:shell"
  >;
  TASKS_RUNNER_PODS_TRUST_CLASS: Default<Validate<Identity.Slug, { maxLength: 64 }>, "untrusted">;
  TASKS_RUNNER_TOOLCHAIN_DIGEST: Nullable<
    Validate<string, { minLength: 71; maxLength: 71; pattern: "^sha256:[0-9a-f]{64}$" }>
  >;
  TASKS_RUNNER_HOST_WORKDIR: Nullable<
    Validate<
      string,
      {
        minLength: 2;
        maxLength: 512;
        pattern: "^/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+))(?:/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+)))*$";
      }
    >
  >;
  TASKS_RUNNER_HOST_ENV_ALLOW: Nullable<
    Validate<
      string,
      {
        maxLength: 4096;
        pattern: "^\\s*(?:[A-Za-z_][A-Za-z0-9_]*\\s*(?:,\\s*[A-Za-z_][A-Za-z0-9_]*\\s*)*)?$";
      }
    >
  >;
  TASKS_RUNNER_NAME: Default<
    Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>,
    "tasks-runner-1"
  >;
  TASKS_RUNNER_TRUST_CLASS: Default<Validate<Identity.Slug, { maxLength: 64 }>, "untrusted-ci">;
  TASKS_RUNNER_PLATFORM: Nullable<
    Validate<string, { minLength: 3; maxLength: 64; pattern: "^[a-z0-9]+/[a-z0-9_]+(/[a-z0-9]+)?$" }>
  >;
  TASKS_RUNNER_SECTION: Default<Validate<Identity.Slug, { maxLength: 64 }>, "runner">;
  TASKS_RUNNER_TASK_FILE: Default<
    Validate<
      string,
      {
        minLength: 1;
        maxLength: 512;
        pattern: "^(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+))(?:/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+)))*$";
      }
    >,
    "ci/tasks.json"
  >;
  TASKS_RUNNER_PLAN_BIN: Default<
    Validate<string, { minLength: 1; maxLength: 256; pattern: "^[^\\x00\\r\\n\\s]+$" }>,
    "superschematic"
  >;
  TASKS_RUNNER_PLAN_IMAGE_DIGEST: Nullable<
    Validate<string, { minLength: 71; maxLength: 71; pattern: "^sha256:[0-9a-f]{64}$" }>
  >;
  TASKS_RUNNER_OUTPUT_STORE: Nullable<
    Validate<string, { minLength: 1; maxLength: 512; pattern: "^[^\\x00\\r\\n]+$" }>
  >;
  TASKS_RUNNER_OUTPUT_STORE_URL: Nullable<
    Validate<Network.Uri, { pattern: "^(https?|gs|file)://" }>
  >;
  TASKS_RUNNER_OUTPUT_STORE_TOKEN: Nullable<
    Secret<Validate<string, { minLength: 1; maxLength: 4096 }>>
  >;
  TASKS_RUNNER_GCS_METADATA_URL: Nullable<Validate<Network.Uri, { pattern: "^https?://" }>>;
  TASKS_RUNNER_LISTEN_ADDR: Nullable<
    Validate<string, { minLength: 2; maxLength: 256; pattern: "^(?:\\[?[A-Za-z0-9.:-]+\\]?)?:[0-9]{1,5}$" }>
  >;
  TASKS_RUNNER_INLINE_FILE_LIMIT_BYTES: Default<
    Validate<File.SizeBytes, { min: 1; max: 16777216 }>,
    1048576
  >;
  TASKS_RUNNER_PODS_BASE_ID: Nullable<
    Validate<string, { minLength: 1; maxLength: 128; pattern: "^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$" }>
  >;
  TASKS_RUNNER_CACHE_MOUNTS: Nullable<
    Validate<string, { maxLength: 4096; pattern: "^[^\\x00\\r\\n]+$" }>
  >;
  TASKS_RUNNER_GIT_MODE: Default<GitTransferMode, GitTransferMode.Bundle>;
  TASKS_RUNNER_POD_READY_TIMEOUT_SECS: Default<
    Validate<Temporal.Seconds, { min: 1; max: 3600 }>,
    240
  >;
  TASKS_RUNNER_CORES: Default<Validate<Generic.Int64, { min: 1; max: 1024 }>, 4>;
  TASKS_RUNNER_MEMORY_GB: Default<Validate<Generic.Int64, { min: 1; max: 16384 }>, 8>;
  TASKS_RUNNER_HARDWARE_CLASS: Nullable<Validate<Identity.Slug, { maxLength: 64 }>>;
  TASKS_RUNNER_RUNTIME_CLASS: Nullable<Validate<Identity.Slug, { maxLength: 64 }>>;
  TASKS_RUNNER_STORAGE_TIER: Nullable<Validate<Identity.Slug, { maxLength: 64 }>>;
  TASKS_RUNNER_MAX_CONCURRENCY: Default<Validate<Generic.Int64, { min: 1; max: 256 }>, 4>;
  TASKS_RUNNER_WORKSPACE_DIR: Default<
    Validate<
      string,
      {
        minLength: 2;
        maxLength: 256;
        pattern: "^/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+))(?:/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+)))*$";
      }
    >,
    "/workspace"
  >;
  TASKS_RUNNER_IMAGE_MAP: Nullable<
    Validate<string, { maxLength: 8192; pattern: "^[^\\x00\\r\\n]+$" }>
  >;
  TASKS_RUNNER_POLL_INTERVAL_MS: Default<
    Validate<Temporal.Milliseconds, { min: 50; max: 60000 }>,
    500
  >;
}

export abstract class RunnerServiceStatus {
  runnerId: Nullable<Validate<string, { minLength: 1; maxLength: 128 }>>;
  name: Validate<string, { minLength: 1; maxLength: 128 }>;
  trustClass: Validate<Identity.Slug, { maxLength: 64 }>;
  platform: Validate<string, { minLength: 3; maxLength: 64; pattern: "^[a-z0-9]+/[a-z0-9_]+(/[a-z0-9]+)?$" }>;
  executor: ExecutorMode;
  gitMode: GitTransferMode;
  sandboxProfileId: Nullable<Validate<Identity.Slug, { maxLength: 128 }>>;
  templateId: Nullable<Validate<string, { minLength: 1; maxLength: 128 }>>;
  healthy: boolean;
  draining: boolean;
  inFlightChecks: Validate<Generic.Int64, { min: 0 }>;
  processedChecks: Validate<Generic.Int64, { min: 0 }>;
}

export class Status {
  @rest(HttpMethod.GET, "status")
  @publicRoute
  @timeout({ seconds: 10 })
  getStatus(): RunnerServiceStatus {
    throw new Error("schema declaration only");
  }
}
