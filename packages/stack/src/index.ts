// The Stack kind's decorators (docs/stack-model.md, section 4): a stack
// service declares what runs where over the services it references. Each
// decorator does nothing at run time; superschematic reads the arguments
// statically, and the types here check in the editor what the loader checks
// again (section 4.3).
import type { Wrapped } from "@superschematic/schema";
import type { ServiceHandle } from "@superschematic/schema-config";

/**
 * The targets an environment may name: the core's `local`, and each target
 * whose authoring package augments it with the target's environment values
 * and a settings type per deployable kind, which `@environment` checks
 * against.
 *
 * ```ts
 * declare module "@superschematic/stack" {
 *   interface Targets {
 *     gcp: { values: GcpValues; server: CloudRunSettings; database: CloudSqlSettings };
 *   }
 * }
 * ```
 */
export interface Targets {
  /** The core's target: every server a process, every database on one Postgres container. */
  local: LocalTarget;
}

/**
 * The core's `local` target, which `superschematic stack dev` runs
 * (docs/stack-model.md, section 8.3). Its values set the image and the host
 * port of the environment's Postgres container, of its storage emulator
 * (D54), with the request headers its CORS answers allow beside its own
 * (D148), and of its memory stores' Valkey container (D75), a server's, an
 * app's (D78) and a site's settings its port, and a database, a job, a
 * worker, a bucket, a deriver (D74) and a memory store (D75) take no
 * settings. A port left out is derived from the
 * stack, the environment and the deployable.
 */
export interface LocalTarget {
  values: {
    runtime?: "bun" | "workerd";
    postgresImage?: string;
    postgresPort?: number;
    storageImage?: string;
    storagePort?: number;
    storageCorsHeaders?: readonly string[];
    memoryStoreImage?: string;
    memoryStorePort?: number;
  };
  server: { port?: number };
  // eslint-disable-next-line @typescript-eslint/no-empty-object-type
  database: {};
  // eslint-disable-next-line @typescript-eslint/no-empty-object-type
  job: {};
  site: { port?: number };
  // eslint-disable-next-line @typescript-eslint/no-empty-object-type
  bucket: {};
  // eslint-disable-next-line @typescript-eslint/no-empty-object-type
  worker: {};
  // eslint-disable-next-line @typescript-eslint/no-empty-object-type
  deriver: {};
  memoryStore: {};
  app: { port?: number };
}

/**
 * The private network providers an environment may bind `@network` classes to:
 * the core's `local`, and each provider whose authoring package augments it
 * with the provider's values schema.
 *
 * ```ts
 * declare module "@superschematic/stack" {
 *   interface Networks {
 *     tailscale: { values: { tailnetId?: string; displayName?: string } };
 *   }
 * }
 * ```
 */
export interface Networks {
  /** Local development network: forwards external peers to hostnames/loopback on this machine. */
  local: {
    values: {
      /** Map of peer name to host/IP reachable from the dev machine (defaults to "127.0.0.1"). */
      readonly peers?: { readonly [peer: string]: string };
    };
  };
}

/** A network provider's name: a key of `Networks`. */
export type NetworkProviderName = Extract<keyof Networks, string>;

/** A declared `@network` class, named as a value (`of: DeviceMesh`). */
export type NetworkClass = abstract new (...args: never[]) => unknown;

/** The values a network provider takes under its name in an environment's `networks` entry. */
export type NetworkValuesOf<P> = [P] extends [NetworkProviderName]
  ? Networks[P] extends { readonly values: infer V }
    ? V
    : {}
  : { readonly [value: string]: unknown };

/** A port exposed by an external peer on a private network. */
export type NetworkPortProtocol = "http" | "https" | "tcp";

export type NetworkPort = {
  readonly port: number;
  readonly protocol: NetworkPortProtocol;
};

/** Operating system hint for external peer onboarding instructions. */
export type NetworkPeerOS = "macos" | "linux" | "windows";

/** An unmanaged external host or managed BYO host participating in a private network. */
export type NetworkPeer = {
  readonly description?: string;
  readonly os?: NetworkPeerOS;
  /** Enables remote management (such as Tailscale SSH) for deploying managed services onto this host. */
  readonly ssh?: boolean;
  readonly ports?: { readonly [alias: string]: NetworkPort };
  /** Managed servers or apps in `members` that this peer initiates inbound requests to. */
  readonly calls?: readonly (
    | ServiceHandle<"API">
    | DeployableClass
    | { readonly of: ServiceHandle<"API">; readonly app: string }
  )[];
};

/** A managed deployable that joins a private network. */
export type NetworkMember =
  | ServiceHandle<"API">
  | DeployableClass
  | { readonly of: ServiceHandle<"API">; readonly job: string }
  | { readonly of: ServiceHandle<"API">; readonly worker: string }
  | { readonly of: ServiceHandle<"API">; readonly deriver: string }
  | { readonly of: ServiceHandle<"API">; readonly app: string };

/**
 * An env value bound to a port exposed by an external peer on a declared
 * `@network` class (`{ peer: { network: DeviceMesh, peer: "macMini", port: "imessage" } }`).
 */
export type PeerRef = {
  readonly peer: {
    readonly network: NetworkClass;
    readonly peer: string;
    readonly port: string;
  };
};

/** A target's name: a key of `Targets`. */
export type TargetName = Extract<keyof Targets, string>;

/** A deployable kind: what a target gives a settings type for. */
export type DeployableKind = "server" | "database" | "job" | "site" | "bucket" | "worker" | "deriver" | "memoryStore" | "app";

/**
 * A declared deployable, an `@server` or `@database` class, named as a value
 * (`of: Backend`).
 */
export type DeployableClass = abstract new (...args: never[]) => unknown;

/**
 * An env value a parameter of the environment gives at deploy time
 * (`{ parameter: "pr" }`). It is never written into a generated file.
 */
export type Parameter = { readonly parameter: string };

/** A literal env value. */
export type EnvLiteral = string | number | boolean;

/** The type a field's wrappers (`Default`, `Secret`, ...) wrap. */
export type Unwrap<F> = F extends Wrapped<infer T> ? Unwrap<T> : F;

/** True for a `Secret<T>` field's type. */
type IsSecret<F> = F extends { readonly __secret: true } ? true : false;

/** The fields of config type C an environment sets: all but its secrets. */
type SettableField<C> = {
  [K in keyof C]-?: IsSecret<NonNullable<C[K]>> extends true ? never : K;
}[keyof C];

/**
 * The literals a field of type F takes. A scalar of superscalar's, such as
 * `Network.Uri`, is a string or a number with a brand (`__brand`) no
 * literal has, so it takes any literal of the type it brands, which the
 * server checks as it reads its config. A string enum takes its values.
 */
type LiteralOf<F> = F extends { readonly __brand: string }
  ? F extends string
    ? string
    : F extends number
      ? number
      : F extends boolean
        ? boolean
        : F
  : F extends string
    ? F | `${F}`
    : F;

/** What one field takes: a literal of its unwrapped type, a peer endpoint for strings, or a parameter. */
type EnvValueOf<F> = LiteralOf<F> | (F extends string ? PeerRef : never) | Parameter;

/** The secrets of config type C whose names an identity config field's pattern would take. */
type IdentityNamedSecret<C> = Extract<Exclude<keyof C, SettableField<C>>, `${string}_IDENTITY`>;

/**
 * The `env` of a server whose config, its `@envVars` class, is C: each
 * field but a `Secret<T>` one, with `Default<T, V>` unwrapped to T, plus
 * the built-in `MIN_CLIENT_VERSIONS` setting for APIs with `clientVersions`
 * and `<API>_IDENTITY`, the identity config of an API over the user model
 * as JSON. The resolver refuses the identity config of an API the server
 * does not serve. A handle with no config type (C unknown) takes any field.
 */
export type EnvOf<C> = unknown extends C
  ? { readonly [field: string]: EnvLiteral | Parameter | PeerRef }
  : { readonly [K in SettableField<C>]?: EnvValueOf<Unwrap<NonNullable<C[K]>>> } & {
      readonly MIN_CLIENT_VERSIONS?: string | Parameter;
    } & {
      readonly [identity: `${string}_IDENTITY`]: EnvLiteral | Parameter | PeerRef;
    } & { readonly [K in IdentityNamedSecret<C>]?: never };

/**
 * The settings a target gives a deployable kind. With no target named, as
 * in an environment that inherits its target, any key goes and the loader
 * checks it against the platform the deployable lands on.
 */
export type SettingsOf<T, K extends DeployableKind> = [T] extends [TargetName]
  ? Targets[T] extends { readonly [P in K]: infer S }
    ? S
    : {}
  : { readonly [setting: string]: unknown };

/** The values a target takes, under its name in `@environment`. */
export type ValuesOf<T> = [T] extends [TargetName]
  ? Targets[T] extends { readonly values: infer V }
    ? V
    : {}
  : never;

/**
 * A caller from outside the stack that a server admits to its operations
 * under `@requireService` or `@allowService` (#1409): a service of another
 * stack or another cloud project. The server verifies the caller's
 * credential, in `Service-Authorization`, as it does that of a caller the
 * stack deploys.
 */
export type ExternalCaller = {
  /** The caller's name in the stack, in lower-case words joined by hyphens: how the plan lists it, and the server's logs as `external:<name>`. A later environment of the chain replaces its parent's caller of the same name. */
  readonly name: string;
  /** The API it calls. Needed when the server serves several with such operations. */
  readonly to?: ServiceHandle<"API">;
  /** The credential's `iss`: `https://accounts.google.com` for a Google service account. */
  readonly issuer: string;
  /** The identity the credential names: with Google's issuer, the service account's email. */
  readonly subject: string;
  /** The credential's `aud`; the audience of the server's own callers unless set, where the target's servers have one. */
  readonly audience?: string;
  /** The APIs the caller counts as a server of, which an operation's `from` is checked against. Without them it reaches only operations that name no `from`. */
  readonly serves?: readonly ServiceHandle<"API">[];
  /** Where an issuer other than Google publishes its keys. */
  readonly jwksUrl?: string;
  /** The algorithms accepted of an issuer other than Google; RS256 unless set. */
  readonly algorithms?: readonly ("RS256" | "ES256" | "EdDSA")[];
  /** The claim of an issuer other than Google that names the caller; `sub` unless set. */
  readonly subjectClaim?: string;
};

/** What a settings element is, by its `of`, before excess keys are refused. */
type ElementOf<T, Of> = { readonly of: Of; readonly platform?: string } & (Of extends ServiceHandle<"API", infer C>
  ? { readonly env?: EnvOf<C>; readonly externalCallers?: readonly ExternalCaller[] } & SettingsOf<T, "server">
  : Of extends ServiceHandle<"DB">
    ? { readonly dialect?: "postgres" | "sqlite" } & SettingsOf<T, "database">
    : Of extends ServiceHandle<"Site">
      ? SettingsOf<T, "site">
      : Of extends ServiceHandle<"Bucket">
        ? SettingsOf<T, "bucket">
        : Of extends ServiceHandle<"MemoryStore">
          ? MemoryStoreRun & SettingsOf<T, "memoryStore">
          : Of extends DeployableClass
            ? { readonly env?: EnvOf<unknown>; readonly dialect?: "postgres" | "sqlite"; readonly externalCallers?: readonly ExternalCaller[] } & (SettingsOf<T, "server"> | SettingsOf<T, "database">)
            : never);

/**
 * Whether a memory store runs in an environment (D75). A store that is
 * off is placed nowhere: no target needs a platform for it, no workload's
 * field is set, and each opens the store disabled and takes the paths it
 * had before the store existed.
 */
export type MemoryStoreRun = {
  /** Turns the store on or off; on unless set. */
  readonly enabled?: boolean;
};

/**
 * When a job runs in an environment (D52): its schedule, a five-field cron
 * read in an IANA time zone, whether the schedule runs, and whether the job
 * runs on every deploy. A member of a parameterized environment runs no
 * schedule unless `enabled` turns it on.
 */
export type JobSchedule = {
  /** Replaces the `@job` schedule: minute, hour, day of the month, month and day of the week. */
  readonly schedule?: string;
  /** The IANA time zone the schedule is read in. */
  readonly timeZone?: string;
  /** Turns the schedule on or off; off, the job runs only on demand. */
  readonly enabled?: boolean;
  /**
   * Runs the job once on every deploy, after the last rollout wave and
   * before the contract phase, and fails the deploy when its last try
   * fails; `stack dev` runs it once the environment is up. Off unless set;
   * `false` turns off what an environment this one extends turned on.
   */
  readonly onDeploy?: boolean;
};

/**
 * What a job's settings element is: its API's handle in `of` and the job's
 * class name in `job`, which the handle's jobs type, its schedule, the
 * target's job settings, and an env of the API's config, over what the
 * API's server is given.
 */
type JobElementOf<T, Of> =
  Of extends ServiceHandle<"API", infer C, infer J>
    ? { readonly of: Of; readonly job: J; readonly platform?: string; readonly env?: EnvOf<C> } & JobSchedule &
        SettingsOf<T, "job">
    : never;

/**
 * How a worker runs in an environment (D53): how many instances, each
 * handling how many messages at a time, and whether it runs at all. A
 * worker that is off runs no instance, and its queue's messages wait.
 */
export type WorkerRun = {
  /** How many instances run; one unless set, and the fewest when maxInstances is set. */
  readonly instances?: number;
  /**
   * The most instances a target may run as the queue's depth grows, a
   * range from `instances` (D53, amended). No target scales a worker yet:
   * gcp refuses a range, and local runs one process.
   */
  readonly maxInstances?: number;
  /** How many messages an instance handles at a time; the `@worker` concurrency unless set. */
  readonly concurrency?: number;
  /** Turns the worker on or off. */
  readonly enabled?: boolean;
  /**
   * How the worker runs (D145): `"pool"`, the default, keeps its instances
   * running, and `"drain"` runs it as a job that empties its queue and
   * exits, which an enqueue wakes and a schedule ticks where the target
   * can. In drain mode `instances` is how many may run at once, and
   * `maxInstances` does not resolve.
   */
  readonly mode?: "pool" | "drain";
  /**
   * How long a worker in drain mode waits with no message ready or held
   * before it exits, a duration of whole seconds such as `"30s"`, the
   * default. Only a worker in drain mode takes it.
   */
  readonly idle?: string;
  /**
   * How often the platform's fallback schedule runs the worker when it
   * drains on a tick (a worker in drain mode on gcp, or a drainer on
   * cloudflare): `"1m"`, `"2m"`, `"3m"`, `"4m"`, `"5m"`, `"6m"`, `"10m"`,
   * `"12m"`, `"15m"`, `"20m"`, `"30m"` or `"1h"`. Unset takes the
   * platform's default (`"5m"` on gcp in drain mode, `"1m"` on
   * `cloudflare.drainer`).
   */
  readonly tick?: string;
};

/**
 * What a worker's settings element is: its API's handle in `of` and the
 * worker's class name in `worker`, which the handle's workers type, how it
 * runs, the target's worker settings, and an env of the API's config, over
 * what the API's server is given.
 */
type WorkerElementOf<T, Of> =
  Of extends ServiceHandle<"API", infer C, string, infer W>
    ? { readonly of: Of; readonly worker: W; readonly platform?: string; readonly env?: EnvOf<C> } & WorkerRun &
        SettingsOf<T, "worker">
    : never;

/**
 * How a deriver runs in an environment (D74): whether its one instance
 * runs, and how many answers it runs at a time. A deriver that is off runs
 * no instance, and its fields stay stale until it is on again.
 */
export type DeriverRun = {
  /** How many instances run: one unless set, or zero. */
  readonly instances?: 0 | 1;
  /** How many answers an instance runs at a time; the `@deriver` concurrency unless set. */
  readonly concurrency?: number;
  /** Turns the deriver on or off. */
  readonly enabled?: boolean;
  /**
   * The provider's model each model label of the deriver's tables stands
   * for in this environment, the `model` of each field of their Derived
   * configs: `{ standard: "claude-haiku-4-5" }`. An environment's map
   * merges over its parent's, label by label. A method gets the label as
   * `model` and its provider's model as `providerModel`. Once any
   * environment maps a label of the deriver, each environment that runs it
   * maps every one, or the build refuses it.
   */
  readonly models?: Readonly<Record<string, string>>;
  /**
   * The most the deriver's answers may cost in a UTC day, in millionths of
   * the unit the answers' `usage.costMicros` counts. Once they reach it, the
   * deriver calls no method until the next day, and logs that it stopped;
   * its fields stay stale meanwhile. An answer that reports no cost costs
   * nothing.
   */
  readonly dailyCostCapMicros?: number;
};

/**
 * What a deriver's settings element is: its API's handle in `of` and the
 * deriver's class name in `deriver`, which the handle's derivers type, how
 * it runs, the target's deriver settings, and an env of the API's config,
 * over what the API's server is given.
 */
type DeriverElementOf<T, Of> =
  Of extends ServiceHandle<"API", infer C, string, string, infer D>
    ? { readonly of: Of; readonly deriver: D; readonly platform?: string; readonly env?: EnvOf<C> } & DeriverRun &
        SettingsOf<T, "deriver">
    : never;

/**
 * Whether an app runs in an environment (D78). An app that is off is in
 * the environment, with its edges, and its target runs nothing for it.
 */
export type AppRun = {
  /** Turns the app on or off. */
  readonly enabled?: boolean;
};

/**
 * What an app's settings element is: its API's handle in `of` and the
 * app's class name in `app`, which the handle's apps type, whether it
 * runs, the target's app settings, and an env of the API's config, over
 * what the API's server is given.
 */
type AppElementOf<T, Of> =
  Of extends ServiceHandle<"API", infer C, string, string, string, infer A>
    ? { readonly of: Of; readonly app: A; readonly platform?: string; readonly env?: EnvOf<C> } & AppRun &
        SettingsOf<T, "app">
    : never;

/**
 * An app the stack exposes (D78): its API's handle in `of` and the app's
 * class name in `app`, which the handle's apps type.
 */
export type ExposedApp<H> = H extends ServiceHandle<"API", unknown, string, string, string, infer A>
  ? { readonly of: H; readonly app: A }
  : never;

/** Every key of W, or of any member when W is a union. */
type KeysOf<W> = W extends unknown ? keyof W : never;

/** W with every key of E that W lacks refused. */
type Exact<W, E> = W & { readonly [K in Exclude<keyof E, KeysOf<W>>]: never };

/** The env of a settings element whose `of` is Of. */
type EnvFor<Of> = Of extends ServiceHandle<"API", infer C> ? EnvOf<C> : EnvOf<unknown>;

/**
 * One settings element checked: its `of` picks the settings type, a `job`,
 * a `worker`, a `deriver` or an `app` beside an API's handle makes it the
 * element of that job, worker, deriver or app; its env is the config's
 * fields, and a key none takes is refused. An element that names a platform, which may be another
 * target's, takes any settings key; the loader checks it against that
 * platform.
 */
export type SettingsElement<T, E> = E extends { readonly of: infer Of }
  ? Exact<
      E extends { readonly job: unknown }
        ? JobElementOf<E extends { readonly platform: string } ? undefined : T, Of>
        : E extends { readonly worker: unknown }
          ? WorkerElementOf<E extends { readonly platform: string } ? undefined : T, Of>
          : E extends { readonly deriver: unknown }
            ? DeriverElementOf<E extends { readonly platform: string } ? undefined : T, Of>
            : E extends { readonly app: unknown }
              ? AppElementOf<E extends { readonly platform: string } ? undefined : T, Of>
              : ElementOf<E extends { readonly platform: string } ? undefined : T, Of>,
      E
    > &
      (E extends { readonly env: infer V } ? { readonly env: Exact<EnvFor<Of>, V> } : {})
  : { readonly of: ServiceHandle<"API" | "DB" | "Site" | "Bucket" | "MemoryStore"> | DeployableClass };

/**
 * One element of `@environment`'s `networks`: binds a declared `@network`
 * class to a registered network provider with its provider-specific values,
 * or disables an inherited network with `enabled: false`.
 */
export type NetworkElement<N> = N extends { readonly of: NetworkClass }
  ? N extends { readonly provider: infer P }
    ? P extends NetworkProviderName
      ? Exact<
          { readonly of: NetworkClass; readonly provider: P; readonly enabled?: boolean } & {
            readonly [K in P]?: NetworkValuesOf<K>;
          },
          N
        >
      : { readonly of: NetworkClass; readonly provider: NetworkProviderName; readonly enabled?: boolean }
    : Exact<
        { readonly of: NetworkClass; readonly enabled?: boolean } & {
          readonly [K in NetworkProviderName]?: NetworkValuesOf<K>;
        },
        N
      >
  : { readonly of: NetworkClass; readonly provider?: NetworkProviderName; readonly enabled?: boolean };

/**
 * One cross-stack binding under `@environment({ uses })`: maps an alias to an
 * external deployed stack (resolved via StackReference) or a direct URL (for
 * local dev) that serves the listed APIs outside this stack.
 */
export type StackUse = {
  /** External stack name. */
  readonly stack?: string;
  /** External environment name (e.g. "Production"). */
  readonly environment?: string;
  /** API services provided by the external stack. */
  readonly services?: readonly ServiceHandle<"API">[];
  /** Direct base URL override (e.g. for local dev) instead of a StackReference. */
  readonly url?: string;
  /**
   * The audience of the service credential the calls carry: the one the
   * external stack's servers accept of a caller outside it, on gcp
   * `//run.googleapis.com/projects/<project>/locations/<region>/services/<service>`.
   * Unset, the calls carry no service credential. A platform that makes none
   * for an API outside the stack refuses it.
   */
  readonly audience?: string;
};

/** The argument of `@environment`. */
export type EnvironmentOptions<
  T extends TargetName | undefined,
  S extends readonly unknown[],
  N extends readonly unknown[] = readonly [],
> = {
  /** The target that places every deployable no setting places elsewhere. */
  readonly target?: T;
  /** Where exposed servers are reached. */
  readonly domain?: string;
  /** The DNS platform that holds the domain's records, with its values: `{ cloudflare: { zone, zoneId } }`. */
  readonly dns?: { readonly [platform: string]: { readonly [value: string]: unknown } };
  /** Private overlay network placements for this environment, binding `@network` classes to network providers. */
  readonly networks?: N & { readonly [I in keyof N]: NetworkElement<N[I]> };
  /** External stack bindings providing services this environment calls without deploying them locally. */
  readonly uses?: { readonly [alias: string]: StackUse };
  /** Settings per deployable; `of` is a service handle, a Bucket's (D54) and a MemoryStore's (D75) among them, or a declared deployable's class, with `job`, `worker`, `deriver` or `app` beside a handle for a job, a worker, a deriver or an app. */
  readonly settings?: S & { readonly [I in keyof S]: SettingsElement<T, S[I]> };
  /** Makes the environment a family, one member per value. */
  readonly parameters?: readonly string[];
} & { readonly [K in NoInfer<T> & string]?: ValuesOf<K> };

const noop: ClassDecorator = () => {};

/**
 * A site and the APIs it calls that it serves on its own origin (D91): each
 * API under `/api/<service>` on the site's origin, in every environment, as
 * `superschematic stack dev` serves it, so the page calls it with no CORS
 * and a cookie session needs no trusted origin and no shared domain.
 */
export type Origin = {
  /** The Site service whose origin it is. */
  readonly site: ServiceHandle<"Site">;
  /** The APIs the origin serves, each one the site calls; every API it calls unless set. */
  readonly apis?: readonly ServiceHandle<"API">[];
};

/**
 * What the stack adds to a deployable's image (D144). A generated
 * Dockerfile is written whole and never edited, so a workload that needs a
 * program beside its runtime, a headless browser, a PDF tool or fonts,
 * asks for it here. An image serves every environment, so the stack names
 * its additions once, and no environment's settings change them.
 */
export type ImageAdditions = {
  /**
   * Debian packages the image's final stage installs with
   * `apt-get install --no-install-recommends`: each a package's name, with
   * no version.
   */
  readonly packages?: readonly string[];
  /**
   * The path of a Dockerfile the project owns, relative to the repository
   * root. A deploy builds the generated image, then builds this file with
   * the build argument `BASE` set to it (`ARG BASE` and `FROM ${BASE}`),
   * and deploys the result. The directory that holds the file is in the
   * build context, so it copies what lies beside it. It is the escape
   * hatch: what a package's name says belongs in `packages`.
   */
  readonly extend?: string;
};

/**
 * One element of `@stack`'s `images` (D144): the deployable in `of`, an
 * API's handle for its server or a declared server's class, with `job`,
 * `worker`, `deriver` or `app` beside an API's handle for that job,
 * worker, deriver or app, as a settings element names one, and what the
 * stack adds to its image.
 */
export type ImageElement<E> = E extends { readonly of: infer H }
  ? ImageAdditions &
      (E extends { readonly job: unknown }
        ? H extends ServiceHandle<"API", unknown, infer J>
          ? { readonly of: H; readonly job: J }
          : never
        : E extends { readonly worker: unknown }
          ? H extends ServiceHandle<"API", unknown, string, infer W>
            ? { readonly of: H; readonly worker: W }
            : never
          : E extends { readonly deriver: unknown }
            ? H extends ServiceHandle<"API", unknown, string, string, infer D>
              ? { readonly of: H; readonly deriver: D }
              : never
            : E extends { readonly app: unknown }
              ? H extends ServiceHandle<"API", unknown, string, string, string, infer A>
                ? { readonly of: H; readonly app: A }
                : never
              : { readonly of: ServiceHandle<"API"> | DeployableClass })
  : ImageAdditions & { readonly of: ServiceHandle<"API" | "DB"> | DeployableClass };

/**
 * Declares the stack: its entry points and what is reachable from outside.
 * A site (a Site service's handle) is always exposed, named in `expose` or
 * not, and each API it calls must be exposed (D55), unless the site's
 * origin serves it (`origins`, D91). An app is exposed beside its API's
 * handle, `{ of: ShopStock, app: "Backoffice" }` (D78). `images` lists
 * what the stack adds to its deployables' images (D144). `search` names
 * the database that holds the environment's search index (#740).
 */
export function stack<
  const X extends readonly unknown[] = readonly [],
  const M extends readonly unknown[] = readonly [],
>(_options: {
  readonly deploy?: readonly ServiceHandle<"API" | "DB" | "Site">[];
  readonly expose?: X & {
    readonly [I in keyof X]: X[I] extends { readonly app: unknown; readonly of: infer H }
      ? ExposedApp<H>
      : ServiceHandle<"API" | "Site"> | DeployableClass;
  };
  /** Sites that serve APIs they call on their own origin (D91). */
  readonly origins?: readonly Origin[];
  /**
   * What the stack adds to the images of its deployables that run code,
   * each named once (D144): `{ of: ShopApi, packages: ["chromium"] }`, or
   * `{ of: ShopOrders, worker: "PrintInvoices", extend: "docker/invoices/Dockerfile" }`.
   */
  readonly images?: M & { readonly [I in keyof M]: Exact<ImageElement<M[I]>, M[I]> };
  /**
   * The search database (#740): the DB service whose config sets
   * `outputs.sql.search.environmentIndex`, which holds the search index of
   * the environment's databases. Each database of the stack with a
   * `@searchable` table sets `outputs.sql.search.environment`, and its
   * worker copies its index rows there.
   */
  readonly search?: ServiceHandle<"DB">;
}): ClassDecorator {
  return noop;
}

/** Declares a server that serves several APIs in one process. */
export function server(_options: { readonly serves: readonly ServiceHandle<"API">[] }): ClassDecorator {
  return noop;
}

/** Declares a database that hosts several DB schemas. */
export function database(_options: { readonly hosts: readonly ServiceHandle<"DB">[] }): ClassDecorator {
  return noop;
}

/**
 * Declares a logical private overlay network connecting managed deployables
 * (`members`) and unmanaged external hosts (`peers`). Each environment binds
 * the network to a provider (`tailscale`, `local`, ...) in `@environment`'s
 * `networks` list.
 */
export function network(_options: {
  readonly members: readonly NetworkMember[];
  readonly peers?: { readonly [peer: string]: NetworkPeer };
}): ClassDecorator {
  return noop;
}

/**
 * Declares an environment: a target and the values only a person decides.
 * The target's values sit under its name (`gcp: { project, region }`), and
 * each settings element is typed by its `of`. A class that extends another
 * `@environment` class inherits its values.
 */
export function environment<
  const T extends TargetName | undefined = undefined,
  const S extends readonly unknown[] = readonly [],
  const N extends readonly unknown[] = readonly [],
>(_options: EnvironmentOptions<T, S, N>): ClassDecorator {
  return noop;
}
