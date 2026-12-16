# Tasks services: the build graph a forge runs

Read this when writing a `Tasks` service (`@tasks`, `@task`, `@taskFamily` from `@superschematic/tasks`, D203) or running `superschematic tasks`. Full guide: `guides/tasks/`; option types: `superschematic catalog decorators | grep -A 40 '^### \`@taskFamily\`'`.

## Declaring tasks

- A class takes exactly one of `@tasks` (the file's defaults, at most one per schema), `@task` (one unit of work: `run` argv, `inputs`, `uses`, `after`, `outputs`, `env`, `sections`) or `@taskFamily` (one task per discovered unit). The Tasks kind may not import the api, db or stack packages.
- **Hermetic by default:** a task is `hermetic` unless it says `hermetic: false`, and a hermetic task needs an `image` **or** a `toolchain` (both `sha256:<64 hex>` digests, never a tag, never both) plus a `platform` (`"os/arch"`), from itself or `@tasks` (#1141). `toolchain` is the non-container form, for native platforms such as `darwin/arm64`. A hermetic task may not use a non-hermetic one, and an output's `keyBy: "content"` needs a hermetic task.
- **Schema inputs:** `{ kind: "schema", spec: { service, root?, exclude? } }` takes a service's directory, the services it names and the schemas root's workspace config; `exclude` patterns leave paths out (#1181).
- **Edges to families:** `{ family, output }` reads every member; `{ family, output, by: "unit", optional? }` (families only) reads the member of the same unit. `by: "covering"` on a `paths` output, `{ family, output, by: "covering" }` or `{ task, output, by: "covering" }` (#1165), wires the edge only to the producers whose output covers a generated path the consumer's own inputs read, so a Go module that imports no generated package gets no edge; over a `schema` family it also takes each matched service's schema dependencies (#1197).
- **Shared output directories:** when several tasks' outputs write into one directory, a task that reads it must `use` every writer; the plan names the missing ones (#1082).

## Task families

- In TypeScript, choose either `run` or the resolver's `action`. Go modules support `test`, `vet`, `lint` and `build-commands` (declares a content-keyed `bin` output). Rust crates support `test` and `nextest`. JS packages support `test`, `build`, `typecheck` and `vitest`. See `guides/tasks/#resolver-actions` for tool and input requirements. The task file still holds the expanded command.
- `over: { kind, spec?, include?, exclude?, holds?, name?: "dir" | "manifest", allowEmpty? }`, `kind` one of `path`, `schema`, `go-module`, `rust-crate`, `js-package`, `image` (the last four from the official `resolvers` extension). `run`, `env` and output paths take `{unit}`, `{unit.dir}`, `{unit.file}`.
- `include`/`exclude` match a unit exactly: `"a/b"` drops that unit alone, `"a/b/**"` its nested units too, `"."` the root unit (#1139).
- `unitOverrides: { "<unit>": { run?, inputs?, uses?, after?, env?, sections? } }` changes one unit: `run` replaces, `inputs`/`uses`/`after` append, `env`/`sections` merge. Don't set one unit's sections in both `unitSections` and `unitOverrides`.

## Commands

```sh
superschematic tasks schemas/services/<tasks-svc> [--check]   # write, or check, the file at outputs.tasks.install
superschematic tasks plan <commit> --file <task file>          # each task with its input key
superschematic tasks units <commit> --file <task file> [family] # a family's expanded units
superschematic tasks inputs schemas/services/<tasks-svc>        # after build-all: schema input sets vs what the build read
superschematic tasks reach <schemas-root>                       # how many schema inputs each recent commit changes
```

## Sections and running on a forge

- A section (`sections: { <name>: {...} }` on `@tasks`, `@task` or a family) is copied into the task file for one forge to read. The core ships only the GitHub section; any other name is refused until an extension registers it or the naming file does, `[tasks.sections.<name>]` with `file`/`task` JSON Schema paths relative to the schemas root (`guides/tasks/#sections-what-a-forge-owns`).
- `superschematic-tasks-runner` (`runtime/tasks-runner/`, a separate Rust binary, optional) runs a task file on a forge other than GitHub Actions (`guides/tasks/#run-the-tasks-on-your-own-forge`, `runtime/tasks-runner/README.md`). It reads runner metadata (`runsOn`, `labels`, `cores`, `memoryGb`, `timeoutSeconds`, `tier`, sidecar `services`) from the `runner` section (or `--section <name>`), which ships no schema: register `[tasks.sections.runner]` yourself before tasks name it. `--executor host` runs checks on the machine itself and refuses ones that name an image, sidecars, credential bindings, another platform or another toolchain.
