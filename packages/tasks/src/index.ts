// The Tasks kind's decorators (D203): a Tasks service declares the work a
// commit of its repository needs, a class per task. Each decorator does
// nothing at run time; superschematic reads the arguments statically and
// writes the task file from them, and the types here check in the editor
// what the loader checks again.
import type { ServiceHandle } from "@superschematic/schema-config";

/**
 * The input kinds a task may name, each with the spec its resolver reads:
 * the core's `path` and `schema`; the four of the official `resolvers`
 * extension, which the installed binary links, `go-module`, `rust-crate`,
 * `js-package` and `image`; and each kind whose authoring package
 * augments this interface when an extension registers its resolver.
 *
 * ```ts
 * declare module "@superschematic/tasks" {
 *   interface InputKinds {
 *     "bazel-target": { readonly label: string };
 *   }
 * }
 * ```
 */
export interface InputKinds {
  /**
   * Tracked files by path or glob, from the repository root. A path that
   * names a directory covers every file under it, and `**` stands for any
   * number of directories. `exclude` leaves files out.
   */
  path: { readonly paths: readonly string[]; readonly exclude?: readonly string[] };
  /**
   * A schema service, by its handle or its name: its directory, the
   * directory of each service it names, its schemas root's workspace
   * configuration files (`package.json`, lockfiles, `tsconfig*.json`),
   * any non-service files under the schemas root that it imports or
   * references, what the naming file says, and the naming file's
   * `[cache] inputs`. A comment in the naming file, its layout and its
   * `[deps]` are no part of the input. A handle is the service's
   * sentinel, imported from its package, so a wrong name fails in the
   * editor. `root` names the schemas root when the repository has several
   * with a service of that name. `exclude` leaves matching paths out.
   */
  schema: { readonly service: ServiceHandle | string; readonly root?: string; readonly exclude?: readonly string[] };
  /**
   * A Go module, by the directory of its go.mod: its files without the
   * modules nested in it, the modules its `replace` lines point at, and
   * the modules of its go.work that it requires.
   */
  "go-module": { readonly dir: string };
  /**
   * A Rust crate, by the directory of its Cargo.toml: its files without
   * the crates nested in it, the crates its dependency tables name by a
   * path, and its workspace's manifest and lockfile. A workspace's
   * directory is every member.
   */
  "rust-crate": { readonly dir: string };
  /**
   * A JS package, by the directory of its package.json: its files, the
   * packages of its workspace it depends on, the packages it names by a
   * path, and the workspace root's manifests and lockfiles. `workspace`
   * names the directory of the workspace's root when it is not above the
   * package: a root that sits elsewhere, or one a build writes, whose
   * committed lockfile then says where its members are.
   */
  "js-package": { readonly dir: string; readonly workspace?: string };
  /**
   * An image, by its Dockerfile: the Dockerfile and each file of the
   * build context a `COPY`, an `ADD` or a bind mount names. The context
   * is the Dockerfile's directory unless `context` names one, `.` for
   * the repository root.
   */
  image: { readonly dockerfile: string; readonly context?: string };
}

/**
 * The unit kinds a task family may expand over (`over.kind`), each with the
 * spec its resolver's `Units` function reads: the core's `path` and `schema`;
 * the four of the official `resolvers` extension, `go-module`, `rust-crate`,
 * `js-package` and `image`; and each kind whose authoring package augments
 * this interface when an extension registers a unit-discovering resolver.
 *
 * ```ts
 * declare module "@superschematic/tasks" {
 *   interface UnitKinds {
 *     "bazel-package": { readonly root?: string };
 *   }
 * }
 * ```
 */
export interface UnitKinds {
  /**
   * Directories matching `paths` that hold a file named `marker` (such as
   * `pyproject.toml`), from the repository root. `exclude` leaves paths out.
   */
  path: { readonly paths: readonly string[]; readonly marker: string; readonly exclude?: readonly string[] };
  /**
   * Schema services of a schemas root. `root` names the schemas root when
   * the repository has several. `exclude` leaves matching paths out of
   * every discovered service's resolved input set.
   */
  schema: { readonly root?: string; readonly exclude?: readonly string[] };
  /**
   * Go modules, one unit per `go.mod`. `dir` limits discovery to a
   * directory of the repository (`.` by default).
   */
  "go-module": { readonly dir?: string };
  /**
   * Rust crates, one unit per package `Cargo.toml` (workspace members and
   * root package when `dir` holds a workspace). `dir` defaults to `.`.
   */
  "rust-crate": { readonly dir?: string };
  /**
   * JS packages, one unit per `package.json` (workspace members when `dir`
   * holds a workspace). `dir` defaults to `.`, and `workspace` names a
   * workspace root that sits elsewhere or is generated.
   */
  "js-package": { readonly dir?: string; readonly workspace?: string };
  /**
   * Images, one unit per tracked Dockerfile matching `paths`. `context`
   * names the build context when it is not each Dockerfile's directory
   * (`.` for the repository root).
   */
  image: { readonly paths: readonly string[]; readonly context?: string };
}

/**
 * The part of each section that belongs to one task, by the section's
 * name. A section is a part of the task file that one forge owns: the core
 * checks it against the section's schema and copies it. An extension that
 * registers a section augments this interface with its type; a section the
 * naming file registers as data takes any object.
 */
export interface TaskSections {
  /**
   * What the `github` renderer reads of one task when it writes the
   * workflow (`outputs.tasks.ci.github`): the runner its job runs on in
   * place of the file's, its timeout, and the condition it runs on,
   * written as GitHub writes a job's `if`.
   */
  github?: {
    readonly runsOn?: string;
    readonly timeoutMinutes?: number;
    readonly if?: string;
  };
}

/**
 * The part of each section that belongs to the file, by the section's
 * name, as `TaskSections` is for a task.
 */
export interface FileSections {
  /**
   * What the `github` renderer reads of the file when it writes the
   * workflow: its triggers, written as GitHub writes a workflow's `on`;
   * its name, the service's unless given; its permissions, `contents:
   * read` unless given; the runner every job runs on, the hosted runner
   * of the task's platform unless given; and the repository the tasks'
   * image is pulled from by its digest, as `ghcr.io/acme/ci`.
   *
   * With `reuse` the workflow plans the commit in a job of its own and
   * keeps each task's pass, with its outputs, in GitHub's cache under the
   * task's input key: a task whose key has a pass runs nothing. It needs
   * the task file committed (`outputs.tasks.install`) and the image
   * `@tasks` names, which holds the plan command. `command` is that
   * command's first words, `["superschematic"]` unless given: the binary
   * that links the resolvers the inputs name, as the image calls it.
   */
  github?: {
    readonly on: { readonly [event: string]: unknown };
    readonly name?: string;
    readonly permissions?: { readonly [scope: string]: "read" | "write" | "none" };
    readonly runsOn?: string;
    readonly imageRepository?: string;
    readonly reuse?: { readonly command?: readonly [string, ...string[]] };
  };
}

/** One input: a path or a glob, or a kind with the spec its resolver reads. */
export type Input = string | { readonly [K in keyof InputKinds]: { readonly kind: K; readonly spec: InputKinds[K] } }[keyof InputKinds];

type OverSpec<T> = [T] extends [never]
  ? { readonly spec?: never }
  : {} extends T
    ? { readonly spec?: T }
    : { readonly spec: T };

type FamilyOverCommon = {
  /** Path patterns selecting which discovered units to include. */
  readonly include?: readonly string[];
  /** Path patterns excluding discovered units. */
  readonly exclude?: readonly string[];
  /** One or more path patterns a unit must contain at least one tracked file matching. */
  readonly holds?: string | readonly string[];
  /** How unit names are derived when a resolver supports both: `"dir"` or `"manifest"`. */
  readonly name?: "dir" | "manifest";
  /** True to allow the family to expand to zero units without error. */
  readonly allowEmpty?: boolean;
};

/** What a task family expands over: a unit resolver's kind, its spec, and filters. */
export type FamilyOver = {
  readonly [K in keyof UnitKinds]: { readonly kind: K } & OverSpec<UnitKinds[K]> & FamilyOverCommon;
}[keyof UnitKinds];

/** A task or task family, named as a value: its `@task` or `@taskFamily` class. */
export type TaskClass = abstract new (...args: never[]) => unknown;

/** One output of another task or task family that a task reads. */
export type Use =
  | { readonly task: TaskClass; readonly output: string; readonly by?: "covering"; readonly platform?: `${string}/${string}` }
  | { readonly family: TaskClass; readonly output: string; readonly by?: "covering" | "package"; readonly platform?: `${string}/${string}` };

/** One output of another task or task family that each unit of a family reads. */
export type FamilyUse =
  | { readonly task: TaskClass; readonly output: string; readonly by?: "covering"; readonly optional?: never; readonly platform?: `${string}/${string}` }
  | { readonly family: TaskClass; readonly output: string; readonly by?: "covering" | "package"; readonly optional?: never; readonly platform?: `${string}/${string}` }
  | { readonly family: TaskClass; readonly output: string; readonly by: "unit"; readonly optional?: boolean; readonly platform?: `${string}/${string}` };

/** A task or task family that must pass before each unit of a family starts. */
export type FamilyAfter =
  | TaskClass
  | { readonly task: TaskClass; readonly family?: never; readonly by?: never; readonly optional?: never; readonly platform?: `${string}/${string}` }
  | { readonly family: TaskClass; readonly task?: never; readonly by?: never; readonly optional?: never; readonly platform?: `${string}/${string}` }
  | { readonly family: TaskClass; readonly task?: never; readonly by: "unit"; readonly optional?: boolean; readonly platform?: `${string}/${string}` };

/**
 * One named result of a task. An output of kind `paths`, which is what an
 * output with `paths` is, holds the files the task writes there; `image`
 * holds an image's digest and `value` a string.
 *
 * `keyBy` controls how this output enters a downstream task's key:
 * - `"key"` (default): by the producing task's input key, known before it
 *   runs.
 * - `"content"`: by the digest of the output's bytes, resolved after the
 *   producing task runs or hits cache. When a task reruns and produces
 *   identical bytes, downstream tasks that use this output keep their key
 *   and hit cache instead of re-running. Requires a hermetic task.
 */
export type Output =
  | {
      readonly name: string;
      readonly kind?: "paths";
      readonly paths: readonly string[];
      /** How this output enters a downstream task's key: `"key"` (default) or `"content"` (output bytes digest; hermetic tasks only). */
      readonly keyBy?: "key" | "content";
    }
  | {
      readonly name: string;
      readonly kind: "image" | "value";
      /** How this output enters a downstream task's key: `"key"` (default) or `"content"` (output bytes digest; hermetic tasks only). */
      readonly keyBy?: "key" | "content";
    };

/** One service container: its name and its image, `<repository>@sha256:<digest>`. */
export type Service = {
  readonly name: string;
  readonly image: `${string}@sha256:${string}`;
  /** Optional container entrypoint/command override (argument list). */
  readonly command?: readonly [string, ...string[]];
  readonly privileged?: boolean;
};

/** Supported test-report formats evaluated after a task exits. */
export type TestReportFormat = "junit";

/**
 * One declared test report to ingest and validate after a task runs.
 * Paths are workspace-relative files or globs (and may use `{unit}`,
 * `{unit.dir}`, `{unit.file}`, `{platform}`, `{platform.os}`, and
 * `{platform.arch}` in families and multi-platform tasks).
 */
export type TestReport = {
  /** Report format (`"junit"` for JUnit XML). */
  readonly format: TestReportFormat;
  /** Workspace-relative file paths or globs locating report files produced by the task. */
  readonly paths: readonly [string, ...string[]];
  /** Fail the task if total collected test cases is below this count. */
  readonly minTests?: number;
  /** Fail the task if passed test cases is below this count. */
  readonly minPassed?: number;
  /** Fail the task if any skipped test case's skip message or body matches one of these regex patterns. */
  readonly forbidSkipPatterns?: readonly string[];
};

/** Each registered section's part, with any other section as an object. */
type Sections<S> = S & { readonly [section: string]: object | undefined };

/** Per-platform defaults declared on `@tasks`: a container image or non-container toolchain digest, plus default task sections. */
export type PlatformProfile = {
  /** The digest of the container image tasks on this platform run from. Mutually exclusive with `toolchain`. */
  readonly image?: `sha256:${string}`;
  /** The digest of a pinned non-container toolchain environment tasks on this platform run with. Mutually exclusive with `image`. */
  readonly toolchain?: `sha256:${string}`;
  /** Default task sections shallow-merged beneath task and family sections for this platform. */
  readonly sections?: Sections<TaskSections>;
};

/** The defaults of a schema's tasks, and each section's part of the file. */
export type TasksOptions = {
  /** The digest of the image a task runs from unless it names its own. The plan command ships in it. Mutually exclusive with `toolchain`. */
  readonly image?: `sha256:${string}`;
  /** The digest of a pinned non-container toolchain environment a task runs with unless it names its own. Mutually exclusive with `image`. */
  readonly toolchain?: `sha256:${string}`;
  /** The platform a task runs on unless it names its own, as `linux/amd64`. */
  readonly platform?: `${string}/${string}`;
  /** Per-platform default profiles keyed by platform string (such as `"linux/amd64"` or `"darwin/arm64"`). */
  readonly platforms?: { readonly [platform: `${string}/${string}`]: PlatformProfile };
  /** Each section's part that belongs to the file. */
  readonly sections?: Sections<FileSections>;
};

/** One unit of work. */
export type TaskOptions = {
  /** The task's name when it is not the class's in kebab case. */
  readonly name?: string;
  /** The command, an argument list. Nothing starts a shell: `["bash", "-c", "..."]` asks for one. */
  readonly run: readonly [string, ...string[]];
  /** What the task reads of the commit. A string is a path or a glob. */
  readonly inputs?: readonly Input[];
  /** The outputs of other tasks this one reads. Each enters this task's key by the other task's key, or by the output's content digest when the output declares `keyBy: "content"`. */
  readonly uses?: readonly Use[];
  /** The tasks that must pass before this one starts, and from which it reads nothing. It enters no key. */
  readonly after?: readonly TaskClass[];
  /** The named results the task declares. */
  readonly outputs?: readonly Output[];
  /** Test reports ingested and validated after the task runs. */
  readonly testReports?: readonly TestReport[];
  /** The service containers the task runs beside. */
  readonly services?: readonly Service[];
  /** The environment the command starts with. */
  readonly env?: { readonly [name: string]: string };
  /** The digest of the image this task runs from, in place of the file's. Mutually exclusive with `toolchain`. */
  readonly image?: `sha256:${string}`;
  /** The digest of a pinned non-container toolchain environment this task runs with, in place of the file's. Mutually exclusive with `image`. */
  readonly toolchain?: `sha256:${string}`;
  /** The platform this task runs on, in place of the file's. Mutually exclusive with `platforms`. */
  readonly platform?: `${string}/${string}`;
  /** The platforms this task expands over, producing `<task>-<os>-<arch>` tasks. Mutually exclusive with `platform`. */
  readonly platforms?: readonly [`${string}/${string}`, ...`${string}/${string}`[]];
  /** False for a task whose result its inputs do not decide: it has no key and is never reused. */
  readonly hermetic?: boolean;
  /** Each section's part that belongs to this task. */
  readonly sections?: Sections<TaskSections>;
};

/** Per-unit overrides for one expanded member of a task family. */
export type TaskFamilyUnitOverride = {
  /** Replacement command for this unit. May use `{unit}`, `{unit.dir}`, and `{unit.file}`. */
  readonly run?: readonly [string, ...string[]];
  /** Additional inputs appended for this unit. A string is a path or a glob. */
  readonly inputs?: readonly Input[];
  /** Additional outputs of tasks or task families appended for this unit. */
  readonly uses?: readonly FamilyUse[];
  /** Additional ordering edges appended for this unit. */
  readonly after?: readonly FamilyAfter[];
  /** Environment variables shallow-merged onto the family's `env`. Values may use `{unit}`, `{unit.dir}`, and `{unit.file}`. */
  readonly env?: { readonly [name: string]: string };
  /** Section overrides shallow-merged onto the family's `sections`. */
  readonly sections?: Sections<TaskSections>;
};

/**
 * Actions that the unit resolver can lower into commands. An extension
 * that adds a unit kind can declare its actions here alongside UnitKinds.
 */
export interface UnitActions {
  "go-module": "test" | "vet" | "lint" | "build-commands";
  "rust-crate": "test" | "nextest";
  "js-package": "test" | "build" | "typecheck" | "vitest";
}

type ActionKind = keyof UnitActions & keyof UnitKinds;
type FamilyAction = {
  readonly [K in ActionKind]: {
    readonly over: Extract<FamilyOver, { kind: K }>;
    readonly action: UnitActions[K];
    readonly run?: never;
  };
}[ActionKind];

type FamilyCommand = {
  readonly over: FamilyOver;
  /** The command, an argument list. May use `{unit}`, `{unit.dir}`, and `{unit.file}`. */
  readonly run: readonly [string, ...string[]];
  readonly action?: never;
};

/** A task family expands one explicit command or resolver action over discovered units. */
export type TaskFamilyOptions = (FamilyCommand | FamilyAction) & {
  /** The family's name when it is not the class's in kebab case. */
  readonly name?: string;
  /** Additional inputs read by every unit of the family. A string is a path or a glob. */
  readonly inputs?: readonly Input[];
  /** The outputs of other tasks or task families each unit reads. */
  readonly uses?: readonly FamilyUse[];
  /** The tasks or task families that must pass before each unit starts. */
  readonly after?: readonly FamilyAfter[];
  /** The named results each unit declares. Output paths may use `{unit}`, `{unit.dir}`, and `{unit.file}`. */
  readonly outputs?: readonly Output[];
  /** Test reports ingested and validated after each unit runs. Report paths may use `{unit}`, `{unit.dir}`, and `{unit.file}`. */
  readonly testReports?: readonly TestReport[];
  /** The service containers each unit runs beside. */
  readonly services?: readonly Service[];
  /** The environment each unit's command starts with. Values may use `{unit}`, `{unit.dir}`, and `{unit.file}`. */
  readonly env?: { readonly [name: string]: string };
  /** The digest of the image each unit runs from, in place of the file's. Mutually exclusive with `toolchain`. */
  readonly image?: `sha256:${string}`;
  /** The digest of a pinned non-container toolchain environment each unit runs with, in place of the file's. Mutually exclusive with `image`. */
  readonly toolchain?: `sha256:${string}`;
  /** The platform each unit runs on, in place of the file's. Mutually exclusive with `platforms`. */
  readonly platform?: `${string}/${string}`;
  /** The platforms each unit expands over, producing `<family>-<unit>-<os>-<arch>` tasks. Mutually exclusive with `platform`. */
  readonly platforms?: readonly [`${string}/${string}`, ...`${string}/${string}`[]];
  /** False for a family whose units' results their inputs do not decide. */
  readonly hermetic?: boolean;
  /** Each section's base part for every unit of the family. */
  readonly sections?: Sections<TaskSections>;
  /** Per-unit section overrides, shallow-merged onto `sections`, keyed by unit name. */
  readonly unitSections?: { readonly [unit: string]: Sections<TaskSections> };
  /** Per-unit overrides for `run`, `inputs`, `uses`, `after`, `env`, and `sections`, keyed by unit name. */
  readonly unitOverrides?: { readonly [unit: string]: TaskFamilyUnitOverride };
};

const noop: ClassDecorator = () => {};

/**
 * Declares the defaults of the schema's tasks and each section's part of
 * the file. A schema has at most one `@tasks` class.
 */
export function tasks(_options: TasksOptions): ClassDecorator {
  return noop;
}

/** Declares a task: one unit of work, a class of its own. */
export function task(_options: TaskOptions): ClassDecorator {
  return noop;
}

/** Declares a task family: one template expanded over discovered units, a class of its own. */
export function taskFamily(_options: TaskFamilyOptions): ClassDecorator {
  return noop;
}
