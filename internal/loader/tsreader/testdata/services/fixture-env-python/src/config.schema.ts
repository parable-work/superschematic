import { Generic, Network } from "superscalar";
import { Default, Nullable, Runtime, Secret, Trait, Validate } from "@superschematic/schema";
import { envVars } from "@superschematic/schema-config";

// How the fixture service runs.
export enum FixtureEnvPythonMode {
  Direct = "direct",
  Queued = "queued"
}

// A plain env class that the config composes through Trait<>.
export abstract class FixtureEnvPythonFragment {
  // Optional string from the composed class.
  FRAGMENT_LABEL: Nullable<string>;
}

// A plain env class whose fields are required for its writers. The config
// composes it through Trait<Partial<>>, so each field is optional to the
// loader.
export abstract class FixtureEnvPythonWriterContract {
  // Required string, optional to the composing class.
  WRITER_TOKEN: string;
}

// One field of each shape the Python env loader parses: required and
// optional, plain, secret and runtime, string, integer, float, boolean, enum
// and a URL scalar, with and without defaults, number ranges and a Validate
// pattern, and fields composed from plain classes, one of them through
// Partial.
@envVars
export abstract class FixtureEnvPythonConfig
  implements Trait<FixtureEnvPythonFragment>, Trait<Partial<FixtureEnvPythonWriterContract>> {
  // Required plain string.
  SERVICE_NAME: string;

  // Required secret.
  SIGNING_KEY: Secret<string>;

  // Optional secret.
  PROVIDER_API_KEY: Nullable<Secret<string>>;

  // Required URL scalar.
  UPSTREAM_URL: Network.Uri;

  // URL scalar with a default.
  CALLBACK_URL: Nullable<Default<Network.Uri, "http://localhost:8080">>;

  // Integer with a default.
  PORT: Nullable<Default<number, 8095>>;

  // Optional integer.
  MAX_TABS: Nullable<number>;

  // Integer scalar with a default.
  MAX_UPLOAD_BYTES: Nullable<Default<Generic.Int64, 1048576>>;

  // Float scalar with a range of its own and a default.
  SAMPLE_RATE: Nullable<Default<Generic.Probability, 0.5>>;

  // Integer the service reads again while it runs, with a default.
  REFRESH_SECONDS: Nullable<Runtime<Default<number, 30>>>;

  // Boolean with a default.
  ALLOW_VIDEO: Nullable<Default<boolean, false>>;

  // Optional boolean without a default.
  PREVIEW_IMAGES: Nullable<boolean>;

  // Enum with a default.
  MODE: Nullable<Default<FixtureEnvPythonMode, FixtureEnvPythonMode.Direct>>;

  // Optional string.
  VERSION: Nullable<string>;

  // Integer with Validate bounds and a default.
  WORKER_COUNT: Nullable<Default<Validate<number, { min: 1, max: 64 }>, 4>>;

  // Optional string with a Validate pattern.
  REGION: Nullable<Validate<string, { pattern: "^[a-z]+-[a-z]+[0-9]$" }>>;
}
