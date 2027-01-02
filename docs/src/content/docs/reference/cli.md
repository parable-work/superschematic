---
title: CLI
description: Every superschematic command and flag.
sidebar:
  order: 2
---

The CLI is a library. A binary is one call:

```go
cli.New(cli.Config{}, ext...).Execute()
```

`cli.Config.Name` is the command name in usage text (default
`superschematic`). `Short` and `Long` replace the root descriptions when
set. Extensions that implement `cli.CommandProvider` add subcommands at
`New`. Every command assembles its registry from the naming file it
resolves, so the same command tree serves a core-only binary and one that
carries extensions. A binary hands the error `Execute` returns to
`cli.Exit`, which prints it and exits 1, or, for a program a command ran
that already said why, such as `superschematic-identity`, exits with that
program's status.

The core has twenty-one commands: `init`, `check`, `build`, `build-all`,
`json-schema`, `format`, `behaviors`, `simulate`, `env`, `catalog` and the
`new`, `migrate`, `queries`, `stack`, `identity`, `tasks`, `conformance`,
`erasure`, `audit`, `provider` and `builder` groups, beside cobra's own `help` and
`completion`. `--version` prints the binary's name and release,
`superschematic version 1.2.3`, or `0.0.0` for a binary built from a
checkout; a generated workflow checks the binary it installs with it. The
installed `superschematic` links the official extensions (the gcp target, the Cloudflare DNS platform and
target, the Tailscale private network platform, the kubernetes target, the
[workerd target](/superschematic/guides/stacks/#self-host-on-workerd), the Pulumi provisioner, the embedded target, which builds an
environment as one binary (D116), the Tasks service's dependency resolvers, keypair request signing,
[`keyauth`](/superschematic/guides/keyauth/), OpenID Connect sign-in,
[`oidc`](/superschematic/guides/oidc/), and the live data lake,
[`lake`](/superschematic/guides/lake/)), which add no commands. Each release also
ships `superschematic-topcoat`, the same binary with the
[Topcoat](/superschematic/guides/topcoat/) extension linked too, which
builds a stack whose app needs it. The migration runner,
`superschematic-migrate`, is a binary of its own ([The runner](/superschematic/reference/migrations/#the-runner)),
and so is the identity runner, `superschematic-identity`
([below](#the-identity-runner-superschematic-identity)): each holds the
database drivers, which stay out of the compiler.

## `init [<schemas-root>]`

Write a schemas root, the directory every other command reads, so no one
writes its boilerplate by hand (D71). Without a directory, it writes
`./schemas`.

| File | What it holds |
| --- | --- |
| `superschematic.toml` | `go_module_root` and `npm_scope`, and a [`[paths]`](/superschematic/reference/naming/#paths) table pointing the generated packages' path dependencies at a superschematic checkout, relative to the parent of the schemas root; `build_context` too when the checkout holds the project |
| `tsconfig.base.json` | `strict`, `experimentalDecorators` and the options acme-shop's has, with `paths` mapping `@superschematic/*` and `superscalar` to the checkout's sources and `<npm_scope>/*` to `./services/*/src/index.ts` |
| `.gitignore` | the output root's contents, but for the lockfiles of its Bun and Cargo workspaces: `!/dist/`, `/dist/*`, `!/dist/bun.lock`, `!/dist/Cargo.lock` (D51) |
| `services/` | empty by default: [`new service`](#new-service-name---kind-dbapigeneralbucketsitememorystoretasks) adds each service, or `--template` populates a starter scenario |

With `--template`, `init` also writes a starter set of wired services
under `services/`, with each service's handle (`src/service.generated.ts`)
ready to import (D71, #648):

| Template | Services written |
| --- | --- |
| `empty` | none: the bare schemas root and an empty `services/` (default) |
| `api-db` | `<project>-db` (`Item` table) and `<project>-api` (`dependencies` + `@tableOperation` CRUD over `Item`) |
| `api-auth` | `<project>-db` (`User`, `Role` with `@seedRoles`, `Item`) and `<project>-api` (`authDb`, `@userSessions`, `@userAdministration`, `@auth` and `@requirePermission` CRUD over `Item`) |
| `api-worker` | `<project>-db` (`Item` and `@queue()` `ItemQueued`) and `<project>-api` (`Items` CRUD, `enqueueItem` and `@worker` `ProcessItems`) |
| `full-stack` | `<project>-db` with sign-in, `<project>-api` wired to it, and `<project>-web` (`Site` wired with `calls: [<Project>Api]`) |

With `--agents`, `init` also writes what a coding agent reads first,
beside the schemas root:

| File | What it holds |
| --- | --- |
| `AGENTS.md` | the skills under `agent/skills` of the checkout the project builds against, and when to read each; the `catalog` commands; what to run before a change is done |
| `.claude/skills/superschematic/SKILL.md` | the same, as a skill Claude Code loads by itself |

Both point at the checkout and the binary and copy neither, so what an
agent reads is as old as the project's toolchain.

With any non-empty template, `--language` picks the API server's language
(`go`, `typescript` or `rust`, default `go`); passing `--language` with
`empty` is an error.

Nothing of superschematic is published yet, so the schema files compile
against a checkout that `make setup` has prepared: `--superschematic`
names it, and without the flag init takes the checkout that holds the
schemas root. Outside one, it asks at a terminal and otherwise refuses.
At a terminal it asks for each value no flag gives, each with its
default. Without one, the module root is `example.com/<project>` and the
scope `@<project>`, the project being the directory that holds the
schemas root, in lower case.

init writes no file that exists: when any root file or template service
file does, it names each and writes nothing. Without `--template` (or
with `--template empty`) it ends with `superschematic new service`; with
a scenario template it ends with `superschematic check` and
`superschematic build-all`.

```
superschematic init --superschematic ~/src/superschematic
superschematic init ./schemas --go-module-root example.com/acme --npm-scope @acme
superschematic init --template api-auth --superschematic ~/src/superschematic
superschematic init --template full-stack --language typescript --superschematic ~/src/superschematic
superschematic init --template api-db --agents --superschematic ~/src/superschematic
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--go-module-root` | `example.com/<project>` | the prefix of every generated Go module path |
| `--npm-scope` | `@<project>` | the npm scope of the generated packages and of the services' own |
| `--superschematic` | the checkout that holds the schemas root | the superschematic checkout the schema files and generated packages build against |
| `--template` | `empty` | starter scenario template to write under `services/`: `api-auth`, `api-db`, `api-worker`, `empty`, or `full-stack` |
| `--language` | `go` (for templates with an API) | the API server's language for scenario templates: `go`, `typescript` or `rust` |
| `--agents` | false | write `AGENTS.md` and a Claude Code skill beside the schemas root |

## `new service <name> --kind DB|API|General|Bucket|Site|MemoryStore|Tasks`

Write a service into a schemas root and build it once (D71). The name is
lower-case words joined by hyphens, such as `shop-db`; `--kind` takes the
kind in any case. A Stack service is [`stack init`](#stack-init-services-root)'s.

It writes `<schemas-root>/services/<name>/`:

| File | What it holds |
| --- | --- |
| `schema.config.ts` | `defineConfig` with the name, the kind and an `outputs` block that loads |
| `package.json` | `{ "name": "<npm_scope>/<name>", "private": true }`, the package other services import |
| `tsconfig.json` | extends `../../tsconfig.base.json`; includes `schema.config.ts` and `src/**/*.ts` |
| `src/index.ts` | re-exports the starter's declarations and `./service.generated` |
| `src/<name>.schema.ts` | a starter to rename and grow: a table `Item` with a `@key` for a DB, an operation `ItemQueries.getItem` (`GET items/{id}`) returning `ItemView` for an API, an object type `Item` for General, a channel `ItemChanged` and a claim `ItemNoticeSent` (600 seconds) for a MemoryStore, a task `Check` for Tasks |

| Kind | `outputs` |
| --- | --- |
| `DB` | Go and TypeScript types; a DB always needs Go types |
| `API` | Go and TypeScript types, a Go server (`api`), Go and TypeScript SDKs (default `--language go`); with `--language typescript` or `--language rust`, that language's types, server and SDK |
| `General` | Go and TypeScript types |
| `Bucket` | `{}` |
| `Site` | none |
| `MemoryStore` | Go and TypeScript `types`, its definitions in each ([Memory stores](/superschematic/guides/memory-stores/#declare-a-store)) |
| `Tasks` | `{}`; `tasks: { install }` commits its task file, and `tasks: { ci: { github: {} } }` writes a workflow that runs its tasks ([Tasks](/superschematic/guides/tasks/#declare-the-service)) |

With `--kind API`, `--language` picks the server's language (`go`,
`typescript` or `rust`, default `go`); passing it with another kind is
an error. A Bucket and a Site declare nothing in schema files, so they get no
starter schema: an API lists a bucket in its `buckets`, and a site's
config lists the APIs its browser code calls in `calls`. An API lists a
MemoryStore in its `memoryStores`. Nothing names a Tasks service, so it
has no handle: its `src/index.ts` exports its starter alone, a task that
is not hermetic, to rename and grow ([Tasks](/superschematic/guides/tasks/)).

Last, it builds the service as [`build`](#build-service-dir) does, into
`<schemas-root>/dist`, which writes `src/service.generated.ts`, the
handle other services' configs import, for every kind but Tasks. A Site's build also writes its
code's mirror under `web/<name>`, as every build of a Site does. A build
that fails leaves the files written and says so.

It writes no file that exists: when any does, or a config in another
form, it names each and writes nothing. It refuses a name another
service's config has, and a schemas root with no `tsconfig.base.json`.

```
superschematic new service shop-db --kind DB
superschematic new service shop-api --kind API --root ./schemas
superschematic new service shop-api --kind API --language typescript
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--kind` | (required) | the service's kind: `DB`, `API`, `General`, `Bucket`, `Site`, `MemoryStore` or `Tasks` |
| `--language` | `go` (for `API`) | the API server's language: `go`, `typescript` or `rust` (API only) |
| `--root` | the working directory when it holds `superschematic.toml`, else `./schemas` | the schemas root |
| `--naming` | `<schemas-root>/superschematic.toml` | naming config file |

## `check [<service-dir>|<services-root>]`

Load and verify schema services without generating code, so a schema
edit's verdict comes back in tens of milliseconds instead of a build's
seconds (D72). Check reads each service through the loader every build
command uses: the TypeScript compiler's diagnostics, the data forms' schema
checks, the config rules (D34), the registry's kind, decorator and check
rules, and the verification pass, warnings included. It type-checks the
source each formula of a DB service gives
([Check a source against its fields](/superschematic/guides/formulas/#check-a-source-against-its-fields)),
and its message holds the line and column in the source. A DB service's
declared queries are held to its `queries.lock`, which
[`queries verify`](#queries-verify-service-dir) writes; a query the lock
does not hold, as it is now, is an error on the lock, as it fails `build`
too. Its projections' migration pairs are held to its `projections.lock`,
which `build` writes: a pair that would change under a stamp the lock
records is an error on that lock, naming the next stamp
([The migration stamp](/superschematic/reference/projections/#the-migration-stamp)).
It also runs the build's preflight over the services it loaded, so
what a build would refuse before it writes a file fails `check` too
(#855, #976): two visible MCP tools with one name or title, or two
operations with one handler name; a `@worker` whose queue, or a
`@deriver` whose tables, are not in the API's one database; a dependency
whose config lacks the `outputs.types` or `outputs.sdk` a dependent's
language needs; a DB with `Encrypted<T>` fields and no
`outputs.sql.encryption.key`, or a server whose `@envVars` lacks that
secret; a behavior no server language renders; and a Stack service's
environment that does not resolve, each of the resolver's refusals an
error at the file that declares `@stack`, such as an environment that
runs an API with notifications and sets no channel adapter (`no-provider`,
#1130). A scaffolded
implementation's manifest (`package.json`, `Cargo.toml`, a Go module's
`replace` directives) that lacks what the generated code needs is a
warning on that manifest (#866). What reads a stack's implementation
files, or a generator's built output, such as the check that an MCP
endpoint's confirmation key is set, still surfaces only in `build`. It writes nothing
under the output root. Like a build it writes each service's sentinel,
`src/service.generated.ts`, the handle other services' configs import,
when it is missing or stale, and beside it the declarations of the tables
a DB schema's version graphs generate, `src/tables.generated.ts`
([Name a generated table in an API schema](/superschematic/reference/version-graphs/#name-a-generated-table-in-an-api-schema)).

Given a service directory, it checks that service and every service it
depends on (`dependencies`, `authDb`, `calls`, `buckets` and
`memoryStores`), as `build
--with-deps` would build them; given a services root, or a schemas root
holding `services/`, every service under it. Without an argument it
checks the working directory when it is a service, else
`./schemas/services` when there is one, else the working directory as a
services root.

A service that depends on, calls or deploys one of an `[imports.<alias>]`
is checked against what the import exports. To name one the import does not
export is an error on the service's config, for a memory store too when a
Go server takes it. So is one whose client a build cannot generate: two
services name it through different aliases, or a service here has its name
or the name of one it depends on. Check resolves the imports the services
read as a build does: from the same sources, held to
`superschematic.lock`, with the import's handles and declarations written
under `<schemas-root>/.superschematic/imports/`. An import that does not
resolve, which ends a build, is one error on the naming file. The services
that read it are `blocked` by `imports.<alias>`, and the others are
checked. A check of one service names an import only when that service or
one it depends on reads it.

Each finding is printed as a compiler prints one, then a summary:

```
schemas/services/shop-db/src/shop-db.schema.ts:12:3: error: Cannot find name 'Money'.
Checked 3 schema services in 41ms: 1 error; failed: shop-db; blocked: shop-api (by shop-db)
```

A service whose load fails only because a service it reads failed, such
as an API whose user model reads its `authDb`, is `blocked` by that
service rather than reported with the same errors again. A finding in a
dependency's file is the dependency's. The command exits 1 when any
finding is an error; warnings leave it at 0 unless
[`--strict`](#check---strict) is set. Among the warnings are a
view that omits a `@sourceMustProject` field and an API's MCP and prompt
hygiene lints (#1133), which a build prints too:

- a visible `@mcp` tool whose `@docs` sets `replayMode: "read_only"` and
  whose invocation policy confirms;
- more than 25 visible `@mcp` tools in one API;
- ALL-CAPS emphasis such as `IMPORTANT:` or `YOU MUST`, or a reasoning or
  verification ritual such as "think step by step" or "always
  double-check", in an operation's `@docs` (`description`, `useWhen`,
  `doNotUseWhen`, `success`) or in `outputs.api.mcpInstructions`;
- `outputs.api.mcpInstructions` longer than 4,000 characters.

`--json` writes one document instead, for a coding agent or an editor to
read:

```json
{
  "version": 1,
  "ok": false,
  "servicesRoot": "schemas/services",
  "checked": ["shop-db", "shop-api"],
  "errors": 1,
  "warnings": 0,
  "durationMs": 41,
  "services": [
    { "name": "shop-db", "kind": "DB", "dir": "schemas/services/shop-db", "status": "error" },
    { "name": "shop-api", "kind": "API", "dir": "schemas/services/shop-api", "status": "blocked", "blockedBy": ["shop-db"] }
  ],
  "diagnostics": [
    { "service": "shop-db", "file": "schemas/services/shop-db/src/shop-db.schema.ts", "line": 12, "column": 3, "severity": "error", "message": "Cannot find name 'Money'." }
  ]
}
```

The document is stable enough to build on. `json-schema --check-report`
prints its JSON Schema, and `version` is its version, 1. A release may add
a field without raising the version, so a reader passes over one it does
not know. Removing a field, renaming it or changing what it means raises
the version. The words of a `message` are for a person and may change in
any release.

| Field | Meaning |
| --- | --- |
| `version` | the document's version |
| `ok` | no diagnostic is an error and, with `--strict`, each warning is accepted; the command exits 1 when it is false |
| `servicesRoot` | the services root |
| `changed` | with `--watch`, the files whose edit started this check; the first check has none |
| `checked` | the services this check loaded; with `--watch`, the others keep what their last check found |
| `errors`, `warnings` | how many diagnostics have each severity |
| `accepted` | how many of `warnings` [`accepted-warnings.json`](#check---strict) accepts, when it accepts any |
| `durationMs` | how long the check took |
| `services` | each service's `name`, `kind`, `dir` and `status`: `ok`, `error`, or `blocked` when it did not load only because the services in `blockedBy` did not |
| `diagnostics` | each finding's `severity` (`error` or `warning`) and `message`, with the `service`, `file`, `line` and `column` it has, and for an accepted warning its reason in `accepted` |

Paths are relative to the working directory when they are under it, else
absolute. A diagnostic has no `line` and `column` when its finding names a
file and no position, as the JSON and YAML readers' findings do, no `file`
when it names none, and no `service` when it is about the naming file or
the services root.

A check that cannot run, such as one of a directory that does not exist,
writes no document: it prints an error to standard error and exits 1.

### `check --strict`

With `--strict`, a warning fails the run as an error does. The
[generated CI](/superschematic/guides/stacks/#generated-ci) checks this
way after its build.

A warning that is wrong for the project is accepted by name, in
`accepted-warnings.json` at the schemas root:

```json
{
  "accepted": [
    {
      "service": "shop-api",
      "message": "visible @mcp tools",
      "reason": "Two agents share this API, and neither is given more than 14 of them."
    }
  ]
}
```

Each entry takes the warnings of one service whose text holds `message`,
and must give a `reason`. An accepted warning is still printed, with its
reason, and fails nothing. An entry that matches no warning of a service
the run checked is a warning of its own, so the file does not outlive
what it accepts.

### `check --watch`

With `--watch`, check runs once, then looks for edits every `--interval`
and, on each, re-checks the services the edited files belong to and every
service that depends on them, transitively, through the configs' edges and
the services a schema's decorator arguments name (D41). It prints each
result as it lands, with the files that changed; with `--json`, one
document per line, with `changed` listing them. An edit to a config, a
service's `package.json` or `tsconfig.json`, the naming file, the base
tsconfig, a new service directory or a file of an import discovers the
services again and re-checks them all. It resolves the imports again only
when the naming file, its local overrides, `superschematic.lock` or a file
of an import changed, or, for one that did not resolve, each time it
re-checks every service. It never exits on errors, and stops at Ctrl-C.

It watches the `.ts`, `.json`, `.yaml`, `.yml` and `.toml` files and the
`queries.lock` and `projections.lock` of each
service outside `node_modules`, `dist`, `target` and hidden directories,
but for the sentinel and the generated tables, which a check writes, the
schemas root's
`superschematic.toml`, `superschematic.local.toml`, `superschematic.lock`
and `tsconfig.base.json`, and the file `--naming` names. Of an import whose
source is a `path` it watches the bundle file, or the same files of the
schema tree. The lines a check adds to `src/index.ts` are no edit. Taking
one out is, and the check of it writes the line back. It polls rather than
subscribing to file events: a
schema tree is small, the poll costs less than the check it starts, and it
sees edits in a container or on a network file system that events miss.

Watch checks; it does not build. Run `build-all` or `build --with-deps`
when the schemas check clean and you want the generated code, and see
[`stack dev --watch`](#stack-dev---watch) for a running stack that follows
your edits.

### `check` in VS Code

A background task shows what `check --watch` finds in the Problems panel,
and marks it in the files. Put it in `.vscode/tasks.json`:

```json
{
  "version": "2.0.0",
  "tasks": [
    {
      "label": "superschematic check",
      "type": "process",
      "command": "superschematic",
      "args": ["check", "--watch"],
      "isBackground": true,
      "runOptions": { "runOn": "folderOpen" },
      "presentation": { "reveal": "never" },
      "problemMatcher": [
        {
          "owner": "superschematic",
          "fileLocation": ["autoDetect", "${workspaceFolder}"],
          "pattern": {
            "regexp": "^(.+?):(\\d+):(\\d+): (error|warning)(?: \\(accepted: .*?\\))?: (.*)$",
            "file": 1,
            "line": 2,
            "column": 3,
            "severity": 4,
            "message": 5
          },
          "background": {
            "activeOnStart": true,
            "beginsPattern": "^\\d\\d:\\d\\d:\\d\\d changed: ",
            "endsPattern": "^Checked "
          }
        },
        {
          "owner": "superschematic-file",
          "fileLocation": ["autoDetect", "${workspaceFolder}"],
          "pattern": {
            "kind": "file",
            "regexp": "^([^:]+\\.[a-z]+): (error|warning)(?: \\(accepted: .*?\\))?: (.*)$",
            "file": 1,
            "severity": 2,
            "message": 3
          },
          "background": {
            "activeOnStart": true,
            "beginsPattern": "^\\d\\d:\\d\\d:\\d\\d changed: ",
            "endsPattern": "^Checked "
          }
        }
      ]
    }
  ]
}
```

The second matcher takes a finding that names a file and no position. One
that names only a service has no file to mark, and is in the task's
terminal alone; so is every line of a message after its first. The editor
reports a schema's TypeScript errors by itself; the task adds what only the
loader and the verification pass find. It needs no extension, and an editor
that reads another compiler's `file:line:column: severity: message` output
can read check's the same way.

```
superschematic check
superschematic check ./schemas/services/shop-api --json
superschematic check --watch ./schemas/services
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--json` | false | write the result as one JSON document; with `--watch`, one per line |
| `--watch` | false | check, then re-check the services each edit affects until Ctrl-C |
| `--interval` | `200ms` | with `--watch`, how often to look for edits |
| `--naming` | `<services-root>/../superschematic.toml` | naming config file |

## `build <service-dir>`

Load one schema service directory into the Schema IR and run the
generators the kind and the `outputs` block select. Requested outputs
without a registered generator are reported and skipped.

The service directory holds `schema.config.{ts,json,yaml}` plus
`src/*.schema.{ts,json,yaml}`. TypeScript files go through the Corsa
frontend. JSON and YAML files are validated against the schema-file JSON
Schema and decoded directly.

Generated artifacts go to `--out`, which defaults to the `dist/`
directory two levels above the service directory (`<schemas-root>/dist`
for services under `<schemas-root>/services/`). Names come from
`<schemas-root>/superschematic.toml` or `--naming`.

A generated file that records when it was generated, such as a generated
README's `Generated at` line or `tools/mcp-binding.json`'s `generatedAt`,
takes the time from `SOURCE_DATE_EPOCH` when that variable holds a base-10
Unix timestamp, as the Reproducible Builds specification describes, so
two builds of one schema write the same bytes (#1178). Unset, or not an
integer, the build uses the current time. Every command that generates
code reads it.

A config may import a sibling's sentinel (`import { ShopDb } from
"@acme/shop-db"`). When the target's config imports anything but
`@superschematic/schema-config`, or its kind's schema files import
sentinels, `build` first writes every sibling's sentinel that is missing
or stale, as `build-all` does. `--with-deps` always does. A config that
imports anything else (a class, a type, another module's namespace, a
default export or a module for its side effects) fails to load with a
message naming the import, in every build command:
`schema.config.ts imports Product from "@acme/shop-db", which is a class, not a service sentinel; a config imports only @superschematic/schema-config and other services' sentinels (D34)`.

A General schema's type that composes a behavior with `@behavior`
(`behaviors` in the data forms) loads, and `--emit-ir` prints it. The
`types` generator renders it: each language's types write
`<Type>Behaviors`, the type's behaviors' fields as a read returns them,
narrowed by the type's config.
A General schema with such a type builds, and development mode serves it
(D117). A DB schema's type is a table, which composes a behavior by a
field type or by `implements` (D103), so the load refuses `@behavior` on
it and names the table form:
`type Ticket composes behavior Workflow with @behavior, which a DB type does not take: a DB type is a table, which composes it as status: Workflow<{ ... }> (D103)`.
A schema config that sets `outputs.engine` fails to load as well: an API
serves a table's behavior operations through `@behaviorOperations`, and
an operation's `@mcp` sets its tool's `invocationPolicy`. When a table
composes a behavior the core's crate does not ship, one a class or an
extension declares whose hooks a Rust crate implements, the `rulescore`
generator writes the project's rules crate, `rules/rust/<service>`: the
behaviors' core with each such behavior's crate added
([The project's rules core](/superschematic/extending/write-an-extension/#the-projects-rules-core)).
An API's own type cannot compose a behavior, and the build fails before
its generators run when one does:
`generator: type Ticket of API shop-api composes behavior Workflow, but behaviors compose on DB tables, by implements and field types, and an API serves their operations through @behaviorOperations (D103)`.

A generated package that imports a package the build does not generate
fails the build:

- The API server and every `outputs.sdk` language need the same
  `outputs.types` language, since each imports the service's types
  package in its language. `outputs.api` needs `outputs.types.go` with
  `language: GO` (the default), `outputs.types.rust` with `RUST` and
  `outputs.types.typescript` with `TYPESCRIPT`. The config fails to load,
  before anything is built:
  `outputs.api with language GO needs outputs.types.go: the Go API server decodes requests into the Go types and its handler interfaces take and return them`,
  or `outputs.sdk.typescript needs outputs.types.typescript: the TypeScript SDK decodes responses and validates inputs with the TypeScript types`.
- A DB schema needs `outputs.types.go`: the kind always generates the Go
  ORM, which imports the Go types. The build fails before its generators
  run, and `--with-deps` and `build-all` fail at discovery:
  `kind DB needs outputs.types.go: the Go ORM, which the DB kind always generates, imports the Go types`.
  An API server that names the DB as its `authDb` imports its ORM, so the
  rule covers it too.
- A type library imports the types of each dependency it takes an enum, a
  union or an object type from (an imported scalar is regenerated locally),
  so that dependency must enable the same `outputs.types` languages.
  Otherwise the Rust crate path-depends on a crate that is not there, the
  Go module and the TypeScript package name a missing one, and the Python
  package binds the imported types to `Any` and skips their validation.
  `--with-deps` and `build-all` read the dependencies' configs and fail
  before the service's generators run, one line per dependency:
  `shop-orders generates Rust types, which use shop-common's Rust types; enable outputs.types.rust in shop-common`.
  A plain `build` does not read them: it builds, and logs a
  `- not checked:` line naming the dependencies and the switches they need.

A General schema whose class carries `@envVars` gets the class's
`values-schema.json` in `api/<name>`, and an environment loader next to it
in each language `outputs.types` picks: the Go loader (`config.go` and its
`go.mod`) when `go` is on, the Rust loader (`src/config.rs`) when `rust`
is, and both, side by side, when both are, as for a schema that a Go
service and a Rust one share. The Go loader imports the Go types, so with
neither on the build writes no loader there, rather than a Go module that
cannot compile. When `typescript` is on, the TypeScript types package gets
the TypeScript loader, `config.ts`, exported as `<types package>/config`,
and when `python` is on, the Python types package's module gets the Python
loader, `config.py`, imported as `<module>.config`, whichever standalone
loaders the build writes. With none of the four the build logs
`- env-config: values-schema.json only, no loader; enable outputs.types.go for the Go loader, which imports the Go types, outputs.types.rust for the Rust one, outputs.types.typescript for the TypeScript one, or outputs.types.python for the Python one`.

`--with-deps` also builds every service the target transitively depends
on (declared `dependencies`, `authDb` and `calls`), dependencies first. The
closure is resolved from the sibling services under the target's parent
directory with the discovery, ordering and schema catalog `build-all`
uses; siblings outside the closure are not built. It writes no
`.deps.json` and runs no `BuildAllHook`s, since both describe the whole
services root. It cannot be combined with `--emit-ir`.

`--api-language` builds the target's API server in another language
(`GO`, `RUST` or `TYPESCRIPT`, any case) than its config's
`outputs.api.language`, for example a Rust server of a service whose
committed config builds a Go one. It changes the target only, never a
dependency that `--with-deps` builds, and leaves the config on disk as it
was. The target must enable `outputs.api` and the types of that language,
as a committed language must. Pair it with `--out` to keep both servers.
A change of language rebuilds the target in the selected output root
and replaces the previous server there.

A DB service's build records each projection migration stamp it writes in
the service's `projections.lock`, and fails, writing nothing, when a
projection's pair would change under a stamp the lock records, naming the
next stamp to give it
([The migration stamp](/superschematic/reference/projections/#the-migration-stamp)).
`--rewrite-migration <stamp>` writes that stamp's pair again and records
it in place of the old one, for a stamp no database has applied. It names
a stamp a projection of the target declares, and builds a DB service
alone, without `--with-deps`.

`outputs.api.mcp: true` makes the API's router, TypeScript, Rust or Go,
serve the API's visible `@mcp` operations as MCP tools at `POST /api/mcp`,
beside its OpenAPI document at `GET /api/openapi.json`, which every
server serves
([An API's MCP endpoint](/superschematic/reference/mcp-tools/#an-apis-mcp-endpoint)).
With a tool whose `invocationPolicy` is `"ask"`, the build needs
`outputs.api.mcpConfirmationKey`, the `@envVars` secret the endpoint signs
its confirmations with
([Confirming a tool that asks](/superschematic/reference/mcp-tools/#confirming-a-tool-that-asks)).

`--scaffold` writes the implementation of each Go API the command builds
whose package is missing: an `implementation.go` at the naming file's
`[implementation_paths]` `go` template (`go/{service}` from the parent of
the schemas root by default). Its `New` has the signature of the generated
`Constructor`, `func(deps Deps) (Implementations, error)`, and each
method answers 501 until it is implemented. It never writes into a
directory that holds a Go file. A TypeScript API's is a package at the
`typescript` template (`typescript/{service}`): `package.json`,
`tsconfig.json` and an `index.ts` whose `create` is the generated
`Constructor`, written only while the directory holds no `.ts` file. A
Rust API's is a crate at the `rust` template (`rust/{service}`): a
`Cargo.toml` and a `src/lib.rs` whose `create(deps)` returns the API
crate's `Handlers`, written only while the directory holds no
`Cargo.toml`.
Without the flag a build writes nothing outside the output root, except a
DB service's `projections.lock` and the projection pairs `outputs.sql.migrationsDir`
places, the route scaffolds `outputs.api.scaffoldsOutputDir` does, and a stack's: building a `Stack` service writes each Go and TypeScript server's
entrypoint under `server/<stack>/<server>` in the output root and
scaffolds, with no
flag, each API its servers serve whose implementation is missing, with a
`go.mod` beside a Go one when no module holds the package. A TypeScript
server some environment places on Cloudflare Workers also gets `fetch.ts`,
its Workers entrypoint, `bundle.ts`, which a deploy runs as `bun bundle.ts
<dir>` and `bun bundle.ts --check` runs into a temporary directory, and
`workers.d.ts`, beside the `main.ts` that `stack dev` runs (D64); a
TypeScript job there gets `scheduled.ts`, its Cron Trigger entrypoint, in
place of `fetch.ts`. A build never
removes the output root's `bun.lock`, the lockfile of its Bun workspace,
which the project commits. When git ignores it, the build of a stack with
a TypeScript server prints one line naming the rule and saying to ignore
the output root's contents instead (`dist/*` and `!dist/bun.lock` in
place of `dist/`); it edits no ignore file.

```
superschematic build ./schemas/services/shop-db
superschematic build ./schemas/services/shop-db --emit-ir | jq .types
superschematic build --with-deps ./schemas/services/shop-api
superschematic build --with-deps --api-language RUST --out ./schemas/dist-rust ./schemas/services/shop-api
superschematic build ./schemas/services/finances-db --rewrite-migration 20261028120000
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--emit-ir` | false | print the Schema IR as JSON to stdout; do not generate code |
| `--with-deps` | false | also build the target's transitive dependencies (declared dependencies, `authDb` and `calls`), dependencies first |
| `--out` | `<service-dir>/../../dist` | output root for generated artifacts |
| `--profile` | false | emit build phase timings to stderr |
| `--skip-format` | false | skip developer-friendly formatting for generated files |
| `--naming` | `<service-dir>/../../superschematic.toml` | naming config file |
| `--api-language` | the config's | build the target's API server in this language (`GO`, `RUST` or `TYPESCRIPT`) |
| `--scaffold` | false | write the implementation scaffold of each Go, TypeScript or Rust API built whose package is missing, at the `[implementation_paths]` template of its language |
| `--rewrite-migration` | none | a projection's migration stamp whose pair the build writes and records again although `projections.lock` records other files under it, for a stamp no database has applied; repeatable; a DB service alone, not with `--with-deps` |

## `build-all <services-root>`

Write every service's sentinel that is missing or stale, then discover
every schema service under `<services-root>` and build them in one
process, in dependency order. The sentinels come first because a config
may import a sibling's. A service's `authDb` counts as a dependency for
ordering. The build orders outputs for `calls`: each API's server builds
after the SDK of every API it calls, so two APIs may call each other. A
service whose callee comes after it builds its other outputs in its place
and its server later, and `--parallel` names the two steps
`shop-api (base)` and `shop-api (server)`. Discovery fails, before any
service is built, on a handle whose kind is not the kind of the service it
names (`shop-orders: calls names shop-db with kind API, but shop-db is kind DB`),
and on a cycle of `dependencies` and `authDb`, which it names edge by edge
(`circular dependency involving shop-db: shop-db depends on shop-api, shop-api authenticates against shop-db`).
`build --with-deps` runs the same discovery and ordering. A service whose API server, SDK or DB kind needs
a types language its config does not enable fails discovery, before any
service is built. A service whose type library imports a
dependency that does not generate types in that language fails, as with
`build --with-deps` (see [`build`](#build-service-dir)). Once every service's output is in place,
whether this run built it, restored it from the cache or found it up to
date, registered `BuildAllHook`s run (a chart merge, for example). They
run on a `build-all` that built nothing too.

When finished it writes the dependency graph of the generated packages
to `<output-root>/.deps.json`, and the same bytes to `--deps-copy` or
`[deps] copy` when one is set. The output root is usually ignored by
version control; the copy can be committed so a tool reads the graph
without building. Each package in the graph carries `service`, the
service whose build produced it. Each build records a service's output
directories under `<output-root>/.build-outputs/<service>.json`, and the
next `build` or `build-all` (with or without `--cache`) removes any
recorded output directory that the service's config no longer produces,
as well as stale files from a previous server language under
`api/<service>` when `outputs.api.language` changes (keeping
`node_modules` and `target`). A package directory under the output root
that no discovered service writes and no service's record owns, such as
one a removed service left behind, fails the build with its path named;
delete it and rebuild.

```
superschematic build-all ./schemas/services
superschematic build-all ./schemas/services --parallel --cache
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--out` | `<services-root>/../dist` | output root for generated artifacts |
| `--profile` | false | emit build phase timings to stderr, then a cumulative summary |
| `--cache` | false | share schema outputs across worktrees via a content-addressed cache |
| `--cache-root` | `SUPERSCHEMATIC_BUILD_CACHE_DIR`, then `[cache] root`, then the XDG cache directory | schema output cache root; only used with `--cache` |
| `--parallel` | false | build independent schemas concurrently within each dependency phase |
| `--isolated-ts-programs` | false | one TypeScript compiler program per service instead of the shared program |
| `--skip-format` | false | skip developer-friendly formatting for generated files |
| `--naming` | `<services-root>/../superschematic.toml` | naming config file |
| `--deps-copy` | `[deps] copy`, else none | also write the dependency graph to this path |
| `--scaffold` | false | write the implementation scaffold of each Go, TypeScript or Rust API whose package is missing, as `build --scaffold` does; a cached service whose implementation is missing builds again |

`build --with-deps`, `stack dev` and binary `stack build` reuse local
outputs when the input hash matches and the generated files still
exist. They also check for missing implementation scaffolds, site
configuration and mirrors. A stack that copies Rust implementations or
uses a separate TypeScript workspace refreshes those copies on every
build, so edits to the implementations take effect. Only
`build-all --cache` reads or writes the shared cache.

Each service built this way or by `build-all` gets a stamp at
`<output-root>/.build-stamps/<service>`. The output root defaults to
`<schemas-root>/dist`. A companion list in `.build-stamps/.files/`
records the files to check. A later step can compare the stamp's input hash
to decide whether the generated output is current. Without `--cache`,
`build-all` removes `<output-root>/.build-stamps` at the start and writes
a fresh stamp per service. With `--cache`, it skips a service whose input
hash matches the stamp and whose outputs still exist. On a miss, it
restores the outputs from the cache or rebuilds them. A cache entry also
keeps the DB service's `projections.lock`
(#790) and the depfiles its key read (#727), so a fresh checkout whose
first build of a service comes from the cache gets the lock the next
edit's stamp checks need, and restores a service that names others.

A stamp and a cache entry say that the output is what a build of the
sources their input hash covers writes. When a file the hash of a service
covers is saved while a build runs, its output may or may not hold the
edit, so the build leaves the service without a stamp, stores no entry and
says so, and the next one builds the service again:

```
  OK: shop-api (built, not stamped: schemas/services/shop-db/src/shop.schema.ts changed while it built)
```

The `[cache] inputs` files and the schemas root's `package.json` and
`bun.lock` enter every service's hash, so one of those saved meanwhile
leaves out the stamp of each service built since.

The files a build writes beside the sources are no such edit:
`projections.lock`, the sentinel, the generated tables and their lines in
`src/index.ts`, and, as the build wrote them, the projection pairs
`outputs.sql.migrationsDir` places, the route scaffolds
`outputs.api.scaffoldsOutputDir` does and the implementations and sites an
`[implementation_paths]` template places in a service's directory. A
hand-written migration, or a scaffold filled in, saved while the build
runs is one. A file written again with the content it had is none.

The cache key includes the output root relative to the repository root.
Checkouts with the same layout can share cache entries. Changing `--out`
keeps the two sets of outputs and stamps independent.

A service's input hash covers its directory, the hashes of its
`dependencies` and its `authDb`, and each API it `calls` without that
API's own calls, so two APIs that call each other hash without a cycle.
It also covers the naming file's resolved values that a build of the
service's kind reads
([which keys](/superschematic/guides/tasks/#inputs-and-resolvers)), the
files `[cache] inputs` lists, the schemas root's `package.json` and
`bun.lock`, and the `go`, `bun`, `rustc` and `cargo` versions on the
`PATH`.

The input hash covers a hash of the running binary too, so rebuilding the
binary with different code invalidates every stamp and cache entry. Build
it with `-trimpath -buildvcs=false`, as `make build` does, so a commit
that changes no Go source keeps the same binary. A binary that links
extensions can set `cli.Config.ToolDigest` instead, so builds from
different checkouts share entries; the
[extension guide](/superschematic/extending/write-an-extension/#share-the-build-cache-across-checkouts)
explains what the digest must cover.

A service with sidecar documents also gets
`<schemas-root>/dist/.authoring-imports/<service>.json`, which lists the
files elsewhere under the schemas root that its documents import. The
input hash covers those files' contents. `build`, `build --with-deps` and
`build-all` all write it under the schemas root they resolved, whatever the
schemas root is named and wherever `--out` points.

A service whose decorators take other services' handles gets
`<schemas-root>/dist/.schema-references/<service>.json` the same way. It
lists the services the decorators reference, and the sentinel files of
those a decorator only names, in an argument it declares an identity
(D41). The input hash covers each referenced service's
sources and those of every service its config reaches through
`dependencies`, `authDb` and `calls`, and each listed sentinel. So an edit
to a referenced service rebuilds the service that references it. A
reference does not order the build, so two services may name each other.
The IR lists the references under `references`, and a JSON or YAML schema
file states them there, as it states `imports`.

A cache entry keeps both files. A fresh checkout, or one whose
`<schemas-root>/dist` was removed, has neither file and no stamp for the
service. With `--cache` it reads them from the newest entry built from the
same service directory, so it restores the service rather than rebuilding
it. The key still covers each listed file as it is now. The restore writes
the files back under `dist`.

## `migrate plan <service-dir>`

Plan the migration of a DB service's database from a previous version of
its schema to the one in `<service-dir>`, or in the service's schema
documents (`--documents`, `--request`), with no database at hand. The
plan is ordered steps in two phases, `expand` before the new servers roll
out and `contract` after, each with its SQL and its hazards.
`superschematic-migrate` applies it.
[Schema migrations](/superschematic/reference/migrations/) covers the plan,
the hazard classes, readers, renames and the runner.

The previous version is another checkout of the service (`--from
<service-dir>`), the model a database recorded (`--from <model.json>`),
the schemas root at a git ref (`--from-ref`), or a SQLite file built by
hand (`--from-database`); with none, the plan starts from an empty
database. Each version loads with its dependencies resolved
from its own schemas root, as `build --with-deps` resolves them, and with
its own naming file when it has one: like `build-all`, it first writes a
missing or stale sentinel there, since a config may import a sibling's.
Both resolve to models with the options a build passes the `sql`
generator.

The API and General services in each version's schemas root are that
version's readers: the columns their `@source` views read. A step that
drops, renames or retypes a column a reader live at its phase reads is
`api-breaking` for that reader. `--reader` adds a service that lives
elsewhere; it counts on both sides.

`--dialect sqlite` plans the service's SQLite database, with the copy-table
rebuild where SQLite's `ALTER TABLE` falls short
([SQLite](/superschematic/reference/migrations/#sqlite)). The service's
`outputs.sql.dialects` must list `sqlite`, and so must the previous
version's when it is a service directory or a git ref. A database whose
previous version was not built for SQLite plans from the model it
recorded (`--from <model.json>`).

`--from-database <file>`, with `--dialect sqlite`, plans from a SQLite file
an app built by hand: `superschematic-migrate`, on `PATH` or where
`$SUPERSCHEMATIC_MIGRATE` names it, opens the file to read it alone, and
its tables, columns, indexes, foreign keys, checks and triggers become the
model the plan starts from. What a table's definition holds that a model
has no form of, such as a `UNIQUE` written in it, is dropped by a rebuild
of the table. A view, a virtual table, a trigger that is not the schema's
and an index of several keys with an expression among them stop the plan
until `--drop` names each, and the plan then drops them first. With
`--print-model` the file's model is printed, for `superschematic-migrate
adopt` to record on the file before the plan is applied
([A file built by hand](/superschematic/reference/migrations/#a-file-built-by-hand)).

A Postgres plan of a service that declares queries (`@query`) prepares
each of them on the new version's `create.sql` before it prints, as
[`queries verify`](#queries-verify-service-dir) does, and fails naming
each query that no longer prepares or no longer returns its row. It
reaches Postgres through `--database-url`, else
`SUPERSCHEMATIC_QUERIES_DATABASE_URL`, else Docker, and writes no lock.

After a rollout that failed between a plan's phases, the database holds
the model between them. Plan from that model (`--from <model.json>`, as
`superschematic-migrate status --model` prints it): the new plan supersedes
the pending contract
([A failed rollout](/superschematic/reference/migrations/#a-failed-rollout)).

`--format` prints the plan to stdout; notes, such as planning from an empty
database, go to stderr. With `--fail-on`, the command prints the plan,
then lists on stderr each hazard of a listed class that no `--allow` names,
with the `--allow` that lets it pass, and exits 1.

`--documents` takes the new version as one DB service's schema documents,
the JSON files `format --to=json` writes, in place of the service
directory (D117). Give every schema document of the service. `-` reads
more from stdin, one JSON value after another, as `format --to=json
--stdout` prints them file after file. Each document names the service
and its kind, and every one names the same DB service. No schemas root
stands beside them, so the previous version is the model the database
recorded (`--from <model.json>`) or an empty database, and no reader reads
the database's tables. `--from-ref`, `--from-database`, `--drop`,
`--reader` and `--database-url` are refused. A document carries no
config: the dialect is `--dialect`'s, and the model takes the `sql`
options of a config that sets none. A document that imports another
service's types is refused. The naming is `--naming`'s, else the
`superschematic.toml` found walking up from the first document file, else
the defaults. A Postgres plan of documents that declare queries (`@query`)
is refused, since it would not prepare them: plan the service directory.
Documents plan as their service directory plans: the same model, and from
the same model the same plan. Documents that are all General are
development mode's, each an instance type and its behaviors, and plan as
the tables of one DB service: `--service` names it, else it is the name
they share
([General documents](/superschematic/reference/migrations/#general-documents)).

`--request <file>` answers a plan request, for a library that runs the
binary, such as a runtime environment's handler at a publish (D117). It
takes no other flag but `--naming`. The request is one JSON object, in
the file or on stdin with `-`:

| Member | Required | Meaning |
| --- | --- | --- |
| `version` | yes | `1` |
| `dialect` | yes | `postgres` or `sqlite` |
| `documents` | yes | every schema document of one DB service, each as `format --to=json` writes it, or development mode's General documents |
| `service` | no | the DB service General documents lower into; the name they share when it is left out. A DB service's documents must name it when it is given |
| `from` | yes | the model the database recorded, as `superschematic-migrate status --model` prints it, or `null` for an empty database |
| `behaviorImpact` | no | `true` to include a [Behavior review](/superschematic/reference/migrations/#review-behavior-changes) alongside the sealed plan |
| `fromDocuments` | no | previous published documents, required for a Behavior review with a recorded model. Supplying them requests a review |
| `timerSnapshot` | no | [pending timers](/superschematic/reference/migrations/#count-pending-timers) to count in the review. Supplying a snapshot requests a review |
| `renames` | no | renames, as `--rename` takes them |
| `failOn` | no | hazard classes, or `all`, as `--fail-on` takes them |
| `allow` | no | hazard ids, as `--allow` takes them |
| `layout` | no | `true` to have the response carry the layout document a runtime handler serves the documents' tables through |
| `beside` | no | the compiled service in the same database, whose types the documents may point at ([Beside a compiled service](#beside-a-compiled-service)) |

`from` is required, so a request that leaves out the model by mistake is
refused and not planned from an empty database. A member the request does
not have is refused too.

With `layout`, the response also holds `layout`, in canonical JSON: each
table the documents define, by its type's name, with its table, its key
column, its version column, each own field's column, each behavior use's
owned columns, sub-tables and shared tables, and its deadline, change and
event queues. A runtime environment records it next to the model the plan
takes its database to, since it has no generated code to read a layout
from ([Runtime mode](/superschematic/guides/runtime-mode/)). A request
with `layout` also has the source of each formula type-checked against
the values runtime mode hands it
([Check a source against its fields](/superschematic/guides/formulas/#check-a-source-against-its-fields)).

### Beside a compiled service

A build's service and a runtime environment's may share a database, and a
published type may then point at one of the compiled service's tables
(#1325). `beside` gives the planner that service:

```json
{"version":1,"dialect":"postgres","from":null,"layout":true,"documents":[...],"beside":{"documents":[...],"model":{...}}}
```

| Member | Meaning |
| --- | --- |
| `beside.documents` | every schema document of the compiled service, as `format --to=json` writes it. They are of one service, and not of the one the plan is of |
| `beside.model` | the model that service's last deploy recorded in the database, as `superschematic-migrate status --model` prints it, or `null` for none. With `null`, a document that points at one of its types is refused |

A document names a compiled type as it names one of its own: in a to-one or
a many-to-many relation, in the relation its `@audience` inherits from, and
in the tables its `@references` lists. The plan then holds foreign keys from the
published tables, and triggers of the published service's own on the
compiled ones. It changes no object of the compiled service.

The request is refused, with the published type, the member and the
compiled type, when:

- the documents differ from the recorded model in a table a published type
  points at;
- a published type points at a `@tenantScoped` table, or at one with no key
  of one column;
- a published type has a list of a compiled type whose rows would hold its
  key, extends or implements one, or is a view of one;
- a behavior, a formula or a derived field reads, hears or writes rows of a
  compiled type;
- a published type uses a queue of the compiled service;
- both services define a type, or would create an object, of one name.

With `beside`, the published types' search index is the table
`published_search_index`, so the compiled service may have or add one of
its own. A database whose published index is already `search_index` keeps it.

With `layout`, the layout then holds `borrowed`: `service` and `model`, the
compiled service's name and its model's hash; `types`, the layout of each
borrowed table; `documents`, the types' declarations, reduced to what a
read needs; and `tables`, by table, its `type`, the SQL type of each of its
`columns`, the `pinned` columns the published service's foreign keys and
triggers need, and `by`, the published members that point at it. A request
whose documents point at no compiled type has no `borrowed`.

### The response

The command prints one line of JSON. When it plans, it exits 0:

```json
{"version":1,"plan":{"dialect":"sqlite","from":"...","steps":[...],"to":"..."},"hazards":[{"id":"destructive:table/comment/column/legacy_id","class":"destructive","subject":"table/comment/column/legacy_id","reason":"..."}],"refused":["destructive:table/comment/column/legacy_id"]}
```

`plan` is the plan's canonical JSON, as `--out` writes it and
`superschematic-migrate apply` reads it. `hazards` lists every hazard of
the plan in step order. `refused` lists the ids of the hazards of a
`failOn` class that `allow` does not name: the caller refuses the publish
while it is not empty. A request it cannot plan, such as one whose
documents are malformed or whose model is another service's, prints
`{"version":1,"error":"..."}`, writes the error to stderr and exits 1. When
type errors in the formulas' sources are why, the line also holds
`sources`, each with its `type`, `field`, `line`, `column` and `message`.

```
superschematic migrate plan ./schemas/services/shop-db
superschematic migrate plan ./schemas/services/shop-db --from-ref origin/main --format markdown --fail-on destructive,compat
superschematic migrate plan ./schemas/services/shop-db --from-ref origin/main --rename order.total=order.amount --out plan.json
superschematic migrate plan ./schemas/services/shop-db --from applied-model.json --out plan.json
superschematic migrate plan ./schemas/services/shop-db --print-model > model.json
superschematic migrate plan ./schemas/services/shop-db --dialect sqlite --from-database legacy.db --drop view:order_totals --out plan.json
superschematic migrate plan ./schemas/services/shop-db --dialect sqlite --from-database legacy.db --drop view:order_totals --print-model > legacy-model.json
superschematic migrate plan --documents shop.schema.json --dialect sqlite --from applied-model.json --out plan.json
superschematic format --to=json --stdout ./src/shop.schema.ts | superschematic migrate plan --documents - --from applied-model.json
superschematic migrate plan --request - < request.json > response.json
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--from` | none | the previous version: another checkout of the service directory, or a model JSON file as `superschematic-migrate status --model` prints it |
| `--from-ref` | none | the previous version: the schemas root at this git ref, read with `git archive`; cannot be combined with `--from` |
| `--from-documents` | none | a published schema document to compare Behaviors with `--from <model.json>`. Repeat for each document |
| `--timer-snapshot` | none | JSON file of [pending timers](/superschematic/reference/migrations/#count-pending-timers) for the review |
| `--from-database` | none | the previous version: a SQLite file built by hand, read into a model through `superschematic-migrate inspect`; needs `--dialect sqlite`, and cannot be combined with `--from` or `--from-ref` |
| `--drop` | none | with `--from-database`: an object of the file that a model has no form of, for the plan to drop first, as `trigger:<name>`, `view:<name>` or `virtual-table:<name>`; repeatable |
| `--rename` | none | a rename: `old=new` for a table, `oldTable.oldColumn=newTable.newColumn` for a column; repeatable |
| `--reader` | none | an API or General service directory outside the schemas root whose `@source` views read the database; repeatable |
| `--dialect` | `postgres` | the database dialect: `postgres`, or `sqlite` for a service whose `outputs.sql.dialects` lists it |
| `--out` | none | write the plan JSON, in canonical form, to this file |
| `--format` | `sql` | print the plan as `json`, `sql` or `markdown`, or use `behaviors` for a separate JSON [Behavior review](/superschematic/reference/migrations/#review-behavior-changes) |
| `--fail-on` | none | hazard classes, comma-separated, or `all`; exit 1 when the plan has a hazard of one that no `--allow` names |
| `--allow` | none | a hazard id `--fail-on` lets pass; repeatable |
| `--print-model` | false | print the new version's model as canonical JSON, for `superschematic-migrate adopt`, and plan nothing; takes none of the plan flags. With `--from-database` it prints the file's model, and takes the `--rename` and `--drop` the plan from the file is given |
| `--database-url` | `$SUPERSCHEMATIC_QUERIES_DATABASE_URL`, else Postgres in Docker | a Postgres server whose role may create a database, which the new version's queries are prepared on |
| `--documents` | false | take the new version as the arguments: one DB service's schema documents, as `format --to=json` writes them, or `-` for stdin |
| `--service` | the name the documents share | with `--documents`, the DB service development mode's General documents lower into |
| `--request` | none | answer the plan request in this file, or on stdin with `-`, with one line of JSON on stdout |
| `--naming` | `<service-dir>/../../superschematic.toml`; with `--documents`, the one found walking up from the first document | naming config file |

## `migrate export --database-url <url> --out <service-dir>`

Write a runtime database's schemas as a compiled project's DB service
(D117). It reads the record of the database's last publish,
`superschematic_runtime`, and the model the publish took the database to,
through `superschematic-migrate record` on `PATH` or where
`$SUPERSCHEMATIC_MIGRATE` names it, and writes `schema.config.ts`, a
`src/<type>.schema.ts` per published document in the table form, and
`model.json`, the recorded model. No row moves: the build's first plan,
`migrate plan <service-dir> --from <service-dir>/model.json`, is empty
unless the compiler changed
([Export a runtime database](/superschematic/reference/migrations/#export-a-runtime-database)).

It refuses a service whose types point at a compiled service's in the same
database (#1325), and names the members that do: a build resolves a relation
within one service. Publish the types without those members first, or write
the types into the compiled service's schemas.

```
superschematic migrate export --database-url runtime.db --out schemas/services/notes-db
superschematic migrate export --database-url postgres://migrator@db/tasks --out ./tasks-db
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--database-url` | `$DATABASE_URL` | the runtime database: a `postgres://` URL, a SQLite file or a `d1://` URL, as the runner takes it |
| `--out` | (required) | the service directory to write |
| `--naming` | the `superschematic.toml` found walking up from `--out` | naming config file |
| `--force` | false | replace files that exist |

## `migrate analyze [<service-dir>]`

Classify a migration by how safe it is to deploy, and give it a digest a
deploy approval pins (#770). It plans the DB service against
`--from` or `--from-ref` as `migrate plan` does, or reads a raw SQL file
with `--sql <file>` (`-` for stdin), and sorts each statement into one of
three verdicts:

- `safe`: additive only.
- `warn`: a lock, a compatibility hazard, or destructive DDL that
  `--allow` or `--allow-destructive` let pass.
- `blocked`: destructive DDL nothing allowed, such as `DROP TABLE`,
  `DROP COLUMN`, `TRUNCATE`, a `DELETE` or `UPDATE` with no `WHERE`, or
  any of these inside a `rawSql` step.

The report carries a deterministic `sha256:<hex>` `migrationHash` of the
statements. It exits 1 when the verdict is `blocked` and 0 otherwise.
`builder mcp`'s `builder.analyze_migrations` tool runs the same analysis
([below](#builder-mcp)).

```
superschematic migrate analyze ./schemas/services/shop-db --from-ref origin/main --json
superschematic migrate analyze --sql ./migrations/0042_drop_legacy.sql --allow-destructive
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--from` | none | the previous version: another checkout of the service directory, or a model JSON file |
| `--from-ref` | none | the previous version: the service as it is at this git ref |
| `--sql` | none | analyze this raw SQL migration file, or stdin with `-`, in place of planning a service directory |
| `--dialect` | `postgres` | `postgres` or `sqlite` |
| `--rename` | none | a rename, as `migrate plan` takes it; repeatable |
| `--reader` | none | an API or General service directory outside the schemas root whose `@source` views read the database; repeatable |
| `--allow` | none | a finding or hazard id that does not block; repeatable |
| `--allow-destructive` | false | downgrade every destructive finding from `blocked` to `warn`, as the operator's acknowledgement |
| `--json` | false | print the report as JSON in place of Markdown |
| `--naming` | `<service-dir>/../../superschematic.toml` | naming config file |

## `queries verify <service-dir>`

Prepare each declared query (`@query`) of the DB service on Postgres and
write its `queries.lock` ([Declared queries](/superschematic/reference/declared-queries/#verification)).
It applies the service's `create.sql` to a database of its own, prepares
each statement of each query, every order's and both of a page's, and
compares what Postgres describes with the declared types: each
parameter's type, each result column's name and type, and that a row
field that is not `Nullable<T>` reads a column that is never null (a
projection's view's column of a required field is). Each
problem names its query; a statement Postgres refuses is reported with
its message. A query that returns one row, or one or none, whose SQL
shows it may return more fails the load first, as it fails `check`. With none it writes `queries.lock` beside the schema config,
which `check` and `build` then hold the queries to with no database; a
service with no queries has its lock removed.

A query that runs on SQLite, in a service whose `outputs.sql.dialects`
lists it, is also prepared on an in-memory SQLite database holding the
service's SQLite `create.sql`, which checks that it prepares and that its
columns are the row's fields by name (#665).

The statements are prepared by the migration runner,
`superschematic-migrate describe`, on `PATH` or where
`SUPERSCHEMATIC_MIGRATE` names it.

```
superschematic queries verify ./schemas/services/finances-db
superschematic queries verify ./schemas/services/finances-db --database-url postgres://postgres:secret@localhost:5432/postgres
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--database-url` | `$SUPERSCHEMATIC_QUERIES_DATABASE_URL`, else Postgres in Docker | a Postgres server whose role may create a database: verify creates one there and drops it. Without either, it runs the image `stack dev` runs, pgvector's when a table has a vector column |
| `--naming` | `<service-dir>/../../superschematic.toml` | naming config file |

## `json-schema`

Print the JSON Schema the JSON and YAML readers validate against. The
schema is generated by reflection from the IR structs, so unknown keys
and unknown decorator names fail validation. A binary that links
extensions includes their kinds, decorators, documents and behaviors: a
type's `behaviors[].name` is one of the registered behaviors, and each
`config` is held to that behavior's config schema. A type's `display` is
held to the schema of `@display`'s argument, which the core registers.

A binary whose extension registers a
[capability profile](/superschematic/extending/write-an-extension/#a-curated-subset-of-the-core)
prints the schema narrowed to it: `kind`, `behaviors` and `bundles` list
what the profile allows, and a node has no property that only prohibited
decorators and type wrappers write. The readers validate a file against
the schema that is not narrowed, and the load then names the profile and
each construct it prohibits.

```
superschematic json-schema
superschematic json-schema --config
superschematic json-schema --task-file
superschematic json-schema --check-report
superschematic json-schema --naming ./schemas/superschematic.toml
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--config` | false | emit the `schema.config.{json,yaml}` JSON Schema instead |
| `--task-file` | false | emit the JSON Schema of the task file a Tasks service's build writes instead ([Tasks](/superschematic/guides/tasks/#read-the-file)) |
| `--task-plan` | false | emit the JSON Schema of the plan `tasks plan` prints instead |
| `--check-report` | false | emit the JSON Schema of the document [`check --json`](#check-service-dirservices-root) writes instead |
| `--naming` | built-in names | naming config file; this command has no service directory to discover one from |

The output of the core with no extension linked, under the built-in
names, ships in the `@superschematic/schema-ir` npm package as
`schema-file.json`, next to TypeScript types for the same documents:

```ts
import type { Document, SchemaFile } from "@superschematic/schema-ir/schema-file";
```

The types leave open the parts a binary's registry closes: the extension
slots, the documents, the schema kinds, the MCP invocation policy key and
the behavior names and configs. The JSON Schema gives the policy key its
default, which the readers fill in for a visible tool that omits it. The
readers also drop a property that holds a value the IR cannot tell from an
absent key, such as `false` or an empty string or list, and the JSON
Schema gives each such property that value as its default. A behavior's
`config` of `{}` is stored as no config, and its default is `{}`.
`@superschematic/schema-runtime`'s
`SchemaFileLoader` loads schema files against this output, or against a
binary's own.

## `format --to=ts\|json\|yaml <file>`

Convert one schema file between the three authoring formats through the
Schema IR. The file is read by its format's frontend and written back by
the target format's writer, preserving definitions and comment metadata.
A comment the TypeScript writer would lose lines of when the file is read
back, such as a banner of rule lines, is refused rather than dropped
(#677).

JSON and YAML files convert standalone. A TypeScript file is read in the
context of its service (the directory holding `schema.config.*`), since
decorators and types resolve through the compiler. Definitions that
belong to the file convert; service-level definitions that TypeScript
cannot attribute to a file (enums, scalars) ride along with the
service's first schema file.

The input's format comes from its extension: `.schema.ts`,
`.schema.json`, or `.schema.yaml` or `.schema.yml`. Converting a file to
its own format fails. The converted file is written next to the input as
`<name>.schema.<format>`. An existing file is not overwritten without
`--force`. `--stdout` prints the conversion instead.

```
superschematic format --to=yaml ./src/orders.schema.json
superschematic format --to=ts ./src/orders.schema.yaml --stdout
superschematic format --to=json ./src/orders.schema.ts --force
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--to` | (required) | target format: `ts`, `json`, or `yaml` |
| `--stdout` | false | print the conversion instead of writing a file |
| `--force` | false | overwrite an existing output file |

`format` discovers `superschematic.toml` by walking up from the file.
There is no `--naming` flag.

`--to=ts` writes a General file's type that composes behaviors on the
type, development mode's `@behavior` form, as the table it publishes as
in runtime and compiled mode (D117): a class keyed by `id` where it marks
no key, a behavior whose declaration names a value field as that field's
type (`status: Workflow<{ ... }>`), every other behavior one the class
implements, and descriptions as comments. The file then belongs to a DB
service. A type with a field named as such a value field is refused.

The file is read with the binary's registry, so a file that uses a linked
extension's kind, decorators, documents or behaviors converts across JSON,
YAML and TypeScript. Node-level extension data (on types, fields, operation
sets and operations) renders to `ts` as the linked extension's registered
decorators, with `ClassRef` arguments emitted as bare class identifiers;
schema-level extension data and sidecar documents have no TypeScript
authoring form, so converting such a file to `ts` fails instead of dropping
them. It writes a General schema type's
behaviors as `@behavior` decorators, and a table's as `implements` uses
and field types (`status: Workflow<{ ... }>`). It imports each scalar namespace from the npm
package the linked extension's scalar catalog names for it (`Acme` from
`@acme/schema`), and the others from superscalar. A file with a scalar
that superscalar does not have, in a namespace no catalog names a package
for, fails to convert to `ts`, since the import would not resolve.

A table's feature declarations convert to `ts` as the decorators they are
read from: `@calendarSource`, `@event`, `@notifier`, `@channelIdentities`,
`@references`, `@attachments`, `@searchable`, `@audience`,
`@accessGrants`, `@accessLog`, `@party`, `@conversations`,
`@runRequests` and `@agents`, an operation's `@autonomy`, an `@envVars`
class's `@providers` and a field's `@decrypted({ permission })`. The
fields and tables the build adds for each are left out, and reading the
file back adds them again. A class a decorator names as a value, such as
the queue `@attachments` releases on, is written before the class that
names it. A class whose name is a scalar namespace's, as a `@party` table
named `Contact` is, makes the writer import that namespace under an alias
(`Contact as ContactScalars`). A field `Aliased` keeps is written as
`Aliased<string, C>`, from the behavior's declaration in the binary's
registry.

## `behaviors --out <dir>`

Write the declaration of every behavior the binary registers into the
crate that implements it on the behaviors' core: one `<name>.behavior.json`
per behavior, the same declaration the Go package embeds and registers.
The Rust implementation embeds that copy (`include_str!`), so the core and
the compiler read one declaration. Other `*.behavior.json` files in the
directory are removed. `--package` and `--extension` narrow what is
written to the behaviors whose registration names one npm package and
the ones one extension registered.

A copy is canonical rather than the source bytes: the declaration's keys
in `BehaviorDeclaration`'s order, each JSON Schema's object keys sorted
with number literals as written, two-space indents and a final newline.
It changes only when the declaration does.

```
superschematic behaviors --out runtime/engine/rust/rules-behaviors/declarations
superschematic behaviors --out runtime/engine/rust/rules-behaviors/declarations --check
my-schematic behaviors --extension my --out crates/my-rules/declarations
my-schematic behaviors --extension my --out crates/my-rules/declarations --check
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--out` | (required) | the directory the copies go in |
| `--check` | false | write nothing; fail, naming each file, when a copy differs, is missing, or is no registered behavior's |
| `--package` | every behavior | only the behaviors whose registration names this npm package; fails, naming the packages there are, when none does |
| `--extension` | every behavior | only the behaviors this extension (its `Name()`) registered; fails when it registers none |
| `--naming` | built-in names | naming config file; this command has no service directory to discover one from |

It is a command of the binary, not a tool in the core module, because an
extension's declarations are registered only in its own binary: an
extension's copy comes from it, into the crate whose hooks run its
behavior on the behaviors' core (its registration's `Rules` crate).
acme.Rating's rules are declarative, so no crate implements it and acme
keeps no copy. The core binary writes every behavior the core declares
into the behaviors' core's crate
(`runtime/engine/rust/rules-behaviors/declarations`), which reads the
copies of those it implements in place (`make behaviors`; `make
behaviors-check` in CI). The engine's crates carried their own packages'
copies until the engine went (D103, #587). Without `--extension`, an
extension's binary writes the core's declarations beside its own.

## `stack init [<services-root>]`

Write a Stack service over a tree that already has API services, with a
local environment, a gcp one when given a project and a region or a
cloudflare one when given an account, and the ignore rules a stack needs.
It writes files and nothing else. The design is section 11.1 of
[docs/stack-model.md](https://github.com/parable-work/superschematic/blob/main/docs/stack-model.md),
and D59 records it; [Stacks](/superschematic/guides/stacks/#start-a-stack)
walks through it.

1. Write each service's sentinel, as a build does, and discover the
   services under `<services-root>`: without one, `./services` when the
   working directory holds `superschematic.toml`, else `./schemas/services`.
2. Read each API's operations. An API is exposed when an end user or a
   third party calls one of its operations: one whose service clause,
   its own or its set's, is none or `@allowService`. An API whose every
   operation is `@requireService`, or that has none, is internal. Each
   API a site calls is exposed.
3. Ask for each value no flag gives, at a terminal.
4. Write `<services-root>/<name>/`: `package.json` when the first API
   that has a `tsconfig.json` also has one, `tsconfig.json` extending
   that API's base, `schema.config.ts`, `src/stack.schema.ts`, whose
   `@stack` deploys every API and every Site service and exposes as step 2
   decided, and every app of an API it deploys, `{ of: <Api>, app:
   "<Class>" }`, since no one reaches an app it does not expose (D78), with `Dev` on the local target and the cloud environment, and
   the cloud target's values and settings types read from the JSON Schemas
   it registers: `src/gcp-target.ts` for a gcp environment,
   `src/cloudflare-target.ts` for a cloudflare one (D64).
5. Add the ignore rules to the `.gitignore` that covers the schemas root,
   the nearest at or above it in its repository, else a new one in the
   schemas root, anchored there: `/dist/*`, `!/dist/bun.lock` and
   `/.superschematic/`. A `/dist/` or `/dist` rule there becomes
   `/dist/*`. When git still ignores the lockfile after them, because a
   broader rule ignores the output root, it adds `!/dist/`; when another
   rule ignores the lockfile itself, it names the rule. A rule already
   there is not added again.
6. Load the stack and resolve each environment as the `stack` generator
   does, and print what it wrote and why, each problem that does not
   resolve yet, and the next commands: `superschematic stack dev
   --environment Dev` and `superschematic stack bootstrap <environment>`,
   each naming the stack's directory when the stack commands would not
   find it on their own.

At a terminal, init asks for the name, whether to add a gcp environment
and its name, project and region, and, when you add none, whether to add
a cloudflare environment and its name and account, whether to turn the
GitHub workflow on, and what to expose. Each question shows its default in brackets: the
tree's, or the project and region gcloud's active configuration names
(`project`, then `run/region` or `compute/region`), read with no stdin and
a ten-second deadline, and skipped without `gcloud`. Without a terminal,
each value comes from its flag or its default, and a gcp environment needs
both `--gcp-project` and `--region`. A cloudflare environment's one value
is its account, 32 hexadecimal digits from the dashboard; bootstrap
records the rest.

It refuses a tree with no API service; a tree with a Stack service, unless
`--force`; a name that is another kind of service's; a gcp project
beside a Cloudflare account, since init writes one cloud environment; and
a gcp or cloudflare environment in a binary that does not link its target,
the core alone.

```
superschematic stack init
superschematic stack init --gcp-project acme-staging --region us-east1 --ci github
superschematic stack init --cloudflare-account 0123456789abcdef0123456789abcdef --ci github
superschematic stack init ./schemas/services --name shop-stack --expose shop-api --force
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--name` | the first word the deployed services' names share, then `-stack`; else the naming file's `npm_scope`, then `-stack`; else the project directory's | the Stack service's name and directory |
| `--gcp-project` | none | the Google Cloud project of a gcp environment |
| `--region` | none | the gcp environment's region, such as `us-east1` |
| `--cloudflare-account` | none | the Cloudflare account of a cloudflare environment: its id, 32 hexadecimal digits |
| `--environment` | `Staging` | the cloud environment's name, a class name |
| `--ci` | none | the CI renderer `outputs.ci` turns on, `github` |
| `--expose` | the APIs end users and sites call | the API services to expose, comma-separated, or `none` |
| `--force` | false | write the stack though the tree has one: replace the Stack service of the same name, its config and `src`, or add another |
| `--naming` | `<services-root>/../superschematic.toml` | naming config file |

## `stack dev [<stack-service-dir>]`

Run an environment of a stack on the `local` target until Ctrl-C. The
design is section 8.3 of
[docs/stack-model.md](https://github.com/parable-work/superschematic/blob/main/docs/stack-model.md).

1. Build the Stack service and every service it reaches, each with its
   dependencies, as `build --with-deps` builds one service; the stack
   builds last.
2. Read the environment the build resolved to
   `<out>/stack/<stack>/<environment>/environment.json`: `--environment`,
   or the stack's one environment on the local target (below for an
   environment on another target). When the stack
   [adds to an image](/superschematic/guides/stacks/#add-to-an-image),
   print once the packages and the extending Dockerfile each deployable
   names: dev runs each as a process on this machine and installs
   nothing (D144).
3. Start the environment's Postgres container,
   `superschematic-<stack>-<environment>-<checkout>-postgres`, published on
   127.0.0.1 only, and create a database per DB schema it hosts.
   `<checkout>` is six hexadecimal digits of a hash of the environment's
   state directory, `<schemas-root>/.superschematic/local/<stack>/<environment>`,
   so each checkout of the repository runs containers of its own, and
   keeps them from run to run. A container of the environment that an
   older superschematic named without a checkout is left as it is, with
   its data: dev prints the `docker rm` that removes it. A DB schema that
   lists `sqlite` first is a SQLite file instead,
   `<state directory>/databases/<database>.sqlite`. A stack with a
   bucket also gets a fake-gcs-server container, a bucket whose settings
   say `platform: "local.directory"` a directory
   `<state directory>/buckets/<bucket>` instead
   ([In a directory](/superschematic/guides/buckets/#in-a-directory)), and one with a memory
   store a Valkey container,
   `superschematic-<stack>-<environment>-<checkout>-memorystore`, with no
   persistence, which every store of the environment shares
   ([Memory stores](/superschematic/guides/memory-stores/#run-it-locally)).
4. Migrate each database to its schema's model: a plan from the model the
   database recorded, applied with `superschematic-migrate`, expand and
   contract back to back. The runner must be on `PATH`, or named by
   `SUPERSCHEMATIC_MIGRATE`; [Schema migrations](/superschematic/reference/migrations/)
   says how to install it.
5. Build each Go server's entrypoint module at
   `<out>/server/<stack>/<server>` with `go build`, and for the TypeScript
   servers run `bun install` once in `<out>`, the root of their Bun
   workspace, which writes `<out>/bun.lock` or brings it up to date, as
   your own install would; the project commits it. Start each server with its resolved config and `PORT`,
   callees first, a TypeScript one as `bun main.ts` in its entrypoint
   package at the same place, and wait until it answers `/readyz`. A Rust
   server's crate at the same place builds with `cargo build --release
   --locked`, or, with `--rust-codegen cranelift`, in the dev profile with
   nightly's Cranelift backend. Each
   line a server prints is printed with its name in front. Go servers need
   `go` on `PATH`, TypeScript servers `bun`, and Rust servers `cargo`. In a project
   whose naming file names no superscalar checkout (`[paths] scalar_go`),
   a release of superschematic first fetches the static archives it ships
   for this machine's platform, as [`env`](#env-variable) does, and the
   Go builds take `CGO_LDFLAGS` pointing at them, after any you set.
6. Build each worker's entrypoint module at `<out>/server/<stack>/<worker>`
   the same way, a TypeScript worker's package needing no build, and start
   it with the servers of its wave, a TypeScript one as `bun main.ts`: a process with
   no port, ready once it starts, with `WORKER_CONCURRENCY` set to the
   concurrency the environment gives it, each line it prints with its name
   in front. One process runs whatever the worker's `instances`, and none
   for a worker the environment turns off.
7. Build each job's entrypoint module at `<out>/server/<stack>/<job>` the
   same way, a TypeScript job's package needing no build, and run each job
   that has a schedule in the environment on it, a TypeScript one as `bun
   main.ts`, in its time zone: never two runs of one job at once, a run stopped
   at the job's timeout and run again up to its retries, each line it
   prints with its name in front. A job whose settings set `onDeploy` runs
   once after the last rollout wave, and dev waits for it before it prints
   its summary. A job's run never stops the environment.
7. Build each site once, `bun run <build>` in its package after the same
   install, once the servers it calls are ready, and serve the directory
   its build wrote from a file server on `http://127.0.0.1:<port>`, with
   the site's config at `/__superschematic/config.json`, each API it calls
   at its loopback URL, and its fallback for a path that names no file.
   The summary prints each site's URL. An edit to such a site needs
   `--watch` or another `stack dev`. A site whose config names a dev
   server (`site.dev`) runs it
   instead, unless `--build-sites`: `bun run <command>` in its package,
   with `PORT` its port, behind a proxy on the site's port that serves the
   dev server, WebSocket upgrades among its requests, and each API the site
   calls under `/api/<service>`, so the page, its hot reload and its APIs
   share one origin and a cookie session needs no CORS (D82;
   [static sites](/superschematic/guides/static-sites/#with-a-dev-server)).

Dev stays in the foreground until Ctrl-C or, without `--watch`, until a
server, a worker or a site's dev server exits, then stops the sites, the
servers and the workers, callers first,
and the containers, which keep their data for the next run: the
databases, and the buckets' objects. The memory store's container keeps
none: its keys go when it stops. `--remove-data` removes the
checkout's containers and their data instead, and no other checkout's,
the memory store's container among them.

A secret a server reads comes from
`<schemas-root>/.superschematic/local/<stack>/<environment>/secrets.env`, a
line per secret, `<Type>.<FIELD>=<value>`, such as
`PaymentsSecrets.STRIPE_KEY=sk_test_...`. A value that is not plain is a Go
quoted string. The `.superschematic` directory ignores itself in git, and
also holds the Ed25519 key pair each server signs its calls to another
with; no secret and no private key reaches the output root.

An environment that builds as one binary (D116) runs as the one process
it is: `--environment` names it, or it is the stack's one such
environment when the stack has none on the local target. Dev migrates
each database's SQLite file under the state directory with
superschematic-migrate, from the model the file recorded to the schema's,
builds the binary as `stack build` builds one that is no release, and
runs it on `127.0.0.1` at the environment's port until Ctrl-C. It needs
cargo, and Bun for a site, and no Docker. The console serves over it as
over a local environment, reading and changing the binary's SQLite files
with the migration runner, with the binary's lines as the process
`binary`; it runs no job, as the binary runs none.

`--runtime workerd` runs the local environment's TypeScript servers, jobs
and workers as Workers in one local `workerd` process, in place of a `bun
main.ts` each (#1085): the runtime is `--runtime`, else
`SUPERSCHEMATIC_LOCAL_RUNTIME`, else the environment's `local: { runtime }`,
else `bun`. Both targets look for `workerd` in `SUPERSCHEMATIC_WORKERD`,
then on `PATH`, then in `node_modules/.bin` from the stack and output
directories up through their parents
([TypeScript on workerd](/superschematic/guides/stacks/#typescript-on-workerd)).

An environment on the [workerd target](/superschematic/guides/stacks/#self-host-on-workerd)
runs too: dev bundles it with Bun and serves it with `workerd serve` on
`127.0.0.1`, applies its D1 databases' migrations through the bundle's
admin hook, and keeps its data in the state directory's `workerd-data`,
which `--remove-data` removes. The console serves over it read-only:
it reads each D1 database's SQLite file, which workerd keeps under
`workerd-data/d1/D1Database/`, with the migration runner, shows the
migration status as the model dev applied, keeps workerd's lines as the
process `workerd`, and retries, drops and runs nothing. What the
environment places off the target, on a `tailscale.host` say, dev lists as
`not run`, and it refuses an environment that places everything elsewhere.

With no `--environment`, dev runs the stack's one environment on the
local target; a stack with none runs its one environment that builds as
one binary, and a stack with neither its one environment on the workerd
target.

Without a directory, dev runs the working directory when it is a Stack
service, else the one Stack service under `./services` when the working
directory holds `superschematic.toml`, else under `./schemas/services`. A
local environment needs Docker for its containers, Go, Bun for a
TypeScript server or site, and cargo for a Rust one.

Without `--watch`, dev builds once: an edit reaches the environment
through another `stack dev`, which builds the services the edit affects,
but for a site's that its dev server reloads. With it, dev builds every
service of the stack as it starts and [applies each
edit](#stack-dev---watch) while it runs.

```
superschematic stack dev ./schemas/services/shop-stack
superschematic stack dev ./schemas/services/shop-stack --watch
superschematic stack dev ./schemas/services/shop-stack --environment Dev --remove-data
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--environment`, `-e` | the stack's one local environment, else its one binary environment, else its one workerd environment | the environment to run: on the `local` target, one that builds as one binary, or one on the `workerd` target |
| `--out` | `<schemas-root>/dist` | output root for generated artifacts; the provisioner renders its program to `<out>/program/<stack>/<environment>` |
| `--remove-data` | false | on exit, remove the checkout's containers of the environment and their data, the Postgres databases and the buckets' objects, and the SQLite files and the buckets' directories, instead of stopping them (a memory store keeps no data either way); `--remove-database` is its earlier name |
| `--watch` | false | [apply each edit](#stack-dev---watch) to a schema or to the code the environment runs |
| `--interval` | `200ms` | with `--watch`, how often to look for edits |
| `--build-sites` | false | build each site once and serve its files, a site with a dev server too, as a deploy does, in place of running its dev server |
| `--console-port` | a port shifted by the checkout | serve the console, its pages and their API, over the environment on `127.0.0.1` at this port; 0 serves none (below) |
| `--rust-codegen` | `$SUPERSCHEMATIC_RUST_CODEGEN`, else the naming file's `[rust] dev_codegen_backend`, else `llvm` | the Rust codegen backend of the environment's local Rust builds: `llvm`, or `cranelift` for nightly's cg_clif dev profile, which compiles faster and runs slower |
| `--runtime` | `$SUPERSCHEMATIC_LOCAL_RUNTIME`, else the environment's `local: { runtime }`, else `bun` | the runtime of a local environment's TypeScript servers, jobs and workers: `bun`, or `workerd` |
| `--naming` | `<stack-service-dir>/../../superschematic.toml` | naming config |

Dev serves the console over the environment it runs (#700): its pages at
`http://127.0.0.1:<port>/`, which the binary carries, and their API under
`/api/`. The port is derived from the stack, the environment and the
checkout, and shifted by the checkout as the servers' ports are, so two
worktrees each serve their own; dev prints it once the environment is
up. `--console-port` names another port, and `--console-port 0` serves
no console. A console that cannot start, as when another process holds
its port, is reported, and the environment runs on without it. It
answers only a request addressed to a loopback host, and the pages load
nothing from another origin.

| Page | What it shows |
| --- | --- |
| Environment | the deployables; each database with its DB services' tables; the queues and the workers that drain each; the jobs and their schedules |
| Migrations | each DB service's migration status, read with `superschematic-migrate status --json`, and whether the applied model is the one this build migrates to |
| A table | its rows, a page at a time, through the schema's types: each column's field and type, the filters its repository has (`eq`, `ne`, `in`, `notIn`, `ilike`, `gt`, `gte`, `lt`, `lte`, `isNull`, as its kind takes them), and an order by any column that compares |
| A queue | how many of its messages are waiting, claimed, done and dead, and each state's messages; on the dead ones, retry and drop |
| A job | its schedule, the runs stack dev started (its schedule's, at its start, and on demand) with each one's tries and outcome, and Run now |
| Output | each process's lines as dev prints them, new ones as they come, a line that carries a trace's ID linked to the trace |
| Traces | every process's lines that carry one trace's ID, in the order they were written: a request, the calls it makes, and the workers that handle the messages it enqueues |

The console reads a table's rows with the migration runner,
`superschematic-migrate read`, in a transaction that cannot write: a
`READ ONLY` transaction on Postgres, a SQLite file opened to read alone.
A column of an `Encrypted<T>` or `@secret` field is shown masked: the
read asks the database only whether it holds a value, so the value never
leaves it, and such a column is filtered by `isNull` alone. A history
table's row image leaves out the masked columns' keys. Revealing a value
is not built yet.

What the console changes is what the command line may: it retries or
drops a queue's dead messages with the document `stack queue retry` and
`drop` run, and runs a job as `stack run` does, its lines in dev's
output. A write is a `POST` that carries the header
`X-Superschematic-Console: write`, which a page of another origin cannot
send, from the console's own origin. In an environment whose values set
`production` the console changes nothing, nor over a workerd
environment, where `writes` is false and a write is refused.

| Request | Answers |
| --- | --- |
| `GET /api/environment` | what the environment places: its deployables, each database with each DB service's tables in the database's types (each column's `field`, `fieldType`, `filters` and `sortable`, a column of an `Encrypted<T>` or `@secret` field marked `masked`, and a history table's row image naming them in `maskedKeys`), its queues and its jobs; `writes`, whether the console may change anything |
| `GET /api/deployables[/<name>]`, `/api/databases[/<name>]`, `/api/queues`, `/api/jobs` | each list, or one of it |
| `GET /api/databases/<name>/migrations` | each DB service's migration status |
| `GET /api/databases/<name>/services/<service>/tables/<table>/rows` | a page of the table's rows: `filter=<column>:<op>:<value>` (repeated; `in`'s values separated by commas, `isNull`'s `true` or `false`), `order=<column>`, `desc=true`, `limit` (50, up to 500) and `offset`; each row is its values in `columns`' order, a masked column's `{"masked":true}` or `null` |
| `GET /api/queues/<service>/<Queue>` | the count of its messages in each state: `ready`, `claimed`, `done`, `dead` |
| `GET /api/queues/<service>/<Queue>/messages?state=<state>` | a page of its messages in the state, as a table's rows, the oldest enqueued first |
| `POST /api/queues/<service>/<Queue>/retry`, `/drop` | `{"ids": [...]}` or `{"all": true}`: what `stack queue retry` and `drop` do |
| `GET /api/jobs/<job>/runs`, `POST /api/jobs/<job>/run` | the job's runs, the latest first; one run, started and answered at once (202) |
| `GET /api/processes`, `/api/processes/<name>/output?after=<seq>` | the processes and the last lines each wrote, or those after a line |
| `GET /api/traces`, `/api/traces/<trace id>` | the traces the kept lines carry, and one trace's lines |

A server writes its request's `trace_id` in each JSON line only while
traces are on, with the `OTEL_` variables of the [traces
guide](/superschematic/guides/traces/) in the shell that runs dev.

A local environment sets each container's image and host port with its
values, Postgres's, the storage emulator's and the memory store's
(`memoryStoreImage`, `memoryStorePort`), and a server's port with
its settings; a port it leaves out comes from a hash of the stack, the
environment and the server, shifted by the checkout, so it stays the same
from run to run and two checkouts run the environment side by side. A
port the environment sets is the same in every checkout, so only one
checkout at a time can run an environment that sets one:

```ts
@environment({
  target: "local",
  local: { postgresImage: "postgres:16-alpine", postgresPort: 55432, storagePort: 54443 },
  settings: [{ of: ShopApi, port: 8080 }],
})
export abstract class Dev {}
```

### `stack dev --watch`

With `--watch`, dev looks for edits every `--interval` while the
environment runs, and applies each to it. It watches:

- what [`check --watch`](#check---watch) watches, the files of the
  project's imports among it, and the project's behaviors;
- the code each server, worker, job, app and built site is built from, in
  the language's own files: the implementation, and the packages of your
  repository it reaches through a `go.mod`'s `replace`, a crate's `path` or
  a workspace package's dependencies. Tests, `node_modules` and build
  output are left out;
- the environment's `secrets.env`.

An edit is over once two looks find the same files, so a branch checked
out or a file a tool formats is one edit. A schema, a config or the naming
file saved once dev began to read the project, before its first build or
during it, is the first edit it applies. Dev then:

1. checks the services the edited files belong to and the ones that
   depend on them, and prints what it finds for those the stack reaches;
2. generates them again, and the stack. An edit to an implementation
   generates nothing, unless the output root builds from
   [a copy of it](/superschematic/guides/stacks/#the-generated-server);
3. builds every server, worker and job, and each built site whose files changed;
4. plans the migration of each database whose schema changed, and applies
   them;
5. restarts each process whose code or config is not what it was, callees
   first, and leaves every other one running.

It prints each service it builds and each process it restarts as it does at
its start, and then one line for the edit:

```
13:03:32 changed: schemas/services/shop-db/src/shop.schema.ts; migrated shop-db; restarted shop-api; replaced job shop-orders-ship-orders; kept 3 (4.7s)
```

An edit that does not check, generate, build or plan changes nothing:
dev prints the error and `not applied`, the environment runs on as it was,
and the next edit tries again. No edit ends the command.

A migration that deletes data, such as a dropped column's, is held, with
every change of its edit:

```
shop-db: destructive:table/product/column/weight: Dropping product.weight deletes the values of Product.weight.
13:03:37 changed: schemas/services/shop-db/src/shop.schema.ts; held: this edit's migration deletes data. Restart stack dev to apply it, or undo the edit. (2.8s)
```

So is one that a row your database holds may refuse, such as a required
column with no default: dev holds it when the table has rows, and applies
it when the table is empty.

```
shop-db: data-dependent:table/product/column/sku: Product.sku is required and has no default: adding it fails when product has rows.
13:03:41 changed: schemas/services/shop-db/src/shop.schema.ts; held: rows of product may refuse this edit's migration. Change or undo the edit, or restart stack dev, which tries the migration and does not start if a row refuses it. (2.8s)
```

Until you do one or the other, later edits are held with it. The start of
`stack dev` applies every migration, with `--watch` or without, and ends
with the error when a row refuses one, which may leave it unfinished
(below). A required column with no default always fails on a table with
rows: make the field optional, or give it a default. Where the rows can be
put right, such as the duplicates of a field that becomes unique, put them
right and start `stack dev` again.

A migration may still fail as it applies, such as on raw SQL the schema
declares. Dev prints the error and `not applied`, restarts nothing, and
says what the migration left:

- It changed nothing, because its first step failed: change or undo the
  edit.
- It added what the edit adds, and stopped before it removed anything: put
  right what stopped it and save again, or save another edit, which takes
  its place.
- It began and did not finish, so the database holds part of the edit. Put
  right in the database what stopped it, such as duplicate rows or a table
  that is missing, and save the edit again as it was. That finishes the
  migration, and is not held, even where it deletes data. No other edit to
  that schema applies before, and the same edit with its raw SQL corrected
  is another edit: where the SQL is what is wrong, start over without the
  environment's data, with `--remove-data`.

Undo an edit whose migration did not finish, and the environment runs on:
dev prints that the migration is unfinished and applies edits that leave
that schema alone. Once the migration has begun to remove what the edit
removes, undoing the edit brings none of that back, and may be refused too.
A start of `stack dev` goes by the same rules.

A Go or Rust server answers until its next version is built. A TypeScript
one runs from its source, with no build that could fail first, so an edit
that breaks it takes it down until the next edit starts it: `did not start
shop-cart`. Dev stops a server as Ctrl-C does: it finishes the requests it
holds, for up to ten seconds, and one sent before its next version is
ready is refused. The migration runs first, so a request the old version
still answers meets the new schema. A built site is served from a copy of
its build, so its pages change as its edit is applied, and not while that
edit is held or after it failed.

A job runs as edited from its next run on. Dev stops a run in progress,
and runs again a job whose settings set `onDeploy`. A TypeScript job reads
its source at each run. A server, a worker or a site's dev server that
exits is reported and stays down, with the rest of the environment
running, until the next edit starts it.

`--watch` runs the Go, Rust and Bun processes of an environment on the
local target. It is refused for an environment that runs as one process:
one that builds as one binary, one on the workerd target, and one whose
runtime is workerd. An edit that renames the stack or the environment, or
moves it to another target, is reported and needs another `stack dev`; so
does a new version of superschematic.

## `stack run <environment> <job>`

Run a job of an environment once, outside its schedule, wait for it, and
exit non-zero when its last try fails. `<job>` is the job's deployable: its
API service's name and its class in kebab case,
`shop-orders-ship-orders`. The design is section 8.7 of
[docs/stack-model.md](https://github.com/parable-work/superschematic/blob/main/docs/stack-model.md).

On the `local` target, run it from another terminal while `stack dev`
runs the environment. It builds no schema: it reads the environment the
last build resolved and the program `stack dev` rendered, builds a Go
job's binary from its entrypoint module, linking the release's static
archives as `stack dev` does, or a Rust job's from its crate with cargo,
or installs the workspace for a
TypeScript job's `main.ts`, so a change to the job's code is in the run, and runs it with the environment's values, secrets and keys, its
timeout and its retries, each line it prints with the job's name in front.
It refuses an environment whose Postgres container or servers do not
answer, and a job whose scheduled run goes on; `stack dev`'s schedule
skips the job's runs while this one goes on. Ctrl-C stops the run.
When the TypeScript runtime is `workerd` (`--runtime`, else
`SUPERSCHEMATIC_LOCAL_RUNTIME`, else the environment's
`local: { runtime }`), it runs a TypeScript job inside the `workerd`
process `stack dev` started, through the control address that process
records in `<state directory>/workerd/control.json`
([TypeScript on workerd](/superschematic/guides/stacks/#typescript-on-workerd)).

On a cloud target, it runs the deployed job, with the image the deploy
manifest records, or the bundle for a job whose artifact is one, through
the target's job runner. It builds nothing, and reads no `--prepared`
directory. It refuses a run whose
last deploy did not roll the job out, and a target that runs no job on
demand. On gcp it runs an execution of the job's Cloud Run job as the
last deploy left it, refusing one that runs another image than the
manifest records, as during a deploy, and waits for it to end. When the
last try fails, it reports that try's error, which it reads from the
execution's logs in Cloud Logging, and the logs' URL. On cloudflare it
starts an instance of the job's Workflow with the bundle the manifest
records, refusing an instance that runs another bundle, waits for it to
end, and reports the error the run threw.

```
superschematic stack run Dev shop-orders-ship-orders
superschematic stack run Preview shop-orders-ship-orders --param pr=123
```

It takes the flags of the commands below, `--stack`, `--naming`,
`--program-dir` and `--param`, and:

| Flag | Default | Meaning |
| --- | --- | --- |
| `--out` | `<schemas-root>/dist` | the output root the build wrote, `stack dev`'s `--out`: where `run` reads a local environment and the job's entrypoint module |
| `--runtime` | `$SUPERSCHEMATIC_LOCAL_RUNTIME`, else the environment's `local: { runtime }`, else `bun` | the runtime of a TypeScript job on the local target: `bun`, or `workerd` |

## `stack queue dead|retry|drop|backfill <environment> <queue>`

List, retry and drop the dead messages of a queue a DB service declares
([Dead messages](/superschematic/guides/queues/#dead-messages)), and
backfill it ([Backfill](/superschematic/guides/queues/#backfill)). `<queue>`
is the DB service and its `@queue` class, `shop-db.OrderPlaced`. The design
is section 8.8 of
[docs/stack-model.md](https://github.com/parable-work/superschematic/blob/main/docs/stack-model.md).

```
superschematic stack queue dead Dev shop-db.OrderPlaced [--limit 100]
superschematic stack queue retry Dev shop-db.OrderPlaced <id>... | --all
superschematic stack queue drop Dev shop-db.OrderPlaced <id>... | --all --yes
superschematic stack queue backfill Dev shop-db.OrderPlaced
superschematic stack queue dead Preview shop-db.OrderPlaced --param pr=123
```

- `dead` lists the dead messages, the oldest death first, up to
  `--limit`, and their total: each one's ID, attempts, time of death, last
  error and columns as JSON.
- `retry` makes the dead messages named, or every one with `--all`,
  ready again: due now, with no attempts and no claim, the last error
  kept until the next failure replaces it.
- `drop` deletes the dead messages named, or every one with `--all`,
  which takes `--yes`.
- `backfill` enqueues a message for each row of each table whose
  `@enqueueOnChange` names the queue that meets the trigger's `when`, as
  the trigger's insert of the row would, under the queue's `onDuplicate`,
  in one transaction that locks no table, and says how many it enqueued
  (D88). A queue no trigger enqueues is refused. The runner must be a
  release that reads a backfill.

An ID is a message's UUID, in either case. A `retry` or a `drop` that
names a message that is not dead changes none of them, and says what each
such ID is: `ready`, `claimed`, `done`, or not in the queue.

Each resolves the environment from the schemas, as `stack plan` does,
without a build, and runs the operation with the migration runner, from
`$SUPERSCHEMATIC_MIGRATE`, else `superschematic-migrate` on `PATH`
(`superschematic-migrate queue`, [The runner](/superschematic/reference/migrations/#the-runner)).
On the `local` target it reaches the database at the URL the environment
resolves, on the Postgres container `stack dev` runs; run it from another
terminal, and when the database does not answer it says to start `stack
dev`. A database on SQLite is its file under the environment's state
directory, which `stack dev` creates, and a file that is not there yet is
refused. On SQLite and D1 the document carries SQLite's statements (D68):
a `retry` or a `drop` of IDs is one statement that changes each of them
or none, and a `backfill` under `replace` takes one row of each key, as
Postgres's does.

On a cloud target it runs on the deployed run's database through the
target's queue runner, and refuses a target that has none and a run that
was never deployed. On gcp the operation is one execution of the stack's
migration job, `<stack>-migrate`, which a deploy's migrations run as: the
runner reaches Cloud SQL as the `migrator` and writes its result to the
state bucket, under `superschematic/queue/<stack>/<run>/` with a random
128-bit id, in place of its stdout, after it has reserved that name with
an empty marker, so a runner that may not write there stops before the
queue changes. The command reads that object once and deletes it, and the
bucket's lifecycle deletes one it did not after a day; a deleted result
stays restorable for the bucket's soft-delete window, seven days by
default. The command runs the job as the last deploy left it and never
changes its image, so deploy with the release you run it from first.
A listing's messages may hold personal data, so they never reach the
execution's logs; an execution that fails reports the runner's error, read
from Cloud Logging as a failed migration's is. The `deployer` account, or
an owner, runs it; a project bootstrapped before this needs `stack
bootstrap` again, which grants the `migrator` its write.

On cloudflare the queue's database is a Postgres outside Cloudflare on
Hyperdrive, and the runner runs on this machine against its origin, as
the deploy's migrations do (D96): with the connection string the shell
holds in `HYPERDRIVE_ORIGIN_<DB>` (`HYPERDRIVE_ORIGIN_FINANCES_DB` for
`finances-db`), passed to the runner in `DATABASE_URL` alone. It first
reads the database's Hyperdrive config with `CLOUDFLARE_API_TOKEN`, and
refuses a connection string whose host, port, database or user is not
the config's, and a shell that holds none, naming the variable. The log
says which database it ran on, never the result. A queue on D1 runs on
this machine too, on the run's D1 database at the uuid the last deploy's
outputs hold, through Cloudflare's API with `CLOUDFLARE_API_TOKEN`, as the
deploy's migrations do.

It refuses a queue no DB service of the stack declares.

A stack whose `outputs.ci` names `github` also gets a workflow that runs
these commands when someone dispatches it, `<stack>-queue.yml`
([Queue operations from CI](/superschematic/guides/stacks/#queue-operations-from-ci)).
It runs them with the flags below that a CI job needs: `--check` in a job
with no credentials, then `--prepared`, `--redact` and `--ids` in the
job that signs in.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--stack` | the working directory when it is a Stack service, else the one Stack service under `./services` when the working directory holds `superschematic.toml`, else under `./schemas/services` | the Stack service directory |
| `--naming` | `<stack>/../../superschematic.toml` | naming config file |
| `--format` | `text` | `text`, or `json` for the runner's result: the operation, and the `total` and `messages` it listed or the `ids` it changed |
| `--param` | none | `<name>=<value>`, repeatable: a parameter's value, for a member of a parameterized environment on a cloud target |
| `--timeout` | `30m` | give up waiting for the operation after this long; on gcp an execution it stops waiting for may still finish, and its result is deleted a day later |
| `--check` | off | resolve the environment, check the queue, the operation and the IDs, say what would run, and run nothing: it reads no state and needs no credentials |
| `--prepared` | none | the directory `stack prepare` wrote: read the sidecar documents from it and run no project code, as the other stack commands do in CI |
| `--limit` | `100` | `dead`: list at most this many |
| `--redact` | off | `dead`: print each message's ID, attempts and death and the total, never the message or its last error, which may hold personal data; with `--format json`, the same members and `"redacted": true` |
| `--all` | off | `retry` and `drop`: every dead message, in place of IDs |
| `--ids` | none | `retry` and `drop`: IDs separated by commas or white space, beside or in place of the arguments |
| `--yes` | off | `drop`: confirm `--all` |

## `stack bootstrap`, `secrets set`, `prepare`, `plan`, `build`, `deploy`, `destroy`, `outputs` and `unlock`

The cloud half of the `stack` group bootstraps, plans, builds, deploys and
destroys the environments a Stack service declares
(`docs/stack-model.md`, sections 7.3, 11.1 and 11.2). Each command loads
the stack, resolves one environment as the `stack` generator does, and
drives the environment's target and provisioner. A binary deploys to a
target only when it links the target's extension and the provisioner's
(`gcp.Extension{}`, `pulumi.Extension{...}`). An environment on the
`local` target runs with `stack dev`; `plan`, `build`, `deploy`,
`bootstrap`, `destroy`, `outputs` and `unlock` refuse it, `secrets set`
writes its `secrets.env`, and `stack run` runs a job against it.
`prepare` reaches no target and takes `--stack`, `--naming` and its own
flags.

An environment that builds as one binary, as one on the `embedded` target
does (D116), is built by `stack build` and run by `stack dev`. Every
other command here refuses it and names `stack build`: its target makes a
file a person installs, and rolls nothing out.

A stack with an app whose `@app` names an extension the binary does not
link (D78) is refused by `prepare`, `build` and `deploy`, a deploy with
`--prepared` included, since each builds images: `app Backoffice of
shop-stock needs the topcoat extension, which this superschematic binary
does not link; run superschematic-topcoat`. `prepare` and `deploy` with
`--no-build` build nothing and are not refused. `plan` and the rest read
the app as usual.

Each of the others takes these flags:

| Flag | Default | Meaning |
| --- | --- | --- |
| `--stack` | the working directory when it is a Stack service, else the one Stack service under `./services` when the working directory holds `superschematic.toml`, else under `./schemas/services` | the Stack service directory |
| `--naming` | `<stack>/../../superschematic.toml` | naming config file |
| `--program-dir` | `<schemas-root>/dist/program/<stack>/<environment>` | where to render the provisioner's program |
| `--param` | none | a parameter's value for one run of a parameterized environment, `<name>=<value>`; repeatable. `plan`, `build`, `deploy`, `destroy`, `outputs` and `unlock` take it |

### `stack bootstrap <environment>`

Prepare the cloud project the environment deploys to, with an owner's
credentials, once; it is safe to run again. On gcp it enables the APIs,
creates the state bucket and its KMS key, applies the Artifact Registry
repository, the `deployer` and `planner` accounts, the `builder` account
image builds run as, the `migrator` account the migration job runs as,
and Workload Identity Federation for the GitHub repository, and creates
the secret of each platform credential the environment needs.

On cloudflare it runs with your token in `CLOUDFLARE_API_TOKEN`, once per
account: it verifies the token, creates the R2 buckets
`superschematic-state`, which holds the state, and
`superschematic-bootstrap`, which holds bootstrap's own state, finds or
creates the account's Secrets Store, and applies the `<stack>-deployer`,
`<stack>-planner` and `<stack>-preview` account tokens. On the account's
first bootstrap it generates two passphrases and prints each once, on
standard output: the state's, which you set in `PULUMI_CONFIG_PASSPHRASE`
for every later command, and bootstrap's own, which you set in
`SUPERSCHEMATIC_BOOTSTRAP_PASSPHRASE` for every later bootstrap and which
no CI job holds. Keep both in your password manager. A later run checks
each passphrase in the shell and refuses another. With `--github` it sets
the tokens the environment's jobs read and the state's passphrase as the
repository's GitHub Actions secrets through `gh`, at the scopes the
[generated workflow](/superschematic/guides/stacks/#generated-ci) reads
them from, creating the deploy job's GitHub environment when it is
missing; without `gh` on PATH, signed in, it prints the `gh secret set`
commands and each token once instead.

Then it records in the stack's schema the values only the cloud knows: on
gcp, the project's number, as `projectNumber` in the gcp values of the
environment whose declaration sets `project`, the bootstrapped one or the
nearest one it extends; on cloudflare, `secretsStoreId` and
`workersSubdomain` beside `accountId`. An account with no workers.dev
subdomain yet is told to choose one in the dashboard. It writes the value when the schema has none,
writes it again when it differs, and leaves the file alone when it
matches. A TypeScript schema changes in that property's text alone; a
JSON or YAML schema is not edited. It prints one line per value on
standard output, its progress going to standard error:

```
projectNumber 123456789012: recorded on Staging in src/stack.schema.ts
projectNumber 123456789012: updated from 111111111111 on Staging in src/stack.schema.ts
projectNumber 123456789012: matches Staging in src/stack.schema.ts
projectNumber 123456789012: not recorded: bootstrap edits no YAML schema; in src/stack.schema.yaml, add projectNumber: "123456789012" beside project in the environment values of Staging
```

A TypeScript declaration the edit cannot change, such as values held in a
constant, prints `not recorded:` with what to set by hand. Last, it asks
for each credential with no value, with the terminal's echo off.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--repository` | read from the git remote `origin` | the GitHub repository the CI runs in, `owner/name`; `""` leaves Workload Identity Federation out |
| `--github` | false | set what the generated CI signs in with as the repository's GitHub Actions secrets, through `gh`: the cloudflare target's tokens and passphrase. gcp's CI signs in with no secret and ignores it |

When the environment attaches private overlay networks whose provider implements
bootstrapping (such as `tailscale`), `stack bootstrap` also creates the isolated
network (for example an isolated tailnet via the Tailscale Tailnets API), stores
the scoped provider credentials in the target's secret store, and records the
network identifier (`tailnetId`) back into `src/stack.schema.ts`.

### `stack network join`, `status` and `revoke`

Manage external peers on a deployed environment's private overlay networks
([Private networks and external peers](/superschematic/guides/private-networks/)).
Each subcommand delegates to the network provider's `PeerManager` seam and reads
the network's scoped credentials from the target's secret store.

```sh
superschematic stack network join <environment> <network> <peer> [--ttl 1h]
superschematic stack network status <environment> <network>
superschematic stack network revoke <environment> <network> <peer>
```

| Subcommand | Meaning |
| --- | --- |
| `join` | Mint a single-use, pre-authorized, tag-scoped onboarding key (default `--ttl 1h`) and print OS-specific copy-paste instructions to connect the external peer (including `--ssh` when the peer sets `ssh: true`) |
| `status` | Display live connectivity, overlay IP addresses, tags, and last-seen timestamps for external peers and managed members |
| `revoke` | Remove all registered devices carrying the peer's tag from the network |

Each takes `--stack`, `--naming` and `--program-dir`, as the commands
[above](#stack-bootstrap-secrets-set-prepare-plan-build-deploy-destroy-outputs-and-unlock)
do; `join` also takes `--ttl`, how long the key stays valid.

### `stack host status`, `logs`, `restart` and `uninstall`

Inspect and control managed services deployed onto BYO hosts (such as a Mac Mini
or Linux machine placed on `tailscale.host` or `tailscale.host-worker`,
[Private networks and external peers](/superschematic/guides/private-networks/#deploy-managed-services-onto-byo-hosts-tailscalehost)).
Each subcommand delegates to the platform's `HostDeployer` seam.

```sh
superschematic stack host status <environment> [deployable] [--json]
superschematic stack host logs <environment> <deployable> [--lines 100]
superschematic stack host restart <environment> <deployable>
superschematic stack host uninstall <environment> <deployable>
```

| Subcommand | Meaning |
| --- | --- |
| `status` | Report supervisor active state, `/healthz` health, unit name, and active release digest for one or all managed host deployables |
| `logs` | Fetch the most recent log lines (`--lines`, default `100`) from `launchd` log files or `systemd` `journalctl` |
| `restart` | Restart the remote `launchd` or `systemd` service |
| `uninstall` | Stop, unload, and remove the remote unit, wrapper, env file, and release symlink |

Each takes `--stack`, `--naming`, `--program-dir` and `--param`, as the
commands
[above](#stack-bootstrap-secrets-set-prepare-plan-build-deploy-destroy-outputs-and-unlock)
do.

### `stack secrets set <environment> [Type.FIELD]`

Ask for the value of every secret of the environment that has none, and
every platform credential, with the terminal's echo off, and store each in
the target's secret store (Secret Manager on gcp), or, for a local
environment, in the `secrets.env` `stack dev` reads. Name one secret, by
the type that declares it and its field, to replace its value. On a fresh
cloud environment, deploy first: its infrastructure step creates each
secret's storage.

```
superschematic stack secrets set Staging
superschematic stack secrets set Staging PaymentsSecrets.STRIPE_KEY
```

Asking needs a terminal. Without one, as in a script or an agent's shell,
name one secret and give its value with one of these flags:

| Flag | Default | Description |
| --- | --- | --- |
| `--from-stdin` | off | Read the named secret's value from standard input. It refuses a terminal, which would show what is typed. |
| `--value-file` | none | Read the named secret's value from this file. |

```
pass show stripe-key | superschematic stack secrets set Staging PaymentsSecrets.STRIPE_KEY --from-stdin
superschematic stack secrets set Staging PaymentsSecrets.STRIPE_KEY --value-file ./stripe.key
```

Exactly one trailing newline, `\n` or `\r\n`, is stripped from the value,
and the rest is stored as it is. An empty value is refused, and so is a
call that names no secret. A platform credential is named by its secret in
the target's store, which `stack bootstrap` prints. No argument takes a
value: the shell's history and the process list would show it.

### `stack prepare [environment...]`

Run, with no credentials, all the project code that `stack plan`, `build`,
`deploy` and `destroy` would otherwise run beside the target's
credentials, and write what it made into a directory: each service's
sidecar documents, evaluated with Bun; the build context of each server,
job and worker whose Dockerfile `superschematic build-all` wrote; each
site, built with its build script after one frozen install of the output
root's workspace; and each bundle, built with `bun bundle.ts`. A site's or
a bundle's files are kept as the tar stream their digest is of. It reaches
no target. Given the directory with `--prepared`, `stack plan`, `build`,
`deploy` and `destroy` read all of it from there and start no Bun, no
install and no build, so a dependency's install script, a build plugin or
a sidecar document never runs where the credentials are; a document whose
file or imports changed since is refused. The generated GitHub workflow
runs it in its `prepare` job, which holds no identity token and no
secret. With no environment named it prepares every environment off the
local target. Run `superschematic build-all` first.

```
superschematic stack prepare Staging
superschematic stack deploy Staging --prepared schemas/dist/prepared/shop-stack
```

Every process a `stack` command starts to run your project's code, here
or in a deploy without `--prepared`, gets an environment with no
credential in it and a scratch home of its own, with your caches;
`SUPERSCHEMATIC_CHILD_ENV` names more variables to pass, such as a private
registry's token (`HOME` keeps your home), and never passes a
`GOOGLE_*`, `CLOUDSDK_*`, `GCLOUD_*`, `GCP_*`, `CLOUDFLARE_*`, `CF_*`,
`WRANGLER_*`, `PULUMI_*`, `AWS_*` or `ACTIONS_*` variable, nor
`SSH_AUTH_SOCK`, `KUBECONFIG` or `VAULT_TOKEN`. A file under your real
home stays readable to a process that names its path, so run `stack
prepare` before you sign in. In CI, `--prepared` refuses a directory
prepared at another commit or in another run (`GITHUB_SHA`,
`GITHUB_RUN_ID`).

| Flag | Default | Meaning |
| --- | --- | --- |
| `--dir` | `<output-root>/prepared/<stack>` | write here; an earlier prepare's directory is replaced, and one holding anything else is refused |
| `--no-build` | false | write the sidecar documents alone, which a plan or a destroy needs |
| `--out` | `<schemas-root>/dist` | the output root `build-all` wrote |

### `stack plan <environment>`

Show what `stack deploy` would do, changing nothing: the provisioner's plan
of every resource, with each server's image pinned, and each database's
migration plan from the schema the deploy manifest records. It builds
nothing: a server whose platform runs a bundle is planned with the bundle
the manifest records or `--bundle` names, fetched from the target and
placed beside the program. It also lists
the secrets with no value, the servers and jobs with no image or bundle
yet and the sites with no files yet (which a deploy builds), the migration
phases a failed deploy left part-way, the jobs the deploy runs once after
its rollout, the callers from outside the stack its servers admit
([Callers from outside the stack](/superschematic/guides/stacks/#callers-from-outside-the-stack)),
the calls that leave the stack, each with the audience of its service
credential or with none
([Calls to another stack's API](/superschematic/guides/stacks/#calls-to-another-stacks-api)),
the records to create by hand
for a domain no DNS platform holds, the superscalar sources this checkout
lacks for an image it would build, with the command that checks them out
(`scripts/superscalar-dep.sh --checkout`), and the run's deploy lock when a
deploy holds it, since what the plan reads may change when that deploy
ends. It takes no lock itself. It exits 1 after printing when a plan
has a hazard of a `--fail-on` class that no `--allow` names and no
acknowledgment of `--acknowledgments` acknowledges, or when an
acknowledgment matches no hazard of the plans
([Migration acknowledgments](/superschematic/guides/stacks/#migration-acknowledgments)).
On stderr it warns, as `stack deploy` does, of another environment of the
stack that could not be deployed beside this one, such as one on gcp whose
resources have the same names in the same project
([Two environments in one project](/superschematic/guides/stacks/#two-environments-in-one-project)).

| Flag | Default | Meaning |
| --- | --- | --- |
| `--image` | the manifest's | a server's, job's or worker's image, `<deployable>=<repository>@sha256:<digest>`; repeatable |
| `--site` | the manifest's | the files a site serves, `<site>=sha256:<digest>`; repeatable |
| `--bundle` | the manifest's | the bundle a server, job or worker runs, `<deployable>=sha256:<digest>`; repeatable |
| `--fail-on` | `all` | hazard classes, comma-separated, `all`, or `none` |
| `--allow` | none | a hazard id to acknowledge; repeatable |
| `--acknowledgments` | none | a directory of committed acknowledgments, `<stack>/acknowledgments` in the generated CI: acknowledge the hazards its `<environment>.json` names, and refuse one that matches no hazard of the plans |
| `--out` | none | write the plan as JSON, for `stack deploy --expect` |
| `--format` | `text` | print the plan as `text` or `json` |
| `--prepared` | none | the directory `stack prepare` wrote: read the sidecar documents, and for a deploy or a build each build context, site and bundle, from it, and run no Bun, install or build |

### `stack build <environment>`

Build the image of each server and job whose build context changed since
the image the deploy manifest records, as `stack deploy` would, and deploy
nothing. A Go or TypeScript server, job or worker builds from the Dockerfile
`superschematic build-all` writes at
`<output-root>/server/<stack>/<deployable>/`, with the repository root as its
context, cut down by the `Dockerfile.dockerignore` beside it; on gcp the
build runs on Cloud Build and pushes to the stack's Artifact Registry
repository.

`stack build` and `stack deploy` check up to four image contexts at a time.
When a local context matches the recorded digest, the CLI skips compression
and keeps the existing image unless a rebuild was requested. After checking
the contexts and resolving credentials, the CLI submits up to four builds
at a time. Cloudflare builds share Docker's credentials, so the CLI
waits for one image push to finish before logging in for the next.
Migrations and deployment jobs still run in order.

Each site builds with its package's build script after a
frozen install of the Bun workspace, and its files go up where the target
serves sites from, under their digest, when they are new; they serve
nothing until a deploy takes them. A server, job or worker whose platform
runs a bundle builds with `bun bundle.ts` in its package after the same
install, and the target keeps its files under their digest when they are
new; on cloudflare that is the account's state bucket, under
`superschematic/bundles/<stack>/<deployable>/<hex>/`. It prints each image,
each site's files and each bundle as a `stack deploy` flag:

```
$ superschematic stack build Staging
--image Orders=us-east1-docker.pkg.dev/acme-staging/shop/orders@sha256:...
--image shop-api=us-east1-docker.pkg.dev/acme-staging/shop/shop-api@sha256:...
--site shop-web=sha256:...

$ superschematic stack build Staging --stack schemas/services/storefront-stack
--bundle shop-storefront=sha256:...
```

A build writes no deploy manifest.

For an environment that builds as one binary (D116), build builds the
stack and every service it reaches, runs the site's build, plans the step
each database's SQLite file takes, writes the plans and the site's files
into the environment's crate at
`<output-root>/embedded/<stack>/<environment>/`, builds it with `cargo
build --release --locked` in the output root's Cargo workspace, and
prints the binary's path, alone, on its standard output. `--release`
records each database's step in the Stack service's
`plans/<environment>/<db>/`, numbered, and refuses one with a hazard no
`--allow` names; without it the binary carries the step and nothing is
recorded. `--prepared` and the other flags below do not apply to it.

```sh
$ superschematic stack build Desktop --release
/work/notes/schemas/dist/target/release/notes-stack-desktop
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--deployable` | every server, job and worker with a Dockerfile, and every site | build this server, job, worker or site only; repeatable |
| `--server` | none | build this server only; repeatable. `--deployable` takes a job, a worker or a site too |
| `--force` | false | build a server, job or worker whose context did not change, and upload a site's files that are there |
| `--release` | false | for an environment that builds as one binary: record the plan of each database in the Stack service's `plans/<environment>/<db>/`, to commit |
| `--fail-on` | `all` | with `--release`: the hazard classes that stop the release unless `--allow` names each hazard; `none` for no gate |
| `--allow` | none | with `--release`: a hazard id to acknowledge, as the refusal lists it; repeatable |
| `--out` | none | write the result as JSON |
| `--format` | `text` | print `--image`, `--site` and `--bundle` flags (`text`) or the result as `json` |
| `--prepared` | none | the directory `stack prepare` wrote: read the sidecar documents, and for a deploy or a build each build context, site and bundle, from it, and run no Bun, install or build |

### `stack deploy <environment>`

Deploy the environment in deploy order: infrastructure, each database's
`expand` phase, the servers and jobs wave by wave, callees first, each
job the environment's settings run on every deploy (`onDeploy`), the
`contract` phases, exposure. A job that runs on every deploy runs once,
through the target's job runner as `stack run` runs it (on gcp an
execution of its Cloud Run job), and the deploy waits for it; its last
try failing stops the deploy before the `contract` phases with that try's
error, and the next deploy runs it again. Before any step, it builds the image of each
server and job
`--image` names none for whose build context changed since the image the
manifest records, as `stack build` does; one with no Dockerfile keeps the
manifest's image. A checkout without the superscalar sources those images
compile is refused before that, with the paths it lacks and the command
that checks them out. It builds each site `--site` names no files for, and
before the wave that rolls the site out it uploads the site's files under
their digest when they are new and writes the site's config for the run,
each API it calls with its public address; the wave's apply then serves
them. A server, job or worker whose platform runs a bundle builds with
`bun bundle.ts` in its package, and its files go up under their digest
when they are new, before any step; the deploy places them beside the
provisioner's program. The deploy manifest records each step, the
context each image it built came from, the digest of each site's
files, which `--site` takes to serve them again, and each bundle, which
`--bundle` takes to run it again, fetched from the target: a rollback. Every secret needs a value before
the first step after infrastructure; at a terminal the deploy asks for
each one missing. On gcp each migration phase runs as an execution of the
stack's Cloud Run job, `<stack>-migrate`, which also gives each server
that connects to a database its privileges. A rollout that fails runs no
`contract` step, and the next deploy plans from the schema between the
phases.

The deploy holds the run's deploy lock, kept by the target's state store
(on gcp and on cloudflare the object
`superschematic/locks/<stack>/<run>.json` of the state bucket), from before it reads the manifest until it ends, whether it
succeeds or fails. A second deploy or a destroy of the run meanwhile
fails at once, naming who holds the lock, the host, the process, the CI
run and since when. Ctrl-C stops the step under way, records the failure
in the manifest and releases the lock; a second Ctrl-C ends the process.
A deploy whose process was killed leaves its lock, which `stack unlock`
removes.

A binary built from a checkout names no release of the migration runner
to build the job's image from: set `SUPERSCHEMATIC_MIGRATE_IMAGE` to an
image of `superschematic-migrate`, by digest, in the stack's repository.
A deploy with a migration to run checks for the image, or builds the
release's, before it changes anything, and refuses to start without one.

```
superschematic stack deploy Staging
superschematic stack deploy Staging --image shop-api=us-east1-docker.pkg.dev/acme-staging/shop/shop-api@sha256:...
superschematic stack plan Preview --param pr=123 --out plan.json
superschematic stack deploy Preview --param pr=123 --expect plan.json --allow 'destructive:table/order/column/total'
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--image` | a build, else the manifest's | a server's or job's image, `<deployable>=<repository>@sha256:<digest>`; repeatable. One with none of them is refused |
| `--site` | a build, else the manifest's | the files a site serves, published by an earlier deploy or build, `<site>=sha256:<digest>`; repeatable. One with none of them is refused |
| `--bundle` | a build, else the manifest's | the bundle a server, job or worker runs, published by an earlier deploy or build, `<deployable>=sha256:<digest>`; repeatable. One with none of them is refused |
| `--no-build` | false | build no image, no site and no bundle: take each from `--image`, `--site`, `--bundle` or the manifest |
| `--fail-on` | `all` | hazard classes that stop the deploy unless `--allow` names each hazard, comma-separated, `all`, or `none` |
| `--allow` | none | a hazard id to acknowledge; repeatable |
| `--acknowledgments` | none | a directory of committed acknowledgments, as `stack plan` takes it |
| `--expect` | none | a plan `stack plan --out` wrote: refuse migration plans other than its |
| `--prepared` | none | the directory `stack prepare` wrote: read the sidecar documents, and for a deploy or a build each build context, site and bundle, from it, and run no Bun, install or build |
| `--repo` | git `origin` remote | source repository URL recorded in the deploy manifest's provenance |
| `--commit` | git `HEAD` | source git commit SHA recorded in the deploy manifest's provenance |
| `--release-version` | none | release version label recorded in the deploy manifest's provenance |

### `stack destroy <environment>`

Remove every resource of the run and its deploy manifest. It asks for the
run's name at a terminal unless `--yes`, and refuses without either. It
holds the run's deploy lock while it runs, as a deploy does.
`--prepared` reads the sidecar documents from what `stack prepare
--no-build` wrote, and runs none of them.

### `stack unlock <environment>`

Remove the deploy lock of a run, which a deploy or a destroy leaves when
its process dies before it ends: a killed CI job, a closed laptop. The
lock has no expiry. It shows who holds the lock, the host, the process
and since when, and asks for the run's name at a terminal unless
`--yes`, and refuses without either. Remove a lock only once the deploy
that holds it no longer runs. It removes the lock it showed and no other,
so a lock another deploy took meanwhile stays; a run with no lock prints
`no deploy holds the lock of <run>`.

```
superschematic stack unlock Staging
superschematic stack unlock Preview --param pr=123 --yes
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--prepared` | none | the directory `stack prepare` wrote: read the sidecar documents from it and run no project code |
| `--yes` | false | remove the lock without asking |

### `stack outputs <environment>`

Print the run's outputs file, the `outputs.json` the bindings generator
reads: a JSON object with the format's `version`, the `stack`, the
`environment`, the run's `parameters` for a member of a parameterized
environment, and under `resources` the outputs of the run's applied
resources by node ID and output name, leaving out secret ones.

```json
{
  "version": 1,
  "stack": "shop-stack",
  "environment": "Staging",
  "resources": {
    "shop-api.service": { "url": "https://shop-api-3kq7x2-ue.a.run.app" }
  }
}
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--prepared` | none | the directory `stack prepare` wrote: read the sidecar documents from it and run no project code |
| `--out` | stdout | write the outputs file to this path; put it beside the environment's `environment.json` for the bindings generator |

### `stack status <environment>`

Read the run's live deploy manifest and deploy lock from the target's state store without acquiring a lock or mutating any cloud resource. Returns `deployed: false` when the run was never deployed, or the manifest status (`deploying`, `deployed`, `failed`), provenance (source repo, commit, release version, and pinned imported bundles), running image/site/bundle/host digests, database migration status, and lock holder.

```
superschematic stack status Staging
superschematic stack status Production --format json --outputs
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--prepared` | none | the directory `stack prepare` wrote: read the sidecar documents from it and run no project code |
| `--format` | `text` | print the status as `text` or `json` |
| `--out` | none | write the status JSON to this path |
| `--outputs` | false | also read applied `outputs.json` from the provisioner |

### `stack topology [services-root]`

Inspect a schema services root and emit a deterministic JSON manifest describing every `Stack` service, its environments (with `extends` inheritance resolved), cross-stack `uses` bindings, `Tasks` services, exported services and task sections, and pinned `[imports.*]` entries from `superschematic.lock`. A forge or control plane reads the committed file (for example `ci/stacks.json`) directly from Git without running the compiler.

```
superschematic stack topology ./schemas/services --out ci/stacks.json
superschematic stack topology ./schemas/services --out ci/stacks.json --check
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--out` | stdout | write the topology JSON to this path |
| `--check` | false | write nothing; fail when `--out` is missing or differs from the rendered topology |
| `--naming` | `<services-root>/../superschematic.toml` | path to the naming file |

## `identity bootstrap [<db-service-dir>]`

Create a database's first administrator in one transaction: a role with
the permissions `--permission` names, a user who signs in with `--login`
and a password, and the grant of the role to the user. The database is
one whose schema has the `User` and `UserRole` traits, the core user
model. The command refuses when any role grant exists, so it runs once
per database; the administrator then manages every other user and role
through the `@userAdministration` routes. No one grants what they do not
hold, so the role needs every permission the administrator hands out, the
administration routes' own among them: `identity` covers
`identity.users.read` and the other three, under the default
[`identity_permission_prefix`](/superschematic/reference/naming/#identity_permission_prefix).

In a schema with a [`@tenant` table](/superschematic/guides/multi-tenancy/)
a role grant is a tenant's row, so `--tenant` is required. It is the key of
the tenant's row as the database holds it, and the row must exist. The
command then runs once per tenant. Users and roles are every tenant's, so
each run takes a `--login` and a `--role` no earlier one made. In a schema
with a `@tenantMembers` table the same transaction makes the administrator a
member of the tenant.

The tables are those of the DB service at `<db-service-dir>`, which loads
as `build` loads it; its identity descriptor is built in process, and a
schema without a `UserRole` table is refused. `--descriptor` names the
descriptor a build wrote instead, `identity/<schema>.json` in the
service's Go types module, and takes no service directory.

The compiler writes no database: the identity runner,
`superschematic-identity`, does. The command runs the runner's
`bootstrap` with the descriptor and every flag it was given but
`--naming`, hands it its standard input, output and error, and exits with
the runner's status, so the runner's refusals and its output are the
command's. The runner is the binary `$SUPERSCHEMATIC_IDENTITY` names, else
`superschematic-identity` on `PATH`; without either the command says how
to install it.

Before it runs the runner, the command reads the permission catalogs the
build writes, `permissions.json` beside each API's `openapi.json`. When
the default output root, `<schemas-root>/dist`, holds catalogs of APIs
whose `authDb` is this service, a `--permission` that is none of their
permissions and covers none draws a warning on stderr. It is granted all
the same: a project in development or runtime mode names permissions in
the schemas it publishes at run time.

```
superschematic identity bootstrap ./schemas/services/shop-db --login admin@example.com --permission identity --permission orders
printf '%s\n' "$ADMIN_PASSWORD" | superschematic identity bootstrap ./schemas/services/shop-db --database-url "$SHOP_DB_URL" --login admin@example.com --name "Shop Admin" --role owner --permission identity
superschematic identity bootstrap --descriptor ./schemas/dist/types/go/shop-db/identity/shop-db.json --database-url sqlite:./shop.db --login admin@example.com --permission identity
superschematic identity bootstrap ./schemas/services/saas-db --tenant 7f9c24e8-3b12-4c1a-9d57-0a6e5b8f2d31 --login admin@example.com --permission identity
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--login` | (required) | the administrator's login |
| `--permission` | (required) | a permission the role carries; repeatable |
| `--role` | `admin` | the role's name |
| `--tenant` | none | the key of the tenant the role is granted in; required for a schema with a `@tenant` table, and refused for one without |
| `--name` | the login | the administrator's display name |
| `--database-url` | `$DATABASE_URL` | the database URL |
| `--dialect` | the URL's | `postgres` or `sqlite` |
| `--config` | the runtime's cost | an identity config JSON file |
| `--no-password` | off | create the administrator with no password, for a project that signs people in itself; nothing is read from standard input, and `--config` is refused beside it |
| `--descriptor` | none | the identity descriptor file, in place of a service directory |
| `--naming` | `<db-service-dir>/../../superschematic.toml` | naming config file; the command reads it and the runner does not |

Each flag but `--descriptor` and `--naming` is the runner's, below.

### The identity runner, `superschematic-identity`

`superschematic-identity bootstrap --descriptor <file>` does the
database write, through the HTTP runtime's identity package
(`Store.Bootstrap`). A deploy job runs it with the descriptor the build
wrote and the password on standard input, without the compiler. It
installs as the migration runner does, from a release's
`superschematic-identity_<version>_<platform>.tar.gz`, or built from a
checkout ([runtime/http/go/README.md](https://github.com/parable-work/superschematic/blob/main/runtime/http/go/README.md)).

The database is `--database-url`, or `$DATABASE_URL`, read as
`superschematic-migrate` reads it: a `postgres://` or `postgresql://` URL
is Postgres, and a `sqlite:` URL, a `file:` URI or a path is SQLite.
`--dialect` overrides the URL's. The database must hold the schema's
tables, so migrate it first; a SQLite path that does not exist is refused.

The password comes from standard input, never from a flag or the
environment. At a terminal the runner asks for it twice with the
terminal's echo off; otherwise it reads one line, so a secret store can
pipe it in. It must be an `Auth.Password`, 8 to 128 characters. It is
hashed with argon2id at the cost the identity config file `--config`
sets under `password.argon2`, else at the runtime's default. The runner
prints the role and the user it created, with their ids, and never the
password or its hash. With `--no-password` it asks for none, and the user
has none: a project whose API has
[`passwords: false`](/superschematic/guides/users-and-sessions/#serve-sessions-without-passwords)
signs them in by its own code. It exits 0 when it created them, 1 when it refused
or failed, and 2 for flags it cannot run with.

```
printf '%s\n' "$ADMIN_PASSWORD" | superschematic-identity bootstrap --descriptor dist/types/go/shop-db/identity/shop-db.json --login admin@example.com --permission identity
superschematic-identity version
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--descriptor` | (required) | the identity descriptor the DB build writes |
| `--login` | (required) | the administrator's login, a value of the `User` table's login scalar, which normalizes it; a user with that login refuses the run |
| `--permission` | (required) | a permission the role carries, dotted segments of letters, digits, `_` and `-`; repeatable, and a repeat is dropped |
| `--role` | `admin` | the role's name; a role of that name that exists refuses the run |
| `--tenant` | none | the key of the tenant the role is granted in, whose row must exist; required for a schema with a `@tenant` table, and refused for one without |
| `--name` | the login | the administrator's display name, for a `User` trait that names a `name` field |
| `--database-url` | `$DATABASE_URL` | the database URL |
| `--dialect` | the URL's | `postgres` or `sqlite` |
| `--config` | the runtime's cost | an identity config JSON file; its `password.argon2` sets the hash's cost |

## `env [<variable>...]`

Print the variables a `go build` of the code this release of
superschematic generates needs on this machine, in a project whose naming
file names no superscalar checkout
([`[paths] scalar_go`](/superschematic/reference/naming/#pathsscalar_go)).
Such code links superscalar's static archive, the version graph's and the
behaviors' core's through cgo, and no module the module proxy serves
carries them.
`env` downloads the release's
`superschematic-archives_<version>_<platform>.tar.gz` for this machine
once, checks it against the digest the binary names, unpacks it into
`superschematic/archives/<digest>` in the user's cache directory, and
prints `CGO_LDFLAGS` pointing cgo's linker at its `lib/`, as a line a
POSIX shell evaluates. With variable names it prints each one's value
alone, a line each, as `go env` does; `CGO_LDFLAGS` is the one it
prints. `stack dev` and `stack run` fetch the archives the same way for
the builds they run, and the generated CI's `check` job and a server's
Dockerfile download the same tarball.

The assets download from the release's page unless
`SUPERSCHEMATIC_RELEASE` names a mirror, the base URL the tarball's name
is appended to. A binary built from a checkout is no release, and one the
release workflow did not build names no digests: `env` fails for either,
and a project built with them names its checkouts in `[paths]`, whose
`make setup` builds the archives.

```
eval "$(superschematic env)" && go build ./...
go env -w CGO_LDFLAGS="$(superschematic env CGO_LDFLAGS)"
```

## `catalog scalars|decorators|behaviors|capabilities|runtime`

Print a Markdown reference of what the binary knows, written from the
registry it assembles, so the reference lists an extension's scalars,
decorators and behaviors beside the core's. It is for whoever authors
schemas with the binary, a coding agent among them, which reads it in
place of documentation that could describe another version.

- `scalars`: every scalar a field can have, one table per namespace,
  with what it checks, its SQL type and its types in Go, TypeScript,
  Python and Rust. The [scalar reference](/superschematic/reference/scalars/)
  is this table for the core.
- `decorators`: which kinds may import each authoring package, then each
  decorator by package, with the TypeScript declaration `tsc` checks a
  schema file against, its comment, the nodes it may sit on and the kinds
  it is limited to; the type wrappers; and the exported types those name.
  An extension's decorator has no declaration in the binary, so its entry
  gives the JSON Schema of its argument instead. The core's declarations
  are the binary's copy of `packages/`.
- `behaviors`: every behavior, with its config's type, what it
  requires and conflicts with, the fields and operations it adds and the
  codes its refusals carry, then the core's config types. An extension's
  behavior gives its config's JSON Schema.
- `capabilities`: the [capability map](/superschematic/start/capabilities/),
  with its links pointing at this site.
- `runtime`: what the hand-written code of a generated server calls, by
  task, each with its signature and when to use it. `--language` picks
  `typescript` (the default), `go` or `rust`.

A binary whose extension registers a
[capability profile](/superschematic/extending/write-an-extension/#a-curated-subset-of-the-core)
prints the profile's subset: each page leaves out the decorators, type
wrappers, behaviors and bundles the profile prohibits, and what names one
as code.

`--naming` reads a naming file first, for a binary whose extensions read
it. A name that is not one of the five fails, listing them, and so does
`--language` with a page other than `runtime`.

```
superschematic catalog decorators | grep -A 12 '^### `@paginated`'
superschematic catalog scalars > scalars.md
superschematic catalog runtime --language go
```

## `tasks <tasks-service-dir>`

Write the task file of a Tasks service, or check the committed one
(D203). [Tasks](/superschematic/guides/tasks/) is the guide. A service
whose config names a CI renderer (`outputs.tasks.ci`) has a workflow
beside its task file, and the command writes and checks both
([Run the tasks on GitHub Actions](/superschematic/guides/tasks/#run-the-tasks-on-github-actions)).

```
superschematic tasks ./schemas/services/repo-tasks
superschematic tasks ./schemas/services/repo-tasks --check
```

It renders the file the service declares and installs it at the path
its config names, `outputs.tasks.install`, from the repository root.
`build-all` installs the same bytes on every run, so this command is for
writing one service's file without a build. It fails when the config
names no install path, when no git repository holds the service, and
when the install path's directory does not exist.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--check` | false | write nothing; fail when the committed file is missing or is not what the schema gives, with the first line that differs |
| `--naming` | `<service-dir>/../../superschematic.toml` | naming config file |

### `tasks plan <commit> --file <path>`

Print the plan of a commit as JSON: each task (including expanded members
of any [task families](/superschematic/guides/tasks/#task-families)) with
its work hash, its input key (or `preKey` and `awaits` when pending) and
its edges, and an order that runs every task after the tasks it uses and
follows
([The plan and the input key](/superschematic/guides/tasks/#the-plan-and-the-input-key)).

```
superschematic tasks plan HEAD --file ci/tasks.json
superschematic tasks plan "$MERGE_COMMIT" --base origin/main --file ci/tasks.json
superschematic tasks plan HEAD --file ci/tasks.json --keys >> "$GITHUB_OUTPUT"
superschematic tasks plan HEAD --file ci/tasks.json --keys --pre-keys --matrix --max-matrix 256 >> "$GITHUB_OUTPUT"
```

It reads the task file the commit holds at `--file` and the commit's
tree, through git and nothing else: no working tree, no index and no
generated file. It runs no build tool. Expanded task family members carry
`family`, `unit`, `unitDir`, optional `unitFile`, `run`, optional `env`,
optional `outputs` and merged `sections`. A hermetic task that uses a
`keyBy: "content"` output, or uses by key an output of a pending
upstream task, emits `preKey` and `awaits` and omits `key`; a runner
completes its key once those upstream tasks finish. A task that is not
hermetic has the key `null`.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--file` | required | the task file's path from the repository root, as the service's `outputs.tasks.install` names it |
| `--base` | none | the commit the plan's commit lands on; a task whose work fields differ from the base's is keyed (in `key` or `preKey`) on both definitions and on the inputs of both |
| `--repo` | `.` | a directory of the repository |
| `--naming` | built-in names | naming config file |
| `--sandbox` | false | hold the process to a resolver's rules while it resolves: no program, no socket, and no file opened, created, renamed or removed. A seccomp filter, on Linux on amd64 and arm64; the flag fails anywhere else ([The sandbox](/superschematic/guides/tasks/#the-sandbox)) |
| `--profile` | false | write what the plan cost to standard error: the time to read the commit, for each resolver kind the inputs the tasks name, how many differ, the files they hold and the time, and family unit discovery timings when task families are present |
| `--keys` | false | print the ready keys alone and not the plan: a line for each ready hermetic task, as `<task>=<key>`, sorted by task name; pending and non-hermetic tasks are omitted. It is what the `github` renderer's plan job appends to its outputs ([Reuse a pass](/superschematic/guides/tasks/#reuse-a-pass)) |
| `--package-inputs` | none | Preview generated package inputs for a comma-separated list of consumer family resolver kinds. For example, use `go-module,rust-crate`. This applies to both revisions with `--base`. You cannot combine this preview with `--keys`, `--pre-keys` or `--matrix`. Keep the normal plan for CI and pass reuse. |
| `--pre-keys` | false | print the pending pre-keys alone and not the plan: a line for each pending hermetic task, as `pre_<task>=<preKey>`, sorted by task name; ready and non-hermetic tasks are omitted. Combine with `--keys` (and `--matrix`) in one call to emit all ready `<task>=<key>` lines, then all pending `pre_<task>=<preKey>` lines, then all `<family>=<json-array>` lines ([Reuse a pass](/superschematic/guides/tasks/#reuse-a-pass)) |
| `--matrix` | false | print each task family as `<family>=<compact-json-array>`, a line each sorted by family name (empty families print `<family>=[]`), and not the plan. Each element holds `name`, `unit`, `dir`, optional `file`, optional `key` or `preKey`, and optional `sections`, sorted by `unit`. Combine with `--keys` and `--pre-keys` in one invocation to emit all CI plan job outputs together ([Task families](/superschematic/guides/tasks/#expansion-keys-and-inspection)) |
| `--max-matrix` | `0` (no limit) | fail when any task family expands to more than this many units (`0` disables the limit; the `github` renderer passes `256`) |

It fails when a task names an input kind no resolver of the binary
resolves, when a path with no wildcard covers no tracked file, when a
manifest names a path the commit does not hold and no output the task
uses covers it, when a task family expands to zero units without
`allowEmpty: true`, or when a `unitSections` key matches no expanded
unit.

### `tasks units <commit> --file <path> [family]`

List the expanded units of a task file's
[task families](/superschematic/guides/tasks/#task-families) at a commit,
or only the named `family`.

```
superschematic tasks units HEAD --file ci/tasks.json
superschematic tasks units HEAD --file ci/tasks.json go-test --json
```

It reads the task file the commit holds at `--file` and the commit's tree
through git, expands each declared task family (or only `[family]`), and
prints one tab-separated line per member: `<member>\t<unit>\t<dir-or-file>`
(the file path for file-based units such as `image`, otherwise the unit's
directory, `.` for the repository root), sorted by family name and then
unit name. With `--json`, it prints one JSON object `{ "commit", "families" }`
mapping each family name to an array of `{ "name", "unit", "dir", "file"? }`
entries. Naming an unknown `[family]` fails and lists the declared
families.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--file` | required | the task file's path from the repository root, as the service's `outputs.tasks.install` names it |
| `--repo` | `.` | a directory of the repository |
| `--naming` | built-in names | naming config file |
| `--json` | false | write the expanded units as one JSON document |

### `tasks impact <base-ir> <head-ir>`

Compare two JSON documents from `build --emit-ir` for the same API.
See [Trace a change to API operations](/superschematic/guides/tasks/#trace-a-change-to-api-operations).

```sh
superschematic tasks impact base.json head.json
```

The command writes one JSON object to stdout with `version: 1`, the
`service` name, `operations` sorted by `set` and `name`, and a sorted
`unknowns` array of messages. Each operation has a `changes` array sorted
by `kind`, `side`, `type` and `field`. A change to a named type includes its
`type` and the `side` that reaches it (`request` or `response`). A field
change also names the `field`.

| Change kinds | What changed |
| --- | --- |
| `operation_added`, `operation_removed` | Operation membership, including a rename or move between sets |
| `arguments_changed`, `result_changed` | Arguments or the declared result reference and its required flag |
| `permissions_changed`, `policy_changed` | Permission list, authentication, ownership, public access, encryption, service callers or middleware |
| `operation_metadata_changed`, `set_metadata_changed` | Other operation metadata or shared set metadata |
| `type_added`, `type_removed`, `type_changed` | Local object, scalar, enum or union definition |
| `field_added`, `field_removed`, `field_required`, `field_optional`, `field_changed` | Object field membership, required flag or other field metadata |

The command fails for unreadable files, unknown IR keys, different service
names or non-API inputs. It exits successfully when it finds changes or
reports gaps. It never changes task selection.

### `tasks consumers <base> <head>`

Trace a generated file change or an API change to the tasks that may read
it. Supply two Git revisions. See [Trace a change to consumers](/superschematic/guides/tasks/#trace-a-change-to-consumers).

| Flag | Meaning |
| --- | --- |
| `--file` | Required path of the tracked task file, relative to the repository root |
| `--root` | Required path of the schema root with a tracked `[deps] copy`. Use `.` for the repository root |
| `--repo` | Directory of the repository. Defaults to the current directory |
| `--changed` | Path of an added, removed or modified file under the schema root's `dist`, relative to the repository root. Repeat for each file |
| `--impact` | Path of a version 1 JSON report from `tasks impact` |

Supply `--changed`, `--impact` or both. The command emits one version 1
JSON document with the sorted `changed` paths, the optional `impact`
report and the following evidence for each of `base` and `head`.

| Field | Evidence |
| --- | --- |
| `commit` | Resolved Git commit |
| `packages` | Generated package keys, each with one changed `file`, an affected `service` or the dependency it follows `via` |
| `declared` | Tasks that directly use an output covering a supplied changed file |
| `sources` | Tracked Go, JavaScript and TypeScript source files with imports of affected packages |
| `calls` | Candidate JavaScript and TypeScript files by `Set.operation` for matching method names |
| `tasks` | Candidate task names with one example per package and kind of read in `reads`, or upstream outputs in `via` |
| `unknowns` | Detected gaps such as an unowned file, unreadable source or unsupported language |

Read `impact.unknowns` as well. The command fails if either commit,
graph or task plan cannot load. A successful report never changes the
task plan or authorizes a skip.

### `tasks inputs <tasks-service-dir>`

Check each schema input's static set against what the last build read
([Check a schema input after a build](/superschematic/guides/tasks/#check-a-schema-input-after-a-build)).
Run it after `build-all`.

```
superschematic build-all ./schemas/services
superschematic tasks inputs ./schemas/services/repo-tasks
```

For each `schema` input of the service's tasks, and of every expanded
member of any task family with `schema` inputs (`over.kind: "schema"` or
a `schema` entry in `inputs`), it gathers what the last build read: the
services the config names, the services its schema files reference and
the files its documents import, which the build records under
`<schemas-root>/dist`, and the same of each service those reach. It
fails with each service or file the input's set at `HEAD` lacks, and
when the input holds keys of the naming file, which the config's text
gave, that leave out a key a build of the kind the config loads to
reads.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--naming` | `<service-dir>/../../superschematic.toml` | naming config file |

### `tasks test-impact <base> <head>`

Compare two Git trees and print an advisory JSON report. The command never
runs tests or changes a plan. [Preview test candidates](/superschematic/guides/tasks/#preview-test-candidates)
explains the evidence and limits.

```sh
superschematic tasks test-impact HEAD^ HEAD --kind vitest --dir web --shards 4
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--repo` | `.` | Git repository |
| `--kind` | required | `vitest`, `go` or `rust` |
| `--dir` | `.` | Test root, Go module or Cargo workspace relative to the repository |
| `--input` | none | Additional source file relative to the repository. Repeat for more files. |
| `--tests` | none | Local JSON array of repository-relative Vitest files at head |
| `--file` | none | Path to the committed task file. Requires `--task` and `--tests`. |
| `--task` | none | Hermetic task whose `js-package` input covers the Vitest inventory. Requires `--file` and `--tests`. |
| `--suite-dir` | none | Directory below `--dir`, relative to the repository. Requires `--task`, `--file` and the full Vitest `--tests` inventory. |
| `--shards` | 1 | Maximum number of nonempty shards |
| `--weights` | none | Repository-relative JSON file at head. It maps paths relative to `--dir` to integer costs. |

With `--suite-dir`, `suiteDir` names the directory and `inventory`
lists its reference files. The planner computes task scope and fallback
reasons before it filters tests. The directory determines `total`,
`selected`, `evidence` and `shards`. A directory with no input witness
uses full mode. See [Compare a Vitest directory](/superschematic/guides/tasks/#compare-a-vitest-directory).

With Vitest task scope, the optional `generatedReads` array lists reads
that a direct content output supplies. Each entry names the `revision`,
`kind` (`json` or `asset-glob`), repository `path`, producer `task` and
`output`. The optional `changedInputs` list includes changed paths from
upstream producers. The preview infers these relationships from the plan.
It does not run the producers or verify the output bytes.

### `tasks reach <schemas-root>`

Measure how narrow a schema input's set is over a repository's history
([Measure a schema input's reach](/superschematic/guides/tasks/#measure-a-schema-inputs-reach)).

```
superschematic tasks reach ./schemas
superschematic tasks reach ./schemas --commits 500 --json
```

It walks the commits that changed the schemas root, back from `--rev`
along first parents, and compares every service's schema input at each
commit with its parent's. It prints how many commits changed every
schema input, some of them and none, and how many changed a file of the
root that belongs to no service. Each input holds the keys of the naming
file the binary's registry says a build of its service reads, as the
plan's does. It reads commits through git and nothing of the working
tree, loads no schema and runs no build.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--commits` | `100` | the most commits to measure |
| `--rev` | `HEAD` | the commit to walk back from |
| `--json` | false | write every measured commit as one JSON document |

## `simulate <scenario.json> [--against <variant.json>] [--explain]`

Run the [Behavior scenario](/superschematic/guides/behavior-simulation/) on a fresh
in-memory host. The report goes to standard output as JSON. Add
`--against` to replay the same steps on another configuration and
`--explain` to include execution details. The runner exits 1 on a
difference or failed expectation and 2 on invalid input.

`make simulator` builds the Rust runner in `bin/`. The CLI uses
`SUPERSCHEMATIC_SIMULATE` if set, then looks for
`superschematic-simulate` beside the CLI and on `PATH`.

## `conformance check <schemas> --trace <file>`

Replay an NDJSON runtime conformance trace against the Schema IR using the
independent verifier in `internal/conformance`
([Runtime conformance tracing](/superschematic/guides/runtime-conformance/)).
`<schemas>` may be a single service directory or a services root directory.

Exits `0` when every invariant holds (`Inv_AuthSoundness`,
`Inv_NonInterference`, `Inv_AudienceSoundness`, `Inv_StateMachine`,
`Inv_FenceMonotonic`, `Inv_SanitizedErrors`, `Inv_NoCoverageBreach`), or `1`
with step sequence numbers, violated invariant names, and expected vs observed
state.

```sh
superschematic conformance check schemas/services \
  --trace /tmp/trace.ndjson \
  --require-actions TenantResolve,AuthCheck,AudienceRead,WriteRow,StateMachineTransition,FenceAdvance,ErrorEmit
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--trace` | *(required)* | path to the NDJSON trace file emitted by a Go, TypeScript, or Rust server |
| `--require-actions` | *(empty)* | comma-separated action types that must each appear at least once (fails `Inv_NoCoverageBreach` if missing) |
| `--allow-empty` | false | allow an empty trace file instead of failing `Inv_NoCoverageBreach` |
| `--json` | false | emit the check report as structured JSON |
| `--naming` | `<services-root>/../superschematic.toml` | naming config file |

## `conformance export-tla <schemas> --out <dir>`

Export a readable TLA+ specification (`<Module>Conformance.tla`) and TLC model
configuration (`<Module>Conformance.cfg`) derived from the Schema IR into
`<dir>`, encoding `@stateMachine` transitions, `@fenced` monotonic counters,
`@tenantScoped` non-interference, and `@accessGrants` revocation.

```sh
superschematic conformance export-tla schemas/services --out spec/
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--out` | *(required)* | directory to write the generated `.tla` and `.cfg` files |
| `--naming` | `<services-root>/../superschematic.toml` | naming config file |

## `erasure`

Inspect compiled cross-store erasure graphs and drive `@erasureOperations`
endpoints ([Cross-store erasure](/superschematic/guides/cross-store-erasure/)).

### `erasure graph <db-service-dir>`

Load a DB service schema and print the deterministic leaf-to-root `ErasureGraph`
as JSON for each declared `@erasureRoot`.

```
superschematic erasure graph ./schemas/services/app-db
```

### `erasure submit|status|inventory|approve|abort|drain`

Call the generated `@erasureOperations` HTTP routes for an erasure root.

```
superschematic erasure submit --url http://localhost:8080/api --root Workspace --root-id <uuid> [--request-id <uuid>]
superschematic erasure status <request-id> --url http://localhost:8080/api --root Workspace
superschematic erasure inventory <request-id> --url http://localhost:8080/api --root Workspace
superschematic erasure approve <request-id> --url http://localhost:8080/api --root Workspace --digest <sha256>
superschematic erasure drain <request-id> --url http://localhost:8080/api --root Workspace
superschematic erasure abort <request-id> --url http://localhost:8080/api --root Workspace
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--url` | `$SUPERSCHEMATIC_ERASURE_URL` | Base API URL (e.g. `http://localhost:8080/api`) |
| `--token` | `$SUPERSCHEMATIC_ERASURE_TOKEN` | Bearer token for `Authorization` header |
| `--root` | required | Name of the `@erasureRoot` table (e.g. `Workspace`) |
| `--root-id` | required on `submit` | Primary key UUID of the root row to erase |
| `--request-id` | generated UUID on `submit` | Caller-supplied idempotency UUID |
| `--mediating-actor` | optional on `submit` | Optional mediating actor UUID |
| `--digest` | required on `approve` | Frozen SHA-256 `inventoryDigest` from `erasure inventory` |
| `--json` | false | Print the raw JSON response |

## `provider`

Validate runtime provider implementations against the core safety contracts (#930).

### `provider test sandbox`

Run the 7-invariant black-box conformance suite against a `SandboxProvider` or
`RemoteAgentLauncher` executable (or the built-in local-process reference
provider):

```sh
superschematic provider test sandbox --provider ./my-k8s-provider --timeout 120s
superschematic provider test sandbox --provider builtin --json
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--provider` | `builtin` | provider executable path, or `builtin` for the built-in local-process provider |
| `--timeout` | `120s` | maximum wall time for the conformance suite |
| `--idle-seconds` | `3` | `idleShutdownSeconds` used in the idle self-reaping test |
| `--ttl-seconds` | `2` | `maxLifetimeSeconds` used in the substrate TTL backstop test |
| `--json` | false | emit the conformance report as JSON |

## `audit code [<services-root>]`

Read the hand-written code beside the schemas, and report what a server's
image cannot hold and what a generated surface already does. It reads each
TypeScript API's implementation and apps, each site, and the packages the
naming file's `[implementation_paths] typescript_packages` lists, and
leaves out tests and generated files.

| Rule | Severity | Raised when |
| --- | --- | --- |
| `escaped-import` | error | an implementation imports a file outside its package, which its server's image does not hold |
| `raw-sql` | warning | a handler sends SQL that names a modeled table through its database client, past the repository's audience, tenant and transaction |
| `manual-behavior-caller` | warning | a handler writes `withBehaviorCaller({ ... })` out of its request, in place of [`behaviorCaller(ctx)`](/superschematic/guides/handler-cheat-sheet/#whom-it-runs-as) |
| `raw-fetch` | warning | code calls `/api/...` with `fetch` where the API generates a TypeScript SDK |
| `unused-workflow` | warning | no operation set serves a table's `Workflow`, and no code runs it |
| `unused-import-permission` | warning | a DB sets `outputs.sql.importPermission`, and no create names a row's own times |
| `ignore` | warning | an ignore comment names no rule, or gives no reason |

A finding you mean to keep takes a comment on its line or the one above:

```ts
// superschematic-audit-ignore raw-sql: a vector scan no @query states
```

The command exits 1 on an error, and with `--strict` on a warning too.
The schemas must load: run `check` first. A build of a stack acts on
`escaped-import` as well: it writes no Dockerfile for that server, and its
log says which import is why.

```
superschematic audit code
superschematic audit code --strict --json
superschematic audit code ./schemas/services --client ./apps/console/src
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--strict` | false | exit 1 on a warning, as on an error |
| `--client` | none | a further directory of code that calls the APIs or imports rows, such as a web app the stack does not know; repeatable |
| `--json` | false | write the result as one JSON document |
| `--naming` | `<services-root>/../superschematic.toml` | naming config file |

## `audit verify <export.json>`

Verify an `@auditChain` export bundle, a signed decision receipt, or a
JSON array of receipts, with no database and no network
([Tamper-evident audit logs](/superschematic/guides/audit-chain/)). It
recomputes the hash chain and checks each Ed25519 signature against the
keys `--pubkey` names; more than one key verifies across a rotation.

```
superschematic audit verify export.json --pubkey audit.pub.pem
superschematic audit verify receipt.json --pubkey key-2025.pub.pem --pubkey key-2026.pub.pem --json
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--pubkey` | none | an Ed25519 public key: a file path, SPKI PEM, 64 hex characters, or 32 bytes in base64 or base64url; repeatable |
| `--json` | false | print the verification summary as JSON |

## `audit harness <path>...`

Analyze exported agent definitions, `AgentRun` telemetry, self-reported
`report_harness_issue` entries, and optional `tools/mcp-audit.json`
manifests completely offline with no database or network access. Accepts
one or more JSON/JSONL files, directories of JSON/JSONL files, or `-` to
read from standard input; bundle objects, raw arrays, JSONL streams,
`GET <endpoint>/runs/<id>/harness-issues` payloads, and `mcp-audit.json`
files are auto-detected.

It prints a summary, each agent's run statistics, and its findings, each
with a severity (`info`, `warn` or `error`), a scope (`mcp:<api>/<tool>`,
`agent:<name>` or `harness-issue:<category>[/<tool>]`), a code and a
recommendation (#1134):

| Code | Severity | Raised when |
| --- | --- | --- |
| `mcp_read_only_requires_confirmation` | warn | an `mcp-audit.json` tool whose replay mode is `read_only` has `invocationPolicy` `ask` |
| `mcp_docs_prompt_antipattern` | warn | a tool's description or guidance holds ALL-CAPS emphasis or a reasoning or verification ritual, as [`check`](#check-service-dirservices-root)'s lints describe them |
| `mcp_tool_sprawl` | warn | an API exposes more than 25 visible tools |
| `legacy_error_reflection_hint` | warn | a definition sets `limits.errorReflectionHint` |
| `tight_max_tokens` | warn | a definition sets `limits.maxTokens` below 1,024 |
| `unbounded_tool_surface` | warn, or info | a definition lists more than 25 tools (warn), or lists none while the manifests hold more than 25 visible tools (info) |
| `instructions_oversized` | warn | a definition's standing instructions exceed 6,000 characters |
| `instructions_prompt_antipattern` | warn | a definition's `instructions` or `task` holds those patterns |
| `unattended_harness_issues_disabled` | info | an inbound or `remote-body` definition sets `limits.reportHarnessIssues` to false |
| `max_tokens_truncation` | warn; error when a quarter of two or more runs truncated | a run hit `maxTokens` |
| `silent_turn_warnings` | warn | a run recorded `silent_turn_warning` |
| `limit_exhaustion_pattern` | warn; error at 30% of two or more runs | a run ran out of turns, time or budget |
| `high_approval_friction` | warn | an average of three or more approvals per run, or approvals in at least half of two or more runs when any run failed |
| `usage_integrity_poisoned` | warn | a run recorded `usageIntegrity: "poisoned"` |
| `low_cache_hit_ratio` | info | a run of two or more turns, with `usageIntegrity: "exact"` and 10,000 or more input tokens, read nothing from the prompt cache |
| `harness_issues_reported` | warn; error at three or more of one category and tool | runs reported `report_harness_issue` entries, grouped by category and tool |

It exits 0 whatever it finds, unless `--fail-on` names a severity, and any
other value of `--fail-on` is refused.

```
superschematic audit harness runs.jsonl definitions.json
superschematic audit harness ./exports tools/mcp-audit.json --json
superschematic audit harness bundle.json --fail-on warn
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--json` | false | emit the structured harness audit report as JSON |
| `--fail-on` | none | exit 1 when any finding meets or exceeds severity (`warn` or `error`) |

## `builder mcp`

Serve the tools a platform-evolution ("Plane 2") builder agent works
with, over MCP on stdio (line-delimited JSON-RPC 2.0), confined to the
workspace `--root` names (#770). It holds no deploy secrets:

| Tool | What it does |
| --- | --- |
| `builder.check` | runs `check` in process |
| `builder.build_all` | runs `build-all` in process |
| `builder.analyze_migrations` | runs [`migrate analyze`](#migrate-analyze-service-dir) against `--base-ref` or on raw SQL |
| `builder.git_status` | the branch, its commit, whether it is protected, whether the tree is dirty, and the diff |
| `builder.build_deploy_approval_spec` | refuses a protected branch (`main`, `master`), failing checks and a blocked migration, then builds the deploy's approval spec, pinned to the commit and the migration hash, for a human with `platform.deploy` to approve |

The TypeScript side of the same control plane, which keeps product
agents from reaching `platform.*` tools, is
`@superschematic/http-runtime/builder`
([Agent runs](/superschematic/guides/agent-runs/)).

```
superschematic builder mcp --root . --base-ref origin/main
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--root` | the working directory | the workspace the tools may read and run in |
| `--base-ref` | `origin/main` | the git ref diffs and migration analysis compare against |

## Extension commands

An extension that implements `cli.CommandProvider` adds its commands to
the root. acme adds `describe [<schemas-root>]`. See
[write an extension](/superschematic/extending/write-an-extension/).
