---
title: Tasks
description: Declare the work a commit of your repository needs in a Tasks service. Each task is a command with what it reads and what it writes. The build writes a task file a forge reads, and tasks plan gives every task an input key, so a forge runs only the work it has not already seen pass.
sidebar:
  order: 5.8
---

A Tasks service declares the work a commit of your repository needs: the
builds, the lints and the tests. Each task is a command with what it reads
and what it writes. From those declarations superschematic gives you three
things:

- a **task file**, generated JSON that is committed in the repository, so
  a forge reads the tasks of a commit and runs no compiler;
- an **input key** per task, a hash that names the work the task would do
  at a commit. Two runs with one key did the same work, so a forge that
  finds a trusted pass under a key does not run the task again;
- a **plan**, the tasks of a commit with their keys, in an order that runs
  each task after the tasks it depends on.

The core computes the task graph, the inputs, the key and the plan. When a
task runs, on which machine, within how long, and whose passes count are
your forge's questions. The core holds none of them: they go in a
[section](#sections-what-a-forge-owns) your forge registers.

`examples/acme-schematic` has a Tasks service, `shop-tasks`, a section,
and a test that runs its tasks across commits and reuses work by key.

## Declare the service

A Tasks service is a directory with a schema config, as every service is.
Its `outputs.tasks.install` is the path the task file is committed at,
from the repository root. The directory must exist. Its
`outputs.tasks.ci` names the CI the tasks run on, when a workflow is
[written from them](#run-the-tasks-on-github-actions).

```ts
// schemas/services/repo-tasks/schema.config.ts
import { defineConfig, SchemaKind } from "@superschematic/schema-config";

export default defineConfig({
  name: "repo-tasks",
  kind: SchemaKind.Tasks,
  outputs: { tasks: { install: "ci/tasks.json" } }
});
```

Nothing names a Tasks service, so it has no sentinel. A repository may
have several, each with an install path of its own.
`superschematic new service repo-tasks --kind Tasks` writes one with a
starter task.

## Declare the tasks

A task is an abstract class with `@task`, from `@superschematic/tasks`.
One class may carry `@tasks`, which gives the defaults of every task.

```ts
// schemas/services/repo-tasks/src/tasks.schema.ts
import { task, tasks } from "@superschematic/tasks";

@tasks({
  image: "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918",
  platform: "linux/amd64"
})
export abstract class Repo {}

@task({
  run: ["superschematic", "build-all", "schemas/services"],
  inputs: [{ kind: "schema", spec: { service: "shop-api" } }],
  outputs: [{ name: "generated", paths: ["schemas/dist"] }]
})
export abstract class SchemaBuild {}

@task({ run: ["golangci-lint", "run", "./..."], inputs: ["go", ".golangci.yml"] })
export abstract class Lint {}

@task({
  run: ["go", "test", "./..."],
  inputs: ["go", "go.mod", "go.sum"],
  uses: [{ task: SchemaBuild, output: "generated" }],
  after: [Lint]
})
export abstract class GoTest {}
```

A task's name is its class's in kebab case, `go-test` here, unless `name`
sets it. A class that a task names must be declared above it. The
declarations load from JSON and YAML too, and `format` converts between
the forms.

| Field | What it is | Enters the key |
| --- | --- | --- |
| `run` | The command, an argument list. Nothing starts a shell. A task that wants one says `["bash", "-c", "..."]`. | yes |
| `inputs` | What the task reads of the commit. A string is a path or a glob. | yes |
| `uses` | The outputs of other tasks this one reads. | yes, by the other task's key, or by the output's content digest when the output sets `keyBy: "content"` |
| `outputs` | The named results the task declares. | yes |
| `services` | The service containers the task runs beside, each by its image's digest. | yes |
| `env` | The environment the command starts with. | yes |
| `image` | The digest of the image the task runs from, in place of the default. Mutually exclusive with `toolchain`. | yes |
| `toolchain` | The digest of a pinned non-container toolchain environment the task runs with, in place of the default (for native runners without a container image). Mutually exclusive with `image`. | yes |
| `platform` | The platform the task runs on, as `linux/amd64`, in place of the default. Mutually exclusive with `platforms`. | yes |
| `platforms` | Multiple platforms (`["linux/amd64", "darwin/arm64"]`) to expand the task across as `<name>-<os>-<arch>`. Mutually exclusive with `platform`. | yes (per expanded platform) |
| `hermetic` | `false` for a task whose result its inputs do not decide. | yes |
| `after` | The tasks that must pass before this one starts. | no |
| `sections` | The task's part of each section. | no |

The fields above `after` are the **work fields**. They say what the work
is, so they are what the key covers; `platforms` enters as the `platform`
of each task it expands to. `after` orders the plan and `sections`
belongs to a forge, so a change to either changes no key.

An image is named by its digest, never by a tag: a tag names no bytes.
The build refuses a tag for `image` and for a service container.

### Multi-platform tasks and platform profiles

When a repository builds or tests across multiple targets (such as Linux
containers and native macOS runners), declare per-platform defaults on
`@tasks.platforms` and list `platforms` on `@task` or `@taskFamily`:

```ts
@tasks({
  image: "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918",
  platform: "linux/amd64",
  platforms: {
    "linux/amd64": { image: "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918" },
    "darwin/arm64": {
      toolchain: "sha256:1111111111111111111111111111111111111111111111111111111111111111",
      sections: { github: { runsOn: "macos-15" } }
    }
  }
})
export abstract class Repo {}

@task({
  run: ["build", "--target", "{platform}"],
  platforms: ["linux/amd64", "darwin/arm64"],
  outputs: [{ name: "bin", paths: ["dist/{platform.os}-{platform.arch}/app"] }]
})
export abstract class Build {}

@task({
  run: ["test", "{platform}"],
  platforms: ["linux/amd64", "darwin/arm64"],
  uses: [{ task: Build, output: "bin" }]
})
export abstract class Test {}

@task({
  run: ["codesign"],
  platform: "darwin/arm64",
  uses: [{ task: Build, output: "bin", platform: "darwin/arm64" }]
})
export abstract class MacSign {}
```

- **Expansion**: a multi-platform `@task` expands to `<name>-<os>-<arch>`
  (for example `build-darwin-arm64` and `build-linux-amd64`), and a
  multi-platform `@taskFamily` expands to `<family>-<unit>-<os>-<arch>`.
- **Environment precedence**: for each platform `p`, `image` and
  `toolchain` resolve in order: the task's or family's own `image` or
  `toolchain`, then `@tasks.platforms[p]`, then `@tasks` top-level
  defaults. Platform profile `sections` merge beneath task, family, and
  unit sections.
- **Placeholders**: `{platform}`, `{platform.os}`, and `{platform.arch}`
  expand in `run`, `env`, and `outputs[].paths` on multi-platform tasks
  and families.
- **Cross-platform wiring**: when both consumer and producer declare
  `platforms`, `uses` and `after` wire each platform to the matching
  platform by default. A single-platform consumer wires to all platforms
  of a multi-platform producer unless `platform` targets a single one
  (as `MacSign` does above).
- **Plan metadata**: expanded multi-platform tasks in `tasks plan` carry
  `sourceTask` (for expanded `@task` entries), `platform`, `image` or
  `toolchain`, `run`, `env`, and `outputs`. Single-platform plain tasks
  omit those fields.

## Two kinds of edge

A task depends on another in one of two ways, and they are two fields
because they mean two things.

| Edge | Meaning | Enters the key |
| --- | --- | --- |
| `uses: [{ task, output }]` | This task reads a named output of that task. | Yes: that task's key, or the output's content digest when the output sets `keyBy: "content"`. |
| `after: [task]` | This task starts only when that task passed. It reads nothing from it. | No. |

`GoTest` above reads the generated tree, so it uses `SchemaBuild`'s
output: by default, an edit to a schema changes `SchemaBuild`'s key and so
`GoTest`'s. When `SchemaBuild`'s output declares `keyBy: "content"`,
`GoTest`'s key follows the output's bytes instead, so a schema edit that
writes the same generated bytes still reuses `GoTest` (see
[Outputs](#outputs)). `GoTest` only follows `Lint`: an edit to
`.golangci.yml` changes `Lint`'s key and leaves `GoTest`'s as it was, so
a forge reuses the test pass it has.

Write `uses` for what a task reads and `after` for what it only waits
for. An `after` edge written as `uses` costs reuse and nothing else. A
`uses` edge written as `after` is unsound: the key would not cover what
the task read.

## Outputs

An output is a named result a task declares:

- `{ name, paths, keyBy? }`: the files the task writes at those paths,
  each a path or a glob from the repository root;
- `{ name, kind: "image", keyBy? }`: an image's digest;
- `{ name, kind: "value", keyBy? }`: a string.

`keyBy` controls how the output enters a downstream task's key:

- `"key"` (the default, omitted in the canonical `tasks.json`): by the
  producing task's input key, known before any task runs.
- `"content"`: by the digest of the output's produced bytes, resolved
  after the producing task runs or restores a cached pass. When a task
  reruns and writes the same bytes for a content-keyed output,
  downstream tasks keep their key and reuse their cached pass (early
  cutoff).

```ts
@task({
  run: ["superschematic", "build-all", "schemas/services"],
  inputs: [{ kind: "schema", spec: { service: "shop-api" } }],
  outputs: [{ name: "generated", paths: ["schemas/dist/types"], keyBy: "content" }]
})
export abstract class SchemaBuild {}
```

Rules for `keyBy`:

- `keyBy` is part of the `outputs` work field, so changing it changes
  the producing task's `workHash`.
- `keyBy: "content"` works on `paths`, `image` and `value` outputs, and
  is allowed on outputs that no task currently uses.
- `keyBy: "content"` is refused on `hermetic: false` tasks: a
  non-hermetic task's outputs belong to that run alone and are stored
  under no key, so no digest is trusted.

How a runner computes an output's content digest (also implemented by
`tasks.DigestPaths`, `tasks.DigestImage` and `tasks.DigestValue` in the
public `tasks` package):

- **`paths`**: SHA-256 (64 lowercase hex characters) over sorted lines
  `<mode> <path> <sha256>`, each ended by `\n`, where `<path>` is
  slash-separated from the repository root. A regular file gets mode
  `100755` when its user execute bit is set and `100644` otherwise, with
  the SHA-256 of its bytes. A symbolic link is never followed: it gets
  mode `120000` and the SHA-256 of its link target. Empty directories
  emit no entry. Special files (FIFOs, sockets, devices) and patterns
  that match no files are refused.
- **`image`**: surrounding whitespace trimmed and validated as
  `sha256:<64 hex>`, used as that digest directly.
- **`value`**: lowercase hex SHA-256 of the value's UTF-8 bytes, without
  a trailing newline.

Keep content-keyed `paths` outputs on clean subtrees. `build-all` writes
`<output-root>/.build-stamps/<service>`, holding each service's
build input hash, which changes whenever any schema input changes even
when generated files are byte-for-byte identical. Point a content-keyed
`paths` output at the generated subdirectories downstream tasks read
(such as `schemas/dist/types` or `schemas/dist/orm`), or remove
`.build-stamps` before the task exits, so input stamps do not defeat
early cutoff.

What an output means to a runner:

- On a trusted pass, the runner stores each declared output under the
  task's name and key, together with the content digest of each
  `keyBy: "content"` output.
- A task that uses an output gets the bytes stored under the upstream
  task's key, put in place before its command starts, whether the
  upstream task ran in this run or was reused. When an output sets
  `keyBy: "content"`, the runner completes the downstream task's key
  from that digest before deciding whether to run it or reuse a pass.

So a key that covers an upstream key or content digest is sound: the
task read exactly what its key names. A cache, such as a compiler's, is
not an output. A task must give the same result with it and without it.

## Inputs and resolvers

A task names its inputs by kind. A **resolver** turns an input into
tracked files of the commit. The core has two, `path` and `schema`, and
the installed binary links four more, one per
[unit of a toolchain](#a-go-module-a-rust-crate-a-js-package-an-image).

**`path`** covers tracked files by path or glob. A string is short for
it:

```ts
inputs: ["go", "docs/**/*.md", { kind: "path", spec: { paths: ["scripts"], exclude: ["**/*.md"] } }]
```

A path that names a directory covers every file under it. `*`, `?` and
`[...]` match within one segment, and `**` stands for any number of
directories. A path with no wildcard that covers no tracked file fails
the plan: it is a slip, or a file a task writes, which a task reads
through `uses`.

**`schema`** covers a schema service, by its handle or its name:

```ts
import { ShopApi } from "@acme/shop-api";

inputs: [{ kind: "schema", spec: { service: ShopApi } }, { kind: "schema", spec: { service: "shop-db" } }]
```

A handle is the service's sentinel, imported from its package, so a
wrong name fails in the editor. The task file holds the name either way,
and the import names the service without reading any type of it.

It resolves to a static set that holds everything a build of the service
may read of the commit:

- the service's own directory;
- the directory of every service of its schemas root that it names, and
  of every service those name in turn. Comments are stripped before
  anything is read: `//` and `/* */` in TypeScript, JavaScript, JSONC and
  `tsconfig*.json` files (keeping strings, template literals, regex
  literals and start-of-line `///` triple-slash directives), and `#` in
  YAML files outside quoted strings and block scalars. A service then
  names another in two ways:
  - in a TypeScript or JavaScript file, by a module specifier: an
    `import ... from`, a side-effect `import`, an `export ... from`, a
    dynamic `import()`, a `require()` or `require.resolve()`, or a
    `/// <reference path|types="..." />` directive. A specifier names a
    service when it is that service's `package.json` name, or
    `<npm_scope>/<service>` with the naming file's `npm_scope`, or a path
    under one of them; when it is a relative path that resolves into the
    service's directory; or when a `compilerOptions.paths` alias maps it
    there. An inline `service({ name: "..." })` call names that service
    too. A string literal anywhere else, such as an enum value `"api"` or
    an `outputs: { api: ... }` key, names nothing;
  - in a manifest or a data-form schema file (`package.json`,
    `tsconfig*.json`, `schema.config.{json,yaml,yml}`,
    `*.schema.{json,yaml,yml}` and `*.behavior.{json,yaml,yml}`), by the
    other's directory name or package name as a whole word.

  TypeScript and JavaScript test files (`*.test.*`, `*.spec.*`), Markdown
  (`.md`, `.mdx`) and every other file, such as a `fixtures/*.json`, name
  no service, and stay in their owning service's own paths;
- root-level workspace configuration files of the schemas root
  (`package.json`, lockfiles, `pnpm-workspace.yaml`, `.npmrc`,
  `tsconfig*.json`, and any file a root `tsconfig*.json` extends),
  project `behaviors` and `[tasks.sections]` schema files declared in
  `superschematic.toml`, plus any non-service file under the schemas root
  that a reached service (or a referenced shared file) imports by
  relative path, `tsconfig` `paths` alias, or package name. Unreferenced
  sibling directories (such as seed data, fixtures, or docs) and
  unrelated root files are not included. A relative reference that
  resolves to the schemas root itself, such as `../..` from a service's
  directory, takes in nothing: it does not stand for every file under
  the root;
- what the naming file says, and not its bytes: the keys a build of
  the service reads, or the whole file;
- each file the naming file's `[cache] inputs` lists.

Pass optional `exclude` path or glob patterns on the `schema` input spec
(or on a `@taskFamily` `over.spec`) to omit specific paths from the
resolved set. `tasks inputs` checks excluded paths against what the last
build read, so excluding a file a build reads fails verification.

The naming file is read by value: its tables and keys, in one order.
A comment, the layout and the order of its keys are no part of the
input, and neither is `[deps]`, which says where `build-all` copies the
dependency graph and nothing of what a service generates. A root with
no naming file says what an empty one does.

An input holds the keys of the naming file a build of its service
reads, when the binary that plans can bound them, and the whole file
when it cannot. A key is a top-level key or table, such as
`go_module_root` or `[paths]`. The binary bounds them by the kind of the
service:

- every build reads `auth_provider`, `authoring_packages`, `behaviors`,
  `package_aliases`, every `[extension.<name>]` table and `[tasks]`;
- a kind adds the keys its own code reads (`KindSpec.NamingKeys`), and
  what loading the services it reaches reads. Every core kind bounds
  them:

  | Kind | Keys it adds |
  |------|--------------|
  | Tasks, Bucket | none |
  | Site | `formulas_npm_package`, `http_runtime_npm_package`, `implementation_paths`, `npm_scope`, `[paths]`, `rules_npm_package`, `scalar_npm_package` and `versiongraph_npm_package` |
  | DB, General, MemoryStore | every key but `[cache]`, `[deps]` and the keys only an API's own outputs read: `[go_api]`, `[rust_api]`, `model_input_schema_budget`, `tool_any_json_null`, `python_sdk_module_prefix` and `python_sdk_module_suffix` |
  | API, Stack | every key but `[cache]` and `[deps]` |

  A kind registered by an extension that declares no keys holds the
  whole file. A key the naming file gains in a later release is read by
  the kinds that read every key but some, until they say otherwise;
- an extension whose code runs in a build of the kind, such as a task
  section with a `Verify`, adds the keys it says it reads
  ([`NamingKeys`](/superschematic/extending/write-an-extension/#the-extension-type)).
  One that says nothing may read any key, and the input holds the whole
  file. The Topcoat extension says it reads `[paths]`,
  `rust_crate_prefix` and `scalar_rust_crate`, which a build of an API
  reads already, so a binary that links it bounds every kind as the core
  binary does.

The kind is read from the service config's text, as a literal:
`kind: SchemaKind.Tasks`, `kind: "Tasks"`, or in YAML `kind: Tasks`. A
config whose text does not settle it, because it spreads another value
into the config, writes the kind as a name or an expression, or has the
word `kind` anywhere else, holds the whole file. So does a naming file
the binary refuses, which fails every build. An edit to a key no build
of a Tasks service reads, such as `[paths]` or `go_module_root`, changes
no schema input of a Tasks service, and so no key of the task that
checks the task file. An edit to `[go_api]` changes the schema inputs of
APIs and stacks, and of no DB, General, MemoryStore, Site, Bucket or
Tasks service.

The build cache keys a service on the same keys (`build-all`): an edit
to a key a build of its kind leaves out keeps its entry, and the files
`[cache] inputs` lists enter every key.

It leaves out what a build writes and a tool keeps, wherever it sits
under the root: the directories named `dist`, `node_modules`, `bin`,
`target`, `.venv`, `__pycache__`, `.pytest_cache` and `.ruff_cache`, and
the copy of the dependency graph the naming file's `[deps] copy` names.
They are the names the build cache leaves out of a service's digest, so
a file in one cannot change what a service generates. A lockfile
committed under the output root is one: a build of the generated
workspace reads it, and a build of the schemas does not. Name it as a
`path` input of the task that installs from it.

The set is found from tracked text alone, with no schema loaded. It is
wider than what one build reads and never narrower by design. Give
`root` when the repository has two schemas roots with a service of that
name. [Measure it](#measure-a-schema-inputs-reach) on your own history.

A resolver runs before anything is generated: the plan comes first, and
the output root is not tracked. So every resolver follows four rules.
An extension that [registers one](/superschematic/extending/write-an-extension/#task-resolvers-and-sections)
follows them too.

- It reads tracked files only, as the commit holds them.
- It runs no build tool and starts no process. A Cargo resolver parses
  `Cargo.toml` files; it does not run `cargo metadata`, which fails when
  a path dependency has not been generated yet.
- It uses no network and executes nothing the tree holds.
- It reads at most 1 MiB of one file.

`tasks plan --sandbox` [holds the process to these rules](#the-sandbox)
while it resolves.

When a manifest names a path that no tracked file holds, such as a
workspace member a build writes, the resolver reports it. The plan then
requires the task to use an output that covers the path, and fails with
the path, the manifest and the edge to add when it does not.

### A Go module, a Rust crate, a JS package, an image

The official `resolvers` extension, which the installed binary links,
resolves the common units of a repository. Each is named by the
directory of its manifest, from the repository root, `.` for the root
itself.

```ts
inputs: [
  { kind: "go-module", spec: { dir: "go/shop-api" } },
  { kind: "rust-crate", spec: { dir: "crates/shop" } },
  { kind: "js-package", spec: { dir: "web/shop" } },
  { kind: "js-package", spec: { dir: "typescript/shop-cart", workspace: "schemas/dist" } },
  { kind: "image", spec: { dockerfile: "docker/api.Dockerfile", context: "." } }
]
```

| Kind | Resolves to |
| --- | --- |
| `go-module` | the module's files, without the modules nested in it; each module a `replace` of its `go.mod` points at by a path; the `go.work` above it, and each module that workspace uses that the module requires; untracked files or patterns named by `//go:embed` directives in the module's Go source files |
| `rust-crate` | the crate's files, without the crates nested in it; each crate its dependency tables name by a path, `workspace = true` read from the workspace's own table; each crate a `[patch]` points at; the workspace's `Cargo.toml`, `Cargo.lock`, and sibling members' `Cargo.toml` manifests (reporting untracked member path dependencies and missing literal workspace members without pulling sibling source trees); the `.cargo/config.toml` and `rust-toolchain.toml` above it. A workspace's directory is every member |
| `js-package` | the package's files, without the workspace members nested in it; each member of its workspace it depends on by name; each package it names by `file:`, `link:` or `portal:`; the workspace root's `package.json`, lockfiles and package manager configuration; each tsconfig it extends by a path; each project its tsconfigs reference; each local target declared in `compilerOptions.paths` (resolved against `compilerOptions.baseUrl` or the declaring tsconfig's directory) |
| `image` | the Dockerfile and its ignore file; each file of the context a `COPY` or an `ADD` names; each file a `RUN --mount=type=bind` mounts; less what the ignore file leaves out. The context is the Dockerfile's directory unless `context` names one |

Each follows a unit to the units it names, and those in turn. Each
parses manifests and runs nothing: no `go list`, no `cargo metadata`, no
install.

`rust-crate` reads a workspace's `Cargo.lock`, its `[patch]` and
`[replace]` tables and its other members' manifests for the crate's own
workspace alone. A path dependency that lies in another workspace brings
that workspace's `Cargo.toml`, for what the dependency inherits from it,
and none of that workspace's members.

Rust can also read generated files directly. The resolver checks tracked
Rust sources of the selected crate and its dependencies for file-relative
literals in `#[path = "..."]`, `include!`, `include_str!` and
`include_bytes!`. It recognizes paths into `dist/` under a root with a
tracked `superschematic.toml`. For example, a crate can embed a generated
SQL projection with `include_str!` even when the database has no Rust
package. The task needs an output that covers the file. A tracked file
instead enters the task's inputs. The resolver checks all configurations
and uses the tree's per-file read limit. Declare other reads separately,
including computed paths, escaped paths and files a build script opens.

A `js-package`'s workspace root is the one `workspace` names, or else the
nearest directory, its own or one above, whose `package.json` has
`workspaces` or that holds a `pnpm-workspace.yaml`. A `package.json` whose
`workspaces` all lie outside its directory, with no lockfile beside it, is
a root only when `workspace` names it. A
[generated site](/superschematic/guides/static-sites/#add-a-dependency-or-a-shadcn-component)
lists packages that way so that `bun add` works in it. Its root is
`schemas/dist`: name that in `workspace`.

A manifest often names something a build writes: a `replace` to a
generated Go module, a path dependency on a generated crate, a `COPY` of
a binary. The resolver reports it, and the plan requires the task to
use the output that covers it:

```ts
@task({
  run: ["go", "test", "./..."],
  inputs: [{ kind: "go-module", spec: { dir: "go/shop-api" } }],
  uses: [{ task: SchemaBuild, output: "generated" }]
})
export abstract class GoTest {}
```

Without the `uses`, the plan fails and names the edge to add:

```
task go-test: go/shop-api/go.mod names schemas/dist/orm/shop-db, which no
tracked file of the commit holds. Output generated of task schema-build
covers it: add `uses: [{ task: schema-build, output: "generated" }]`
```

Sometimes no one output covers the path. An image may `COPY` a whole
directory that several tasks write into, each its own part. Then the task
must use every output that may write under that directory. An output the
task does not use could change what the task reads and leave its key the
same. The plan names each output that is missing:

```
task e2e: Dockerfile names schemas/dist, which no tracked file of the
commit holds. Outputs of 2 tasks write under it, and the task must use
each: add `uses: [{ task: docs-build, output: "site" }]`, so the key
covers what wrote it
```

Six cases need a word:

- **A JS dependency on a generated package.** A workspace often lists a
  directory a build writes, as `schemas/dist/types/typescript/*`. A
  dependency whose version is `workspace:` or `*`, and whose name no
  tracked member has, may be one of those packages, and the workspace's
  lockfile says which. The resolver reads `bun.lock`,
  `package-lock.json`, `npm-shrinkwrap.json`, `pnpm-lock.yaml` and
  `yarn.lock`. A name the lockfile resolves to a directory of the
  workspace is that directory, reported as generated when the commit
  does not hold it. A name it resolves to a version of the registry is
  the registry's. A name it does not resolve, and a workspace with no
  lockfile the resolver reads, fall back to a wider rule: the directory
  of each member pattern that names no tracked package is reported as
  generated. Yarn 1's lockfile holds no member, so it settles the
  registry's names and leaves a member's to the wider rule. bun's binary
  `bun.lockb` is not read: its format is bun's own and unwritten, and
  `bun install --save-text-lockfile` writes `bun.lock` in its place.
- **A JS workspace whose root is not above the package.** A workspace
  is found at or above a package. A generator that owns an output root
  writes the workspace's root there and lists the project's packages as
  `../` members, so the root is not above them, and the commit may not
  hold it at all. `workspace` names the root's directory. A root the
  commit holds is read as any other. A root it does not hold is
  reported as generated, so the task uses the output that writes it,
  and the lockfile the project commits beside it says what the manifest
  would: a member the commit holds is taken as a package, and one it
  does not hold is reported at its directory. With no lockfile the
  resolver reads, a `workspace:` dependency is refused, since nothing
  tracked says where a member is.
- **A tsconfig's project references.** A referenced directory that
  holds a `package.json` is taken as a package, with what it depends on.
  Any other is taken with the files under it. One the commit does not
  hold is reported as generated.
- **An ignore file.** The image resolver applies the Dockerfile's own
  `<Dockerfile>.dockerignore` when the commit holds one, and the
  context's `.dockerignore` otherwise, as BuildKit chooses. Its lines
  are read as Docker reads them: a pattern from the context's root, a
  matched directory with all under it, `**` across directories, and `!`
  to take files back in, the last matching line deciding. The
  Dockerfile and both ignore files stay in the set whatever the lines
  say.
- **A source with a variable.** `COPY ${DIR} /app` cannot be read from
  the Dockerfile, so the whole context is taken, less what the ignore
  file leaves out.
- **Other tracked files a unit reads outside its directory** need a
  `path` input when the resolver cannot discover them. For example,
  declare `../../x` if a Rust source embeds it and it lives outside a
  schema's `dist` directory.

A resolver's set is wider than what one build reads and never narrower
by design. A `COPY --from` another stage, an `ADD` of a URL and a base
image are not the commit's.

## Task families

When a repository holds many units of one kind (many Go modules, Rust
crates, JS packages, Dockerfiles or schema services), writing a separate
`@task` class for each goes stale whenever a unit is added or removed.
A **task family** (`@taskFamily`, from `@superschematic/tasks`,
[#936](https://github.com/parable-work/superschematic/issues/936))
declares one template that `tasks plan` expands into one concrete task
per discovered unit at a commit.

```ts
import { task, taskFamily, tasks } from "@superschematic/tasks";

@tasks({
  image: "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918",
  platform: "linux/amd64",
  sections: { forge: { tiers: [{ name: "pr", budgetSeconds: 180 }] } }
})
export abstract class Repo {}

@taskFamily({
  over: { kind: "schema", exclude: ["schemas/services/repo-tasks"] },
  run: ["superschematic", "build", "{unit.dir}"],
  outputs: [{ name: "generated", paths: ["schemas/dist/{unit}"], keyBy: "content" }],
  sections: { forge: { tier: "pr" } }
})
export abstract class SchemaBuild {}

@taskFamily({
  over: { kind: "go-module", spec: { dir: "go" }, holds: "**/*_test.go" },
  action: "vet",
  uses: [{ family: SchemaBuild, output: "generated", by: "covering" }],
  sections: { forge: { tier: "pr" } }
})
export abstract class GoLint {}

@taskFamily({
  over: { kind: "go-module", spec: { dir: "go" } },
  action: "test",
  env: { MODULE_DIR: "{unit.dir}" },
  uses: [{ family: SchemaBuild, output: "generated", by: "covering" }],
  after: [{ family: GoLint, by: "unit", optional: true }],
  sections: { forge: { tier: "pr" } },
  unitSections: {
    api: { forge: { timeoutSeconds: 120 } }
  }
})
export abstract class GoTest {}
```

A family's name is its class's in kebab case (`go-test` above) unless
`name` sets it. Tasks and task families share one namespace, so a task
and a family cannot take the same name. A family takes the same work
fields as `@task` (`run`, `inputs`, `uses`, `after`, `outputs`,
`services`, `env`, `image`, `toolchain`, `platform`, `platforms`,
`hermetic`), plus `over`, `unitSections` and `unitOverrides`. In TypeScript, a family can also name an `action` in place of `run`.

| Field | What it is |
| --- | --- |
| `over` | Required. `{ kind, spec?, include?, exclude?, holds?, name?, allowEmpty? }`: the unit resolver, its discovery spec, filters, naming mode and empty-set policy |
| `run` | Explicit command argument list. Supports `{unit}`, `{unit.dir}` and `{unit.file}` |
| `action` | [Resolver action](#resolver-actions) for this `over.kind`. Supply exactly one of `run` and `action` |
| `inputs` | Additional inputs read by every unit, beside each unit's own discovered input |
| `uses` | Outputs of tasks or families each unit reads (whole-family, `by: "unit"` with optional `optional: true`, `by: "covering"` or `by: "package"`) |
| `after` | Tasks or families that must pass before each unit starts (whole-family, or `by: "unit"` with optional `optional: true`) |
| `outputs` | Named results each unit declares (`paths`, `image` or `value`, with optional `keyBy`). `paths` patterns support `{unit}`, `{unit.dir}` and `{unit.file}` |
| `services` | Service containers each unit runs beside, by image digest |
| `env` | Environment variables each unit starts with. Values support `{unit}`, `{unit.dir}` and `{unit.file}` |
| `image`, `toolchain`, `platform`, `platforms`, `hermetic` | Same as `@task`; `hermetic` defaults to `true`. A family with `platforms` expands to `<family>-<unit>-<os>-<arch>` |
| `sections` | Base section values for every unit of the family |
| `unitSections` | Per-unit section overrides keyed by normalized unit name, shallow-merged onto `sections` |
| `unitOverrides` | Per-unit overrides keyed by normalized unit name: `{ run?, inputs?, uses?, after?, env?, sections? }` |

### Resolver actions

An action tells the unit resolver which work to do. The compiler writes the
command, extra inputs and outputs into the same task file as an explicit
family. The planner still discovers the units and their dependencies from
the commit. Existing runners can execute the result.

For example, this family finds modules under `services` that contain Go
commands. The build writes executables to the module's `bin/` directory.
The packaging task waits for the content digest of each `bin` output.

```ts
@taskFamily({
  over: { kind: "go-module", spec: { dir: "services" }, holds: "cmd/**/*.go" },
  action: "build-commands",
  uses: [{ family: SchemaBuild, output: "generated", by: "covering" }]
})
export abstract class Build {}

@task({
  run: ["tools/package"],
  uses: [{ family: Build, output: "bin" }]
})
export abstract class Package {}
```

The official `resolvers` extension supplies these actions.

| Unit kind | Action | What each unit runs |
| --- | --- | --- |
| `go-module` | `test`, `vet` | `go test ./...` or `go vet ./...` in the module |
| `go-module` | `lint` | `golangci-lint run --allow-parallel-runners ./...` in the module. Includes tracked `.golangci.*` files |
| `go-module` | `build-commands` | `go build -trimpath -buildvcs=false -o bin/ ./cmd/...` in the module. Declares the content-keyed `bin` output |
| `rust-crate` | `test`, `nextest` | `cargo test` or `cargo nextest run` with `--locked --manifest-path {unit.file} --all-targets`. Nextest accepts an empty suite and includes tracked `.config/nextest.toml` files |
| `js-package` | `test`, `build` | The package's `test` or `build` script through `bun run` |
| `js-package` | `typecheck`, `vitest` | `tsc --noEmit` or `vitest run` through `bun x --no-install`. Vitest includes tracked `vite.config.*`, `vitest.config.*` and `vitest.workspace.*` files |

The config patterns cover the repository, including shared configs outside
the unit directory. Declare any other inputs, generated outputs and setup
dependencies that the project needs. Provide the tools in the pinned image
or toolchain. Go lint, TypeScript and Vitest need `env -C`. Make sure the
local JS binaries are installed. Cargo follows the manifest's default
selection, including `default-members` for a workspace root package.

The compiler rejects unknown actions and duplicate outputs. A
`unitOverrides` command replaces the action's command for that unit and
keeps its inputs and outputs. Use an explicit command for custom flags,
profiles or fixtures. The IR, JSON and YAML forms store the expanded
command. Formatting from the IR therefore writes `run`.

An extension can supply `Actions` on its `registry.TaskResolverSpec` and
augment `UnitActions` alongside `UnitKinds` in `@superschematic/tasks`.
The compiler must link that extension before it can compile those actions.

### Unit discovery

A task resolver opts into task family discovery by setting `Units` and
optional `UnitsSpec` on `registry.TaskResolverSpec` (an extension
registering `UnitsSpec` without `Units` is refused). `Units` follows the
same four purity rules as `Resolve`: tracked files only, no build tool
or subprocess, no network, and at most 1 MiB per file.

Both core resolvers and all four resolvers in the official `resolvers`
extension discover units:

| `over.kind` | `over.spec` | Discovers | Manifest name |
| --- | --- | --- | --- |
| `path` | `{ paths, marker, exclude? }` (required) | Every directory holding a tracked file named `marker` (single filename, no slash or wildcard) covered by `paths` and not `exclude`. Each unit's own input covers its directory less nested marker directories | none |
| `schema` | `{ root? }` (optional) | Every schema service (`services/<name>/schema.config.{ts,json,yaml}`) of the schemas root (`root` required when a repository has several) | service name |
| `go-module` | `{ dir? }` (optional, default `.`) | One unit per tracked `go.mod` under `dir`, skipping `node_modules` and `.git` | none |
| `rust-crate` | `{ dir? }` (optional, default `.`) | When `dir` holds a `[workspace]` `Cargo.toml`, its tracked members (less `exclude`) plus `dir` if it also has `[package]`; otherwise every tracked `Cargo.toml` with `[package]` under `dir` | `package.name` |
| `js-package` | `{ dir?, workspace? }` (optional, `dir` default `.`) | When `dir` declares a workspace (`pnpm-workspace.yaml` or `package.json` `workspaces`), its tracked member packages; otherwise every tracked `package.json` under `dir`, skipping `node_modules` and `.git`. A `package.json` whose `workspaces` all lie outside `dir`, with no lockfile beside it, declares one only when `workspace` names `dir`. `workspace` is passed through to each unit's input spec | `package.json` `name` |
| `image` | `{ paths, context? }` (required) | One file-based unit per tracked Dockerfile matching `paths`, skipping `*.dockerignore`. `context` is passed through to each unit's input spec | none (file-based) |

Each expanded member receives its unit's discovered input
(`{ kind: over.kind, spec: unitSpec }`) together with any shared
`inputs` declared on the family.

### Filtering and naming

`over` filters discovered units in order:

- **`include`**: keep only units whose target path matches at least one
  pattern (the unit's directory, or its file path for file-based units
  such as `image`). Matching is exact per segment (`a/b` matches only
  `a/b`, not `a/b/c`; write `a/b/**` to match a directory and nested units
  beneath it, or `.` to match the root unit alone).
- **`exclude`**: drop units whose target path matches any pattern, using
  the same exact segment matching (`a/b` drops only `a/b`; `a/b/**` drops
  `a/b` and nested units beneath it; `.` drops only the root unit).
- **`holds`**: a pattern or list of patterns (relative to the unit's
  directory). Keep only units that hold at least one matching tracked
  file among their own files, excluding files inside nested units. For
  example, `holds: "**/*_test.go"` selects only Go modules that contain
  their own test files, not modules that merely enclose a nested module
  with tests.
- **`allowEmpty`**: defaults to `false`. A family that expands to zero
  units fails `tasks plan` and `tasks units` unless `allowEmpty: true`
  is set.

Unit names follow these rules:

- **Source (`over.name`)**: by default, a unit with a manifest name
  (`schema`, `rust-crate`, `js-package`) takes that name; a file-based
  unit (`image`) derives its name from its Dockerfile path relative to
  the pattern's literal prefix (`docker/api.Dockerfile` and
  `docker/Dockerfile.api` both become `api`, and `services/api/Dockerfile`
  becomes `services-api`, while a root `Dockerfile` with no directory is
  refused); any other unit (`go-module`, `path`) takes its directory
  path relative to the discovery root. Set `name: "manifest"` to require
  a manifest name (refused when absent), or `name: "dir"` to force
  directory-based naming (refused on the root directory `.`).
- **Normalization**: a leading `@scope/` prefix is stripped
  (`@acme/web_app` becomes `web-app`), `/` and `_` become `-`, and
  leading or trailing `-` are trimmed. The result must match lowercase
  words joined by hyphens.
- **Member task name**: `<family>-<unit>` (for example, `go-test-api`).
- **Collisions**: duplicate normalized unit names within one family, or
  an expanded `<family>-<unit>` colliding with a declared task, a
  declared family or another family's expanded member, are refused.

### Placeholders

A family may use three placeholders in `run` arguments, `env` values and
`outputs[].paths`:

- `{unit}`: the normalized unit name;
- `{unit.dir}`: the unit's directory from the repository root (`.` for
  the root);
- `{unit.file}`: the unit's manifest or Dockerfile path from the
  repository root (refused if the unit has no file).

Placeholders are not expanded in `inputs`, `uses`, `after`, `sections`
or `unitSections`. In `run`, shell parameter expansions such as `${VAR}`
are left untouched; any unknown `{ident}` placeholder is refused at both
`check` and plan time. Expanded output paths are cleaned and checked as
valid repository-relative paths or globs.

### Edges across families

Tasks and families can depend on a task family in four ways.

| Form | Valid on | Meaning |
| --- | --- | --- |
| `{ family: F, output: "o" }` / `after: [F]` | `@task`, `@taskFamily` | **Whole family**: depends on every expanded member of `F` |
| `{ family: F, output: "o", by: "unit", optional? }` / `after: [{ family: F, by: "unit", optional? }]` | `@taskFamily` | **Per unit**: member `<self>-<u>` depends only on `<F>-<u>`. Fails at plan time if `F` has no unit `<u>`, unless `optional: true` |
| `{ family: F, output: "o", by: "covering" }` | `@task`, `@taskFamily` (`uses` only) | **By covering (family)**: resolves the consumer's inputs first and wires `uses` only to the member(s) of `F` whose `paths` output covers a generated path reported by the consumer's manifests. Fails if multiple members cover the same generated path |
| `{ family: F, output: "o", by: "package" }` | `@task`, `@taskFamily` (`uses` only) | [Generated packages](#generated-packages) from a schema family, with one content digest per package |
| `{ task: T, output: "o", by: "covering" }` | `@task`, `@taskFamily` (`uses` only) | **By covering (single task)**: resolves the consumer's inputs first and wires `uses` to `T` only when `T`'s `paths` output covers a generated path reported by the consumer's manifests |

`by: "covering"` requires an output of kind `paths` and works with
`keyBy: "content"`: in the example above, if `go/api/go.mod` has a
`replace` pointing at `schemas/dist/shop-db` while `go/worker/go.mod`
uses no generated schema, `go-test-api` is wired only to
`schema-build-shop-db.generated` (pending on its content digest) and
`go-test-worker` gets no edge and a ready key. When `by: "covering"`
targets a `schema` family, it also includes transitive schema service
dependencies of each matched unit (on the matching platform) so
generated packages that import other untracked generated schema packages
receive their full dependency closure.

### Generated packages

To preview package inputs before changing the schema, compare two plans
of the same commit. Use the same CLI for both plans.

```sh
superschematic tasks plan HEAD --file ci/tasks.json > normal.json
superschematic tasks plan HEAD --file ci/tasks.json --package-inputs=go-module,rust-crate > preview.json
```

`--package-inputs` names the resolver kinds in the consuming families'
`over` clauses. It switches their `by: "covering"` references to
`by: "package"` in memory, including per-unit overrides. Only references
to content-keyed paths from schema families qualify. Standalone tasks
keep their original inputs. With `--base`, the preview applies to both
revisions. Each requested kind must have an eligible reference in the
head revision.

Use the preview for local comparisons only. The JSON describes an
experiment that differs from the committed task file. Do not use it to
authorize a pass. The CLI refuses `--keys`, `--pre-keys` and `--matrix`
in a preview. Restore the planned outputs into a clean checkout and run
the consuming commands to check for undeclared file reads.

Use `by: "package"` for consumers that read only generated packages named
by their manifests and the dependencies of those packages. The producer
must be a `schema` family with a `paths` output keyed by content. For
example, a single build can produce SDKs and types in several languages.

```ts
@taskFamily({
  over: { kind: "schema", spec: { root: "schemas" } },
  run: ["superschematic", "build", "{unit.dir}", "--out", "schemas/dist"],
  outputs: [{
    name: "generated", keyBy: "content",
    paths: ["schemas/dist/sdk/*/{unit}", "schemas/dist/types/*/{unit}"]
  }]
})
export abstract class SchemaBuild {}

@taskFamily({
  over: { kind: "go-module", include: ["go/*"] },
  run: ["go", "test", "./{unit.dir}/..."],
  uses: [{ family: SchemaBuild, output: "generated", by: "package" }]
})
export abstract class GoTest {}
```

Set [`[deps] copy`](/superschematic/reference/naming/#depscopy) in
`schemas/superschematic.toml` to a tracked file such as
`schemas/deps.gen.json`. Run `build-all` and commit the graph. Keep a CI
check that regenerates the graph and fails on a difference. The planner
reads the committed graph and cannot detect a missing dependency in a
stale copy. It never reads generated manifests from the checkout.

When a module names `schemas/dist/sdk/go/orders`, the plan follows the
graph from the Go SDK through its Go types and their dependencies.
The runner stores each selected package directory under a separate
content digest. An edit to the Rust types alone leaves the Go test key
unchanged. A change to a transitive Go type changes the test key even
when the SDK files did not change.

Cargo loads manifests for other members of the workspace before it
compiles a selected crate. For a generated Rust types, SDK or API library
reached only through those sibling manifests, the planner selects
`Cargo.toml` and `src/lib.rs` together. Cargo uses the entry point to
discover a library target. These two files have their own content digest
and an output name such as `generated-rust-orders-types-manifest`.
A change to another module in that library leaves the selected crate's
key unchanged.

If any input needs the library for compilation, the planner selects its
full directory and all its generated package dependencies. This rule
also applies to transitive dependencies. Extension packages keep their
full directories. Use a workspace input for commands that compile every
member. Keep whole outputs for commands that inspect sibling sources
or metadata such as an automatically discovered README.

The original output stays available to other readers. A package output
uses the original name, language and package ID, for example
`generated-go-orders-sdk`. For names over 200 bytes or outside the task
name alphabet, the planner uses a digest of the original output name
and package key, including the manifest suffix when present.
Each extra output costs an archive and digest.

A Rust `include_str!` or `include_bytes!` can read data outside any
package, such as SQL projections. The planner groups those files by
producer. Tasks that read the same set share a content digest. The
output name starts with `files-` and includes a digest of the original
output name and sorted paths. A task that also needs a compiled package
from the same producer keeps that package.

For other paths outside the package graph, such as a generated module
loaded with `#[path]`, the service and its schema dependencies keep their
whole outputs. Unrelated services can still supply individual packages.
The planner also keeps whole outputs for schema dependencies that have
no selection in the graph. A missing graph, conflicting output name or
package dependency without a matching producer fails planning.

Keep whole outputs for readers that also open other files in a service,
such as deployment manifests. Declare tracked runtime providers as inputs.
Update the planner and task-file readers before enabling this option.
The plan contains ordinary concrete outputs and uses.

### Per-unit overrides

`unitOverrides` specializes individual units without excluding them from
the family and redeclaring standalone `@task` classes. Keys are
normalized unit names, and each entry holds optional `run`, `inputs`,
`uses`, `after`, `env`, and `sections`:

- `run` replaces the family's `run` (supporting `{unit}`, `{unit.dir}`,
  and `{unit.file}`);
- `inputs`, `uses`, and `after` append to the family's lists;
- `env` shallow-merges onto the family's `env` (supporting placeholders);
- `sections` shallow-merges per section onto the family's `sections`
  (equivalent to `unitSections`; specifying sections for the same unit in
  both `unitSections` and `unitOverrides` is refused).

`unitSections` remains supported for section-only overrides:

```ts
@taskFamily({
  over: { kind: "go-module", spec: { dir: "go" } },
  run: ["go", "test", "./..."],
  sections: { github: { runsOn: "ubuntu-latest", timeoutMinutes: 15 } },
  unitOverrides: {
    api: {
      inputs: ["fixtures/catalog"],
      sections: { github: { runsOn: "ubuntu-latest-8-cores", timeoutMinutes: 30 } }
    }
  }
})
export abstract class GoTest {}
```

Schema verification validates every override's placeholders, edges,
cycles, and merged section objects. At plan time, any `unitSections` or
`unitOverrides` key that does not match an expanded unit fails the plan,
so stale overrides for removed or renamed units are caught immediately.
Because GitHub Actions matrix jobs share one command and job-level `needs`
across all legs, `unitOverrides` entries that vary `run`, `uses`, `after`,
or `env` are refused when `sections.github` is present (while `inputs` and
`sections` overrides remain supported on GitHub, and all fields are
supported in core Tasks schemas and non-GitHub forges).

### Expansion, keys and inspection

In `tasks.json` (version `2`), task families are written under
`"families"` alongside `"tasks"`. When `tasks plan` runs, every family
expands into concrete tasks in `order` and `tasks["<family>-<unit>"]`.
Compared to regular tasks, expanded members carry these additional plan
fields:

- `family`: the declaring family's name;
- `unit`: the normalized unit name;
- `unitDir`: the unit's directory (`.` for root);
- `unitFile`: the unit's manifest or Dockerfile path, when present;
- `run`, `env` and `outputs`: the member's placeholder-expanded values;
- `sections`: the shallow-merged sections for that unit.

All `uses` and `after` edges in the plan hold concrete task names.

**Key equivalence.** An expanded member `<family>-<unit>` has the exact
same `workHash`, input digests and input key (or `preKey` and `awaits`)
as a hand-written `@task` named `<family>-<unit>` with the same expanded
`run`, `env`, `outputs`, inputs and `uses`. You can migrate hand-written
tasks into a `@taskFamily` incrementally: under `--base`, unchanged
members keep their `workHash` and reuse existing cached passes across
the migration.

Inspect discovered units without computing a full plan using
`tasks units`:

```sh
superschematic tasks units HEAD --file ci/tasks.json
superschematic tasks units HEAD --file ci/tasks.json go-test --json
```

Emit compact per-family JSON arrays for matrix runners with
`tasks plan --matrix` and bound expansion size with `--max-matrix`:

```sh
superschematic tasks plan HEAD --file ci/tasks.json --matrix --max-matrix 256
superschematic tasks plan HEAD --file ci/tasks.json --keys --pre-keys --matrix >> "$GITHUB_OUTPUT"
```

Each `--matrix` line prints `<family>=<compact-json-array>` (empty
families print `<family>=[]`), with elements sorted by `unit` and
holding `{ name, unit, dir, file?, key?, preKey?, sections? }`.
`tasks plan --profile` also prints a `discover family units` timing
section. See [Task families as matrix jobs](#task-families-as-matrix-jobs)
for how the GitHub Actions renderer consumes these outputs.

## The task file

The build writes the file under the output root, at
`<out>/tasks/<service>/tasks.json`, and `build-all` installs it at
`outputs.tasks.install` on every run: when it built the service, when it
restored it from the cache and when it found it up to date. A missing
install directory fails the build. A build with no repository above it,
such as a Docker stage that copies only the schema tree, logs a line and
installs nothing.

```sh
superschematic tasks schemas/services/repo-tasks          # write one service's file
superschematic tasks schemas/services/repo-tasks --check  # fail when the committed file differs
```

Run `tasks --check` in CI. It writes nothing, and fails when the
committed file is missing or is not what the schema gives, with the
first line that differs.

The file is keys sorted, a two-space indent and a trailing newline. It
is a pure function of the schema: two checkouts at two paths write the
same bytes.

```json
{
  "image": "sha256:6a1f...2918",
  "platform": "linux/amd64",
  "tasks": {
    "go-test": {
      "after": ["lint"],
      "hermetic": true,
      "inputs": [{ "kind": "path", "spec": { "paths": ["go"] } }],
      "run": ["go", "test", "./..."],
      "uses": [{ "output": "generated", "task": "schema-build" }]
    }
  },
  "version": 2
}
```

### Read the file

The shape is defined once, as Go types in the public package
`github.com/parable-work/superschematic/tasks` and mirrored in the
official Rust crate `superschematic-tasks` (`runtime/tasks/rust`). A Go
reader decodes task files and plans with `tasks.Decode` and
`tasks.DecodePlan`, and computes content digests and completed keys with
`tasks.DigestPaths`, `tasks.DigestImage`, `tasks.DigestValue` and
`tasks.CompleteKey`; a Rust reader uses `decode_file`, `decode_plan`,
`File::work_hash`, `digest_paths`, `digest_image`, `digest_value`,
`complete_key`, and `covers` / `match_exact` / `may_write_under` from
`superschematic-tasks`. A reader in another language generates its types
from the JSON Schema, so nobody writes a mirror by hand:

```sh
superschematic json-schema --task-file > task-file.schema.json
superschematic json-schema --task-plan > task-plan.schema.json
```

A reader refuses a field it does not know and a version newer than it
reads, and names it. Three places are open by design: an input's `spec`,
`sections.<name>`, and a task's `sections.<name>`.

The file names the image that holds the plan command, so one change can
move the file's version and the plan command together. Only a forge is
updated out of band, and only when its own section changes.

## The plan and the input key

```sh
superschematic tasks plan HEAD --file ci/tasks.json
```

`tasks plan` reads the task file a commit holds and the commit's tree,
and prints the plan as JSON (plan version `2`): each task with its work
hash, its input key (or `preKey` and `awaits` when pending) and its
edges, and `order`, which lists every task after the tasks it uses and
follows.

A ready hermetic task's key covers, in order:

1. the key version, with the repository's object format in it, as
   `4:sha1`;
2. the task's **work hash**: the SHA-256 of its work fields in canonical
   JSON, with the image and the platform in effect;
3. for each input, a digest of what it resolves to;
4. for each `uses` edge whose output is keyed by `"key"` and whose
   producer is ready, the upstream task's key.

The digest of an input is the SHA-256 over the sorted lines
`<mode> <path> <object id>` of the files it matches in the commit's
tree. Git already holds those ids, so the plan hashes no file contents.
A resolver may also give a value: what a tracked file says, where its
bytes say more than a build reads. A value is a line of its own,
`value <sha256> <name>`. The `schema` resolver gives one, the naming
file's.

- The mode is in the line, so an executable bit, a symbolic link and a
  submodule's commit change the key.
- The plan reads the commit and never the working tree. A dirty checkout
  changes nothing, because nothing reads it.
- In a default repository the ids are SHA-1, and the key rests on git's
  hardened SHA-1. A repository of the sha256 object format gives keys of
  another key version, so the two never share a key.
- Replace refs are off, so an id names the bytes it was made from.

When no output sets `keyBy: "content"`, every key is known before any
task runs, and a forge can decide every reuse at once.

When a hermetic task uses an output declared with `keyBy: "content"`, or
uses by key an output of an upstream task that is itself pending, its
final key depends on what upstream tasks produce. The plan then omits
`key` and gives the task two fields instead:

- `preKey`: a 64-character hex SHA-256 over everything known statically
  (key version, work hash, inputs, base fields when `--base` differs,
  and any ready key-based `uses`), under a domain tag distinct from
  ready keys.
- `awaits`: a sorted non-empty list of `{ task, output, by }` entries.
  `by` is `"content"` for a `keyBy: "content"` output, and `"key"` for a
  key-based output of a pending upstream task (propagating through
  multi-hop chains).

Once every awaited upstream task finishes (by running or hitting cache),
the runner supplies each awaited content digest (`by: "content"`) or
completed upstream key (`by: "key"`) to `tasks.CompleteKey(preKey,
awaited)` in the public `tasks` package (alongside `tasks.DigestPaths`,
`tasks.DigestValue` and `tasks.DigestImage`). `CompleteKey` hashes
`superschematic-task-key\npre <preKey>\n` followed by sorted
`content <task> <output> <digest>` and `use <task> <output> <key>`
lines, so the completed key is independent of `awaits` order and
domain-separated from ready keys.

`tasks plan` is the code that must be trusted for keys. Ship it in the
image the task file names, and have your forge accept a plan only from
an image on its own list.

`--keys` prints the ready keys alone, a line for each ready hermetic
task, as `<task>=<key>`, sorted by task name; pending tasks (those with
`preKey`) and non-hermetic tasks are omitted. `--pre-keys` prints the
pending tasks alone, as `pre_<task>=<preKey>`, sorted by task name,
omitting ready and non-hermetic tasks. `--matrix` prints one line per
task family, sorted by family name, as `<family>=<compact-json-array>`
(with `--max-matrix N` failing if any family exceeds `N` units). Pass
`--keys`, `--pre-keys` and `--matrix` together in one invocation to emit
ready keys, pending pre-keys and family matrices in that order for a CI
plan job's outputs.

### The sandbox

```sh
superschematic tasks plan HEAD --file ci/tasks.json --sandbox
```

A resolver reads tracked files, starts no process and uses no network.
`--sandbox` holds the process to that while it resolves. The plan first
reads the commit's tree and starts the one git process that serves file
contents. From then on the kernel refuses the process a new program, a
socket, and any file it would open, create, rename or remove. A
resolver that breaks a rule fails the plan with the kernel's refusal.

The sandbox is a seccomp filter. It works on Linux, on amd64 and arm64,
and the flag fails anywhere else. It needs no privilege. It is a guard
against a resolver that drifts from its rules, such as one that reads a
generated file from the checkout, which would key a task on bytes no
commit holds. It is not a defence against a binary built to escape it:
the plan command is trusted code either way.

The plan with `--sandbox` is the plan without it. Run it in the job
that computes keys.

### What a plan costs

```sh
superschematic tasks plan HEAD --file ci/tasks.json --profile
```

`--profile` writes the plan's cost to standard error: the time to read
the commit, and for each resolver kind the inputs the tasks name, how
many of those differ, the tracked files they hold and the time.

```
tasks plan: 1000 tasks over 12429 tracked files
  read the task file and the tree       146.3ms
  resolve the inputs and key              447ms
    go-module      184 inputs,    16 resolved,    95242 files    207.2ms
    js-package     987 inputs,    82 resolved,     1338 files     15.3ms
    path          1000 inputs,  1000 resolved,    16715 files     34.6ms
    rust-crate     170 inputs,    14 resolved,     1391 files     10.9ms
    schema         659 inputs,    49 resolved,     1358 files     97.5ms
```

Tasks that name the same input share one resolution and one digest.
Within one plan, schema tasks also share the index for each schemas root
and the list of imports parsed from each JavaScript or TypeScript file.
The planner resolves those imports with each service's own path rules.
A new plan builds its own indexes and parses the files again.

On superschematic's own repository, 12,429 tracked files,
with synthetic task files over its 161 real units, a plan took 0.6
seconds for 10 tasks, 0.8 for 100, 1.1 for 1,000, 2.0 for 5,000 and 4.6
for 20,000, of which the last spends 1.4 seconds decoding a 16 MB task
file.

### A change that edits a task

```sh
superschematic tasks plan "$MERGE_COMMIT" --base origin/main --file ci/tasks.json
```

`--base` names the commit the plan's commit lands on. A task whose work
fields differ from the base's is then keyed on both definitions and on
the inputs of both (whether it gets a `key` or a `preKey`). A change
cannot reuse a pass of the task it replaced, and it cannot pass by
narrowing what a task reads.

This has a cost, and it is stated: those keys (or pre-keys) differ from
those of the same tree planned with no base. After the change lands,
that task and each task that uses it by key runs once more. A downstream
task whose own definition did not change and that uses the edited task
only through a `keyBy: "content"` output keeps its `preKey`, so it still
reuses its pass when the upstream task produces the same output bytes.
Narrow work fields, `keyBy: "content"` outputs and `after` edges keep
the cost small.

### Tasks that are not hermetic

A task is hermetic when its inputs decide its result. One that reads the
network or the clock says `hermetic: false`. It has no key, and its key
in the plan is `null`. A forge never reuses it, and its outputs are that
run's alone.

A hermetic task needs a platform and either an `image` or a `toolchain`
digest, its own or the default: without them its tools would be a
machine's. Setting `toolchain` on a task or family overrides any default
`image` on `@tasks` (and setting `image` overrides any default
`toolchain`). A hermetic task may not use a task that is not hermetic,
since its key would not decide what it read. The build refuses both.

Start a task you have not measured with `hermetic: false`, and let it
earn `true` by a comparison of its results.

## Sections: what a forge owns

A section is a part of the task file that one forge owns and reads. The
core checks each part against the section's schema, copies it into the
file under `sections.<name>`, and reads nothing in it. A reader skips a
section it did not register.

```ts
@tasks({ sections: { forge: { tiers: [{ name: "pr", budgetSeconds: 180 }] } } })
export abstract class Repo {}

@task({ run: ["go", "vet", "./..."], inputs: ["go"], sections: { forge: { tier: "pr" } } })
export abstract class Vet {}
```

There are two ways to register a section.

**As data**, in the naming file, for a forge with no extension:

```toml
# schemas/superschematic.toml
[tasks.sections.forge]
file = "forge/file.schema.json"   # the part @tasks holds
task = "forge/task.schema.json"   # the part @task holds
```

Each is a JSON Schema file, relative to the schemas root. A rule a JSON
Schema cannot say, such as "a task names a tier that exists", is then
your forge's to check when it reads the file.

**As an extension's registration**, which adds a `Verify` in Go for
those rules. See [Task resolvers and sections](/superschematic/extending/write-an-extension/#task-resolvers-and-sections).

Two things belong in a forge and not in the file, because they are trust
and not graph: which images it trusts to compute keys, and whose passes
count for a trigger.

## Run the tasks on GitHub Actions

The core's `github` renderer writes a workflow from the task file: a
job per task. With `reuse` the workflow also plans the commit and keeps
each task's pass under its input key, as a forge that reads the plan
does.

```ts
// schemas/services/repo-tasks/schema.config.ts
outputs: {
  tasks: { install: "ci/tasks.json", ci: { github: {} } }
}
```

What is GitHub's and not the graph's is the `github` section: when the
workflow runs, and where the image is pulled from.

```ts
@tasks({
  image: "sha256:6a1f...2918",
  platform: "linux/amd64",
  sections: {
    github: {
      on: { pull_request: { branches: ["main"] }, push: { branches: ["main"] } },
      imageRepository: "ghcr.io/acme/ci"
    }
  }
})
export abstract class Repo {}

@task({
  run: ["scripts/deploy.sh"],
  after: [GoTest],
  hermetic: false,
  sections: { github: { if: "github.event_name == 'push'", timeoutMinutes: 30 } }
})
export abstract class Deploy {}
```

| Section field | On | Meaning |
| --- | --- | --- |
| `on` | `@tasks` | the workflow's triggers, written as GitHub writes `on`. Required |
| `name` | `@tasks` | the workflow's name. The service's name unless given |
| `permissions` | `@tasks` | the workflow's permissions. `contents: read` unless given |
| `imageRepository` | `@tasks` | the repository the tasks' image is pulled from by its digest. Required when a task runs from an image |
| `runsOn` | `@tasks`, `@task` | the runner. Unless given it is the hosted runner of the task's platform: `ubuntu-latest` for `linux/amd64`, `ubuntu-24.04-arm` for `linux/arm64` |
| `reuse` | `@tasks` | keep each task's pass under its input key. See [Reuse a pass](#reuse-a-pass) |
| `timeoutMinutes` | `@task` | the job's timeout |
| `if` | `@task` | the job's condition, written as GitHub writes `if` |

The build writes `<out>/tasks/<service>/ci/github/<service>.yml`, and
`build-all` installs it in `.github/workflows`, or in the directory
`outputs.tasks.ci.github.install` names. The directory must exist.
`tasks --check` holds the workflow current as it holds the task file.

What the workflow does with each part of a task:

| Of a task | In the workflow |
| --- | --- |
| `run` | one step. The argument list is quoted, so the step's shell splits and expands nothing |
| `uses` and `after` | the job's `needs`. GitHub has one kind of edge |
| a paths output | a tar archive, uploaded as the artifact `<task>.<output>`. Each job that uses it downloads it and unpacks it at the repository root before its command starts. A declared output that matches no file fails the job |
| a value or an image output | a job output. The command writes it, one line, to the file `$TASK_OUTPUTS/<output>`. A job that uses it reads the file `$TASK_USES/<task>/<output>` |
| `image` | the job's `container`, as `<imageRepository>@<digest>` |
| `toolchain` | no `container`: the job runs on the machine `runsOn` names, and needs no `imageRepository`. The workflow does not compare the digest with that machine |
| `platforms` | one job per platform, named `<task>-<os>-<arch>`, each with that platform's image or toolchain and its `@tasks.platforms` sections beneath the task's |
| `services` | the job's service containers, each by its image |
| `env` | the environment of the step that runs the command |

The renderer refuses what the workflow cannot carry, and names the task:
a command or a variable that holds `${{`, which GitHub would read as an
expression; a platform with no hosted runner and no `runsOn`; an image
with no `imageRepository`; a variable named `TASK_OUTPUTS`, `TASK_USES`,
`TASK_ARTIFACTS`, `TASK_PASS` or `TASK_KEY`, which the workflow sets.

Three things to know:

- **Every run runs every task, unless the section asks for reuse.**
- **The file does not say how a command hands a runner a value.** The
  two directories above are this renderer's rule. Another runner may
  have another; the [tasks runner](#run-the-tasks-on-your-own-forge)
  follows the same one.
- **A paths output needs `tar` in the image, and `bash` to expand its
  patterns.** With `reuse` and any `keyBy: "content"` output, the image
  also needs `sha256sum` (and standard core utilities) to digest
  outputs and complete pending keys.

The workflow is a pure function of the task file. It names no release
of superschematic, so an upgrade does not make the committed file stale.

An extension registers a renderer for another CI with `RenderTasks` on
its `CIRendererSpec`, and names it under `outputs.tasks.ci`.

### Reuse a pass

```ts
github: {
  on: { pull_request: { branches: ["main"] }, push: { branches: ["main"] } },
  imageRepository: "ghcr.io/acme/ci",
  reuse: { command: ["acme-schematic"] }
}
```

With `reuse` the workflow has one more job, `plan`. It runs
`tasks plan HEAD --file <the committed task file> --keys` (or
`--keys --pre-keys` when any task awaits a `keyBy: "content"` output) in
the image `@tasks` names and gives each ready task's key as `<task>` and
each pending task's pre-key as `pre_<task>`. `command` is the plan
command's first words, `["superschematic"]` unless given: the binary
that links the resolvers your inputs name, as the image calls it.

Each task that has a key then does this:

1. It looks for a pass in GitHub's cache under `tasks-v2-<service>-<task>-<key>`
   (pass format `v2`, which keeps outputs, paths archives, content
   digests under `$TASK_PASS/digests/` and `$TASK_PASS/key`).
2. When it finds one, it runs nothing. It hands on what the pass left:
   the archives of its paths outputs as artifacts, its value and image
   outputs as job outputs, and any content digests or completed key
   downstream jobs need. A job that uses them reads what it would have
   read had the task run.
3. When it finds none, it checks out, puts what it uses in place, runs,
   digests any `keyBy: "content"` outputs, and keeps the pass under its
   key.

When any output sets `keyBy: "content"`, the workflow uses two-phase
reuse:

- **`plan`** passes `--keys --pre-keys` and publishes `<task>` for ready
  tasks and `pre_<task>` for pending tasks.
- **A job with a `keyBy: "content"` output** computes each output's
  digest on a cache miss (matching `tasks.DigestPaths`,
  `tasks.DigestImage` or `tasks.DigestValue`), stores it under
  `$TASK_PASS/digests/<output>` inside the cached pass, and exposes it
  as the job output `_digest_<output>` on both hits and misses.
- **A pending job** computes `TASK_KEY` in its first step with
  `sha256sum` from `needs.<plan>.outputs.pre_<task>` and its awaited
  upstream `_digest_<output>` and `_key` job outputs (matching
  `tasks.CompleteKey`) before `actions/cache/restore`, checkout or
  downloading any `uses` artifacts. On a cache hit, it skips checkout,
  artifact downloads and its command.
- **A pending job with downstream `by: "key"` consumers** also exposes
  its completed `TASK_KEY` as the job output `_key` on both hits and
  misses, so multi-hop downstream jobs complete their own keys.

A task that is not hermetic has no key, and its job is the job of a
workflow that reuses nothing.

What may read a pass is GitHub's rule. A cache entry a pull request's
run saved is read by that pull request's runs alone. One a run on the
default branch saved is read by every branch. So a pull request reuses
the default branch's passes and its own, and leaves none for the branch
it lands on.

On a pull request the plan is given a base: the merge commit's first
parent, the commit the change lands on, when that commit holds the task
file. A task whose definition the change edits is then keyed on both
definitions, as [a change that edits a task](#a-change-that-edits-a-task)
has it.

`reuse` needs three things, and the renderer refuses a service that
lacks one: the task file committed (`outputs.tasks.install`), since the
plan reads it from the commit; an image on `@tasks`, since the plan
command ships in it; and `imageRepository`. The image also needs `git`.

Things to know:

- **A reused job still starts.** GitHub starts the job's container and
  its service containers before the first step, so a pass saves the
  task's run and not the job's start.
- **A cache entry may be evicted.** GitHub keeps a repository's cache to
  a size and drops an entry no run has read for a week. A pass that is
  gone is a task that runs.
- **The key decides, not the result's age.** A pass is kept only after
  the task's command and every declared output succeeded.

### Task families as matrix jobs

When a Tasks service declares any `@taskFamily`, the `github` renderer
emits a `plan` job (even without `reuse`) and renders each family as a
single matrix job. Like `reuse`, this requires `outputs.tasks.install`,
an `image` on `@tasks`, `sections.github.imageRepository`, and `git` in
the image.

What the workflow does for each task family:

- **Planning**: the `plan` job runs
  `tasks plan HEAD --file <task-file> --matrix --max-matrix 256` (adding
  `--keys` and `--pre-keys` when `reuse` is set and regular tasks need
  them) and publishes each family's compact JSON array as
  `needs.plan.outputs.<family>`.
- **Matrix expansion and empty guard**: each family job sets
  `strategy.fail-fast: false`,
  `strategy.matrix.include: ${{ fromJSON(needs.plan.outputs.<family>) }}`,
  `name: ${{ matrix.name }}`, and
  `if: needs.plan.outputs.<family> != '[]'` so an empty family skips
  cleanly instead of failing GitHub Actions matrix validation. When the
  family also sets `sections.github.if`, the two conditions are joined
  with `&&`.
- **Dynamic `runs-on` and `timeout-minutes`**: when any entry in
  `unitSections` overrides `sections.github.runsOn`, the job renders
  `runs-on: ${{ matrix.sections.github.runsOn || '<default>' }}`. When
  any entry overrides `timeoutMinutes`, it renders
  `timeout-minutes: ${{ matrix.sections.github.timeoutMinutes || <default> }}`
  (falling back to the family's `timeoutMinutes`, or GitHub's default
  `360`).
- **Injection-safe placeholder expansion**: in `Run` and `Pack` steps,
  `{unit}`, `{unit.dir}` and `{unit.file}` are bound via step `env`
  (`UNIT`, `UNIT_DIR`, `UNIT_FILE` from `${{ matrix.unit }}`,
  `${{ matrix.dir }}`, `${{ matrix.file }}`) and expanded as
  double-quoted `"$UNIT"`, `"$UNIT_DIR"` and `"$UNIT_FILE"` so matrix
  values are never interpolated raw into shell scripts. In step `env`
  values, placeholders map to `${{ matrix.* }}`.
- **Artifacts**: a family's `paths` output uploads per member as
  `${{ matrix.name }}.<output>`. Downstream jobs download whole-family
  uses with `pattern: <family>-*.<output>`, required `by: "unit"` uses
  by exact `name: <family>-${{ matrix.unit }}.<output>`, and optional
  `by: "unit"` uses with `pattern: <family>-${{ matrix.unit }}.<output>`.
- **Reuse**: with `sections.github.reuse`, ready hermetic family members
  look up passes under
  `tasks-v2-<service>-${{ matrix.name }}-${{ env.TASK_KEY }}` using
  `${{ matrix.key }}`. Pending hermetic families (awaiting regular
  tasks' content-keyed outputs or pending regular tasks' `_key`)
  complete `TASK_KEY` from `${{ matrix.preKey }}` before
  `actions/cache/restore`.

GitHub Actions matrix jobs share one job-level `outputs` map and one
container, evaluate job-level `if` before matrix expansion, cannot
download a dynamic set of artifacts per leg, and cap matrices at 256
jobs. Because of those platform limits, the following seven features are
refused **only** when `sections.github` is present (the first six at
both `superschematic check` and workflow generation; the seventh at plan
time). Core Tasks schemas and non-GitHub forges accept all of them
without restriction:

1. **Family `keyBy: "content"` outputs under `sections.github.reuse`**:
   a matrix job cannot publish per-member `_digest_<output>` job
   outputs.
2. **A pending family used by key by a downstream hermetic task or
   family under `sections.github.reuse`**: a matrix job cannot publish
   per-member `_key` job outputs.
3. **`by: "covering"` or `by: "package"` over a family's `paths` output**: a matrix job
   cannot run dynamic per-member `actions/download-artifact` steps.
4. **Using a family's `value` or `image` output**: matrix legs overwrite
   one shared job-level `outputs` map.
5. **Per-unit `if` inside `unitSections.<unit>.github`**: GitHub Actions
   evaluates job-level `if` before matrix expansion, so `matrix.*`
   cannot be referenced there. Set `if` on the family's
   `sections.github` instead.
6. **`platforms` on a task family**: the legs of one matrix job cannot
   run on different platforms' images or toolchains. Declare one family
   per platform instead.
7. **Matrices over 256 units**: enforced by `--max-matrix 256` in the
   generated `plan` job.

## Run the tasks on your own forge

`runtime/tasks-runner` holds an optional runner service,
`superschematic-tasks-runner`, for a forge other than GitHub. It is a
Rust binary of its own; the `superschematic` binary does not link it.
The repository ships no forge: the runner calls two HTTP contracts
written as superschematic schemas, `tasks-forge-api` (register, claim,
heartbeat, report a plan or a check, append to a check's log) and
`tasks-sandbox-api` (templates, pods, executions, files), and a forge or
compute backend that serves them is yours.

What it does with the task file:

- A check named `plan` stages the commit and runs
  `superschematic tasks plan <sha> --file <task file>` (the binary is
  `--plan-bin`), then reports each task to the forge with its work hash,
  its key or `preKey`, its image or toolchain, its platform, and its
  `uses` with each output's `keyBy`.
- Any other check runs that task's command in an isolated workspace,
  after unpacking the paths outputs it uses and writing its value and
  image uses under `$TASK_USES`, as the GitHub workflow does. On a pass
  it stores each paths output in an output store (a directory,
  `http(s)://` or `gs://`) and reports each output with its content
  digest, computed with the official `superschematic-tasks` crate.
- Runner metadata (`runsOn`, `labels`, `cores`, `memoryGb`,
  `timeoutSeconds`, `tier`, sidecar `services`) comes from a section,
  `runner` unless `--section` names another. Register it as any
  [section](#sections-what-a-forge-owns) is registered.

It has two executors. `--executor sandbox`, the default, runs each check
in a pod of the compute backend. By default it fetches the commit on its
own machine and hands the pod a git bundle, so the pod needs no network.
`--executor host` runs each check directly on the machine in a workspace
of its own, with a cleared environment, for native platforms such as
`darwin/arm64` whose tasks name a `toolchain`. It refuses a check that
names an image, sidecars, credential bindings, another platform, or a
toolchain other than its own `--toolchain-digest`.

The runner's
[README](https://github.com/parable-work/superschematic/blob/main/runtime/tasks-runner/README.md)
covers building it, its flags and `TASKS_RUNNER_*` variables, the output
store, live check logs, the health routes and graceful drain.

## Preview test candidates

Use [`tasks test-impact`](/superschematic/reference/cli/#tasks-test-impact-base-head)
to compare an estimate with a full test run. Keep the full run as the
gate. The command reads committed files and never edits the plan.

```sh
superschematic tasks test-impact HEAD^ HEAD --kind go --dir services/shop
superschematic tasks test-impact HEAD^ HEAD --kind rust --dir .
superschematic tasks test-impact HEAD HEAD --kind vitest --dir web \
  --input web/src/shop.ts --shards 4 --weights web/costs.json
```

The last command models an upstream change. A contract can affect a
caller even when its bytes stay the same. Supply that caller with
`--input`. Each input adds to the Git diff.

- Vitest starts at tracked JS and TS files with a `.test` or `.spec`
  suffix before the extension. Pass `--tests` for a custom suite, including
  sibling packages. For example, use `["web/a.test.ts","ui/b.spec.tsx"]`.
  Supply the full discovery list for head. The command checks that the
  paths exist but cannot verify completeness. It follows relative imports
  and local tsconfig paths. An import can reach both a runtime module
  and its type declaration. A missing declaration used only through
  TypeScript `import type { ... }` or `export type { ... }` adds no runtime
  read. The command follows a single local Vite asset glob such as
  `import.meta.glob('./icons/*.svg', { query: '?raw' })` when tracked
  files match. Other computed reads, missing runtime imports and empty
  globs without a known producer keep their readers. The TypeScript
  parser distinguishes a method named `require` from a module load.
  A bare dynamic `require` in the same file still keeps the reader.
  A tsconfig the command cannot read, parse
  or resolve keeps the full suite.
- Go follows imports inside one module and includes all build tags. An
  edit to a test file affects its own package. An edit to a regular file
  can reach other packages through imports.
- Rust uses the `rust-crate` resolver from the official extensions. It
  keeps a crate and its integration tests together.

A change can edit both web code and files outside the web test task.
To see which paths the task reads, pass the committed task file, the
task name and the full Vitest inventory.

```sh
superschematic tasks test-impact HEAD^ HEAD --kind vitest --dir web \
  --tests tests.json --file ci/tasks.json --task web-test
```

The command plans each revision. The hermetic task must have a
`js-package` input at `--dir` that covers every inventory file present
in that revision. The command includes tracked inputs from every
producer the task uses, even through another producer. It reports
untraced edits outside these inputs and the test root in `outsideTask`.
The task file and explicit `--input` paths always stay in scope.
The whole suite stays selected if a plan fails or no changed path
reaches a surviving test. It also stays selected if a task or producer
changes definition, or a resolver reports a changed value without
identifying the file it read.

A web test may import a generated file that Git does not track.
Declare the file in its producer's `paths` output with `keyBy: "content"`.
The test task must consume the output through a direct `uses` edge.
An `after` edge only orders the tasks.

With task scope, `generatedReads` identifies two kinds of reads.

- A relative import or a TypeScript path alias can name a JSON file.
  One output must name the exact file. A directory alone cannot establish
  that the file exists.
- A literal Vite asset glob such as
  `import.meta.glob('../dist/icons/*', { query: '?url' })`
  reads a set of files. One output must cover the whole directory.
  The set can be empty.

The preview reads the task graph from Git. It never opens local build
artifacts. A competing output, a computed pattern or an unknown option
keeps the reader uncertain. When a producer input changes, the report
lists it in `changedInputs` and keeps the readers. A producer edit without
another test path still selects the full suite. To inspect the readers
of a generated file directly, pass its repository path.

```sh
superschematic tasks test-impact HEAD HEAD --kind vitest --dir web \
  --tests tests.json --file ci/tasks.json --task web-test \
  --input web/generated/model.json
```

Read `evidence` to see a path from each candidate to an input or uncertain
read. The command follows each revision independently. If an input in scope
has no path to a surviving test, `mode` is `full` and `reasons` names it.
A failure to discover the head suite stops the command. In either case
keep the full suite. Even a `candidates` result can miss runtime reads,
custom plugins, test setup and generated code. It cannot justify a skip.

The report lists `selected` paths in order and places each in one shard.
The heaviest test goes first into the lightest shard. Tests without a
recorded weight use the median known cost among the candidates, or one if
there are no known costs.

### Compare a Vitest directory

A replay can run the full contents of one test directory on both
implementations and compare that reference with a reduced run.
Choose the directory before inspecting the candidates. Pass all files
from native discovery to the planner, including files in other directories.

```sh
superschematic tasks test-impact HEAD HEAD --kind vitest --dir web \
  --file ci/tasks.json --task web-test --tests all-tests.json \
  --suite-dir web/src/shop --input web/src/shop.ts
```

The planner checks the full task and its producers first. It then
restricts the inventory, evidence paths and shards to the directory.
The new `inventory` array lists every reference file in that directory.
Compare it with independent Vitest discovery. A fallback still covers
every file in the directory. Uncertain reads alone cannot select a
smaller set. Empty directories and duplicate inventory files are errors.

Run the entire directory and the selection separately. Keep the test
files fixed on both implementations. Check that both runs executed the
expected files and that the selection reproduced each failure. Preserve
the full gate even if both runs agree. The result says nothing about
tests outside the directory.

### Check which failures a selection would catch

Choose a past fix with a regression test. Run the same tests twice.
Keep the tests from the fixed revision in both runs. In the first run
restore the previous implementation. In the second use the fix. Choose
the files independently of the candidate list. Use Vitest's JSON
reporter and save these runs as `before.json` and `after.json`.

To keep a changed test from identifying itself, compare the fixed commit
with itself and supply the implementation paths as inputs. Use the same
repository-relative inventory for both commands. Run the checker from
a Superschematic checkout.

```sh
superschematic tasks test-impact HEAD HEAD --repo "$repo" --kind vitest \
  --dir web --input web/src/shop.ts --tests tests.json --shards 4 > impact.json
python3 scripts/check_vitest_impact.py --root "$repo" --impact impact.json \
  --tests tests.json --before before.json --after after.json
```

Pass `--before-root` if you ran the first comparison in another checkout.
The checker compares failed assertions by name within each file and
counts suite errors separately. A test file that failed to load does
not prove a change in behavior. The checker exits with status 1 for a
missed file and 2 for invalid or inconclusive evidence. It checks the
shards for missing and duplicate files. A full selection never proves
that a narrower selection works. Read `filesUnobserved` for the size of
the untested part of the inventory. A match cannot authorize a skip.

## Trace a change to API operations

Use the same compiler to emit a service's IR in the base and head
checkouts. For example, compare two revisions of `shop`.

```sh
superschematic build ./base/schemas/services/shop --emit-ir > base.json
superschematic build ./head/schemas/services/shop --emit-ir > head.json
superschematic tasks impact base.json head.json
```

If `Writes.put` returns a `Result` whose `message` became optional, the
report shows where the change reached the operation.

```json
{
  "version": 1,
  "service": "shop",
  "operations": [
    {
      "set": "Writes",
      "name": "put",
      "changes": [
        {"kind": "field_optional", "side": "response", "type": "Result", "field": "message"}
      ]
    }
  ],
  "unknowns": []
}
```

The comparison follows request and response types in both revisions,
including nested objects, lists, maps and union members. Removing a
reference keeps the old path in the analysis. A change to shared set
metadata reaches every operation in that set. Source formatting that
leaves the IR unchanged has no effect.

Read `unknowns` before interpreting an empty operation list. It names
external packages whose definitions the API IR lacks, unresolved types,
changed types outside operation signatures and changes to other service
metadata. The report cannot see implementation code or determine which
tests cover a route. Use it to investigate impact. Keep running the
planned checks.

## Trace a change to consumers

The [`tasks consumers` command](/superschematic/reference/cli/#tasks-consumers-base-head)
connects generated packages to tracked inputs and task outputs. Use a
compiler with the same input resolvers as `tasks plan`. Commit the
`[deps] copy` from `build-all` in both revisions. Compare generated
files from clean builds of those revisions. Supply the paths that changed,
including files that disappeared.

```sh
superschematic tasks impact base.json head.json > impact.json
superschematic tasks consumers HEAD^ HEAD --file ci/tasks.json --root schemas \
  --changed schemas/dist/types/go/shop/types.go --impact impact.json
```

A change to a result type can reach an SDK even when the SDK source
stays identical. The command follows dependencies from each changed
package to its importers. It analyzes each revision independently so a
removed import remains visible in the base. It uses Git blobs for all
source files and manifests. It trusts the supplied paths and impact
report to describe those revisions.

A permission change can affect clients even when no generated files
change. With `--impact`, a changed operation adds its service's generated
packages and their dependents as candidates. Compare with a run that
uses `--changed` alone to isolate the evidence from generated files.

Compare `declared` to `tasks`. A task can restore a whole service output
for one package. A second task can consume its result indirectly through
`uses`. The command follows those output edges and ignores ordering
constraints in `after`. A Cargo workspace can read a sibling crate's
manifest and entry point without compiling the crate.

The report has limits. It reads literal Go and JavaScript or TypeScript
imports in resolved task inputs. It relies on resolver evidence for
other languages. Dynamic imports, aliases, runtime reads and service
calls can escape detection. A method named `.put(...)` identifies a
possible caller of `Writes.put`. Its name cannot prove the receiver type.
Keep running all planned checks, including when the report is empty.

## Measure a schema input's reach

```sh
superschematic tasks reach schemas
```

A schema input's set is wider than what one build reads. How much wider
decides what the input is worth: a set that every commit changes keys
every task that reads schemas on every commit, and reuses nothing.
`tasks reach` measures it on a repository's own history. It walks the
commits that changed a schemas root, back along first parents, and for
each one compares every service's schema input with its parent's.

```
examples/acme-shop/schemas: 46 commits that changed it, back from HEAD (1 more left out: no parent, or the root begins there)
  changed every schema input's digest          14   30%
  changed some                                 23   50%
  changed none                                  9   20%
  changed a file that belongs to no service    13   28%
  median services edited                        1 of 9
  median schema inputs changed                  6 of 9
```

Read it this way:

- **Changed every input** is the cost of what the root shares. A shared
  file is in every service's set, and so is what the naming file says
  to every build, so a commit that edits such a value of the naming
  file or a shared tsconfig changes them all. A schema input of a Tasks
  service holds the keys a Tasks build reads alone, so an edit to
  another key changes the others and not it.
- **Changed some** is the input working: the commit changed the
  services that reach what it edited, and no other.
- **Changed none** is a commit that touched only what a build writes,
  or a comment of the naming file, or its `[deps]`.

`changed a file that belongs to no service` counts what the naming file
says whole, whichever keys each input holds.

A high first line means what the root shares changes often. The numbers
above are from this repository, whose examples edit their naming files
in a quarter of their commits. Before the set left out what a build
writes, the first line was 60 percent: half of it was lockfiles
committed under the output root. Reading the naming file by value moved
one commit of the 78 the two example roots had between them, an edit
to `[deps]`: every other edit to a naming file here changed a value.

It reads commits through git, loads no schema and runs no build.
`--commits` bounds the walk and `--json` writes every measured commit.

## Check a schema input after a build

```sh
superschematic build-all schemas/services
superschematic tasks inputs schemas/services/repo-tasks
```

A schema input's set is found from tracked text, before a build. A build
records what it read: the services its schema files reference and the
files its documents import. `tasks inputs` compares the two for every
schema input of every task and of every expanded member of a task family
with `schema` inputs, and fails with each service or file the set at
HEAD lacks. The fix is an input that covers it: another schema input, or
a path.

It also holds the keys of the naming file an input holds, which the
config's text decided, to the kind the config loads to, and fails when a
build of that kind reads a key the input leaves out. The fix is the kind
written in the config as a literal.

Run it in the task that builds your schemas. A schemas root with no
Tasks service never runs it, so a build changes for no one else.

## What is not built

- Keys of the naming file below a top-level key or table. A kind that
  reads one key of `[go]` holds the whole table, and the DB, General,
  MemoryStore, API and Stack kinds read every key but a few, so an edit
  to most keys still changes their schema inputs and build cache keys.
- Exact-reference schema resolution outside TypeScript and JavaScript.
  A `schema` input reads module specifiers in TypeScript and JavaScript
  files, but still matches whole-word service names in manifests and
  data-form schema files rather than resolving what they reference.
- `exclude` patterns on `paths` outputs (for example, to omit
  `.build-stamps` from a directory output rather than targeting clean
  subtrees).
- Per-service generated workspace members in `go-module` and
  `rust-crate`.
- A JS workspace whose root a build writes and whose lockfile the
  commit does not hold. Nothing tracked says where its members are, so
  a `workspace:` dependency fails the resolver, which says so. Commit
  the lockfile, or name the package's files with a `path` input.
- A reader of bun's binary `bun.lockb`. A workspace that has only that
  keeps the wider rule for a generated member.
- A reusing workflow on a merge queue. The plan is given a base on a
  pull request alone.

[D203](https://github.com/parable-work/superschematic/issues/692),
[#920](https://github.com/parable-work/superschematic/issues/920),
[#921](https://github.com/parable-work/superschematic/issues/921) and
[#936](https://github.com/parable-work/superschematic/issues/936) list
these under Left.
