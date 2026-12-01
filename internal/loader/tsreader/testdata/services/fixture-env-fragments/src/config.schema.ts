import { Default, Nullable, Trait } from "@superschematic/schema";
import { envVars } from "@superschematic/schema-config";

// How a worker drains its queue.
export enum FixtureDrainMode {
  Steady = "steady",
  Burst = "burst"
}

// The settings every reader of the queue declares once.
export abstract class FixtureQueueEnv {
  // Required string.
  QUEUE_NAME: string;
}

// The settings every worker declares once. It extends the queue's, so a
// config that extends it holds both, each field under the class that
// declares it.
export abstract class FixtureWorkerEnv extends FixtureQueueEnv {
  // Enum with a default.
  WORKER_MODE: Nullable<Default<FixtureDrainMode, FixtureDrainMode.Steady>>;

  // Optional string.
  WORKER_LABEL: Nullable<string>;

  // Integer with a default.
  WORKER_CONCURRENCY: Nullable<Default<number, 4>>;

  // Boolean with a default.
  WORKER_ENABLED: Nullable<Default<boolean, true>>;
}

// A setting several services share, which the config composes.
export abstract class FixtureLayoutEnv {
  // Boolean with a default.
  SHARED_LAYOUTS: Nullable<Default<boolean, false>>;
}

// A service's config: the worker's settings, the shared one and its own.
@envVars
export abstract class FixtureFragmentsConfig extends FixtureWorkerEnv implements Trait<FixtureLayoutEnv> {
  // Required string of the config itself.
  SERVICE_NAME: string;

  // Integer with a default.
  PORT: Nullable<Default<number, 8080>>;
}
