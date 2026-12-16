// Type-level checks of @superschematic/tasks (D203). Nothing imports this
// file: `bun run typecheck`, which `make ts` runs, checks it, and fails on
// an @ts-expect-error that no longer errors.
import { service } from "@superschematic/schema-config";

import { task, taskFamily, tasks } from "../src/index";

const ShopApi = service({ name: "shop-api", kind: "API" });

declare module "../src/index" {
  interface InputKinds {
    "bazel-target": { readonly label: string };
  }
  interface UnitKinds {
    "bazel-package": { readonly root?: string };
  }
  interface UnitActions {
    "bazel-package": "query";
  }
  interface TaskSections {
    forge?: { readonly tier: "pr" | "nightly"; readonly timeoutSeconds?: number };
  }
  interface FileSections {
    forge?: { readonly tiers: readonly string[] };
  }
}

@tasks({
  image: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
  platform: "linux/amd64",
  sections: {
    forge: { tiers: ["pr", "nightly"] },
    other: { anything: true },
    github: {
      on: { pull_request: { branches: ["main"] } },
      imageRepository: "ghcr.io/acme/ci",
      permissions: { contents: "read" },
      reuse: { command: ["acme-schematic"] }
    }
  }
})
export abstract class Repo {}

@task({
  run: ["superschematic", "build-all", "schemas/services"],
  inputs: [
    { kind: "schema", spec: { service: ShopApi } },
    { kind: "schema", spec: { service: "shop-db", root: "schemas", exclude: ["schemas/bun.lock"] } },
    { kind: "rust-crate", spec: { dir: "crates/shop" } },
    { kind: "js-package", spec: { dir: "web/shop" } },
    { kind: "js-package", spec: { dir: "typescript/shop-cart", workspace: "schemas/dist" } },
    { kind: "image", spec: { dockerfile: "docker/api.Dockerfile", context: "." } },
    { kind: "bazel-target", spec: { label: "//shop:api" } }
  ],
  outputs: [
    { name: "generated", paths: ["schemas/dist"], keyBy: "content" },
    { name: "bundle", paths: ["schemas/bundle"], keyBy: "key" },
    { name: "built-image", kind: "image", keyBy: "content" },
    { name: "schema-hash", kind: "value", keyBy: "content" }
  ]
})
export abstract class SchemaBuild {}

@task({ run: ["golangci-lint", "run", "./..."], inputs: ["go", { kind: "path", spec: { paths: ["go.mod"], exclude: ["**/*.md"] } }] })
export abstract class Lint {}

@task({
  name: "go-test",
  run: ["go", "test", "./..."],
  inputs: ["go", { kind: "go-module", spec: { dir: "go/shop-api" } }],
  uses: [{ task: SchemaBuild, output: "generated" }],
  after: [Lint],
  outputs: [{ name: "image", kind: "image" }],
  services: [
    { name: "postgres", image: "postgres@sha256:1111111111111111111111111111111111111111111111111111111111111111" },
    {
      name: "dind",
      image: "docker@sha256:2222222222222222222222222222222222222222222222222222222222222222",
      command: ["dockerd", "--host=tcp://0.0.0.0:2375", "--tls=false"],
      privileged: true
    }
  ],
  env: { CGO_ENABLED: "1" },
  hermetic: false,
  sections: { forge: { tier: "pr", timeoutSeconds: 600 }, github: { runsOn: "ubuntu-24.04", timeoutMinutes: 20, if: "github.event_name == 'push'" } }
})
export abstract class GoTest {}

// @ts-expect-error the github section's part of the file names the workflow's triggers
@tasks({ sections: { github: { imageRepository: "ghcr.io/acme/ci" } } })
export abstract class NoTriggers {}

// @ts-expect-error the plan command is an argument list with at least one word
@tasks({ sections: { github: { on: { push: {} }, reuse: { command: [] } } } })
export abstract class NoPlanCommand {}

// @ts-expect-error a job's timeout is a number of minutes
@task({ run: ["true"], sections: { github: { timeoutMinutes: "20" } } })
export abstract class BadTimeout {}

// @ts-expect-error a command is an argument list with at least one argument
@task({ run: [] })
export abstract class NoCommand {}

// @ts-expect-error a command is an argument list, not a shell line
@task({ run: "go test ./..." })
export abstract class ShellLine {}

// @ts-expect-error an input's spec is its kind's
@task({ run: ["true"], inputs: [{ kind: "schema", spec: { paths: ["go"] } }] })
export abstract class WrongSpec {}

// @ts-expect-error an input names a registered kind
@task({ run: ["true"], inputs: [{ kind: "cargo", spec: {} }] })
export abstract class UnknownKind {}

// @ts-expect-error a unit is named by its directory
@task({ run: ["true"], inputs: [{ kind: "rust-crate", spec: { manifest: "Cargo.toml" } }] })
export abstract class CrateByManifest {}

// @ts-expect-error an edge names a task's class, not its name
@task({ run: ["true"], after: ["lint"] })
export abstract class NamedByString {}

// @ts-expect-error an image is a digest, not a tag
@task({ run: ["true"], image: "ubuntu:24.04" })
export abstract class Tagged {}

@task({
  run: ["swift", "test"],
  platform: "darwin/arm64",
  toolchain: "sha256:1111111111111111111111111111111111111111111111111111111111111111"
})
export abstract class DarwinNativeTask {}

// @ts-expect-error a toolchain is a digest, not a version string
@task({ run: ["true"], toolchain: "xcode-16" })
export abstract class TaggedToolchain {}

// @ts-expect-error a service container's image holds its digest
@task({ run: ["true"], services: [{ name: "postgres", image: "postgres:16" }] })
export abstract class TaggedService {}

// @ts-expect-error an output of kind image names no paths
@task({ run: ["true"], outputs: [{ name: "image", kind: "image", paths: ["out"] }] })
export abstract class ImageWithPaths {}

// @ts-expect-error a registered section's part is its type
@task({ run: ["true"], sections: { forge: { tier: "weekly" } } })
export abstract class WrongTier {}

// @ts-expect-error an output's keyBy is "key" or "content"
@task({ run: ["true"], outputs: [{ name: "generated", paths: ["out"], keyBy: "hash" }] })
export abstract class BadKeyBy {}

// @ts-expect-error an image or value output's keyBy is "key" or "content"
@task({ run: ["true"], outputs: [{ name: "version", kind: "value", keyBy: "hash" }] })
export abstract class BadValueKeyBy {}

// --- @taskFamily valid cases ---

@taskFamily({
  over: { kind: "schema", spec: { root: "schemas", exclude: ["schemas/bun.lock"] }, include: ["schemas/services/*"] },
  run: ["superschematic", "build", "{unit.dir}"],
  outputs: [{ name: "generated", paths: ["schemas/dist/{unit}"], keyBy: "content" }]
})
export abstract class SchemaFamily {}

@taskFamily({
  name: "go-test",
  over: {
    kind: "go-module",
    include: ["go/*"],
    exclude: ["go/legacy"],
    holds: "**/*_test.go",
    name: "dir",
    allowEmpty: true
  },
  run: ["go", "test", "./{unit.dir}/..."],
  inputs: ["go.work"],
  uses: [
    { task: SchemaBuild, output: "generated" },
    { family: SchemaFamily, output: "generated" },
    { family: SchemaFamily, output: "generated", by: "covering" },
    { family: SchemaFamily, output: "generated", by: "package" },
    { family: SchemaFamily, output: "generated", by: "unit", optional: true }
  ],
  after: [Lint, SchemaFamily, { family: SchemaFamily }, { family: SchemaFamily, by: "unit", optional: true }],
  outputs: [{ name: "report", paths: ["reports/{unit}.json"] }],
  env: { UNIT: "{unit}", DIR: "{unit.dir}", FILE: "{unit.file}" },
  sections: { forge: { tier: "pr" }, github: { runsOn: "ubuntu-24.04" } },
  unitSections: {
    "shop-api": { forge: { tier: "nightly", timeoutSeconds: 900 }, github: { timeoutMinutes: 30 } }
  },
  unitOverrides: {
    "shop-worker": {
      run: ["go", "test", "-race", "./{unit.dir}/..."],
      inputs: ["extra/fixture.txt"],
      uses: [{ task: SchemaBuild, output: "generated" }],
      after: [Lint],
      env: { RACE: "1" },
      sections: { forge: { tier: "nightly", timeoutSeconds: 900 } }
    }
  }
})
export abstract class GoTestFamily {}

@taskFamily({
  over: { kind: "rust-crate", holds: ["Cargo.toml", "src/**/*.rs"], name: "manifest" },
  run: ["cargo", "test", "--manifest-path", "{unit.file}"]
})
export abstract class RustTestFamily {}

@taskFamily({
  over: { kind: "js-package", spec: { workspace: "schemas/dist" } },
  run: ["bun", "test", "{unit.dir}"]
})
export abstract class JsTestFamily {}

@taskFamily({
  over: { kind: "image", spec: { paths: ["**/Dockerfile*"], context: "." } },
  run: ["docker", "build", "-f", "{unit.file}", "."]
})
export abstract class ImageBuildFamily {}

@taskFamily({
  over: { kind: "path", spec: { paths: ["python/*"], marker: "pyproject.toml", exclude: ["python/legacy/**"] } },
  run: ["pytest", "{unit.dir}"]
})
export abstract class PythonTestFamily {}

@taskFamily({
  over: { kind: "bazel-package", spec: { root: "services" } },
  run: ["bazel", "test", "//{unit.dir}/..."]
})
export abstract class BazelFamily {}

@task({
  run: ["deploy.sh"],
  uses: [
    { task: SchemaBuild, output: "generated", by: "covering" },
    { family: SchemaFamily, output: "generated" },
    { family: SchemaFamily, output: "generated", by: "covering" },
    { family: SchemaFamily, output: "generated", by: "package" }
  ],
  after: [GoTestFamily]
})
export abstract class DeployWithFamily {}

@taskFamily({ over: { kind: "go-module" }, action: "build-commands" })
export abstract class BuildGo {}

@taskFamily({ over: { kind: "rust-crate" }, action: "nextest" })
export abstract class TestRust {}

@taskFamily({ over: { kind: "js-package" }, action: "vitest" })
export abstract class TestJS {}

@taskFamily({ over: { kind: "bazel-package" }, action: "query" })
export abstract class BazelQuery {}

// @ts-expect-error The action must belong to the selected resolver.
@taskFamily({ over: { kind: "go-module" }, action: "vitest" })
export abstract class WrongAction {}

// @ts-expect-error An extension action belongs to its own resolver.
@taskFamily({ over: { kind: "rust-crate" }, action: "query" })
export abstract class WrongExtensionAction {}

// @ts-expect-error Choose either a command or an action.
@taskFamily({ over: { kind: "js-package" }, action: "test", run: ["test"] })
export abstract class AmbiguousCommand {}

// @ts-expect-error A family must declare its work.
@taskFamily({ over: { kind: "js-package" } })
export abstract class MissingCommand {}

// --- @taskFamily negative cases ---

// @ts-expect-error a task family requires over
@taskFamily({ run: ["go", "test"] })
export abstract class FamilyMissingOver {}

// @ts-expect-error over.kind names a registered unit kind
@taskFamily({ over: { kind: "cargo" }, run: ["cargo", "test"] })
export abstract class FamilyUnknownUnitKind {}

// @ts-expect-error path unit kind requires spec with paths
@taskFamily({ over: { kind: "path" }, run: ["true"] })
export abstract class FamilyPathMissingSpec {}

// @ts-expect-error go-module unit spec rejects unknown properties
@taskFamily({ over: { kind: "go-module", spec: { root: "go" } }, run: ["go", "test"] })
export abstract class FamilyWrongUnitSpec {}

// @ts-expect-error over.name is "dir" or "manifest"
@taskFamily({ over: { kind: "go-module", name: "file" }, run: ["go", "test"] })
export abstract class FamilyBadOverName {}

// @ts-expect-error a regular @task cannot use a family by unit
@task({ run: ["true"], uses: [{ family: SchemaFamily, output: "generated", by: "unit" }] })
export abstract class TaskUsesByUnit {}

// @ts-expect-error a task use cannot set by: "unit"
@task({ run: ["true"], uses: [{ task: SchemaBuild, output: "generated", by: "unit" }] })
export abstract class TaskUsesSingleTaskByUnit {}

// @ts-expect-error a family use of a single task cannot set optional: true
@taskFamily({ over: { kind: "go-module" }, run: ["true"], uses: [{ task: SchemaBuild, output: "generated", by: "covering", optional: true }] })
export abstract class FamilyUsesSingleTaskOptional {}

// @ts-expect-error a regular @task cannot mark a family use optional
@task({ run: ["true"], uses: [{ family: SchemaFamily, output: "generated", optional: true }] })
export abstract class TaskUsesOptional {}

// @ts-expect-error family use optional requires by: "unit"
@taskFamily({ over: { kind: "go-module" }, run: ["true"], uses: [{ family: SchemaFamily, output: "generated", optional: true }] })
export abstract class FamilyUseOptionalWithoutUnit {}

// @ts-expect-error package selection requires a schema family
@task({ run: ["true"], uses: [{ task: SchemaBuild, output: "generated", by: "package" }] })
export abstract class PackageFromPlainTask {}

// @ts-expect-error family use optional is invalid with by: "covering"
@taskFamily({ over: { kind: "go-module" }, run: ["true"], uses: [{ family: SchemaFamily, output: "generated", by: "covering", optional: true }] })
export abstract class FamilyUseOptionalWithCovering {}

// @ts-expect-error family after only supports by: "unit"
@taskFamily({ over: { kind: "go-module" }, run: ["true"], after: [{ family: SchemaFamily, by: "covering" }] })
export abstract class FamilyAfterByCovering {}

// @ts-expect-error family after optional requires by: "unit"
@taskFamily({ over: { kind: "go-module" }, run: ["true"], after: [{ family: SchemaFamily, optional: true }] })
export abstract class FamilyAfterOptionalWithoutUnit {}

// @ts-expect-error unitSections checks registered section types
@taskFamily({ over: { kind: "go-module" }, run: ["true"], unitSections: { "shop-api": { forge: { tier: "weekly" } } } })
export abstract class FamilyBadUnitSection {}

// @ts-expect-error unitOverrides.run must be non-empty when present
@taskFamily({ over: { kind: "go-module" }, run: ["true"], unitOverrides: { "shop-api": { run: [] } } })
export abstract class FamilyBadUnitOverrideRun {}

// @ts-expect-error unitOverrides.sections checks registered section types
@taskFamily({ over: { kind: "go-module" }, run: ["true"], unitOverrides: { "shop-api": { sections: { forge: { tier: "weekly" } } } } })
export abstract class FamilyBadUnitOverrideSection {}

// --- Multi-platform tasks and platform profiles ---

@tasks({
  image: "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918",
  platform: "linux/amd64",
  platforms: {
    "linux/amd64": {
      image: "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918",
      sections: { forge: { tier: "pr" } }
    },
    "darwin/arm64": {
      toolchain: "sha256:1111111111111111111111111111111111111111111111111111111111111111",
      sections: { github: { runsOn: "macos-15" } }
    }
  }
})
export abstract class MultiPlatformRepoTasks {}

@task({
  run: ["build", "--target", "{platform}"],
  platforms: ["linux/amd64", "darwin/arm64"],
  outputs: [{ name: "bin", paths: ["dist/{platform.os}-{platform.arch}/app"] }]
})
export abstract class MultiPlatformBuild {}

@task({
  run: ["codesign"],
  platform: "darwin/arm64",
  uses: [{ task: MultiPlatformBuild, output: "bin", platform: "darwin/arm64" }]
})
export abstract class MacSign {}

@taskFamily({
  over: { kind: "rust-crate" },
  run: ["cargo", "test", "--manifest-path", "{unit.file}", "--target", "{platform}"],
  platforms: ["linux/amd64", "darwin/arm64"],
  after: [{ task: MultiPlatformBuild, platform: "darwin/arm64" }]
})
export abstract class MultiPlatformRustFamily {}

// @ts-expect-error platforms must be non-empty
@task({ run: ["true"], platforms: [] })
export abstract class TaskEmptyPlatforms {}

// @ts-expect-error platform profile sections checks registered section types
@tasks({ platforms: { "darwin/arm64": { sections: { forge: { tier: "weekly" } } } } })
export abstract class BadPlatformProfileSection {}

// --- Test reports ---

@task({
  run: ["go", "test", "./..."],
  testReports: [
    {
      format: "junit",
      paths: ["reports/junit.xml", "reports/**/*.xml"],
      minTests: 10,
      minPassed: 9,
      forbidSkipPatterns: ["missing\\s+credential", "docker not available"]
    }
  ]
})
export abstract class TaskWithTestReports {}

@taskFamily({
  over: { kind: "go-module" },
  run: ["go", "test", "./{unit.dir}/..."],
  testReports: [
    {
      format: "junit",
      paths: ["reports/{unit}/junit.xml"],
      minTests: 1
    }
  ]
})
export abstract class FamilyWithTestReports {}

// @ts-expect-error testReports format must be "junit"
@task({ run: ["true"], testReports: [{ format: "tap", paths: ["out.tap"] }] })
export abstract class TaskBadTestReportFormat {}

// @ts-expect-error testReports paths must be non-empty
@task({ run: ["true"], testReports: [{ format: "junit", paths: [] }] })
export abstract class TaskEmptyTestReportPaths {}
